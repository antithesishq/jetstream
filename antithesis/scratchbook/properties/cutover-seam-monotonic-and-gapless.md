# cutover-seam-monotonic-and-gapless

## What led here

The backfill→live cutover is the single most intricate piece of claimed
correctness in the client, and it is claimed with unusual precision. From
`specs/client.md` §"Phase 3":

> connect `/subscribe-v2` once with `?cursor=max(S, lastProcessedSeq)`. … The
> `max()` matters: on a re-backfill cycle the freshly learned sealed tip can be
> *below* the cursor already delivered (live delivered from the unsealed active
> segment), and cutting at the lower value would regress the floor and re-deliver
> out of order. **Cutover is monotonic non-decreasing.**

and §"Phase 4":

> the engine re-enters the backfill loop from the last durably-processed seq …
> Cycles are bounded by `maxRebackfillStalls = 5` *non-advancing* cycles
> (engine.go:24); a resume cursor that fails to advance is a pathological loop and
> surfaces as `ErrFatal`.

The implementation carries an unusually long safety argument inline at
`internal/client/engine.go:604-688` — four distinct hazards, each with its own
comment block. Long inline safety arguments in code with **one** mutation-campaign
mutant in the whole package (`internal/client/engine.go`) is exactly the profile
Antithesis should attack.

## The exact invariant

Drive the real client with backfill enabled (`WithAfterSeq(0)`, no
`WithBackfillOnly`) against an instance running **Profile B** (Q17:
`JETSTREAM_CURSOR_LOOKBACK=45s` **with** `JETSTREAM_COMPACTION_INTERVAL≈20s`) so
too-old rejections actually happen. Record the client's full emitted stream `D`
and the reference unfiltered `/subscribe-v2` record `R` (as in
`v2-replay-covers-retained-events`).

**A tiny lookback alone is not enough, and this was previously mis-stated here.**
`Manifest.LookbackFloor` (`manifest.go:648-668`) resolves at **sealed-segment
granularity** — `sort.Search` over `MaxWitnessedAt >= now - lookback`, returning
that segment's `MinSeq` — so the floor only moves **when segments seal**. In the
harness, sealing happens via the compaction pass's force-rotate of the steady
writer (`internal/ingest/orchestrator/compact_deletes.go:56-60`, "force-rotated
at the top of every steady pass") and never by size, because the 256 MiB default
is unreachable. Reachability of every too-old clause below is therefore a
**joint** function of lookback *and* compaction interval. Do not go below ~30s
lookback or honest reconnects trip the floor and the live-tail clauses starve.
Profile A (36h shipped default) also runs, and under it the floor never advances
— so the too-old clauses are Profile-B-only and the order/gap clauses run in
both.

**Always (order):** `D`'s seqs are strictly increasing. Duplicates are permitted
by the at-least-once contract *only* as re-delivery the consumer drops — but the
bundled client dedups by seq (`internal/client/live.go:297-299`) and sequences
backfill emission in plan order (`internal/client/downloader.go:180-185`), so at
the public API a repeat or an inversion is a defect. The repo already has the
checker: `internal/oracle/invariants.go:33-53`
(`CheckStructuralInvariants` — duplicate seq, non-increasing seq, empty rev on a
commit).

**Always (per-DID order):** within each DID, `rev` never regresses as seq
increases — `internal/oracle/invariants.go:56+` (`checkPerDIDRevMonotonic`).
Caveat baked into that function's own doc: this holds only for a *non-replayed*
stream. A re-backfill cycle **is** a replay, so under too-old churn the workload
must use `CheckStructuralInvariants` and fall back to final-state convergence for
correctness — the same split the oracle makes for crash-recovery streams.

**Always (no gap):** every event in `R` at a seq inside `D`'s covered window
whose kind is `delete / account / identity / sync` appears in `D`. (Same
immortal-kinds argument as `v2-replay-covers-retained-events`; create/update are
excluded because compaction and the hot/cold tier split legitimately differ.)

**AlwaysOrUnreachable (monotonic cutover):** each successive cutover cursor in one
run is `>=` the previous one. Only observable SUT-side at `engine.go:618`.

**Unreachable:** `ErrFatal` from `maxRebackfillStalls` — "re-backfill made no
progress after 5 cursor-too-old cycles" (`engine.go:680-683`). See the clock-jitter
hazard below; this may well be *reachable*, and if so that is the finding.

**Sometimes**, all needed to keep the above non-vacuous:
- `Sometimes("a too-old 400 triggered a re-backfill cycle")`
- `Sometimes("cutover took the max() branch: freshly-learned sealedTip below the already-processed cursor")` — `engine.go:618`
- `Sometimes("the re-backfill seam flushed buffered live rows before the next sweep")` — `engine.go:636`
- `Sometimes("planBackfill returned a truncated page (plannedThroughSeq < sealedTipSeq)")` — needs `--plan-max-entries` set low

## Where it can break, in code

Each of these is a distinct hazard with its own inline argument, i.e. each is a
place someone already had to think hard:

1. **`engine.go:618` — `cutover := max(sealedTip, cursor)`.** Cutting at the lower
   `sealedTip` seeds the live consumer's `dedupFloor` below rows already
   delivered, re-delivering `(sealedTip, cursor]` out of order; and if that tail
   then delivers nothing and returns too-old, `resume = LastSeq()` falls back to
   the seeded floor, regressing both `cursor` and the matcher floor below the
   prior resume. Removing `max()` is a one-token mutation with a compounding
   effect.
2. **`engine.go:636` — `if !b.flush() { break }` before the next sweep.** On the
   production fast path (`bf.Transform` set) live cutover rows go through the
   serial batcher while re-backfill archive rows bypass it via `bf.Emit`. Without
   this flush, buffered older live rows are overtaken by newer archive rows —
   delivery order inverts at the seam. The batcher only auto-flushes at
   `BatchSize` (default 64) or on the 20ms `MaxBatchDelay` tick
   (`engine.go:30`, `:355-384`), so a partially-filled batch at the moment of a
   too-old rejection is the trigger. Small `WithBatchSize` + rare events widens it.
3. **`engine.go:675` — `e.matcher.setAfterSeq(resume)`.** The one plan unit that
   *straddles* `resume` is admitted whole by the planner's one-sided contract
   (`internal/manifest/plan.go:243-254`: a segment/block whose range straddles
   `afterSeq` is included). Without the floor bump those already-delivered rows are
   re-emitted after newer live seqs. The comment is explicit that this is "not a
   correctness fix; it is a bounded cleanup … and keeps the cutover seam in per-DID
   seq order" — so a regression here shows up as an *order* violation, not a loss.
4. **`engine.go:233-252` — per-run reset of `matcher` and `rebackfillStalls`.**
   Both are long-lived engine state; a second `Events()` iteration on the same
   `Client` without the reset inherits the prior run's elevated seq floor and
   "would silently drop every row in `(cfg.Request.AfterSeq, priorResume]`". A
   workload that calls `Events()` twice on one client exercises this; nothing else
   does.
5. **`engine.go:518-520` — the server-stall guard.** `plannedThroughSeq <=` the
   `afterSeq` just sent while `sealedTip` stays higher is fatal rather than an
   infinite re-request. `planFromOutput` (`internal/client/planner.go:163-192`)
   validates negatives and `plannedThroughSeq > sealedTipSeq` but not stalls. A
   partitioned/slow server that returns a stale plan can hit this.
6. **`internal/client/live.go:373-377` — the reconnect cursor.** `seenAny`
   disambiguates "from-tip, nothing yet" (omit the cursor) from a real resume. If
   `seenAny` were set without a delivery, a reconnect would send `cursor=0` and
   replay everything; if it were never set, a reconnect would re-anchor at the tip
   and gap. The cutover path always sends an explicit cursor, so this matters most
   for the pure-live variant.
7. **`internal/client/live.go:217-219` vs `engine.go:322-330`.** On the
   **pure-live** path a too-old cursor is immediately fatal (no archive loop to
   re-enter) and is surfaced via `b.emitError(fatal(runErr))`. So the *same server
   response* is recoverable for a backfilling client and terminal for a live-only
   one — both variants must be in the workload, and only one may assert
   `Unreachable(ErrFatal)`.

## The floor-jump hazard (highest-value Antithesis interaction)

`internal/manifest/manifest.go:648-668` (`LookbackFloor`) computes
`floorTimeUS := time.Now().UnixMicro() - lookback.Microseconds()` (`:657`) and
returns the `MinSeq` of the first sealed segment whose
`MaxWitnessedAt >= floorTimeUS`. The dangerous shape is the **all-segments-older
clamp** at `:661-666`: when every segment falls out of the window, the floor
jumps in one step to the freshest segment's `MinSeq`, so **every** connected v2
client's next reconnect is refused as too-old, simultaneously. Each then
re-backfills. If the fresh sweep re-learns a `sealedTip` at or below the cursor
it already processed, `resume <= cursor` and the stall counter increments
(`engine.go:677-687`). Five such cycles and a *healthy* client stream dies with
`ErrFatal`.

That is a concrete path from "the floor moved" to "every consumer's stream
terminates," and it is exactly what Antithesis exists to find.

### Primary vector: an `anytime_` restart at a smaller `--cursor-lookback` (Q1)

**Clock faults are punted for this campaign (Q1), so the clock path is out.**
What was previously written here as a fallback approximation is now this
property's **stated mechanism**: a custom `anytime_` fault restarts jetstream
with a much smaller `--cursor-lookback`, which moves the lookback floor
*without* moving the clock and reaches the same all-segments-older clamp that
refuses every connected v2 client at once. Different mechanism, same observable,
and it composes with the fault set that *is* enabled.

Two supporting notes:

- Under **Profile B** the floor also advances on ordinary traffic every
  compaction pass (~20s), so single-client too-old rejections and the
  re-backfill cycle are reachable with **no fault at all**. The `anytime_`
  restart is what produces the *simultaneous, fleet-wide* refusal — the
  fan-out to `maxRebackfillStalls` — which ordinary floor drift does not.
- Node termination is likewise DIY from an `anytime_` command rather than a
  platform fault (Q1), so the restart and the kill share one mechanism.

### ~~Superseded: the clock-jitter framing~~

Kept for the record, and reactivatable if clock faults are ever enabled. Under
clock jitter the forward jump above happens without a restart, and a **backward**
jump is the mirror: the floor regresses, so a cursor previously rejected becomes
acceptable. Benign for safety, but it means the "floor only advances" premise in
`internal/client/live.go:409-411` ("the cursor will not become valid by
retrying") is false under clock jitter — the client's *terminal* classification
of a too-old error is then wrong-but-harmless (it re-backfills instead of
retrying). With clock faults punted, that premise holds for the campaign, since
the restart vector only ever moves the floor **up**.

**Sequencing note (Q10).** Q10 recommends an extra fix at the same site:
computing the floor against the data clock,
`min(time.Now().UnixMicro(), newestSegment.MaxWitnessedAt) - lookback`, so a
forward clock excursion can never evict every connected client at once. That fix
would **neutralise the clock path this property probes** while leaving the
`anytime_` lookback-restart vector intact. Sequence the two together: if the fix
lands, the clock framing above is permanently retired rather than merely
dormant.

## Other timing windows

- To make too-old reachable at all, set `JETSTREAM_CURSOR_LOOKBACK` to seconds
  (default `36h`, `cmd/jetstream/main.go:289-294`) **and** make sure segments
  actually seal — `LookbackFloor` returns `(0, 0)` when `len(m.segments) == 0`
  (`:654-656`), so a run that never seals has no floor and no rejections. Q17
  makes the second half concrete: in the harness, seals come **only** from the
  compaction force-rotate, so `JETSTREAM_COMPACTION_INTERVAL≈20s` is not a
  nice-to-have but the other half of the reachability condition.
- **Never point the client driver at a `lookback=0` server.** Q17 records that
  `lookback=0` is a documented operator opt-out (the server ignores the cursor
  and serves live tip — `cmd/jetstream/main.go:291`,
  `internal/subscribe/doc.go:132-134`), and that on v2 it **silently defeats the
  thick client's backfill-handoff gap detection**: the engine's `(S, tip]` gap
  check depends on receiving the 400, so at `lookback=0` the handoff connect at
  `cursor=S` is served from tip and the gap is undetectable. Nothing guards the
  combination. That would make this property's no-gap clause fail for a reason
  that is not the property's subject.
- Congestion/partition between the client and jetstream *during* the sweep is what
  makes `sealedTip` advance while the client is still paging, which is what makes
  the `max()` branch reachable naturally rather than only under a tiny lookback.
- Node throttling on the jetstream container slows sealing, which *lowers* the
  sealed tip relative to what the live tail has delivered — again the `max()`
  branch.
- `--plan-max-entries` low forces multi-page pagination, which exercises the
  pinned-`beforeSeq` logic (`engine.go:476-480`) and the truncation cursor
  (`internal/manifest/plan.go:217-238`).

## Where it runs (topology)

Per Q6: the **thin client-driver** container. This is a serve-path/cursor
property, it checks only server-advertised state (the client's own emitted
stream against a reference `/subscribe-v2` subscriber and the 400 bodies), and
it needs the client↔jetstream link to be its own fault domain. There is no
`/_oracle` control plane — sim and oracle workload are merged into one process
holding the world by Go pointer, and this property never touches the world.

## Instrumentation notes

**Client-side SDK instrumentation is approved and free (Q2).** The SDK lands
behind a paradedb-style `internal/dst` build-tag wrapper, and separately:
`go list -deps ./cmd/jetstream` shows the production binary does **not** depend
on `internal/client`, so assertions inside `internal/client/engine.go` never
enter the SUT image at all. The three branch-`Sometimes` clauses below are
therefore day-1, not a deferred ask.

The order/gap clauses are workload-only and can reuse
`internal/oracle/invariants.go` verbatim. The three `Sometimes` clauses about
*which branch the engine took* are invisible from outside the client and need
SDK calls inside `internal/client/engine.go` — this is the clearest case in my
cluster where client-side instrumentation beats a workload check.
`Engine.Stats()` (`engine.go:136-162`: `Pages`, `SealedTip`, `PlannedThrough`,
`ResidualGap`, `RebackfillCycles`) is a ready-made, already-public observation
surface a workload can poll — `RebackfillCycles > 0` is a cheap proxy for the
first `Sometimes` with zero code changes.

## Open Questions

- ~~Are clock faults enabled on this tenant?~~ **Answered by Q1: no — clock
  faults are punted.** The approximation is promoted to the property's primary
  mechanism: a custom `anytime_` fault restarting jetstream with a much smaller
  `--cursor-lookback`, which jumps the floor without moving the clock. Node
  termination is likewise DIY from an `anytime_` command rather than a platform
  fault. See "The floor-jump hazard" above.
- **New (from Q1 + Q17).** The `anytime_` lookback-restart is a
  *workload-implemented* fault, not a platform one, and that changes the vacuity
  story: a platform fault absent from the tenant reports PASS silently, whereas a
  workload-implemented restart that never fires is detectable by the workload
  itself. Add an explicit assertion (or at minimum a `Sometimes`) that the
  restart actually happened and that a v2 client observed a too-old 400 within
  the window after it — otherwise `Unreachable(ErrFatal)` and the
  `Sometimes("a too-old 400 triggered a re-backfill cycle")` clause can both go
  green on a run where the vector never fired.
- Does `Client.Events()` get called more than once per client anywhere in a
  realistic workload? Hazard 4 (per-run state reset) is only reachable on a
  sequential re-iteration. If the workload never does that, the reset logic is
  dead code under test and the `Always` clause covering it is vacuous — worth one
  workload variant that deliberately breaks out of the iterator and re-enters.
- Is `resume <= cursor` genuinely "pathological," or is it the *normal* outcome
  when the too-old rejection happens on the very first connect (the live consumer
  delivered nothing, so `LastSeq()` returns the seeded `dedupFloor == cutover`,
  and `cutover >= cursor` means `resume == cursor` exactly)? If normal, the stall
  counter reaches 5 after five *legitimate* fast cycles and `ErrFatal` is
  reachable without any clock fault at all. Tracing `tailLiveFromCutover`'s return
  (`engine.go:733`: `return consumer.LastSeq(), ...`) against
  `newLiveConsumer`'s `lastSeq: cfg.dedupFloor` (`live.go:179`) suggests exactly
  this, but whether a real sweep can produce `sealedTip == cursor` on five
  consecutive cycles needs a run to settle.
  `(partial: LastSeq() confirmed to fall back to the seeded dedupFloor when nothing is delivered; whether five consecutive non-advancing sweeps are reachable in practice is unresolved)`

### Investigation Log

#### Is the lookback floor clock-derived, and can it regress?

- Examined: `internal/manifest/manifest.go:648-668` (`LookbackFloor`),
  `internal/subscribe/cursor.go:184-198` and `:229-235` (both call sites),
  `internal/client/live.go:408-415` (the client's "the floor only advances"
  premise), `cmd/jetstream/main.go:289-294`.
- Found: `floorTimeUS := time.Now().UnixMicro() - lookback.Microseconds()`, then
  `sort.Search` over `m.segments` by `MaxWitnessedAt`. Returns `(0,0)` with no
  sealed segments. Returns the freshest segment's `MinSeq` when every segment is
  older than the floor.
- Found: `m.segments` only ever grows (see the retention investigation in
  `backfill-loss-is-never-silent.md`), so under a monotone clock the returned
  floor is non-decreasing. Under a backward clock jump it regresses.
- Not found: any monotonic latch or cached floor that would prevent regression,
  and no use of a monotonic clock source here.
- Conclusion: confirmed clock-sensitive in both directions. The forward-jump
  fan-out to `maxRebackfillStalls` is the hazard; the backward jump only
  falsifies a client-side comment. Recorded above; the remaining open question
  was fault availability, not mechanism — **now answered by Q1**.

#### What the 2026-08-02 maintainer interview settled here (Q1, Q17, Q6, Q2, Q10)

- Examined: `open-questions.md` Q1 (fault set), Q17 (lookback profiles), Q6
  (topology), Q2 (SDK), Q10 (`LookbackFloor` data-clock fix); re-verified
  `internal/manifest/manifest.go:648-668`,
  `internal/ingest/orchestrator/compact_deletes.go:56-60`,
  `cmd/jetstream/main.go:290-291`, `internal/subscribe/doc.go:132-134`.
- Found (Q1): the default fault set is enabled, node termination is DIY from an
  `anytime_` command, and **clock faults are punted**. This property therefore
  loses its headline clock path. The documented approximation — an `anytime_`
  fault restarting jetstream at a smaller `--cursor-lookback` — is **promoted
  from fallback to the stated mechanism**, because it reaches the same
  all-segments-older clamp at `manifest.go:661-666` that refuses every connected
  v2 client at once.
- Found (Q17): "set a tiny lookback" was insufficient as written. `LookbackFloor`
  resolves at sealed-segment granularity and harness segments seal only via the
  compaction force-rotate at `compact_deletes.go:56-60` (256 MiB is unreachable),
  so reachability is joint on lookback **and** compaction interval. Profile B =
  45s + ~20s; Profile A = 36h shipped default, under which the too-old clauses
  are inert and only the order/gap clauses run. Also: `lookback=0` is an operator
  opt-out that would break this property for an unrelated reason — never point
  the driver at such a server.
- Found (Q10): the recommended `min(now, newestSegment.MaxWitnessedAt) -
  lookback` fix at the same site would neutralise the (already-punted) clock
  path while leaving the restart vector intact. Recorded as a sequencing note.
- Found (Q2, Q6): SDK approved behind `internal/dst`; `internal/client` is absent
  from `go list -deps ./cmd/jetstream`, so the three engine-branch `Sometimes`
  clauses are free. The property runs in the thin client driver; no `/_oracle`.
- Not found: any surviving reason to keep clock-fault availability as an open
  question, and no monotonic latch on `LookbackFloor` (unchanged from the prior
  entry).
- Conclusion: the clock-jitter section is retitled and demoted to a
  reactivatable, explicitly-superseded subsection; the `anytime_` restart is now
  the primary vector; the invariant's config premise is corrected to the
  two-profile joint condition; one new open question added about asserting the
  workload-implemented fault actually fired.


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

> **CORRECTION (fable sanity check, 2026-08-02): the `Unreachable` on
> `maxRebackfillStalls` / `ErrFatal` retained above was REVERSED at evaluation and must
> not ship as written.** It targets a state reachable **by design** — this file's own
> open question concedes the mechanism (`LastSeq()` falls back to the seeded `dedupFloor`,
> so `resume == cursor` exactly when a too-old rejection lands on first connect, which
> under Profile B happens with **no fault at all**). Asserting `Unreachable` there is a
> guaranteed false positive. The agreed shape is
> `Sometimes("re-backfill exhausted maxRebackfillStalls and surfaced ErrFatal")` plus an
> `Always` that a stream which exhausted the budget did so only after the resume cursor
> genuinely failed to advance across all five cycles. This also keeps the
> expected-to-fail set at exactly four.


> **Open risk carried from the fable sanity check (2026-08-02): the reference subscriber
> `R` can starve under Profile B.** `R` is used differentially by this property. A lagging
> `R` is >100k behind by construction, so its own reconnect at `lastSeq` can receive the
> v2 too-old 400 and be unable to stitch — the same hazard
> `shed-subscriber-resumes-without-loss` handles for itself, and which no file yet
> addresses for `R`. Either give `R` a re-anchor strategy (accept the 400, re-backfill,
> and resume the map at the new floor) or run the differential clauses under **Profile A**
> only. Unresolved.

> **Stage-3 implementation addendum (2026-08-08).** Landed: the cutover mode in
> `parallel_driver_backfill` (1-in-4 draw, 120s budget, `WithAfterSeq(0)`, never
> BackfillOnly; BackfillOnly bias in the plain draw cut to 1-in-4) with streaming
> per-batch order/rev checks — bounded state, never the accumulated slice; the
> checks restate `CheckStructuralInvariants` semantics stream-wise without
> importing the slice-based oracle API; dst probes inside `internal/client` at
> the `max()` cutover site (`AlwaysOrUnreachable` monotonicity + `Sometimes`
> resume branch), at the seam flush (`Sometimes`, backed by a new
> `batcher.pending()` accessor), and at the stall site (report-only
> `Sometimes("a stream exhausted the re-backfill stall budget with ErrFatal")`,
> honoring the reversed-`Unreachable` correction). **Partial correction
> compliance, recorded deliberately:** the correction's companion `Always` — a
> stream that exhausted the budget did so only after the resume cursor genuinely
> failed to advance across all five cycles — was dropped as near-tautological:
> the engine resets `rebackfillStalls` on every advancing cycle (engine.go), so
> exhaustion already implies five consecutive non-advancing cycles by
> construction, and the `Sometimes` details carry (resume, cycles) for triage.
> **Deferred, both by coordinator decision:** (1) the differential
> reference-subscriber `R` clauses (the no-gap set-inclusion against a reference
> stream) — the R-starvation false-positive risk under Profile B recorded above
> is still unresolved; (2) the `anytime_` lookback-restart fault vector — real
> harness work outside the stage scope, so the fleet-wide simultaneous-refusal
> fan-out is not yet driven and the stall-budget `Sometimes` relies on ordinary
> Profile B floor churn (which, under a monotone floor, structurally cannot arm
> the exhaustion condition outside the ms-wide rejection-to-plan window or a Q9
> regression — expect it unfired on fault-free timelines).
