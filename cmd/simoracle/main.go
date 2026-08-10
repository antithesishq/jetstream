// Command simoracle is the merged simulator + oracle privileged
// workload for the Antithesis harness (stage 4). One process holds
// both the simulated atproto network (PLC + PDS + relay on :7777) and
// the ground-truth checkers: the world is a Go pointer, so expected
// state never crosses a wire — only the observed side does, over
// jetstream's public archive API.
//
// One binary serves every role, dispatched on argv[0] (the workload
// binary's convention): the compose service runs `simoracle serve`,
// and the test commands are symlinks whose client modes call the
// serve process over a loopback-only control listener:
//
//	anytime_ground_truth_check — quiet-window archive coverage check
//	first_seed_markers         — seed the live adversarial corpus
//
// Design rules (antithesis-workload skill):
//   - test-command invocations are bounded chunks of work that exit 0
//   - transient errors under fault injection are expected: log, retry
//     within the budget, move on; SDK assertions carry failure signals
//   - all workload randomness goes through the Antithesis SDK random
//     module (the world's own PCG stays: it is simulator determinism)
//   - assertion messages are inline constant string literals, unique
//     across the project
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/random"
)

func main() {
	switch filepath.Base(os.Args[0]) {
	case "anytime_ground_truth_check":
		runGroundTruthCheckCommand()
	case "first_seed_markers":
		runSeedMarkersCommand()
	default:
		if err := newApp().Run(context.Background(), os.Args); err != nil {
			fmt.Fprintln(os.Stderr, "simoracle:", err)
			os.Exit(1)
		}
	}
	// Client modes always exit 0: assertions carry the failure signal,
	// and transient fault-injection errors must not fail the command.
}

func logf(format string, args ...any) {
	fmt.Printf("simoracle: "+format+"\n", args...)
}

// pick draws one element via SDK randomness.
func pick[T any](items []T) T { return random.RandomChoice(items) }

func controlBase() string {
	if v := os.Getenv("SIMORACLE_CONTROL_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:7778"
}

// requestQuietWindow asks the Antithesis platform to pause fault
// injection for the given number of seconds by exec'ing the binary
// named in ANTITHESIS_STOP_FAULTS with the duration as its argument.
// requested reports that the platform granted the window. proceed
// reports whether the caller may verify at all: false only when the
// platform was asked and refused — verifying unprotected is exactly
// the false-positive source the quiet window exists to remove. Outside
// Antithesis the variable is unset: no platform faults exist, so
// verification proceeds without a request. (Same semantics as the thin
// workload's requestQuietWindow; separate binaries, deliberate copy.)
func requestQuietWindow(ctx context.Context, seconds int64) (requested, proceed bool) {
	bin := os.Getenv("ANTITHESIS_STOP_FAULTS")
	if bin == "" {
		logf("quiet: ANTITHESIS_STOP_FAULTS unset (local run); continuing without a platform quiet window")
		return false, true
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, strconv.FormatInt(seconds, 10)).CombinedOutput()
	if err != nil {
		logf("quiet: %s %d failed: %v output=%q", bin, seconds, err, string(out))
		return false, false
	}
	logf("quiet: platform faults paused for %ds", seconds)
	return true, true
}

// postControl POSTs one control-plane request and returns the response
// body. Non-200 statuses and transport errors are returned as errors;
// the caller decides retry policy.
func postControl(ctx context.Context, path string, timeout time.Duration) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, controlBase()+path, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return nil, rerr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("control %s: status %d: %s", path, resp.StatusCode, bytes.TrimSpace(body))
	}
	return body, nil
}

// ── anytime_ground_truth_check (client mode) ──────────────────────────

// checkWindowSeconds sizes the platform quiet window for one coverage
// check. Sizing arithmetic (keep in step with the serve side's attempt
// budget in runCheck): locally observed folds span 3-12s at harness
// scale and grow with segment count, so an attempt is server-capped at
// 25s; one attempt = fold cap (25s) + guard scrapes (~2s) + client
// retry sleep (2s) ≈ 29s worst case, and the remaining-budget guard in
// the retry loop admits two worst-case attempts inside 60s (typical
// attempts are ~5-15s, so three attempts usually fit). The previous
// 90s window at the composer's anytime_ invocation rate risked
// saturating the platform fault budget; 60s with the same 1-in-8 draw
// keeps the expected quiet occupancy proportionally lower.
const checkWindowSeconds = 60

func runGroundTruthCheckCommand() {
	// Draw gate: each executed check costs a platform quiet window, and
	// the composer invokes anytime_ commands far more often than the
	// fault budget can absorb (the durability check measured ~1,500
	// invocations/hour and runs 1-in-10). 1-in-8 keeps checks regular —
	// several per hour — without letting quiet windows dominate.
	// SIMORACLE_FORCE_CHECK=1 is a LOCAL-VERIFICATION override only
	// (never set in the Antithesis compose).
	force := os.Getenv("SIMORACLE_FORCE_CHECK") == "1"
	if !force && pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) != 0 {
		logf("ground-truth check skipped this draw (preserving fault budget)")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), (checkWindowSeconds+30)*time.Second)
	defer cancel()

	requested, proceed := requestQuietWindow(ctx, checkWindowSeconds)
	if !proceed {
		logf("ground-truth check aborted: platform quiet window refused (verifying under faults risks false positives)")
		return
	}

	deadline := time.Now().Add(checkWindowSeconds * time.Second)
	outcome := "unreached"
	for attempt := 1; attempt <= 3; attempt++ {
		remaining := time.Until(deadline)
		if remaining < 10*time.Second {
			logf("ground-truth check: quiet budget exhausted after %d attempts", attempt-1)
			break
		}
		body, err := postControl(ctx, "/run-ground-truth-check", remaining)
		if err != nil {
			// The serve process shares this container and is never
			// killed by design; an error here is a local hiccup.
			logf("ground-truth check attempt %d control call failed (transient): %v", attempt, err)
			time.Sleep(2 * time.Second)
			continue
		}
		logf("ground-truth check attempt %d result: %s", attempt, string(body))
		var res struct {
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(body, &res) == nil {
			outcome = res.Outcome
		}
		if outcome != "voided" {
			break
		}
		// A jetstream restart or DIY kill landed mid-check: expected
		// noise, retry inside the remaining protected span.
		time.Sleep(2 * time.Second)
	}
	assert.Reachable("the ground-truth check command completed a control-plane round trip",
		map[string]any{"outcome": outcome, "quiet_requested": requested})
}

// ── first_seed_markers (client mode) ──────────────────────────────────

func runSeedMarkersCommand() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for attempt := 1; attempt <= 5; attempt++ {
		body, err := postControl(ctx, "/seed-markers", 30*time.Second)
		if err != nil {
			logf("seed-markers attempt %d failed (transient): %v", attempt, err)
			time.Sleep(3 * time.Second)
			continue
		}
		logf("seed-markers result: %s", string(body))
		assert.Reachable("the seed-markers command completed a control-plane round trip", nil)
		return
	}
	logf("seed-markers: control plane never answered; giving up quietly")
}
