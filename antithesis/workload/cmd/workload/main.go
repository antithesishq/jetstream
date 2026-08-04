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
	neturl "net/url"
	"os"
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
	if events > 0 && filtered {
		assert.Reachable("a filtered backfill delivered events", nil)
	}
	if stats.Pages > 0 && stats.ResidualGap == 0 && stats.PlannedThrough == stats.SealedTip {
		assert.Reachable("backfill client completed an archive sweep", nil)
	}
	if stats.RebackfillCycles > 0 {
		assert.Reachable("backfill client ran a too-old re-backfill cycle", nil)
	}
	logf("backfill: done batches=%d events=%d stats=%+v", batches, events, stats)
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
	n, _ := io.Copy(io.Discard, dresp.Body)
	_ = dresp.Body.Close()
	logf("egress: getSegment name=%s ranged=%v status=%d bytes=%d", name, ranged, dresp.StatusCode, n)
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

// ── DIY node fault ────────────────────────────────────────────────────

// runKillJetstream is the anytime_ DIY node fault. It ships in the
// jetstream container's test template (the supervised entrypoint
// restarts the process, so the container survives) and signals the
// jetstream process directly: mostly SIGKILL for the crash-recovery
// arms, sometimes SIGTERM for the graceful-shutdown surface.
func runKillJetstream() {
	pids := findByComm("jetstream")
	if len(pids) == 0 {
		logf("kill: no jetstream process in this container; nothing to do")
		return
	}
	sig, name := syscall.SIGKILL, "SIGKILL"
	if pick([]int{0, 0, 0, 1}) == 1 {
		sig, name = syscall.SIGTERM, "SIGTERM"
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil {
			logf("kill: %s pid %d failed: %v", name, pid, err)
		}
	}
	logf("kill: sent %s to jetstream pid(s) %v", name, pids)
	assert.Reachable("the kill command signalled the jetstream process",
		map[string]any{"signal": name})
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
