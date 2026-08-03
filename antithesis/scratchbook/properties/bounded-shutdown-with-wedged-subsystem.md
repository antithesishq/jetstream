# bounded-shutdown-with-wedged-subsystem

> **Reframed by Q13 (2026-08-02) onto #299, not #316.** Bounded self-exit **is** the
> intent at every layer the team wrote, so the property is real and worth writing. It is
> also **not vacuous**, because the workload issues the signal itself and therefore knows
> which signal it sent — which resolves the earlier "cannot distinguish the two
> termination variants from outside" finding. The defect is **compositional**: the bounded
> machinery is unreachable in production wiring. Expected **PASS** on the nominal path,
> genuinely at risk under faults.

## The headline: bounded self-exit is the intent, and it is unreachable in production

Every layer the team wrote chooses "exit dirty, WAL recovers" over "wait forever":

- `stopRun` (`internal/jetstreamd/runtime.go:798-814`) cancels, then selects on `<-done`
  **and on `<-ctx.Done()`**, returning `ctx.Err()` on timeout. Verified.
- `Close` (`:729-733`) treats that timeout as a degradation it logs and continues past:
  `"runtime run did not drain within budget; leaving shared stores open"`.
- The import drain uses the same degrade-don't-hang pattern (`:743-758`), with the
  reasoning inline: closing pebble under a live writer "converts a slow shutdown into a
  panic, so we leave the store open and let process exit tear it down — pebble's WAL
  recovers cleanly on the next boot."
- The client drain is **explicitly bounded** (`:644-651`): rooted at `context.Background()`
  and bounded by `ClientDrainTimeout` "so a wedged client can't delay exit past the
  budget."

So hang-and-be-hard-killed is **not** the accepted design. The reading this file
previously carried — that `Close`'s "the process is exiting regardless" comments imply
hard-kill is accepted — was **too generous to the current behaviour** and is superseded.

**The real finding (Q13): in production wiring, none of those budgets bound the actual
exit path.** Verified at `cmd/jetstream/main.go:481-503`:

```go
func runServe(ctx context.Context, cmd *cli.Command) error {            // :481
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	...
	runErr := rt.Run(runCtx)                                            // :493  <-- blocks first
	shutdownCtx, cancel := context.WithTimeout(context.Background(),
		cmd.Duration("shutdown-timeout"))                               // :494  <-- created only after
	defer cancel()
	closeErr := rt.Close(shutdownCtx)                                   // :499
```

`runServe` blocks on `rt.Run(runCtx)` **first** and creates the shutdown-timeout context
only *after* `Run` returns. So the bounded `stopRun` machinery is **structurally
unreachable in production**: if any errgroup member fails to unwind on ctx cancel —
`steady.go:139`, `runtime.go:686`, or the bare `for batch, err := range client.Events(ctx)`
at `consumer.go:493-506` — `g.Wait()` blocks forever and `Close` never even starts. #299
proves the wedged-consumer state is reachable in production.

This is the Q9/Q10 bucket: intent documented and partially implemented, not enforced end
to end.

## Why the reframe moved off #316

**#316's mechanism is structurally unreachable in a container topology.** Its wedge is
"instead of firing or completing the **injected steady-phase crashpoint**" under the
**strict-memory VFS** — and production wires a **nil** crashpoint injector. Neither
ingredient exists in the Antithesis harness. The evidence below about #316 is retained
because it establishes that `Runtime.Run` *can* hang unboundedly and that the report is
not a toolchain artifact — the structural cause is shared with #299 — but #316 is no
longer the property's motivating incident.

## Superseded framing (kept, not deleted)

Issue **#316** (OPEN) is direct primary evidence that `Runtime.Run` can block forever in its
errgroup instead of completing a lifecycle transition:

> the short suite timed out after 10 minutes in
> `TestOracle_PowerLossCrashPointsStrictMem/after-steady-phase-before-steady-run`. The case
> reaches simulator bootstrap, then **blocks in `jetstreamd.Runtime.Run` waiting for its
> errgroup** instead of firing or completing the injected steady-phase crashpoint.

Validated as a real system-side hang rather than a toolchain artifact — the issue explicitly
rules out the competing explanation: "This is not caused by the Go 1.26.5 upgrade. The exact
isolated case also times out from an untouched HEAD archive under the previously pinned
Go 1.26.4 toolchain", with the attribution method recorded (nixpkgs rev
`e8273b29fe1390ec8d4603f2477357555291432e`, `git archive HEAD`, "the isolated case timed out
after 60 seconds with `Runtime.Run` waiting in `errgroup.Wait`"). The follow-up comment
confirms it is not test-specific: the seeded wrapper
`TestOracle_PowerLossSeededRandomCrashPointsStrictMem` "selects the same
after-steady-phase-before-steady-run crashpoint and **wedges identically**". Its own DoD asks
for "a bounded test assertion [that] identifies the blocked lifecycle component instead of
relying on the package-wide 10-minute timeout" — i.e. this property.

Issue **#299** is the production analogue: a wedged live-consumer goroutine (parked in
atmos's iterator with the relay socket alive) does not return an error, so
`orchestrator.runSteadyState`'s `g.Wait()` (`internal/ingest/orchestrator/steady.go:139`)
never returns, so `Runtime.Run`'s `g.Wait()` (`internal/jetstreamd/runtime.go:686`) never
returns. #299's comment notes the process was left running deliberately with "both HTTP
listeners remain healthy; only ingest is stalled" — a process in that state has no bounded
exit path.

## The shutdown contract and its budgets

- `--shutdown-timeout` default **5 s** (`cmd/jetstream/main.go:194-197`), lowered from a
  larger value in #280.
- `--client-drain-timeout` default **10 s** (`cmd/jetstream/main.go:200-203`) — note this
  **exceeds** the shutdown timeout, and the two bound different things.
- `docs/README.md:643-645` (§7.1) puts the burden on the operator: "If you raise
  `JETSTREAM_SHUTDOWN_TIMEOUT`, configure the container or orchestrator stop grace to be at
  least that long so Jetstream is not hard-killed mid-shutdown." Nothing states an
  end-to-end bound on process exit.

### Documentation defect to record (Q13)

The 10 s-vs-5 s relationship this file previously flagged as an open question is
**answered, and both readings are true**: the drain being outside the shutdown budget is
deliberate (separate flag at `cmd/jetstream/main.go:199-204`, separate `Background`-rooted
context at `runtime.go:649-654`, defaults pinned by `serve_test.go:70-71`) — *and*
§7.1 names only `JETSTREAM_SHUTDOWN_TIMEOUT` for sizing stop grace, while the graceful
path's true bound at defaults is ≥ 10 s (drain) plus `Close`'s work, and pebble's `Close`
fsyncs are not ctx-bounded at all.

> **An operator following §7.1 exactly (stop-grace = 5 s) gets hard-killed mid-drain by a
> perfectly healthy shutdown.**

**Doc fix to recommend:** stop-grace should be sized
`CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT` + slack, not `SHUTDOWN_TIMEOUT` alone. This is a
separate, cheap, real finding independent of whether the property is ever run.

The teardown path, `internal/jetstreamd/runtime.go`:

- `:652-660` `client_drain` — waits for `gctx.Done()`, then `tail.Shutdown(drainCtx)` with a
  `context.Background()`-rooted `ClientDrainTimeout`. Deliberately in the errgroup "so
  g.Wait() blocks on the drain: the process must not exit out from under a half-sent close
  handshake." So the drain *extends* `Run`.
- `internal/subscribe/tail.go:241-286` `Shutdown` — fans closers out one goroutine each and
  returns `ctx.Err()` on deadline, abandoning stragglers. Bounded. Good.
- `:686-690` `runErr = g.Wait()` — the single join point. **Any** goroutine that fails to
  return on ctx-cancel hangs the process indefinitely; there is no timeout around `g.Wait()`.
- `:798-815` `stopRun(ctx)` — cancels and waits on `runDone` with a ctx; returns `ctx.Err()`
  if it does not drain.
- `:722-796` `Close` — the *degraded* teardown. When `runDrained` or `importDrained` is
  false it deliberately **leaves shared stores open** and logs, rather than closing pebble
  under a live writer: "Closing pebble under it converts a slow shutdown into a panic, so we
  leave the store open and let process exit tear it down — pebble's WAL recovers cleanly on
  the next boot." So the intended end-state for a wedged subsystem is "exit the process and
  recover from the WAL" — but nothing forces the exit.

## The crash-loud posture (and what it does NOT cover)

`internal/jetstreamd/runtime.go:693-717` `goroutineRoot` wraps every long-lived goroutine:
it recovers a panic (`:695-696`), logs it structured with build metadata, and then
**re-panics** (`:712`). `docs/README.md` §7.1 documents this ("the runtime also logs
panics from long-lived goroutine roots in structured logs with build metadata before
re-panicking").

> **Stale claim corrected (Q15).** This paragraph previously concluded "so panics do
> terminate the process." **They do not, reliably.** `no-unexplained-daemon-exit` measured
> **133/150 exit 0** after a `goroutineRoot` panic in a faithful replica: the deferred log
> write happens *before* errgroup's `defer g.done()` unblocks `Wait`, and `g.err` is never
> set (errgroup records only errors a function *returns*, and a panicking function never
> returns), so `Run` returns nil and `runServe` takes the clean-shutdown path. The **log
> marker is deterministic (150/150); the exit code is racy.** For this property that
> matters directly: a panic during teardown can be reported to the supervisor as a clean,
> in-budget exit — i.e. it can make this property pass for the wrong reason. Q15's
> choke-point `dst.Unreachable` at `runtime.go:696` is the fix, and the exit-status
> arm of the assertion must never be trusted on its own.

Two useful consequences for Antithesis:
- `"panic in runtime goroutine"` in the logs is a precise, high-signal marker for the
  crash-loud path being entered — and `internal/ingest/readlog.go` alone has **four** panics
  (`:113` seq mismatch, `:142` durable regression, `:144` durable beyond tip, `:176` floor
  beyond durable) plus `:196` corrupt index, all of which are internal-state assertions.
  `internal/subscribe/replay.go:167` is the cold-replay no-progress fail-loud.
- A *hang* produces none of that. Silence on both channels — no panic, no exit — is the
  #316/#299 signature.

## What goes wrong if violated

A container that never exits on SIGTERM is hard-killed by the orchestrator's stop grace. Per
`Close`'s own comments, that means pebble is torn down mid-write (WAL recovery on next boot —
designed for, but strictly worse than a clean close) and, more importantly, subscribers lose
their close frames, which is the exact harm the `client_drain` goroutine exists to prevent.
In a rolling-restart deployment a subsystem that wedges on shutdown converts a routine deploy
into an availability event, and (per #299) the wedge state is reachable in production for
hours at a time.

## Timing window

- The interesting interleaving is: put a subsystem into a degraded/blocked state (network
  fault on SUT↔relay, node hang, CPU throttle, or a compaction pass mid-rewrite), *then*
  signal shutdown. #316's wedge is at a phase boundary (`after-steady-phase-before-steady-run`),
  so the boundary between orchestrator phases is the highest-value moment to cut.
- Budget to assert: `ShutdownTimeout` + `ClientDrainTimeout` + margin ≈ 15 s + margin at
  defaults. Both are env-tunable, so the harness can shrink them.
- Antithesis's **graceful** node-termination variant sends a shutdown signal; the
  **crash-kill** variant does not exercise this path. Both are useful but they test different
  properties.

## Faults required (resolved by Q1 + Q13)

**Superseded:** this section previously said "node termination must be enabled … flag this
to the user before relying on it," and warned the property would pass vacuously without
it. Q1 resolves it, and in the *better* direction.

Node termination is not in the tenant's default fault set, but is **reachable DIY**: the
workload triggers its own node faults from an `anytime_` test command "with a small amount
of work." For this property that is not a fallback — **it is strictly better than the
platform fault**, because:

1. The workload **knows which signal it sent**. That single fact converts the property from
   vacuous to meaningful: `exit_latency <= budget` is trivially satisfied by a SIGKILL, so
   the assertion must be *guarded on having sent SIGTERM and nothing else*, and only a
   self-issued signal makes that guard writable.
2. The workload chooses **when** to send it, so shutdown can be aimed at the interesting
   moment — mid-compaction-pass, mid-backfill, while a network fault has the upstream link
   degraded, or at an orchestrator phase boundary.
3. The workload can observe the *absence* of a SIGKILL, i.e. that it never had to escalate.

**Q1 caveat that must be carried:** this is now a **workload-implemented** fault, not a
platform one, and the two have different vacuity stories. A platform fault absent from the
tenant reports PASS silently; a workload-implemented signal that never fires is detectable
by the workload itself — so assert on it. The companion
`Sometimes("a graceful shutdown completed with the drain finishing inside its budget")`
keeps the `Always` honest about coverage.

## The property (Q13 agreed shape)

> `Always("after the workload sends SIGTERM and nothing else, the process exits within
> CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT + slack, with no SIGKILL issued")`

- **Slack:** 2× the summed budget is the suggested figure.
- **Guard:** on the workload having sent the signal, so a SIGKILL run is *excluded* rather
  than trivially passing.
- **Companion:** `Sometimes("a graceful shutdown completed with the drain finishing inside
  its budget")`.
- **Expected outcome: PASS on the nominal path, genuinely at risk under faults.** The
  consumer's blocking read *is* ctx-aware (`coder/websocket.Read(ctx)` force-closes via
  `AfterFunc`, and `consumer.go:476-491` documents clean-cancel teardown). But a
  disk-latency fault stalling an fsync inside `processBatch` or pebble `Close` is not
  cancellable, and #299 implies a non-ctx-aware block somewhere inside atmos — 2.4 MB/s
  arriving that never became events means something between socket and iterator was not
  ctx-shaped. **Either failure is a real finding:** the first justifies a budget-vs-fsync
  analysis, the second is the #299-class watchdog gap.
- **Instrumentation status (Q2):** the per-`goroutineRoot` exit-latency observation this
  file previously called a prerequisite is now a **strong preference, not a
  prerequisite** — the workload-side guard supplies the missing distinguishability on its
  own. The SDK being approved behind `internal/dst` means the instrumented form is
  available if wanted (and `GhostState`-style timers that compile out under the stub build
  are the natural mechanism for it), but the property ships without it.
- **Q15 cross-link:** add the choke-point `dst.Unreachable("runtime goroutine panicked")`
  inside `goroutineRoot`'s recover block (`runtime.go:696`, before the re-panic at `:712`).
  A panic during teardown is a distinct failure from a hang, and without the choke point it
  can be *silently* mistaken for a clean exit — see `no-unexplained-daemon-exit`'s
  exit-0 race (133/150 exit 0).

## Separate fix worth recommending (Q13)

A **freshness watchdog on the live consumer.** The metric already exists
(`jetstream_livestream_last_seen_upstream_event_timestamp_seconds`,
`docs/README.md:647-663`) but only as an *operator alert*. #299's 10h34m wedge is the
argument that the process itself should reconnect or crash on staleness rather than
waiting for a human to read a dashboard. If that lands, this property's riskiest arm
becomes far less likely to fire, and `ingest-watermark-bounded-progress` inverts into its
regression guard.

## Open questions

- **Does the compositional defect have a fix that does not restructure `runServe`?** The
  minimal shape is to give `Run` its own deadline — either wrap `rt.Run(runCtx)` in a
  watchdog that force-returns after `CLIENT_DRAIN + SHUTDOWN`, or move the
  `shutdownCtx` creation *before* the `Run` call so `Close` can be entered from a timer.
  Both are small; which the team prefers changes what the property becomes afterwards
  (regression guard vs. still-a-detector). Newly raised by Q13's finding.
- **Which goroutine actually fails to unwind under fault?** Q13 names three candidates —
  `steady.go:139`, `runtime.go:686`, and the bare
  `for batch, err := range client.Events(ctx)` at `consumer.go:493-506`. The property's
  failure output cannot name the culprit without per-`goroutineRoot` instrumentation, so a
  red run is a detector result. This is the surviving half of the old #316 question, now
  scoped to production wiring rather than to the crashpoint harness. `(partial: candidates
  enumerated from code; not narrowed by observation)`
- **Is pebble's `Close` fsync the dominant term in the budget under a disk-latency
  fault?** `Close`'s degraded path deliberately *skips* closing pebble when the run did not
  drain, so the fsync cost lands only on the **healthy** path — which is the path the
  `Always` most expects to pass. If a slow fsync there blows the budget, the finding is a
  budget-sizing one, not a wedge. Worth separating the two in the failure message.
  `(not investigated)`
- **Can a compaction pass mid-`segment.Rewrite` delay shutdown past the budget?**
  `applyCompactionChunk` folds `ctx.Err()` in at `compact_deletes.go:403-415` (note: Q13
  and the catalog both cite `:405-419` — **since fixed: both `open-questions.md` and `property-catalog.md` now say `:403-415`**; the verified range is `:403-415`), and rewrites are
  per-segment atomic, but a large in-flight rewrite still has to finish or abandon its tmp
  file. `removeStaleCompactionTempsFS` exists to clean up after exactly that, which suggests
  abandonment is expected — but the timing is unmeasured. **This is now a shared
  interleaving with `compaction-progress-and-tombstone-bound`**, whose reshaped fault
  vector (Q7) is the same ctx cancellation: a workload-issued SIGTERM mid-pass serves both
  properties at once.

**Removed as answered:** "Is the intended end-state 'exit anyway' or 'hang and be
killed'?" (Q13 — bounded self-exit is the intent; the property is meaningful and the
unbounded `g.Wait()` composed with `runServe`'s ordering is the defect) and "Does
`ClientDrainTimeout` (10 s) exceeding `ShutdownTimeout` (5 s) mean shutdown overruns its
stated budget?" (Q13 — yes, and it is a documentation defect; see "Documentation defect to
record" above). "Has #316's specific hang been root-caused?" is retired as written, since
the property no longer rests on #316.

### Investigation Log

#### Is #316 a real system hang or a test/toolchain artifact?

- Examined: issue #316 body + its one comment; `internal/jetstreamd/runtime.go:571-717`
  (`Run`, `goroutineRoot`), `:722-815` (`Close`, `stopRun`);
  `internal/ingest/orchestrator/steady.go:102-139`; `internal/subscribe/tail.go:241-286`;
  `cmd/jetstream/main.go:194-203`; `docs/README.md` §7.1.
- Competing explanation named before looking: "the Go 1.26.5 toolchain upgrade broke it" /
  "the test is flaky", the ordinary non-defect causes for a test timeout.
- Found (discriminating): the issue reports the same isolated case timing out from an
  untouched `git archive HEAD` under the *previously pinned* Go 1.26.4 toolchain at a
  named nixpkgs revision — so the hang predates the upgrade. And the comment reports a
  *second, independent* test wrapper (`...SeededRandomCrashPointsStrictMem`) selecting the
  same crashpoint and wedging identically, which rules out a single test's harness bug.
- Found (mechanism plausibility, in code): `Run`'s `g.Wait()` at `:686` has no timeout, and
  `runSteadyState`'s inner `g.Wait()` at `steady.go:139` has none either. A goroutine that
  parks without honoring ctx — which #299 demonstrates is reachable in the live consumer —
  hangs both joins. So the reported symptom has a real structural cause, independent of the
  crashpoint specifics.
- Not found: identification of *which* goroutine blocks (the issue does not say, and I did not
  reproduce), and no failure-diary entry yet in `specs/oracle/` (#316's DoD asks for one, so
  it is presumably still outstanding).
- Conclusion: validated that `Runtime.Run` can hang unboundedly and that the report is not a
  toolchain or single-test artifact. **Amended by Q13:** the "central unresolved question"
  recorded here — whether unbounded `g.Wait()` is acceptable given a hard-kill backstop —
  is answered *no*, and #316 is no longer the property's motivating incident (its
  crashpoint-on-strict-memory-VFS mechanism is unreachable in a container topology, since
  production wires a nil injector). What survives from this entry is the structural fact:
  neither `g.Wait()` has a timeout.

#### Is bounded self-exit actually intended, and is the machinery reachable in production? (Q13)

- Examined: `internal/jetstreamd/runtime.go:644-660` (`client_drain` and its comment),
  `:722-760` (`Close`, the `stopRun` degradation at `:729-733`, the import drain at
  `:743-758`), `:798-814` (`stopRun`'s select on `<-done` / `<-ctx.Done()`);
  `cmd/jetstream/main.go:481-503` (`runServe`); `docs/README.md:638-645` (§7.1 stop-grace
  guidance).
- Competing explanation named before looking: "the budgets exist and are wired, so the
  bounded path is reachable and the property is a formality." That is what a reader of
  `runtime.go` alone would conclude — every budget in that file is correctly implemented.
- Found (discriminating): the composition, not the components. `runServe` evaluates
  `rt.Run(runCtx)` at `:493` as a *statement* whose value initialises `runErr`, and only
  then constructs `shutdownCtx` at `:494` and calls `rt.Close(shutdownCtx)` at `:499`. Go
  evaluates that in order, so `Close` — and therefore every budget `Close` enforces — is
  downstream of `Run` returning. There is no timer, no watchdog, and no second goroutine
  anywhere on that path. `Run` returning is a *precondition* for the bounded machinery,
  and `Run` returning is exactly what a wedged errgroup member prevents.
- Found (intent, unambiguous): the client-drain comment at `:649-651` states the design
  goal in the team's own words — the `Background`-rooted, option-bounded context exists
  "so a wedged client can't delay exit past the budget." `stopRun` selects on ctx. `Close`
  logs and continues rather than blocking. Three independent places choose bounded exit.
- Found: `Close`'s "leaving shared stores open" (`:731`) and the pebble comment at
  `:746-749` are **not** an acceptance of hard-kill; they are a choice to prefer WAL
  recovery over a panic *while still exiting*. The earlier reading in this file inverted
  their meaning.
- Not found: any path by which `stopRun`'s timeout can fire while `Run` is still blocked;
  and no test asserting an end-to-end exit latency from signal to process exit
  (`serve_test.go:70-71` pins the defaults, not the composition).
- Conclusion: bounded self-exit is intended and correctly implemented *within*
  `Runtime`, and **unreachable from `main`**. The property is viable, non-vacuous given a
  workload-issued signal, and expected to pass on the nominal path — which is itself the
  point: a green nominal run plus a red fault run localises the defect to the composition
  rather than to any one subsystem.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
