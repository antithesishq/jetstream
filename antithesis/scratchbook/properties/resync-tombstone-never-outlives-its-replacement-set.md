# Evidence: resync-tombstone-never-outlives-its-replacement-set

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: data integrity under faults; failure recovery / restart correctness
- Related validated history: #262 (fix relies on this path), compaction spec §2.2

## What led to identifying this property

The codebase states this invariant explicitly, for the *live* path, in
`internal/ingest/live/consumer.go:145-155` (`promoteSyncState`):

> Until promotion, the state stays pending in memory and is never flushed to pebble — so
> a crash mid-group leaves durable chain state at the previous rev, the event is
> redelivered … **and a durable `KindSync` tombstone can never sit above a
> partially-archived replacement set** (compaction spec §2.2).

The same shape is defended twice more:

- `dropStaleOrderedAsyncResync` (consumer.go:205-238): "Archiving the `KindSync` row then
  would give the DID tombstone a seq ABOVE the newer commit's rows and compaction would
  permanently erase them. … cost of archiving a stale-ordered one is **permanent data
  destruction**."
- `HandleRepoResync`'s docstring (`internal/ingest/backfill/handler.go:87-91`): "It
  validates every replacement row before appending anything so a malformed CAR cannot
  leave a durable tombstone without its replacement rows."

That last guard covers *malformed input*. It does **not** cover a crash, and the code
shape shows why:

```go
// handler.go:115-141, 181-191
batch := make([]segment.Event, 0, segmentHandlerAppendBatchSize)   // 1024
if prependSync {
    ev, _ := syncTombstoneEvent(did, commit, witnessedAt, now)
    batch = append(batch, ev)                                       // tombstone is batch[0]
    h.validateRepoMaterializations(...)                             // input validation only
}
...
    batch = append(batch, ev)
    if len(batch) >= segmentHandlerAppendBatchSize {
        return flushBatch()                                         // AppendBatch -> may fsync
    }
```

`segmentHandlerAppendBatchSize = 1024` (handler.go:42). A repo with more than 1023
records is therefore split across **multiple `AppendBatch` calls**. `AppendBatch` holds
`w.mu` for the whole batch, so each batch is atomic with respect to other producers — but
nothing is atomic *across* batches, and any batch that fills a segment block triggers
`flushAndRotateLocked` / `commitAsyncFlush`, i.e. **fsync + pebble commit**. So a
crash-kill between batch *k* and batch *k+1* leaves durable on disk:

- a `KindSync` DID tombstone for the DID at seq `S`, plus
- `1024*k - 1` `KindCreateResync` replacement rows above `S`, and
- **nothing** for the remaining records.

## Why that is a real data-integrity problem

`tombstone.observeLocked` (`internal/tombstone/tombstone.go:207-216`) turns any
`KindSync` row into `DIDTombstone{Seq: ev.Seq, Reason: "sync"}`, and
`Snapshot.ShouldDrop` (tombstone.go:157-159) drops **every** materialization row for that
DID with `seq < S` — across the entire archive, in every segment
(`applyCompactionChunk` iterates all sealed segments, `compact_deletes.go:395`). So the
DID's whole prior history is erased on the next compaction pass, while the replacement
set that was supposed to restore its current state is truncated.

## Why it is (probably) self-healing, and why the window still matters

`retryRunner.tryRepo` (`internal/ingest/backfill/retry.go:334-349`) orders the durability
correctly:

```go
h.HandleRepoResync(...)          // append tombstone + replacement rows
r.cfg.Writer.DrainDurability(ctx) // fsync + commit everything appended so far
r.store.OnComplete(ctx, did, ...) // only now mark the repo complete
```

A crash before `OnComplete` leaves `repo/<did>.Backfill.Status == StatusFailed` (or
`StatusPending`), so the row stays eligible and a later pass re-downloads and re-emits a
fresh tombstone-above-truncated-set, healing the archive. That ordering is what makes the
property *checkable as a conditional*: **status complete ⇒ replacement set complete.**

The window is not small:

- `DefaultFailedRepoRetryInterval = 4 * time.Hour` (retry.go:28).
- `DefaultFailedRepoRetryMaxDelay = 7 * 24 * time.Hour` (retry.go:31) — the backoff
  ceiling after repeated failures.
- `nextAttemptAt` (retry.go:444-461) can park a whole host until a server-directed
  `RateLimit-Reset`, clamped to `MaxDelay`.

During that window every client that folds the archive sees a truncated repo. If a
compaction pass runs in the window (it will — `CompactionInterval` is far shorter), the
erasure becomes physical.

## Interaction with #262 — why this path is now load-bearing

#262's fix (validated from `specs/oracle/2026-07-06-rebackfill-erased-by-stale-account-tombstone.md`
§Fix, and from `internal/ingest/orchestrator/merge.go:114-134`) **routes bootstrap
recovery through exactly this code path**:

1. `backfill.Store.Lookup` promotes a pre-existing `StatusNotStarted` row to
   `StatusPending` and reports `StateComplete` so the atmos engine does not dispatch a
   low-seq `getRepo`.
2. `runMerge` calls `backfill.RunPendingRepoRetryPass` **after** draining
   `live_segments` and **before** `dst.SealActiveAndClose()` (merge.go:117-138), so the
   replacement rows land above the replayed stale account frames.

So the multi-batch tombstone/replacement window is now on the **crash-recovery** path, at
merge time, on a run that has just recovered from a crash — the most fault-dense moment
in the lifecycle. A second crash inside `RunPendingRepoRetryPass` re-enters
`PhaseMerging` (the phase is not yet `steady_state`), and the pending pass re-runs. Worth
confirming the pending row is not consumed before its rows are durable.

`specs/gotchas.md` ("Live first sighting is not a getRepo trigger") documents the
producer split: only `StatusFailed` rows are eligible for the steady-state loop
(`isRetryEligibleStatus`, retry.go:478-480), while `StatusPending` is reachable only from
the explicit merge one-shot (`RunPendingRepoRetryPass` sets
`eligibleStatus = st == StatusPending`, retry.go:123). If the merge pass is interrupted
and the phase later advances, a `StatusPending` row is **not** picked up by the
steady-state retry loop — that is the case where "self-healing" may not hold.

## Concurrency dimension

`RunFailedRepoRetry` runs `DefaultFailedRepoRetryWorkers = 16` goroutines
(retry.go:29, 200-209), each independently calling `HandleRepoResync` →
`AppendBatch` → `DrainDurability` on the **shared steady-state writer**
(`internal/ingest/orchestrator/steady.go:116-137` wires `Writer: c.Writer()`, the same
writer the live consumer uses). So at any instant up to 16 partially-appended
tombstone/replacement groups can be interleaved with each other and with live commits in
the same seq stream. `DrainDurability` is a prefix operation (it flushes the single
pending block), so worker A's drain also makes workers B..P's already-appended rows
durable — which is safe, but it means **the durability point of a group is not owned by
its own goroutine**, and `OnComplete` for A can be preceded by a crash that lands after
B's rows but before B's own drain.

## What to assert

- `Always` (the main safety claim): for every DID whose `repo/<did>` row reads
  `Backfill.Status == complete` with a `Backfill.Rev`, the durable archive's fold for that
  DID above the highest `KindSync` tombstone seq equals the record set of that repo at
  that rev in ground truth (the simulator world's MST — `internal/oracle/groundtruth.go`
  is the existing model to reuse).
  ~~Checkable at a quiet point from the data dir plus the simulator's
  `/xrpc/com.atproto.sync.getRepo`.~~
  **REVISED (Q6, 2026-08-02).** Two changes, both simplifications:
  1. **Ground truth is a Go pointer, not an HTTP fetch.** The simulator and the oracle
     workload are merged into one process/container, so this clause calls
     `GroundTruthFromWorld(w)` / `Compare` directly on full payloads in-process. No
     `/xrpc/com.atproto.sync.getRepo` round-trip, no digest-then-drill-down protocol,
     and — relevant here specifically — no per-DID fetch cost for what is a
     whole-archive fold over potentially thousands of repos.
  2. **The archive side is read over public XRPC, not off the data dir.** There is no
     shared volume (`deployment-topology.md:222,432`): the workload reads via
     `listSegments`/`getSegment` and decodes with the public `segment` package.
  Also carry Q6's consequence 1: the merged container **shares a fault domain with the
  upstream link**, so an upstream fault disrupts its own archive reads. Run this
  comparison inside an `ANTITHESIS_STOP_FAULTS` quiet window — which this clause wanted
  anyway ("at a quiet point"), so this is confirmation rather than a new constraint.
  And Q6's consequence 3: the privileged container **must never be killed**. It holds
  the world; killing it destroys ground truth mid-run and produces a false positive.
  The kills this property needs are all aimed at the *jetstream* container.
- `Reachable`: the intermediate state — a durable `KindSync` tombstone for a DID whose
  `repo/<did>` status is *not* complete. This is the window; if it is never reached the
  safety assertion above is vacuous. **Implementable on day 1** — Q2 approved the SDK
  behind the `internal/dst` wrapper, so `dst.Reachable` is available in production code
  rather than deferred.
- `Sometimes` (liveness, needs a quiet period via `ANTITHESIS_STOP_FAULTS` or an
  `eventually_` command): every DID that ever entered the partial state eventually reaches
  status complete with a complete replacement set. This is the "self-healing" claim, and
  it is the one most likely to be false for `StatusPending` rows stranded by a merge-phase
  crash.
- `AlwaysOrUnreachable`: whenever `HandleRepoResync` appends its tombstone, the
  corresponding replacement rows are appended within the same process lifetime *or* the
  repo row is left non-complete. This is best as SUT-side instrumentation in
  `handleRepo`/`tryRepo` because no external observer can see the intent. **Q2 makes
  this available now**; and per Q2's second steal, the per-repo "tombstone appended,
  replacements outstanding" bookkeeping this needs is exactly a `GhostState` — real
  under `-tags antithesis`, allocating nothing in the stub build, so it can live on the
  handler without a production cost argument.

## Fault requirements

**SUPERSEDED in its framing (Q1, 2026-08-02).** The original text — *"Requires
node-termination faults"* — implied a tenant capability that might be absent and would
have to be flagged. It is instead **workload-DIY**: node termination is triggered by
the workload itself from an `anytime_` test command. The mechanism requirement is
unchanged; the availability worry is gone.

**And the DIY form is a better fit for this property than a platform fault would be.**
The window is defined by a crash *between* `AppendBatch` calls inside one
`HandleRepoResync` — a window whose location is knowable from outside. A workload kill
can be aimed:

- Arm on the resync itself. The workload generated the traffic that triggers the
  resync, so it knows a large repo (>1024 records, see the Investigation Log) is being
  re-downloaded, and can fire a kill a short interval after the first
  `jetstream_ingest_events_appended_total` movement attributable to it.
- Widen first, then fire. CPU throttle on the jetstream container stretches the walk
  between batches; a random platform kill would still have to get lucky, an aimed one
  does not.

**Graceful SIGTERM remains the cheaper approximation and is now cleanly
distinguishable.** The handler's `ctx.Err()` check at handler.go:144 aborts the walk
mid-repo, `runPass` returns, `OnComplete` is never called. Q1's observation that *the
workload knows which signal it sent* matters here: the earlier "cannot distinguish the
two termination variants from outside" objection does not apply to a signal the
workload itself issued, so the graceful arm and the crash arm can be asserted
separately rather than conflated. The substantive limitation still stands — the
graceful path exercises the in-memory abort, not the *durable* partial state, because
the last block may not have been flushed.

**Clock faults are punted (Q1)**; this property never needed them. **Disk faults are
descoped (Q7)**; likewise — the erasure mechanism here is ordering, not I/O failure.

Q1's kill-fidelity caveat applies in the weaker form here. Unlike
`durable-metadata-never-ahead-of-segment-data`, this property does not depend on the
kill discarding page-cache state: the partial replacement set becomes durable through
ordinary block flushes *before* the kill, so what must survive the kill is data that is
already fsynced. A `docker kill` is sufficient.

## Open Questions

- Is `StatusPending` genuinely unreachable for the steady-state retry loop after a
  merge-phase crash? `isRetryEligibleStatus` says only `StatusFailed`. If a pending row
  survives into steady state, nothing repairs it, and the "self-healing" `Sometimes`
  becomes a genuine bug rather than a liveness check. `specs/gotchas.md` says "the
  steady-state failed-repo retry loop must not treat pending as eligible" — deliberate —
  which makes the stranding question sharper, not softer.
- Does `Writer.DrainDurability` on the *async* writer (`drainAsync`, writer.go:510-527)
  give the same prefix guarantee the retry path assumes? `(partial: the steady/merge
  writers the retry runner uses are sync, so today it is moot; the question only reopens
  if async is ever enabled for them — see Investigation Log)`

### Investigation Log

#### Can the simulator generate repos large enough to reach the multi-batch window?

- Examined: `internal/simulator/world/config.go` (`DefaultConfig`),
  `internal/simulator/world/initial_records.go` (`initialRecordCounts`,
  `sampleInitialRecordCount`), `internal/ingest/backfill/handler.go:42`.
- Found: `DefaultConfig()` sets `Accounts: 10000`, `InitialRecordsMin: 0`,
  `InitialRecordsMax: 1000`. The sampler's heaviest bucket is
  `100 + r.IntN(max(1, maxN-99))`, drawn with p=0.05, so the **largest possible repo under
  the default config is 1000 records** — strictly below
  `segmentHandlerAppendBatchSize = 1024`. `traffic.go` adds records over time, so a
  long-running repo can cross 1024, but the *initial* population never does and a resync
  downloads the current MST (which does grow).
- Not found: any oracle/simulator config that raises `InitialRecordsMax` above 1024.
- Conclusion: **resolved, and actionable.** The Antithesis environment must set
  `--initial-records-max` (or `--initial-records`) above 1024 — 3000-5000 is a good
  target so a resync spans 3-5 `AppendBatch` calls — otherwise this property is vacuous
  at default settings. This also explains why no existing test covers the window: the
  simulator cannot produce it out of the box. Add a `Reachable` assertion on "a
  `HandleRepoResync` emitted more than one `AppendBatch`" to prove the config took effect.

#### Does a `KindSync` row ever get dropped by compaction itself?

- Examined: `segment/event.go:34-46` (`Kind.IsMaterialization`, `Kind.IsResyncReplacement`),
  `internal/tombstone/tombstone.go:153-165` (`Snapshot.ShouldDrop`).
- Found: `IsMaterialization()` is exactly `{KindCreate, KindUpdate, KindCreateResync}`.
  `ShouldDrop` returns `false, ""` immediately for anything else, so `KindSync`,
  `KindDelete`, `KindAccount`, and `KindIdentity` rows can never be dropped by a
  compaction rewrite. The tombstone is permanent.
- Conclusion: resolved. The invariant statement stands as written — the erasure is
  permanent unless a *newer* replacement set is archived above the tombstone. Note the
  corollary: `KindUpdate` is both a materialization and a tombstone producer, so an
  Update row can itself be dropped by a later Update/Delete on the same key.

#### Does the retry runner's writer use the async flush pipeline?

- Examined: `internal/ingest/live/config.go`, `internal/ingest/live/consumer.go:118-141`
  (the `ingest.Open` call in `live.Open`), `internal/ingest/orchestrator/merge.go:82-93`
  (the merge `dst` writer), `internal/ingest/orchestrator/steady.go:116-137`.
- Found: neither `live.Open` nor `runMerge` sets `AsyncFlushWorkers`, so both the
  steady-state writer and the merge destination writer are **sync** writers. Only
  `bootstrap.go:60` enables async (`BackfillAsyncFlushWorkers`, default 4). The retry
  runner is wired to `c.Writer()` (steady) and to `dst` (merge), never to the bootstrap
  backfill writer.
- Conclusion: the async-drain concern does not apply to this property today. Tagged
  `(partial: ...)` rather than dropped, because the coupling is implicit (a future change
  enabling async on the steady writer would silently reopen it) and because the async
  drain path is separately covered by
  `async-backfill-flush-pipeline-crash-safety`.

#### What the 2026-08-02 maintainer interview settled for this property (Q1, Q2, Q6, Q7, Q11)

- Examined: `open-questions.md` Q1 (faults), Q2 (SDK + `GhostState`), Q6 (sim/workload
  merge and the deleted `/_oracle` control plane), Q7 (disk descope), Q11 (which kinds
  produce DID tombstones). Re-verified in code:
  `internal/tombstone/tombstone.go:200-225` — the observe switch creates DID tombstones
  from `KindSync` and `KindAccount` only, never `KindIdentity`, which confirms this
  file's scoping (`KindSync` here, `#account` in
  `revless-marker-replay-protection-survives-crash`) is a real partition and not an
  arbitrary split. Also `deployment-topology.md:222,432` for the no-shared-volume
  posture.
- Found (Q1): node termination is workload-DIY, not a platform capability. Rewrote
  Fault requirements: the availability worry disappears and the kill becomes aimable at
  the between-`AppendBatch` window, which is the whole property. Also recorded that
  Q1's kill-fidelity caveat is *weaker* here than for the fsync-window properties —
  the partial replacement set is already fsynced before the kill, so page-cache
  semantics do not decide whether the window is observed.
- Found (Q6): the main `Always` no longer needs an HTTP ground-truth fetch. Ground
  truth is a Go pointer inside the merged sim+workload container
  (`GroundTruthFromWorld(w)`), the archive side comes over `listSegments`/`getSegment`
  (no shared volume), and the comparison belongs inside an `ANTITHESIS_STOP_FAULTS`
  quiet window because the privileged container shares a fault domain with the upstream
  link. Also recorded Q6's hard rule: **never kill the privileged container** — every
  kill this property needs targets jetstream.
- Found (Q2): the `Reachable` and `AlwaysOrUnreachable` clauses move from day-2 to
  day-1, and the "tombstone appended, replacements outstanding" bookkeeping the
  `AlwaysOrUnreachable` needs is a textbook `GhostState` — no production allocation in
  the stub build, which removes the usual objection to instrumenting a hot handler.
- Not found: anything in the interview bearing on the `StatusPending`-stranding
  question or on the async-`DrainDurability` question. Both survive unchanged; the
  first is still the sharpest open item on this property, since it decides whether the
  self-healing `Sometimes` is a liveness check or a bug report.
- Conclusion: no claim in this file is contradicted by the resolutions. The property's
  mechanism, blast radius, and self-healing argument are untouched; what changed is
  that its ground-truth comparison got cheaper and in-process, its `Reachable` clauses
  became implementable, and its fault story went from "escalate to the user" to
  "aim the workload's own kill".

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
