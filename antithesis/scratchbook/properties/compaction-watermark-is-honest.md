# Evidence: compaction-watermark-is-honest

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: data integrity under faults; idempotency and replay
- Regression targets: #156 (validated), #100 dual, #57 (same class at the /subscribe layer)

## The contract

`compaction/seq` (`internal/ingest/orchestrator/compaction_watermark.go:10`) is a
promise to every reader: *for seqs at or below this value, superseded Create/Update rows
have been physically removed, so a client reading segments `<= W` without a read-time
overlay sees the correct materialized state.* `docs/README.md` §3.3 plus
`specs/notes/2026-06-12-compaction-cache-invalidation.md` are the spec side; the reason
it matters is quoted in #156: "backfill clients read segments `<= W` **without** overlay
suppression, the stale row is served as a live record."

Two directions can break it:

- **Over-retention** — a row superseded at/below `W` survives. Clients fold the wrong
  version into current state.
- **Over-drop** — a row that nothing superseded is dropped. Permanent archival loss.
  `specs/notes/2026-06-20-oracle-report.md` §4.2 flagged this as invisible to every wired
  tier at the time; the checker `CompareEventLogsCompactedMultiset` has since been wired
  at `internal/oracle/harness_test.go:1244`, so the gap is partly closed — but only for
  the seeded scenarios the harness drives.

## Validating #156 from primary evidence

The fix is documented *in the production code*, which is the discriminating evidence
that the reported mechanism was real. `internal/ingest/orchestrator/compact_deletes.go:141-161`:

> We deliberately do NOT use the in-memory tombstone Set here. That set collapses each
> key to the GLOBAL-max superseding seq, but a compaction window needs the max
> superseding seq *at or below `targetWatermark`*. When live ingestion runs ahead of the
> watermark … a key updated again above the watermark has its in-memory seq pushed above
> the window; an upper-bounded readout would then drop the key entirely and an older
> superseded row in a prior segment is never evicted, so the pass commits a watermark it
> did not actually achieve (a superseded row survives at/below W — issue #100 dual).

So the mechanism is confirmed: `tombstone.Set` collapses to one seq per key
(`internal/tombstone/tombstone.go:41-44`, `observeLocked` keeps the max), and the fix
routes both modes through `collectCompactionTombstones`
(`compact_deletes.go:292-334`), which folds the on-disk window with
`tombstone.FoldRange(events, watermark, targetWatermark)` — bounded above, so no
above-window update can pollute it.

The residual risk that makes this an Antithesis property rather than a closed issue: the
fix's correctness depends on a **race-free ordering argument stated in a comment**, and
every leg of that argument is timing-sensitive.

## The ordering argument the property attacks

`compact_deletes.go:88-103`:

> Seal the active segment first so this pass covers rows deleted while their segment was
> still active. Ordering is what makes this race-free: tombstone `Observe` runs as the
> writer's `OnAppend` hook under the writer mutex (see `live.Open`), so by the time
> `ForceRotate` returns, every event in the just-sealed file has its tombstone in the
> live set; events appended afterwards land in the new active segment with seqs above the
> sealed header's `MaxSeq`, i.e. above this pass's target watermark, and their tombstones
> survive eviction (`Evict` is bounded by `chunkEnd`).

Legs, each with a place it can break under real timing:

1. `OnAppend` runs under `w.mu` before any flush — `internal/ingest/live/consumer.go:80-116`
   and `internal/ingest/writer.go:433-437`. This is what makes `Observe` and seq
   allocation atomic. The *retry runner* also appends through the same writer
   (`internal/ingest/backfill/retry.go:178` builds a `SegmentHandler` over
   `cfg.Writer`), so tombstones from resync `KindSync` rows also land here.
2. `ForceRotate` is a no-op when the active segment is empty
   (`writer.go:647`), so a pass that races a just-rotated segment computes
   `targetWatermark` from the previous seal.
3. `listSealedCompactionSegments` (`compact_deletes.go:228-251`) computes
   `targetWatermark = max(header.MaxSeq)` over sealed segments with `EventCount > 0`,
   opening each with **`SkipChecksum: true`** (line 236). Compare with
   `ingest.Open`'s deliberate use of the *verifying* `segment.Open` for the same kind of
   floor (`internal/ingest/writer.go:114-121`: "this floor IS a corruption safety net, so
   it must not itself trust an unverified header"). Compaction's watermark is the same
   kind of safety-critical number read from an unverified header.
4. `applyCompactionChunk` (`compact_deletes.go:336-445`) fans out to
   `min(CompactionRewriteWorkers, len(sealed))` workers, default
   `min(NumCPU, 8)`. A cancel can land while workers are mid-rewrite or idle; the send
   loop drops undelivered segments and workers return nil, so the comment at lines
   403-415 explains the `waitErr == nil → waitErr = ctx.Err()` fold:

   > returning nil here would let the caller commit the chunk watermark and evict
   > tombstones for rewrites that never ran, leaving superseded rows below the watermark
   > alive permanently.

   This is the single most fragile line in the compaction path and the one Antithesis's
   node-hang / CPU-throttle / SIGTERM-during-pass faults attack directly.
5. `saveCompactionWatermark(chunkEnd)` then `Tombstones.Evict(chunkEnd)`
   (compact_deletes.go:198-206). Eviction after the durable watermark means a crash
   between them re-runs the chunk with a *larger* in-memory set — safe. The reverse order
   would not be.
6. `runSteadyCompactor` (compact_deletes.go:480-526) swallows pass errors by design
   ("A pass error must never tear down the daemon"). So a broken pass is *silent* except
   for `watermark_lag_seconds`. That means an assertion is the only detector.

## What to assert, concretely

- `Always`: after any pass, for every sealed segment with `header.MaxSeq <= W`, no
  surviving materialization row (`Kind.IsMaterialization()`) is superseded by a
  tombstone whose seq is `<= W` and strictly greater than the row's seq. This is exactly
  `tombstone.Snapshot.ShouldDrop` (`internal/tombstone/tombstone.go:153-165`) re-run over
  a fold of the whole archive up to `W` — i.e. an independent recomputation, not a reuse
  of the pass's own snapshot.
  ~~Requires reading the data dir; the public `segment` package is enough.~~
  **REVISED (Q6, 2026-08-02): read the archive over public XRPC, not the data dir.**
  There is no shared volume between jetstream and the workload
  (`deployment-topology.md:222,432` — volume semantics under node faults are "may keep,
  may lose", and sharing couples fault domains). The route is
  `listSegments` → `getSegment`, decoded with the public `segment` package, which is
  the same reuse with no volume at all. The recomputation itself is unchanged.
  Q6 consequence 1 also applies: the merged sim+workload container shares a fault domain
  with the upstream link, so run the recomputation inside an `ANTITHESIS_STOP_FAULTS`
  quiet window — which a whole-archive fold wants anyway.
- `Always`: no over-drop. Every row present in the pre-pass durable stream and *not*
  justified-droppable at `W` is still present after the pass. `OnBeforeCompactionPass`
  (`compact_deletes.go:135-137`) exists precisely to let a harness snapshot the
  pre-compaction stream at the right instant — it fires after the force-rotate, with
  `targetWatermark` known, before any rewrite. That hook is the reuse point for an
  Antithesis workload.
- `Always`: `compaction/seq` is monotonically non-decreasing across restarts (it is a
  single `SetVersionedUint64LE`, so a regression means a pebble-level durability
  failure).
- `Sometimes`: a pass is interrupted mid-chunk and the watermark does *not* advance —
  proves the abort path is reached rather than vacuously passing.
- `Reachable`: `AfterCompactionRewriteBeforeWatermark` equivalent — the state where at
  least one segment on disk has been rewritten but `compaction/seq` still lags. Recovery
  must re-run the chunk idempotently: `segment.Rewrite` returns
  `RewriteResult{Rewritten:false}` with no file mutation when `rowsDropped == 0`
  (`segment/rewrite.go:126-128`), which is what makes re-running safe.

## Timing windows and configuration dependencies

- `CompactionInterval` gates whether compaction runs at all (`0` disables it, and
  `runSteadyState` then detaches the tombstone set entirely,
  `internal/ingest/orchestrator/steady.go:49-54`). The workload must set a **short**
  interval (the oracle uses 1h in the power-loss runtime) so passes actually interleave
  with ingest and faults.
- `CompactionTombstoneCap` drives chunking. With a small cap, `collectCompactionTombstones`
  breaks early and sets `chunkEnd = min(f.header.MaxSeq, targetWatermark)`
  (compact_deletes.go:328-331), so one pass commits several intermediate watermarks —
  many more crash points. Setting a small cap is the cheapest way to multiply the
  interesting states.
- `maybeTriggerCompaction` (`internal/ingest/live/consumer.go:~742`) fires an early pass
  when the set hits the cap; `minCompactionTriggerSpacing = 30 * time.Second`
  (compact_deletes.go:43) floors the rate. ~~**Clock-jitter faults interact with this
  floor** (`time.Since(lastPass)`), and with the pass timer, which is a cheap extra
  exploration axis.~~
  **SUPERSEDED (Q1, 2026-08-02): clock faults are punted, so this axis is gone.** Drive
  the trigger the honest way instead — a small `CompactionTombstoneCap` plus enough
  delete/update traffic makes the cap-trigger fire on its own schedule, and CPU throttle
  stretches the pass rather than the clock. Reactivatable if clock faults are ever
  enabled; not worth designing around now.
- `withRewriteLock` scopes to the *chunk*, not the pass (compact_deletes.go:173-181), so
  a timestamp-import `segment.Patch` can interleave between chunks. Both are per-segment
  atomic (tmp + rename + dir fsync) and idempotent, which is the stated reason it is
  safe. **Q4 (2026-08-02) makes this reachable rather than hypothetical:** the
  operator-triggered timestamp import is **in scope**, as a crash-loop test template
  driven by a bearer-authenticated XRPC POST against the live steady-state server. Q4
  explicitly names `withRewriteLock` import↔compaction contention — "a bare mutex whose
  entire correctness argument is a doc comment" — as one of the reasons
  `import-patch-is-a-generation-change-source` earns its place. So this bullet is now a
  live interleaving this property will actually see, and the independent recomputation
  above must tolerate an import having patched a sealed segment mid-fold (a patch
  changes the header checksum and ETag but not the seq envelope or the row set).

## Fault requirements

**REVISED (Q1 + Q7, 2026-08-02).**

Over-retention/over-drop under interrupted passes needs a crash for the crash half.
**Node termination is workload-DIY** from an `anytime_` test command, not a platform
fault — so the earlier phrasing ("needs node termination") described a mechanism, not a
tenant gap to escalate. The cancel half is reachable with a workload-issued SIGTERM
plus CPU throttle / node hang to stretch `g.Wait()`, all of which are in the default
fault set Q1 confirms is enabled.

**Aim the kill at leg 4** — `applyCompactionChunk`'s
`waitErr == nil → waitErr = ctx.Err()` fold (`compact_deletes.go:403-419`), the single
most fragile line in the compaction path. A workload kill can be armed on
`jetstream_compaction_segments_rewritten_total` moving (i.e. workers are mid-rewrite),
which is exactly when the fold matters; a random platform kill mostly lands between
passes. Same for the cancel arm: send SIGTERM on the same trigger.

~~Clock jitter is a bonus axis for the trigger spacing.~~ **Removed — clock faults are
punted (Q1).** See the trigger-spacing bullet above for the replacement.

**Q7 (ENOSPC descope) — read this before adding a disk-full arm.** Antithesis has no
good way to simulate ENOSPC, so disk faults are out of scope for the campaign. For this
property that is a **change of inducer, not a loss of coverage**: compaction failure is
induced by **ctx cancellation and crash** (a node hang expiring mid-`segment.Rewrite`,
or a crash-kill mid-pass), both of which exercise the `ctx.Err()` fold at
`compact_deletes.go:403-415` that exists precisely so a cancelled chunk cannot commit
its watermark. CPU throttle contributes *slowness*, not *failure*, so it widens the
window without producing the error. ENOSPC itself stays covered by the existing
`segment.IOFaultInjector` tier, which wraps a chosen errno at a chosen (op, ordinal) —
Q7 frames this as a division of labour, and the topology already retains that seam as
"uniquely valuable — Antithesis has no equivalent primitive."

One knock-on worth carrying from Q7's sibling analysis: without ENOSPC the available
inducers are **episodic rather than sustained** (after each crash or hang the next pass
succeeds and `Tombstones.Evict` runs). That does not weaken this property's watermark
clauses — one interrupted pass is enough to test the fold — but it is why the sibling
`compaction-progress-and-tombstone-bound`'s *memory* arm becomes weakly reachable.
Do not borrow that property's tombstone-growth evidence for this one.

## Open Questions

- ~~`listSealedCompactionSegments` reads `header.MaxSeq` with `SkipChecksum: true` while
  `ingest.Open` deliberately verifies for the analogous floor. Is that asymmetry
  intentional … or an oversight? … Antithesis injects no disk-corruption faults, so if
  the answer is "intentional" this sub-concern drops out entirely.~~
  **CLOSED by Q7 (2026-08-02), on the question's own terms.** Disk faults are descoped
  for the campaign, so the corrupt-header scenario is unreachable here regardless of
  which answer is correct, and the sub-concern drops out as the question itself
  anticipated. The underlying asymmetry is still a real code question — compaction
  reads a safety-critical watermark from an unverified header while `ingest.Open`
  refuses to — and it is worth raising with maintainers as **repo work outside this
  campaign**, in the same bucket Q7 put the `WrapDiskFull` message inconsistency.
  Corruption of that header is, in any case, the `segment.IOFaultInjector` tier's
  domain, not Antithesis's.
- Does `Snapshot.Merge` (`tombstone.go:167-178`) handle a `sync` tombstone and an
  `account` tombstone for the same DID at different seqs the way compaction needs? It
  keeps the higher seq and *its* reason. If a lower-seq `account` tombstone is the one
  that should determine the drop *reason* for metrics, the reason label is wrong but the
  drop decision is right — cosmetic, but worth confirming before asserting on
  `compaction_rows_dropped{reason}`.
- Is there a case where `targetWatermark` can exceed the highest seq covered by the
  tombstone fold because a sealed segment's `EventCount > 0` but all its rows fall
  outside `(watermark, targetWatermark]`? `collectCompactionTombstones` skips such
  segments (line 297) but `targetWatermark` came from the unfiltered sweep. If yes, the
  pass legitimately commits a watermark over a window it folded nothing for — harmless,
  but the independent checker must model it or it will report a false over-retention.

- **New (Q4, 2026-08-02):** with the timestamp import in scope, an import `Patch` can
  land between compaction chunks. `import-patch-is-a-generation-change-source` records
  that a patch changes a sealed segment's generation (new header checksum, new ETag)
  while `jetstream_compaction_segments_rewritten_total` stays flat. Does the
  independent recomputation in this property's first `Always` re-open segments by path
  and therefore silently pick up a patched generation mid-fold? If so it is benign (the
  row set and seq envelope are unchanged by `Patch`), but the checker must not treat a
  changed ETag as evidence of a compaction rewrite. `(partial: Patch's per-segment
  atomicity — tmp-write → fsync → rename → dir-fsync, verified in Q4 — means a fold
  never sees a torn file, so this is a bookkeeping question, not a correctness one)`
- **New (Q2, 2026-08-02):** `OnBeforeCompactionPass` (`compact_deletes.go:135-137`) is
  the reuse point named in this file's over-drop clause, and it is an existing
  production hook. With the SDK behind the `internal/dst` wrapper, the pre-pass snapshot
  it enables can be `GhostState` — real under `-tags antithesis`, allocating nothing in
  the stub build. That removes the memory objection to snapshotting a whole
  pre-compaction stream on a production hook. Worth confirming the hook is invoked
  unconditionally rather than only when a test harness sets it.

### Investigation Log

#### What the 2026-08-02 maintainer interview settled for this property (Q7, Q1, Q6, Q4, Q2)

- Examined: `open-questions.md` Q7 (ENOSPC descope and the ctx-cancel/crash
  replacement), Q1 (faults; the clock punt), Q6 (topology merge; no shared volume),
  Q4 (timestamp import in scope), Q2 (SDK + `GhostState`). Re-read
  `deployment-topology.md:222,432` for the shared-volume posture.
- Found (Q7, the substantive change): compaction failure must be induced by **ctx
  cancellation and crash**, not ENOSPC. This is a change of inducer rather than a loss
  of coverage — the `ctx.Err()` fold at `compact_deletes.go:403-415` is the same target
  either way, and ENOSPC remains covered end-to-end by the `segment.IOFaultInjector`
  tier. Rewrote Fault requirements to say so, and added the caveat that the available
  inducers are episodic, which matters for the sibling property's memory arm but not
  for this one's watermark clauses.
- Found (Q1): clock faults are punted, so the trigger-spacing exploration axis
  (`minCompactionTriggerSpacing`, `time.Since(lastPass)`) is gone. Replaced with the
  honest lever — a small `CompactionTombstoneCap` plus delete/update traffic. Also
  reframed "needs node termination" as workload-DIY and, more usefully, noted that the
  kill can now be **aimed at leg 4** by arming on
  `jetstream_compaction_segments_rewritten_total`.
- Found (Q6): the independent recomputation cannot read the data dir — no shared
  volume. It goes over `listSegments`/`getSegment` with the public `segment` package,
  inside an `ANTITHESIS_STOP_FAULTS` quiet window since the workload shares a fault
  domain with the upstream link.
- Found (Q4): the `withRewriteLock` import↔compaction interleaving this file listed as
  a config dependency is now a live path, because the timestamp import is in scope.
  Upgraded the bullet and added a new open question about whether the checker can
  mistake a patch-induced generation change for a compaction rewrite.
- Found (Q7 again, closing an open question on its own terms): the `SkipChecksum: true`
  asymmetry question explicitly said it "drops out entirely" if disk-corruption faults
  are absent. They are. Closed it, while recording that the underlying code question is
  still worth raising with maintainers as out-of-campaign repo work.
- Not found: anything in the resolutions bearing on the `Snapshot.Merge` reason-label
  question or the `targetWatermark`-beyond-the-fold question. Both survive unchanged.
- Conclusion: no claim in this file is contradicted. Two exploration axes were removed
  (clock jitter, disk-full), one was added (import patches between chunks), the
  archive-read route changed, and the crash can now be aimed at the property's most
  fragile line instead of sampled randomly.


> **C3 (tombstone cap) — required for the profiles to mean anything.** Shipped defaults
> are a 4h compaction interval **and** a cap of 32,000,000, so a "Profile A = shipped
> defaults" that omits the cap leaves compaction **off entirely**. Set
> `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` and `JETSTREAM_COMPACTION_INTERVAL=20s` in
> **both** profiles, so the lookback floor is the only variable that differs. Note the
> **cap is the binding knob, not the interval**: `runSteadyCompactor`
> (`compact_deletes.go:480-521`) selects on both, and the cap-triggered arm resets the
> timer, bounded only by `minCompactionTriggerSpacing = 30s` (`:43`).

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
