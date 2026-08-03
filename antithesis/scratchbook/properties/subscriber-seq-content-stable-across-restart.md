# Evidence: subscriber-seq-content-stable-across-restart

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: idempotency and replay; data integrity under faults; failure recovery
- Novel (no issue behind it) — derived from the readable-log design plus the client's
  seq-dedup contract
- **Status after the 2026-08-02 interview (Q9): CONFIRMED LIVE BUG. This property
  ships expected to FAIL, and the failing run is the deliverable.** It is not a
  speculative probe and it is not a client-library caveat. See "What the interview
  settled" below; the sections above it are the original derivation, corrected in
  place where the interview found them wrong.

## What led to identifying this property

The readable log deliberately makes events **visible before they are durable**.
`specs/notes/2026-07-05-readable-log-writer-design.md` §5 option C (the adopted design):

> `Append`: allocate seq, place in ring — **readable by construction** from that instant.
> Durability pipeline … trails behind, advancing a `durableSeq` watermark.

The code matches. `internal/ingest/writer.go:407-452` (`appendLocked`) does, in order,
under `w.mu`: allocate `candidate.Seq = w.nextSeq`, `w.active.Append` (in-memory pending
block only), `w.nextSeq++`, **`w.readLog.append(&candidate)`**, `OnAppend`, and only then
— if the block is full — flush + fsync + pebble commit. The read log's durability
watermark advances separately in `commitDurableBatchLocked`
(`writer.go:913`: `w.readLog.advanceDurable(nextSeq)`).

`ReadableLog.ReadFrom` (`internal/ingest/readlog.go:184-210`) serves any cursor in
`[baseSeq, tipSeq)` — it **does not consult `l.durable`**. `durable` only bounds
*eviction* (`evictLocked`, readlog.go:164-178). So `/subscribe`'s hot tail
(`internal/subscribe/tail.go:145`) delivers up to `MaxEventsPerBlock` (default 4096)
events that are not yet on disk, on every block cycle.

Meanwhile the client's documented contract is a **seq-keyed dedup**. `specs/client.md`:

- line 40-41: "The bundled client dedups by seq on the live tail and keeps the
  backfill/live seam in seq order."
- line 130: "the consumer's seq dedup (`ev.Seq <= lastSeq` → drop)".
- line 257: "treat every boundary as at-least-once and dedup by seq".

Put those together and the hazard is structural: a subscriber can commit to
`lastSeq = N` on the strength of events that were never durable. After a crash-kill,
`ingest.Open` recovers `nextSeq` from **durable** data only
(`writer.go:99` `ScanMaxSeqFS`, `writer.go:204` `reconciled = max(pebbleSeq, maxSeq+1)`),
so post-restart `nextSeq` can be **well below** `N`. Seqs in
`[post-restart nextSeq, N]` are then re-allocated to whatever the writer appends next.

## The loss mechanism (this is the part that makes it a bug, not just a quirk)

`relay/cursor` also rolls back to the last durable commit
(`internal/ingest/live/consumer.go:349-390` stages it in the *same* pebble batch as
`seq/next`), so the firehose replays from there and the same upstream events are
re-ingested. If they land in the same seq slots, the client loses nothing.

But the steady writer has **two producers**, and their interleaving is not reproducible:

- the live consumer's `processBatch` (`consumer.go:572-...`), and
- up to `DefaultFailedRepoRetryWorkers = 16` retry workers appending whole-repo
  replacement streams through `AppendBatch`
  (`internal/ingest/backfill/retry.go:29,178,342`, wired at
  `internal/ingest/orchestrator/steady.go:116-137`).

Also non-reproducible: which upstream events atmos's parallel verifier yields in which
order (`consumer.go:44-57` documents that batch seqs are in *completion* order, not seq
order), and whether the merge-time `RunPendingRepoRetryPass` injects rows
(`merge.go:117`).

So post-restart the seq slots `[nextSeq, N]` can be filled with **different content** than
the pre-crash occupants. Concretely: pre-crash seqs 100..110 carried live commits `C1..C11`
and were delivered to a subscriber (`lastSeq = 110`). Post-restart `nextSeq = 100`; a
retry worker wins the race and lays down resync rows `R1..R5` at 100..104, then the live
replay lays `C1..C11` at 105..115. The subscriber reconnects with `?cursor=111`, receives
115.. onward, and **never sees `R1..R5` at all** — its own seq dedup guarantees it. Those
rows are on disk; the client's view of the archive has a hole.

~~Note also the interaction with `/subscribe`'s tip semantics: `ReadFrom` returns
`atTip=true` for any `cursor >= tipSeq` (readlog.go:206-208), so a client whose cursor is
*ahead* of the restarted server's tip parks silently at the tip and waits, then resumes at
its own cursor when the writer catches up.~~

**CORRECTED (Q9, 2026-08-02) — and the truth is worse than this paragraph said.** The
park-on-future-cursor path is real (`readlog.go:205-207`, verified: `if cursor >=
l.tipSeq { return nil, l.notify, false, true }`) but it is **not what fires on
reconnect**. It applies only to an *already-connected* subscriber whose live loop runs
ahead of the tip. A restart kills the socket, so the reconnect is a fresh HTTP request
and goes through `ResolveCursor` instead — where a cursor at or beyond the writer's
`NextSeq` **silently resolves to `ModeLive`**:

```go
// internal/subscribe/cursor.go:165-167 (verified in place)
if env.NextSeq == 0 || uint64(n) >= env.NextSeq {
    return CursorPlan{Mode: ModeLive, Requested: n, Clamped: true}, nil
}
```

and the handler then discards the requested position entirely
(`internal/subscribe/handler.go:355-358`, verified):

```go
startSeq := cursorPlan.StartSeq
if cursorPlan.Mode == ModeLive {
    startSeq = deps.Tail.Tip()
}
```

`Clamped=true`, no error, no close reason. **So the server itself walks past
`(tip, lastSeq]`** — every event re-ingested into that range after the restart is
skipped server-side before the client's dedup ever sees it. By `docs/README.md:74`'s
own words — *"If the server holds a matching event and walks past it without delivering
it, that's a bug — we crash rather than corrupt"* — that is a **server-side
at-least-once violation**, not merely an artifact of client dedup. The culpability
moves from the client library to the server. Both paths are silent, so the original
conclusion (silent loss) stands; the mechanism and the blame do not.

## What the system actually claims, and where the ambiguity sits

~~`specs/invariants.md` claims: at-least-once delivery; seqs are assigned at ingestion
and are instance-local; `?cursor=N` is inclusive. `specs/client.md:54` says "seq values
do not transfer" *across instances*. None of these say the (seq → content) binding is
stable across a **restart of the same instance** — but the client's seq dedup only makes
sense if it is. That gap is the property.~~

**SUPERSEDED (Q9). There is no ambiguity: the strong claim is documented and it is
false as written.** `docs/README.md:161` (verified): *"Note that sequence numbers will
never go backwards or be duplicated; they only go forward (even on crash and
restart)."* That holds only for **durable** seqs.

That the strong form was **intended** is overdetermined by the recovery code itself.
`writer.go:197-226`'s reconcile exists specifically to prevent seq reuse — its own
comments say *"this floor IS a corruption safety net"* (writer.go:116) and warn against
code that would *"reuse seqs those lower segments already own — the exact corruption
this recovery path defends against"* (writer.go:183). But it computes its floor from
**durable evidence only** (`ScanMaxSeqFS`, checksum-verified sealed headers), so it is
structurally incapable of seeing delivered-but-not-yet-durable seqs. The defence was
built; it cannot see the case.

The design notes never adjudicated it.
`specs/notes/2026-07-05-readable-log-writer-design.md` never mentions crash or restart.
The implementation note (`2026-07-06-readable-log-implementation-design.md:219-224`)
has a "Restart" bullet covering only ring bootstrap and concludes *"Confirmed no change
needed"* — correct about what it examined, and insufficient. The hazard also
**predates the readable log**: the pre-#248 ordered sink likewise fired at append time
before fsync, so the readable log inherited it rather than creating it.
`specs/invariants.md` is silent on seq→content stability, which is itself worth fixing
(see Recommended fix).

## What to assert

**Rewritten per Q9's agreed shape (2026-08-02).** The original four clauses are kept
below each replacement where they still carry information.

- **`Always` (safety, primary) — expected to FAIL on current code.** Using the
  workload's out-of-container `seq → payload-hash` map: when an event arrives at seq N
  and N is already in the map, the hash must match. **Absence is allowed** — a
  phantom/gap seq that is never redelivered is exactly what the recommended fix
  produces, so "I never saw N again" is not a violation. A **conflicting hash at the
  same seq** is the violation. Add the **cold twin**: after a restart, a `?cursor=N`
  replay of a previously-mapped seq returns the same hash or a gap, never a different
  row.
  Under the Q1 `anytime_` crash-kill this is expected to go red, and **that failing run
  is the evidence that justifies the fix**. After seq leasing lands it becomes the
  permanent regression guard.
  (Original clause, unchanged in substance: *"a subscriber never observes two different
  events at the same seq … a long-lived `/subscribe-v2` subscriber that persists
  `seq → hash(did, collection, rkey, rev, payload)`"*. Q9 adds the
  absence-is-allowed carve-out, which the original did not have and which matters
  because without it the property would go red on the *fixed* code too.)
- **Second, cheaper `Always`:** on every post-restart reconnect, the first **novel**
  event delivered has a seq strictly greater than the workload's pre-crash maximum
  delivered seq. This is the wire form of "seqs only go forward" and it is a direct
  test of `docs/README.md:161`.
- **`Sometimes` (mandatory anti-vacuity):** a crash occurred while delivered seqs
  exceeded the durable watermark — concretely, after restart the workload observed a
  server tip at or below a seq it had already recorded. Without it a green `Always` is
  vacuous, and the oracle's deliberate upstream-cursor normalisation
  (`RowsByUpstreamCursor`) is proof that this bug class passes every existing tier
  untouched. Should be easy to hit: the durable watermark trails the tip by up to a
  full block.
- ~~`Always` (the loss form): no event that is durable in the final archive has a seq
  below the maximum seq the subscriber had already acknowledged at the time that event
  was appended.~~ **Dropped by Q9's shape.** It needed SUT-side knowledge of "the time
  that event was appended", and the two `Always` clauses above cover the same defect
  from the vantage point where it actually exists. The whole-archive-fold variant
  suggested as a cheaper equivalent is also dropped: it cannot localise a divergence to
  a restart point without the same append-time information.
- ~~`Reachable`: a retry-runner `AppendBatch` allocates a seq that was previously
  delivered to a subscriber.~~ **Demoted to optional.** Still true and still the
  sharpest single interleaving, and Q2 makes it implementable (`dst.Reachable` in the
  retry runner). But Q9 establishes the bug does not need a second producer: the
  *server* skips `(tip, lastSeq]` on reconnect regardless of who refills those seqs.
  Keep it only as colour on how the window turns into divergent content.

**The map must live outside the SUT container** — the bug exists only from the
subscriber's vantage point, so that is the only place it can be judged from. Q6
consequence 2 names this property explicitly and adds the constraint the original file
missed: the thin client driver is itself freely faultable, so **a node-kill of the
client container clears the map**. Either exclude that container from kills, or
checkpoint the map. A partition or throttle preserves it; a kill does not.

## Why the existing rig does not cover this

The oracle's restart tier compares the *final durable archive* against ground truth
(`internal/oracle/compare.go`, `groundtruth.go`), and `internal/oracle/live_tail_harness_test.go`
exercises `/subscribe`. But the oracle's ground truth is content-keyed, not seq-keyed:
`internal/oracle/groundtruth.go` "never sets `Rev`" per
`specs/notes/2026-06-20-oracle-report.md` §4.3, and the event-log tier normalizes by
**upstream relay cursor** (`RowsByUpstreamCursor`, `internal/oracle/eventlog.go`) precisely
to be restart-tolerant. Normalizing by upstream cursor is the right call for archive
correctness and it is exactly what makes this class of bug invisible: the archive can be
perfect while a *specific subscriber's* seq-keyed view has a hole.

`specs/oracle/2026-06-27-restart-chain-cutover-delivery-race.md` and
`specs/oracle/2026-07-05-retry-appends-bypass-subscribe-tail.md` are the nearest prior
art — both are delivery-visibility incidents at the same seam — which raises confidence
that this area is genuinely fragile.

## Blast radius (Q9)

- **≤ `MaxEventsPerBlock` (4096)** delivered-but-non-durable events at any instant;
  ~1.4–4 s at the design notes' 1–3k ev/s figure, expected exposure about half a block.
- **Crash-kill only.** Graceful shutdown is safe: `Writer.Close`
  (`internal/ingest/writer.go:256-277`, verified) closes the active segment — flushing
  the pending block — then runs `commitTerminalDurableBatchLocked`, so `nextSeq` does
  not roll back.
- The bundled client makes it silent rather than visible. It carries `lastSeq` across
  reconnect (`internal/client/live.go:366-374`, verified: `case c.seenAny:
  q.Set("cursor", strconv.FormatUint(c.lastSeq, 10))`, pinned by `live_test.go:368`)
  and drops `ev.Seq <= c.lastSeq` (`live.go:297`, verified). So post-restart it
  silently discards up to ~4k events — **and they are different rows than the ones it
  saw at those seqs.**

## Recommended fix — seq leasing, not durable-gated delivery (Q9)

Do **not** relitigate the design note's rejection of gating delivery on
`DurableSeq()`. That would add up to a full block-fill of latency to the live tail —
and per side finding 1 below that is *unbounded in wall-clock*, not "a few seconds" —
which is the product.

Instead, in the durable batch that already exists (`commitDurableBatchLocked`,
writer.go:873), commit `seq/next` as a **ceiling**: `committed nextSeq +
MaxEventsPerBlock`, or a second key in the same batch. Then have `Open` reconcile to
`max(durable evidence, leased ceiling)`. Re-ingested events land *above* any seq that
could have been delivered, so rebinding becomes a permanent **gap** rather than a
collision — and clients already tolerate gaps, since compaction leaves holes in
history. Cost: a few lines, ≤4096 phantom seqs per crash, a docs update. The
reconnecting subscriber then holds a *past* cursor, replays through the gap, and
at-least-once is restored with seq dedup still sound.

Optional belt-and-braces: make the v2 future-cursor case a loud 400, symmetric with
`CursorTooOldMarker`. With leasing it should be unreachable except for fabricated
cursors — which is precisely what makes it safe to make loud.

Also worth doing independently: **add a seq→content stability entry to
`specs/invariants.md`.** It is currently an intended guarantee that no document states.

## Two independent side findings, both worth filing separately (Q9)

1. **The documented 30-second block flush does not exist.** `docs/README.md:157`
   promises a flush at 4096 events *or* 30 s elapsed, whichever comes first. The timer
   was explicitly deferred in
   `specs/notes/2026-05-21-live-firehose-consumer-design.md:24` and never landed.
   Re-verified here: `grep -n 'NewTicker\|time.Tick' internal/ingest/*.go` returns
   nothing, and the only steady-state `Flush` callers are merge
   (`merge_runner.go:157`), `ForceRotate`/compaction, and `Close`. **So the exposure
   window is unbounded in wall-clock on a firehose stall**, not the few seconds the
   event count implies. Fix the timer or fix the doc.
2. **v1 consumers split two ways.** Those resuming by `time_us` (≥1e15 namespace) are
   largely immune — replayed events get a fresh `witnessed_at` and the time cursor
   translates to a seq at or before their position. But the v1 envelope also emits
   `cursor: evt.Seq` (`internal/subscribe/encoder.go:82`, verified: `Cursor: evt.Seq`),
   so a v1 client resuming from *that* field observes **seqs going backwards on the
   wire** — directly contradicting the v1-swap promise at `docs/README.md:727`
   ("ensuring that cursors only go forward").

## Fault requirements

**SUPERSEDED in framing (Q1, 2026-08-02).** The original — *"Requires node-termination
(crash-kill) faults"*, written as a tenant capability to escalate — is wrong about
availability, not about mechanism. Node termination is **workload-DIY** here, from an
`anytime_` test command.

The mechanism requirement is unchanged and absolute: **graceful shutdown never opens
the window** (see Blast radius), node hang does not help, and CPU throttle only widens
the durable-lag. What changes is that the kill is now *ours*, so it can be aimed at the
moment the read log's tip is furthest ahead of its durable watermark — i.e. immediately
before an expected block flush rather than immediately after one, the mirror of what
`durable-metadata-never-ahead-of-segment-data` wants. Both properties share the kill;
they want opposite phases of the same cycle, so the workload should alternate.

Q1's fidelity caveat cuts **less** here than elsewhere: what must be lost across the
kill is the *in-memory read log*, which no kill mechanism can preserve, rather than
unflushed page-cache bytes. So this property is robust to the "how much does
`docker kill` preserve" uncertainty in a way the fsync-window properties are not. The
mandatory `Sometimes` above still guards it.

**Clock faults are punted (Q1)** — irrelevant here. **Disk faults are descoped (Q7)** —
also irrelevant.

## Open Questions

All four original questions are now answered; retained struck-through with their
answers so the trail is readable.

- ~~Is seq→content stability across restart an **intended guarantee**?~~
  **ANSWERED (Q9): yes, and the code fails to deliver it.** `docs/README.md:161` states
  the strong form ("even on crash and restart"); `writer.go:116,183`'s recovery
  comments show the intent to prevent seq reuse; the reconcile can only see durable
  evidence, so it cannot. Property ships **expected to fail**. The fix is **seq
  leasing**, explicitly *not* the durable-gated delivery this question proposed.
- ~~Does the bundled Go client's live-tail dedup reset `lastSeq` on reconnect, or carry
  it across?~~ **ANSWERED: it carries.** `internal/client/live.go:366-374` sets
  `cursor=lastSeq` on every rebuilt subscribe URL once `seenAny`; `live.go:297` drops
  `ev.Seq <= c.lastSeq`; `live_test.go:368` pins the behaviour. The loss window does
  **not** close for the bundled client.
- ~~Does `/subscribe`'s cursor-replay handler reject a cursor above the writer's tip?~~
  **ANSWERED: no, and it is worse than "parks at tip".** `ResolveCursor` resolves
  `cursor >= NextSeq` to `ModeLive` with `Clamped=true` and no error
  (`cursor.go:165-167`), and the handler replaces the requested position with
  `deps.Tail.Tip()` (`handler.go:355-358`). The client does **not** notice the rollback
  and does **not** re-backfill; the server walks past the range itself.
- ~~Is `readLog.append`'s `panic("readable log append seq %d, want %d")`
  (readlog.go:112-114) reachable if two producers ever allocate seqs outside `w.mu`?~~
  **ANSWERED by Q15, and it is now a sibling's assertion, not this property's open
  question.** `readlog.go:113` is one of the ~6 sites Q15 scopes for instrumentation
  (it is also the #244 regression tripwire), owned by
  `shared-writer-multi-producer-seq-integrity`. The restart-reseed observation this
  question raised stays valid and is worth carrying to that file: `Open` re-seeds
  `newReadableLog(reconciled, …)` (writer.go:228) with
  `baseSeq = tipSeq = durable = reconciled`, so a stale in-flight producer holding a
  pre-crash seq trips it — which under Q9's leasing fix becomes *more* likely to be
  hit and *less* dangerous when it is, since the reseed point moves up to the leased
  ceiling.

**New, raised by the interview:**

- Which container holds the `seq → payload-hash` map, and is that container excluded
  from kills? Q6 consequence 2 says "either exclude that container from kills or
  checkpoint the map" and does not choose. Excluding it costs coverage of the thin
  client's own resilience; checkpointing costs workload complexity and introduces a
  second durability boundary that can itself lie. `(needs human input)`
- Does the fix land before or after the campaign? If seq leasing ships mid-campaign,
  this property flips from expected-FAIL to expected-PASS and its `Sometimes` must be
  re-examined — the leased ceiling makes "server tip at or below a previously recorded
  seq" *unreachable by construction*, which would silently vacate the anti-vacuity
  guard. `(needs human input)`

### Investigation Log

#### What the 2026-08-02 maintainer interview settled for this property (Q9, plus Q1/Q2/Q6)

- Examined: `open-questions.md` Q9 in full (the resolution delegated independent
  reasoning to a fable sub-agent and then re-verified its discriminating citations),
  plus Q1 (faults), Q2 (SDK), Q6 (topology). Then re-verified every load-bearing claim
  against the repo at this commit: `internal/subscribe/cursor.go:155-175`
  (`ResolveCursor`'s future-seq arm); `internal/subscribe/handler.go:348-360`
  (`startSeq = deps.Tail.Tip()` for `ModeLive`); `internal/ingest/readlog.go:184-210`
  (`ReadFrom`, including the `atTip` arm at `:205-207`);
  `internal/subscribe/encoder.go:75-90` (`Cursor: evt.Seq` on the v1 envelope);
  `internal/client/live.go:290-300` and `:360-380` (dedup and cursor carry-over);
  `internal/ingest/writer.go:254-277` (`Close`'s flush-then-terminal-commit);
  `docs/README.md:74,157,161,727`;
  `grep -n 'NewTicker|time.Tick' internal/ingest/*.go` (empty) and the non-test
  `Flush(` call sites.
- Found (the headline): this is a **real bug**, the property ships **expected to
  FAIL**, and the failing run is the deliverable. `docs/README.md:161` claims seqs
  "never go backwards or be duplicated … (even on crash and restart)" — true only for
  *durable* seqs. `writer.go:116` and `:183` show the recovery reconcile was written
  precisely to prevent seq reuse ("this floor IS a corruption safety net"), but it
  computes its floor from durable evidence only, so it structurally cannot see
  delivered-but-not-yet-durable seqs.
- Found (correction to this file's own mechanism, and it makes the bug worse): the
  park-on-future-cursor path at `readlog.go:205-207` is **not** what fires on
  reconnect — it applies only to an already-connected subscriber. A restart kills the
  socket, so the reconnect goes through `ResolveCursor`, where `cursor >= NextSeq`
  silently becomes `ModeLive` and the handler substitutes the live tip. **The server
  walks past `(tip, lastSeq]` itself.** Per `docs/README.md:74` that is a server-side
  at-least-once violation, not a client-dedup artifact. Rewrote the paragraph in place
  with the old text struck through.
- Found (fix direction, and it reverses this file's original open question): the
  recommended fix is **seq leasing** — commit `seq/next + MaxEventsPerBlock` as a
  ceiling in the existing durable batch, reconcile `Open` to
  `max(durable evidence, leased ceiling)` — **not** the durable-gated delivery the
  original open question proposed. Gating would add up to a full block-fill of latency
  to the live tail, which is the product, and per side finding 1 that fill is unbounded
  in wall-clock.
- Found (side finding 1, independently re-verified): **the documented 30-second block
  flush does not exist.** No ticker anywhere in `internal/ingest`; the timer was
  deferred in the 2026-05-21 design note and never landed. The exposure window is
  therefore unbounded in wall-clock on a firehose stall.
- Found (side finding 2): the v1 envelope emits `cursor: evt.Seq`
  (`encoder.go:82`), so v1 clients resuming from that field see seqs go backwards on
  the wire — contradicting `docs/README.md:727`'s "ensuring that cursors only go
  forward". v1 clients resuming by `time_us` are largely immune.
- Found (shape): the `Always` must allow **absence** at a previously-mapped seq and
  fail only on a **conflicting hash**. This file's original clause did not have that
  carve-out, and without it the property would go red against the *fixed* code, since
  leasing deliberately produces permanent gaps.
- Found (Q6 constraint this file had missed): the workload's map must survive a
  jetstream kill, but the thin client container that holds it is itself freely
  faultable — so it must be excluded from kills or the map must be checkpointed. Q6
  names this property specifically and leaves the choice open; recorded as a new
  question.
- Not found: any document stating seq→content stability as an invariant
  (`specs/invariants.md` is silent), and any adjudication of crash/restart in either
  readable-log design note — the implementation note's "Restart" bullet covers only
  ring bootstrap and concludes "Confirmed no change needed".
- Conclusion: the property is promoted from a novel speculative probe to a confirmed
  defect report with a named fix. All four of its original open questions are answered
  and struck through in place. The one clause that shrank (the append-time "loss form"
  `Always`) shrank because the two surviving clauses catch the same defect from the
  only vantage point where it exists.
