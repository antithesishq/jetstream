//go:build antithesis

package dst

import (
	"github.com/antithesishq/antithesis-sdk-go/assert"
)

// ServeStarted marks the `jetstream serve` startup path: options parsed,
// runtime built, listeners about to run. It is the bootstrap property that
// proves the SDK, cataloging, and instrumentation are wired correctly.
func ServeStarted() {
	assert.Reachable("jetstream serve started", nil)
}
