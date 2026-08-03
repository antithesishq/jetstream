# cutover-completes-under-upstream-disruption

Reachability / anti-vacuity property. Closes the "a cutover occurred" state from
`specs/notes/2026-06-20-oracle-report.md:218` (§8.3) — and strengthens it, by
requiring the cutover to have happened in a run where the upstream link was
actually disrupted.

## What led to identifying this

The cutover is the highest-stakes state transition in the system and the one the
existing harness reaches most *artificially*.

**The transition itself.** `internal/lifecycle` holds a persisted phase
(`bootstrap` → `merging` → `steady_state`), surfaced as
`jetstream_orchestrator_phase` with the help text
`"Current ingestion phase: 0=unset, 1=bootstrap, 2=merging, 3=steady_state."`
(`internal/ingest/orchestrator/metrics.go:82-84`) and as
`jetstream_orchestrator_phase_transitions_total{from,to}`
(`:87-89`). So "a cutover occurred" is a single, exactly observable metric
event: a `{from="merging",to="steady_state"}` increment.

**How the harness reaches it today, and why that is the problem.** Both the
in-process lifecycle harness and the cross-process restart child drive cutover
through *explicit barriers*, not through the system finding its own way there:

- `internal/jetstreamd/options.go:133-135` — `BarrierBeforeCutover`,
  `BarrierAfterBootstrap`, `BarrierAfterMerge` (`PhaseBarrier`, "a test hook
  that can pause execution after a major lifecycle phase before the daemon
  advances to the next phase", `:32-33`).
- `internal/oracle/restart_harness_test.go:364-400` — the restart child sets
  `BarrierBeforeCutover: cutoverGate.waitDelivered` and
  `BarrierAfterMerge: afterMerge`, and *exits at the after-merge barrier*.
- The cutover gate itself exists **because the unbarriered version was flaky.**
  The comment at `restart_harness_test.go:~350` is unusually candid: the frames
  the parent injected during backfill "must be durably archived into
  live_segments BEFORE cutover cancels the bootstrap-live consumer — otherwise
  an undrained tail is lost and a chain record vanishes from disk while staying
  in ground truth"; and *"Production re-fetches such in-flight events from the
  persisted cursor in steady-state, but the restart child exits at the
  after-merge barrier and never runs steady-state"*, and *"The plan authorized
  this escalation once the no-crash baseline proved flaky."*

Read that carefully. The harness added a synchronisation gate that **production
does not have**, to make a test deterministic, and the justification is that
production recovers by a different mechanism (steady-state re-fetch from the
persisted cursor) which that tier then never runs. The gate is legitimate for
its purpose, but it means the tested cutover is a *quiesced* cutover. The
un-quiesced one — cutover racing an undrained bootstrap-live tail, with
production's re-fetch as the only safety net — is the one that runs in
production and is the one nothing currently proves is reached.

**The bug history says this is where the expensive bugs live.** #262 is
precisely a phase-transition ordering defect: a crash mid-backfill after an
upstream delete→reactivate leaves the re-backfilled create at a low seq while
the stale account-delete replays at a high seq, and merge-tail compaction then
erases the create. #115 / #112 / #111 are the cutover-seed triad (the dedup
floor set to `Some(0)` on an empty archive swallowed the first genuine live
event; the `liveStart = plannedThroughSeq - 256` underflow dropped the whole
band `(plannedThroughSeq, tip]` in the cold-start case). Every one of those is a
cutover-adjacent seq/ordering bug, and #115's mechanism only bites when the
archive is small — i.e. exactly the configuration a fast test uses.

## Why the "under disruption" qualifier is the point

A bare `Sometimes(phase transition merging→steady_state occurred)` is nearly
`Sometimes(true)` — every healthy run does it, so the assertion carries almost
no information and would not have caught any of the above. The informative form
conjoins the transition with evidence that the run was *adverse* while it
happened:

- `jetstream_livestream_reconnects_total` increased during phase 2
  (`internal/ingest/live/metrics.go:48`) — the live consumer lost and
  re-established its `subscribeRepos` connection across the merge window;
- and/or `jetstream_backfill_failed_total` > 0
  (`internal/ingest/backfill/metrics.go:61`) — at least one repo download did
  not survive;
- and/or `jetstream_livestream_sequence_gaps_total` /
  `sequence_gap_missed_seqs_total` (`:60, :67`) increased — the consumer
  observed an upstream seq gap.

All three are plain counters on `/metrics`. The workload samples them at the
phase-1→2 edge and again at the 2→3 edge and asserts the conjunction was
non-trivial at least once in the run.

### Q6 gives a fourth, better conjunct: observe the disruption from the upstream side

All three signals above are jetstream's own **process-lifetime** counters,
inferred from the outside. After the merge there is a strictly better one
available, and it resolves this property's top open question.

The simulator and the oracle workload are **one process**, and the merged binary
constructs the simulator's HTTP handler itself. jetstream's upstream connection is
a websocket to `newRelaySubscribeReposHandler`
(`internal/simulator/http/relay_subscribe.go:31`) — a plain `http.HandlerFunc`
registered on a mux the workload owns. Wrapping that mux with ~10 lines of
counting middleware in the workload's own `cmd/` target gives:

> **the upstream's own record of when jetstream's `subscribeRepos` connection was
> established, torn down, and re-established** — timestamps, not a monotonic
> counter, and attributable to a specific connection.

That is better than `livestream_reconnects_total` on three axes: it does not reset
when the jetstream container is killed and restarted (which the existing question
flags as a real problem); it is timestamped, so "during the merge window" is a
direct comparison rather than an edge-sampled delta; and it is **the ground truth
of the disruption**, not jetstream's report of it — which is the same
independence principle #35 states for event data.

It needs **no SUT change, no simulator change, and no new endpoint** — only code
in the merged binary, which is new code by construction. Recommend this as the
primary conjunct, keeping `backfill_failed_total` and `sequence_gaps_total` as
secondary evidence that the disruption had *semantic* effect rather than merely
occurring.

### And the observer should sit in the thin client

There is a second, subtler Q6 consequence. The merged container is **both** the
upstream relay and, if it does the `/metrics` polling, the observer. Faults are
container-level, so a partition on the sim+workload ↔ jetstream link — which is
precisely the disruption this property wants — **also blinds the poller**, exactly
during the window it most needs to sample.

The fix is free: **poll `/metrics` from the thin client driver container.** Its
link to jetstream is a *different* container pair, so an upstream partition leaves
the phase-transition observations intact. Combined with the previous section, the
property's evidence is then gathered from two independent vantage points — the
disruption timestamped by the container causing it, the phase transition observed
by a container unaffected by it — which is a materially stronger arrangement than
anything available before the merge.

## Why it is checkable with zero SUT changes

Everything above is an existing Prometheus counter or gauge. The only
prerequisite is that the debug listener is *on*: `JETSTREAM_DEBUG_ADDR`
defaults to `""` = disabled (`cmd/jetstream/main.go:181-186`), and `/metrics`
lives on the **debug** mux, not the public one
(`internal/server/server.go:370` inside `debugMux()`). `/status` is on the
public mux but is HTML-only (`internal/web/handler.go:175,197` set
`text/html; charset=utf-8`), so it is not a machine-readable substitute. The
container must set `JETSTREAM_DEBUG_ADDR=:6060` — which is why the Dockerfile
already `EXPOSE`s 6060 even though production defaults it off (per the #278-#281
launch-prep decision to keep pprof/metrics off the public listener).

## Antithesis-specific value

The disruption this property wants is *native* to the platform and does not need
the simulator's `FaultPlan` at all: a network fault or partition between the
jetstream container and the simulator container hits the `subscribeRepos`
websocket and the `getRepo`/`listRepos` HTTP calls simultaneously and
asymmetrically, at a time the platform chooses. That is strictly stronger than
`SetSubscribeReposDisconnectSchedule` (`internal/simulator/http/faults.go:323`),
which fires at a per-connection *frame count* threshold — deterministic, and
therefore never at the moment cutover is deciding.

**Q1 confirmed the fault this needs is on by default.** The default fault set
includes network faults, congestion, and partitions, so the disruption conjunct
needs no DIY work and no simulator `FaultPlan` — unlike the crash-kill-gated
properties, which Q1 moved to a workload-implemented `anytime_` kill. Note the
`Preconditions and vacuity` distinction Q1 introduced: this is a
**platform-provided** fault, so if it were ever absent from the tenant the
property would report PASS silently. It is worth pairing the run with the
workload-side connection log described above precisely because that log is
*self-evidencing* — a run where the upstream connection never dropped is visible
in the workload's own data rather than only in a green assertion.

**Topology framing, updated for Q6.** This file previously argued that the
property "most demands the two-container split." Under Q6's three-container
topology the argument survives but should be restated, because the merge moved a
different boundary than the one this property depends on:

- The merge co-located the **simulator with the oracle workload**, not with
  jetstream. The jetstream ↔ upstream link is still a link between two
  containers, so it is still faultable and this property is still reachable.
- What the merge *did* change is that faulting that link now also disrupts the
  privileged container's own reads of jetstream — which is why the observer moves
  to the thin client (above).
- The claim that survives, and is worth keeping stated: **jetstream and the
  simulator must never share a container.** That was never seriously proposed, but
  it is this property that makes it unarguable, and Q6's merge is not a step
  toward it.

## What goes wrong if the state is never reached

The transition that owns #262, #115, #112 and #111 is only ever exercised
quiesced, behind a barrier production does not have. A regression to the
cutover seq seed, the dedup floor, or the bootstrap-live drain would show up
only under real load — which is how #115's sibling class was found (issue #190
and the perf/wedge cluster #289/#299/#300 were all found by operators on
cpu2-pop3, not by the oracle).

## Open questions and what changes on the answer

- ~~**Which disruption signal is the right conjunct?**~~ **ANSWERED by Q6, and
  the answer was the "honest fallback" this question already identified.** Record
  the disruption **from the workload's own side** — but the merge makes that far
  stronger than the question anticipated. The workload *is* the upstream, so it
  does not merely know "when I saw the upstream go unreachable"; it holds the
  server end of jetstream's `subscribeRepos` websocket and can timestamp every
  connect and disconnect from ~10 lines of middleware on a mux it already
  constructs. That is immune to the counter-reset problem, needs no phase-edge
  sampling, and is independent of the SUT. Keep `backfill_failed_total` and
  `sequence_gaps_total` as secondary semantic evidence; demote
  `reconnects_total` to a cross-check.
- **Does phase 2→3 ever happen more than once per data directory?** Still open,
  and Q1 makes it **more** pressing rather than less: node termination is
  available DIY from an `anytime_` command, so restarts across the cutover are now
  something the workload can aim rather than wait for. If the phase is persisted
  and the container is restarted, recovery should dispatch straight to steady
  state (`crashpoint.AfterSteadyPhaseBeforeSteadyRun`'s doc comment: "Recovery
  must dispatch directly to steady-state without rerunning bootstrap or merge",
  `internal/crashpoint/crashpoint.go:57-60`). So a *second* 2→3 transition on the
  same data dir would itself be suspicious. Whether that should be a separate
  `Unreachable` depends on whether re-entering `PhaseMerging` is legitimate —
  `AfterMergeCleanupComplete`'s comment says "Recovery re-enters PhaseMerging and
  must still converge" (`crashpoint.go:43-50`), so it *is* legitimate at least
  once. Needs pinning down before turning "phase regression" into an assertion.
  Note the overlap with `readiness-gate-consistent-across-phase-regression`, which
  owns the phase-regression question directly — resolve it there and consume the
  answer here.
- **New (Q6): which container polls `/metrics`, and does the compose file allow
  it?** The recommendation above puts the poller in the **thin client driver** so
  an upstream partition cannot blind it. That requires the thin client to reach
  jetstream's **debug** listener (`JETSTREAM_DEBUG_ADDR=:6060`), not just the
  public one. Cheap, but it is a compose/topology detail that must be written down
  or it will be missed — the Dockerfile already `EXPOSE`s 6060.
- **New (Q6): does the phase-edge sampling still work if the observer and the
  disruptor are different containers?** The thin client sees phase transitions;
  the privileged container sees connection drops. Correlating them needs a shared
  time base. Antithesis timestamps are consistent across containers, so this is
  expected to be fine, but the property should assert on **interval overlap**
  ("a disconnect interval intersected the merging→steady window") rather than on
  strict ordering, which would be sensitive to clock skew the campaign has
  deliberately not modelled (Q1 punted clock faults).
- **Can the harness reach cutover at all without a barrier, or does the
  undrained-tail flake the restart tier hit reproduce as a real data loss?**
  This is the interesting one. The comment says production covers it via
  steady-state re-fetch from the persisted cursor. If an Antithesis run *does*
  lose a record across an un-barriered cutover, that is either a genuine
  production bug or proof that the re-fetch path needs the barrier's guarantee
  — and the answer changes whether `BarrierBeforeCutover` is a test artefact or
  a missing production mechanism. `(partial: mechanism and justification read
  from restart_harness_test.go; the production re-fetch path itself not traced)`

### Investigation Log

#### Q6: does the sim+workload merge weaken this property, and can the disruption be observed from the upstream side?

- Examined: `internal/simulator/http/relay_subscribe.go:31-95`
  (`newRelaySubscribeReposHandler` — a plain `http.HandlerFunc` taking
  `(*world.World, *FaultPlan)`, accepting the websocket, subscribing to the
  fanout, and deferring `sub.Close()`); `internal/simulator/http/handler.go` mux
  registration; `internal/simulator/fanout/fanout.go:41-131` (`Registry`,
  `Subscribe`, `TotalDrops`, `Subscriber.Close`);
  `internal/ingest/orchestrator/metrics.go:82-89`;
  `internal/ingest/live/metrics.go:48,60,67`; `open-questions.md` Q6 and Q1.
- Found: the property is **unaffected in its core** — jetstream is still its own
  container, so the upstream link is still a faultable container pair and the
  disruption conjunct is reachable on the default fault set (Q1). Two
  improvements are newly available. (1) The merged binary registers the
  subscribeRepos handler itself, so counting middleware around that route gives a
  timestamped, restart-immune, SUT-independent record of jetstream's upstream
  connection lifecycle — strictly better than `livestream_reconnects_total`, whose
  reset-on-restart problem this file already flagged. (2) The `/metrics` poller
  should move to the **thin client**, because the privileged container now shares
  a fault domain with the upstream link and a partition would blind it precisely
  during the window being measured.
- Not found: any existing connect/disconnect counter in `internal/simulator/http`
  or `internal/simulator/fanout` — `Registry` exposes `Subscribe`, `TotalDrops`
  and `CloseAll` but no attached-subscriber gauge. So the middleware is genuinely
  new code, ~10 lines, and it lives entirely in the workload's `cmd/` target: no
  SUT change, no simulator-package change, no endpoint.
- Conclusion: the topology framing in this file needed rewriting (the merge moved
  the sim next to the *workload*, not next to jetstream, so the "two-container
  split" argument survives in a restated form), and the property's top open
  question — which disruption signal to use — is answered in favour of the
  workload-side connection log. Both changes make the property stronger than as
  drafted.

## Files

- `internal/simulator/http/relay_subscribe.go:31-95` — the upstream websocket
  handler the merged workload wraps for the disruption signal
- `internal/simulator/fanout/fanout.go:41-131` — the fanout registry (no
  attached-subscriber gauge exists)
- `internal/ingest/orchestrator/metrics.go:82-89` — `phase`,
  `phase_transitions_total{from,to}`
- `internal/ingest/live/metrics.go:48,60,67` — `reconnects_total`,
  `sequence_gaps_total`, `sequence_gap_missed_seqs_total`
- `internal/ingest/backfill/metrics.go:51,56,61` — `discovered/completed/failed_total`
- `internal/jetstreamd/options.go:32-33,133-135` — `PhaseBarrier` and the three
  barriers
- `internal/oracle/restart_harness_test.go:317-400` — the cross-process cutover
  gate and its justification comment
- `internal/crashpoint/crashpoint.go:43-60` — the merge-cleanup and
  steady-phase crashpoints and their recovery contracts
- `cmd/jetstream/main.go:181-186` — `JETSTREAM_DEBUG_ADDR` defaults to disabled
- `internal/server/server.go:326-380` — which mux serves `/status` vs `/metrics`
