# Evidence: durable-metadata-never-ahead-of-segment-data

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: data integrity under faults; failure recovery / restart correctness

## What led to identifying this property

This is *the* load-bearing durability invariant of the whole system, stated in three
places:

- `docs/README.md` §3.5 / §3.1.1 — "append and fsync the block into the active segment
  file first, then commit the pebble batch (with `sync=true`)".
- `specs/invariants.md` — "**fsync the segment before you commit to pebble.** … because
  the cursor is written after the data, a crash between the two leaves `relay/cursor`
  pointing at or before the last durable event".
- Repeated in code comments at every commit site:
  `internal/ingest/writer.go:572-587` (`flushAndRotateLocked`),
  `internal/ingest/writer.go:247-255` (`Close`),
  `internal/ingest/async_flush.go:196-207` (`rotateIfFull`).

The invariant is claimed. It is *not* asserted anywhere at runtime. That asymmetry is
the whole reason this is the top property.

## The specific gap: `ingest.Open` reconciles upward but never detects downward

`internal/ingest/writer.go:197-227`:

```go
pebbleSeq, err := loadNextSeq(cfg.Store, cfg.SeqKey)
...
reconciled := pebbleSeq
if foundEvents && maxSeq+1 > reconciled {
    reconciled = maxSeq + 1          // repair: metadata BEHIND data
}
if reconciled > pebbleSeq {
    saveNextSeq(cfg.Store, cfg.SeqKey, reconciled)
}
```

`maxSeq` is the highest seq actually present in durable segment bytes — from
`segment.ScanMaxSeqFS` on a resumed active file (line 99), from the verified sealed
header's `MaxSeq` (line 121-141), or from `recoverSealedTailMaxSeq` on lower sealed
segments (line 186-195).

The healthy-crash direction (`pebbleSeq < maxSeq+1`) is repaired. The
**invariant-violating** direction (`pebbleSeq > maxSeq + 1`) is silently accepted:
`reconciled` stays at `pebbleSeq`, `Open` logs "opened" and returns success. That state
means the metadata store commits a `seq/next` (and, in the same batch,
`relay/cursor` and the syncstate ratchets — see `internal/ingest/live/consumer.go:349-390`
`onDurableBatch`) that describes events which are **not on disk**. Consequences:

- A permanent hole in the seq space. `/subscribe` cold reads walk sealed segments +
  active flushed blocks; seqs in the hole exist in no source. `WalkFromCursor`'s
  no-progress guard would trip and disconnect the subscriber in a loop, or (worse) the
  walk jumps the gap the way #190 described.
- `relay/cursor` ahead of durable data means the firehose resumes *past* events that
  were never archived — permanent, unrecoverable archival loss, with no metric.
- `manifest.validateSegmentSeqMonotonicity`
  (`internal/manifest/manifest.go:~780`) enforces disjoint ascending seq envelopes
  across sealed segments, so a hole survives to serving without being flagged.

## Why the existing test rig cannot reach this

The power-loss oracle (`internal/oracle/powerloss_runtime_test.go`,
`internal/ingest/orchestrator/powerloss_strictfs_test.go`) models power loss with a
strict in-memory `vfs.MemFS` plus a `crashpoint.Injector` that fires at 17 *named*
boundaries (`internal/crashpoint/crashpoint.go:22-115`). It therefore tests exactly the
17 seams somebody thought of, on a filesystem whose fsync semantics are modelled rather
than real. It cannot:

- crash between the `WriteAt` and the `syncSegmentFile` inside
  `segment.Writer.flushLocked` (`segment/writer.go:530-570`) at a real page-cache
  boundary,
- crash while pebble's own WAL/MANIFEST is mid-fsync,
- crash while multiple producers hold different stages of the pipeline
  (see `shared-writer-concurrent-append-integrity`).

`specs/notes/2026-06-20-oracle-report.md` §10 records the broader version of this: the
fault swarm is deliberately bounded inside atmos's retry budget, so "the
fail-loud/bounded-drop contract under budget-EXCEEDING faults is untested".

## Where the assertion goes

Strongly prefer SUT-side instrumentation over a workload-only check. **Q2 (2026-08-02)
makes SUT-side assertions available on day 1**, not day 2: the Antithesis SDK is
approved behind a paradedb-style `internal/dst` wrapper (`dst_enabled.go` with
`//go:build antithesis`, `dst_stub.go` with `//go:build !antithesis`), and production
code calls `dst.Always(...)` rather than the SDK. So clause 1 below is implementable
immediately.

1. In `ingest.Open`, immediately after `pebbleSeq` is loaded and `maxSeq`/`foundEvents`
   are known (writer.go:~203), `dst.Always(!foundEvents || pebbleSeq <= maxSeq+1, …)`.
   This has the exact two numbers in hand; no external observer can reconstruct
   `maxSeq` without re-walking every segment. Message must name the key (`cfg.SeqKey`)
   since the same code path runs for `live.BootstrapSeqKey` and `live.SteadySeqKey`.
2. ~~Same shape for the cursor, at `live.Consumer.Run` after `LoadUpstreamCursor`
   (`internal/ingest/live/consumer.go:~712`): the persisted `relay/cursor` must be `<=`
   the max `UpstreamRelayCursor` among durable archived events. This one needs a scan,
   so it is better as a `finally_` / quiet-period check reading the data dir with the
   public `segment` package.~~
   **WITHDRAWN — not implementable by any observer, verified 2026-08-02.**
   `UpstreamRelayCursor` is an in-memory-only `segment.Event` field: `segment/event.go:70-74`
   says so ("not on any subscriber wire and the current segment block format does not
   persist it") and the block column set confirms it — `segment/block.go:154-163`
   encodes exactly `Seq`, `WitnessedAt`, `IndexedAt`, `Kind`, and the
   Collection/DID/Rkey/Rev/Payload lengths-and-bytes, with no cursor column. So "the
   max `UpstreamRelayCursor` among durable archived events" cannot be recomputed from
   the archive at all, in-process or out. The catalog already records this withdrawal;
   it is repeated here because the same mistaken premise recurs in
   `revless-marker-replay-protection-survives-crash` (see that file's log).
   Secondary reason the same clause could not have been a workload check anyway:
   **Q6 removed the shared-volume option** — the merged sim+workload container reads
   the archive over public XRPC (`listSegments`/`getSegment`), never off jetstream's
   data dir (`deployment-topology.md:222,432`).

A workload-only variant is possible (a subscriber records the highest seq it ever saw
and the run's final `finally_` pass re-reads the archive from cursor 0 checking for
holes), but it detects the symptom late and cannot distinguish "hole" from "the
subscriber saw a non-durable seq" (see `subscriber-seq-content-stable-across-restart`).

## Timing windows worth knowing

- The window between block fsync and pebble commit is one `Store.Commit(b, SyncWrites)`
  — microseconds to milliseconds, but it is entered once per 4096 events
  (`segment.DefaultMaxEventsPerBlock`), i.e. constantly **while events are flowing**.
  Refinement from Q9's side finding, re-verified here: the **documented 30-second block
  flush does not exist**. `docs/README.md:157` promises a flush at 4096 events *or* 30 s
  elapsed; the timer was deferred in
  `specs/notes/2026-05-21-live-firehose-consumer-design.md:24` and never landed —
  `grep -n 'NewTicker\|time.Tick' internal/ingest/**.go` returns **nothing**, and the
  only steady-state `Flush` callers are merge (`merge_runner.go:157`),
  `ForceRotate`/compaction, and `Close`. So on a firehose stall the block simply sits
  open: the *frequency* of the window is event-driven, not time-driven, and a
  stalled-upstream fault does not sample it at all. Aim the kill at throughput, not at
  wall-clock.
- `commitDurableBatchLocked` deliberately calls `context.WithoutCancel(ctx)`
  (writer.go:883) so the metadata commit runs to completion even on shutdown. A node
  *hang* or CPU throttle stretches this window arbitrarily; a node *termination* during
  it is the interesting case.
- `Close`/`SealActiveAndClose` take the same order (segment first, then
  `commitTerminalDurableBatchLocked`), so graceful shutdown has the same window.

## Fault requirements

**SUPERSEDED (Q1, 2026-08-02).** The original text read: *"Requires node-termination
(crash-kill) faults, which are commonly disabled by default … flag to the user."* That
framing is wrong in both halves and is retained only for the evidence trail.

The **default fault set is enabled** on the tenant (network faults, congestion,
partitions, node hang, CPU throttling). **Node termination is not a platform fault
here — it is DIY**, triggered by the workload itself from an `anytime_` test command
"with a small amount of work." **Clock faults are punted**, which does not affect this
property.

**That is strictly better for this property, not worse.** A random platform kill
samples uniformly and would almost never land in a window that is one
`Store.Commit(b, SyncWrites)` wide. A workload-timed kill can be **aimed**:

- Poll `/metrics` for a block-flush tick — `jetstream_ingest_segments_rotated_total`
  moves on rotation, and the per-flush signal to watch is the seq gauge advancing in
  4096-event steps (`Metrics.setNextSeq`, writer.go:429) — and fire the kill

> **CORRECTION (fable sanity check, 2026-08-02): that trigger signal is wrong, and it is
> load-bearing.** `Metrics.setNextSeq` fires on **every append** (`writer.go:430`), so
> `jetstream_ingest_next_seq` advances by 1 continuously and **never steps at flush
> granularity** — a kill aimed at it is aimed at nothing. Use
> **`jetstream_ingest_blocks_flushed_total`** instead (incremented once per flushed block
> at `writer.go:619` and `async_flush.go:161`), optionally with the durable-seq gauge.
> Q1 made the *aimed* kill this property's principal advantage over a random platform
> kill, so getting this wrong silently degrades it to random sampling.

  *immediately* after the observed tick, when the process is most likely inside or
  just past the fsync and before the commit.
- Drive throughput up (the window's *frequency* is events-per-second, see Timing
  windows above), and use CPU throttle on the jetstream container concurrently to
  stretch the commit itself. Throttle widens; the aimed kill samples.

**The caveat Q1 attaches, and it lands squarely on this property.** A self-inflicted
kill (`docker kill`) preserves *less* than a platform node-termination fault and
differs in what it does to non-durable filesystem state. Q1 does not remove that
uncertainty — it moves it from the platform to our own kill implementation, where we
can at least measure it. Consequence: the
`Sometimes("a restart observed segment data behind the last pre-crash flush")` clause
is **mandatory, not advisory**. It is now the only evidence that the kill mechanism
actually reaches the durability boundary, and without it a green `Always` here is
indistinguishable from a kill that never sampled the window.

Also from Q1: the vacuity story now has two tiers. A *platform* fault absent from the
tenant reports PASS silently; a *workload-implemented* kill that never fires is
detectable by the workload itself and must be asserted on.

## Open Questions

- Does any production code path write `seq/next` *outside* the writer's durable batch,
  which could get ahead of segment data on its own? `saveNextSeq`
  (writer.go:848) is called from `Open`'s reconcile only, and `stageNextSeq` from
  `commitDurableBatchLocked`. If a future path adds a bare `saveNextSeq`, the assertion
  in `Open` is the only thing that would catch it — worth confirming with the owner that
  `Open` is the intended chokepoint. `(needs human input)`
- What should the system *do* when `pebbleSeq > maxSeq+1`? "Crash loud on our own
  corruption" (`specs/invariants.md`) argues for a fatal error, but `Open` currently
  proceeds. If the intended behaviour is fatal, the property is `Always` on a condition
  the code should also enforce; if the intended behaviour is "log and continue", the
  assertion is purely observational and the catalog entry should say so.
  **Q15 (2026-08-02) settles the *shape* of the answer even though the behaviour
  question stays open: assert alongside, never replace.** Whatever `Open` does today,
  the `dst.Always` goes in beside it and does not change control flow — a DST build
  that continues where production dies explores states production cannot reach.
  `(needs human input)` on the fatal-vs-log question only.
- ~~Is `relay/cursor` genuinely never ahead of durable data given atmos's
  `client.Cursor()` watermark semantics? … The property must exclude verifier-dropped
  seqs, which means the check needs the drop counter or must be stated as "ahead only
  by events counted on `verify_queue_drops`".~~
  **CLOSED as moot, 2026-08-02** — not because the concern is wrong (it is correct:
  `consumer.go:~527`'s `DropError` path advances the watermark past events the
  verifier shed, by design, so `relay/cursor` *can* legitimately lead archived data),
  but because the clause it qualified is withdrawn. There is no way to compute "max
  `UpstreamRelayCursor` among durable archived events" — the column is not persisted
  (`segment/block.go:154-163`). The verifier-drop subtlety is worth keeping in view for
  anyone who later proposes persisting the column.

**New, raised by the interview:**

- Q1's kill mechanism needs its own measurement before this property's green run means
  anything. Concretely: does `docker kill` on this platform discard the page cache for
  the segment file, or does the host flush it? If it flushes, `maxSeq` after restart
  equals the pre-crash tip and the window is never observed — the mandatory `Sometimes`
  is what detects that, but the *remedy* (e.g. adding an fsync-skipping fault tier, or
  accepting the property as ordering-only) is undecided. `(needs human input)`
- Q2's `AGENTS.md` follow-up applies here since this file's headline assertion is the
  first SUT-side `dst` call site: a Go build tag removes the SDK from the compiled
  binary but **not** from `go.mod`/`go.sum`. If the whitelist's intent is "absent from
  the module graph" rather than "not linked into the shipped artifact", the wrapper
  alone does not deliver it. `(needs human input)`

### Investigation Log

#### What the 2026-08-02 maintainer interview settled for this property (Q1, Q2, Q9, Q6)

- Examined: `open-questions.md` Q1 (fault availability), Q2 (SDK acceptance), Q6
  (topology merge), Q9 (side finding on the block-flush timer). Then re-verified the
  load-bearing code claims: `segment/event.go:66-88` and `segment/block.go:150-165`
  (the block column set); `internal/ingest/writer.go:407-440` (`appendLocked`, seq
  assignment and `setNextSeq`); `grep -n 'NewTicker|time.Tick' internal/ingest/*.go`;
  the non-test `Flush(` call sites across `internal/ingest` and `internal/jetstreamd`;
  `deployment-topology.md:222,432` (shared-volume posture).
- Found (Q1): node termination is DIY from an `anytime_` command, not a platform
  fault. This property gains from that — the fsync→commit window is one
  `Store.Commit` wide and can now be *aimed at* rather than sampled randomly. The
  price is that the kill preserves less than a platform fault would, which promotes
  the `Sometimes("a restart observed segment data behind the last pre-crash flush")`
  from advisory to mandatory. Rewrote Fault requirements accordingly; the old
  "commonly disabled by default, flag to the user" text is marked superseded in place.
- Found (Q2): the SDK ships behind an `internal/dst` build-tag wrapper, so the
  headline `ingest.Open` assertion is a **day-1** `dst.Always`, not a day-2 aspiration.
  Rewrote "Where the assertion goes" to say so.
- Found (Q9 side finding, independently re-verified): there is **no flush ticker
  anywhere in `internal/ingest`**. The documented 30-second block flush
  (`docs/README.md:157`) does not exist. So the crash window's frequency is purely
  event-driven; an upstream-stall fault does not sample it.
- Found (contradiction worth flagging): the second assertion clause in the original
  file — persisted `relay/cursor` vs. max archived `UpstreamRelayCursor` — is not
  implementable by *anyone*. `segment/block.go:154-163` encodes Seq, WitnessedAt,
  IndexedAt, Kind and the four string columns; there is no cursor column, exactly as
  `segment/event.go:70-74` states. Marked WITHDRAWN in place rather than deleted,
  because the identical mistaken premise appears in
  `revless-marker-replay-protection-survives-crash` and in Q11's own recommended fix.
- Not found: any repair path for the violating direction (`pebbleSeq > maxSeq+1`) —
  `Open` still silently accepts it, so the headline finding stands unchanged.
- Conclusion: the property's core is untouched and its implementability *improved* on
  both axes (day-1 SUT assertion, aimable kill). One clause withdrawn as unobservable;
  one `Sometimes` promoted to mandatory; one new open question about whether our own
  kill mechanism reaches the durability boundary at all.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
