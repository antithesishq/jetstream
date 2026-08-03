---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: User opted in to the issue tracker. Evaluation used it to test the catalog's coverage claims, to check whether flagged properties duplicate existing fixes, and to re-examine two issues the catalog relies on (#57 as a rejected non-defect, #308 as standing evidence of an unlocated race).
---

# Evaluation synthesis

Four lenses ran against the 25-property catalog: `antithesis-fit.md`,
`coverage-balance.md`, `implementability.md`, `wildcard.md`. All four read the
catalog cold. Their evidence files are the authoritative record; this file
categorizes the findings and records what was done.

Result: **1 bias escalated, 6 gaps filled (11 new properties), 18 refinements
applied, 1 property merged.** Catalog goes from 25 to 35 properties.

## The headline

Two lenses independently found the same structural problem and it is the most
important output of the whole evaluation:

> **All 25 original properties were *relative*.** Differential (two jetstream
> readers), internal-consistency (re-fold the archive against itself),
> structural, or metric-threshold. **The archive's core product claim — fidelity
> to what upstream actually published — was asserted by no property.**

The wildcard lens sharpened it into a bias: this **inverts the existing
harness's own central methodological rule.** Issue #35 states expectations must
be "derived from simulator world state + firehose history, **never from the
client or server**", because the client and the shared `atmos` library are known
blind spots. The catalog had made differential-against-self a stated virtue.
Consequence: any *uniform* transformation defect passes — a wrong zstd
dictionary, a payload re-encode, a column decode off-by-one, a `DisplayTimeUS`
regression — because both sides sit downstream of it.

Three properties now close it (`firehose-ground-truth-coverage`,
`archive-root-matches-authoritative-commit`,
`unrepresentable-data-dropped-never-coerced`), but the underlying orientation
question is a judgment call and is escalated below.

## Biases — escalated to the user, not resolved

### B1. The catalog's authority model leans on evidence the repo itself discounts

Three strands, one shape. Each is individually defensible; together they mean
the catalog's confidence about *where coverage is missing* rests on weaker
ground than it reads.

1. **Mutant density used as a coverage measurement.** `sut-analysis.md` correctly
   discounts issue density ("measures where the author looked") and then uses
   mutant density — curated by the same author — as a measurement, in six
   places. Primary evidence against it, from `testing/mutation/RESULTS.md`:
   the driver **stops at the first killing tier**, so `KILLED` never attributes
   detection to the tier the catalog reasons about; a 2026-07-05 section records
   a campaign result proved **vacuous** at the end-to-end tier; 8 of 51 mutant
   IDs are retired, with m025's note concluding "**no single-edit replacement
   exists**"; and #35 lists m003 as `SURVIVED (accepted-benign)`. "43/43 KILLED"
   is a curated set, not a measurement. **Mutants that do exist land squarely on
   catalog headline risks** — `m032_v2_below_floor_silent_clamp` is verbatim
   `cursor-policy-v1-clamps-v2-rejects`'s Why-It-Matters, KILLED.
2. **The existing oracle already asserts more than the catalog credits.**
   `harness_test.go` wires a `durableOrderRecorder` around `vfs.Default` on
   every run, and `checkDurableOrder` enforces both the fsync-before-`seq/next`
   ordering and the rename-before-`compaction/seq` ordering with its own
   anti-vacuity guard — the latter *is* `compaction-watermark-is-honest`'s third
   clause. A `compactionOverDropRecorder` wraps every pass. Several properties
   are ports of always-on recorders rather than new coverage.
3. **The #57 rejection is right in conclusion, wrong in warrant.** The catalog
   says "the issue body contains its own disproof"; the body's section is headed
   verbatim `## Leading hypothesis (unverified)` and its first open question asks
   for the discriminating measurement, never taken. #35 records that the
   recurring symptom "was root-caused and fixed, and it was **not** the
   transport theory" — it was #156, a genuine compaction data-loss bug. The real
   arc is *true positive dismissed as harness artifact → assertion deleted
   (`51871c6`) → same symptom later proved real.* The catalog inherits the
   dismissal's framing and then pre-concedes the exact envelope #156 hid in.

**The judgment call for you:** the catalog is oriented by "where does the
existing harness have no mutant / no tier", and that orientation is partly
circular — it trusts the harness's own account of its coverage. The alternative
orientation is "where would a defect be *invisible* regardless of what the
harness claims", which is what B1.3 and the headline finding point at. Options:
(a) accept the catalog as-is and treat the mutant-density arguments as attention
signals only (refinements below already soften the language); (b) re-run
discovery under the invisibility orientation, which would likely raise the
priority of the serve/egress and fidelity clusters further and lower the
durability cluster; (c) commission the one measurement that would settle it — a
mutation campaign extended with mutants targeting the paths these properties
claim to cover, which is the only mechanism that converts this catalog's
coverage claims into evidence. **(c) is the honest answer and the repo already
has the machinery for it.**

## Gaps — filled

| Gap | Source lens | Properties added |
|---|---|---|
| G1. No absolute, independent end-to-end fidelity check | coverage-balance F1, wildcard F1 | `firehose-ground-truth-coverage`, `archive-root-matches-authoritative-commit`, `unrepresentable-data-dropped-never-coerced` |
| G2. Timestamp-import: zero properties, zero mutants, in-place sealed-segment mutator | coverage-balance F4, wildcard F4 | `imported-timestamp-survives-rewrite`, `import-patch-is-a-generation-change-source`, `import-converges-under-crash-and-resubmission` |
| G3. Rev-less marker replay protection across a crash — the only one of eight ranked risk areas with no property | coverage-balance F3 | `revless-marker-replay-protection-survives-crash` |
| G4. `?requireHello=true` decouples cursor validation from cursor use | coverage-balance F7 | `hello-gated-cursor-never-resumes-below-floor` |
| G5. Readiness gate across a crash-induced phase regression | coverage-balance F8, implementability P-4 | `readiness-gate-consistent-across-phase-regression` |
| G6. Consumer isolation, and no general "the daemon never dies" property | wildcard F10, fit F5 | `consumer-isolation-under-pathological-peer`, `no-unexplained-daemon-exit` |

Three gap-fill findings materially change the picture and are worth reading in
full in the evidence files:

- **`archive-root-matches-authoritative-commit` needed a correction before it was
  usable.** The gap description claimed `repoexport.Verify` is reachable with "no
  new SUT code". Empirically false: the simulator 404s on both
  `com.atproto.sync.getLatestCommit` and `com.atproto.sync.getBlocks`, so
  `Verify` fails at `loadAuthoritativeRoot` and `/status` emits no local root at
  all. Cost to close is ~50–60 LOC of simulator handler — the material is already
  persisted. Still the best value-per-work item found, because it is a
  *content-addressed* oracle: one `Match == false` catches #156, #262, and the
  #53/#168 family in a single number.
- **`no-unexplained-daemon-exit` found that the crash-loud half of the repo's
  loudest invariant is not reliably loud.** `goroutineRoot` logs and re-panics,
  but errgroup's `defer g.done()` unblocks `g.Wait()` *before* the runtime
  reaches `exit(2)`, and `g.err` was never set — so `g.Wait()` returns nil and
  `runServe` takes the clean-shutdown path. Measured in a faithful minimal
  replica: **133/150 runs exited 0**, while the `"panic in runtime goroutine"`
  stderr marker appeared **150/150**. Practical consequence applied to the
  topology: **never use exit status as the day-1 signal**; watch
  `process_start_time_seconds` plus the stderr markers.
- **G3's residual window was confirmed genuinely open at this commit.**
  `syncstate/store.go:313-319`'s claim "a durable identity row always has a
  durable ratchet" is false; the provable claim is the weaker "a durable relay
  cursor *covering* the row always has a durable ratchet". `ingest.Open`'s
  reconcile touches only `seq/next` and never any `sync/*` key, and
  `RecordAccountSeq`/`RecordIdentitySeq` have exactly one call site each with no
  repair path. Both #231 and #234 record this residual verbatim and accept it; it
  has been filed zero times.

## Refinements — applied

Priority and scope:

1. **`advertised-segment-always-servable` P1 → P0.** Best fit-to-cost in the
   catalog: zero SUT changes, needs only default-on CPU throttling, the window is
   genuinely undrivable deterministically, and the server labels all three 500
   paths as defects in situ so no maintainer arbitration is needed.
2. **`cutover-completes-under-upstream-disruption` P1 → P0.** The only property
   reaching a seam the harness structurally cannot: `BarrierBeforeCutover`
   removes the race by design and the topology refuses to port it.
3. **`did-markers-bypass-collection-filter` P0 → P2**, rescoped. Every clause has
   an existing gate, including clause (4), which
   `foldconvergence_gate_test.go:107` drives end-to-end over real sealed segments
   against independent ground truth. Rescoped to the mid-batch `filterPtr.Load()`
   swap and the `plan.go:370-373` fail-open case.
4. **`cursor-policy-v1-clamps-v2-rejects` P1 → P2**, rescoped to the
   I/O-fault-under-throttle clause. 9 of 10 boundary cases are already pinned by
   named tests plus `FuzzResolveCursor` plus KILLED `m032`.
5. **`v2-zstd-negotiation-never-undecodable` P1 → P2**, rescoped to the
   `encoderPool`/`frameWriteTimeout` throttle arm. 3 of 4 clauses are pinned,
   including the exact proposed `AlwaysOrUnreachable`.
6. **`segment-generation-changes-under-active-download` merged into
   `ranged-download-never-splices-generations`.**
   `segmentfetch_test.go:339` already swaps the file mid-download via
   If-Range→200 and asserts no splice — a *stronger* assertion than the
   property's `Sometimes`. The residual risk is server-side and narrow. The
   import-driven generation-change source survives as
   `import-patch-is-a-generation-change-source`.

Assertion-type corrections:

7. **`cutover-seam-monotonic-and-gapless`**: the `Unreachable` on
   `maxRebackfillStalls` targets a state reachable **by design** — the property's
   own open question confirms `resume == cursor` exactly when a too-old rejection
   lands on first connect, which is the normal outcome under the seconds-scale
   lookback the topology requires. Demoted to `Sometimes` plus a bounded-recovery
   liveness clause.
8. **`shed-subscriber-resumes-without-loss`**: `Always(counter == 0)` is
   **unevaluable** — the counter is process-wide and unlabeled while the topology
   runs three drivers concurrently and two other properties *require*
   badly-behaved cold readers. Moved to per-connection client-side detection.
   Arm 2 additionally needs no clock fault: `slowdetect.go:9` has an injectable
   `now` already driven by four tests, so that arm is a unit test.
9. **Four properties left assertion type undecided**, which the reference says
   disqualifies a property: `advertised-segment-always-servable`,
   `compaction-progress-and-tombstone-bound`, `shed-subscriber-resumes-without-loss`,
   `cold-read-bounded-work-per-batch`. Each now commits.
10. **`witnessed-at-monotonic-under-concurrent-ingest` asserts on the wrong column.**
    Wire `time_us` is `DisplayTimeUS()` = `IndexedAt` if non-zero, while every
    artifact the property cites uses the immutable `WitnessedAt`, which the wire
    never exposes. The parenthetical holds only until an import runs — and G2 now
    makes imports reachable, so the workload clause **would fire on correct
    behaviour**. Split: the wire clause is scoped to "no import mutated the
    observed range", and the `WitnessedAt` claim moves to the SUT-side manifest
    ratchet. Verified unaffected by import: `Patch` copies the envelope verbatim
    and the `eventGuard` rejects any `WitnessedAt` mutation.
11. **`advertised-segment-always-servable` needs a 503 carve-out**, and the
    answer is sharper than the question: all four archive endpoints share **one**
    `cfg.Ready` value, so they cannot disagree on gate *logic* — but `withReady`
    evaluates per request, and the two restart-only paths mean **a `listSegments`
    200 followed by a `getSegment` readiness 503 is a restart signature, not a
    gate inconsistency.** Reworded to exclude the typed readiness 503
    specifically, with occurrence proved by
    `readiness-gate-consistent-across-phase-regression`'s `Sometimes`.
12. **`bounded-shutdown-with-wedged-subsystem` reframed on #299.** #316's
    mechanism is structurally unreachable in this topology: the issue blocks on
    an **injected steady-phase crashpoint** under the **strict-memory** VFS, and
    production wires a nil injector. Also: the property is **vacuous even when
    its fault is enabled** — a crash-kill satisfies `exit_latency <= budget` and
    the workload cannot distinguish the variants. Per-`goroutineRoot`
    exit-latency instrumentation is now a prerequisite, not a preference.
13. **`ingest-keeps-pace-with-firehose` gets a better observable.**
    `jetstream_livestream_upstream_cursor` already exists and is in the *same seq
    space* as `/_oracle/firehose-tip`, giving an exact clock-free lag. Resolves
    that property's ground-truth open question and removes its clock-fault
    exclusion.
14. **Mutant-count and issue-density clauses softened** throughout, per B1.
15. **`durable-metadata-never-ahead-of-segment-data` narrowed.** The
    fsync-before-commit ordering is already asserted continuously by the oracle's
    always-on `durableOrderRecorder` on a real FS. Genuinely uncovered: `Open`'s
    silent acceptance of the violating direction, and the async path. Also added
    a `Sometimes` that a restart actually observed segment data behind the last
    pre-crash flush — because whether Antithesis discards non-durable FS state is
    an **unconfirmed platform assumption** (`faults.md` says "may lose"; the
    topology says "non-deterministic"), so without it the property can be vacuous
    *even with node termination enabled*.
16. **The "Fault requirements" table is replaced by a "Preconditions and
    vacuity" table.** The old one conflated three dependency kinds, mis-stated
    the vacuity direction ("unexercised" should read "reports PASS" for four
    rows), over-claimed termination for whole properties when only one clause
    each needs it, omitted two graceful-termination dependencies, labelled
    workload capabilities as faults, had **no row for the SDK-in-SUT dependency**
    that gates the sharpest clause of ~11 properties, and omitted config-driven
    vacuity.
17. **Day-1 assertion mix stated at portfolio level.** All 12 `Unreachable` and 5
    of 6 `Reachable` are SUT-side by construction, so the day-1 realised mix is
    43 `Always` / 32 `Sometimes` / **0 `Reachable` / 0 `Unreachable`** — 18% of
    assertions unimplementable and nothing guiding exploration. If the
    instrumented image is refused, this is the catalog's largest structural
    problem.
18. **A minimum-viable clause is marked per property.** The catalog specifies
    70–90 distinct assertion messages across 35 properties (one property alone
    specifies 13) with priority only at property granularity, so the work could
    not be sequenced.

Topology and configuration deltas applied:

- **Blocker 4 added**: the timestamp-import subsystem is unreachable without
  `JETSTREAM_TIMESTAMP_IMPORT_TOKEN` + `JETSTREAM_TIMESTAMP_IMPORT_DIR`, plus a
  baked CSV and pinned simulator seed/initial-records so the CSV names real
  records. Without it ~3,166 non-test LOC are dead in the run **and**
  `shared-writer-multi-producer-seq-integrity`'s stated five-caller premise is
  short one caller class.
- **`MaxSegmentBytes` has no flag or env var** (verified), so
  `async-backfill-flush-pipeline-crash-safety`'s rotation-bound `Always` is
  vacuous at 200 accounts and its `Sometimes(segments_rotated_total > 0)` fires
  for the wrong reason (force-rotate and size-rotate share the counter, and
  compaction force-rotates every pass). Recommended: wire the already-validated
  `BootstrapLiveMaxSegmentBytes` option to a flag.
- **A third config profile is needed.** The topology recommends an 8–16 MiB
  readable log; #289's regime is ~500k resident entries at the 256 MiB default,
  so the recommended sizing reaches 3–6% of it and
  `ingest-keeps-pace-with-firehose`'s precondition guard passes trivially.
- **No fourth container** for consumer isolation, and the reasoning is recorded
  in the topology: the pathology is a query parameter, not a fault, so a separate
  container would let Antithesis *fault the adversary* and make it weaker and
  inconsistent. The confound is removed instead by measuring paired windows
  inside one quiet period and holding connection count constant by mode-switching
  one client.
- **Ground-truth seq-space correction.** `ExpectedEventLogFromFirehose` stamps
  the *simulator's* seq while `NormalizeEventLog` carries *jetstream's*, and the
  only bridge is an unexported method on an unexported type fed by an in-process
  hook — while `UpstreamRelayCursor` "is not on any subscriber wire". So
  `CompareEventLogCoverage` survives (its doc mandates zeroing `Seq`),
  `CompareEventLogs`/`Multiset` do not, and **`CompareEventLogsCompacted*` cannot
  be driven from firehose-derived rows at all** — which retires the topology's
  "free win" claim for the over-drop gap. Two container-observable window bounds
  were found that make the surviving comparison defensible:
  `jetstream_livestream_upstream_cursor` (durable, post-commit) and
  `jetstream_orchestrator_phase`.
- **`internal/client` is not in the SUT binary** (verified via
  `go list -deps ./cmd/jetstream`), so SDK assertions inside `internal/client`
  cost nothing in the production image. This dissolves
  `v2-zstd-negotiation-never-undecodable`'s stated blocker and cheapens three
  other properties.

## Passes worth recording

- Single-node framing consistently applied; no wasted distributed-systems
  properties; replica count 1 justified.
- **`segment/` over-investment avoided** — zero properties take the best-tested
  package as their subject, a deliberate departure from the existing suite's
  8-of-43-mutant skew.
- Mutation skew genuinely complemented: `xrpcapi` 0 mutants → 3 properties,
  `subscribe` 1 → ~7, `client` 1 → 2.
- Anti-vacuity discipline is unusually good. Every `Sometimes` was checked for
  `Sometimes(true)` smell; only two were near-trivial and both were flagged. **No
  `Sometimes` requires astronomically unlikely timing.** All three
  `AlwaysOrUnreachable` uses are correct.
- **Every metric name the catalog depends on exists**, verified individually,
  including `jetstream_compaction_tombstone_set_entries` as a GaugeFunc and
  `jetstream_orchestrator_phase_transitions_total{from,to}` with the exact label
  values.
- The checker-reuse claim holds, verified two ways; every oracle and world
  function the topology names is exported from a non-test file; `EventLogRow` is
  JSON-tagged as claimed.
- Liveness cluster is the best-fitting category — all four use
  `ANTITHESIS_STOP_FAULTS` mid-run for the correct stated reason.
- Neither rejected issue (#57, #318) underpins any property.
- `compaction-watermark-is-honest` is **stronger** than the catalog argued:
  m025's retirement plus #183's "no single-edit replacement exists" makes the
  over-drop direction a *measured, unrecovered* coverage loss.
- `internal/store` correctly has no direct properties: every durability-critical
  write was verified to pass `store.SyncWrites`, so the risk lives at call-site
  ordering, three of which the catalog owns and the fourth of which G3 now fills.

## Deliberately not filled

- **Segment format versioning/migration.** #217 is closed, labeled
  `documentation`, and its Notes say "Decision + documentation, not code". No
  reader, writer, or migration vehicle for any version other than 1 exists, so
  the `version != 1` branch is reachable only from a hand-crafted byte array —
  fixed-input unit-test territory, already covered.
- **`api/` generated code.** #141 and #117 are both real defects and both the
  wrong shape: deterministic, fault-independent, first-frame-visible, and each
  was detected by ordinary tests failing after a dependency bump. A workload
  decoding with `internal/client` catches recurrence incidentally.
- **`/readyz` honesty during a wedge.** Would contradict `/readyz`'s own
  documented non-goal. The residual — that the surface the docs redirect
  operators to (`/status`) is the expensive uncached one that #132 measured at
  >120 s — is recorded in `coverage-balance.md` but is a performance concern
  rather than a property.

## Second evaluation pass

Not run. The additions are substantial (11 properties, 2 new categories), which
by the reference's rule warrants re-evaluation. Deferred deliberately for one
reason: **the highest-value next action is not another evaluation lens but the
measurement in B1(c)** — extending the mutation campaign with mutants targeting
the paths these properties claim to cover. A second lens pass would restate
opinions about the catalog; the campaign would produce evidence about it. Noted
as an open item rather than silently skipped.
