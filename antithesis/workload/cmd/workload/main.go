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

// probeFloor learns the current lookback floor by connecting to
// /subscribe-v2 with cursor=1 and parsing the too-old rejection body.
// Returns 0 when the connect is not refused (floor still at 1, e.g.
// Profile A) or on any transient failure.
func probeFloor(ctx context.Context, base string) uint64 {
	res := dial(ctx, base+"/subscribe-v2?cursor=1")
	if res.conn != nil {
		_ = res.conn.Close(websocket.StatusNormalClosure, "probe done")
		return 0
	}
	if res.status != http.StatusBadRequest || !strings.Contains(res.body, "cursor too old") {
		return 0
	}
	m := floorRE.FindStringSubmatch(res.body)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0
	}
	return n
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

	var prev, batches, events, recoverable, fatal uint64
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

// ── egress driver ─────────────────────────────────────────────────────

// runEgress exercises the raw archive-download surface the thick client
// does not reach: listSegments and a whole-file (rangeless) getSegment.
// The thick client's striped downloads are always ranged, so without
// this command the getSegment whole-file path stays unreached.
func runEgress() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base := serverBase()

	resp, err := http.Get(base + "/xrpc/network.bsky.jetstream.listSegments")
	if err != nil {
		logf("egress: listSegments failed (transient): %v", err)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<22))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logf("egress: listSegments status=%d (transient)", resp.StatusCode)
		return
	}
	var listing struct {
		Segments []struct {
			Name string `json:"name"`
		} `json:"segments"`
	}
	if uerr := json.Unmarshal(body, &listing); uerr != nil || len(listing.Segments) == 0 {
		logf("egress: no sealed segments listed yet")
		return
	}
	assert.Reachable("egress driver listed sealed segments", nil)

	name := pick(listing.Segments).Name
	ranged := pick([]bool{false, false, true})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/xrpc/network.bsky.jetstream.getSegment?name="+name, nil)
	if err != nil {
		return
	}
	if ranged {
		// Menu axis: range boundaries — first byte, first KiB, a tail
		// from a mid offset.
		req.Header.Set("Range", pick([]string{"bytes=0-0", "bytes=0-1023", "bytes=4096-"}))
	}
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		logf("egress: getSegment failed (transient): %v", err)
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

// ── quiet windows and the kill ledger ─────────────────────────────────

// Same-container coordination files for the anytime_ commands that run
// inside the jetstream container. A marker file (rather than a shared
// volume) keeps the fault domains decoupled: only commands in this
// container read or write it.
const (
	harnessDir     = "/var/antithesis-harness"
	quietUntilPath = harnessDir + "/quiet-until"
	killLedgerPath = harnessDir + "/kill-ledger.jsonl"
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

// writeQuietMarker atomically publishes the kill-suppression marker
// (temp file + rename in the same directory), so a concurrent
// anytime_kill_jetstream never reads a partially written value.
func writeQuietMarker(untilUnix int64) error {
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(harnessDir, "quiet-until-*")
	if err != nil {
		return err
	}
	if _, werr := fmt.Fprintf(tmp, "%d", untilUnix); werr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return werr
	}
	if cerr := tmp.Close(); cerr != nil {
		_ = os.Remove(tmp.Name())
		return cerr
	}
	return os.Rename(tmp.Name(), quietUntilPath)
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

// ── DIY node fault ────────────────────────────────────────────────────

// runKillJetstream is the anytime_ DIY node fault. It ships in the
// jetstream container's test template (the supervised entrypoint
// restarts the process, so the container survives) and signals the
// jetstream process directly: mostly SIGKILL for the crash-recovery
// arms, sometimes SIGTERM for the graceful-shutdown surface.
func runKillJetstream() {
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
	if pick([]int{0, 1, 2, 3}) != 0 {
		logf("kill skipped this draw")
		return
	}
	pids := findByComm("jetstream")
	if len(pids) == 0 {
		logf("kill: no jetstream process in this container; nothing to do")
		return
	}
	sig, name := syscall.SIGKILL, "SIGKILL"
	if pick([]int{0, 0, 0, 1}) == 1 {
		sig, name = syscall.SIGTERM, "SIGTERM"
	}
	// Ledger, log, and probes all fire BEFORE the signal. jetstream is
	// the container's main process under `restart: always`: a SIGKILL
	// takes the container — and this command process — down with it, so
	// anything sequenced after the signal may never run. Both probes
	// therefore carry attempted semantics, matching the ledger.
	ledgerErr := appendKillLedger(killRecord{UnixTS: time.Now().Unix(), Signal: name, PIDs: pids})
	if ledgerErr != nil {
		logf("kill: ledger append failed: %v", ledgerErr)
	} else {
		assert.Reachable("the kill ledger recorded a signal", nil)
	}
	logf("kill: sending %s to jetstream pid(s) %v", name, pids)
	assert.Reachable("the kill command signalled the jetstream process",
		map[string]any{"signal": name})
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil {
			logf("kill: %s pid %d failed: %v", name, pid, err)
		}
	}
}

// findByComm returns the PIDs whose /proc comm equals name exactly.
func findByComm(name string) []int {
	matches, _ := filepath.Glob("/proc/[0-9]*/comm")
	var pids []int
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil || strings.TrimSpace(string(b)) != name {
			continue
		}
		var pid int
		if _, err := fmt.Sscanf(m, "/proc/%d/comm", &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, localDebugBase+"/metrics", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<22))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	for line := range strings.Lines(string(body)) {
		rest, ok := strings.CutPrefix(line, "jetstream_orchestrator_phase ")
		if !ok {
			continue
		}
		v, perr := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		return perr == nil && v == 3
	}
	return false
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
		data, status, bodyHead, err := downloadSegment(ctx, adv.Name, sizeCap())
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
func downloadSegment(ctx context.Context, name string, sizeCap int64) ([]byte, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		localAPIBase+"/xrpc/network.bsky.jetstream.getSegment?name="+neturl.QueryEscape(name), nil)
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
