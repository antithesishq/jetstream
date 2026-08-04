//go:build antithesis

package dst

import (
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
