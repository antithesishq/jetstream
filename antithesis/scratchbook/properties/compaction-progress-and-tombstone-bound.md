# compaction-progress-and-tombstone-bound

> **Reshaped by Q7 (2026-08-02).** Disk faults are **descoped** — Antithesis has no good
> ENOSPC. This property keeps its **progress arm** but its failure inducer changes from
> ENOSPC to **ctx cancellation and crash**. Its **tombstone-memory arm becomes weakly
> reachable** and is flagged as such throughout: the bound stays as a cheap standing
> check, but this property does **not** claim to exercise the leak. ENOSPC remains covered
> by the existing `segment.IOFaultInjector` tier — a division of labour, not a gap.

## What led here

The steady-state compactor is the one background subsystem whose documented failure policy
is "swallow the error and retry forever", and the memory it holds is only released by a
*successful* pass. That combination is an unbounded-growth path that no existing test
exercises.

**Superseded reasoning, kept for the record:** this file originally added "and it is
reachable by any sustained I/O degradation." Q7 removes that clause. Sustained I/O
degradation is precisely what Antithesis cannot produce, and the inducers it *can*
produce — a node hang expiring mid-`segment.Rewrite`, a crash-kill mid-pass — are
**episodic**, not sustained. After each one the next pass succeeds and `Tombstones.Evict`
runs. See "What Q7 changed" below.

The failure policy is explicit in the code:

`internal/ingest/orchestrator/compact_deletes.go:487-497`

```go
// Spec §5 failure policy: a failed pass aborts without advancing
// the watermark and the next pass retries; watermark_lag_seconds
// is the operator's paging signal. A pass error must never tear
// down the daemon (it would cancel the live consumer and turn a
// transient IO error into an ingestion outage / crash loop).
runPass := func() {
    if err := o.runDeleteCompaction(ctx, compactionSteady, liveWriter); err != nil && ctx.Err() == nil {
        o.logger.ErrorContext(ctx, "steady compaction pass failed; will retry", "err", err)
    }
    lastPass = time.Now()
}
```

The eviction is downstream of the watermark commit:
`compact_deletes.go:197-207` — `saveCompactionWatermark(chunkEnd)` then
`o.cfg.Tombstones.Evict(chunkEnd)`. A pass that fails anywhere before that line evicts
nothing.

Meanwhile the live set grows on **every ingested event** via the writer's `OnAppend` hook
(`internal/ingest/live/consumer.go:100-120` → `tombstone.Set.Observe`,
`internal/tombstone/tombstone.go:53-62`), which runs *under the writer mutex*.

The two knobs and their defaults:

- `--compaction-interval` default **4h** (`cmd/jetstream/main.go:364-367`).
- `--compaction-tombstone-cap` default **32,000,000** entries
  (`cmd/jetstream/main.go:370-373`). Exceeding it makes the live consumer fire an early
  pass (`consumer.go:748-762` `maybeTriggerCompaction`), coalesced through a
  size-1 channel.
- `minCompactionTriggerSpacing = 30 * time.Second`
  (`compact_deletes.go:42`) floors how often cap-triggered passes may run back to back —
  and its own comment says why: "defense-in-depth: if eviction ever falls short (e.g. a
  failed pass), the consumer re-fires the trigger on the next event and this floor keeps
  the compactor from spinning full passes."

So the code already anticipates repeated failed passes; what it does *not* do is bound the
memory that accumulates while they fail. At 32M entries with
`entryOverheadBytes = 64` (`tombstone.go:36`) plus DID/collection/rkey strings, the cap
alone is multiple GB of live Go map — and the cap is a *trigger*, not a ceiling: nothing
refuses to `Observe` past it.

There are gauges for all of it, so the property is checkable from `/metrics` with no new
instrumentation (names verified in `internal/ingest/orchestrator/metrics.go`, namespace
`jetstream`, subsystem `compaction`):

- `jetstream_compaction_tombstone_set_entries` / `jetstream_compaction_tombstone_set_bytes`
  (fed by `Set.Len` / `Set.ApproxBytes`)
- `jetstream_compaction_watermark_seq` — set only on a successful chunk (`:198`)
- `jetstream_compaction_watermark_lag_seconds` — the documented paging signal
- `jetstream_compaction_passes_total` / `jetstream_compaction_passes_early_total` — a rising
  pass count with a frozen `watermark_seq` is the exact failing-pass signature

## What Q7 changed

**The failure inducer.** Not ENOSPC — **ctx cancellation and crash**:

- A **node hang** expiring mid-`segment.Rewrite`, or a **workload-driven crash-kill**
  (Q1: DIY from an `anytime_` test command) landing mid-pass. Both exercise the `ctx.Err()`
  fold that exists precisely so a cancelled chunk cannot commit its watermark.
- **Verified location, and a citation correction.** The fold is at
  `internal/ingest/orchestrator/compact_deletes.go:403-415` — `waitErr := g.Wait()` at
  `:403`, the six-line rationale comment at `:404-409`, `if waitErr == nil { waitErr =
  ctx.Err() }` at `:410-412`, the return at `:413-415`. Both `open-questions.md` (Q7) and
  `property-catalog.md` cite this as `:405-419`; the range is off by a couple of lines in
  both directions. The comment states the stakes exactly: *"returning nil here would let
  the caller commit the chunk watermark and evict tombstones for rewrites that never ran,
  leaving superseded rows below the watermark alive permanently."*
- **CPU throttle contributes slowness, not failure.** It widens the window in which a hang
  or crash can land, and it makes passes exceed the interval so the 30 s trigger-spacing
  floor and the cap-triggered early-pass path get exercised — but on its own it produces
  no pass error.

**The tombstone-memory arm is now weakly reachable.** Unbounded growth needs *sustained*
pass failure. Crash and hang are episodic: after each one the next pass succeeds and
`Tombstones.Evict(chunkEnd)` runs (`compact_deletes.go:203-205`), releasing everything
below the new watermark. So the honest statement is:

> The `Always(tombstone_set_entries <= K * configured_cap)` bound stays as a cheap
> standing check with no fault dependency. It is **not** evidence that the leak was
> exercised, and the property must not be reported as covering it. The leak's
> precondition — many consecutive failed passes — is not reliably reachable in this
> environment.

Practically: do **not** pair the memory bound with a `Sometimes(passes_total increased
while watermark_seq unchanged)` and call that anti-vacuity for the memory clause. That
`Sometimes` is real and worth keeping for the **progress** arm, but a handful of failed
passes is not the regime the memory bound is about.

## Superseded: ENOSPC during a rewrite is "fatal" but swallowed

**Out of scope for this campaign per Q7; retained as a repo-facing maintainer question.**

`internal/ingest/enospc.go:16-25` `WrapDiskFull` produces
`"fatal persistence error: disk full while %s ... : free space or move the data directory,
then restart jetstream"`. It is applied at
`compact_deletes.go:384` (`"rewriting segment during compaction"`).

That error returns up the stack into `runPass` above, where it is logged at Error level and
retried on the next interval. The operator-facing wording says *fatal*; the actual
behavior is *retry forever, with the tombstone set growing on every appended event*. Which
of these two is intended is not documented in `specs/gotchas.md`.

Q7's verdict: this is **at minimum an operator-facing inconsistency** and stays open as a
question *for the repo*, but **no property depends on the answer now**. It is not a
coverage gap either — ENOSPC is already injected deterministically by
`segment.IOFaultInjector` (verified: the seam is declared at `segment/rewrite.go:24-26`
and consulted before every tmp-file write, sync, rename and parent-dir sync on the rewrite
path, `rewrite.go:148-227`), which drives the disk-full operator message end-to-end
through a real runtime. Antithesis simply does not duplicate a tier that already exists
and works.

## What goes wrong if violated

Under sustained degradation the archive stops physically compacting while the in-memory
tombstone set grows on every event. Two outcomes, both bad and neither crash-loud.
**Q7 caveat: outcome 1 describes the production hazard, not what this campaign will
reach** — episodic inducers do not sustain the growth (see "What Q7 changed"). Outcome 2
is reachable in a bounded form: a fault window spanning several consecutive passes leaves
deleted rows physically present for the duration, which the progress arm does detect.

1. OOM kill of a "mission-critical, long-lived" daemon — an unclean death whose recovery
   path (`rebuildLiveTombstones`, `compact_deletes.go:527+`) then has to re-fold every
   sealed segment above the frozen watermark, which is exactly the backlog that grew while
   it was stuck. The rebuild cost is deliberately scaled to the *watermark backlog*
   ("rebuild cost must scale with the watermark backlog, not the archive — spec §3.4"), so
   a large backlog makes the restart slow too.
2. Silent unbounded disk growth: deleted records are never physically removed, so the
   archive keeps serving rows the network has deleted (a T&S obligation, not just a
   capacity issue).

## Timing window

- The default 4 h interval is far too long for any Antithesis run: the harness must set
  `JETSTREAM_COMPACTION_INTERVAL` to seconds and the tombstone cap to something reachable
  (thousands, not 32M) so the cap-trigger path and the 30 s spacing floor both get
  exercised.
- The interesting interleaving is a fault window that spans *several* consecutive passes,
  then a quiet window: the property is that the watermark resumes advancing.
- The `ctx.Err()` fold at `compact_deletes.go:403-415` (see "What Q7 changed" for the
  citation correction) is now the **primary** mechanism this property exercises, not a
  secondary interleaving. A mid-pass cancel — node hang expiring, or shutdown — is the
  fault vector; a mid-pass I/O error is out of scope.
- **Crash-kill timing (Q1).** The kill is workload-driven from an `anytime_` command, so
  it can be *aimed*: fire it after observing `jetstream_compaction_passes_total` tick
  without a matching `jetstream_compaction_watermark_seq` move, which is the in-pass
  window. A random platform kill could not do that. Carry Q1's caveat: a self-inflicted
  `docker kill` preserves less than a platform node-termination fault and differs in what
  it does to non-durable filesystem state, so the `Sometimes` proving the kill landed
  mid-pass is **mandatory rather than advisory**.

## Open questions

- **Is unbounded `tombstone.Set` growth an accepted trade or a defect?** Read: `Observe`
  unconditionally inserts, so the cap is a trigger, not a bound, and "tombstone memory is
  bounded" is only true *if passes succeed*. If the design accepts unbounded growth as the
  price of never dropping a tombstone (dropping one would permanently over-retain a
  deleted row — a correctness bug), the property is *eventual progress* and memory is a
  standing observation. Leaning toward the latter given the invariants file's stance, but
  not stated anywhere. **Q7 changes the urgency, not the answer:** since the campaign
  cannot reach the regime, this is now a repo question rather than a blocker on the
  assertion.
- **What is a defensible `K` in `tombstone_set_entries <= K * cap`?** With the leak
  unreachable, the bound is guarding against a *different* failure than the one it was
  written for — a bug in `Evict`, or an eviction that silently no-ops. That argues for a
  tight `K` (small multiple of the cap) rather than the loose one an anti-OOM bound would
  use. Not settled.
- **Does an import pass (`import_pass.go:470` also wraps ENOSPC) share the same
  retry-forever posture, or is it terminal for the job?** Divergent behaviour on identical
  conditions would be its own finding. **Now purely a code-reading question**, since Q7
  removes the ability to produce the condition at runtime — and Q7 separately notes that
  `import-converges-under-crash-and-resubmission` loses only its terminal-failure
  `Sometimes` for the same reason.
- **Should the progress arm be reframed onto shutdown rather than faults?** A graceful
  SIGTERM mid-pass is a ctx cancellation the workload issues *and knows it issued* — the
  same lever `bounded-shutdown-with-wedged-subsystem` gained from Q13. That is a cheaper,
  more attributable cancel than waiting for a node hang to expire in the right window, and
  it exercises the identical fold. Worth evaluating as the primary inducer, with node hang
  as the unattributable-but-realistic complement. Newly raised. `(not investigated)`

**Removed as answered:** "Is retry-forever on ENOSPC intended?" (Q7 — descoped for this
campaign; retained as a repo-facing question in the superseded section above) and "How
does Antithesis produce sustained write failure?" (Q7 — it does not; the answer is that
`segment.IOFaultInjector` owns that tier).

### Investigation Log

#### Does a failed compaction pass release any tombstone memory?

- Examined: `internal/ingest/orchestrator/compact_deletes.go` (`runSteadyCompactor` 480-525,
  the chunk loop 150-215, `collectCompactionTombstones` 292-333, `applyCompactionChunk`
  334-420), `internal/tombstone/tombstone.go` (`Observe` 53, `Evict` 76, `Replace` 93,
  `ApproxBytes` 118), `internal/ingest/live/consumer.go:100-120,748-762`.
- Found: `Tombstones.Evict(chunkEnd)` is called only at `compact_deletes.go:205`, after
  `saveCompactionWatermark` succeeds. Every earlier return path (force-rotate failure,
  watermark load, segment open, block decode, fold, rewrite, manifest reconcile) leaves the
  set untouched.
- Found: `Observe` is unconditional; there is no cap check inside `tombstone.Set`. The cap is
  consulted only by `consumer.maybeTriggerCompaction` (to fire a trigger) and by
  `collectCompactionTombstones` (to cut a chunk short at `capEntries`).
- Found: with compaction disabled (`CompactionInterval == 0`) the orchestrator deliberately
  detaches the set — `steady.go:47-54`: "With compaction disabled nothing ever evicts the
  live set, so feeding it would leak memory without bound; leave it detached." The team has
  reasoned about exactly this leak in the disabled case but not in the failing case.
- Not found: any bound, backpressure, or shed path for the tombstone set under repeated pass
  failure; and no entry in `specs/gotchas.md` accepting it.
- Conclusion: the growth path is real and unguarded. Whether it is a defect or an accepted
  trade is the open question above — no longer `(needs human input)` for the campaign's
  purposes, because Q7 removed the property's dependence on the answer.

#### Is the ENOSPC descope a coverage gap, and is the `ctx.Err()` fold really where a cancel lands? (Q7)

- Examined: `internal/ingest/orchestrator/compact_deletes.go:395-420` (the worker-join and
  ctx fold) and `:195-210` (watermark commit → `Tombstones.Evict`); `segment/rewrite.go`
  (`IOFaultInjector` field at `:24-26`, `beforeSegmentIO` call sites at
  `:148,155,162,190,196,205,218,227`); Q7's resolution.
- Competing reading named before looking: "descoping disk faults leaves ENOSPC untested,
  so this is a coverage gap dressed up as a scoping decision."
- Found (discriminating): it is not a gap. `IOFaultInjector` is consulted before **every**
  write, sync, rename and parent-dir-sync on the rewrite path — the exact op set ENOSPC
  can fail — and wraps a chosen errno at a chosen (op, ordinal). That is a *more*
  precise instrument than a full volume, and it already runs in-tree. Antithesis has no
  equivalent primitive, which is why the topology retains the seam as "uniquely
  valuable." Division of labour, confirmed.
- Found (citation correction): the fold is at `:403-415`, not the `:405-419` cited in Q7
  and in `property-catalog.md`'s Antithesis Angle. Same code, off-by-a-few range. Reported
  so the catalog can be corrected.
- Found: the fold is the *only* thing standing between a cancelled chunk and a committed
  watermark — `saveCompactionWatermark` and `Metrics.setCompactionWatermark` at `:198-201`
  and `Tombstones.Evict` at `:203-205` all run unconditionally once `applyCompactionChunk`
  returns nil. So a cancel that reaches the fold is exactly the interleaving the property
  wants, and a regression that removed the fold would produce permanently-alive superseded
  rows below an honest-looking watermark.
- Not found: any other cancellation-sensitive commit point in the pass; and no in-tree test
  that cancels mid-chunk and asserts the watermark did not move.
- Conclusion: the reshaped fault vector is sound and lands on real, load-bearing code. The
  memory arm's downgrade to "weakly reachable" is the honest reading and is flagged
  throughout the file.
