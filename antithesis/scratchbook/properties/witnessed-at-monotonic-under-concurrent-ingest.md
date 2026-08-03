# witnessed-at-monotonic-under-concurrent-ingest

> **RENAMED 2026-08-02. Old slug: `witnessed-at-monotonic-under-clock-jitter`**
> (old filename `witnessed-at-monotonic-under-clock-jitter.md`). The catalog,
> `property-relationships.md`, and any cross-references still using the old slug need
> updating. Renamed because Q10 established the defect is **not about clocks at all**.

> **STATUS AFTER THE 2026-08-02 INTERVIEW (Q10): live bug, and a CONCURRENCY bug, not a
> clock bug. Ships expected to FAIL. Needs ZERO faults.**
>
> - The invariant is **violated today, in normal operation, with a perfect clock** —
>   during backfill, by construction. Three legs, all verified in code below.
> - **Recategorise out of category 8 (clock sensitivity) into the concurrency cluster.**
>   Category 8 had exactly one property; with this move it is empty.
> - The property is therefore **unaffected by Q1's clock-fault punt**. Q1's own bullet
>   said the wire clause was "out of scope for now" and the surviving half was a
>   manifest ratchet; Q10 supersedes that — the surviving half is an **append-time
>   assertion that fires on day one of any run that performs a backfill**.
> - Fix is a **one-line ratchet at the append choke point**, not a hard load-time
>   refusal (which would refuse to start on segments current code routinely produces).
>
> The original clock-oriented analysis is retained below because three of its four
> consumer arguments are still exactly right — the ordering assumption in the three
> `sort.Search` sites, the silent-fallback posture, and the missing manifest validation
> are all real, and they are what make the *concurrency* violation dangerous. What is
> wrong is the causal story: the file assumed only a clock excursion could produce
> disorder. Superseding annotations are inline.

## What led here

`specs/invariants.md` states, as one of the seven rules "jetstream must never break":

> **Segment files sort in creation order, and that order is time order.** Segments are named
> with a zero-padded base-36 counter, so a lexicographic sort of filenames is creation order,
> and **every event in `seg_N` was witnessed before every event in `seg_N+1`**.

and `docs/README.md` §8 states the timestamp contract:

> `witnessed_at` — when *this* jetstream first saw the event. We assign it at ingestion time
> and never change it. It's what our range scans and the `?cursor=<timestamp>` lookback are
> built on, **so it has to stay honest and monotonic with the sequence number**.

That is a claimed guarantee about a value read straight from the wall clock, with no
monotonicity enforcement anywhere in the append path.

## The mechanism

`witnessed_at` is stamped once per firehose batch from `time.Now()`:

- `internal/ingest/live/consumer.go:576-577` — `witnessed := c.cfg.now();
  witnessedAt := witnessed.UnixMicro()`, then handed to `ConvertEvent`.
- `internal/ingest/live/events.go:164,238,309,323,344,377` — copied verbatim into every
  `segment.Event.WitnessedAt`. The package doc (`events.go:8`) confirms all rows of one
  event share the batch timestamp on purpose.
- `internal/ingest/backfill/handler.go:112-157` — the backfill path does the same per repo.
- `internal/ingest/writer.go:407-431` `appendLocked` assigns `Seq = w.nextSeq` and appends;
  it never compares `candidate.WitnessedAt` against the previous event's.

Seq is monotonic by construction. ~~`WitnessedAt` is monotonic only if the clock is. A
backward clock jump therefore produces `WitnessedAt` regression across increasing `Seq`,
and if the jump straddles a segment rotation, across segment indices too — directly
contradicting the invariant quoted above.~~

**SUPERSEDED (Q10, 2026-08-02): the clock is not the only way, and it is not the way
that matters.** `WitnessedAt` is monotonic only if the *stamps arrive at the writer in
stamp order*. They do not. A backward clock jump is a real but hypothetical route; the
**actual, unconditional route runs every time the system backfills.**

## The real mechanism: 100 workers, one frozen stamp each (Q10)

Three legs, each re-verified in code at this commit:

1. **One stamp per repo, frozen before the walk.**
   `internal/ingest/backfill/handler.go:111` (verified in place):
   ```go
   now := h.now().UTC()
   witnessedAt := now.UnixMicro()
   ```
   taken **once per repo**, before the MST walk, and held for every event in it.
2. **atmos calls the handler from a worker pool, and says so.**
   `atmos/backfill/handler.go:5-12` (verified in the module source): *"Handler receives
   each fully-downloaded repo. Implementations must be safe for concurrent use: the
   engine calls HandleRepo from its worker pool."*
3. **The pool is 100 wide.** `DefaultBackfillWorkers = 100`
   (`internal/jetstreamd/options.go:23`, verified). Note for anyone re-deriving this:
   the *retry* pool is 16 (`retry.go:29`) — a different pool, and the smaller number is
   easy to grab by mistake. Batches flush mid-walk every 1024 records
   (`handler.go:182`) into the **shared** writer, which assigns seqs in arrival order.

So during backfill, 100 workers each hold a frozen per-repo stamp and interleave
batches into one seq stream. **`witnessed_at` inversions in seq order are the expected
steady state**, with skew up to a whole repo's processing time.

The storage layer is written to tolerate exactly this. `segment/writer.go:715-737`
(verified) computes block bounds as a **running min/max**:

```go
if ev.WitnessedAt < p.pendingBounds.minWitnessedAt { p.pendingBounds.minWitnessedAt = ev.WitnessedAt }
if ev.WitnessedAt > p.pendingBounds.maxWitnessedAt { p.pendingBounds.maxWitnessedAt = ev.WitnessedAt }
```

rather than asserting order. That is how code looks when its author did not assume
monotonic input.

**Verdict (Q10): `specs/invariants.md:19` is an environmental assumption wearing
invariant language, and it is partly false as written.** Overclaiming there is worse
than a missing check, because that file is what agents are told to trust before
touching ingest, storage, or serve.

## Three consumers that assume monotonicity

1. **`?cursor=<time_us>` replay resolution.**
   `internal/subscribe/cursor.go:290-301` binary-searches the block index:
   ```go
   blockI := sort.Search(len(blocks), func(i int) bool {
       return blocks[i].MaxWitnessedAt >= timeUS
   })
   ```
   `sort.Search` requires a sorted predicate. With a regression the search returns the wrong
   block and the subscriber starts at the wrong seq — silently skipping or re-reading a
   range. The `blockI == len(blocks)` arm has a comment that names this exact situation:
   "reachable only on internally-inconsistent metadata. Fall back to the candidate's MinSeq"
   — i.e. it degrades silently rather than failing loud, which is the opposite of the
   crash-loud-on-internal-inconsistency posture in `specs/invariants.md`.
   Same assumption in `Manifest.SegmentForTimeUS` (segment-level search) at
   `internal/manifest/manifest.go`.

2. **The lookback floor.** `internal/manifest/manifest.go:648-668` `LookbackFloor`:
   ```go
   floorTimeUS := time.Now().UnixMicro() - lookback.Microseconds()
   i := sort.Search(len(m.segments), func(i int) bool {
       return m.segments[i].MaxWitnessedAt >= floorTimeUS
   })
   ```
   Two failure modes here, and this one does not even need stored data to be corrupt — a
   *live* forward clock jump is enough. A forward jump larger than `--cursor-lookback`
   (default **36h**, `cmd/jetstream/main.go:290-293`) pushes `floorTimeUS` past every
   segment's `MaxWitnessedAt`, taking the `i == len(m.segments)` branch and clamping the
   floor to the *newest* segment's `MinSeq`. Consequences split by endpoint
   (`internal/subscribe/cursor.go:181-198`, policy documented in `docs/README.md` §5.1):
   - `/subscribe` (v1): the cursor is **silently clamped up** — the client skips the entire
     retained history it asked for, with only a `"clamped"` metric label as evidence.
   - `/subscribe-v2`: `ErrCursorTooOld` → pre-upgrade **HTTP 400**, and per the wire contract
     at `cursor.go:105-122` the Go client maps the `"cursor too old"` substring to a
     *terminal re-backfill signal*. So one forward clock jump makes every resuming v2 client
     re-download the whole archive.

3. **Manifest validation is seq-only.** `internal/manifest/manifest.go:750`
   `validateSegmentSeqMonotonicity(next)` refuses an out-of-order **seq** envelope ("corrupt
   internal state; refuse it loudly rather than serve a manifest the planner would silently
   mis-paginate"). There is no equivalent `validateSegmentWitnessedAtMonotonicity`, even
   though the timestamp searches above depend on it just as much as the planner depends on
   seq order.

## Fourth consumer, on the way out to clients

`indexed_at` defaults to `witnessed_at` (`docs/README.md` §8) and `indexed_at` is what
clients receive as `time_us`. A regression is therefore visible on the wire: `time_us`
decreasing while `seq` increases, in a stream whose per-DID ordering is a load-bearing
invariant. That makes the property **fully workload-checkable from `/subscribe-v2` alone** —
read frames, assert `time_us` non-decreasing as `seq` increases. No SUT instrumentation
needed.

**Verified and sharpened (2026-08-02).** `segment/event.go:99-104`:
`DisplayTimeUS()` returns `IndexedAt` when non-zero and **`WitnessedAt` otherwise** —
and absent a timestamp import every `IndexedAt` column is 0, so on a default run
`time_us == witnessed_at` for every event.

**This matters more than Q1 assumed.** Q1's bullet declared the wire clause "out of
scope for now" on the reasoning that it needed clock faults. Under Q10's mechanism it
needs **none**: a cold replay from `?cursor=0` over an archive that contains merged
bootstrap segments walks rows in seq order, and those rows carry 100 workers' worth of
interleaved frozen stamps. So the wire clause should be **reinstated as a zero-fault,
zero-instrumentation check** and is the cheapest possible corroboration of the
SUT-side assertion — a second, independent vantage point on the same defect.
`(partial: confirm the merge preserves per-row `WitnessedAt` verbatim rather than
restamping — `merge_runner.go` copies rows, but this has not been read end to end. If
merge restamps, the wire clause only sees steady-state inversions, which are rarer.)`

## What goes wrong if violated

Silent, permanent, and baked into immutable files. Sealed segments never change
(`specs/invariants.md`), so a clock excursion during ingest writes a non-monotonic
`witnessed_at` envelope into the archive forever, and every future timestamp-cursor
resolution against that region is wrong. The symptom at the client is skipped or duplicated
event ranges on a timestamp resume — indistinguishable from a real replay hole, and the class
of bug the whole oracle exists to catch.

The `LookbackFloor` arm is worse in one respect and better in another: it needs no durable
corruption (it recovers when the clock does), but it hits *every* client at once and its v2
form triggers full re-backfills.

## Fault requirements and timing window

**This property needs ZERO faults (Q10).** It fires on day one of any run that performs
a backfill, with a perfect clock and no fault injection at all. That makes it one of the
cheapest properties in the catalog and completely independent of Q1's clock punt.

~~The stored-data arm needs the clock excursion to land *between* two appends … The
`LookbackFloor` arm needs only a forward jump > 36h … Clock faults **affect all
containers equally** …~~ **SUPERSEDED — clock faults are punted (Q1) and unnecessary
(Q10).** The reasoning is retained only for whoever reactivates a clock arm later.

What the property *does* need is configuration, not faults:

- **A backfill with more than one repo in flight**, i.e. the default
  `DefaultBackfillWorkers = 100` (or anything > 1). A single-worker run would not
  produce the interleaving. Nothing in the harness plan reduces it, but pin it
  explicitly so a future config change cannot silently vacate the property.
- **The run must pass through bootstrap**, not start from a pre-populated steady-state
  data dir — same precondition
  `readiness-gate-consistent-across-phase-regression` records.
- Optional widening: CPU throttle (default fault set, available per Q1) lengthens each
  repo's processing time, which is exactly the skew bound, so it makes inversions
  larger rather than merely more frequent.

## Property shape — two phases, honestly different (Q10)

- **Pre-fix (now): `Always(ev.WitnessedAt >= lastWitnessedAt)` at the top of
  `appendLocked`** (`internal/ingest/writer.go:407`, verified), beside the seq
  assignment at `:415`. **Expected to FAIL** under any run with backfill workers > 1,
  no fault injection required. That failing run is the cheapest possible proof that
  the `specs/invariants.md:19` claim is currently false — the same treatment as Q9.
- **Post-fix: the append assertion becomes tautological** (it would assert the line
  above it) and moves to seal time:
  `Always(sealed.MinWitnessedAt >= prevSealed.MaxWitnessedAt)`. Both fields exist in
  the header today (`segment/header.go:23-24`, verified). With clock faults punted this
  will never be *driven* by the campaign, and it is **still worth keeping**, because
  its threat model is not clocks but **new stamp sites** — four already exist and the
  backfill path drifted out from under the documented invariant without anyone
  noticing. Keep exactly that one; a suite of never-triggered clock properties would be
  dead weight.
- **Wire corroboration (reinstated):** `time_us` non-decreasing as `seq` increases on a
  cold `?cursor=0` replay. Zero faults, zero SUT instrumentation. See "Fourth consumer"
  above.

## The fix, and where it does *not* go (Q10)

**Primary — one comparison at the choke point every event already passes through.** In
`appendLocked` (`writer.go:407`), beside the seq assignment, set
`candidate.WitnessedAt = max(candidate.WitnessedAt, w.lastWitnessedAt)`, seeded on
writer open from the previous segment's `MaxWitnessedAt` header field and the recovered
active-segment tail. This prevents bad envelopes ever reaching immutable files,
**repairs the backfill-concurrency violation for free**, is structurally parallel to seq
assignment, and absorbs clock steps in the same line.

**Do not ratchet at the four scattered stamp sites** (live consumer, backfill handler,
merge runner, sync tombstone) — that is how the invariant drifted in the first place.

- **A hard load/refresh refusal mirroring `validateSegmentSeqMonotonicity` would be
  actively wrong.** It would refuse to start on backfill-era segments that current code
  routinely produces. Viable only as **warn + metric**, to detect segments written by
  pre-ratchet builds.
- **A `cursor.go` fallback is a no-op for the real hazard.** `cursor.go:295-301`'s
  fallback is genuinely unreachable-unless-corrupt; the dangerous case is well-formed
  *mis-ordered* metadata that `sort.Search` navigates confidently, returning a
  wrong-but-plausible block and silently skipping or over-replaying. No fallback can
  see that.
- **An extra fix outside the original option list: `LookbackFloor` needs a data
  clock.** `internal/manifest/manifest.go:649-668` (verified) compares segment data
  against raw `time.Now().UnixMicro()`, and the append-time ratchet does nothing for
  *forward* jumps. Compute it against the data clock instead —
  `min(time.Now().UnixMicro(), newestSegment.MaxWitnessedAt) - lookback` — so a forward
  excursion can never evict every connected client at once. Two lines at the exact
  blast-radius site. **Sequencing note:** this would also neutralise the clock path
  `cutover-seam-monotonic-and-gapless` probes, so the two must be sequenced together.
- **Docs:** correct `specs/invariants.md:19` and `docs/README.md` §8 to state what is
  actually guaranteed and by what mechanism, and add the `specs/gotchas.md` clock entry
  it currently lacks (residue: stamps may run ≤Δ ahead of the wall after a backward
  step; pre-ratchet segments may contain per-event disorder).

## Open questions

- ~~**Is a monotonic `witnessed_at` an invariant jetstream promises to enforce, or one
  it assumes the environment provides?**~~
  **ANSWERED (Q10): an environmental assumption wearing invariant language — and
  partly false as written.** The property is a real defect report; the fix is the
  `appendLocked` ratchet described above, in code, not in deployment docs. This file's
  original guess ("if the team intends to enforce it, the fix is a ratchet in
  `appendLocked`") was right about the location and wrong about the cause.
- ~~**Should `witnessed_at` use the monotonic clock?** … The two halves of the
  documented contract are in tension under a backward jump and the docs do not say
  which wins.~~
  **ANSWERED (Q10): monotonic wins, and Go's monotonic clock does not help.**
  Every load-bearing consumer uses `witnessed_at` as an *ordering key* — the three
  `sort.Search` sites — and none as authoritative wall time (display prefers
  `indexed_at`; network-creation time lives in `Rev`). Choosing monotonic costs a
  bounded, self-healing error: after a backward step of Δ, stamps run up to Δ ahead of
  the wall until it catches up. Choosing honesty bakes permanent disorder into
  immutable sealed files. Go's monotonic reading is no help because `UnixMicro()` reads
  the wall component and the monotonic reading dies at restart — which is exactly when
  backward steps land (clock corrected while the daemon was down; snapshot restore).
  Rewrite §8: monotonic is the guarantee; "honest" means "approximates wall time of
  first observation, within clock-step error."
- ~~**Does `?cursor=<time_us>`'s future-cursor check make a backward jump lose clients
  outright?**~~ **Out of scope for the campaign (Q1: clock faults punted)**, and the
  underlying concern is re-homed: with no clock faults, the future-cursor arm is
  unreachable. The *analogous* seq-cursor future-cursor path is very much live and is
  owned by `subscriber-seq-content-stable-across-restart` (Q9), where
  `cursor.go:165-167` silently resolves a future seq cursor to `ModeLive`. Keep the
  clock variant recorded as reactivatable; do not split it out.
- **Do the segment header bounds get validated anywhere on read?** `segment.Open` /
  `Reader.Header()` may or may not sanity-check `MinWitnessedAt <= MaxWitnessedAt`
  within a file. `(partial: both fields exist and are encoded at
  `segment/header.go:23-24,53-54,98-99`; the read-side sanity check was not traced. Q10
  makes the answer less important than it looked — if such a check exists and is hard,
  it would already be failing on backfill-era segments, which is itself worth knowing.)`

**New, raised by the interview:**

- **Sequencing against `cutover-seam-monotonic-and-gapless`.** The `LookbackFloor`
  data-clock fix above neutralises the very path that property was re-aimed at by Q1
  (restart with a smaller `--cursor-lookback` to move the floor). Both cannot be true
  at once. Which lands first is a scheduling decision, and whoever makes it must update
  the other property. `(needs human input)`
- **Does the merge preserve per-row `WitnessedAt` verbatim?** Decides whether the
  zero-cost wire corroboration sees backfill-era inversions or only the rarer
  steady-state ones. `(partial: `merge_runner.go` copies rows; not read end to end)`

### Investigation Log

#### Is witnessed_at monotonicity enforced anywhere, or only assumed?

- Examined: `internal/ingest/live/consumer.go:574-582`, `internal/ingest/live/events.go`
  (all `WitnessedAt` assignments), `internal/ingest/backfill/handler.go:77-157`,
  `internal/ingest/writer.go:407-448` (`appendLocked`),
  `internal/manifest/manifest.go:635-668,740-762`, `internal/subscribe/cursor.go` (all),
  `specs/invariants.md`, `specs/gotchas.md`, `docs/README.md` §5.1 + §8.
- Grepped: `WitnessedAt`, `witnessedAt`, `MinWitnessedAt`, `MaxWitnessedAt` across
  `internal/` and `segment/` excluding tests; and `clock|Clock|monotonic|wall` across
  `specs/gotchas.md` and `specs/invariants.md`.
- Found: `witnessed_at` originates from `cfg.now()` (injectable for tests, `time.Now` in
  production) and is copied unchanged into every row. No comparison against a previous
  value anywhere on the append path.
- Found: `validateSegmentSeqMonotonicity` exists and is called on both the initial manifest
  load (`manifest.go:232`) and every refresh (`:750`). No witnessed-at analogue exists.
- Found: three `sort.Search` call sites that require witnessed-at ordering —
  `cursor.go:292` (blocks), `manifest.go:658` (segments, `LookbackFloor`), plus
  `Manifest.SegmentForTimeUS` used at `cursor.go:266`.
- Not found: any clock entry in `specs/gotchas.md` (the designated home for accepted
  limitations), any monotonic-clock use, any ratchet, and any test with "clock" in the name
  on the ingest path.
- Conclusion: the invariant is *documented as a rule* and *unenforced in code*. Classic
  unproven assumption; ~~the exact shape Antithesis clock jitter is built to attack.
  Tagged the intent question `(needs human input)` because the fix location (code vs.
  deployment docs) depends on it, though the property runs either way.~~
  **Annotated 2026-08-02:** the first half of this conclusion is exactly right and is
  what the interview confirmed. The second half is wrong twice over — it is **not** the
  shape clock jitter attacks (it needs no faults at all; see the next entry), and the
  `(needs human input)` tag is **closed** by Q10: the fix is in code, a ratchet in
  `appendLocked`. The investigation that produced this entry looked in all the right
  places and drew the wrong causal inference from a correct set of facts, which is why
  the facts below it are reused unchanged.

#### What the 2026-08-02 maintainer interview settled for this property (Q10, Q1)

- Examined: `open-questions.md` Q10 in full (the resolution's central finding was
  itself independently verified by the interviewer before being written down, because
  it is a claim about a present defect), plus Q1's clock punt. Re-verified every leg
  here: `internal/ingest/backfill/handler.go:100-120` (`now := h.now().UTC()` at
  `:111`, one stamp per repo, before the walk);
  `github.com/jcalabro/atmos/backfill/handler.go:5-12` (the concurrency contract, in
  the module source); `internal/jetstreamd/options.go:23`
  (`DefaultBackfillWorkers = 100`, and `retry.go:29`'s 16 is a *different* pool);
  `segment/writer.go:715-737` (running min/max block bounds, not an order assertion);
  `internal/ingest/writer.go:407-440` (`appendLocked`, the choke point);
  `segment/header.go:23-24,53-54,98-99` (`MinWitnessedAt`/`MaxWitnessedAt` exist and
  are encoded); `segment/event.go:99-104` (`DisplayTimeUS` falls back to
  `WitnessedAt`); `internal/manifest/manifest.go:649-668` (`LookbackFloor` against raw
  `time.Now()`).
- Found (the reversal): the invariant is **violated today, in normal operation, with a
  perfect clock**. 100 backfill workers each freeze one timestamp per repo and
  interleave 1024-row batches into one seq stream, so inversions are the **expected
  steady state** during backfill — not a rare clock excursion. Rewrote "The mechanism"
  accordingly and annotated the superseded clock-only causal story in place.
- Found: the storage layer's block-bounds code computes a running min/max rather than
  asserting order — corroborating evidence that the author did not assume monotonic
  input, which is the tell that this was never enforced anywhere.
- Found: the property therefore needs **zero faults** and is **independent of Q1's
  clock punt**. Q1's own bullet ("the wire clause is out of scope for now … the
  surviving half is the manifest ratchet") is superseded by Q10 — the surviving half is
  an append-time assertion, and the *wire* clause is reinstated as free corroboration
  because `DisplayTimeUS` returns `WitnessedAt` on a default run.
- Found (recategorisation): out of category 8 (clock sensitivity) into the concurrency
  cluster. Category 8 becomes empty. **Renamed the property** to
  `witnessed-at-monotonic-under-concurrent-ingest`; the old slug is recorded at the top
  of this file and must be updated in the catalog and `property-relationships.md`.
- Found (fix): a one-line ratchet in `appendLocked` seeded from the previous segment's
  `MaxWitnessedAt` header — **not** the hard load-time refusal this file's option list
  implied, which would refuse to start on segments current code routinely produces.
  Plus a separate two-line `LookbackFloor` data-clock fix that must be sequenced
  against `cutover-seam-monotonic-and-gapless`.
- Found (the §8 tension, resolved): **monotonic wins.** All three `sort.Search`
  consumers use `witnessed_at` as an ordering key; none uses it as authoritative wall
  time. Go's monotonic clock does not help, because `UnixMicro()` reads the wall
  component and the monotonic reading dies at restart — precisely when backward steps
  land.
- Not found: any `validateSegmentWitnessedAtMonotonicity` analogue (unchanged from the
  original investigation), and any read-side sanity check on the header bounds (still
  untraced, now downgraded in importance).
- Conclusion: the property survives with a completely different causal story, a
  different category, a different name, a stronger expected outcome
  (**expected-FAIL on day one, no faults**), and a cheaper fix. Three of its four
  consumer arguments were correct all along and are what make the concurrency violation
  dangerous rather than cosmetic.
