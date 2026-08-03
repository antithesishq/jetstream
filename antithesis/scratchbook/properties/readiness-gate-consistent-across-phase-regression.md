---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
---

# readiness-gate-consistent-across-phase-regression

The whole public archive surface shares one readiness gate keyed on a **durable**
phase marker. A crash during merge regresses that marker, so the entire archive
API 503s again mid-run. Nothing in the catalog asserts either side of that.

## The gate

`internal/xrpcapi/server.go:83-91` — all four archive endpoints are wrapped with
the **same** `cfg.Ready` value:

```go
s.xrpc.HandleQuery("network.bsky.jetstream.getSegment",   withReady(cfg.Ready, &getSegmentHandler{…}))
s.xrpc.HandleQuery("network.bsky.jetstream.getBlock",     withReady(cfg.Ready, &getBlockHandler{…}))
s.xrpc.HandleQuery("network.bsky.jetstream.listSegments", withReady(cfg.Ready, newListSegmentsHandler(cfg.Src)))
s.xrpc.HandleProcedure("network.bsky.jetstream.planBackfill", withReady(cfg.Ready, newPlanBackfillHandler(cfg.Src, cfg.Plan)))
```

`:93-99` — `getZstdDictionary` is **deliberately ungated**:

> Deliberately NOT behind the readiness gate: the artifact is compiled in and
> immutable, and a client warming up during bootstrap should be able to prefetch
> it.

`:100-110` — the timestamp-import endpoints are also ungated (bearer-gated
instead), on the stated grounds that an operator must be able to drive an import
in any phase.

`withReady` (`:125-140`) turns a non-nil `ready` error into a typed
`xrpc.Error{StatusCode: 503, Name: "ServiceUnavailable", Message: "service not
ready: …"}`. The typed name and the `service not ready:` prefix are the
discriminating observables — they separate a readiness 503 from any other 5xx and
from `SegmentNotFound`.

The concrete `ReadyFunc` (`internal/jetstreamd/runtime.go:513-521`):

```go
Ready: func(ctx context.Context) error {
    if !lifecycle.IsSteadyState(metaStore) {
        return errors.New("bootstrap in progress")
    }
    if err := mft.Wait(ctx); err != nil {
        return fmt.Errorf("manifest warming up: %w", err)
    }
    return nil
},
```

`/subscribe` and `/subscribe-v2` gate separately but on the same marker:
`internal/subscribe/handler.go:97` — `if !lifecycle.IsSteadyState(deps.Store)`.
They additionally have their own warmup 503 for the unpublished-writer window
(`handler.go:177-200`) and the manifest-warmup 503 (`:203-206`).

## The phase regression

`lifecycle.IsSteadyState` reads the **durable** phase key from pebble on every
call. It regresses when a restart lands on a durable `phase=merging`:

- `internal/ingest/orchestrator/states.go:21-30` writes `PhaseMerging` (commit
  point #1) before the merge runs; `:43` records the
  `merging → steady_state` transition.
- `internal/crashpoint/crashpoint.go:46` documents the recovery contract in situ:
  *"…phase=steady_state is written). Recovery **re-enters PhaseMerging** and must
  …"*
- `internal/ingest/orchestrator/orchestrator.go:116` — `case
  lifecycle.PhaseMerging:` re-runs the merge on start.
- `internal/ingest/orchestrator/merge.go:171` and `bootstrap.go:143` both reason
  about the "still PhaseMerging" restart case.

So: crash any time between the `PhaseMerging` write and the `PhaseSteadyState`
write, and the restarted process serves 503 on all four archive endpoints and
both subscribe endpoints for the entire duration of a re-run merge. That is not a
startup-only window; it is reachable repeatedly mid-run under crash-kill, which is
precisely what Antithesis does.

`internal/ingest/orchestrator/metrics.go:83,88` gives the observables:
`phase` (a gauge, via `setPhase`) and `phase_transitions_total`. `/status` also
exposes `PhaseInfo{Phase, PhaseEnteredAt}` (`internal/status/snapshot.go:78-84`,
`collect.go:57`).

## Nothing asserts either side

**Server side.** No property in the 25-entry catalog checks that a gated endpoint
never answers 2xx while the phase is not steady. A regression that drops
`withReady` from one registration — a one-token edit in a package with **zero
recorded defects ever** and zero mutants (`sut-analysis.md` on
`internal/xrpcapi`: 1,117 non-test LOC, four issues all feature work) — would
serve a partially-merged archive to backfill clients as authoritative. That is
the same silent-subset disease `ranged-download-never-splices-generations`
targets, one layer up, and oracle report §4.1 establishes that a
subset-producing client stream passes the client tier's only assertion.

**Client side.** `backfill-loss-is-never-silent` is satisfied **vacuously** by a
503 storm: its `Always` is the implication *zero yielded errors ⟹ complete
coverage of the retained set*, so any run in which the client yields an error has
a false antecedent. A 503 storm yields errors. The property therefore says
nothing about what happens when the archive surface disappears mid-download —
which is the outcome that actually reaches a consumer.

The client's own handling is bounded and terminal-capable:

- `internal/client/segmentfetch.go:457-463` — `retryableStatus(code)` is 5xx plus
  429, mirroring the xrpc policy's `isRetryable`. So 503 **is** classified
  retryable. Good.
- `:94-97` — attempts are bounded by
  `d.xc.Retry.ValOr(xrpc.DefaultRetryPolicy).MaxAttempts.ValOr(3)`, i.e. **3 by
  default**. A merge re-run is not a 3-attempt-long event.
- `internal/client/engine.go:485-487` — `sweepSealedArchive` returns a
  `planner.Plan` error **directly** as a terminal plan error; the doc comment on
  `:448-452` calls it "a terminal plan/context error". So a `planBackfill` 503
  that outlives 3 attempts aborts the sweep rather than waiting out the storm.

So the client-side clause is a real contract question with a concrete
suspected answer: a phase regression on the server turns into a terminal client
error, not a pause-and-resume.

## This resolves an existing open question

`advertised-segment-always-servable` asks, verbatim:

> Must 503 be carved out? XRPC handlers can be wrapped with `withReady`; whether
> `getSegment` and `listSegments` are both gated, and whether they can disagree,
> decides this.

**Answer: yes, carve it out — and the carve-out is narrow and attributable.**
Both are wrapped with the *same* `cfg.Ready` value (`server.go:83` and `:90`), so
they cannot disagree on gate *logic*. But `withReady` evaluates the closure
**per request**, and the closure reads mutable state, so two probes separated in
time can get different answers. There are exactly three ways:

1. `lifecycle.IsSteadyState(metaStore)` flips true → false. Reads the durable
   phase key, so this requires a restart landing on `phase=merging` — a crash
   during merge, or a crash after the `PhaseMerging` write and before the
   `PhaseSteadyState` write. **Restart-only.**
2. `mft.Wait(ctx)` fails after a restart while the manifest re-scans the segments
   directory. **Restart-only.**
3. `mft.Wait(ctx)` fails on the request context (cancellation/deadline) —
   per-request, not a gate disagreement, and attributable client-side.

Since 1 and 2 are restart-only, a `listSegments` 200 followed by a `getSegment`
readiness 503 is a **restart signature**, not a gate inconsistency. That is
exactly the interleaving the DIY `anytime_` kill creates (Q1: node termination is workload-driven, not a platform fault) and a `go
test` harness does not. So `advertised-segment-always-servable` should read: not
5xx **other than a readiness-gate 503** (`Name == "ServiceUnavailable"` with the
`service not ready:` prefix), and never 404 for an advertised index — and the
carved-out 503 should be recorded as a `Sometimes` in *this* property so it is
proved to have happened rather than silently excusing a failure.

## Antithesis angle

- **Crash-kill during merge is the mechanism — and Q1 (2026-08-02) makes it
  *aimable*, which this property benefits from more than almost any other.** Node
  termination is not a platform fault on this tenant; it is DIY, triggered by the
  workload from an `anytime_` test command. The merge window is a small fraction of a
  run's wall-clock, so a random platform kill would land inside it rarely and by luck.
  A workload kill does not have to be lucky: **poll `jetstream_orchestrator_phase`**
  (a gauge, `internal/ingest/orchestrator/metrics.go:83`) and fire the kill on the
  transition into `merging`. `phase_transitions_total` (`:88`) and `/status`'s
  `PhaseInfo{Phase, PhaseEnteredAt}` (`internal/status/snapshot.go:78-84`) are the
  fallbacks if the debug port is unavailable.
  The same trigger re-arms every re-run merge, so one run can sample the window many
  times instead of once.
  The merge phase is also where the catalog already concentrates crash value (#262's
  whole shape lives there, and `resync-tombstone-never-outlives-its-replacement-set`
  notes that post-#262 bootstrap-recovery `StatusPending` rows route through
  `RunPendingRepoRetryPass` inside `runMerge`, making it "the most fault-dense moment
  of the lifecycle"). A crash there is *also* what regresses the gate.
- **Graceful termination is not a substitute**: a clean shutdown after the
  `PhaseSteadyState` write restarts straight into steady state. Q1 adds a useful
  corollary — the workload *knows which signal it sent*, so a graceful-shutdown run and
  a crash-kill run can be told apart from outside, and the `Sometimes` that proves the
  regression actually occurred can be guarded on the kill rather than inferred.
- **Node CPU throttle** lengthens the re-run merge, widening the 503 window from
  milliseconds to the whole merge duration, which is what turns a 3-attempt retry
  budget into a terminal error. In the default fault set, per Q1.
- **Network faults** desynchronise the workload's `listSegments` poll from its
  `getSegment` probe, widening the observation gap exactly as a real CDN or client
  cache would — the same lever `advertised-segment-always-servable` uses. Also default.
- **Clock faults are punted (Q1)** and **disk faults are descoped (Q7)**; neither was
  ever part of this property.
- The workload must run a **real `internal/client` download** concurrently with
  the crash, not just raw HTTP probes, or the client-side clause is unexercised.

## Container placement (Q6, 2026-08-02)

Q6 merged the simulator and the oracle workload into one privileged process and added a
**third thin client-driver container**, and it names this property's client half as one
of three that would have been damaged by the merge alone. The split:

| Clause | Container | Why |
|---|---|---|
| Server half — a gated endpoint never answers 2xx while phase is not steady; `getZstdDictionary` never answers a readiness 503 | **thin client driver** | pure HTTP probing of server-advertised state; needs no world knowledge |
| Client half — a readiness 503 storm is not terminal for a real `internal/client` download | **thin client driver** | this is the whole reason the third container exists |
| `Sometimes` — the phase regression occurred | either; the metric is public | reads `jetstream_orchestrator_phase` / `/status` |

**Why the thin client and not the merged container.** Faults are container-level, so
putting the client in the sim+workload container would make the client↔jetstream link
and the upstream↔jetstream link **the same link**, and client-path faults would become
indistinguishable from upstream-path faults. That is precisely the gap the in-repo
oracle admits to (`client_observer_test.go:150-156`: *"the swarm faults target the
upstream relay→jetstream path, not the client→jetstream path"*). This property is
entirely about what a client sees on the client path, so it belongs where that path can
be faulted independently.

**And it costs nothing here**, because both clauses already check against
**server-advertised state** — `listSegments`, the typed 503 name and message, ETags, a
reference subscriber — never against world ground truth. That is exactly the criterion
Q6 uses to decide a property can live in the unprivileged container.

Two Q6 rules to carry: the thin client is **freely faultable** (partitioned, throttled,
disconnected, killed), which is fine here since this property keeps no cross-restart
state; and the **privileged container must never be killed**, which this property never
wants to do anyway.

## Config dependencies

- The run must actually pass through bootstrap → merge → steady state. A workload
  that starts against a pre-populated steady-state data dir never reaches the
  regression. `deployment-topology.md`'s bootstrap-then-steady lifecycle plan
  satisfies this; a fast-forward would not.
- `--max-backfill-repos` / simulator `Accounts` must be small enough that the
  merge is reached inside the run budget, but the merge must be long enough that a
  crash can land inside it — the same tension
  `cutover-completes-under-upstream-disruption` faces.
- `JETSTREAM_DEBUG_ADDR` for `phase` / `phase_transitions_total`; `/status` is a
  public-port fallback for the phase. **Now load-bearing, not just observational**
  (Q1): the phase gauge is what arms the workload's `anytime_` kill, so if the debug
  port is not exposed the property degrades from "aimed at the merge window" to
  "hoping a kill lands in it."

## What goes wrong if the property is violated

Server-side: backfill clients fold a partially-merged archive as authoritative
and persist a `LastCursor` past rows that were never in it. Cursors are the only
resume coordinate, so those rows are unreachable forever — the same terminal
mechanism as issue #102, reached from a different direction.

Client-side: a routine crash-recovery merge becomes a consumer-visible fatal
error. In a fleet, every consumer of that instance dies at once and each restarts
into a full re-backfill — an availability event manufactured out of a recovery
path that is working as designed.

## Open Questions

- **Does `Client.Events()` wrap `sweepSealedArchive`'s terminal plan error in
  `ErrFatal` (`internal/client/errors.go:15-23`), or surface it as recoverable — and
  does the §14 re-backfill loop re-enter after it?** This is the difference between
  "the property fires" and "the property passes." `(partial: 503 is classified
  retryable by `retryableStatus`, `segmentfetch.go:457-463`, but `MaxAttempts` defaults
  to 3 and `engine.go:485-487` returns the plan error directly as terminal — a
  3-attempt budget against a merge-length outage has an obvious answer. See the second
  Investigation Log entry.)`
- **New (Q13, 2026-08-02): a graceful shutdown may not bound the 503 window either.**
  Q13 found that `runServe` (`cmd/jetstream/main.go:481-503`) blocks on
  `rt.Run(runCtx)` **first** and creates the `shutdown-timeout` context only *after*
  Run returns (`:494`), so the bounded `stopRun` machinery is **unreachable in
  production**. If an errgroup member fails to unwind, `g.Wait()` blocks forever. For
  this property that means the "restart into a re-run merge" window can be preceded by
  an unbounded *shutdown* window, and a workload measuring 503 duration must attribute
  the two separately or it will blame the merge for a wedged shutdown. Guard on the
  workload's own signal timestamps. `(needs human input on whether the two windows
  should be one property or two)`
- **New (Q14, 2026-08-02): fold the readiness clause into the liveness form rather
  than duplicating it.** Q14's agreed shape is an `Always` liveness check — while the
  relay is delivering, the durable watermark advances *and* a fresh subscriber can
  connect and receive within a bound. A readiness-503 storm is one way that check goes
  red, and Q14 notes the same form would have caught #244 and #299. Worth deciding
  whether this property's server half is a distinct assertion or a specialisation of
  that one; duplicating it costs a report row and buys attribution. `(needs human
  input)`
- **New (Q2, 2026-08-02):** the `Unreachable("readiness-gate 503 on getZstdDictionary")`
  clause identified in the first Investigation Log entry is **implementable on day 1**,
  since the SDK is approved behind the `internal/dst` wrapper. Note it is a
  *workload-side* assertion (an HTTP probe result), so it needs the SDK in the
  client-driver image, not in the SUT image — and `go list -deps ./cmd/jetstream`
  already confirms the production binary does not depend on `internal/client`, so this
  costs nothing in the SUT image regardless.


### Investigation Log

#### Must 503 be carved out of `advertised-segment-always-servable`, and can `getSegment` and `listSegments` disagree?

- Examined: `internal/xrpcapi/server.go:70-140` (registrations + `withReady`);
  `internal/jetstreamd/runtime.go:425-530` (the `ReadyFunc`, the importer `Ready`,
  the subscribe registrations); `internal/subscribe/handler.go:90-100`;
  `internal/lifecycle` phase read/write call sites via grep;
  `internal/crashpoint/crashpoint.go:40-50`;
  `internal/ingest/orchestrator/states.go:11-45`, `orchestrator.go:110-120`,
  `merge.go:165-175`, `bootstrap.go:140-150`;
  `internal/ingest/orchestrator/metrics.go:80-95`;
  `internal/status/snapshot.go:78-90`, `collect.go:55-65`.
- Found: both endpoints share one `cfg.Ready` value, so the gate logic is
  identical by construction; `withReady` evaluates it per request against mutable
  state, so time-separated probes can differ. Enumerated the three divergence
  paths above; two are restart-only (durable phase regression, manifest re-warm)
  and one is per-request context failure.
- Found: `getZstdDictionary` and the import endpoints are ungated, both with
  in-situ justifications, giving a cheap `Unreachable` clause (a readiness-gate
  503 on `getZstdDictionary` is a registration regression).
- Conclusion: **yes, carve out 503** — specifically the typed readiness 503, not
  all 5xx. The carve-out is narrow: it implies a restart, so it should be paired
  with a `Sometimes` here proving the regression occurred rather than used as a
  blanket excuse. Recorded so `advertised-segment-always-servable`'s open question
  can be closed by whoever next edits the catalog (this agent must not modify
  top-level artifacts).

#### Is a readiness 503 terminal for the real client mid-download?

- Examined: `internal/client/segmentfetch.go:60-100,320-340,390-400,435-500,555-600`;
  `internal/client/engine.go:448-525`; `internal/client/errors.go:1-25`; grep for
  `503|StatusServiceUnavailable|retryable` across `internal/client`.
- Found: 503 is classified retryable (`retryableStatus`, 5xx + 429) and drained
  for resume, so the *classification* is right. But the attempt budget is
  `MaxAttempts` defaulting to **3**, and `sweepSealedArchive` returns a
  `planner.Plan` error directly as terminal — its own doc comment names it "a
  terminal plan/context error".
- Not found: whether `Client.Events()` wraps that terminal plan error in
  `ErrFatal` (`errors.go:15-23`) or surfaces it as recoverable, and whether the
  §14 re-backfill loop re-enters after it. That determines whether the consumer
  sees a fatal stream end or a retryable hiccup, which is the difference between
  "the property fires" and "the property passes".
- Conclusion: the client-side clause is stated as an `Always` on
  "not terminal" with the attempt-budget finding recorded, and the
  `ErrFatal`-wrapping question tagged `(partial: …)`. It is a genuine contract
  question, not a speculative one: a 3-attempt budget against a merge-length
  outage has an obvious answer.


#### What the 2026-08-02 maintainer interview settled for this property (Q6, Q1, Q2, Q13, Q14)

- Examined: `open-questions.md` Q6 (sim/workload merge, third container, the
  privileged/thin split and its three consequences), Q1 (faults; DIY node termination),
  Q2 (SDK), Q13 (bounded shutdown; the `runServe` ordering finding), Q14 (the liveness
  fold). Re-read `internal/ingest/orchestrator/metrics.go:80-95` and
  `internal/status/snapshot.go:78-90` to confirm the phase observables that would arm a
  workload kill are on public/debug surfaces.
- Found (Q6, the placement decision): both of this property's clauses go in the **thin
  client-driver container**, and this property is one of the three Q6 names as
  motivating that container's existence. The reason it *can* live there is that both
  clauses check **server-advertised state** — the typed 503 name and `service not
  ready:` prefix, `listSegments`, a real `internal/client` download — never world
  ground truth. Added a placement table and the fault-domain reasoning.
- Found (Q1, the biggest practical gain): the merge window is a small slice of a run,
  so a random platform kill would sample it by luck. A workload-DIY kill can be **armed
  on the `jetstream_orchestrator_phase` transition into `merging`** and re-armed on
  every re-run merge. Rewrote the Antithesis angle around that, and promoted
  `JETSTREAM_DEBUG_ADDR` from an observability nicety to a load-bearing config
  dependency.
- Found (Q1, secondary): because the workload knows which signal it sent, the
  `Sometimes` proving the regression occurred can be *guarded* on the kill rather than
  inferred from symptoms — the same mechanism that resolved
  `bounded-shutdown-with-wedged-subsystem`'s vacuity finding.
- Found (Q13): the bounded-shutdown machinery is unreachable in production because
  `runServe` creates the shutdown-timeout context only after `rt.Run` returns. That
  introduces a second, unbounded outage window adjacent to the one this property
  measures, and the workload must attribute them separately. Recorded as a new open
  question.
- Found (Q14): the readiness clause overlaps Q14's agreed liveness `Always`. Recorded
  as a scoping question rather than resolving it unilaterally, since collapsing them
  costs attribution and keeping both costs a report row.
- Not found: anything in the resolutions that changes this property's core analysis —
  the shared `cfg.Ready` value, the three divergence paths, the restart-only nature of
  paths 1 and 2, the `getZstdDictionary` and import-endpoint carve-outs, and the
  `advertised-segment-always-servable` answer all stand exactly as written. Q18
  dropped `archive-root-matches-authoritative-commit`, which this property does not
  reference.
- Conclusion: no contradiction; the property gets a container assignment, a much
  sharper fault trigger, a day-1 `Unreachable`, and two new questions about its
  boundaries with Q13's shutdown window and Q14's liveness form.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
