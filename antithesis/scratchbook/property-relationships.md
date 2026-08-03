---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Copied from property-catalog.md (this file is derivative of it, same write moment). The issue tracker supplied the bug-mechanism links that define several of the clusters below.
---

# Property relationships

Lightweight map of clusters, dominance, and shared machinery across the catalog's
active properties. Flagged during synthesis; not a deep analysis.

**Post-evaluation and post-interview.** Three clusters were added at evaluation; the
maintainer interview (`open-questions.md`) then changed several memberships and
retired two edges. Interview effects are marked inline and summarised at the end.

## Clusters

### C1 — The #244 shared-writer / visibility cluster

`shared-writer-multi-producer-seq-integrity` · `v2-replay-covers-retained-events` ·
`subscriber-seq-content-stable-across-restart`

One mechanism, three vantage points. Five callers share one `ingest.Writer`; seq
allocation and readable-log append happen together under `w.mu`, but durability
and visibility are decoupled. The producer-side property asserts the writer's
own tripwires; the serve-side property asserts the consequence a client sees; the
restart-side property asserts what happens when `nextSeq` rolls back below a seq
already delivered. #244 is the validated instance that produced all three — though note
its **lock-poisoning half was fixed in `589f632`**; what remains live is the seq-hole /
wrong-events half.

**Q10 adds a fourth member:** `witnessed-at-monotonic-under-concurrent-ingest`, which is a
concurrency property (100 backfill workers each freezing a per-repo stamp into a shared
writer), not a clock one. It shares this cluster's mechanism exactly: several producers,
one ordered stream, an ordering invariant nothing enforces.

### C2 — Compaction correctness and its serving window

`compaction-watermark-is-honest` · `cold-replay-spans-compaction-rewrite` ·
`compaction-progress-and-tombstone-bound` · `did-markers-bypass-collection-filter`

Compaction is the terminal amplifier: it converts a seq reorder into permanent
erasure. The safety property asserts the watermark is honest in both directions;
the reachability property proves the serving window is actually entered (and is
deliberately *not* a safety property, because the design note explicitly declines
to cancel in-flight subscriber reads); the liveness property covers the
retry-forever and tombstone-memory behaviour when passes fail. The marker
property joins this cluster because compaction must **re-tag sentinel
collections on rewrite**, so a marker's archive-side discoverability depends on
the rewrite path, not just the seal path.

### C3 — Archive egress and segment generations

`ranged-download-never-splices-generations` ·
`segment-generation-changes-under-active-download` ·
`advertised-segment-always-servable`

All three live in the rename→manifest-refresh window and all three target
`internal/xrpcapi`, the repo's most conspicuous quiet zone (zero recorded
defects, zero mutants, public CDN-facing). Rooted in the same documentation
defect noted in `sut-analysis.md`: "sealed segments are immutable" is true of
bytes and false of identity, because compaction rewrites at the same index and
path.

### C4 — Cutover

`cutover-completes-under-upstream-disruption` ·
`cutover-seam-monotonic-and-gapless` · `resync-tombstone-never-outlives-its-replacement-set`

Cutover is where the expensive bugs live (#262, #111/#112/#115). The reachability
property proves cutover happens *under disruption* rather than quiesced — which
is the state the existing harness deliberately avoids via `BarrierBeforeCutover`.
The client-side seam property and the resync-tombstone property both depend on
crash/fault timing inside or adjacent to the same transition.

### C5 — Durability under crash

`durable-metadata-never-ahead-of-segment-data` ·
`async-backfill-flush-pipeline-crash-safety` ·
`resync-tombstone-never-outlives-its-replacement-set` ·
`subscriber-seq-content-stable-across-restart`

The fsync-then-commit invariant and everything that depends on it. The first is
the root invariant; the second is the same invariant on a materially different
and **completely untested** code path (the async pipeline is the production
default and no oracle tier exercises it); the last two are downstream
consequences at different boundaries. All four need **crash-kill, which is DIY** from an
`anytime_` command (Q1) rather than a platform fault — and that is an advantage here,
because the kill can be *aimed* at the fsync→commit window instead of landing randomly.

### C6 — Ingest liveness and the CPU-cost coupling

`ingest-watermark-bounded-progress` · `ingest-keeps-pace-with-firehose` ·
`cold-read-bounded-work-per-batch` · `shed-subscriber-resumes-without-loss`

Coupled through the **readable-log floor**. #299's first comment records the
chain explicitly: ingest stalls → the durable watermark freezes → the floor
freezes → every reconnecting subscriber falls into #300's active-region grind →
the slow detector may then shed honest clients. So a single upstream fault can
light up all four. Note the two ingest properties are *not* duplicates: #299 is
a **stall** (observable, `events_received` frozen) and #289 is **lag accretion**
(invisible, events flowing at ~1x real time with the freshness gauge perfectly
fresh). Different detectors, different bugs.

### C7 — ~~Clock sensitivity~~ → dissolved (Q1, Q10)

Clock faults are punted, and the property that anchored this cluster turned out not to
be about clocks at all: `witnessed-at-monotonic-under-concurrent-ingest` is violated today by
100 concurrent backfill workers freezing a per-repo timestamp, needs **zero faults**, and
**moves to C1** (the shared-writer/concurrency cluster). The remaining members lose only
their clock arms: `cutover-seam-monotonic-and-gapless` falls back to an `anytime_`
restart at a smaller `--cursor-lookback` (moving the floor without moving the clock),
`shed-subscriber-resumes-without-loss` drops its clock arm entirely, and
`cursor-policy-v1-clamps-v2-rejects` keeps only its I/O-under-throttle clause. Retained
below for the reasoning about *why* four surfaces share one dependency.

### C7 (historical) — Clock sensitivity

`witnessed-at-monotonic-under-concurrent-ingest` (primary) ·
`cutover-seam-monotonic-and-gapless` (floor-jump arm) ·
`shed-subscriber-resumes-without-loss` (arm 2) ·
`cursor-policy-v1-clamps-v2-rejects` (boundary moves mid-test)

One fault type, four surfaces, because `time.Now()` is load-bearing in four
unrelated places: the witnessed-at stamp, `LookbackFloor`, the slow-detector
window, and the future-cursor check. If clock faults are enabled, run these
together and expect interference between them (the clock property's own
observations are perturbed by the same jump the others react to).

### C8 — Never-crash / fail-loud boundary

`upstream-fault-never-exits-the-daemon` · `bounded-shutdown-with-wedged-subsystem`

Two halves of the process-lifetime contract: never exit on upstream input, and
always exit within budget when asked to. Both are about the *boundary* between
"our fault" and "their fault" being decided correctly — one at an error
classifier, one at an errgroup with no timeout.

### C9 — Protocol contracts as claimed vs. enforced

`cursor-policy-v1-clamps-v2-rejects` · `v2-zstd-negotiation-never-undecodable` ·
`did-markers-bypass-collection-filter` · `backfill-loss-is-never-silent`

Explicit wire promises with near-zero mutation coverage (`internal/subscribe`: 1
mutant; `internal/client`: 1; `internal/xrpcapi`: 0). Grouped because they share
a failure signature: the *client* is forgiving by design, so a broken server
contract presents as a healthy-looking stream that delivers wrong or nothing.

## Dominance and preconditions

Strict preconditions — if the first never fires, the second is vacuous. Implement
them as pairs.

| Precondition (`Sometimes`) | Makes non-vacuous |
|---|---|
| `segment-generation-changes-under-active-download` | `ranged-download-never-splices-generations` — the `Always` can only fail when a generation changes mid-download |
| `cold-replay-spans-compaction-rewrite` | the serving arm of `compaction-watermark-is-honest` |
| `cutover-completes-under-upstream-disruption` | the interesting cases of `cutover-seam-monotonic-and-gapless` |

Suspected partial dominance, not confirmed:

- `durable-metadata-never-ahead-of-segment-data` covers *position* (the cursor is
  never ahead of durable data). `subscriber-seq-content-stable-across-restart`
  covers *content* (a seq is never rebound). The first bounds how far `nextSeq`
  can roll back and therefore narrows the second's window, but does not close it
  — a bounded rollback still rebinds seqs. Keep both.
- `v2-replay-covers-retained-events` clause (d) and
  `subscriber-seq-content-stable-across-restart` both assert that `seq → payload`
  is a function. The difference is scope: clause (d) is within one server
  lifetime, the other spans a restart and must persist its map **outside** the
  jetstream container. Same assertion shape, different durability requirement.
- `shed-subscriber-resumes-without-loss` and `cold-read-bounded-work-per-batch` are the
  client-consequence and server-cost halves of #300. If #300 is fixed during the
  campaign, `cold-read-bounded-work-per-batch` inverts into a regression guard on
  the fix and `shed-subscriber-resumes-without-loss` loses its throttling arm, leaving
  only the clock arm.

Explicitly **not** dominance, recorded because it looks like it:

- `compaction-watermark-is-honest` and `compaction-progress-and-tombstone-bound`
  share a subsystem but assert disjoint things (correctness of what was dropped
  vs. progress and memory when passes fail). A run can satisfy either while
  violating the other.

## Shared machinery — build once, use many

Roughly two-thirds of the catalog reduces to four reusable pieces. Worth
sequencing the workload around them.

1. **A reference unfiltered `/subscribe-v2` subscriber maintaining
   `seq → (payload-hash, kind)`.** Used by `v2-replay-covers-retained-events`,
   `backfill-loss-is-never-silent`, `cutover-seam-monotonic-and-gapless`,
   `subscriber-seq-content-stable-across-restart`,
   `witnessed-at-monotonic-under-concurrent-ingest`, and
   `did-markers-bypass-collection-filter`. **Must persist outside the jetstream
   container** so a termination fault does not clear it. This is the single
   highest-leverage piece of workload infrastructure.
2. **A `/metrics` poller with delta arithmetic.** Used by all 4 liveness
   properties, both compaction properties, `shed-subscriber-resumes-without-loss`,
   `upstream-fault-never-exits-the-daemon`, and all 3 reachability properties —
   about half the catalog. Hard-depends on `JETSTREAM_DEBUG_ADDR`.
3. **A `listSegments` poller tracking `(index, checksum, minSeq, maxSeq)` across
   time.** Used by all of C3 plus `cold-replay-spans-compaction-rewrite`. A
   changed checksum at an unchanged index is the generic "a rewrite happened
   here" signal.
4. **The `internal/oracle` checker library**, imported directly by an in-module
   workload binary: `CheckStructuralInvariants` (not `CheckInvariants` — see
   below), `CheckFoldConvergence`, the `CompareEventLog*` family, `Reconstruct`,
   `Compare`.

Two cross-cutting traps that affect multiple properties at once:

- **Use `CheckStructuralInvariants`, never `CheckInvariants`, anywhere a restart
  is possible.** The strong variant's per-DID rev-monotonicity-by-seq guarantee
  does not hold across a crash boundary (its own doc says so), and under
  Antithesis restarts are routine. Getting this wrong generates a stream of false
  violations that poisons confidence in the whole run. Affects C1, C4, C5.
- **Marker generation is a shared blocker.** `did-markers-bypass-collection-filter`
  needs account deletes, identity changes, and `#sync` divergences; `#sync` also
  feeds `resync-tombstone-never-outlives-its-replacement-set` and
  `imported-timestamp-survives-rewrite`; account-delete tombstones feed
  `compaction-watermark-is-honest` and
  `revless-marker-replay-protection-survives-crash`. `cmd/simulator serve` exposes
  no marker-rate flag today. One control-plane addition unblocks **four** clusters.
  Correction from evaluation: `#identity` **is** produced by stock live traffic at
  ~2.9% (`DefaultTrafficMix` Identity:3), so the gap is one-third smaller than
  first stated; `#account` and `#sync` need explicit generation — which Q6 makes a direct `world.Generate*ForTest` call rather than an endpoint.

---

## Clusters added by evaluation

### C10 — Absolute fidelity (the independence cluster)

`firehose-ground-truth-coverage` · `archive-root-matches-authoritative-commit` ·
`unrepresentable-data-dropped-never-coerced`

These exist because C1–C9 are all *relative*. They are the only properties that
reference something outside jetstream, and they are therefore the only ones that
can see a **uniform** transformation defect. They also cross-check the differential
cluster: if C1/C3 are green and C10 is red, the defect is downstream of both
readers; if C10 is green and C3 is red, it is in one reader's path.

**Important non-overlap:** `archive-root-matches-authoritative-commit` is
content-addressed over a DID's whole record set, so it subsumes the *outcome* of
`compaction-watermark-is-honest`, `resync-tombstone-never-outlives-its-replacement-set`,
and `revless-marker-replay-protection-survives-crash` — but not their *mechanism*.
It says "this repo is wrong"; they say which seam did it. Keep all four; run the
root check as the cheap always-on tripwire and the others as the localisers.

### C11 — Operator-triggered mutation

`imported-timestamp-survives-rewrite` · `import-patch-is-a-generation-change-source` ·
`import-converges-under-crash-and-resubmission`

Self-contained but with two edges outward. `import-patch-is-a-generation-change-source`
is a **correction** to C3: an import `Patch` is a second generation-change source
that does not increment the compaction counter, so
`cold-replay-spans-compaction-rewrite`'s conjunct *mis-reports* during an import.
And enabling the import is what makes
`shared-writer-multi-producer-seq-integrity`'s stated five-caller premise true —
without it the topology reaches only four.

**Anti-edge (a scheduling constraint, not a relationship):** any successful import
makes `witnessed-at-monotonic-under-concurrent-ingest`'s wire clause fire on correct
behaviour, because wire `time_us` is `DisplayTimeUS()`. The two must not run
concurrently. This is the only pair in the catalog where co-running produces a
**false failure** rather than a weaker result.

### C12 — Process-lifetime contract

`no-unexplained-daemon-exit` · `upstream-fault-never-exits-the-daemon` ·
`bounded-shutdown-with-wedged-subsystem`

`no-unexplained-daemon-exit` is the general form; the other two are specific arms
(one error classifier, one shutdown budget). Suspected dominance:
`no-unexplained-daemon-exit`'s quiet-window `Always` would catch any violation
`upstream-fault-never-exits-the-daemon` catches, so the latter's value is
**localisation** (which classifier) rather than detection. Keep both, but if budget
forces a choice, the general one detects more.

Shared machinery: all three depend on the same measurement decision — watch
`process_start_time_seconds` plus the stderr markers, **never exit status** (see
the topology's day-1 note and the 133/150 measurement behind it).

## Dominance corrections from evaluation

- **`segment-generation-changes-under-active-download` is merged**, so the
  precondition edge "it makes `ranged-download-never-splices-generations`
  non-vacuous" is retired. The surviving reachability partner for that `Always` is
  `import-patch-is-a-generation-change-source`, which supplies a generation change
  from a different agent.
- **`consumer-isolation-under-pathological-peer` vs.
  `shed-subscriber-resumes-without-loss`**: these look like duplicates and are not. The
  isolation property *requires* a pathological peer; the slow-drop property
  requires only honest clients. Critically, they must **not share an assertion
  message**, because the pathological peer is itself a legitimate drop candidate
  and would pollute the global counter — which is exactly why the slow-drop
  property's assertion was moved to per-connection client-side detection.
- **`cold-read-bounded-work-per-batch` is now the weakest of three siblings** on
  the same mechanism (with the isolation and slow-drop properties). Its `Always`
  is not implementable without a new counter, so on a budget it is the one to
  drop; the isolation property covers the multi-consumer shape that actually
  matched production.


---

## Interview changes to this map (2026-08-02)

- **C7 dissolved** (above). `witnessed-at-monotonic-under-concurrent-ingest` moves into C1
  as a concurrency property.
- **C10 loses a member.** `archive-root-matches-authoritative-commit` was dropped
  (Q18), so absolute fidelity rests on `firehose-ground-truth-coverage` and
  `unrepresentable-data-dropped-never-coerced`. The note that the root check "subsumes
  the outcome" of three other properties no longer applies — nothing now cross-checks
  the MST fold, and that is an accepted gap rather than a covered one.
- **C11's anti-edge is unchanged and still the only false-failure pair in the
  catalog**: an import makes `witnessed-at-…`'s *wire* clause fire on correct
  behaviour, because wire `time_us` is `DisplayTimeUS()`. The SUT-side clause is
  immune, so scheduling them apart is only required for the wire clause.
- **C12 gains a member and a shared mechanism.** `no-unexplained-daemon-exit`,
  `upstream-fault-never-exits-the-daemon`, and `bounded-shutdown-with-wedged-subsystem`
  now share the Q15 finding that crash-loud holds on only one of three goroutine paths,
  and the Q13 finding that no budget bounds the production shutdown path. All three
  must use `process_start_time_seconds` plus stderr markers — **never exit status**.
- **A new precondition edge:** the block-cache single-flight latch (Q14) is only
  observable via its symptom, so it is folded into the C6 liveness check ("a fresh
  subscriber can connect and receive within a bound") rather than getting its own
  property. That makes C6's liveness assertion cover three distinct wedge mechanisms:
  #244's historical shape, #299's verifier wedge, and the latch.
- **Shared machinery, revised:** the `/metrics` poller and the `listSegments` poller are
  unchanged, but the reference-subscriber rig now lives in the **thin client** container
  while ground-truth comparison lives in the **privileged** one — so the
  `seq → payload-hash` map and the ground-truth fold are in *different* containers, and
  only the former needs to survive a jetstream kill.
- **Retired edge:** the dominance note that `CompareEventLogsCompacted` was a "free win"
  for the over-drop gap is withdrawn — Q6 established it cannot be driven from
  firehose-derived rows at all, because its filter keys on a jetstream-space watermark.
