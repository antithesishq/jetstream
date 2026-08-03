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
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/random"
	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	jetstream "github.com/bluesky-social/jetstream"
	"github.com/bluesky-social/jetstream/internal/zstddict"
)

func main() {
	cmd := filepath.Base(os.Args[0])
	switch cmd {
	case "parallel_driver_subscribe":
		runSubscribe()
	case "parallel_driver_backfill":
		runBackfill()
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
	Cursor uint64 `json:"cursor"`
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
	conn, resp, err := websocket.Dial(ctx, url, nil)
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

	v2 := pick([]bool{true, false})
	endpoint := "/subscribe"
	if v2 {
		endpoint = "/subscribe-v2"
	}

	// zstd only exists on v2; draw it, and rarely draw a bogus
	// dictionary ID to probe server strictness.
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

	c := pick(buildCursorMenu(tip, time.Now().UnixMicro()))
	url := wsBase + endpoint
	sep := "?"
	if c.param != "" {
		url += sep + "cursor=" + c.param
		sep = "&"
	}
	if dictID != 0 {
		url += sep + fmt.Sprintf("zstdDictionary=%d", dictID)
	}
	logf("subscribe: case=%s endpoint=%s zstd=%v bogus=%v url=%s", c.name, endpoint, dictBlob != nil, bogusDict, url)

	res := dial(ctx, url)
	details := map[string]any{
		"case": c.name, "endpoint": endpoint, "status": res.status,
		"cursor": c.param, "body": res.body, "tip": tip,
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
	if c.malformed {
		assert.Always(res.status == http.StatusBadRequest,
			"a negative or non-numeric cursor is refused with HTTP 400", details)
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
		assert.Always(strings.Contains(res.body, "floor"),
			"a v2 cursor-too-old rejection carries the lookback floor", details)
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
			if decoder == nil {
				assert.Always(false,
					"a v2 subscriber never receives binary frames it did not negotiate", details)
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
		if json.Unmarshal(payload, &ev) != nil || ev.Cursor == 0 {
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
			assert.AlwaysGreaterThanOrEqualTo(ev.Cursor, prev,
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

// ── backfill driver ───────────────────────────────────────────────────

func runBackfill() {
	deadline := pick([]time.Duration{20 * time.Second, 45 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	base := serverBase()

	opts := []jetstream.Option{jetstream.WithAfterSeq(0)}
	backfillOnly := pick([]bool{true, false})
	if backfillOnly {
		opts = append(opts, jetstream.WithBackfillOnly())
	}
	// Menu axis: batch size boundaries around the server read batch
	// (1024) plus the minimum.
	opts = append(opts, jetstream.WithBatchSize(pick([]int{1, 16, 1023, 1024, 1025})))
	if pick([]bool{true, false}) {
		opts = append(opts, jetstream.WithZstdCompression())
	}

	client, err := jetstream.Subscribe(base, opts...)
	if err != nil {
		logf("backfill: subscribe construction failed (transient): %v", err)
		return
	}
	defer func() { _ = client.Close() }()

	var prev, batches, events uint64
	for batch, berr := range client.Events(ctx) {
		if berr != nil {
			// Transient under fault injection; the client retries
			// internally and iteration continues.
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
		prev = last
		batches++
		events += uint64(len(batch.Events()))
	}

	stats := client.Stats()
	if events > 0 {
		assert.Reachable("backfill client received archive events", nil)
	}
	if stats.Pages > 0 && stats.ResidualGap == 0 && stats.PlannedThrough == stats.SealedTip {
		assert.Reachable("backfill client completed an archive sweep", nil)
	}
	if stats.RebackfillCycles > 0 {
		assert.Reachable("backfill client ran a too-old re-backfill cycle", nil)
	}
	logf("backfill: done batches=%d events=%d stats=%+v", batches, events, stats)
}
