// Command workload is the Antithesis thin-client driver for jetstream.
// One binary serves every test command: Antithesis invokes it through
// symlinks named after the command (parallel_driver_subscribe,
// parallel_driver_backfill), and main dispatches on argv[0].
//
// Design rules (antithesis-workload skill):
//   - every invocation is one bounded chunk of work that exits 0
//   - transient errors under fault injection are expected: log and move
//     on; only SDK assertions flag real contract violations
//   - all randomness goes through the Antithesis SDK random module
//   - assertion messages are inline constant string literals, unique
//     across the project
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/random"
	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	jetstream "github.com/bluesky-social/jetstream"
	"github.com/bluesky-social/jetstream/internal/zstddict"
	"github.com/bluesky-social/jetstream/segment"
)

func main() {
	cmd := filepath.Base(os.Args[0])
	switch cmd {
	case "parallel_driver_subscribe":
		runSubscribe()
	case "parallel_driver_backfill":
		runBackfill()
	case "parallel_driver_egress":
		runEgress()
	case "anytime_kill_jetstream":
		runKillJetstream()
	case "anytime_flip_dictionary":
		runFlipDictionary()
	case "anytime_quiet_durability_check":
		runQuietDurabilityCheck()
	default:
		fmt.Fprintf(os.Stderr, "workload: unknown command %q; invoke via a test-command symlink\n", cmd)
	}
	// Always exit 0: assertions carry the failure signal, and transient
	// fault-injection errors must not fail the command (see skill's
	// "Exit non-zero only on a real bug").
}

func serverBase() string {
	if v := os.Getenv("WORKLOAD_JETSTREAM_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://jetstream-server:8080"
}

func logf(format string, args ...any) {
	fmt.Printf("workload: "+format+"\n", args...)
}

// pick draws one element via SDK randomness.
func pick[T any](items []T) T { return random.RandomChoice(items) }

// ── subscribe driver ──────────────────────────────────────────────────

// wireEvent is the subset of the v1/v2 JSON frame the driver reads.
type wireEvent struct {
	DID    string `json:"did"`
	Cursor uint64 `json:"cursor"`
	TimeUS int64  `json:"time_us"`
	Kind   string `json:"kind"`
}

type connectResult struct {
	conn   *websocket.Conn
	status int
	body   string
	err    error
}

// dial connects and captures the pre-upgrade status and body when the
// handshake is refused. status is 0 when no HTTP response arrived at
// all (a transport-level fault).
func dial(ctx context.Context, url string) connectResult {
	return dialOpts(ctx, url, nil)
}

func dialOpts(ctx context.Context, url string, opts *websocket.DialOptions) connectResult {
	conn, resp, err := websocket.Dial(ctx, url, opts)
	res := connectResult{conn: conn, err: err}
	if resp != nil {
		res.status = resp.StatusCode
		if resp.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			res.body = string(b)
			_ = resp.Body.Close()
		}
	}
	return res
}

// probeTip connects to the live tail and reads one event to learn the
// current tip seq. Returns 0 when the probe fails (transient).
func probeTip(ctx context.Context, base string) uint64 {
	res := dial(ctx, base+"/subscribe-v2")
	if res.err != nil || res.conn == nil {
		logf("tip probe: dial failed status=%d body=%q err=%v", res.status, res.body, res.err)
		return 0
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "probe done")
	res.conn.SetReadLimit(1 << 24)
	_, data, err := res.conn.Read(ctx)
	if err != nil {
		logf("tip probe: read failed: %v", err)
		return 0
	}
	var ev wireEvent
	if uerr := json.Unmarshal(data, &ev); uerr != nil {
		logf("tip probe: unmarshal failed: %v", uerr)
		return 0
	}
	return ev.Cursor
}

// fetchDictionary downloads the current v2 zstd dictionary and returns
// (blob, id). Returns nil on any failure (transient under faults).
func fetchDictionary(ctx context.Context, base string) ([]byte, uint32) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/xrpc/network.bsky.jetstream.getZstdDictionary", nil)
	if err != nil {
		return nil, 0
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0
	}
	blob, err := io.ReadAll(io.LimitReader(resp.Body, 1<<24))
	if err != nil {
		return nil, 0
	}
	id, err := zstddict.ParseID(blob)
	if err != nil || id == 0 {
		return nil, 0
	}
	return blob, id
}

// probeTimeUSAt replays from seq k and returns the first event's
// time_us, so the mid-timestamp cursor case can target a value inside
// the sealed archive. Returns 0 on any failure (transient).
func probeTimeUSAt(ctx context.Context, base string, k uint64) int64 {
	res := dial(ctx, fmt.Sprintf("%s/subscribe-v2?cursor=%d", base, k))
	if res.err != nil || res.conn == nil {
		return 0
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "probe done")
	res.conn.SetReadLimit(1 << 24)
	_, data, err := res.conn.Read(ctx)
	if err != nil {
		return 0
	}
	var ev wireEvent
	if json.Unmarshal(data, &ev) != nil {
		return 0
	}
	return ev.TimeUS
}

// floorRE extracts the floor seq from a v2 cursor-too-old rejection
// body ("... below lookback floor 205819; ...").
var floorRE = regexp.MustCompile(`floor (\d+)`)

// currentDictRE extracts the advertised current dictionary id from a
// dict-rejection 400 body ("... current dictionary id is 539363336 ...").
var currentDictRE = regexp.MustCompile(`current dictionary id is (\d+)`)

// probeFloorOK learns the current lookback floor by connecting to
// /subscribe-v2 with cursor=1 and parsing the too-old rejection body.
// ok distinguishes the two zero cases: (0, true) means the connect was
// accepted, so the floor is genuinely inactive (at or below 1, e.g.
// Profile A); (0, false) is a transient failure (transport error,
// unexpected status, unparseable body) that says nothing about the
// floor. Callers that must not conflate "no floor" with "probe failed"
// (the hello-hold mode's skip gate) use this form.
func probeFloorOK(ctx context.Context, base string) (floor uint64, ok bool) {
	res := dial(ctx, base+"/subscribe-v2?cursor=1")
	if res.conn != nil {
		_ = res.conn.Close(websocket.StatusNormalClosure, "probe done")
		return 0, true
	}
	if res.status != http.StatusBadRequest || !strings.Contains(res.body, "cursor too old") {
		return 0, false
	}
	m := floorRE.FindStringSubmatch(res.body)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// probeFloor is probeFloorOK without the failure distinction: 0 covers
// both "floor inactive" and "transient failure", the historical
// contract every other caller wants.
func probeFloor(ctx context.Context, base string) uint64 {
	floor, _ := probeFloorOK(ctx, base)
	return floor
}

// cursorCase is one row of the boundary-case menu from the
// cursor-policy-v1-clamps-v2-rejects property catalog entry.
type cursorCase struct {
	name   string
	param  string // "" = omit ?cursor
	seqVal uint64 // requested seq for the >= assertion; 0 = not applicable
	// expectations
	malformed bool // must 400 on both endpoints
	timestamp bool // >= 1e15: must never be refused as too old
	inWindow  bool // F <= K < N: first delivered seq must be >= seqVal
	// deriveMidTS replaces param with the time_us of a mid-archive event,
	// discovered via an extra replay connect. Unlike the static timestamp
	// menu values (all older or newer than every sealed segment), a
	// mid-archive time_us lands inside a sealed segment's witnessed_at
	// range and forces translateTimeUSToSeq to open the segment file.
	deriveMidTS bool
}

func buildCursorMenu(tip uint64, nowUS int64) []cursorCase {
	mid := tip / 2
	if mid == 0 {
		mid = 1
	}
	return []cursorCase{
		{name: "omitted", param: ""},
		{name: "zero", param: "0"},
		{name: "one", param: "1"},
		{name: "mid", param: fmt.Sprintf("%d", mid), seqVal: mid, inWindow: true},
		{name: "tip", param: fmt.Sprintf("%d", tip), seqVal: tip},
		{name: "future-seq", param: fmt.Sprintf("%d", tip+1_000_000_000)},
		{name: "threshold-minus-1", param: "999999999999999"}, // 1e15-1: still a seq
		{name: "threshold", param: "1000000000000000"},        // 1e15: a 1970 timestamp
		{name: "old-timestamp", param: "1100000000000000", timestamp: true},
		{name: "mid-timestamp", timestamp: true, deriveMidTS: true},
		{name: "now-timestamp", param: fmt.Sprintf("%d", nowUS), timestamp: true},
		{name: "future-timestamp", param: fmt.Sprintf("%d", nowUS+3_600_000_000), timestamp: true},
		{name: "negative", param: "-1", malformed: true},
		{name: "non-numeric", param: "abc", malformed: true},
	}
}

func runSubscribe() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	base := serverBase()
	wsBase := base

	tip := probeTip(ctx, base)
	if tip == 0 {
		logf("subscribe: tip probe failed (transient); exiting")
		return
	}
	logf("subscribe: tip probe saw seq %d", tip)

	// Rarely, run the stalled-reader mode instead of a boundary case: it
	// is the only way to reach the adversarial-slow shed. The detector
	// requires lag > 100k events (no config knob), so it needs a
	// deep unclamped replay — only possible while the lookback floor is
	// inactive (Profile A).
	forceStall := os.Getenv("WORKLOAD_FORCE_STALL") == "1"
	if (forceStall || pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) == 0) &&
		tip > 120_000 && probeFloor(ctx, base) == 0 {
		runStalledReader(base)
		return
	}

	// Paired same-floor cursor comparison (cursor-policy completion):
	// ONE below-floor K must be silently clamped on the v1 wire and
	// refused with a floor-carrying 400 on v2. Only meaningful once the
	// floor has advanced past 1 (Profile B); under Profile A the probe
	// never fires and the draw falls through to the normal menu. The
	// process start time is read BEFORE the floor probe: the floor can
	// regress across a crash-recovery (Q9 nextSeq regression), so a
	// restart between the probe and the v1 read voids the comparison.
	if pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) == 0 {
		startTS, startOK := scrapeProcessStart(ctx)
		if floor := probeFloor(ctx, base); floor > 1 {
			runPairedCursorProbe(ctx, base, floor, startTS, startOK)
			return
		}
	}

	// Hello-hold mode (hello-gated-cursor-never-resumes-below-floor): a
	// v2 seq-cursor connect with requireHello=true whose hello is held
	// while the lookback floor advances past the cursor. Needs an active
	// floor (Profile B) AND tip headroom above the cursor menu, so an
	// unmet draw falls through to the normal menu — a skip must not count
	// as an evaluation. The headroom gate closes a benign-counterexample
	// hole: after the all-segments-older clamp the floor can land on a
	// tiny freshest segment with floor+delta at or beyond the writer
	// next-seq, which ResolveCursor drops to ModeLive (clamped) — the
	// post-hello tip re-read then legitimately delivers below the
	// requested cursor and the expected-green first-seq bound would
	// false-fire. tip only grows after the probe, so tip > floor +
	// max-delta + one segment's worth of slack makes a future-seq draw
	// structurally impossible. The process start time is read BEFORE the
	// floor probe (same Q9 rationale as the paired-cursor probe: a
	// crash-recovery can regress the floor).
	const helloHeadroom = 64 + 1000 // max delta + ~one harness segment (50 commits/s x 20s rotate)
	forceHello := os.Getenv("WORKLOAD_FORCE_HELLO") == "1"
	if forceHello || pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) == 0 {
		startTS, startOK := scrapeProcessStart(ctx)
		floor, ok := probeFloorOK(ctx, base)
		switch {
		case ok && floor > 1 && startOK && tip > floor+helloHeadroom:
			runHelloHold(base, floor, startTS)
			return
		case forceHello:
			logf("hello-hold: preconditions unmet (floor=%d ok=%v startOK=%v tip=%d); skipping", floor, ok, startOK, tip)
			return
		}
	}

	v2 := pick([]bool{true, false})
	endpoint := "/subscribe"
	if v2 {
		endpoint = "/subscribe-v2"
	}

	// zstd only exists on v2; draw it, and rarely draw a bogus
	// dictionary ID to probe server strictness.
	//
	// Dictionary-id value menu (menu axis): {current (valid, fetched
	// fresh), current+1 and 999999999 (bogus neighborhood + far value),
	// stale-real (a genuinely fetched id refused because a rotation
	// landed in the fetch→connect gap — not drawn, produced by the
	// anytime_flip_dictionary cadence)}. The rotation-cadence menu is
	// the flip command's dice gate + double-flip sub-draw + delay menu.
	var dictBlob []byte
	var dictID uint32
	bogusDict := false
	if v2 {
		mode := pick([]string{"plain", "plain", "zstd", "zstd", "bogus-dict"})
		switch mode {
		case "zstd":
			dictBlob, dictID = fetchDictionary(ctx, base)
			if dictBlob == nil {
				logf("subscribe: dictionary fetch failed (transient); continuing uncompressed")
			}
		case "bogus-dict":
			_, current := fetchDictionary(ctx, base)
			if current == 0 {
				logf("subscribe: dictionary fetch failed (transient); continuing uncompressed")
			} else {
				bogusDict = true
				dictID = pick([]uint32{current + 1, 999_999_999})
			}
		}
	}

	// v1 wire-compression draws. The v1 surface (custom zstd, RFC 7692
	// deflate, and their mutual exclusion) is separate from v2's
	// dictionary scheme.
	v1Mode := "plain"
	if !v2 {
		v1Mode = pick([]string{"plain", "plain", "plain", "zstd", "deflate", "both"})
	}

	// Wire-option draws: hello gating and the filter surface.
	requireHello := pick([]int{0, 0, 0, 1}) == 1
	filterMode := pick([]string{"none", "none", "none", "exact", "prefix", "dids", "maxsize"})

	c := pick(buildCursorMenu(tip, time.Now().UnixMicro()))
	if c.deriveMidTS {
		// Pick a seq inside the servable sealed window. Under a
		// floor-active profile tip/2 is below the floor and v2 refuses
		// it, so learn the floor from a v2 rejection body first and
		// probe just above it; when the floor never advances (Profile
		// A) the rejection never comes and tip/2 is servable.
		k := tip / 2
		if floor := probeFloor(ctx, base); floor > 0 && floor+10 < tip {
			k = floor + 10
		}
		ts := probeTimeUSAt(ctx, base, k)
		if ts < 1_000_000_000_000_000 {
			// Below the seq/timestamp namespace split: not usable as a
			// timestamp cursor (or the probe failed). Transient.
			logf("subscribe: mid-timestamp probe failed (transient); exiting")
			return
		}
		c.param = fmt.Sprintf("%d", ts)
	}
	q := neturl.Values{}
	if c.param != "" {
		q.Set("cursor", c.param)
	}
	if dictID != 0 {
		q.Set("zstdDictionary", fmt.Sprintf("%d", dictID))
	}
	if v1Mode == "zstd" || v1Mode == "both" {
		q.Set("compress", "true")
	}
	if requireHello {
		q.Set("requireHello", "true")
	}
	switch filterMode {
	case "exact":
		q["wantedCollections"] = []string{"app.bsky.feed.post", "app.bsky.feed.like"}
	case "prefix":
		q["wantedCollections"] = []string{"app.bsky.feed.*"}
	case "dids":
		if dids := probeDIDs(ctx, base); len(dids) > 0 {
			q["wantedDids"] = dids[:1]
		}
	case "maxsize":
		// Menu axis: sim commit frames run ~300-900 bytes encoded, so 1
		// drops everything, 400 splits the population, 900 drops the tail.
		q.Set("maxMessageSizeBytes", pick([]string{"1", "400", "900"}))
	}
	url := wsBase + endpoint
	if enc := q.Encode(); enc != "" {
		url += "?" + enc
	}
	logf("subscribe: case=%s endpoint=%s zstd=%v bogus=%v v1mode=%s filter=%s hello=%v url=%s",
		c.name, endpoint, dictBlob != nil, bogusDict, v1Mode, filterMode, requireHello, url)

	var dopts *websocket.DialOptions
	if v1Mode == "deflate" || v1Mode == "both" {
		dopts = &websocket.DialOptions{CompressionMode: websocket.CompressionNoContextTakeover}
	}
	res := dialOpts(ctx, url, dopts)
	details := map[string]any{
		"case": c.name, "endpoint": endpoint, "status": res.status,
		"cursor": c.param, "body": res.body, "tip": tip,
		"v1mode": v1Mode, "filter": filterMode, "hello": requireHello,
	}

	if res.err != nil && res.status == 0 {
		// No HTTP response at all: a transport fault, not a contract
		// observation. Nothing to assert.
		logf("subscribe: transport error (transient): %v", res.err)
		return
	}

	// Contract checks that need only the pre-upgrade response.
	if bogusDict {
		assert.Always(res.status == http.StatusBadRequest && strings.Contains(res.body, "unknown zstd dictionary id"),
			"an unknown zstd dictionary id is refused with HTTP 400 and the rejection marker", details)
		return
	}
	if v2 && dictID != 0 && res.status == http.StatusBadRequest &&
		strings.Contains(res.body, "unknown zstd dictionary id") {
		// A REAL, freshly fetched id was refused: a dictionary rotation
		// landed between our getZstdDictionary fetch and this connect.
		// Transient by design — the next invocation fetches the new
		// dictionary; the flip machinery is what makes this reachable.
		assert.Reachable("a subscriber was refused with a stale dictionary id after rotation", details)
		// Guard on the rejection body itself: the 400 advertises the
		// server's current id, which must never be the id it just
		// refused — a server rejecting its own dictionary would 400
		// every consumer forever.
		if m := currentDictRE.FindStringSubmatch(res.body); m != nil {
			advertised, perr := strconv.ParseUint(m[1], 10, 32)
			if perr == nil {
				assert.Always(uint32(advertised) != dictID,
					"a dictionary rejection never names the rejected id as its current id",
					map[string]any{"refused_id": dictID, "advertised_current": advertised})
			}
		}
		logf("subscribe: stale dictionary id refused after a rotation (transient)")
		return
	}
	if c.malformed {
		assert.Always(res.status == http.StatusBadRequest,
			"a negative or non-numeric cursor is refused with HTTP 400", details)
		return
	}
	if v1Mode == "both" {
		// Custom zstd + a permessage-deflate offer would double-compress;
		// the server must refuse the combination outright.
		assert.Always(res.status == http.StatusBadRequest,
			"offering both v1 compression schemes is refused with HTTP 400", details)
		return
	}
	if c.timestamp {
		assert.Always(!(res.status == http.StatusBadRequest && strings.Contains(res.body, "cursor too old")),
			"a timestamp cursor is never refused as cursor-too-old", details)
	}
	if !v2 {
		// v1 wire parity: a well-formed cursor never yields a 400. 5xx is
		// allowed (transient server fault); 400 breaks legacy consumers.
		assert.Always(res.status != http.StatusBadRequest,
			"v1 subscribe never refuses a well-formed cursor with HTTP 400", details)
	}
	if v2 && res.status == http.StatusBadRequest && strings.Contains(res.body, "cursor too old") {
		// The rejection body must carry the floor so the client can
		// re-backfill from its last seq.
		assertFloorCarried(res.body, details)
		return
	}
	if res.err != nil || res.conn == nil {
		// Refused or failed for a non-contract reason (e.g. 503 during
		// startup). Transient; nothing further to assert.
		logf("subscribe: connect refused status=%d (transient): %v", res.status, res.err)
		return
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "done")
	res.conn.SetReadLimit(1 << 24)

	// requireHello blocks delivery until an options_update arrives, so a
	// hello connect must always send one; other connects sometimes send
	// one mid-stream to exercise the filter swap.
	if requireHello || pick([]int{0, 0, 0, 1}) == 1 {
		payload := pick([]string{
			`{"type":"options_update","payload":{"wantedCollections":["app.bsky.feed.post","app.bsky.graph.*"]}}`,
			`{"type":"options_update","payload":{}}`,
			`{"type":"options_update","payload":{"maxMessageSizeBytes":700}}`,
		})
		if werr := res.conn.Write(ctx, websocket.MessageText, []byte(payload)); werr != nil {
			logf("subscribe: options_update write failed (transient): %v", werr)
			return
		}
	}

	var decoder *zstd.Decoder
	if dictBlob != nil {
		var derr error
		decoder, derr = zstd.NewReader(nil,
			zstd.WithDecoderDicts(dictBlob),
			zstd.WithDecoderMaxMemory(1<<24))
		if derr != nil {
			logf("subscribe: decoder construction failed: %v", derr)
			return
		}
		defer decoder.Close()
	}

	wantEvents := pick([]int{1, 10, 200})
	var first, prev, got uint64
	for got < uint64(wantEvents) {
		typ, data, err := res.conn.Read(ctx)
		if err != nil {
			logf("subscribe: read ended after %d events (transient): %v", got, err)
			break
		}
		payload := data
		if typ == websocket.MessageBinary {
			if !v2 && v1Mode == "zstd" {
				// v1 custom-zstd frames: the v1 dictionary is embedded
				// server-side and not fetchable over the wire, so drain
				// without decoding. Negotiation coverage is the point.
				got++
				continue
			}
			if decoder == nil {
				assert.Unreachable(
					"a v2 subscriber received a binary frame it did not negotiate", details)
				break
			}
			decoded, derr := decoder.DecodeAll(data, nil)
			assert.Always(derr == nil,
				"every binary frame on a compressed v2 subscribe decodes under the negotiated dictionary",
				map[string]any{"err": fmt.Sprint(derr), "frame_bytes": len(data)})
			if derr != nil {
				break
			}
			assert.Reachable("v2 subscribe delivered a decodable zstd frame", nil)
			payload = decoded
		}
		var ev wireEvent
		if json.Unmarshal(payload, &ev) != nil {
			continue
		}
		if !v2 && ev.Kind != "" {
			// did-marker clause: the server skips resync replacements
			// and #sync markers for v1 parity (errSkipEvent), so a
			// sync-kind frame must never reach a v1 wire.
			assert.Always(ev.Kind != "sync",
				"no sync-kind frame is ever delivered on the v1 wire",
				map[string]any{"kind": ev.Kind, "cursor": ev.Cursor})
		}
		if (filterMode == "exact" || filterMode == "prefix") &&
			(ev.Kind == "account" || ev.Kind == "identity") {
			// DID-level markers must pass collection filters.
			assert.Reachable("a collection-filtered subscriber received a DID-level marker", nil)
		}
		if ev.Cursor == 0 {
			continue
		}
		if first == 0 {
			first = ev.Cursor
			if c.inWindow {
				assert.AlwaysGreaterThanOrEqualTo(first, c.seqVal,
					"replay from an in-window seq cursor starts at or after the cursor", details)
			}
		}
		if prev != 0 {
			// Strictly increasing, not merely non-decreasing: ReadFrom
			// returns entries with Seq >= cursor in seq order and always
			// advances the resume cursor past the last delivered seq
			// (tail.go ReadFrom, replay.go "resumes contiguously"), and
			// the handler disconnects on any non-advancing read — so a
			// duplicate seq within one connection always indicates a
			// serve regression, including across the replay->live
			// handoff. The message predates the upgrade and is kept
			// stable for cross-run comparison.
			assert.AlwaysGreaterThan(ev.Cursor, prev,
				"subscribe frames arrive with non-decreasing seq within a connection", details)
		}
		prev = ev.Cursor
		got++
	}
	if got > 0 {
		assert.Reachable("subscribe driver completed a session with events", nil)
	}
	logf("subscribe: done case=%s events=%d first=%d", c.name, got, first)
}

// runStalledReader connects to v1 at cursor=1 (a >100k-event lag when
// the archive is deep) and drains roughly one frame per second — far
// below the 5 events/s adversarial floor but steady enough that no
// single server write blocks into the 5s frame-write timeout. Sustained
// past the slow window this is exactly what the shed detector exists to
// drop; the SUT-side probe is the success signal, so this command
// asserts nothing and just observes the close.
func runStalledReader(base string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res := dial(ctx, base+"/subscribe?cursor=1")
	if res.err != nil || res.conn == nil {
		logf("stall: connect failed (transient): %v", res.err)
		return
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "done")
	res.conn.SetReadLimit(1 << 24)
	logf("stall: connected at cursor=1; draining slowly")
	start := time.Now()
	var frames int
	// The pace threads a needle. A blocked server write is killed by the
	// 5s frame-write timeout, and kernel buffer space frees only when the
	// client reads — so reads must come more often than every 5s. But
	// each read pulls a ~4 KiB bufio fill (~13 small frames), so reads
	// must come less often than every ~2.6s or the scan rate stays at or
	// above the 5 events/s adversarial floor. One read per 4s lands at
	// roughly 3 events/s: slow enough to be adversarial, fast enough to
	// keep every write under the timeout.
	for time.Since(start) < 100*time.Second {
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		_, _, err := res.conn.Read(rctx)
		rcancel()
		if err != nil {
			logf("stall: connection ended after %d frames in %s: %v", frames, time.Since(start), err)
			return
		}
		frames++
		time.Sleep(4 * time.Second)
	}
	logf("stall: still connected after %d frames in %s (not shed)", frames, time.Since(start))
}

// probeDIDs collects a few distinct DIDs from the live tail so the
// backfill driver can run a DID-selective plan. Returns nil on failure.
func probeDIDs(ctx context.Context, base string) []string {
	res := dial(ctx, base+"/subscribe-v2")
	if res.err != nil || res.conn == nil {
		return nil
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "probe done")
	res.conn.SetReadLimit(1 << 24)
	seen := map[string]bool{}
	var dids []string
	for len(dids) < 5 {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		_, data, err := res.conn.Read(rctx)
		rcancel()
		if err != nil {
			break
		}
		var ev wireEvent
		if json.Unmarshal(data, &ev) != nil || ev.DID == "" || seen[ev.DID] {
			continue
		}
		seen[ev.DID] = true
		dids = append(dids, ev.DID)
	}
	return dids
}

// assertFloorCarried owns the floor-carry contract for every v2
// cursor-too-old rejection this driver observes (single call site so
// the message stays unique; both the menu path and the paired-cursor
// probe route through it).
func assertFloorCarried(body string, details map[string]any) {
	assert.Always(strings.Contains(body, "floor"),
		"a v2 cursor-too-old rejection carries the lookback floor", details)
}

// serverDebugBase is the SUT debug listener as seen from the workload
// container; the paired-cursor restart detector reads
// process_start_time_seconds from it.
const serverDebugBase = "http://jetstream-server:6060"

// scrapeProcessStart reads the SUT's process_start_time_seconds — a
// cheap cross-container restart detector, no shared files needed.
func scrapeProcessStart(ctx context.Context) (float64, bool) {
	expo, ok := scrapeMetrics(ctx, serverDebugBase)
	if !ok {
		return 0, false
	}
	return metricValue(expo, "process_start_time_seconds")
}

// runPairedCursorProbe drives the v1-clamps / v2-rejects asymmetry
// with one below-floor K against both endpoints. The floor was learned
// from a v2 rejection BEFORE these connects; within one process
// lifetime the floor only advances, so first-delivered >= floor is
// race-safe wire-clamp evidence — but a crash-recovery can regress it
// (Q9), so the assert is skipped when process_start_time_seconds
// changed (or could not be read) across the probe.
func runPairedCursorProbe(ctx context.Context, base string, floor uint64, startTS float64, startOK bool) {
	k := floor / 2
	if k < 1 {
		k = 1
	}
	details := map[string]any{"k": k, "floor": floor}
	logf("paired-cursor: floor=%d k=%d", floor, k)

	// v1: the below-floor cursor is silently clamped; the wire evidence
	// is the first delivered seq landing at or above the floor. (The
	// refusal contract — never a 400 — is owned by the menu path.)
	res := dial(ctx, fmt.Sprintf("%s/subscribe?cursor=%d", base, k))
	if res.err != nil || res.conn == nil {
		logf("paired-cursor: v1 connect failed status=%d (transient): %v", res.status, res.err)
	} else {
		first := readFirstSeq(ctx, res.conn)
		_ = res.conn.Close(websocket.StatusNormalClosure, "done")
		endTS, endOK := scrapeProcessStart(ctx)
		switch {
		case first == 0:
			logf("paired-cursor: v1 delivered no event (transient)")
		case !startOK || !endOK || endTS != startTS:
			// Q9 guard: a restart between the floor probe and this read
			// can regress the floor, voiding the comparison.
			logf("paired-cursor: restart detected or start-time scrape failed (startOK=%v endOK=%v); skipping the wire-clamp assert",
				startOK, endOK)
		default:
			assert.AlwaysGreaterThanOrEqualTo(first, floor,
				"a below-floor v1 cursor is clamped on the wire to at or above the floor", details)
		}
	}

	// v2: the same K must be refused with cursor-too-old carrying the
	// floor (the floor-carry assert is shared with the menu path). An
	// ACCEPTED below-floor connect is a violation unless the floor
	// genuinely moved to or below K in the meantime (fresh re-probe).
	res2 := dial(ctx, fmt.Sprintf("%s/subscribe-v2?cursor=%d", base, k))
	accepted := res2.conn != nil
	if accepted {
		_ = res2.conn.Close(websocket.StatusNormalClosure, "done")
	}
	refused := !accepted && res2.status == http.StatusBadRequest && strings.Contains(res2.body, "cursor too old")
	if accepted || refused {
		var freshFloor uint64
		if accepted {
			freshFloor = probeFloor(ctx, base)
		}
		assert.Always(refused || freshFloor <= k,
			"a v2 connect below the lookback floor is refused with cursor-too-old",
			map[string]any{"k": k, "floor": floor, "fresh_floor": freshFloor, "accepted": accepted})
	}
	switch {
	case refused:
		assertFloorCarried(res2.body, map[string]any{"k": k, "floor": floor, "body": res2.body})
	case accepted:
		logf("paired-cursor: v2 accepted below-floor cursor %d; judged against a fresh floor probe", k)
	default:
		logf("paired-cursor: v2 connect not a too-old rejection status=%d (transient): %v", res2.status, res2.err)
	}
}

// readFirstSeq reads frames until one carries a cursor, bounded.
// Returns 0 on any failure (transient).
func readFirstSeq(ctx context.Context, conn *websocket.Conn) uint64 {
	conn.SetReadLimit(1 << 24)
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		_, data, err := conn.Read(rctx)
		if err != nil {
			return 0
		}
		var ev wireEvent
		if json.Unmarshal(data, &ev) == nil && ev.Cursor != 0 {
			return ev.Cursor
		}
	}
}

// ── hello-hold mode ───────────────────────────────────────────────────

// helloHoldPollInterval paces the concurrent floor probes while the
// hello is held. The floor advances one sealed segment per compaction
// force-rotate (~20s), so a few-second cadence samples every step.
const helloHoldPollInterval = 3 * time.Second

// assertHelloPolicy owns the v2 policy clause of
// hello-gated-cursor-never-resumes-below-floor (single call site so the
// message stays unique; the pre-upgrade-refusal pass arm and the
// held-hello delivery arm both route through it). EXPECTED RED on
// current code (Q12): the cursor decision is made before the websocket
// upgrade and never re-made after the hello, so a connect whose hello
// outlives a floor advance is served from below the floor instead of
// being refused. floorHold is the highest floor observed while the
// hello was held; within one process lifetime the floor only advances,
// so first_seq < floorHold proves the delivery-time floor was bypassed
// (restarts void the evaluation before this is called).
func assertHelloPolicy(refused bool, cursor, floorConnect, floorHold, firstSeq uint64, heldMS int64) {
	assert.Always(refused || firstSeq >= floorHold,
		"a hello-gated v2 seq connect is refused pre-upgrade or first delivers at or above the floor at delivery time",
		map[string]any{
			"refused": refused, "cursor": cursor, "floor_at_connect": floorConnect,
			"floor_hold": floorHold, "first_seq": firstSeq, "held_ms": heldMS,
		})
}

// runHelloHold drives one hello-gated v2 session: connect at
// cursor = floor + delta with requireHello=true, hold the hello while
// polling the floor through concurrent probe connects, then send a
// valid empty options_update and judge the first delivered seq. The
// floor probe that chose the cursor ran in the caller; floorConnect is
// its result and startTS the process start time scraped before it.
//
// The 60s driver deadline is structurally too short here — the floor
// lags by the 45s lookback and advances only on the ~20s compaction
// force-rotate, so a hold that crosses one advance runs 30-75s — hence
// the mode's own 120s budget.
func runHelloHold(base string, floorConnect uint64, startTS float64) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// Cursor menu (menu axis): delta above the probed floor. The floor
	// moves in whole-segment steps and a harness segment holds ~1,000
	// seqs (50 commits/s against a 20s force-rotate), so every delta
	// stays inside the first retained segment above the floor and a
	// single floor step passes the cursor: 1 is the just-above-floor
	// boundary, 2 its off-by-one neighbor, 16 and 64 mid-segment depths.
	delta := pick([]uint64{1, 2, 16, 64})
	n := floorConnect + delta
	url := fmt.Sprintf("%s/subscribe-v2?cursor=%d&requireHello=true", base, n)
	logf("hello-hold: floor=%d delta=%d cursor=%d", floorConnect, delta, n)

	connectedAt := time.Now()
	res := dial(ctx, url)
	if res.err != nil || res.conn == nil {
		if res.status == http.StatusBadRequest && strings.Contains(res.body, "cursor too old") {
			// The floor advanced past the cursor between the probe and this
			// connect: the pre-upgrade refusal is the policy clause's pass
			// arm, and the rejection body must carry the floor.
			assertHelloPolicy(true, n, floorConnect, 0, 0, 0)
			assertFloorCarried(res.body, map[string]any{
				"mode": "hello-hold", "cursor": n, "floor_at_connect": floorConnect, "body": res.body,
			})
			logf("hello-hold: refused pre-upgrade with cursor-too-old (pass arm)")
			return
		}
		logf("hello-hold: connect failed status=%d (transient): %v", res.status, res.err)
		return
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "done")
	res.conn.SetReadLimit(1 << 24)

	// Hold the hello. The server sends nothing pre-hello (the pull loop
	// and its ping ticker start only after <-helloCh), so the held
	// connection needs no reads; the floor is watched through separate
	// probe connects. Stop when the floor passes the cursor or the hold
	// budget runs out (the budget leaves ~30s of the mode's deadline for
	// delivery and the tail read). A connection or probe death here is
	// transient: exit clean, no assertion.
	const holdBudget = 90 * time.Second
	floorHold := floorConnect
	for time.Since(connectedAt) < holdBudget && floorHold <= n {
		if !sleepCtx(ctx, helloHoldPollInterval) {
			logf("hello-hold: deadline during the hold (transient)")
			return
		}
		if f, ok := probeFloorOK(ctx, base); ok && f > floorHold {
			floorHold = f
		}
	}
	heldMS := time.Since(connectedAt).Milliseconds()

	// A valid empty options_update payload is a legitimate hello
	// (ParseUpdatePayload accepts it; signalHello fires only on valid
	// payloads).
	if werr := res.conn.Write(ctx, websocket.MessageText,
		[]byte(`{"type":"options_update","payload":{}}`)); werr != nil {
		logf("hello-hold: hello write failed after %dms (transient): %v", heldMS, werr)
		return
	}
	firstSeq := readFirstSeq(ctx, res.conn)
	if firstSeq == 0 {
		logf("hello-hold: no event delivered after the hello (transient)")
		return
	}

	// Q9 restart guard, load-bearing at ~1 kill per 30s of timeline: the
	// floor can regress across a crash-recovery, so any restart between
	// the pre-probe scrape and this one voids every floor comparison
	// above and below. The held connection itself cannot survive a
	// restart (process death is the only connection killer), so a
	// delivered first seq plus an unchanged start time covers the whole
	// attempt.
	endTS, endOK := scrapeProcessStart(ctx)
	if !endOK || endTS != startTS {
		logf("hello-hold: restart detected or start-time scrape failed (endOK=%v); voiding the evaluation", endOK)
		return
	}

	details := map[string]any{
		"cursor": n, "floor_at_connect": floorConnect, "floor_hold": floorHold,
		"first_seq": firstSeq, "held_ms": heldMS,
	}
	if heldMS > helloHoldPollInterval.Milliseconds() {
		assert.Reachable("a hello was held across at least one floor poll before being sent", details)
	}
	// Anti-vacuity: the policy clause only means something when the floor
	// actually passed the held cursor.
	assert.Sometimes(floorHold > n, "the lookback floor advanced past a held hello cursor", details)
	if floorHold > n {
		assertHelloPolicy(false, n, floorConnect, floorHold, firstSeq, heldMS)
	} else {
		logf("hello-hold: floor never passed the held cursor (floor_hold=%d <= cursor=%d); policy clause vacuous", floorHold, n)
	}
	// The client-observable no-hole bound (the full smallest-retained
	// differential is deferred with the reference subscriber R).
	assert.AlwaysGreaterThanOrEqualTo(firstSeq, n,
		"a hello-gated replay first delivers at or above its requested cursor", details)

	// Bounded strictly-increasing tail within the hello session.
	prev := firstSeq
	got := 1
	tctx, tcancel := context.WithTimeout(ctx, 30*time.Second)
	defer tcancel()
	for got < 200 {
		_, data, err := res.conn.Read(tctx)
		if err != nil {
			break
		}
		var ev wireEvent
		if json.Unmarshal(data, &ev) != nil || ev.Cursor == 0 {
			continue
		}
		assert.AlwaysGreaterThan(ev.Cursor, prev,
			"hello-gated session seqs strictly increase after the hello", details)
		prev = ev.Cursor
		got++
	}
	logf("hello-hold: done cursor=%d floor_hold=%d first=%d held_ms=%d events=%d",
		n, floorHold, firstSeq, heldMS, got)
}

// ── backfill driver ───────────────────────────────────────────────────

func runBackfill() {
	// Cutover-focused mode (cutover-seam-monotonic-and-gapless): the
	// 20/45s sessions below are structurally too short to cross a
	// re-backfill seam under Profile B (the floor lags by the 45s
	// lookback), so the seam checks get their own mode with a longer
	// budget. WORKLOAD_FORCE_CUTOVER=1 is a local-verification override
	// only (never set in the Antithesis compose).
	if os.Getenv("WORKLOAD_FORCE_CUTOVER") == "1" || pick([]int{0, 1, 2, 3}) == 0 {
		runCutoverSession()
		return
	}

	deadline := pick([]time.Duration{20 * time.Second, 45 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	base := serverBase()

	opts := []jetstream.Option{jetstream.WithAfterSeq(0)}
	// 1-in-4 rather than the original 1-in-2: a BackfillOnly session can
	// never cut over, and the cutover seam is where this driver's newest
	// coverage lives.
	backfillOnly := pick([]int{0, 1, 2, 3}) == 0
	if backfillOnly {
		opts = append(opts, jetstream.WithBackfillOnly())
	}
	// Menu axis: batch size boundaries around the server read batch
	// (1024) plus the minimum.
	opts = append(opts, jetstream.WithBatchSize(pick([]int{1, 16, 1023, 1024, 1025})))
	// A collection filter makes planBackfill return block ranges instead
	// of whole segments, which is the only path that drives getBlock.
	// The collections are the ones the simulator generates.
	filtered := false
	switch pick([]string{"none", "none", "one", "two", "dids", "dids"}) {
	case "one":
		filtered = true
		opts = append(opts, jetstream.WithCollections([]string{
			pick([]string{"app.bsky.feed.post", "app.bsky.feed.like", "app.bsky.graph.follow"}),
		}))
	case "two":
		filtered = true
		opts = append(opts, jetstream.WithCollections([]string{"app.bsky.feed.post", "app.bsky.feed.like"}))
	case "dids":
		// A DID filter (a handful of ~200 sim accounts) is sparse enough
		// that planBackfill drops below the whole-segment density
		// threshold and returns block ranges — the only plan shape that
		// makes the client call getBlock. Collection filters (1-2 of 3
		// collections) never get near the threshold.
		if dids := probeDIDs(ctx, base); len(dids) > 0 {
			filtered = true
			opts = append(opts, jetstream.WithDIDs(dids[:1+int(random.GetRandom()%uint64(len(dids)))]))
		}
	}
	if pick([]bool{true, false}) {
		opts = append(opts, jetstream.WithZstdCompression())
	}

	client, err := jetstream.Subscribe(base, opts...)
	if err != nil {
		logf("backfill: subscribe construction failed (transient): %v", err)
		return
	}
	defer func() { _ = client.Close() }()

	var prev, batches, events, recoverable, fatal, reconnects uint64
	reconnectPending := false
	dictRejectedReconnect := false
	for batch, berr := range client.Events(ctx) {
		if berr != nil {
			// Never swallow silently: the recoverable class includes
			// per-frame decode failures — the documented worst-case
			// symptom of a server serving undecodable data — and the
			// fatal class ends the stream. Both are surfaced as
			// reachability signals and logged (bounded); neither is an
			// Always yet, because fault injection makes recoverable
			// errors routine and a fatal can be a legitimate ctx end.
			if errors.Is(berr, jetstream.ErrFatal) {
				fatal++
				logf("backfill: FATAL client error: %v", berr)
				assert.Reachable("backfill client aborted with a fatal error",
					map[string]any{"err": fmt.Sprint(berr)})
			} else {
				recoverable++
				// An in-session live-tail reconnect is observable: the
				// client surfaces it as a recoverable "live tail
				// reconnecting" error (internal/client/live.go Run). A
				// dictionary-rotation reconnect additionally wraps
				// errLiveDictRejected ("live zstd dictionary rejected").
				if strings.Contains(fmt.Sprint(berr), "live tail reconnecting") {
					reconnects++
					reconnectPending = true
					// Matched on the PINNED server marker (cross-package
					// contract test), which flows through the wrapped
					// error chain — not on internal error wording.
					if strings.Contains(fmt.Sprint(berr), "unknown zstd dictionary id") {
						dictRejectedReconnect = true
					}
				}
				if recoverable <= 5 {
					logf("backfill: recoverable client error: %v", berr)
				}
				assert.Reachable("backfill client surfaced a recoverable error",
					map[string]any{"err": fmt.Sprint(berr)})
			}
			continue
		}
		last := batch.LastCursor()
		if last == 0 {
			continue
		}
		if prev != 0 {
			assert.AlwaysGreaterThanOrEqualTo(last, prev,
				"backfill batch cursors never decrease within a session",
				map[string]any{"prev": prev, "last": last, "batches": batches})
		}
		if reconnectPending {
			// Rotation-crossing client-observable bound: the live tail
			// resumes each reconnect at lastSeq (live.go subscribeURL)
			// and dedups the at-least-once overlap, so the first batch
			// after an in-session reconnect — dictionary rotation
			// included — must never regress below what was already
			// delivered. Deliberately NOT a no-gap/density claim:
			// compaction makes gaps legitimate. The full retained-events
			// no-loss clause needs stage-4 ground truth. Guarded on
			// prev != 0 like the sibling assert: a reconnect before any
			// delivered batch leaves no bound to check.
			if prev != 0 {
				assert.AlwaysGreaterThanOrEqualTo(last, prev,
					"a thick-client session never observes a cursor regression across an in-session reconnect",
					map[string]any{
						"after_dict_rejection": dictRejectedReconnect,
						"reconnects":           reconnects,
						"batches":              batches,
					})
			}
			reconnectPending = false
			dictRejectedReconnect = false
		}
		prev = last
		batches++
		events += uint64(len(batch.Events()))
	}

	stats := client.Stats()
	if events > 0 {
		assert.Reachable("backfill client received archive events", nil)
	}
	if events > 0 && filtered {
		assert.Reachable("a filtered backfill delivered events", nil)
	}
	if stats.Pages > 0 && stats.ResidualGap == 0 && stats.PlannedThrough == stats.SealedTip {
		assert.Reachable("backfill client completed an archive sweep", nil)
	}
	if stats.RebackfillCycles > 0 {
		assert.Reachable("backfill client ran a too-old re-backfill cycle", nil)
	}
	logf("backfill: done batches=%d events=%d recoverable_errs=%d fatal_errs=%d stats=%+v",
		batches, events, recoverable, fatal, stats)
}

// ── cutover-seam mode ─────────────────────────────────────────────────

// runCutoverSession drives the full backfill→live path (WithAfterSeq(0),
// never WithBackfillOnly) and checks the cutover-seam contract on the
// public API stream: seqs strictly increasing across the cutover and
// every §14 re-backfill seam, and every commit carrying a non-empty rev
// — the two CheckStructuralInvariants clauses restated stream-wise,
// because a sweep is 10^5-10^6 events and must never be accumulated.
// Per-DID rev monotonicity is deliberately absent: a re-backfill cycle
// is a replay, and the oracle's own doc restricts that checker to
// non-replayed streams.
//
// The engine-branch observations (max() resume branch, seam flush,
// stall budget) live as dst probes inside internal/client, which this
// session's thick client links; the existing "backfill client ran a
// too-old re-backfill cycle" Reachable and the SUT-side planBackfill
// pagination probe already cover the remaining anti-vacuity clauses.
func runCutoverSession() {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	base := serverBase()

	opts := []jetstream.Option{jetstream.WithAfterSeq(0)}
	// Menu axis: batch sizes around the client batcher default (64) plus
	// the minimum. A partially-filled batch at the moment of a too-old
	// rejection is what arms the seam flush (engine hazard 2), and small
	// sizes leave partial batches more often.
	opts = append(opts, jetstream.WithBatchSize(pick([]int{1, 16, 63, 64, 65})))
	if pick([]bool{true, false}) {
		opts = append(opts, jetstream.WithZstdCompression())
	}

	client, err := jetstream.Subscribe(base, opts...)
	if err != nil {
		logf("cutover: subscribe construction failed (transient): %v", err)
		return
	}
	defer func() { _ = client.Close() }()

	// Bounded state only: the previous seq, counters, and the first
	// violation of each clause. The assertion evaluates once per batch
	// rather than per event so a million-event sweep does not build a
	// million details maps.
	var prev, events, batches, recoverable, fatalErrs uint64
	seamCrossed := false
	for batch, berr := range client.Events(ctx) {
		if berr != nil {
			// Transient under fault injection (kills run ~700-1000/hour);
			// the client recovers in place, so log bounded and keep
			// iterating. A fatal ends the iterator on its own; the stall
			// budget probe inside the engine owns that signal.
			if errors.Is(berr, jetstream.ErrFatal) {
				fatalErrs++
				logf("cutover: fatal client error: %v", berr)
			} else {
				recoverable++
				if recoverable <= 5 {
					logf("cutover: recoverable client error: %v", berr)
				}
			}
			continue
		}
		evs := batch.Events()
		if len(evs) == 0 {
			continue
		}
		var violKind, violDID, violEventKind string
		var violPrev, violSeq, emptyRevSeq uint64
		for i := range evs {
			ev := &evs[i]
			if prev != 0 && ev.Seq <= prev && violKind == "" {
				violKind, violPrev, violSeq = "regression", prev, ev.Seq
				if ev.Seq == prev {
					violKind = "duplicate"
				}
				violDID, violEventKind = ev.DID, string(ev.Kind)
			}
			if ev.Seq > prev {
				prev = ev.Seq
			}
			if ev.Kind == jetstream.KindCommit && emptyRevSeq == 0 &&
				(ev.Commit == nil || ev.Commit.Rev == "") {
				emptyRevSeq = ev.Seq
			}
		}
		batches++
		events += uint64(len(evs))
		stats := client.Stats()
		assert.Always(violKind == "",
			"the cutover-mode client emits strictly increasing seqs across cutover and re-backfill seams",
			map[string]any{
				"kind": violKind, "prev": violPrev, "seq": violSeq,
				"did": violDID, "event_kind": violEventKind,
				"batch_first": evs[0].Seq, "batch_last": batch.LastCursor(),
				"rebackfill_cycles": stats.RebackfillCycles, "batches": batches, "events": events,
			})
		assert.Always(emptyRevSeq == 0,
			"a cutover-mode commit event always carries a non-empty rev",
			map[string]any{"seq": emptyRevSeq, "batches": batches})
		// The live region begins past the sealed tip once a sweep has
		// converged (the Stats() idiom the plain driver uses for its
		// sweep-completed Reachable).
		if !seamCrossed && stats.Pages > 0 && stats.ResidualGap == 0 &&
			stats.PlannedThrough == stats.SealedTip && batch.LastCursor() > stats.SealedTip {
			// sealed_tip in the details matters at triage: a bootstrap-empty
			// archive fires this with SealedTip == 0, so proving the real
			// seam needs at least one firing with sealed_tip > 0.
			seamCrossed = true
			assert.Reachable("cutover mode crossed the backfill-to-live seam",
				map[string]any{
					"sealed_tip": stats.SealedTip, "planned_through": stats.PlannedThrough,
					"last": batch.LastCursor(),
				})
		}
	}
	finalStats := client.Stats()
	// The mode's own anti-vacuity marker: the plain driver's re-backfill
	// Reachable is starved by the same short-session argument that
	// motivates this mode, and cycles concentrate here.
	if finalStats.RebackfillCycles > 0 {
		assert.Reachable("a cutover-mode session completed a too-old re-backfill cycle",
			map[string]any{"cycles": finalStats.RebackfillCycles, "events": events})
	}
	logf("cutover: done batches=%d events=%d recoverable_errs=%d fatal_errs=%d seam_crossed=%v stats=%+v",
		batches, events, recoverable, fatalErrs, seamCrossed, finalStats)
}

// ── egress driver ─────────────────────────────────────────────────────

// runEgress exercises the raw archive-download surface the thick client
// does not reach: listSegments and a whole-file (rangeless) getSegment.
// The thick client's striped downloads are always ranged, so without
// this command the getSegment whole-file path stays unreached.
func runEgress() {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	base := serverBase()

	segs, err := listAdvertisedSegments(ctx, base)
	if err != nil {
		logf("egress: listSegments failed (transient): %v", err)
		return
	}
	if len(segs) == 0 {
		logf("egress: no sealed segments listed yet")
		return
	}
	assert.Reachable("egress driver listed sealed segments", nil)

	seg := pick(segs)
	name := seg.Name
	// Menu axis: whole-file download, single byte range, or the
	// two-part If-Range stitch (the server-side range contract).
	mode := pick([]string{"whole", "whole", "ranged", "twopart", "twopart"})
	if mode == "twopart" {
		runRangeContract(ctx, base, seg)
	} else {
		ranged := mode == "ranged"
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet,
			base+"/xrpc/network.bsky.jetstream.getSegment?name="+neturl.QueryEscape(name), nil)
		if rerr != nil {
			return
		}
		if ranged {
			// Menu axis: range boundaries — first byte, first KiB, a tail
			// from a mid offset.
			req.Header.Set("Range", pick([]string{"bytes=0-0", "bytes=0-1023", "bytes=4096-"}))
		}
		dresp, derr := http.DefaultClient.Do(req)
		if derr != nil {
			logf("egress: getSegment failed (transient): %v", derr)
			return
		}
		var n int64
		var bodyHead string
		if dresp.StatusCode == http.StatusOK || dresp.StatusCode == http.StatusPartialContent {
			n, _ = io.Copy(io.Discard, dresp.Body)
		} else {
			b, _ := io.ReadAll(io.LimitReader(dresp.Body, 4096))
			bodyHead = string(b)
		}
		_ = dresp.Body.Close()
		logf("egress: getSegment name=%s ranged=%v status=%d bytes=%d", name, ranged, dresp.StatusCode, n)
		// The listed→served status contract, judged from the thin-client
		// vantage this property is specified for: fault-exposed, where the
		// rename→refresh and restart windows are actually sampled (the
		// quiet durability check samples the same contract only inside its
		// fault-quiet span).
		checkSegmentServable(ctx, base, name, dresp.StatusCode, bodyHead, nil)
		if dresp.StatusCode == http.StatusOK && !ranged {
			assert.Reachable("egress driver downloaded a whole segment", nil)
		}
		if dresp.StatusCode == http.StatusPartialContent {
			assert.Reachable("egress driver downloaded a segment byte range", nil)
		}
	}

	// Negative-path probes: an unadvertised segment name and a
	// mismatched dictionary id must both be refused.
	if pick([]bool{true, false}) {
		if nresp, nerr := http.Get(base + "/xrpc/network.bsky.jetstream.getSegment?name=seg_4294967295.jss"); nerr == nil {
			_, _ = io.Copy(io.Discard, nresp.Body)
			_ = nresp.Body.Close()
			assert.Always(nresp.StatusCode != http.StatusOK,
				"an unadvertised segment name is never served", map[string]any{"status": nresp.StatusCode})
		}
	}
	if pick([]bool{true, false}) {
		if nresp, nerr := http.Get(base + "/xrpc/network.bsky.jetstream.getZstdDictionary?id=999999999"); nerr == nil {
			_, _ = io.Copy(io.Discard, nresp.Body)
			_ = nresp.Body.Close()
			assert.Always(nresp.StatusCode != http.StatusOK,
				"a mismatched dictionary id is never served", map[string]any{"status": nresp.StatusCode})
		}
	}
}

// ── egress range contract ─────────────────────────────────────────────

type rangeOutcome int

const (
	rangeDone rangeOutcome = iota
	rangeRetrySmaller
	rangeRestartFull
)

// rangeResponse captures one ranged getSegment response.
type rangeResponse struct {
	status   int
	etag     string
	body     []byte
	bodyHead string
	err      error
}

// fetchSegmentRange issues one Range request, optionally conditioned
// with If-Range, and reads the body up to cap bytes on 200/206.
func fetchSegmentRange(ctx context.Context, base, name, rangeSpec, ifRange string, bodyCap int64) rangeResponse {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/xrpc/network.bsky.jetstream.getSegment?name="+neturl.QueryEscape(name), nil)
	if err != nil {
		return rangeResponse{err: err}
	}
	req.Header.Set("Range", rangeSpec)
	if ifRange != "" {
		req.Header.Set("If-Range", ifRange)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return rangeResponse{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	r := rangeResponse{status: resp.StatusCode, etag: resp.Header.Get("ETag")}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, bodyCap+1))
		if rerr != nil {
			return rangeResponse{status: resp.StatusCode, etag: r.etag, err: rerr}
		}
		if int64(len(data)) > bodyCap {
			// Never silently truncate into the checksum comparison: an
			// over-cap body is classified transient via the err field.
			return rangeResponse{status: resp.StatusCode, etag: r.etag,
				err: fmt.Errorf("range body exceeds the %d byte cap", bodyCap)}
		}
		r.body = data
	} else {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		r.bodyHead = string(b)
	}
	return r
}

// runRangeContract checks the server-side range contract
// (ranged-download-never-splices-generations): a resuming ranged
// download conditioned on an ETag must never splice two file
// generations. Part 0 captures the ETag; part 1 resumes with it as
// If-Range. Exactly three outcomes are permitted on part 1 — a 206
// under the same ETag (safe stitch), a 200 full body (generation
// changed and ServeContent correctly ignored the Range), or a
// transient refusal. A 206 whose ETag differs from the If-Range
// condition is the violation. On a generation change the download
// restarts once with a fresh full GET, judged only for servability.
func runRangeContract(ctx context.Context, base string, seg advertisedSegment) {
	p := seg.SizeBytes / 2
	if p < 1 {
		p = 1
	}
	for attempt := 0; attempt < 2; attempt++ {
		switch rangeContractOnce(ctx, base, seg, p) {
		case rangeDone:
			return
		case rangeRetrySmaller:
			// 416: the split landed outside the current generation (a
			// rewrite shrank the file mid-flight). One retry at the
			// smallest split, then give up.
			p = 1
		case rangeRestartFull:
			data, status, bodyHead, derr := downloadSegment(ctx, base, seg.Name, seg.SizeBytes*4+(1<<20))
			_ = data
			checkSegmentServable(ctx, base, seg.Name, status, bodyHead, derr)
			logf("egress: range restart full GET %s status=%d", seg.Name, status)
			return
		}
	}
	logf("egress: range contract on %s gave up after a repeated 416", seg.Name)
}

func rangeContractOnce(ctx context.Context, base string, seg advertisedSegment, p int64) rangeOutcome {
	bodyCap := seg.SizeBytes*4 + (1 << 20)
	part0 := fetchSegmentRange(ctx, base, seg.Name, fmt.Sprintf("bytes=0-%d", p-1), "", bodyCap)
	if sv := checkSegmentServable(ctx, base, seg.Name, part0.status, part0.bodyHead, part0.err); sv != serveOK {
		logf("egress: range part 0 of %s not servable status=%d err=%v; skipping", seg.Name, part0.status, part0.err)
		return rangeDone
	}
	if part0.status == http.StatusRequestedRangeNotSatisfiable {
		return rangeRetrySmaller
	}
	if part0.status != http.StatusPartialContent || part0.etag == "" {
		logf("egress: range part 0 of %s answered status=%d etag=%q; nothing to stitch", seg.Name, part0.status, part0.etag)
		return rangeDone
	}
	etag := part0.etag

	// Jittered inter-part gap: against a ~20s compaction cycle a
	// milliseconds-apart pair would almost never observe a generation
	// change, so the changed-generation arm would stay theoretical.
	if gap := pick([]int{0, 5, 12, 25}); gap > 0 {
		logf("egress: sleeping %ds between range parts", gap)
		if !sleepCtx(ctx, time.Duration(gap)*time.Second) {
			return rangeDone
		}
	}

	part1 := fetchSegmentRange(ctx, base, seg.Name, fmt.Sprintf("bytes=%d-", p), etag, bodyCap)
	if sv := checkSegmentServable(ctx, base, seg.Name, part1.status, part1.bodyHead, part1.err); sv != serveOK {
		logf("egress: range part 1 of %s not servable status=%d err=%v; skipping", seg.Name, part1.status, part1.err)
		return rangeDone
	}
	details := map[string]any{
		"name": seg.Name, "split": p,
		"part0_etag": etag, "part1_etag": part1.etag, "part1_status": part1.status,
	}
	if part1.status == http.StatusRequestedRangeNotSatisfiable {
		return rangeRetrySmaller
	}
	if part1.status == http.StatusPartialContent {
		// The one forbidden shape: a 206 crossing generations.
		assert.Always(part1.etag == etag,
			"a ranged getSegment response is never a 206 whose ETag differs from its If-Range condition", details)
	}
	if part1.status == http.StatusOK ||
		(part1.status == http.StatusPartialContent && part1.etag != etag) {
		// The generation changed under the download; the partial must
		// be discarded and the download restarted.
		assert.Reachable("a segment generation changed under an active ranged download", details)
		return rangeRestartFull
	}
	if part1.status != http.StatusPartialContent {
		return rangeDone
	}

	// Both parts are 206 under one ETag: reassemble and verify the
	// bytes carry the checksum the ETag advertised. NOT a bare header
	// parse — the checksum FIELD lives in part 0 and would agree with
	// the ETag tautologically. sealedChecksumHex re-hashes the metadata
	// region and decodes every block (segment.Open +
	// VerifySealedMetadata), and the footer bytes come from part 1, so
	// a same-ETag head/tail splice is caught.
	assembled := append(append([]byte(nil), part0.body...), part1.body...)
	wantChecksum := strings.Trim(etag, `"`)
	gotChecksum, herr := sealedChecksumHex(assembled)
	details["assembled_bytes"] = len(assembled)
	details["parse_err"] = fmt.Sprint(herr)
	details["assembled_checksum"] = gotChecksum
	assert.Always(herr == nil && gotChecksum == wantChecksum,
		"a reassembled ranged download parses with the checksum its ETag advertised", details)
	logf("egress: two-part stitch of %s split=%d etag=%s checksum_ok=%v",
		seg.Name, p, etag, herr == nil && gotChecksum == wantChecksum)
	return rangeDone
}

// ── quiet windows and the kill ledger ─────────────────────────────────

// Same-container coordination files for the anytime_ commands that run
// inside the jetstream container. A marker file (rather than a shared
// volume) keeps the fault domains decoupled: only commands in this
// container read or write it.
const (
	harnessDir          = "/var/antithesis-harness"
	quietUntilPath      = harnessDir + "/quiet-until"
	killLedgerPath      = harnessDir + "/kill-ledger.jsonl"
	ingestWatermarkPath = harnessDir + "/ingest-watermark"
	// dictBMarkerPath selects which jetstream binary the container's
	// entry script execs at (re)start: present = jetstream-dictb (the
	// patched dictionary ID), absent = stock jetstream. Q19 rotation.
	dictBMarkerPath = harnessDir + "/dict-b"
	// flipBackPath arms the entry script's A->B->A double-flip relay:
	// it holds the flip-back delay in seconds and is consumed by the
	// restarted container (see jetstream-entry.sh).
	flipBackPath = harnessDir + "/flip-back"
)

// requestQuietWindow asks the Antithesis platform to pause fault
// injection for the given number of seconds by exec'ing the binary
// named in ANTITHESIS_STOP_FAULTS with the duration as its argument.
// requested reports that the platform granted the window — the only
// case in which the fault-quiet probe may fire. proceed reports
// whether the caller may verify at all: false only when the platform
// was asked and refused, because verifying unprotected is exactly the
// false-positive source the quiet window exists to remove. Outside
// Antithesis the variable is unset: no platform faults exist, so
// verification proceeds without a request.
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

// writeHarnessFile atomically publishes a coordination file (temp file
// + rename in the same directory), so a concurrent reader never sees a
// partially written value.
func writeHarnessFile(path string, data []byte) error {
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(harnessDir, filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	if _, werr := tmp.Write(data); werr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return werr
	}
	if cerr := tmp.Close(); cerr != nil {
		_ = os.Remove(tmp.Name())
		return cerr
	}
	return os.Rename(tmp.Name(), path)
}

// writeQuietMarker atomically publishes the kill-suppression marker so
// a concurrent anytime_kill_jetstream never reads a partial value.
func writeQuietMarker(untilUnix int64) error {
	return writeHarnessFile(quietUntilPath, fmt.Appendf(nil, "%d", untilUnix))
}

// ingestWatermark is the persisted last-observed ingest position:
// every quiet check that observes next_seq advancement rewrites it,
// so a wedge can be judged across checks rather than inside one
// protected span (fault residue outlives a single window).
type ingestWatermark struct {
	NextSeq uint64 `json:"next_seq"`
	UnixTS  int64  `json:"unix_ts"`
}

func readIngestWatermark() (ingestWatermark, bool) {
	b, err := os.ReadFile(ingestWatermarkPath)
	if err != nil {
		return ingestWatermark{}, false
	}
	var w ingestWatermark
	if json.Unmarshal(b, &w) != nil || w.NextSeq == 0 || w.UnixTS == 0 {
		return ingestWatermark{}, false
	}
	return w, true
}

func writeIngestWatermark(w ingestWatermark) {
	b, err := json.Marshal(w)
	if err == nil {
		err = writeHarnessFile(ingestWatermarkPath, b)
	}
	if err != nil {
		logf("durability: ingest watermark write failed: %v", err)
	}
}

// quietUntilUnix reads the quiet-until marker. Returns 0 when the
// marker is absent or unparseable (no quiet window in effect).
func quietUntilUnix() int64 {
	b, err := os.ReadFile(quietUntilPath)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// killRecord is one line of the kill ledger: ground truth for restart
// accounting (every supervisor restart should trace back to a line
// here or to a platform fault). Each line records an ATTEMPTED signal
// and is appended before the signal is sent, so the ledger write
// always precedes the restart it explains.
type killRecord struct {
	UnixTS int64  `json:"unix_ts"`
	Signal string `json:"signal"`
	PIDs   []int  `json:"pids"`
	// Flip marks a dictionary-rotation kill and carries its direction
	// ("A->B" / "B->A"); empty for plain kills.
	Flip string `json:"flip,omitempty"`
}

func appendKillLedger(rec killRecord) error {
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(killLedgerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

// appendKillLedgerAttempt appends one attempted-signal line and owns
// the ledger Reachable (single call site, shared by the kill and flip
// commands). Called BEFORE signaling: a restart must never precede its
// ledger line.
func appendKillLedgerAttempt(rec killRecord) {
	if err := appendKillLedger(rec); err != nil {
		logf("ledger append failed: %v", err)
		return
	}
	assert.Reachable("the kill ledger recorded a signal", nil)
}

// ── DIY node fault ────────────────────────────────────────────────────

// runKillJetstream is the anytime_ DIY node fault. It ships in the
// jetstream container's test template and signals the jetstream
// process directly: mostly SIGKILL for the crash-recovery arms,
// sometimes SIGTERM for the graceful-shutdown surface. jetstream is
// the container's main process under `restart: always`, so a kill
// exits the container (137 for SIGKILL, 0 for a clean SIGTERM — any
// other code is flagged natively by Antithesis) and compose restarts
// it; the container does not survive the signal, and neither does
// this command process.
func runKillJetstream() {
	// WORKLOAD_FORCE_KILL_SIGNAL=TERM|KILL is a LOCAL-VERIFICATION
	// override only (never set in the Antithesis compose): it bypasses
	// the dice gate and forces the signal arm so both arms are testable
	// deterministically. Quiet-window suppression stays active.
	force := os.Getenv("WORKLOAD_FORCE_KILL_SIGNAL")
	// Quiet-window suppression (correction C5): the durability check
	// pauses platform faults, but this command is not a platform fault —
	// without this check a self-inflicted restart inside the window
	// would break "a restart in the window is self-inflicted".
	if until := quietUntilUnix(); until > time.Now().Unix() {
		logf("kill suppressed by quiet window (until unix %d)", until)
		return
	}
	// Dice gate, deliberately NOT a time-based floor. The run-5 vs
	// stage-1-gate comparison showed unthrottled kills (~4,000/hour,
	// one per ~30s of timeline) roughly HALVE client progress, so the
	// AVERAGE rate must come down — but a clock floor would also forbid
	// kill clusters (back-to-back kills, kill-during-recovery), which
	// are exactly the schedules worth fuzzing. A 1-in-4 draw through
	// SDK randomness brings the expected rate to the empirically-good
	// level while leaving dense-kill timelines reachable and steerable
	// by the explorer.
	if force == "" && pick([]int{0, 1, 2, 3}) != 0 {
		logf("kill skipped this draw")
		return
	}
	pids := findJetstreamPIDs()
	if len(pids) == 0 {
		logf("kill: no jetstream process in this container; nothing to do")
		return
	}
	sig, name := syscall.SIGKILL, "SIGKILL"
	switch {
	case force == "TERM":
		sig, name = syscall.SIGTERM, "SIGTERM"
	case force == "KILL":
		// forced SIGKILL
	case pick([]int{0, 0, 0, 1}) == 1:
		sig, name = syscall.SIGTERM, "SIGTERM"
	}
	// Ledger, log, and probes all fire BEFORE the signal. jetstream is
	// the container's main process under `restart: always`: a SIGKILL
	// takes the container — and this command process — down with it, so
	// anything sequenced after the signal may never run. Both probes
	// therefore carry attempted semantics, matching the ledger.
	appendKillLedgerAttempt(killRecord{UnixTS: time.Now().Unix(), Signal: name, PIDs: pids})
	logf("kill: sending %s to jetstream pid(s) %v", name, pids)
	assert.Reachable("the kill command signalled the jetstream process",
		map[string]any{"signal": name})
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil {
			logf("kill: %s pid %d failed: %v", name, pid, err)
		}
	}
	if sig == syscall.SIGTERM {
		// Only the TERM arm polls: the KILL arm (the dice-gated common
		// path) returns immediately as before.
		watchTermShutdownBudget(pids)
	}
}

// watchTermShutdownBudget judges a SIGTERM'd jetstream against a
// generous shutdown budget: 45s = 3x the worst-case graceful path
// (5s shutdown-timeout + 10s client-drain-timeout defaults in
// cmd/jetstream/main.go). Pause-safe by construction: it only ever
// judges "observed still alive after the budget elapsed on this
// checker's own clock" and never infers an exit time. On the pass
// path the process exit stops the container (jetstream is the main
// process under restart: always) and takes this checker with it
// before the poll completes — so the assert usually fires only on the
// violation side, and that asymmetry is intentional.
func watchTermShutdownBudget(pids []int) {
	const budget = 45 * time.Second
	start := time.Now()
	alive := true
	for time.Since(start) < budget {
		if !anyAlive(pids) {
			alive = false
			break
		}
		time.Sleep(time.Second)
	}
	assert.Always(!alive, "a SIGTERM'd jetstream exits within the shutdown budget",
		map[string]any{
			"elapsed_seconds": int(time.Since(start).Seconds()),
			"budget_seconds":  int(budget / time.Second),
			"pids":            pids,
		})
	if alive {
		logf("kill: jetstream still alive %s after SIGTERM (budget exceeded)", time.Since(start))
	} else {
		logf("kill: jetstream exited %s after SIGTERM", time.Since(start))
	}
}

// jetstreamComm reports whether a /proc comm value names a jetstream
// server binary. Both names matter since dictionary rotation (Q19):
// the entry script execs either the stock binary (comm "jetstream") or
// the patched-dictionary one (comm "jetstream-dictb" — 15 chars, so it
// fits TASK_COMM_LEN untruncated but does NOT equal "jetstream").
func jetstreamComm(comm string) bool {
	return comm == "jetstream" || comm == "jetstream-dictb"
}

// anyAlive reports whether any of the pids is still a live jetstream
// process. It reads /proc/<pid>/stat rather than comm existence: a
// zombie (state Z, exited but unreaped) must count as exited — the
// process is done shutting down; reaping is the init process's job.
// The comm match guards against pid reuse.
func anyAlive(pids []int) bool {
	for _, pid := range pids {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(b)
		open := strings.IndexByte(s, '(')
		closeParen := strings.LastIndexByte(s, ')')
		if open < 0 || closeParen < open {
			continue
		}
		if !jetstreamComm(s[open+1 : closeParen]) {
			continue // pid reused by another process
		}
		fields := strings.Fields(s[closeParen+1:])
		if len(fields) > 0 && fields[0] != "Z" {
			return true
		}
	}
	return false
}

// findJetstreamPIDs returns the PIDs of the running jetstream server
// process (either binary; see jetstreamComm).
func findJetstreamPIDs() []int {
	matches, _ := filepath.Glob("/proc/[0-9]*/comm")
	var pids []int
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil || !jetstreamComm(strings.TrimSpace(string(b))) {
			continue
		}
		var pid int
		if _, err := fmt.Sscanf(m, "/proc/%d/comm", &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// ── dictionary rotation fault (Q19) ───────────────────────────────────

// runFlipDictionary rotates the /subscribe-v2 dictionary: toggle the
// dict-b marker and SIGKILL jetstream so the restarted container's
// entry script execs the other binary — identical compression content
// under a different dictionary ID (the bytes-4-8 patch). Every live
// compressed consumer is then refused with the rotation 400 and must
// refetch (refreshDict), which is what reaches the client recovery
// arms this stage targets.
//
// A rare sub-draw arms the A->B->A double flip. This command cannot
// outlive its own SIGKILL (jetstream is the container main process),
// so the second phase — serve the flipped dictionary for a few
// seconds, flip back, kill again — is executed by the restarted
// container's entry script, which consumes the flip-back intent file
// written here. The double flip is the race that can land a client's
// dictionary refetch on the id it was just rejected with (or on a
// dead socket mid-restart), taking the shed-compression arm.
//
// Rotation-cadence menu (shape axis): 1-in-8 dice gate — rarer than
// kills, since every rotation churns ALL compressed consumers at once
// — with a 1-in-4 double sub-draw and a flip-back delay drawn from
// {2,3,4}s.
func runFlipDictionary() {
	// WORKLOAD_FORCE_FLIP=1|double: LOCAL-VERIFICATION override only
	// (never set in the Antithesis compose); bypasses the dice gate and
	// forces the single or double variant. Quiet suppression stays on.
	force := os.Getenv("WORKLOAD_FORCE_FLIP")
	// Quiet-window suppression (correction C5), exactly like the kill
	// command: a rotation restart inside a quiet window would be a
	// self-inflicted fault the window promised to exclude.
	if until := quietUntilUnix(); until > time.Now().Unix() {
		logf("flip suppressed by quiet window (until unix %d)", until)
		return
	}
	if force == "" && pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) != 0 {
		logf("flip skipped this draw")
		return
	}
	pids := findJetstreamPIDs()
	if len(pids) == 0 {
		logf("flip: no jetstream process in this container; nothing to do")
		return
	}

	direction := "A->B"
	if _, err := os.Stat(dictBMarkerPath); err == nil {
		if err := os.Remove(dictBMarkerPath); err != nil {
			logf("flip: marker remove failed: %v; aborting without a kill", err)
			return
		}
		direction = "B->A"
	} else if err := writeHarnessFile(dictBMarkerPath, []byte("1")); err != nil {
		logf("flip: marker create failed: %v; aborting without a kill", err)
		return
	}

	// Armed only AFTER the marker toggle succeeded: an abort above must
	// never leave an orphan intent that an unrelated later restart
	// would execute as a surprise rotation.
	double := force == "double" || (force == "" && pick([]int{0, 1, 2, 3}) == 0)
	if double {
		delay := pick([]int{2, 3, 4})
		if err := writeHarnessFile(flipBackPath, fmt.Appendf(nil, "%d", delay)); err != nil {
			logf("flip: arming the double-flip relay failed: %v (continuing as a single flip)", err)
			double = false
		} else {
			logf("flip: double-flip armed (flip back after %ds on the other dictionary)", delay)
		}
	}

	// Ledger, log, and probe fire BEFORE the signal (attempted
	// semantics, same as the kill command): the SIGKILL takes the
	// container — and this command process — down with it.
	appendKillLedgerAttempt(killRecord{UnixTS: time.Now().Unix(), Signal: "SIGKILL", PIDs: pids, Flip: direction})
	logf("flip: rotated dictionary %s (double=%v); sending SIGKILL to jetstream pid(s) %v", direction, double, pids)
	assert.Reachable("the dictionary flip command rotated the dictionary",
		map[string]any{"direction": direction, "double": double})
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			logf("flip: SIGKILL pid %d failed: %v", pid, err)
		}
	}
}

// ── quiet-window durability check ─────────────────────────────────────

// runQuietDurabilityCheck implements the client-observable clause of
// durable-metadata-never-ahead-of-segment-data plus the byte-level
// form of advertised-segment-always-servable: inside a fault-quiet
// window, every advertised segment must download with an advertised
// size and checksum. It runs inside the jetstream container (same
// template as anytime_kill_jetstream) so kill suppression is a
// same-container marker file, and it talks to the server over
// localhost.
//
// Protection arithmetic: a first marker covers the readiness wait, so
// self-inflicted kills are suppressed while a restart in progress is
// waited out; the platform quiet window is requested only AFTER the
// server is steady, sized to the verification budget, and the marker
// is refreshed to the same span — so the whole download-and-compare
// phase runs fault-quiet, and the loop stops issuing downloads once
// the protected span ends.
//
// Retry discipline (advertised-segment-always-servable evidence file):
// compaction rewrites a segment in place — same name, new bytes, new
// checksum — and compaction is NOT paused by a quiet window. Worse,
// the manifest refresh runs only after a whole rewrite chunk
// finishes, so served bytes can legitimately be one generation ahead
// of the listing for a stretch. A download is therefore accepted when
// it matches ANY advertisement observed for the segment during the
// check (pre-download, any retry re-listing, or the final settle
// re-listing), and a byte-level violation is asserted only when the
// mismatch is stable across spaced attempts and matches none of them.
const (
	localAPIBase   = "http://localhost:8080"
	localDebugBase = "http://localhost:6060"

	// readySpanSeconds bounds the readiness wait; the first
	// kill-suppression marker covers exactly this span (plus slack).
	readySpanSeconds = 60
	// verifySpanSeconds is the verification budget: the platform quiet
	// window is requested for this span once the server is steady, and
	// the refreshed marker covers the same span.
	verifySpanSeconds = 90
	// quietSlackSeconds pads the marker beyond each protected span so
	// marker expiry never races the work it protects.
	quietSlackSeconds = 15
)

// advertisedSegment is the subset of a listSegments entry the check
// compares against downloaded bytes.
type advertisedSegment struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	Checksum  string `json:"checksum"`
}

func runQuietDurabilityCheck() {
	// Draw gate: each full check costs a 90s platform quiet window, and
	// the stage-1 gate run showed the composer invokes this command
	// ~1,500 times per hour — enough quiet time to crowd out the
	// fault-dependent probes (the live-reconnect probe went 5 -> 0).
	// Run 1-in-10 draws; reachability needs at least one, not volume.
	if pick([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}) != 0 {
		logf("durability: skipped this draw (preserving fault budget)")
		return
	}

	// (a) Same-container marker first, sized for the readiness wait, so
	// anytime_kill_jetstream is suppressed from the very start.
	if err := writeQuietMarker(time.Now().Unix() + readySpanSeconds + quietSlackSeconds); err != nil {
		logf("durability: write quiet marker failed (kill suppression unavailable): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(),
		(readySpanSeconds+verifySpanSeconds+15)*time.Second)
	defer cancel()

	// (b) Bounded readiness wait, tolerating a restart in progress: the
	// check may start right after a kill, so the supervisor could
	// still be bringing the process back up.
	readyCtx, readyCancel := context.WithTimeout(ctx, readySpanSeconds*time.Second)
	steady := waitServerSteady(readyCtx)
	readyCancel()
	if !steady {
		logf("durability: server not steady within budget (transient); exiting")
		return
	}

	// One same-scrape metrics correlation for
	// cutover-completes-under-upstream-disruption; all counters come
	// from a single scrape so their lifetimes match.
	checkCutoverAfterDisruption(ctx)

	// (c) Platform quiet window sized to the verification budget,
	// requested only now so none of it is spent waiting on readiness;
	// the marker is refreshed to cover the same span. protectedUntil is
	// stamped BEFORE the exec: if the platform counts the window from
	// command receipt, a slow exec must shrink our protected span, not
	// extend it past the real window.
	protectedUntil := time.Now().Add(verifySpanSeconds * time.Second)
	requested, proceed := requestQuietWindow(ctx, verifySpanSeconds)
	if requested {
		assert.Reachable("workload requested a fault-quiet period", nil)
	}
	if !proceed {
		logf("durability: platform quiet window unavailable; aborting (verifying under faults risks false positives)")
		return
	}
	if err := writeQuietMarker(protectedUntil.Unix() + quietSlackSeconds); err != nil {
		logf("durability: refresh quiet marker failed (kill suppression unavailable): %v", err)
	}

	var segs []advertisedSegment
	var listErr error
	for range 5 {
		segs, listErr = listAdvertisedSegments(ctx, localAPIBase)
		if listErr == nil {
			break
		}
		logf("durability: listSegments failed (transient): %v", listErr)
		if !sleepCtx(ctx, 2*time.Second) {
			return
		}
	}
	if listErr != nil {
		logf("durability: listSegments never answered (transient); exiting")
		return
	}
	if len(segs) == 0 {
		logf("durability: no sealed segments advertised; nothing to verify")
		return
	}

	verified := 0
	for i, s := range segs {
		if !time.Now().Before(protectedUntil) {
			logf("durability: protected span ended; leaving %d of %d segments unchecked", len(segs)-i, len(segs))
			return
		}
		outcome, details := verifySegment(ctx, protectedUntil, s)
		if outcome == verifyOK || outcome == verifyViolation {
			assert.Always(outcome == verifyOK,
				"an advertised segment downloads with its advertised size and checksum", details)
		}
		switch outcome {
		case verifyOK:
			assert.Reachable("the durability check verified an advertised segment", nil)
			verified++
		case verifyViolation:
			logf("durability: stable byte-level violation on %s: %v", s.Name, details)
		case verifyServeFailed:
			// checkSegmentServable already asserted (server error or a
			// vanished listing entry); move on to the next segment.
			logf("durability: serve-level failure on %s: %v", s.Name, details)
		case verifyTransient:
			logf("durability: transient budget exhausted on %s; aborting remaining checks: %v", s.Name, details)
			return
		}
	}
	logf("durability: verified %d/%d advertised segments", verified, len(segs))

	// With the archive verified and quiet time remaining, run the
	// liveness half of the check (the C6 three-wedge detector).
	runQuietProgressChecks(ctx, protectedUntil)
}

// checkCutoverAfterDisruption evaluates the
// cutover-completes-under-upstream-disruption Sometimes from one
// /metrics scrape: this process completed a merging→steady_state
// cutover AND had already experienced upstream disruption (backfill
// failures or live reconnects). The disruption conjunct keeps it from
// degenerating into Sometimes(true) on every healthy run.
func checkCutoverAfterDisruption(ctx context.Context) {
	exposition, ok := scrapeMetrics(ctx, localDebugBase)
	if !ok {
		logf("durability: metrics scrape for the cutover correlation failed (transient); skipping")
		return
	}
	// A labeled counter series materializes on its first increment, so
	// an absent series reads as zero.
	transitions, _ := metricValue(exposition,
		`jetstream_orchestrator_phase_transitions_total{from="merging",to="steady_state"}`)
	reconnects, _ := metricValue(exposition, "jetstream_livestream_reconnects_total")
	failed, _ := metricValue(exposition, "jetstream_backfill_failed_total")
	retryFailed, _ := metricValue(exposition, "jetstream_backfill_failed_repo_retry_failed_total")
	failures := failed + retryFailed
	details := map[string]any{
		"transitions": transitions, "reconnects": reconnects,
		"backfill_failed": failed, "retry_failed": retryFailed,
	}
	assert.Sometimes(transitions >= 1 && (failures > 0 || reconnects > 0),
		"a merge completed and cut over on a process that had experienced upstream disruption", details)
	logf("durability: cutover correlation transitions=%v failures=%v reconnects=%v",
		transitions, failures, reconnects)
}

// runQuietProgressChecks asserts forward progress across fault-quiet
// protected spans. A quiet window does NOT clear fault residue: atmos
// reconnect backoff runs to 30s on plain timers, an in-flight dial
// with no timeout can hang on kernel SYN retransmits (~64s), and an
// established connection's TCP retransmission timeout backs off
// toward 120s — all longer than one protected span. So a single
// window never judges a stall. Instead: poll next_seq inside the
// window; on advancement, record the persisted watermark and run the
// fresh-subscriber check; on a stall, judge against the watermark and
// fire the violation only when the same seq has been frozen for more
// than five minutes SPANNING quiet checks.
func runQuietProgressChecks(ctx context.Context, protectedUntil time.Time) {
	const spanSlack = 10 * time.Second
	const frozenBudget = 5 * time.Minute

	expo, ok := scrapeMetrics(ctx, localDebugBase)
	if !ok {
		logf("durability: initial next_seq scrape failed (transient); skipping progress checks")
		return
	}
	first, fok := metricValue(expo, "jetstream_ingest_next_seq")
	if !fok {
		logf("durability: jetstream_ingest_next_seq absent (transient); skipping progress checks")
		return
	}
	current := first
	advanced := false
	for time.Until(protectedUntil) > spanSlack {
		if !sleepCtx(ctx, 3*time.Second) {
			return
		}
		expo, ok = scrapeMetrics(ctx, localDebugBase)
		if !ok {
			continue
		}
		v, vok := metricValue(expo, "jetstream_ingest_next_seq")
		if !vok {
			continue
		}
		current = v
		if current > first {
			advanced = true
			break
		}
	}

	now := time.Now()
	var frozenSeconds int64
	if !advanced {
		w, wok := readIngestWatermark()
		if !wok || uint64(current) != w.NextSeq {
			// No history for this seq: start (or restart) the freeze
			// clock and exit clean — fault residue is the likely cause.
			writeIngestWatermark(ingestWatermark{NextSeq: uint64(current), UnixTS: now.Unix()})
			logf("durability: next_seq %v did not advance this window (possible fault residue); freeze clock reset", current)
			return
		}
		frozenSeconds = now.Unix() - w.UnixTS
		if frozenSeconds <= int64(frozenBudget.Seconds()) {
			logf("durability: next_seq %v frozen for %ds (< %s; possible fault residue); exiting clean",
				current, frozenSeconds, frozenBudget)
			return
		}
	}
	assert.Always(advanced,
		"ingest next_seq never stays frozen for five minutes across fault-quiet windows",
		map[string]any{"first": first, "current": current, "frozen_seconds": frozenSeconds})
	if !advanced {
		logf("durability: VIOLATION next_seq frozen at %v for %ds across quiet windows", current, frozenSeconds)
		return
	}
	writeIngestWatermark(ingestWatermark{NextSeq: uint64(current), UnixTS: now.Unix()})
	logf("durability: next_seq advanced %v -> %v inside the quiet window", first, current)
	checkFreshSubscriberDelivery(ctx, protectedUntil)
}

// checkFreshSubscriberDelivery dials one fresh subscriber and requires
// at least one event before the protected span ends. Runs only after
// the ingest poll observed advancement in the same window (with a
// stalled ingest there is nothing to deliver). Half the dials replay
// from just above the lookback floor — the cold read path (block
// cache; the Q14 wedge) that a live-tip dial never touches.
// Transport-level dial failures are logged and skipped: the delivery
// contract needs a connection first.
func checkFreshSubscriberDelivery(ctx context.Context, protectedUntil time.Time) {
	const minRunway = 15 * time.Second
	runway := time.Until(protectedUntil)
	if runway < minRunway {
		logf("durability: only %s of protected span left; skipping the fresh-subscriber check", runway.Round(time.Second))
		return
	}
	dctx, cancel := context.WithDeadline(ctx, protectedUntil)
	defer cancel()

	url := localAPIBase + "/subscribe-v2"
	flavor := "live-tip"
	if pick([]bool{true, false}) {
		if floor := probeFloor(dctx, localAPIBase); floor > 1 {
			url = fmt.Sprintf("%s/subscribe-v2?cursor=%d", localAPIBase, floor+1)
			flavor = "cold-floor"
		}
	}
	res := dial(dctx, url)
	if res.err != nil || res.conn == nil {
		logf("durability: fresh subscriber dial (%s) failed status=%d err=%v (transient); skipping", flavor, res.status, res.err)
		return
	}
	defer res.conn.Close(websocket.StatusNormalClosure, "done")
	res.conn.SetReadLimit(1 << 24)
	got := false
	for {
		_, data, err := res.conn.Read(dctx)
		if err != nil {
			break
		}
		var ev wireEvent
		if json.Unmarshal(data, &ev) == nil && ev.Cursor != 0 {
			got = true
			break
		}
	}
	assert.Always(got,
		"a fresh subscriber receives an event while ingest advances in a fault-quiet window",
		map[string]any{"flavor": flavor, "runway_seconds": int(runway.Seconds())})
	logf("durability: fresh subscriber (%s) delivered=%v", flavor, got)
}

// waitServerSteady polls until the debug listener answers /readyz and
// the orchestrator reports the steady-state phase (3) on /metrics.
func waitServerSteady(ctx context.Context) bool {
	for {
		if httpGetOK(ctx, localDebugBase+"/readyz") && metricsPhaseSteady(ctx) {
			return true
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return false
		}
	}
}

func httpGetOK(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// metricsPhaseSteady reports whether jetstream_orchestrator_phase is 3
// (steady state) on the debug /metrics listener.
func metricsPhaseSteady(ctx context.Context) bool {
	exposition, ok := scrapeMetrics(ctx, localDebugBase)
	if !ok {
		return false
	}
	v, ok := metricValue(exposition, "jetstream_orchestrator_phase")
	return ok && v == 3
}

// scrapeMetrics fetches one /metrics exposition from a debug listener.
func scrapeMetrics(ctx context.Context, debugBase string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, debugBase+"/metrics", nil)
	if err != nil {
		return "", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<22))
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode != http.StatusOK {
		return "", false
	}
	return string(body), true
}

// metricValue returns the value of the exposition line whose name (and
// label set, when present) equals series exactly.
func metricValue(exposition, series string) (float64, bool) {
	for line := range strings.Lines(exposition) {
		rest, ok := strings.CutPrefix(line, series+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// listAdvertisedSegments pages through listSegments and returns every
// advertised sealed segment. The page cap guards against a server bug
// that fails to advance the cursor; harness archives are a handful of
// segments.
func listAdvertisedSegments(ctx context.Context, base string) ([]advertisedSegment, error) {
	var out []advertisedSegment
	cursor := ""
	for range 100 {
		url := base + "/xrpc/network.bsky.jetstream.listSegments?limit=1000"
		if cursor != "" {
			url += "&cursor=" + neturl.QueryEscape(cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<24))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("listSegments status %d: %s", resp.StatusCode, body)
		}
		var page struct {
			Segments []advertisedSegment `json:"segments"`
			Cursor   string              `json:"cursor"`
		}
		if uerr := json.Unmarshal(body, &page); uerr != nil {
			return nil, uerr
		}
		out = append(out, page.Segments...)
		if page.Cursor == "" {
			return out, nil
		}
		cursor = page.Cursor
	}
	return nil, fmt.Errorf("listSegments paging did not terminate within 100 pages")
}

// lookupAdvertised re-fetches the listing and returns the current
// advertisement for name, or nil when the name is no longer listed.
func lookupAdvertised(ctx context.Context, base, name string) (*advertisedSegment, error) {
	segs, err := listAdvertisedSegments(ctx, base)
	if err != nil {
		return nil, err
	}
	for i := range segs {
		if segs[i].Name == name {
			return &segs[i], nil
		}
	}
	return nil, nil
}

// ── shared getSegment status contract ─────────────────────────────────

type serveOutcome int

const (
	serveOK serveOutcome = iota
	serveTransient
	serveFailed
)

// checkSegmentServable classifies one getSegment response for a name
// taken from a listSegments listing, and owns the status-level
// assertions of advertised-segment-always-servable. Shared by the
// egress driver (thin-client vantage, fault-exposed — the property's
// natural home) and the quiet durability check (in-container vantage,
// narrow fault-quiet sample). Classification per the evidence file's
// settled answers:
//
//   - 200/206/416: the contract held.
//   - transport error / no HTTP status: transient, not a server
//     observation; no assert.
//   - the typed readiness 503 ("service not ready" message): transient
//     — the gate is evaluated per request, so a restart landing
//     between listing and download legitimately produces it.
//   - 500, or any other 5xx including an untyped 503: a violation
//     immediately, no retry — getsegment.go classifies its own 500s
//     as "a real inconsistency", so retrying would bury the
//     observation.
//   - 404: re-fetch the listing once; still advertised → violation;
//     no longer advertised → a forbidden retirement (no code path
//     retires a primary segment index).
func checkSegmentServable(ctx context.Context, base, name string, status int, bodyHead string, connErr error) serveOutcome {
	details := map[string]any{"name": name, "status": status, "body": bodyHead}
	outcome := serveTransient
	observed := false
	switch {
	case connErr != nil || status == 0:
		// Transport-level failure: nothing served, nothing to judge.
	case status == http.StatusOK || status == http.StatusPartialContent ||
		status == http.StatusRequestedRangeNotSatisfiable:
		outcome, observed = serveOK, true
	case status == http.StatusServiceUnavailable && strings.Contains(bodyHead, "service not ready"):
		// The typed readiness gate (xrpc ServiceUnavailable whose
		// message carries the "service not ready: " prefix).
	case status == http.StatusNotFound:
		listed, lerr := lookupAdvertised(ctx, base, name)
		switch {
		case lerr != nil:
			// The re-listing itself failed (fault window): transient.
		case listed == nil:
			assert.Unreachable("an advertised segment disappeared from the segment listing", details)
			return serveFailed
		default:
			outcome, observed = serveFailed, true
		}
	case status >= 500:
		outcome, observed = serveFailed, true
	default:
		// Some other 4xx: a malformed request from this harness, not a
		// server-side contract observation. Log loudly, assert nothing.
		logf("getSegment %s: unexpected client-error status %d body=%q", name, status, bodyHead)
	}
	if observed {
		assert.Always(outcome == serveOK,
			"getSegment serves every listed segment without server error", details)
	}
	return outcome
}

type verifyOutcome int

const (
	verifyOK verifyOutcome = iota
	verifyViolation
	verifyTransient
	verifyServeFailed
)

// verifySegment downloads one advertised segment and checks the bytes
// against every advertisement observed for it during the check,
// applying the retry discipline documented on runQuietDurabilityCheck.
// Status-level outcomes are judged by checkSegmentServable; only the
// byte-level size/checksum comparison is decided here.
func verifySegment(ctx context.Context, protectedUntil time.Time, adv advertisedSegment) (verifyOutcome, map[string]any) {
	// observed accumulates every advertisement seen for this segment:
	// the pre-download listing entry, each retry re-listing, and the
	// final settle re-listing. A download matching any of them is a
	// converged (accepted) observation.
	observed := []advertisedSegment{adv}
	appendObserved := func(a *advertisedSegment) {
		if a == nil {
			return
		}
		for _, o := range observed {
			if o.SizeBytes == a.SizeBytes && o.Checksum == a.Checksum {
				return
			}
		}
		observed = append(observed, *a)
	}
	sizeCap := func() int64 {
		var m int64
		for _, o := range observed {
			if o.SizeBytes > m {
				m = o.SizeBytes
			}
		}
		return m
	}
	observedDetails := func() []map[string]any {
		out := make([]map[string]any, 0, len(observed))
		for _, o := range observed {
			out = append(out, map[string]any{"size": o.SizeBytes, "checksum": o.Checksum})
		}
		return out
	}

	const mismatchAttempts = 3
	transientLeft := 5
	for attempt := 1; attempt <= mismatchAttempts; attempt++ {
		if ctx.Err() != nil || !time.Now().Before(protectedUntil) {
			return verifyTransient, map[string]any{"name": adv.Name, "reason": "protected span ended"}
		}
		data, status, bodyHead, err := downloadSegment(ctx, localAPIBase, adv.Name, sizeCap())
		switch checkSegmentServable(ctx, localAPIBase, adv.Name, status, bodyHead, err) {
		case serveTransient:
			transientLeft--
			logf("durability: getSegment %s transient status=%d err=%v (%d retries left)",
				adv.Name, status, err, transientLeft)
			if transientLeft <= 0 || !sleepCtx(ctx, 2*time.Second) {
				return verifyTransient, map[string]any{"name": adv.Name, "status": status, "err": fmt.Sprint(err)}
			}
			// A legitimately rewritten (grown) segment can trip the
			// download size cap; refresh the advertisement set so the
			// cap converges on the current generation.
			if post, perr := lookupAdvertised(ctx, localAPIBase, adv.Name); perr == nil {
				appendObserved(post)
			}
			attempt-- // transient retries do not consume mismatch attempts
			continue
		case serveFailed:
			// Already asserted inside the helper (500 / stable 404 /
			// vanished listing entry).
			return verifyServeFailed, map[string]any{"name": adv.Name, "status": status, "body": bodyHead}
		}
		// serveOK: a 200 with the full body in hand.

		gotSize := int64(len(data))
		gotChecksum, parseErr := sealedChecksumHex(data)

		// Re-fetch the advertisement: compaction rewrites in place (same
		// name, new bytes, new checksum) and is not paused by the quiet
		// window, so the bytes may match a later listing generation.
		post, postErr := lookupAdvertised(ctx, localAPIBase, adv.Name)
		if postErr != nil {
			transientLeft--
			logf("durability: re-listing after %s download failed (transient): %v (%d retries left)",
				adv.Name, postErr, transientLeft)
			if transientLeft <= 0 || !sleepCtx(ctx, 2*time.Second) {
				return verifyTransient, map[string]any{"name": adv.Name, "err": fmt.Sprint(postErr)}
			}
			attempt--
			continue
		}
		appendObserved(post)

		matchesAny := func() bool {
			if parseErr != nil {
				return false
			}
			for _, o := range observed {
				if gotSize == o.SizeBytes && gotChecksum == o.Checksum {
					return true
				}
			}
			return false
		}
		if matchesAny() {
			return verifyOK, map[string]any{"name": adv.Name, "size": gotSize, "checksum": gotChecksum}
		}
		if attempt == mismatchAttempts {
			// Final settle: compaction's manifest refresh runs only
			// after a whole rewrite chunk finishes, so give it one more
			// beat and accept a match against the settled listing too.
			if sleepCtx(ctx, 5*time.Second) {
				if final, ferr := lookupAdvertised(ctx, localAPIBase, adv.Name); ferr == nil {
					appendObserved(final)
				}
			}
			if matchesAny() {
				return verifyOK, map[string]any{"name": adv.Name, "size": gotSize, "checksum": gotChecksum}
			}
			return verifyViolation, map[string]any{
				"name":     adv.Name,
				"status":   status,
				"got_size": gotSize, "got_checksum": gotChecksum,
				"parse_err":               fmt.Sprint(parseErr),
				"observed_advertisements": observedDetails(),
			}
		}
		logf("durability: %s matched no observed advertisement (attempt %d/%d); retrying",
			adv.Name, attempt, mismatchAttempts)
		if !sleepCtx(ctx, 5*time.Second) {
			return verifyTransient, map[string]any{"name": adv.Name, "reason": "deadline"}
		}
	}
	// Not reachable: the final attempt returns above.
	return verifyTransient, map[string]any{"name": adv.Name, "reason": "retry loop exit"}
}

// downloadSegment fetches the whole segment body, reading at most
// sizeCap+1 bytes so an over-advertised-size response can never be
// silently truncated into the byte-level comparison. A non-200 status
// is returned with its body head and a nil error; the caller
// classifies it.
func downloadSegment(ctx context.Context, base, name string, sizeCap int64) ([]byte, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/xrpc/network.bsky.jetstream.getSegment?name="+neturl.QueryEscape(name), nil)
	if err != nil {
		return nil, 0, "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, string(b), nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, sizeCap+1))
	if err != nil {
		return nil, resp.StatusCode, "", err
	}
	if int64(len(data)) > sizeCap {
		return nil, resp.StatusCode, "", fmt.Errorf("body exceeds the advertised size cap %d bytes", sizeCap)
	}
	return data, resp.StatusCode, "", nil
}

// sealedChecksumHex writes the downloaded bytes to a temp file, opens
// them with the public segment package (which re-hashes the metadata
// region against the header checksum), verifies the sealed metadata,
// and returns the header checksum in the listSegments hex rendering.
func sealedChecksumHex(data []byte) (string, error) {
	tmp, err := os.CreateTemp("", "durability-*.jss")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, werr := tmp.Write(data); werr != nil {
		_ = tmp.Close()
		return "", werr
	}
	if cerr := tmp.Close(); cerr != nil {
		return "", cerr
	}
	rd, err := segment.Open(segment.ReaderConfig{Path: tmp.Name()})
	if err != nil {
		return "", err
	}
	defer func() { _ = rd.Close() }()
	if verr := segment.VerifySealedMetadata(rd); verr != nil {
		return "", verr
	}
	// Same rendering as internal/xrpcapi's checksumHex, which produces
	// the listSegments `checksum` field and the getSegment ETag.
	return fmt.Sprintf("%016x", rd.Header().Checksum), nil
}

// sleepCtx sleeps d unless ctx ends first; reports whether it slept
// the full duration.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
