//go:build !antithesis

package dst

// ServeStarted is a no-op in the default build. See dst_enabled.go.
func ServeStarted() {}
