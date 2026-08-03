# upstream-fault-never-exits-the-daemon

Added during the evaluation pass (coverage-balance lens) to fill a gap: the
repo's single loudest claimed guarantee had no property. Recommended by the
liveness/degradation discovery pass, which found the mechanism but did not
write it up.

## What led to this property

`specs/invariants.md` states the boundary as two halves of one rule:

> **Crash loud on our own corruption; never crash on bad upstream data.**
> Invalid *internal* state … should crash the process loudly. Invalid
> *upstream* data … must never crash, stop, or exit the server.

`AGENTS.md` repeats it ("Never crash, and never corrupt data … Treat all
upstream relay/firehose/backfill data as user input"). It is the most
frequently restated guarantee in the repo. Nothing tests the *boundary
decision itself* — the fuzz targets test that individual parsers don't panic,
and the ingest validation gate has metric-level coverage, but no test asks
"can an upstream-only fault take the process down?"

## The mechanism

The failed-repo retry runner decides fatal-vs-transient by **substring
matching the error message**:

```go
// internal/ingest/backfill/retry.go:490-499
func isLocalRetryError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ingest:") ||
		strings.Contains(msg, "append batch") ||
		strings.Contains(msg, "drain durable repo rows") ||
		strings.Contains(msg, "complete repo")
}
```

Verified propagation path to process exit:

1. `processCandidate` (`retry.go:312-315`) — `if isLocalRetryError(err) { return err }`,
   i.e. it is returned *instead of* being recorded as a transient failure with
   backoff.
2. `RunFailedRepoRetry`'s errgroup returns it.
3. `steady.go:116-136` wraps the runner in `g.Go(...)` and swallows **only**
   `context.Canceled`: `if errors.Is(err, context.Canceled) { return nil }; return err`.
4. `runSteadyState`'s `g.Wait()` (`steady.go:139`) → `orchestrator.Run` →
   `Runtime.Run`'s `g.Wait()` (`runtime.go:686`) → non-zero process exit.

So a `true` from that substring match is a process exit.

## What goes wrong if the property is violated

Two opposite failure directions, and the string match sits between them:

- **False positive → daemon exits on upstream input.** The four needles are
  generic English fragments. `"complete repo"` and `"append batch"` are
  especially weak. An upstream-controlled string — a PDS error body, a DID, a
  handle, a URL echoed into an xrpc error, a relay-supplied error message —
  that happens to contain one of them turns an ordinary upstream fault into a
  crash of a "mission-critical, long-lived server daemon." That directly
  violates the first half of the invariant.
- **False negative → real local corruption is swallowed.** A genuine ingest or
  store failure whose message lacks all four fragments is recorded via
  `RecordRetryFailure` with backoff and a `WARN` log, then retried up to
  `MaxDelay` (7d). That violates the second half — crash-loud on our own
  corruption — and it is the quieter, more dangerous direction.

Note the adjacent unconditional-fatal paths in the same file:
`scanDue`'s `decodeRepoStatus` and `ParseDID` errors (`retry.go:257,271`)
propagate as fatal with no classification at all. A malformed `repo/<did>` key
is arguably our own corruption (fatal is right), but a DID that fails
`ParseDID` could have arrived from `listRepos` — i.e. from upstream.

## Why Antithesis is the right tool

The property is about the *classification boundary under real upstream
adversity*, which needs many differently-shaped upstream failures arriving at
an unpredictable point in the retry loop's lifecycle:

- Network faults, congestion and partitions between the jetstream and
  simulator containers produce timeouts, resets, and partial bodies with
  library-generated messages that vary run to run. **Q1 confirms all of these are in the
  tenant's default fault set**, so this arm needs no capability the campaign lacks.
- The simulator's own `FaultPlan` produces *application-protocol* faults the
  network layer cannot: a well-formed XRPC error envelope
  (`AddGetRepoResponseFault`), a 503 with a body (`AddGetRepoHTTPFailures`), a
  truncated CAR (`AddGetRepoCARTruncations`), a malformed PLC PDS endpoint
  (`AddPLCFault`). Those are the messages most likely to carry
  upstream-controlled text into the classifier.
  **Q6 makes this reachable and removes the blocker this file carried.** The
  `/_oracle/faults` control plane is deleted; the simulator and the oracle workload are
  **one process**, so the `FaultPlan` is mutated **directly, by Go pointer**. The old
  obstruction — `cmd/simulator`'s `NewHandler` passing `nil` and only
  `NewHandlerWithOptions` accepting a plan — is gone, because the merged binary
  constructs its own handler with whatever `HandlerOptions` it wants.
- The failed-repo retry loop only runs in steady state and only over
  `StatusFailed` rows, so the workload must first *cause* failures (upstream
  faults during bootstrap) and then keep them failing.

A `go test` harness can construct one error and assert one classification. It
cannot enumerate the message space a hostile or merely unlucky upstream
produces.

### A topology consequence that improves this property (Q6)

Merging sim+workload puts the **client→jetstream link and the upstream→jetstream link in
the same fault domain**, which Q6 records as the cost of the merge and the reason a third,
thin client container exists. For *this* property that coupling is not a cost — it is the
reason to prefer the application-protocol arm:

- A **network** fault on the merged container's link is no longer "upstream-only." It also
  degrades the workload's own client reads, so the liveness observation (`/metrics` still
  answering, `phase` still `steady_state`) becomes harder to take at the moment it matters.
- An **application-protocol** fault has no such problem: the `FaultPlan` corrupts what the
  simulator *serves* while every socket stays healthy, so the workload can keep polling
  throughout. That is a genuinely *upstream-only* fault in the strict sense this property
  needs, and it is also the arm most likely to reach the substring classifier.

**Recommendation: make the `FaultPlan` arm primary and the network arm the
realistic-but-noisier complement.** If the liveness poll must survive a network fault
window, take it from the **thin client container** instead, which is a separate fault
domain.

## Instrumentation

Cross-referenced against `existing-assertions.md`: **no Antithesis SDK
assertions exist anywhere in the codebase**, so everything below is missing,
not partial.

- Workload-side, needs nothing new in the SUT: `Always` on process liveness
  across an upstream-only fault window (container still running, `/metrics`
  still answering, `phase` still `steady_state`). Sufficient to catch the false
  positive.
- Workload-side anti-vacuity: `Sometimes` that a retry attempt actually failed
  and was recorded with backoff, from `jetstream_backfill_*` retry counters —
  otherwise the `Always` passes on a run where the retry loop never ran.
- **SUT-side would be much stronger and is cheap, and Q2 makes it available now.** An
  assertion at the `isLocalRetryError` decision point recording which branch was taken and
  the error's origin (upstream transport vs. local ingest). That distinguishes
  "classified correctly" from "never exercised," which the black-box liveness
  check cannot. The natural shape is a `Reachable` on the local-error branch
  plus an `Always` that the branch was not taken for an error wrapping an
  upstream transport error.
  **Superseded framing:** this bullet previously ended "Requires the SDK in the SUT image —
  see the topology's day-1/day-2 split." Q2 approves the SDK behind a paradedb-style
  `internal/dst` build-tag wrapper (paired definitions: `dst_enabled.go` under
  `//go:build antithesis`, `dst_stub.go` under `//go:build !antithesis`), so **there is no
  day-1/day-2 split any more** — the instrumented image is a planned build. Two caveats to
  carry: `internal/dst` does not exist in the repo yet and the SDK is absent from `go.mod`
  (Q2 is a decision, not a landed change); and a Go build tag removes the SDK from the
  *binary* but **not from `go.mod`/`go.sum`**, which is a live question against the
  `AGENTS.md` whitelist.
- **The false-positive direction is more observable than a panic would be (Q15).** An
  `isLocalRetryError` misclassification propagates as a **returned error**, and Q15's
  inversion applies: returned errors set `g.err`, so `Run` returns non-nil and the process
  exits **deterministically** nonzero — they take the one path the `goroutineRoot` exit-0
  race cannot touch. So the day-1 black-box form of this property (exit 1 with
  `jetstream: <err>` and no panic marker) is **reliable**, unlike the exit-code checks
  `no-unexplained-daemon-exit` has to avoid. Worth stating explicitly, because the two
  properties look superficially similar and only one of them can trust the exit status.
- Better still, and a code change rather than instrumentation: replace the
  substring match with typed sentinels (`errors.Is` against `ingest.ErrX`).
  The repo already has `internal/ingest/errors.go`. `specs/gotchas.md` records
  a closely related lesson — "There are several copies of the 'is this just
  cancellation?' classifier — grep them all" — so error classification here is
  known-fragile ground.

## Open Questions

- Are the four substrings reachable from an upstream-controlled string? This is
  the crux: if `xrpc` error wrapping cannot place a PDS-supplied body into a
  message that also lacks all four needles, the false-positive direction is
  unreachable and this property collapses to the false-negative direction only
  (which is still worth testing, but is a `Sometimes` about swallowing rather
  than an `Always` about liveness). Needs a trace of every error-wrapping site
  between the xrpc client and `processCandidate`'s `err`.
- Is `isLocalRetryError` intended as a *fatal* classifier or merely a
  "don't record backoff for this" classifier? The function name says the
  latter; the propagation path implements the former. If the intent is the
  latter, the defect is at `steady.go:116-136` (which should classify before
  returning) rather than in the matcher, and the fix location changes.
- Should `scanDue`'s `ParseDID` failure be fatal? A DID that arrived from
  `listRepos` is upstream data; a DID that failed to round-trip through pebble
  is our corruption. The code cannot currently tell them apart because both
  land in the same key space. **Now cheaply reachable (Q6):** the merged container can
  make `listRepos` return a malformed DID by direct `FaultPlan` mutation, so this moves
  from "code-reading question" to "arrange it and watch."
- **Newly raised: does the liveness observation itself survive the merged fault domain?**
  The `Always(process alive)` check reads `/metrics` and `phase` from the SUT. If it is
  taken from the merged sim+workload container while a *network* fault is degrading that
  container's link, a failed poll is ambiguous between "the daemon exited" and "my own
  link is broken." Options: take the poll from the thin client container, use the
  `FaultPlan` arm (no network fault at all), or require two consecutive failed polls plus
  a `process_start_time_seconds` change. Needs a decision before implementation.
  `(newly raised)`
- **Newly raised: does the `Sometimes` anti-vacuity clause still have a counter to read?**
  The clause is "a retry attempt actually failed and was recorded with backoff", read from
  `jetstream_backfill_*` retry counters over `/metrics`. That still requires
  `JETSTREAM_DEBUG_ADDR` (Q6 confirms the debug listener remains a hard prerequisite), and
  it must be read from a container whose link to the SUT is healthy — the same question as
  above. `(not investigated)`

### Investigation Log

#### Does a `true` from `isLocalRetryError` actually reach process exit?

- Examined: `internal/ingest/backfill/retry.go:257,271,310-325,482-499`;
  `internal/ingest/orchestrator/steady.go:112-140`;
  `internal/jetstreamd/runtime.go:686` (errgroup wait).
- Found: yes, confirmed end to end. `processCandidate` returns the error
  (`:312-315`), `steady.go:117-135` swallows only `context.Canceled`, and both
  enclosing `g.Wait()` calls propagate. No timeout, no recovery, no
  reclassification anywhere on the path.
- Found: the sibling paths at `retry.go:257,271` are unconditionally fatal with
  no classification at all.
- Not found: whether any error-wrapping site between the xrpc transport and
  `processCandidate` can splice upstream-controlled text into the message. That
  is the remaining open question above and it decides which direction of the
  property is reachable.
- Conclusion: the propagation half is verified fact. The reachability of the
  false-positive direction is untraced, so the property's prose is written at
  the level the analysis supports ("never exits the daemon on an upstream-only
  fault") without asserting that a specific needle is reachable.
- **Strengthened 2026-08-02 (Q15).** The propagation path is not merely non-zero-exit — it
  is the *reliable* one. Q15 establishes the inversion that returned errors set `g.err`
  and therefore produce a deterministic nonzero exit, whereas panics route into
  `goroutineRoot`'s exit-0 race (133/150 exit 0). So the `isLocalRetryError` false positive
  is one of the few internal failures this campaign can detect from the exit status alone.

#### Is the application-protocol fault arm actually reachable now, and is it the right primary? (Q6 + Q1)

- Examined: Q6's resolution (control plane deleted; sim + oracle workload merged into one
  process; `FaultPlan` mutated directly; the three-container split with a thin,
  freely-faultable client driver; the fault-domain cost of the merge, quoting
  `client_observer_test.go:150-156` on the upstream-vs-client-path gap); Q1's resolution
  (default fault set enabled: network, congestion, partitions, node hang, CPU throttle);
  this file's prior note that `internal/simulator/http/faults.go` is reachable only via
  `NewHandlerWithOptions` while `cmd/simulator`'s `NewHandler` passes `nil`.
- Competing reading named before looking: "merging the simulator into the workload is
  neutral for this property — it changes who calls the fault API, not what the fault
  does."
- Found (discriminating): it is not neutral, in both directions. **Positively**, the
  `NewHandler`-passes-nil blocker disappears entirely, because the merged binary builds its
  own handler; the arm this file called "once reachable" is now simply reachable, with no
  new endpoint, no protocol, and no code in the shipped simulator binary.
  **Negatively**, the merge collapses the upstream link and the privileged client's link
  into one fault domain, which is precisely the ambiguity this property's liveness
  observation cannot tolerate.
- Found: the two effects point at the same conclusion — prefer the `FaultPlan` arm, which
  needs no network fault at all and therefore leaves every link healthy while the *data*
  is adversarial. That is a stricter reading of "upstream-only" than the network arm ever
  achieved, and it is also the arm most likely to splice upstream-controlled text into an
  error message, which is the property's crux.
- Not found: any remaining prerequisite for the `FaultPlan` arm. Q18 separately retired the
  last planned simulator XRPC additions, so the simulator needs no new endpoints at all.
- Conclusion: the arm is unblocked and should be primary. Recorded as a recommendation
  above, together with the new open question about where the liveness poll is taken from.
