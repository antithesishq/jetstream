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
