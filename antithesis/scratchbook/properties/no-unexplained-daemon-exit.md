# no-unexplained-daemon-exit

## The rule being tested

`specs/invariants.md:21` is the repo's loudest and most-repeated rule, restated
verbatim in `AGENTS.md` §Practices:

> **Crash loud on our own corruption; never crash on bad upstream data.** These
> are two halves of one boundary. Invalid *internal* state — persistence
> corruption, fsync failures, impossible segment structure, a broken durability
> invariant — should crash the process loudly rather than limp along and risk
> corrupting the archive. Invalid *upstream* data — a malformed firehose frame, an
> over-limit field, garbage from the relay — must never crash, stop, or exit the
> server.

The catalog already has `upstream-fault-never-exits-the-daemon`, but it is scoped
to *upstream-only* faults arriving at one error classifier (`isLocalRetryError`,
`retry.go:490-499`). Nothing asserts that jetstream survives **the platform's own
fault menu** — faults on the client link, node throttling, node hang, and
combinations. That is the cheapest broad property available: zero SUT changes,
zero SDK required.

**Two scope corrections from the interview:**

- **Clock jumps are out (Q1).** Clock faults are punted, so "clock jumps" leaves the fault
  menu this property sweeps. What remains — network faults, congestion, partitions, node
  hang, CPU throttle — is the **default set** and is all available.
- **"Zero SDK required at day 1" is still true but no longer a constraint (Q2).** The SDK
  is approved behind a paradedb-style `internal/dst` build-tag wrapper, so the
  previously-day-2 SUT-side assertions are **available**, not deferred. The
  no-SDK-required form remains valuable as the *fallback that also works against a stock
  production image*, which is worth keeping deliberately rather than by necessity. Note
  `internal/dst` does not exist in the repo yet and the SDK is absent from `go.mod` — Q2
  is a decision, not a landed change.

## Exit taxonomy, read out of the code

Verified end to end through `cmd/jetstream/main.go` and
`internal/jetstreamd/runtime.go`:

| Exit | Produced by | Verdict |
|---|---|---|
| 0 | `runServe` returns nil. `Run` nils out `runErr` only when `errors.Is(runErr, context.Canceled) && runCtx.Err() != nil` (`runtime.go:686-690`), i.e. a signal arrived — **plus one unintended route, below** | acceptable *if* a signal was delivered |
| 1 | `main`'s last-resort `fmt.Fprintln(os.Stderr, "jetstream:", err); os.Exit(1)` (`main.go:83-89`). Reached by: unknown `JETSTREAM_*` var in the `Before` hook, `jetstreamd.Build` failure, any non-cancellation `g.Wait()` error (including an `isLocalRetryError` misclassification), or a `Close` error after a clean signal | **violation** unless attributable to internal corruption |
| 2 | Unrecovered panic. `golang.org/x/sync/errgroup` v0.22.0 deliberately does **not** recover — its `Go` carries a comment explaining why ("it turns f's panic stack into a mere value, hiding it from crash-monitoring tools") — so a `goroutineRoot` re-panic terminates the process | crash-loud, **required** by the invariant on internal corruption; **violation** if triggered by upstream data or an infra fault |
| 137 | SIGKILL: an Antithesis crash-kill, docker hard-kill after stop grace, **or an OOM kill** — indistinguishable from outside | not attributable without extra signal |
| 143 | SIGTERM unhandled — should be unreachable, `runServe` installs `signal.NotifyContext` for `os.Interrupt` and `syscall.SIGTERM` (`main.go:482`) | would itself be a finding |

## Finding: crash-loud is not reliably loud

This was discovered while verifying the day-1 fallback and is the most
consequential thing in this file.

`goroutineRoot` (`runtime.go:693-717`) recovers, logs `"panic in runtime
goroutine"` with build metadata, then re-panics. The intent is clear. The
realized behaviour is a **race**, because of the order in which deferred
functions run during unwinding:

1. `fn()` panics inside a goroutine started by `g.Go(r.goroutineRoot(...))`.
2. `goroutineRoot`'s deferred func runs: `recover()`, build the `debug.Stack()`
   string, `logger.Error("panic in runtime goroutine", ...)` — a synchronous
   write to the unbuffered `os.Stderr` (`opts.LogOutput` is `os.Stderr`,
   `main.go:422`; JSON handler by default, `main.go:126`) — then `panic(rec)`.
3. Unwinding continues into errgroup's own `defer g.done()`, which calls
   `wg.Done()`. **`g.Wait()` in `Runtime.Run` unblocks here.**
4. Only *then* does the runtime reach `fatalpanic`, freeze the world, print the
   traceback and `exit(2)`.

Between steps 3 and 4 the main goroutine is running concurrently. And critically,
`g.err` was never set — errgroup sets it only when `f()` *returns* a non-nil
error, and a panicking `f` never returns. So:

- `g.Wait()` returns **nil**.
- `runtime.go:687`'s cancellation suppression is not even needed; `runErr` is
  already nil, so `Run` returns nil.
- `runServe` proceeds to `rt.Close(shutdownCtx)` and returns `closeErr`.
- If `Close` succeeds, `main` returns normally → **exit 0**, with the panic
  reported as a clean shutdown.

Measured in a faithful minimal replica (errgroup v0.22.0 + the same
recover/log/re-panic body + JSON slog to `os.Stderr`, built `CGO_ENABLED=0
-extldflags=-static`):

| Runs | exit 0 | exit 2 | `"panic in runtime goroutine"` on stderr | runtime `panic:` traceback on stderr |
|---|---|---|---|---|
| 150 | 133 | 17 | **150** | 17 |

A second build with ~20 ms of work after `Wait` returned exit 2 in 100/100 runs.
So the direction is clear: the more work the post-`Wait` path does, the more
reliably the panic wins. Real `rt.Close` does substantially more than 20 ms of
work (`stopRun` with a timeout, `importer.Wait`, pebble close, manifest cancel),
so the production binary is heavily biased toward exit 2 — but **nothing enforces
the ordering**, and the fast-`Close` path can exit 0.

Two consequences that shape the property:

- The **slog marker is deterministic** (150/150) because it is written before
  `g.done()` unblocks `Wait`. It is the only reliable signal.
- The **exit code and the runtime traceback are both racy** and perfectly
  correlated with each other (17/17). A day-1 fallback resting on "non-zero exit"
  is resting on a race; rest it on the marker.

This is a defect in its own right, independent of Antithesis: an internal panic
can be indistinguishable from a graceful shutdown to any supervisor that watches
exit status (docker-compose, k8s, systemd). The minimal fix is for
`goroutineRoot` to record the panic somewhere `Run` consults — or for `Run` to
not treat a nil `g.Wait()` as success when a panic was recorded.

## Second asymmetry: handler panics never crash at all

`internal/server/server.go:125-136` sets `ErrorLog: stdErrLog` on both
`http.Server`s, and its own comment names the reason:

> Route http.Server's internal error log through slog so **panic recovery**, TLS
> handshake failures, and other server-internal messages share the same
> JSON-friendly pipeline as everything else.

So the repo knows net/http recovers handler panics. The consequence is that the
*same* internal-invariant violation has two completely different outcomes
depending on which goroutine hits it:

- **Ingest path.** `appendLocked` runs under the `orchestrator` `goroutineRoot`,
  so `internal/ingest/readlog.go:113` (append-seq mismatch) panics → marker →
  process (probably) dies. Crash-loud as intended.
- **Serve path.** A subscriber's `ReadFrom` → `ReadableLog.ReadFrom` →
  `readlog.go:196` (corrupt resident index) panics inside a net/http handler
  goroutine, which stdlib `conn.serve` recovers. Marker: `http: panic serving
  <addr>: <val>` at ERROR level through slog. Process **survives**, one
  connection dies.

**Correction (2026-08-02, Q14).** An earlier draft of this file claimed that per
#244 the recovered panic leaves `Tail.mu` poisoned. **That is stale — the
lock-poisoning was fixed in `589f632`.** At this commit every `readlog.go` panic site
is under a *deferred* unlock, and `Tail.ReadFrom` (`tail.go:123-176`) snapshots state
under `t.mu` and releases it before touching the log. A recovered serve-path panic
today poisons no mutex.

The residual is real but it is a **different latch**: the block-cache single-flight
(`internal/subscribe/blockcache.go:113-141`). The first cold reader for a key installs
`inf` in `c.inFlight`, unlocks, then runs `decode()`/`wrapEntries` with **no defer and
no recover**; `close(inf.done)` happens only on the normal path, and waiters block at
`<-inf.done` (`:125`) **with no ctx select**. So a recovered decode panic leaves
`inf.done` unclosed and the key resident forever — every later cold reader of that key
blocks permanently, un-reclaimable by client disconnect and immune to shutdown's drain
budget. Fix: a `defer` that closes `inf.done` with an error and deletes the key, plus a
ctx select on the wait.

That means "the process is alive" is not evidence of health, and "crash loud on
our own corruption" is not actually achieved on the serve path. Both markers
belong in the property, with different semantics:

| Marker | Meaning | Process outcome |
|---|---|---|
| `"panic in runtime goroutine"` | a lifecycle goroutine panicked | usually exit 2, sometimes exit 0 |
| `"http: panic serving"` | an HTTP handler panicked | survives; may wedge the block-cache single-flight latch for that key |

Because the latch wedge is only observable through its *symptom*, do not assert on it
directly here. It is covered by the `Always` liveness check folded in under Q14 — while
the relay is delivering, the durable watermark advances **and** a fresh subscriber can
connect and receive within a bound — which would also have caught #244 and #299.
**That check's home is `ingest-watermark-bounded-progress.md`**, which now carries both
conjuncts; this property cross-references it rather than duplicating it.

## The three-way split: where a panic lands decides what happens (Q15)

Only **two** `recover()` sites exist repo-wide (`runtime.go:696` = `goroutineRoot`, and
`client/downloader.go:610`), so a panic's destiny depends entirely on which goroutine it
lands in. This is the sharpest statement of the asymmetry above and belongs on the record
here:

| Panic site | Lands in | Outcome |
|---|---|---|
| `readlog.go:196` (`ReadFrom`) | **net/http handler goroutine** (via `Tail.ReadFrom` ← `runSubscriberLoop`) | recovered by stdlib — one connection dies, **process survives and silently degrades** |
| `readlog.go:113` / `:142` (sync/live) | errgroup under `goroutineRoot` | **the exit-0 race** — 133/150 exit 0 |
| `readlog.go:142` / `:144` (async) | raw `go p.commit()` (`async_flush.go:53`), no recover | **deterministically loud**, exit 2 |

So the serve surface carries two semantics at once: `runReader` is a bare `go` statement
(`handler.go:345`), and a panic *there* is process-fatal, while the same panic on the
handler goroutine is swallowed.

**The inversion worth carrying (Q15): the returned errors are more reliably loud than the
panics.** The segment-writer prepared-block trio and the completion-batcher guard
propagate as errors → `wrapSegmentPersistenceError` → `recordFatal`/orchestrator →
**`g.err` is set** → `Run` returns non-nil → deterministic nonzero exit. Errors take the
one path the exit-0 race cannot touch. This matters directly to the sibling property
`upstream-fault-never-exits-the-daemon`, whose false-positive direction is an *error*
return and therefore **deterministically** observable, unlike a panic.

## Assertions (Q14 + Q15), and one expected-to-FAIL

- **Choke point, SUT-side (Q15):** `dst.Unreachable("runtime goroutine panicked")` inside
  `goroutineRoot`'s recover block — `runtime.go:696`, **before** the re-panic at `:712`,
  with the goroutine name and stack as details. **One line converts every errgroup-goroutine
  panic into a named property**, including sites nobody instrumented and future ones. Site
  assertions name the invariant; the choke point guarantees coverage. It also removes the
  exit-code race from the picture entirely, since the assertion is emitted synchronously
  before `g.done()` unblocks `Wait`.
- **Serve path, SUT-side (Q14):** `dst.Unreachable("recovered handler panic")`, keyed off
  the `http: panic serving` log line. **Expect it to pass vacuously** — no reachable
  serve-path panic exists on current code (`readlog.go:196` needs corrupt internal state
  whose only known producer was #244's bypass, now structurally impossible since the tail
  is fed from the writer's ordered sink). Its value is converting a silent recovery into a
  triaged finding if some *other* bug produces one; do not expect a red run from it alone.
- **Workload-side, EXPECTED TO FAIL (Q15):** *"if the daemon logged `panic in runtime
  goroutine`, its exit status is nonzero."* Measured 133/150 exit **0** in a faithful
  replica. This is the artifact that motivates the product fix — `goroutineRoot` should
  `os.Exit(2)` after logging, or surface an error into the group, rather than re-panic into
  the race. Ship it red on purpose, same treatment as Q9/Q10/Q12's expected-to-fail
  properties.

## Observables

**Day 1, workload-side.** `internal/obs/metrics.go:30-33` registers
`collectors.NewProcessCollector`, so `/metrics` exports
**`process_start_time_seconds`**. A change in that value between two polls is a
precise, cheap "the daemon died and was restarted" detector, and it is the only
death detector the workload has without reading the SUT's stderr. Requires
`JETSTREAM_DEBUG_ADDR=:6060` (already a topology prerequisite).
`jetstream_build_info{version,commit,date}` is also present and pins that the
restarted process is the same build.

**Day 1, triage-side.** Both markers land on the jetstream container's stderr
(distroless `ENTRYPOINT ["/usr/local/bin/jetstream"]`, no shell wrapper, no
redirection — verified in `Dockerfile:88`), so Antithesis's log ingestion captures
them and `antithesis-query-logs` can correlate them with fault events. This is
how the *cause* of a death gets attributed after the fact; it is not available to
an in-run assertion.

**SUT-side — available now (Q2), not day 2.** The two one-line assertions listed under
"Assertions" above. One correction to what this section previously said:

> **Superseded (Q14): the handler-panic assertion does *not* need a recovery middleware.**
> `internal/server/server.go:125-137` already routes `http.Server.ErrorLog` through slog —
> verified: the comment at `:125-129` cites **"panic recovery"** explicitly as the reason,
> `stdErrLog := slog.NewLogLogger(logger.Handler(), slog.LevelError)` at `:130`, and
> `ErrorLog: stdErrLog` on the public server at `:137` (and on the debug server below).
> So stdlib's `http: panic serving …` line is already in the structured log stream and a
> property can key off it as-is. No `obs.Middleware` change, no mux wrapper.
>
> That comment is also the evidence for *intent*: the team **knows** net/http recovers
> handler panics and chose to make them observable rather than fatal. Awareness without
> enforcement still puts this in the Q9/Q10 bucket — nothing in `specs/invariants.md:21`
> carves out the serve path — but it is not pure oversight.

## How the property avoids being vacuous or a false-positive generator

The whole content of the property is the acceptable/violating distinction. The
hard part is that **the workload cannot see whether Antithesis killed the
container** — a graceful node-termination and a self-inflicted clean exit both
present as exit 0 and a restart.

The resolution is to do the strict check inside a window where node termination
cannot happen:

1. Call `ANTITHESIS_STOP_FAULTS(N)`. All platform faults stop and killed
   containers are restored, so no node-termination fault can be injected for N
   seconds. **New obligation from Q1:** node termination is no longer only a platform
   capability — it is **DIY, triggered by the workload itself from an `anytime_` test
   command** — and `ANTITHESIS_STOP_FAULTS` does **not** suppress the workload's own
   actions. The workload must therefore hold a "quiet window active" flag and **refuse to
   issue its own kill** while it is set. Without that, the quiet window's entire argument
   collapses: a self-inflicted kill inside it would be indistinguishable from the
   violation the property is looking for. This is the single most important change the
   interview makes to this property.
2. Wait for the SUT to become ready, then read `process_start_time_seconds` as
   the baseline.
3. For the rest of the quiet window, drive the daemon hard with the two classes
   of input the invariant says must never kill it: (a) adversarial *client*
   traffic — malformed cursors, oversized `options_update`, bad
   `?zstdDictionary=`, abrupt disconnects, deep replays; (b) adversarial
   *upstream* data — truncated CARs, XRPC error envelopes, `listRepos` pagination
   inconsistency, bad PLC endpoints. **(Q6: armed by mutating the simulator's `FaultPlan`
   directly, by Go pointer, inside the merged sim+workload container. The `POST
   /_oracle/faults` control plane this step previously named is deleted.)**
   **`ANTITHESIS_STOP_FAULTS` pauses only platform faults**, so the simulator's
   application-protocol faults keep running throughout the quiet window. This is
   what makes the quiet-window check non-vacuous.
4. Assert `process_start_time_seconds` unchanged at the end of the window.

Inside that window a restart is necessarily self-inflicted, so — **provided the workload
observes the no-self-kill rule in step 1** — no carve-out for node termination is required
and there is no false-positive route through it.

**Q6 also removes one restart source outright:** the merged sim+workload container **must
never be killed** (it holds the world by Go pointer), so the class of restarts that used
to be hardest to reason about — "did the platform kill the container that was doing the
observing?" — does not arise for the privileged container. The thin client driver *is*
freely killable, which does not affect this property since it observes the SUT, not the
drivers.

Outside the quiet window, the assertion has to weaken to the honest form: a
restart is *reported* (via a `Sometimes` on the restart-observed state, so
triage can find every one) but not asserted against, because it is not
attributable. Attribution is then done at triage from the markers plus the
platform's fault log. Getting this split wrong in either direction is the whole
failure mode: an unconditional `Always(no restart)` false-positives on every
node-termination fault, and a check that carves out every restart is vacuous.

The acceptable/violating table:

| Observation | Verdict |
|---|---|
| Exit 0 / restart after the workload or the platform delivered a stop signal | acceptable — this is `bounded-shutdown-with-wedged-subsystem`'s territory, not this property's |
| Exit 2 with `"panic in runtime goroutine"` whose panic value names an internal invariant (`ingest: readable log ...`, segment prepared-block, `compaction/seq` regression) | **required** by `specs/invariants.md`. Not a violation of *this* property; it is a finding for the property that owns that invariant (e.g. `shared-writer-multi-producer-seq-integrity`'s `Unreachable`s) |
| Exit 1 with `jetstream: <err>` and no marker, during a window whose only faults were network / congestion / partition / CPU throttle / node hang (Q1's default set — clock is punted) | **violation.** This is the `isLocalRetryError` shape and the pure-upstream shape. Per Q15 this verdict is **reliable**: an error return sets `g.err`, so exit 1 here is deterministic, not racy |
| Restart inside a `ANTITHESIS_STOP_FAULTS` quiet window | **violation** |
| Exit 137 with no marker and no preceding memory growth | not attributable — OOM and crash-kill are identical from outside. Open question below, **narrowed by Q7** |
| `"http: panic serving"` at any time | **violation of the crash-loud half** — an internal invariant was violated and the process kept serving |

## Standing evidence that this is not hypothetical

**Q15 supplies the standing evidence that used to be missing: an expected-to-FAIL
measurement.** The exit-0 race is not a hypothetical — 133/150 runs of a faithful replica
exited 0 after a `goroutineRoot` panic. The workload property built on it is expected red
from day one, which makes this property a *deliverable* rather than a monitor.

**#308 is OPEN** (`bug`, `testing`, maintainer-authored). Validated, and the
competing explanation was ruled out by the issue's own primary evidence, not its
title: two CI failures of `cmd/simulator` e2e tests under `-race`, on branches
whose diffs touch **no Go code** —

> The branch's diff touches only a mutant patch file and `specs/gotchas.md` — no
> Go code — so the failure is unrelated to the change.

— plus 13 clean local repro attempts. The issue's own framing of what that
means:

> Until a run captures the trace, we cannot tell whether the race is in test
> scaffolding, `internal/simulator`, or (worst case) a production path that only
> the e2e wiring exercises — the race detector does not report false positives,
> so this is a real bug *somewhere*.

The first DoD bullet (preserve race traces in CI) is DONE (commit `2e0825e`); the
race itself is still unlocated. **Honest limit:** the failing tests boot the
simulator *and* jetstream in one process, so the race may well be in test
scaffolding. It cannot be attributed to production code. What it does establish is
that a real, unlocated concurrency bug exists in code the e2e path exercises, and
a data race is exactly the class that produces an unexplained death. It is also
the strongest argument in the catalog for the instrumented image, since
thread pausing is the best available tool for locating it — **and Q2 approves it**, so
that image is now a planned build (same `Dockerfile`, one extra build arg flipping
`-tags antithesis` + `CGO_ENABLED=1` + a glibc base) rather than a hypothetical day 2.

## What goes wrong if the property is violated

A mission-critical, long-lived daemon that exits on upstream data is a remote
availability kill switch: whoever can put a record on the network can restart the
archive. Each restart costs the firehose replay window plus, per
`subscriber-seq-content-stable-across-restart`, a real hazard window where
`nextSeq` rolls back below seqs already delivered. And because of the exit-code
race documented above, the restart may be logged as a *clean* shutdown, so the
operator sees a container that "restarted normally" with no error status.

### Investigation Log

#### Does a `goroutineRoot` re-panic actually yield a non-zero process exit and a visible stderr marker in the distroless image?

- Examined: `internal/jetstreamd/runtime.go:686-717`; `cmd/jetstream/main.go:83-89,
  126,422,481-504`; `internal/obs/logger.go:56-86` and `ParseLogFormat`'s
  empty-string → JSON default; `internal/jetstreamd/options.go:55`;
  `golang.org/x/sync/errgroup@v0.22.0/errgroup.go` `Go`/`Wait`/`done`;
  `Dockerfile:56-89`. Then built a minimal replica (errgroup + the same
  recover/log/re-panic body + JSON slog to `os.Stderr`, `CGO_ENABLED=0
  -extldflags=-static`, verified statically linked) and ran it 350 times across
  two variants.
- Found: (1) errgroup v0.22.0 deliberately does not recover panics, with an
  in-source comment saying so — so nothing swallows the re-panic. (2) The
  `"panic in runtime goroutine"` JSON line reached stderr in **150/150** runs,
  because it is written before errgroup's `defer g.done()` unblocks `Wait`.
  (3) The exit code is **racy**: 133/150 exited **0** and only 17/150 exited 2,
  and the runtime's own `panic:` traceback appeared in exactly those 17. (4)
  `g.Wait()` returned `<nil>` — errgroup only records an error a function
  *returns*, and a panicking function never returns — so `Run` returns nil and
  `runServe` takes the clean-shutdown path. (5) Adding ~20 ms of post-`Wait` work
  made exit 2 win 100/100, so the real `rt.Close` biases production strongly
  toward exit 2.
- Not found: any mechanism in the repo that records the panic for `Run` to
  consult, and any test asserting the process exit status after a
  `goroutineRoot` panic. `runtime_test.go:62-69` asserts only that the log line
  contains `"msg":"panic in runtime goroutine"` — it calls `goroutineRoot`
  directly and never exercises the errgroup/exit path.
- Conclusion: **the marker is reliable; the exit code is not.** Build the day-1
  fallback on the marker (triage-side) plus `process_start_time_seconds`
  (workload-side), never on "non-zero exit". Also filed above as a defect in its
  own right, since an internal panic can be reported to a supervisor as a clean
  exit.

#### Is the marker visible given the distroless image and JSON logging?

- Examined: `Dockerfile:56-89` (distroless/static-debian12:nonroot,
  `ENTRYPOINT ["/usr/local/bin/jetstream"]`, no shell, no redirection);
  `main.go:422` (`LogOutput: os.Stderr`); `main.go:120-127` (`log-format`
  default `"json"`); `obs.ParseLogFormat` (empty string → JSON).
- Found: the marker is a JSON object on fd 2 with `"msg":"panic in runtime
  goroutine"` plus `goroutine`, `panic`, `panic_type`, `stack`, `go_version`,
  `version`, `commit`, `built`. `os.Stderr` is unbuffered, so no flush concern.
  The Go runtime's own traceback also goes to fd 2 independently of logging
  config.
- Not found: nothing in the image or entrypoint that redirects or filters
  stderr. `deployment-topology.md` recommends `init: true` in compose, which
  makes the binary not PID 1; docker-init forwards the child's exit status, so
  that does not change the taxonomy.
- Conclusion: no image-level obstacle. Distroless/no-shell is irrelevant here —
  the same conclusion `deployment-topology.md` already reached for the SUT
  container generally.

#### Can the workload distinguish an Antithesis node-termination from a self-inflicted exit?

- Examined: `references/faults.md` §Node Faults and §`ANTITHESIS_STOP_FAULTS`;
  `internal/obs/metrics.go:26-51`; the exit taxonomy above.
- Found: no. Graceful node-termination and a clean self-exit both present as a
  restart with exit 0, and exit 137 covers both crash-kill and OOM.
  `process_start_time_seconds` reliably detects *that* a restart happened but
  never *why*. `ANTITHESIS_STOP_FAULTS` closes the gap by excluding node
  termination for a bounded window, and it pauses only platform faults, so the
  simulator's application-protocol faults still run inside the
  window — which is what keeps the quiet-window assertion from being vacuous.
- Not found: any platform-side signal readable from inside the workload container
  that names the fault that was injected.
- Conclusion: the strict `Always` runs only inside quiet windows; outside them the
  property degrades to a reported-but-not-asserted `Sometimes` plus triage-time
  attribution from the two stderr markers. Tagged as the property's shape, not as
  an open question, since it is resolved.
- **Amended 2026-08-02 (Q1 + Q6).** Two corrections, one of which is a hole this entry
  did not see. (i) **The transport changed, not the substance:** Q6 deletes the
  `/_oracle/faults` control plane, so the application-protocol faults that keep the quiet
  window non-vacuous are now armed by mutating the `FaultPlan` **by Go pointer** inside
  the merged sim+workload container. The conclusion is unchanged. (ii) **The hole:** this
  entry's core claim — "`ANTITHESIS_STOP_FAULTS` closes the gap by excluding node
  termination" — was written when node termination was assumed to be a *platform* fault.
  Q1 makes it **DIY, issued by the workload from an `anytime_` command**, and
  `ANTITHESIS_STOP_FAULTS` does not suppress the workload's own actions. **The quiet
  window is therefore no longer self-enforcing**; the workload must hold a flag and refuse
  to issue its own kills inside it. Recorded as step 1 of the quiet-window procedure
  above. Without that discipline this property's strict `Always` would report a
  self-inflicted kill as a violation.

#### Are OOM kills separable from crash-kills?

- Examined: exit-status semantics (both SIGKILL → 137), `internal/obs/metrics.go`
  (Go collector registered, so `go_memstats_*` and `process_resident_memory_bytes`
  are exported).
- Found: the exit status cannot separate them. A pre-death trend in
  `process_resident_memory_bytes` / `go_memstats_alloc_bytes` is the only
  available discriminator, and it requires the workload to have been polling
  `/metrics` frequently enough to have the last sample before death.
- Not found: any cgroup-level memory signal on the jetstream `/metrics` surface,
  and no documented Antithesis signal for "this container was OOM-killed".
- Conclusion: left as an open question on the property. It matters because
  `compaction-progress-and-tombstone-bound` predicts an unbounded `tombstone.Set`
  when compaction keeps failing, which would surface here as an
  indistinguishable 137 — so the two properties can steal each other's evidence.
- **Narrowed 2026-08-02 (Q7).** Disk faults are descoped, so sustained compaction-pass
  failure is no longer reliably reachable — the available inducers (crash, node hang) are
  *episodic*, and after each one the next pass succeeds and `Tombstones.Evict` runs. That
  sibling property's tombstone arm is now flagged **weakly reachable**, so the
  tombstone-OOM route to a 137 is correspondingly unlikely. **The evidence-stealing risk
  largely evaporates**; what remains as the plausible OOM source is #300's CPU-and-memory
  burn under many concurrent cold readers. Keep polling
  `process_resident_memory_bytes`, but the discriminator is now cheap insurance rather
  than a load-bearing tie-breaker between two live hypotheses.

#### Is the Q14 correction to the #244 lock-poisoning premise complete and consistent? (Q14)

- Examined: every panic site and its enclosing lock discipline in
  `internal/ingest/readlog.go` — `append` (`:104`, `defer l.mu.Unlock()` at `:111`, panic
  at `:113`), `advanceDurable` (`:135`, `defer l.mu.Unlock()` at `:140`, panics at `:142`
  and `:145`), `evictLocked` (`:164`, panic at `:176`), `ReadFrom` (`:184`, `defer
  l.mu.RUnlock()` at `:192`, panic at `:196`); `internal/subscribe/tail.go:123-176`
  (`Tail.ReadFrom`); the correction paragraph already written into this file on
  2026-08-02.
- Competing reading named before looking: "the correction was applied to the prose but a
  poisoning path survives somewhere — e.g. `evictLocked`'s panic at `:176`, which has no
  `defer` of its own."
- Found (discriminating): the correction is **complete**. All five panics are covered:
  `:113`, `:142`, `:145` and `:196` each sit under a `defer` established earlier in the
  same function, and `:176`'s enclosing `evictLocked` is a `Locked`-suffixed helper called
  only from `append`/`advanceDurable`, both of which already hold a **deferred** unlock —
  so unwinding through it still releases `l.mu`. No panic site in the file can leave the
  lock held.
- Found: `Tail.ReadFrom` takes `t.mu` only to snapshot `readLog`/`notify`/`nextSeq` and
  **releases it at `tail.go:132`** before calling `log.ReadFrom(...)`, so the panic-prone
  call and the `out[len(out)-1]` dereference both run lock-free. Confirms the second half
  of Q14's Correction 1.
- Found: the block-cache latch claim is exact. `getOrDecode` (`blockcache.go:113`) installs
  `inf` at `:130-131`, unlocks at `:132`, calls `decode()` at `:135` and `wrapEntries` at
  `:137` with **no `defer` and no `recover`**, and reaches `close(inf.done)` only at `:140`
  on the normal path; the waiter arm at `:123-126` is a bare `<-inf.done` with **no ctx
  select**. The `delete(c.inFlight, key)` at `:144` is *after* the close, so a panic skips
  both. Verbatim as Q14 describes.
- Not found: any `recover()` in `internal/subscribe` at all, and no third lock or latch on
  the serve path with the same shape.
- Conclusion: the stale premise is fully retired and the replacement residual is verified
  at the line level. **No inconsistency remains in this file.** The one refinement worth
  recording: the fix Q14 recommends (a `defer` closing `inf.done` with an error plus
  deleting the key, and a ctx select on the wait) must close *and* delete in the same
  deferred function — closing alone would unblock current waiters but leave the key
  resident, so the next reader would take the waiter arm on an already-closed channel and
  receive a nil/stale result rather than retrying.
