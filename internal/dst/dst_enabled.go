//go:build antithesis

package dst

import (
	"fmt"

	"github.com/antithesishq/antithesis-sdk-go/assert"
)

// This file holds the real Antithesis assertions. Every function pairs
// with a no-op in dst_stub.go. Each assertion message is an inline
// constant string literal at the SDK call site — assertion cataloging
// statically extracts it, so never pass a message through a parameter.
//
// Most functions below are coverage probes: Reachable markers at
// state-space landmarks, used to measure how well the workload
// exercises the SUT. A probe that stays unreached in a run is a
// coverage gap (or a config profile that makes the path inert), not
// necessarily a bug.

// ServeStarted marks the `jetstream serve` startup path: options parsed,
// runtime built, listeners about to run. It is the bootstrap property that
// proves the SDK, cataloging, and instrumentation are wired correctly.
func ServeStarted() {
	assert.Reachable("jetstream serve started", nil)
}

// ── Cursor resolution (internal/subscribe/cursor.go) ─────────────────

// CursorV1ClampedBelowFloor marks the v1 silent clamp of a below-floor
// seq cursor. Reachable only when the lookback floor has advanced past
// the requested seq (Profile B).
func CursorV1ClampedBelowFloor() {
	assert.Reachable("v1 subscribe silently clamped a below-floor seq cursor", nil)
}

// CursorV2RejectedBelowFloor marks the v2 too-old rejection of a
// below-floor seq cursor. Reachable only under an advanced floor
// (Profile B).
func CursorV2RejectedBelowFloor() {
	assert.Reachable("v2 subscribe refused a below-floor seq cursor with cursor-too-old", nil)
}

// CursorFutureSeqServedLiveTip marks a requested seq at or beyond the
// writer next-seq dropping to live-tip mode.
func CursorFutureSeqServedLiveTip() {
	assert.Reachable("a future seq cursor dropped to live-tip mode", nil)
}

// CursorResolvedWriterNotStarted marks cursor resolution racing a
// not-yet-started writer. The handler's 503 guard should dominate this
// arm, so reaching it is a bug signal.
func CursorResolvedWriterNotStarted() {
	assert.Unreachable("cursor resolved with NextSeq == 0 (writer not started)", nil)
}

// CursorTimestampFloorClamped marks the timestamp-cursor path applying
// the lookback-floor clamp (the deliberate v2 asymmetry, finding #14).
func CursorTimestampFloorClamped() {
	assert.Reachable("a timestamp cursor was clamped up to the lookback floor", nil)
}

// CursorTranslateOpenedSegment marks timestamp translation doing file
// I/O: the only cursor-resolution path that opens a segment file.
func CursorTranslateOpenedSegment() {
	assert.Reachable("cursor resolution opened a segment file to translate a timestamp", nil)
}

// ── Subscribe fan-out (internal/subscribe) ───────────────────────────

// SubscribeV2ZstdNegotiated marks a /subscribe-v2 connection accepting
// the dict-zstd opt-in.
func SubscribeV2ZstdNegotiated() {
	assert.Reachable("a v2 subscriber negotiated zstd dictionary compression", nil)
}

// SubscribeV2DictRejected marks the unknown-dictionary-ID 400: the
// server refusing to send frames the client could not decode.
func SubscribeV2DictRejected() {
	assert.Reachable("v2 subscribe refused an unknown zstd dictionary id", nil)
}

// SubscriberShedAdversariallySlow marks the slow-reader detector
// dropping a subscriber.
func SubscriberShedAdversariallySlow() {
	assert.Reachable("an adversarially slow subscriber was shed", nil)
}

// SubscribeColdReadServed marks a subscriber read falling through the
// readable log to the cold (disk) reader.
func SubscribeColdReadServed() {
	assert.Reachable("a subscriber read was served by the cold reader", nil)
}

// ── Ingest lifecycle (internal/ingest, orchestrator, live, backfill) ─

// PhaseMergingReached marks orchestrator commit point #1: bootstrap
// backfill done, phase durably merging.
func PhaseMergingReached() {
	assert.Reachable("orchestrator entered the merging phase", nil)
}

// PhaseSteadyStateReached marks orchestrator commit point #2: merge
// complete, phase durably steady-state.
func PhaseSteadyStateReached() {
	assert.Reachable("orchestrator entered the steady-state phase", nil)
}

// SegmentRotated marks the ingest writer sealing the active segment and
// starting a new one.
func SegmentRotated() {
	assert.Reachable("the ingest writer rotated a segment", nil)
}

// CompactionPassCompleted marks a delete-compaction pass running to
// completion.
func CompactionPassCompleted() {
	assert.Reachable("a delete compaction pass completed", nil)
}

// CompactionRewroteSegment marks compaction rewriting a sealed segment
// (a generation change).
func CompactionRewroteSegment() {
	assert.Reachable("compaction rewrote a sealed segment", nil)
}

// LiveConsumerReconnected marks the live firehose consumer reconnecting
// to the upstream relay after a connection failure.
func LiveConsumerReconnected() {
	assert.Reachable("the live firehose consumer reconnected to the relay", nil)
}

// BackfillRepoDownloadFailed marks a repo download failure being
// recorded during backfill (the retry bookkeeping path).
func BackfillRepoDownloadFailed() {
	assert.Reachable("a failed repo download was recorded for retry", nil)
}

// ── Archive egress (internal/xrpcapi) ────────────────────────────────

// PlanBackfillServed marks a successful planBackfill response.
func PlanBackfillServed() {
	assert.Reachable("planBackfill served a plan", nil)
}

// GetSegmentServedFull marks a whole-file getSegment download.
func GetSegmentServedFull() {
	assert.Reachable("getSegment served a whole segment", nil)
}

// GetSegmentServedRanged marks a getSegment download with a Range
// header (the resume/splice-sensitive path).
func GetSegmentServedRanged() {
	assert.Reachable("getSegment served a ranged request", nil)
}

// GetBlockServed marks a successful getBlock response.
func GetBlockServed() {
	assert.Reachable("getBlock served a block", nil)
}

// ── Reachability-analysis sweep (2026-08-04) ─────────────────────────
// Coverage probes measuring how well the workload explores the state
// space. See antithesis/scratchbook/reachability-analysis.md for the
// per-probe hypotheses.

// Subscribe filters and wire options.

func FilterDroppedByDIDFilter() {
	assert.Reachable("a DID filter dropped an event for a subscriber", nil)
}

func FilterDroppedByCollectionFilter() {
	assert.Reachable("a collection filter dropped a commit for a subscriber", nil)
}

func FilterPrefixCollectionMatched() {
	assert.Reachable("a prefix collection pattern matched a commit", nil)
}

func OptionsUpdateApplied() {
	assert.Reachable("a subscriber applied an options_update", nil)
}

func RequireHelloGateOpened() {
	assert.Reachable("a requireHello subscriber sent its hello and unblocked", nil)
}

func OversizeEventDropped() {
	assert.Reachable("an event was dropped by maxMessageSizeBytes", nil)
}

func SyncEventSkippedOnV1Wire() {
	assert.Reachable("a #sync event was skipped on the v1 wire", nil)
}

func V1DeflateNegotiated() {
	assert.Reachable("a v1 subscriber negotiated permessage-deflate", nil)
}

func V1CustomZstdOptIn() {
	assert.Reachable("a v1 subscriber opted into custom zstd compression", nil)
}

func V1BothCompressionSchemesRefused() {
	assert.Reachable("a v1 connect offering both compression schemes was refused", nil)
}

func HotReadServed() {
	assert.Reachable("a subscriber read was served by the readable log", nil)
}

// Archive egress, additional surfaces.

func ListSegmentsServed() {
	assert.Reachable("listSegments served a listing", nil)
}

func GetZstdDictionaryServed() {
	assert.Reachable("getZstdDictionary served the dictionary", nil)
}

func GetZstdDictionaryWrongID404() {
	assert.Reachable("getZstdDictionary refused a mismatched id with 404", nil)
}

func GetSegmentUnknownName404() {
	assert.Reachable("getSegment refused an unknown segment name with 404", nil)
}

func PlanBackfillPaginated() {
	assert.Reachable("planBackfill truncated a plan at a work-unit boundary", nil)
}

func XrpcRejectedNotReady() {
	assert.Reachable("an XRPC request was refused because the archive is not ready", nil)
}

// Ingest, live, backfill, orchestrator.

func ReadableLogEvicted() {
	assert.Reachable("the readable log evicted entries to stay in budget", nil)
}

func BackfillAsyncFlushCompleted() {
	assert.Reachable("an async backfill segment flush completed", nil)
}

func MergeDiscoveryDiscoveredDID() {
	assert.Reachable("merge discovery found a DID created during bootstrap", nil)
}

func LiveAsyncResyncObserved() {
	assert.Reachable("an async-resync #sync event arrived on the live path", nil)
}

func StaleAsyncResyncDropped() {
	assert.Reachable("a stale-ordered async resync was dropped", nil)
}

func BackfillRetrySucceeded() {
	assert.Reachable("a failed-repo retry succeeded", nil)
}

func RecoveredIntoMergingPhase() {
	assert.Reachable("the orchestrator resumed a crashed run from the merging phase", nil)
}

func RecoveredIntoSteadyStatePhase() {
	assert.Reachable("the orchestrator resumed a crashed run from the steady-state phase", nil)
}

// ── Q15 tripwire probes ───────────────────────────────────────────────
//
// Unreachable markers placed ALONGSIDE existing invariant guards (Q15:
// assert alongside, never replace). Each names a forbidden internal
// state; the guard's panic or error return stays authoritative and no
// control flow changes. The probes exist because the guards' own
// failure signals are unreliable from a test report's vantage: an
// errgroup panic races the process exit status (the exit-0 race), a
// handler-goroutine panic is swallowed by net/http, and a returned
// error surfaces as a generic persistence shutdown indistinguishable
// from a disk fault.

// ReadLogAppendSeqMismatch marks an append whose seq is not the
// readable log's tip — the seq-allocator/readlog density contract
// (the #244 regression tripwire). Fires alongside the panic at
// internal/ingest/readlog.go.
func ReadLogAppendSeqMismatch(got, want uint64) {
	assert.Unreachable("a readable log append seq diverged from the tip",
		map[string]any{"got": got, "want": want})
}

// ReadLogDurableRegressed marks the durable watermark moving backward.
func ReadLogDurableRegressed(from, to uint64) {
	assert.Unreachable("the readable log durable watermark regressed",
		map[string]any{"from": from, "to": to})
}

// ReadLogDurableBeyondTip marks the durable watermark passing the
// append tip — metadata claiming durability for events that were
// never appended.
func ReadLogDurableBeyondTip(durable, tip uint64) {
	assert.Unreachable("the readable log durable watermark passed the tip",
		map[string]any{"durable": durable, "tip": tip})
}

// ReadLogNonDenseWindow marks a cursor read finding the resident
// window non-dense. Uniquely valuable among the readlog guards: its
// panic lands in a net/http handler goroutine and is swallowed by the
// stdlib recover, so without this probe the failure is invisible.
func ReadLogNonDenseWindow(idx, entries, base, tip uint64) {
	assert.Unreachable("a readable log read found a non-dense resident window",
		map[string]any{"idx": idx, "entries": entries, "base": base, "tip": tip})
}

// PreparedBlockForeignOwner marks a prepared block committed to a
// writer that did not prepare it (segment/writer.go guard).
func PreparedBlockForeignOwner() {
	assert.Unreachable("a prepared block was committed to a writer that did not prepare it", nil)
}

// PreparedBlockDoubleCommit marks a prepared block committed twice.
func PreparedBlockDoubleCommit() {
	assert.Unreachable("a prepared block was committed twice", nil)
}

// PreparedBlockOrderViolation marks prepared blocks committed out of
// their prepare order — the async-flush pipeline's ordering contract.
func PreparedBlockOrderViolation(got, want uint64) {
	assert.Unreachable("prepared blocks were committed out of prepare order",
		map[string]any{"got": got, "want": want})
}

// SealWithOutstandingPrepared marks a seal starting while prepared
// blocks are uncommitted; the drainMu + asyncJobs.Wait protocol exists
// to make this precondition hold at rotation (segment/seal.go guard).
func SealWithOutstandingPrepared(outstanding uint64) {
	assert.Unreachable("a seal started with uncommitted prepared blocks outstanding",
		map[string]any{"outstanding": outstanding})
}

// BackfillForcedBatchExcludedCompletion marks the completion batcher's
// force guard: a forced (drain/terminal) durable batch excluding an
// appended completion would let saveBatchCursor advance the listRepos
// cursor past non-durable events — a permanent silent archive gap.
func BackfillForcedBatchExcludedCompletion(did string, lastSeq, nextSeq uint64) {
	assert.Unreachable("a forced durable batch excluded an appended backfill completion",
		map[string]any{"did": did, "last_seq": lastSeq, "next_seq": nextSeq})
}

// RuntimeGoroutinePanicked is the choke point inside goroutineRoot's
// recover block: one line converts every errgroup-goroutine panic —
// including sites not individually instrumented and future ones —
// into a named property, immune to the exit-0 race. The stack is
// truncated so a pathological trace cannot bloat the emission.
func RuntimeGoroutinePanicked(goroutine string, recovered any, stack []byte) {
	const maxStack = 4096
	if len(stack) > maxStack {
		stack = stack[:maxStack]
	}
	assert.Unreachable("a jetstream runtime goroutine panicked",
		map[string]any{"goroutine": goroutine, "panic": fmt.Sprint(recovered), "stack": string(stack)})
}

// ColdReplayNoProgress marks the cold-replay no-progress guard
// (internal/subscribe/replay.go): its error is returned to ONE
// subscriber connection and dies there — no metric, no fatal
// escalation — so without this probe Antithesis structurally cannot
// see it fire (Q15).
func ColdReplayNoProgress(current, stopSeq uint64) {
	assert.Unreachable("cold replay made no progress inside a resident window",
		map[string]any{"current": current, "stop_seq": stopSeq})
}

// DropCounted is the Q16 non-vacuity floor: it fires whenever any
// registered (populated) drop-counter cell increments, proving the
// ingest validation gate ran — without it, a passing missing_block
// Unreachable is indistinguishable from the gate never running.
func DropCounted() {
	assert.Reachable("a backfill or live record drop was counted", nil)
}

// ── Dictionary rotation: the client refreshDict arms (Q19) ───────────
//
// internal/client is not linked into the SUT binary (verified:
// go list -deps ./cmd/jetstream), so these probes fire only from the
// thick client inside the workload container. They are the two
// recovery outcomes of a server-side dictionary rotation
// (internal/client/live.go refreshDict), unobservable from outside
// the client except by fragile inference.

// ClientDictRefetched marks the refetch-success arm: the rotated
// dictionary was refetched, its ID differed from the rejected one, and
// the decoder was swapped — the reconnect that follows negotiates the
// new ID. The message names what this site witnesses (the swap), not
// the reconnect that has not happened yet.
func ClientDictRefetched() {
	assert.Reachable("the thick client refetched a rotated dictionary and swapped its decoder", nil)
}

// ClientDictShedCompression marks the degradation arm: the refetch was
// unavailable, failed, or returned the just-rejected ID (the A->B->A
// race / mixed-fleet case), so the consumer sheds compression for its
// lifetime — the tail must keep flowing.
func ClientDictShedCompression() {
	assert.Reachable("the thick client shed compression after a failed dictionary refetch", nil)
}

// BackfillDropMissingBlock marks the structurally-empty (backfill,
// missing_block) drop-counter cell (Q16: fail-loud on missing backfill
// blocks is intended; tolerance is scoped to live diff CARs). Placed
// at the counter choke point so any future call site in any package
// trips it automatically.
func BackfillDropMissingBlock(n int) {
	assert.Unreachable("a backfill record drop was counted as missing_block",
		map[string]any{"count": n})
}

// ── Cutover-seam engine probes (internal/client/engine.go) ───────────
//
// The §14 re-backfill loop's branch outcomes are invisible from outside
// the client, so these fire at the engine's own decision points. Like
// the refreshDict probes above, internal/client is not linked into the
// SUT binary (go list -deps ./cmd/jetstream), so they only ever run in
// the workload container's thick client.

// ClientCutoverMonotonic guards the max(sealedTip, cursor) invariant at
// the cutover site: within one run, each cutover cursor must be at or
// above the previous one, or the live dedup floor and the matcher floor
// both regress. AlwaysOrUnreachable because the engine only computes a
// SECOND cutover after a §14 re-backfill cycle, and a session with no
// cycle legitimately never evaluates it. sealedTip and cursor are the
// max() inputs, carried so a firing shows which one regressed.
func ClientCutoverMonotonic(prev, cutover, sealedTip, cursor uint64) {
	assert.AlwaysOrUnreachable(cutover >= prev,
		"successive cutover cursors never decrease within a session",
		map[string]any{"prev": prev, "cutover": cutover, "sealed_tip": sealedTip, "cursor": cursor})
}

// ClientCutoverResumeBranch marks which side max() picked: a cursor
// above the freshly-learned sealed tip means live delivery from the
// unsealed active segment outran sealing — the rare branch whose
// removal is the one-token mutation the cutover property targets.
func ClientCutoverResumeBranch(sealedTip, cursor uint64) {
	assert.Sometimes(cursor > sealedTip,
		"a cutover took the max() resume branch above the sealed tip",
		map[string]any{"sealed_tip": sealedTip, "cursor": cursor})
}

// ClientSeamFlushPushed marks the pre-sweep seam flush finding buffered
// live rows to push (engine.go's hazard 2: without that flush, archive
// rows from the next sweep overtake older buffered live rows). rows is
// the batcher's occupancy just before the flush; a concurrent flusher
// tick may have drained it already, in which case the rows were still
// delivered before the next sweep and the claim holds.
func ClientSeamFlushPushed(rows int) {
	assert.Sometimes(rows > 0,
		"the re-backfill seam flush pushed buffered live rows before the next sweep",
		map[string]any{"rows": rows})
}

// ClientRebackfillStallBudget observes the anti-ping-pong stall counter
// on every non-advancing §14 cycle. Report-only. Under a monotone floor
// the exhaustion arm is structurally excluded: a too-old rejection means
// the cutover sat below the floor, the floor is some sealed segment's
// MinSeq, so the fresh sweep re-learns a sealed tip at or above that
// floor and the resume advances — unless the floor moved inside the
// ms-wide rejection-to-plan window, or a crash-recovery regressed the
// floor/seqs (Q9). Sometimes rather than Unreachable is the evidence
// correction's agreed shape: an Unreachable would fail on exactly that
// legitimate Q9 coincidence, which this property does not own.
func ClientRebackfillStallBudget(exhausted bool, resume uint64, cycles int) {
	assert.Sometimes(exhausted,
		"a stream exhausted the re-backfill stall budget with ErrFatal",
		map[string]any{"resume": resume, "cycles": cycles})
}
