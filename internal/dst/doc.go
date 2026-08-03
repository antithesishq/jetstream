// Package dst is the deterministic-simulation-testing seam between
// jetstream and the Antithesis SDK. Production code calls the exported
// functions here and never imports the SDK directly.
//
// The package follows a paired-definition discipline (modeled on
// paradedb's dst crate): every exported function is written twice, once
// real in dst_enabled.go under the `antithesis` build tag and once
// empty in dst_stub.go under its negation. The default build therefore
// compiles the whole package to nothing, and the shipped binary does
// not link the SDK.
//
// Each assertion gets its own named function whose message is an inline
// constant string literal at the SDK call site. Antithesis assertion
// cataloging statically extracts these constants at instrumentation
// time, so messages must never be built at runtime or passed through a
// variable.
package dst
