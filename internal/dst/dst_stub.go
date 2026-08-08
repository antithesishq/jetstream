//go:build !antithesis

package dst

// No-op stubs. See dst_enabled.go for the real definitions and the
// paired-definition discipline.

func ServeStarted() {}

func CursorV1ClampedBelowFloor()      {}
func CursorV2RejectedBelowFloor()     {}
func CursorFutureSeqServedLiveTip()   {}
func CursorResolvedWriterNotStarted() {}
func CursorTimestampFloorClamped()    {}
func CursorTranslateOpenedSegment()   {}

func SubscribeV2ZstdNegotiated()       {}
func SubscribeV2DictRejected()         {}
func SubscriberShedAdversariallySlow() {}
func SubscribeColdReadServed()         {}

func PhaseMergingReached()        {}
func PhaseSteadyStateReached()    {}
func SegmentRotated()             {}
func CompactionPassCompleted()    {}
func CompactionRewroteSegment()   {}
func LiveConsumerReconnected()    {}
func BackfillRepoDownloadFailed() {}

func PlanBackfillServed()     {}
func GetSegmentServedFull()   {}
func GetSegmentServedRanged() {}
func GetBlockServed()         {}

func FilterDroppedByDIDFilter()        {}
func FilterDroppedByCollectionFilter() {}
func FilterPrefixCollectionMatched()   {}
func OptionsUpdateApplied()            {}
func RequireHelloGateOpened()          {}
func OversizeEventDropped()            {}
func SyncEventSkippedOnV1Wire()        {}
func V1DeflateNegotiated()             {}
func V1CustomZstdOptIn()               {}
func V1BothCompressionSchemesRefused() {}
func HotReadServed()                   {}

func ListSegmentsServed()          {}
func GetZstdDictionaryServed()     {}
func GetZstdDictionaryWrongID404() {}
func GetSegmentUnknownName404()    {}
func PlanBackfillPaginated()       {}
func XrpcRejectedNotReady()        {}

func ReadableLogEvicted()            {}
func BackfillAsyncFlushCompleted()   {}
func MergeDiscoveryDiscoveredDID()   {}
func LiveAsyncResyncObserved()       {}
func StaleAsyncResyncDropped()       {}
func BackfillRetrySucceeded()        {}
func RecoveredIntoMergingPhase()     {}
func RecoveredIntoSteadyStatePhase() {}

// Q15 tripwire probes.

func ReadLogAppendSeqMismatch(got, want uint64)                                 {}
func ReadLogDurableRegressed(from, to uint64)                                   {}
func ReadLogDurableBeyondTip(durable, tip uint64)                               {}
func ReadLogNonDenseWindow(idx, entries, base, tip uint64)                      {}
func PreparedBlockForeignOwner()                                                {}
func PreparedBlockDoubleCommit()                                                {}
func PreparedBlockOrderViolation(got, want uint64)                              {}
func SealWithOutstandingPrepared(outstanding uint64)                            {}
func BackfillForcedBatchExcludedCompletion(did string, lastSeq, nextSeq uint64) {}
func RuntimeGoroutinePanicked(goroutine string, recovered any, stack []byte)    {}
func BackfillDropMissingBlock(n int)                                            {}
func ColdReplayNoProgress(current, stopSeq uint64)                              {}
func DropCounted()                                                              {}
func ClientDictRefetched()                                                      {}
func ClientDictShedCompression()                                                {}

// Cutover-seam engine probes.

func ClientCutoverMonotonic(prev, cutover, sealedTip, cursor uint64)        {}
func ClientCutoverResumeBranch(sealedTip, cursor uint64)                    {}
func ClientSeamFlushPushed(rows int)                                        {}
func ClientRebackfillStallBudget(exhausted bool, resume uint64, cycles int) {}
