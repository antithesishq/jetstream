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
