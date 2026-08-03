---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Evaluation lens consulted the tracker to check whether flagged properties duplicate coverage that existing tests or closed-issue fixes already provide.
---

# Evaluation — Lens 1: Antithesis Fit

## Method

Read the catalog cold, then went to the code to check every claim of the form
"nothing tests this", "no test drives that window", "zero mutation coverage",
"nothing proves that loop has ever executed". The repo has 1,596 `Test*` funcs,
22 `Fuzz*` targets, 53 oracle test files, 16 declared crashpoints, and 43
mutants (43 KILLED). Several of the catalog's strongest untestedness claims do
not survive contact with those files.

The bar applied: a property earns Antithesis budget if the *state it needs* is
not reachable by a deterministic test with fixed inputs and existing seams. A
property that re-asserts an invariant already asserted continuously by the
oracle harness, or already pinned by a table-driven unit test, or already
guarded by a KILLED mutant, is spending search budget for confirmation, not
discovery.

---

## Catalog-wide findings

### F1. The catalog uses mutant density and issue density as proxies for test coverage. Both are invalid here, and the catalog's own SUT analysis says so about one of them.

Scope: catalog-wide. Affects the priority and justification of at least 8
properties.

`sut-analysis.md` correctly warns: "**issue density measures where the author
looked, not where bugs are**". The catalog then does the same thing with
mutants, in the opposite direction — using low mutant counts as evidence of
untestedness:

- Category 5 header: "`internal/xrpcapi` is 1,117 non-test LOC ... **zero
  recorded defects ever** ... zero mutants".
- `did-markers-bypass-collection-filter`: "**Both mechanisms have zero mutation
  coverage.**"
- `v2-replay-covers-retained-events`: "`internal/subscribe` carries exactly one
  mutant."
- `backfill-loss-is-never-silent`: "`internal/client` carries one mutant total."
- `cursor-policy-v1-clamps-v2-rejects`: "`cursor.go` holds the only mutant in
  `internal/subscribe`."
- `v2-zstd-negotiation-never-undecodable`: "`compress.go` and the client's
  25-line `refreshDict` have zero mutation coverage."

Mutants are *curated* models of specific production failure modes
(`specs/mutation.md`), not a coverage sweep. A package with one mutant may be
the best-guarded package in the repo if that one mutant is the exact regression
the property is worried about. It is:

- `m032_v2_below_floor_silent_clamp` targets `internal/subscribe/cursor.go` and
  its failure-mode text is verbatim the risk in
  `cursor-policy-v1-clamps-v2-rejects`'s "Why It Matters": "*a seq cursor below
  the lookback floor is silently clamped to the floor (the v1 legacy behaviour)
  instead of returning the typed ErrCursorTooOld ... silently skipping
  (requestedSeq, floorSeq] — a data-loss gap with no signal to re-backfill*."
  KILLED by `TestPartB_StaleCursorSignal` and
  `TestPartB_CaughtUpHandoffBelowFloorReBackfills`.
- `m033_client_too_old_400_not_rebackfilled` targets `internal/client/engine.go`
  and kills exactly the re-backfill-trigger regression that
  `cutover-seam-monotonic-and-gapless` proposes to guard.
- Six mutants cover the fsync-before-commit invariant:
  `m044_flush_write_fault_check_dropped`, `m046_segment_block_fsync_deleted`,
  `m047_rewrite_parent_dir_fsync_deleted`, `m048_patch_parent_dir_fsync_deleted`,
  `m049_ingest_flush_order_inverted`, `m050_store_syncwrites_linux_nosync`,
  `m051_merge_cleanup_dir_fsync_deleted`.
- Over-drop and watermark honesty: `m002_watermark_floor_off_by_one`,
  `m022_shoulddrop_did_seq_inverted`, `m024_compaction_over_drop_survivors`,
  `m028_compaction_watermark_save_error_swallowed`,
  `m034_overdrop_hook_stale_watermark`,
  `m045_compaction_rewrite_error_swallowed`.
- Marker/DID-level: `m019_sync_tombstone_dropped`, `m041_identity_swallowed`,
  `m043_account_status_exactness`, `m035_account_replay_guard_inverted`.
- planBackfill false-negatives and block-error handling:
  `m029_plan_continuation_cursor_off_by_one`,
  `m030_plan_midsegment_cut_reports_segment_maxseq`,
  `m031_plan_truncation_zero_units_unadvanced`,
  `m042_missing_block_arm_discards_siblings`.

Suggested action: strike every "zero/one mutant" clause from the catalog's
justifications, or replace it with the specific mutant that does or does not
exist for the mechanism in question. Where a KILLED mutant already models the
property's headline regression, say so and re-justify the property on what
Antithesis adds beyond it (real timing, unnamed crash points, fault
combinations) — or drop it.

### F2. The oracle harness already asserts the fsync-before-commit ordering invariant continuously, on a real filesystem, on every oracle run. The catalog's #1 "highest-value instrumentation point" is half-covered.

Scope: catalog-wide (it changes the framing of Category 1) but concentrated in
`durable-metadata-never-ahead-of-segment-data` and
`compaction-watermark-is-honest`.

`internal/oracle/harness_test.go:172-173` wraps the real `vfs.Default` with
`durableOrderRecorder`, `:294` installs it as `StoreFaultInjector`, and `:544`
calls `durableOrder.Assert(t)`. `checkDurableOrder`
(`internal/oracle/durable_order_test.go:117-165`) enforces exactly two rules:

1. A `seq/next` or `live_segments/seq/next` store commit never occurs while a
   covering segment's data write is unfsynced — "*durable order violation: %s
   commit at op %d before segment data write at op %d was fsynced for %s*".
2. A `compaction/seq` commit never occurs before the parent-directory fsync for
   a pending segment rename.

It is a VFS-logging observer, so it checks the invariant on **every** flush of
**every** oracle run against a real FS, and it has its own anti-vacuity guard
(`!sawSeqCommit` → error). Rule 2 is precisely
`compaction-watermark-is-honest`'s third clause ("W is never advanced past a
chunk whose segment rewrites did not all complete").

What is genuinely *not* covered, and where the property retains value:

- `ingest.Open`'s reconciliation accepts `pebbleSeq > maxSeq+1` silently. The
  catalog is right about this and no test asserts the violating direction —
  `TestWriter_Swarm` (`internal/ingest/writer_swarm_test.go:24`) does a clean
  `Close()` then reopen and checks only the benign direction ("re-opened nextSeq
  dominates its max seq + 1").
- The recorder is not wired on the async path (no oracle file sets
  `AsyncFlushWorkers` — confirmed by grep; the only async settings are in
  `internal/ingest/writer_test.go`, `writer_bench_test.go`, and
  `writer_swarm_test.go`).

Suggested action: rewrite this property's "Why It Matters" to state that the
*ordering* half is continuously asserted today and the *post-restart
reconciliation* half is not, and narrow the invariant to the `ingest.Open`
assertion plus the async-path ordering. Delete "Highest-value single
instrumentation point found in the codebase" — it is the highest-value
*remaining* point, which is a much smaller claim.

### F3. Four properties leave the assertion type undecided, which `references/property-catalog.md` says disqualifies a property from the catalog.

Scope: catalog-wide (format/readiness), 4 properties.

The reference is explicit: "The assertion type in **Invariant** ... is the one
place where there's no parametric option: it's a discrete commitment. If you
can't decide between two assertion types, the property isn't ready for the
catalog — pick one ... or split into two properties."

- `advertised-segment-always-servable`, Open Question 3: "`Always` or
  `AlwaysOrUnreachable`?"
- `compaction-progress-and-tombstone-bound`, OQ2: "Determines whether memory is
  an `Always` bound or a `Sometimes` observation."
- `shed-subscriber-resumes-without-loss`, OQ1: "the honest assertion is a bounded
  *rate* of drops (`Sometimes`) ... If no, `Always(== 0)` stands."
- `cold-read-bounded-work-per-batch` — the **Invariant field itself** hedges:
  "the implementable-today form is a `Sometimes` ... with the `Always` deferred
  until a counter exists."

The first three are recoverable by picking the weaker form now and strengthening
after the maintainer answers. The fourth is different in kind — see F9.

### F4. The "Fault requirements" table conflates three different dependency kinds and its "Consequence if disabled" column says "unexercised" where the truth is "reports PASS".

Scope: catalog-wide. This is the finding with the largest downstream cost,
because a green board is read as coverage.

**(a) The column is wrong about vacuity direction for four rows.** "Unexercised"
implies an absent result. What actually happens:

| Property | Dependency off | Actual reported outcome |
|---|---|---|
| `witnessed-at-monotonic-under-concurrent-ingest` | clock jitter | `Always(time_us non-decreasing)` evaluates on every `/subscribe-v2` frame and **passes**. The board then certifies a `specs/invariants.md` rule that the code provably does not enforce. Worst vacuous pass in the catalog. |
| `subscriber-seq-content-stable-across-restart` | node termination | The `seq → hash` `Always` evaluates on every delivery and **passes**. Table says "*entirely* unexercised"; it will read as a green P0. |
| `bounded-shutdown-with-wedged-subsystem` | graceful termination present but crash-kill also enabled | `Always(exit_latency <= budget)` **passes trivially on every crash-kill** — a SIGKILL exits in ~0ms. The workload cannot distinguish which variant fired from outside the container. So the property is vacuous *even when its fault is enabled*, unless the SUT reports per-`goroutineRoot` exit latency. The table does not record this. |
| `durable-metadata-never-ahead-of-segment-data` | node termination | Correct as written — one process start, fresh dir, `!foundEvents` true, passes. |

**(b) Two rows over-claim the dependency, hiding that part of the property runs
on a default menu.** `async-backfill-flush-pipeline-crash-safety`'s rotation
bound (`activeBytes <= MaxSegmentBytes + oneBatchBytes`) and its
`Sometimes(segments_rotated_total > 0)` need no termination fault at all; only
the crash-mid-pipeline clause does. Same for
`resync-tombstone-never-outlives-its-replacement-set`: the status-complete
implication and the liveness `Sometimes` are termination-independent.

**(c) Two properties have undeclared termination dependencies.**

- `compaction-watermark-is-honest` (P0) — its anti-vacuity
  `Sometimes("a pass is interrupted mid-chunk and the watermark does *not*
  advance")` requires the pass context to be cancelled. Its own Antithesis
  Angle names the mechanism: "SIGTERM lands mid-chunk". Node hang expiring does
  not cancel a context; CPU throttle does not either. Without graceful
  termination this `Sometimes` never fires and the property's own anti-vacuity
  guard is itself vacuous.
- `async-backfill-flush-pipeline-crash-safety` — its `Reachable` on "async flush
  stopped before job %d committed" is a *shutdown* abandonment path, so it needs
  graceful termination, not the crash-kill the table lists.

**(d) Two rows label workload capabilities and build artifacts as faults.**

- `did-markers-bypass-collection-filter` is listed under "Custom faults". Its
  blocker is not a fault: it is `POST /_oracle/generate`, ~150 LOC of simulator
  code that does not exist, needed to *cause* account deletes and identity
  changes. Calling it a fault dependency understates it — a tenant with all
  faults enabled still cannot exercise this property.
- `v2-zstd-negotiation-never-undecodable`'s two `refreshDict` `Sometimes` arms
  require **two jetstream images with different embedded dictionaries**. This
  dependency appears only in the property's Open Questions, not in the table.

**(e) The SDK-in-SUT dependency gates the sharpest clause of ~11 properties and
has no row.** The table's only instrumentation row is thread pausing.
`deployment-topology.md` commits day 1 to "no SUT instrumentation,
workload-only assertions". On day 1 the following clauses do not exist:
`shared-writer-multi-producer-seq-integrity`'s entire nine-tripwire
`Unreachable` cluster; `resync-tombstone`'s `AlwaysOrUnreachable` in
`handleRepo` ("no external observer can see the tombstone/replacement
*intent*"); `subscriber-seq-content`'s `Reachable`; `v2-replay`'s paired
`Unreachable`s; `did-markers`' `Sometimes` at `plan.go:352`;
`compaction-watermark`'s `OnBeforeCompactionPass` snapshot; `upstream-fault`'s
`isLocalRetryError` branch `Reachable`; `cold-read`'s counter;
`bounded-shutdown`'s per-`goroutineRoot` latency; `witnessed-at`'s manifest
validator; `cold-replay-spans-compaction-rewrite`'s exact rather than inferred
signal.

Mitigating detail the catalog should record: the nine tripwires are already
`panic`s, and `goroutineRoot` (`internal/jetstreamd/runtime.go:693-717`)
re-panics after logging `"panic in runtime goroutine"`. So on day 1 they are
observable as a non-zero container exit plus a log marker — but that is a
crash-detection property, not an `Unreachable` assertion, and the catalog should
not describe them as `Unreachable` under a day-1 plan.

**(f) One undeclared *config* dependency causes a vacuous pass.**
`resync-tombstone-never-outlives-its-replacement-set` OQ3 states that
`world.DefaultConfig()` caps `InitialRecordsMax` at 1000, below the 1024 batch
size, so the multi-batch window is unreachable without
`--initial-records-max ≥ 3000`. This is recorded in the property's OQ list and
in `deployment-topology.md`'s sizing table but not in the fault-requirements
table, which is where an implementer will look for "what makes this vacuous".

Suggested action: replace the "Fault requirements" table with a
"Preconditions and vacuity" table with columns: property; precondition
(platform fault / workload capability / SUT instrumentation / config); what the
assertion reports if the precondition is absent (PASS-vacuous / not-evaluated);
and, for PASS-vacuous rows, the paired `Sometimes` that must fire before the
`Always` may be believed.

### F5. The catalog has no property for the repo's loudest stated rule — "never crash" — in its general form, which is the cheapest and broadest genuinely-Antithesis property available here.

Scope: catalog-wide gap, inside this lens's remit because it is the property
with the highest fit-to-cost ratio in the whole system.

`AGENTS.md`: "**Never crash, and never corrupt data.** The process is a
mission-critical, long-lived server daemon." There are nine panic tripwires plus
`goroutineRoot`'s re-panic. The only property that touches process death is
`upstream-fault-never-exits-the-daemon`, and it is scoped narrowly: "*No
sequence of **upstream (relay/PDS/PLC)** faults*", asserted as
`Always(process alive)` "*across an **upstream-only** fault window*".

Nothing in the catalog asserts that jetstream survives the platform's own fault
menu — network faults on the *client* link, CPU throttling, node hang, clock
jitter, congestion, and their combinations. That property needs zero SUT
changes, zero SDK, zero control plane, and no special tenant configuration; it
is checkable from container exit status plus a grep for `panic in runtime
goroutine` in stderr; and it is exactly the class of thing that a
deterministic harness cannot enumerate because the interesting input is the
fault *combination*. #308 (OPEN, bug) is standing evidence of an unlocated race
in this codebase.

Suggested action: add a property "no fault combination produces a process exit
or a `goroutineRoot` panic", `Always` on liveness of the container across the
whole run plus `Unreachable` on the panic marker, and rescope
`upstream-fault-never-exits-the-daemon` to the part that is actually about the
`isLocalRetryError` classifier.

### F6. Aggressive compaction and squeezed lookback — both required by other properties — make three download/cutover properties fail or vacuously pass. The catalog notes the lookback tension but not the compaction one.

Scope: catalog-wide (workload profile composition).

`deployment-topology.md` §Configuration mandates
`JETSTREAM_COMPACTION_INTERVAL=5s`, `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`.
`maxGenerationAttempts = 2` (`internal/client/segmentfetch.go:58`). Under 5s
compaction with a cap of 1, a multi-part segment download stretched by Antithesis
baseline latency will exhaust two generation restarts routinely, which:

- turns `ranged-download-never-splices-generations` into an
  attempts-exhausted *download failure* rather than a splice test (its own
  Antithesis Angle only anticipates the splice);
- makes `backfill-loss-is-never-silent`'s implication trivially satisfied — the
  catalog already names this failure mode ("*without it the implication is
  satisfiable by 'errors always happen'*") but attributes it to workload variant
  choice rather than to the mandated compaction cadence;
- gives `segment-generation-changes-under-active-download` a `Sometimes` that
  fires constantly, which is a smell rather than a win (see F11).

Suggested action: record compaction cadence as a third workload-profile axis
alongside the two lookback profiles, and state which properties belong to which
profile. Note also that `cursor-policy`'s and `cutover-seam`'s squeezed-lookback
profile is the same profile that makes F7's `Unreachable` fire.

---

## Property-specific findings

### F7. `cutover-seam-monotonic-and-gapless` — the `Unreachable` is on a state that is reachable by design under the catalog's own recommended config.

The `Unreachable` targets `engine.go:680-683`, "re-backfill made no progress
after `maxRebackfillStalls` cycles". Reading the code
(`internal/client/engine.go:678-686`, `maxRebackfillStalls = 5` at `:24`): the
stall counter increments whenever `resume <= cursor`, and `resume` comes from
`LastSeq()`, which the property's own OQ2 confirms "falls back to the seeded
dedupFloor ... giving `resume == cursor` exactly" when the too-old rejection
lands on the first connect and the tail delivers nothing.

With `--cursor-lookback` squeezed to seconds — which is what
`cursor-policy-v1-clamps-v2-rejects` and this property's own headline path both
require — a below-floor rejection on first connect is the *normal* outcome, not
a pathology. Five consecutive fast cycles is then trivially reachable and the
`Unreachable` reports red for a config artifact, not a defect.

The catalog states this risk in OQ2 and still commits to `Unreachable`. Per the
"Honest Summaries" rule that is an internally inconsistent entry: the prose
asserts impossibility that the Open Questions list contradicts.

Suggested action: demote to `Reachable`/`Sometimes` on the stall path (it is a
liveness cliff worth *measuring*, and its sufficiency is genuinely unmeasured),
and pair it with a bounded-recovery liveness assertion in a quiet window. Keep
`Unreachable` only if the maintainer confirms `resume <= cursor` is pathological.

Also note: `TestPartB_StaleCursorSignal` and
`TestPartB_CaughtUpHandoffBelowFloorReBackfills` already cover the re-backfill
trigger and cycle deterministically, and `m033` KILLED guards it. The
`Sometimes(a too-old 400 triggered a cycle)` anti-vacuity check is therefore
confirmation, not discovery. The genuinely novel clause is the clock-jitter
fleet-wide-refusal path, which is clock-gated.

### F8. `shed-subscriber-resumes-without-loss` — `Always(adversarial_drops_total == 0)` is unevaluable in the planned multi-driver run, and arm 2 is a unit test against an existing seam.

**The counter is process-wide and unlabeled.**
`internal/subscribe/metrics.go:136-141`: `adversarial_drops_total` is a bare
`prometheus.NewCounter`, no labels, "*Number of /subscribe connections dropped
by the adversarially-slow detector*". The property's premise is "*with the
workload running only clients that read every frame without artificial
delay*" — but `deployment-topology.md`'s test template runs
`parallel_driver_subscribe`, `parallel_driver_backfill`, and
`parallel_driver_egress` concurrently, and two other properties explicitly
require badly-behaved readers:
`cold-read-bounded-work-per-batch` ("many concurrent cold subscribers at spread
cursors ... a fleet of reconnecting subscribers") and
`cold-replay-spans-compaction-rewrite` (cold subscribers under throttling).
Those are exactly the clients the detector exists to drop. The `Always(== 0)`
will report red for a workload-intentional drop, unattributably.

`v2-replay-covers-retained-events`' OQ3 independently notices the mirror image
of this ("Can the reference subscriber itself be dropped by the
adversarial-slow detector?"), so the interference is real and cross-property.

**Arm 2 needs no clock fault.** `internal/subscribe/slowdetect.go:9` has
`now func() time.Time` in `slowConfig`, defaulted at `:34-36`, and
`slowdetect_test.go` already drives it (`TestSlowDetector_RecoveryResetsWindow`,
`TestSlowDetector_KeepsSlowButProgressingClient`,
`TestSlowDetector_DropsStalledFarBehindClient`,
`TestSlowDetector_KeepsIdleCaughtUpClient`). The clock-jump mechanism the
property describes — "*one forward jump larger than the 60s window while a
client is legitimately `lag > 100,000` ... makes `elapsed` exceed the window
instantly with near-zero cursor progress, so `rate → 0`*" — is a ~15-line
table entry in that file: set `now` to jump, call `observe(pos, lag)` twice,
assert `true`. Clock faults add nothing to establishing the mechanism.

Suggested action: (i) either require a `reason`/scope label on the counter, or
assert per-connection from the workload's own side (own disconnect + absence of
a close frame), or move this property into a dedicated single-driver lane;
(ii) drop arm 2's clock-fault dependency and file the deterministic test
instead — this also removes one of the three entries in the clock row of the
fault table; (iii) keep arm 1 (CPU throttling closing #300's ~68x margin),
which is genuinely Antithesis.

### F9. `cold-read-bounded-work-per-batch` — the Invariant field commits to nothing implementable, and the property is a known-open bug rather than a search target.

The Invariant explicitly defers its `Always`: "**This needs SUT-side
instrumentation to be checkable at all**; nothing currently exports
active-path decompressed bytes or per-batch walk cost. So the
implementable-today form is a `Sometimes` that the degenerate regime was
entered, with the `Always` deferred until a counter exists."

What ships on day 1 is therefore `Sometimes(many cold subscribers in the active
region with an ingest stall)` — a reachability marker for a regime whose
consequence nobody asserts. #300 is OPEN, its mechanism is verified by code
reading (`segment.WalkActiveFS` takes no offset parameter; the block cache's
only call site is `decodeSealedBlock`), and its own OQ1 concedes the property's
"whole shape" depends on whether #300 gets fixed first. Antithesis does not
need to search for a bug that is already located and filed.

Suggested action: hold this property until #300 is fixed, then implement it as a
regression guard on the fix's counter. In the interim it is P3 at most, and the
`Sometimes` should be folded into `cold-replay-spans-compaction-rewrite`, which
needs the same precondition and already has an implementable assertion.

### F10. `cursor-policy-v1-clamps-v2-rejects` — nine of the ten boundary cases are already pinned by named unit tests, plus a fuzz target, plus a KILLED mutant.

This is the clearest over-investment in the catalog. Six `Always` assertions
against `internal/subscribe/cursor_test.go`:

| Catalog boundary case | Existing deterministic test |
|---|---|
| below-floor seq clamps on v1 | `TestResolveCursor_SeqBelowFloorClampsWhenV1`; `TestHandler_V1TooOldCursorClampsAndUpgrades` |
| below-floor seq 400s on v2 | `TestResolveCursor_SeqBelowFloorRejectedWhenRejectBelowFloor`; `TestHandler_V2TooOldCursorReturns400`; `TestPartB_StaleCursorSignal` |
| timestamp cursors clamp on **both** | `TestResolveCursor_TimeUSBelowFloorClampsEvenWhenRejectBelowFloor`; `TestResolveCursor_TimeUSOlderThanAllSegmentsClampsToFloor` |
| namespace splits exactly at 1e15 | `TestResolveCursor_TimeUSAtThresholdExactly` |
| future cursors go to live tip | `TestResolveCursor_FutureSeqDropsToLive`; `TestResolveCursor_FutureTimestampDropsToLive`; `TestResolveCursor_ZeroNextSeqDropsToLive` |
| cursor 0 replays everything | `TestResolveCursor_ZeroSeqFloorsToOne`; `TestResolveCursor_ZeroSeqClampsToFloor` |
| malformed / negative are 400s | `TestResolveCursor_NonNumericRejected`; `TestResolveCursor_NegativeRejected`; `TestHandler_RejectsInvalidCursor` |
| timestamp translates into a sealed segment | `TestResolveCursor_TimeUSTranslatesToSeq`; `TestResolveCursor_TimeUSNewerThanAllSegments` |
| lookback = 0 disables the clamp | `TestResolveCursor_ZeroLookbackDisablesClamp` |

Plus `FuzzResolveCursor` (`cursor_fuzz_test.go:15`) over the whole resolver, and
`m032_v2_below_floor_silent_clamp` KILLED (see F1).

`TestResolveCursor_ZeroLookbackDisablesClamp` also resolves this property's
OQ1 (`needs human input` about `JETSTREAM_CURSOR_LOOKBACK=0`): the
`Lookback <= 0` arm is deliberate, named, and pinned.

What remains genuinely Antithesis: the one clause about node throttling on the
path that does file I/O before the websocket upgrade, where an I/O fault must
produce 503 (retryable) not 400 (permanent) — and even the *classification* is
pinned by `TestResolveCursor_TranslateIOFaultIsResolveFailed`. What is not
pinned is whether real I/O pressure produces that classification on the real
path under load.

Suggested action: cut this property to that single clause, retitle it
(something like `cursor-io-fault-is-retryable-not-permanent`), and drop it from
P1 to P2. Alternatively drop it entirely; the residual risk is small and the
mutation gate covers the regression the catalog fears most.

### F11. `segment-generation-changes-under-active-download` and `ranged-download-never-splices-generations` — the load-bearing "nothing proves this loop has ever executed" claim is false.

`internal/client/segmentfetch_test.go:339`,
`TestFetchSegmentGenerationSwapRestartsCleanly`, does precisely what the
catalog says nothing does. Its own comment: "*After the first probe completes,
swap the file to generation B — simulating a compaction rewrite mid-download.
If-Range with the stale ETag then returns 200/416, which must trigger a clean
restart, never a splice of A-parts and B-parts.*" The assertion is stronger
than the catalog's proposed `Sometimes`: `require.Equal(t, genB, got, "after a
generation swap the client must deliver the NEW generation intact")`. Siblings
cover the adjacent hazards: `TestFetchSegmentContinuationWithoutETagIsRejected`
(a proxy that ignores If-Range, `:585-594`),
`TestFetchSegmentRangeIgnoring200MidBodyCutIsRetried`,
`TestFetchSegmentRangeIgnoring200DebitsAttemptBudget`,
`TestFetchSegmentSingleStreamResumesMidBody`,
`TestFetchSegmentResumeDribbleIsBounded`.

So the reachability property's entire stated purpose ("**nothing in the repo
proves that loop has ever executed**") is already satisfied, and its companion
safety property's claim ("with no test that drives the window", "cannot be
provoked by any means available to a `go test` harness") is true only of the
*server* side.

The residual, genuinely-uncovered question is server-side and narrow: whether
jetstream's own `getSegment` validator derivation
(`internal/xrpcapi/getsegment.go:65-90`) can, during a real compaction rename,
hand a resuming client a validator combination that permits a splice. The
property's own OQ1 names the specific mechanism — a **date-form** `If-Range`
bypasses ETag validation entirely, leaving 1s-granularity mtime — and that is
answerable by reading `http.ServeContent`, not by fault injection.

Suggested action: fold the two properties into one server-side property scoped
to the validator-derivation contract; correct both "Why It Matters" fields to
cite `TestFetchSegmentGenerationSwapRestartsCleanly`; drop
`segment-generation-changes-under-active-download` as a standalone entry (its
`Sometimes` will fire constantly under the mandated 5s compaction cadence, which
makes it a near-`Sometimes(true)` — the smell the reference explicitly calls
out).

### F12. `did-markers-bypass-collection-filter` (P0) — every clause has an end-to-end deterministic gate, and all four anti-vacuity `Sometimes` are blocked on a control plane that does not exist.

The catalog's claim is "**Both mechanisms have zero mutation coverage**", which
is about mutants, not tests. The tests:

- Clause (1) and (3) — DID gate before kind bypass, v2:
  `internal/subscribe/filter_test.go`
  `TestWants_DIDLevelEventsBypassCollectionFilter`,
  `TestWants_DIDLevelEventsDeliveredWithoutCollectionFilter`,
  `TestWants_IdentityRespectsDIDFilter`,
  `TestWants_BothFiltersMustMatchForCommits`; plus handler-level
  `TestHandler_DIDLevelEventsBypassCollectionFilter`,
  `TestHandler_Filter_IdentityBypassesCollectionFilter`,
  `TestHandler_Filter_IdentityRespectsDIDFilter`; plus `filter_fuzz_test.go`.
- Clause (2) — no `#sync` on v1: `TestHandler_SyncEventNotEmitted`,
  `TestHandler_V1ModeDoesNotEmitV2Fields`,
  `TestHandler_DefaultModeDoesNotEmitResyncReplacementRows`.
- Clause (4) — the sentinel/backfill mechanism, the one the catalog calls "a
  second independent mechanism" with no coverage:
  `internal/oracle/foldconvergence_gate_test.go:107`,
  `TestFoldConvergence_CollectionFilteredDIDTombstoneGap`. It writes two real
  sealed segments, serves the real archive HTTP surface, drives the **real
  collection-filtered thick client** end to end
  (`jetstream.Subscribe(..., WithCollections, WithBackfillOnly)`), and asserts
  `CheckFoldConvergence` against independent ground truth from
  `ObserveSegments`. Its own comment states the gate: "*A planner that fails to
  admit the sentinel (or a seal that fails to index it) regresses this to the
  original gap: seg 1 is never selected, the client folds to C-live, and
  CheckFoldConvergence diverges.*" Supported by
  `internal/manifest/plan_test.go` sentinel-selection tests (including
  `:138`, the DID-bloom-narrows-sentinel-selected-blocks case, which answers
  this property's OQ2), `internal/manifest/sentinel_stats_test.go`, and
  `segment/sentinel_test.go` (45 sentinel references).

Meanwhile the property's OQ1 is `(needs human input)` and states the blocker
plainly: "*Without an answer all four `Sometimes` are unreachable and the
property is decoration.*" A P0 whose anti-vacuity is admitted to be unreachable,
whose every clause has an existing end-to-end gate, and whose only cited
evidence of untestedness is mutant count, is the catalog's largest single
mis-priced item.

Suggested action: demote to P2 and rescope to what the existing gate cannot
reach — specifically the mid-batch `filterPtr.Load()` swap during
`options_update` interleaving with marker delivery (that *is* an interleaving
Antithesis explores and no test covers), and the fail-open behaviour on
legacy-generation segments named in OQ3 (`plan.go:370-373`). Drop the four
`Always` clauses that duplicate existing gates.

### F13. `v2-zstd-negotiation-never-undecodable` — three of four clauses are already pinned, including the exact `AlwaysOrUnreachable` the catalog proposes.

`internal/subscribe/handler_v2_compression_test.go`:

- "an unknown or retired ID is refused pre-upgrade with a 400" →
  `TestHandlerV2_RejectsUnknownDictionaryID` (`:88`),
  `TestHandlerV2_RejectsMalformedDictionaryID` (`:108`),
  `TestHandlerV2_RejectsLegacyZstdOptIns` (`:127`).
- "permessage-deflate is never negotiated on v2", proposed as
  `AlwaysOrUnreachable` → `TestHandlerV2_NeverNegotiatesDeflate` (`:155`), with
  the v1 counterpart `TestHandlerV1_StillNegotiatesDeflate` (`:187`) and
  `TestHandlerV1_IgnoresZstdDictionaryParam` (`:220`). This also answers OQ3
  ("Does the v2 handshake response **omit** the deflate extension rather than
  echoing it? Needs one raw-client confirmation") — that confirmation exists.
- "every BINARY frame decodes under the negotiated dictionary" →
  `TestHandlerV2_ZstdDictionaryParam_DeliversV2DictFrames` (`:44`), plus
  `compress_test.go` `TestCompressFrameV2_RoundTripsWithV2Dictionary`,
  `TestCompressFrame_RequiresDictionaryToDecode`,
  `TestZstdDictionaryV2_EmbedAndID`.

What is left is only the rotation/`refreshDict` recovery arms — which require
building and running two jetstream images with different embedded dictionaries
(the property's own OQ1, `needs human input`). That is a real build and registry
cost for a code path that is 25 lines and whose failure mode ("shed compression
and continue uncompressed") the client already treats as recoverable.

Suggested action: demote to P2 and rescope to the CPU-throttle arm, which is
genuinely Antithesis and cheap: `encoderPool.get()` blocking at
`min(GOMAXPROCS,32)` busy encoders under throttling, tripping the 5s
`frameWriteTimeout` and surfacing as connection churn. Defer the two-image
rotation work to a later pass and record it as a build dependency in the
preconditions table (F4d).

### F14. `witnessed-at-monotonic-under-concurrent-ingest` — the violation is a known, deterministically reproducible fact, not a search result, and without clock faults the assertion certifies the opposite.

Two halves, and they have opposite fit verdicts.

The `/subscribe-v2` half — `Always(time_us non-decreasing as seq increases)` —
is not a search property. `witnessed_at` is stamped from `c.cfg.now()` at
`internal/ingest/live/consumer.go:576`; `now` is an injectable
`func() time.Time` (`internal/ingest/live/config.go:174`, defaulted at `:214`)
and is *already driven in tests* (`consumer_test.go:180`, `:211`). A 20-line
deterministic test that returns a decreasing clock proves the violation
immediately, because — as the catalog itself establishes — nothing compares the
stamp to the previous event's. Antithesis will report exactly that, once, in
the first backward jump. Confirming a code-read conclusion is the lowest-value
thing a search platform can do, and it costs a scarce clock-fault dependency.

Conversely, if clock faults are *off*, this `Always` evaluates on every frame
and passes — producing a green result for a `specs/invariants.md` rule the code
demonstrably does not enforce. See F4a.

The SUT-side half is the valuable one, and it is a *code change*, not an
assertion: a `validateSegmentWitnessedAtMonotonicity` analogue of the existing
`validateSegmentSeqMonotonicity` (confirmed present at
`internal/manifest/manifest.go:232`, with no witnessed-at counterpart anywhere
in `internal/manifest` or `segment` — the only witnessed-at handling is
min/max bookkeeping at `manifest.go:397-398, 439-443, 491-492, 552-553`). Three
`sort.Search` call sites depend on the ordering; sealed segments are immutable.

Suggested action: split. (i) File the deterministic backward-clock test and the
manifest ratchet as repo work, not Antithesis work — this is the honest
outcome and the catalog's "Why It Matters" already contains the whole argument.
(ii) Keep as an Antithesis property only the *downstream consequence*: that a
forward jump larger than `--cursor-lookback` makes `LookbackFloor` clamp to the
newest segment and silently skip all history (the fleet-wide arm shared with
`cutover-seam-monotonic-and-gapless`), which is a serve-path behaviour under a
system-wide clock move and is not deterministically reproducible from a unit
test. (iii) Remove this property from the clock row's "entirely" designation
once split.

### F15. `bounded-shutdown-with-wedged-subsystem` — #316's mechanism is structurally unreachable in the Antithesis topology, and the assertion is vacuous under crash-kill.

Primary evidence read (`gh api repos/:owner/:repo/issues/316`). The issue is
titled "**oracle**: bound steady-phase strict-memory crashpoint shutdown". Body:
"the short suite timed out after 10 minutes in
`TestOracle_PowerLossCrashPointsStrictMem/after-steady-phase-before-steady-run`.
The case reaches simulator bootstrap, then blocks in `jetstreamd.Runtime.Run`
waiting for its errgroup **instead of firing or completing the injected
steady-phase crashpoint**."

The trigger is an injected crashpoint failing to fire under the strict-memory
VFS. Neither ingredient exists in the planned topology: the production image
runs a real filesystem, and `internal/crashpoint/crashpoint.go:1-3` states
"*Production code wires a nil Injector, so checkpoints are no-ops outside
deterministic oracle/recovery tests.*" So the #316 mechanism cannot occur in
the Antithesis environment. The catalog's claim that "#316 (OPEN) is **direct
evidence** `Runtime.Run` blocks in `errgroup.Wait` indefinitely" over-generalises
a harness-specific hang into a production shutdown defect; the property's own
OQ1 concedes the blocked component "is not named in the issue and no failure-diary
entry exists yet".

Layered on top: even with graceful termination enabled, Antithesis chooses
graceful-vs-crash-kill, and a crash-kill satisfies `Always(exit_latency <=
budget)` trivially with no way for an external observer to tell the variants
apart (F4a). And OQ2 concedes the property may be "nearly vacuous — a SIGKILL
satisfies it" if hard-kill is the accepted end state.

Suggested action: keep the property but reframe it entirely on **#299** (a real
production 10h34m ingest wedge with no timeout around either enclosing
`g.Wait()` — `steady.go:139`, `runtime.go:686`), drop the #316 regression-target
framing, and make the SUT-side per-`goroutineRoot` exit-latency observation a
stated prerequisite rather than a preference. Demote from P1 until that
instrumentation is agreed, since without it the assertion cannot distinguish a
vacuous pass from a real one.

### F16. `shared-writer-multi-producer-seq-integrity` (P0) — its workload-observable clauses duplicate existing coverage; its Antithesis-unique value is entirely in the day-2 SUT-side tripwires.

The two `Always` clauses (seq uniqueness + strict monotonicity across segments;
per-DID seq ascent + rev non-regression) are explicitly "reusing
`internal/oracle/invariants.go`" — i.e. checkers the oracle already runs on
every tier. On the concurrency side, `TestAsyncFlush_ConcurrentProducersRotateWithoutSeqCorruption`
(`internal/ingest/writer_test.go:2403`) and `TestWriter_Swarm`
(`writer_swarm_test.go:24`, randomised block size, segment size, append count,
and async worker count) already drive concurrent producers against the shared
writer and assert seq integrity.

What Antithesis uniquely adds is the nine `Unreachable` tripwires — and all nine
are SUT-side, so on day 1 they exist only as process-exit-plus-log-marker
detections (F4e). The `Sometimes("one block contains both `KindCreateResync`
and live commit rows")` and `Sometimes("a `ForceRotate` sealed a segment a
retry worker had just appended to")` are likewise SUT-side-only ("invisible from
outside").

Suggested action: keep at P0 — the #244 mechanism is validated and the seam is
real — but state plainly in the Invariant row that the property's discriminating
power requires the day-2 instrumented image, and that the day-1 form reduces to
"the container never exits with `panic in runtime goroutine`", i.e. a special
case of F5. Otherwise a day-1 green on this property will be read as coverage of
the #244 seam when it is not.

### F17. `advertised-segment-always-servable` (P1 → should be P0) — Antithesis's value is underestimated, and one of its blocking Open Questions is answerable from the code.

This is the best fit-to-cost ratio in the catalog and it is priced below four
properties that duplicate existing tests.

- Zero SUT changes, zero SDK, zero control plane. Two existing public XRPC
  endpoints and a `Range: bytes=0-0` probe.
- The fault it needs — **node CPU throttling** — is on by default. No tenant
  negotiation.
- The window is genuinely unreachable deterministically. The existing tests
  (`TestGetSegment_DeletedFileRace`, `TestGetSegment_NotFoundErrorName`,
  `TestGetBlock_FileDeletedAfterManifestLookupReturns500`) inject a *file
  deletion* to reach the 500/404 arms; none drives the real
  `rename(2)` → `Manifest.OnSegmentCompacted` window, which is microseconds on
  warm local disk and stretches to seconds under throttling.
- The server itself labels all three 500 paths as defects in situ
  (`getsegment.go:50-51` "*a real inconsistency (rotation/deletion race).
  Surface it loudly*"), so the verdict needs no maintainer arbitration — unlike
  four other properties in the catalog.
- The 404 arm has real product weight: `SegmentNotFound` is a declared lexicon
  error clients match on, so an authoritative-looking 404 becomes a silent hole.

Its OQ2 ("whether `getSegment` and `listSegments` are both gated [by
`withReady`], and whether they can disagree") is answerable now:
`internal/xrpcapi/server.go:83-91` wraps `getSegment`, `getBlock`,
`listSegments`, and `planBackfill` all in `withReady(cfg.Ready, ...)` — the same
`ReadyFunc`. They cannot disagree about readiness, so no 503 carve-out beyond
the shared gate is needed, and the property is slightly stronger than stated.

Suggested action: promote to P0 and make it the first property implemented.

### F18. `cutover-completes-under-upstream-disruption` (P1 → should be P0) — Antithesis's value is underestimated; it is the only property reaching a seam the existing harness structurally cannot.

The existing harness reaches cutover only quiesced. `BarrierBeforeCutover`
exists to remove the race, and `deployment-topology.md` §Do not port explicitly
refuses to bring it across ("*Porting it would make cutover less adversarial in
the one environment built to be adversarial*"). `SetSubscribeReposDisconnectSchedule`
fires at a deterministic per-connection frame count, so it can never land at the
moment cutover is deciding. Cutover is where #262, #111, #112, #115 and #173
lived.

Everything it needs is already present: four existing process-lifetime counters,
no SUT changes, no clock faults, no termination faults, and the two-container
split the topology already commits to (this property is the topology's own
stated justification for that split). It is priced P1 while
`did-markers-bypass-collection-filter` — whose every clause has an end-to-end
gate and whose anti-vacuity is admitted unreachable — is P0.

Suggested action: promote to P0. Also resolve its OQ1 by having the workload
record the disruption from its own side rather than relying on process-lifetime
counters, which the OQ already identifies as reset-on-restart.

### F19. `subscriber-seq-content-stable-across-restart` (P0) — the `Always` commits to a guarantee the catalog says may not be a guarantee.

The property's OQ1 is `(needs human input)` and states: "Docs claim
at-least-once, inclusive cursors, and instance-local seqs, and say seq values do
not transfer across *instances* — never across restarts." If the maintainer
answers "not intended", `Always("a delivered seq is never rebound")` produces a
permanent red for documented-and-accepted behaviour — structurally the same
error as an `Unreachable` on a by-design state (F7).

The second `Always` ("a full replay from `cursor=0` folds to the same
materialized state as the subscriber's live-tail fold") is a `Compare`-style
fold assertion, and `deployment-topology.md` states the rule for those: "*it
means `Compare`-based assertions must be gated on a quiet period or an
`eventually_` command, not asserted continuously.*" This one is not so gated.

Suggested action: split into (a) `Always` on the durable-archive claim, which is
uncontested; (b) `Reachable`/`Sometimes` on the rebinding window (post-restart
`nextSeq` below a previously delivered seq, and a retry `AppendBatch` reoccupying
a delivered seq) — which documents the exposure without asserting a verdict the
maintainer has not given; and gate (a)'s fold form behind
`ANTITHESIS_STOP_FAULTS` or `eventually_`.

### F20. `ingest-keeps-pace-with-firehose` — a better observable already exists, which removes the property's clock-fault conflict and resolves its OQ1.

The Invariant proposes computing `tip_lag` "*workload-side by comparing the
newest `/subscribe-v2` frame's `time_us`/`rev` TID against the simulator's own
firehose tip*", and OQ1 flags the consequence: "*the fallback ... conflates lag
with clock skew — and this property must then never run concurrently with clock
faults.*"

`internal/ingest/live/metrics.go:27` already exports an `UpstreamCursor` gauge
(`jetstream_livestream_upstream_cursor`). Comparing that against
`GET /_oracle/firehose-tip` (which `deployment-topology.md` confirms already
exists at `internal/simulator/http/firehose_tip.go` and needs only mounting)
gives lag **in relay-seq space** with no clock term at all. `LastSeenUpstreamEventTimestamp`
(`:28`) is the "one existing freshness gauge" the catalog correctly says cannot
detect #289 — but `UpstreamCursor` is a different gauge and is the right one.

Suggested action: change the invariant to
`Always(firehose_tip_seq - jetstream_livestream_upstream_cursor <= D_seqs)`,
delete the clock-fault exclusion, and resolve OQ1 and OQ2's "clock skew" clause.
The proposed `jetstream_livestream_tip_lag_seconds` SUT gauge becomes a nice-to-
have rather than a prerequisite. This raises the property's day-1 implementability
without changing its P0 standing, which is correct — #289 was unreachable by
every existing tier.

### F21. `async-backfill-flush-pipeline-crash-safety` — three of its four clauses are already covered deterministically; only the crash clause is new.

The catalog's claim is carefully worded ("no **end-to-end, crash, or power-loss**
test in the repo exercises it") and that part is true — no oracle file sets
`AsyncFlushWorkers`. But the property asserts four things, and three are pinned:

- The rotation bound (#132's regression) → `TestAppendBatch_AsyncFlushRotatesWhenFullIncludingPendingRows`
  (`internal/ingest/writer_test.go:2313`).
- Concurrent producers on the async path preserving seq →
  `TestAsyncFlush_ConcurrentProducersRotateWithoutSeqCorruption` (`:2403`).
- The reorder-buffer/drain-durability prefix argument →
  `TestDrainDurability_AsyncCommitsHookWithoutPendingEvents` (`:1610`),
  `TestDrainDurability_AsyncFlushesPendingEventsBeforeForcedHook` (`:1653`),
  `TestWriter_DurableBatchAsyncCloseRunsAfterPendingEvents` (`:1792`),
  `TestWriter_AsyncSealActiveAndCloseRunsDurableBatchHookAfterPendingEvents` (`:1836`),
  `TestAppendBatch_AsyncFlushRunsDurableBatchHook` (`:2247`).
- Reopen-after-clean-close with randomised async worker counts →
  `TestWriter_Swarm` (`writer_swarm_test.go:65`: `cfg.AsyncFlushWorkers = 1 + rng.IntN(4)`
  in half of iterations, with the comment "*The reopen invariant below then
  fuzzes async rotation crash-safety across randomized block/segment sizes for
  free*").

Also: `Sometimes(segments_rotated_total > 0 under sustained backfill)` is
effectively `Sometimes(true)` once traffic is raised — the reference calls that a
smell and says use `Reachable`.

Suggested action: keep P0 (the crash-mid-pipeline durability argument is
genuinely untested and the path is the production default) but narrow the
Invariant to the crash clause plus the async-path durable-order check that F2
shows is missing from the recorder; drop the rotation-bound and
concurrent-producer clauses; change the rotation `Sometimes` to `Reachable`.
The property's own OQ1 identifies a one-line fix (`os.Stat` →
`statFS(w.cfg.FS, path)` at `async_flush.go:168`) that would let the existing
strict-FS power-loss tier cover this cheaply — that fix is a better first move
than an Antithesis property, and the catalog says so.

### F22. `compaction-watermark-is-honest` (P0) — largely a port of existing always-on oracle checkers, which the catalog should say rather than framing over-drop as an open gap.

The over-drop half is already wired and always-on:
`internal/oracle/harness_test.go:181` constructs `compactionOverDropRecorder`,
`:281`/`:287` hook `ObserveBefore(targetWatermark)` / `ObserveAfter(result)`
around **every** compaction pass, and `:543` asserts. Rule 2 of
`checkDurableOrder` (F2) covers the "watermark never advances past an incomplete
rewrite" clause. Two dedicated crashpoints exist for the remaining clauses —
`AfterCompactionRewriteBeforeWatermark` and `AfterCompactionChunkWatermark`
(`internal/crashpoint/crashpoint.go:64-71`) — and are driven by
`restart_crash_chain_test.go:273`, `restart_predicate_kill_test.go:52`,
`compact_deletes_test.go:227,419`, and `powerloss_strictfs_test.go:50-51`. The
catalog's proposed `Reachable` ("at least one segment rewritten on disk while
`compaction/seq` still lags") is literally
`AfterCompactionRewriteBeforeWatermark`.

The catalog's statement that over-drop "*was invisible to every wired oracle tier
as of the 2026-06-20 report and is now covered only for seeded scenarios*" is
honest but the "as of" date does the work; a reader will take away "uncovered".

Suggested action: keep P0 — real-timing crash points anywhere in the chunk
loop, 8 concurrent rewrite workers, and clock jitter on the pass timer are all
genuinely beyond the two named crashpoints — but reframe as "port the two
always-on recorders into the container and let Antithesis choose the crash
points", and add the missing graceful-termination dependency for the
interrupted-pass `Sometimes` (F4c).

### F23. `upstream-fault-never-exits-the-daemon` (P0) — the workload-observable half is a smoke test; the sharp half is SUT-side and the target function has zero tests.

`isLocalRetryError` (`internal/ingest/backfill/retry.go:490`) has exactly one
call site (`:313`) and **zero tests** — confirmed by grep across the repo. That
is a genuine gap, and it is a pure `func(error) bool`: a table-driven unit test
would fully pin the classification. What a unit test cannot answer is the
property's actual crux, which its own OQ1 names: whether an upstream-controlled
string can reach one of the four English fragments through the error-wrapping
chain. That is a reachability question over a wrapping graph — answerable by
code reading or by a fuzz target over the wrapping path, and *approximable* by
Antithesis only insofar as the platform generates many differently-shaped
library error messages.

The day-1 `Always(process alive)` across an upstream-only fault window is a
smoke test: it will pass unless something is badly wrong, and it does not
distinguish "classified correctly" from "never exercised" — which the catalog
concedes ("**SUT-side is much stronger and cheap**").

Suggested action: keep P0 but restate the value honestly — the property is
worth running because the fatal/transient boundary is decided by substring
matching and has no tests, not because `Always(process alive)` is a strong
assertion. Ask for the SUT-side `Reachable` on the local-error branch as a
prerequisite, and generalise the liveness half into F5's catalog-wide no-crash
property so it covers non-upstream faults too.

---

## Per-property fit verdicts

"Duplicate" = a deterministic test or KILLED mutant already establishes the
clause. "Unique" = the state needs fault-injection search.

| Property | P | Fit verdict | Finding |
|---|---|---|---|
| `durable-metadata-never-ahead-of-segment-data` | P0 | Half duplicate (ordering asserted always-on), half unique (`Open` reconciliation, async path) | F2, F4a |
| `async-backfill-flush-pipeline-crash-safety` | P0 | 3 of 4 clauses duplicate; crash clause unique | F21, F4b, F4c |
| `resync-tombstone-never-outlives-its-replacement-set` | P0 | Unique (multi-batch crash window) but config-gated to vacuity | F4b, F4f |
| `subscriber-seq-content-stable-across-restart` | P0 | Unique; `Always` commits to a contested guarantee | F19, F4a |
| `shared-writer-multi-producer-seq-integrity` | P0 | Workload clauses duplicate; unique value is day-2 only | F16, F4e |
| `compaction-watermark-is-honest` | P0 | Port of always-on recorders + unique crash timing | F22, F4c |
| `v2-replay-covers-retained-events` | P0 | Unique (rotation-seam interleaving); SUT-side clauses day-2 | F4e; note `replay_floor_test.go` covers the seam deterministically at unit level |
| `backfill-loss-is-never-silent` | P0 | Unique (client↔jetstream faults) but implication weakened by mandated compaction cadence | F6 |
| `cutover-seam-monotonic-and-gapless` | P1 | `Unreachable` fires by design; anti-vacuity duplicates Part B tier | F7 |
| `did-markers-bypass-collection-filter` | P0 | Duplicate at every layer; anti-vacuity unreachable | F12 |
| `cursor-policy-v1-clamps-v2-rejects` | P1 | 9 of 10 cases duplicate + fuzz + KILLED mutant | F10 |
| `v2-zstd-negotiation-never-undecodable` | P1 | 3 of 4 clauses duplicate; remainder needs a second image | F13 |
| `ranged-download-never-splices-generations` | P1 | Client side duplicate; server validator contract unique and narrow | F11 |
| `advertised-segment-always-servable` | P1 | **Unique, cheapest in catalog — underpriced** | F17 |
| `ingest-watermark-bounded-progress` | P0 | Unique; correctly priced | — |
| `ingest-keeps-pace-with-firehose` | P0 | Unique; better observable available | F20 |
| `compaction-progress-and-tombstone-bound` | P1 | Unique; assertion type undecided | F3 |
| `bounded-shutdown-with-wedged-subsystem` | P1 | #316 unreachable in topology; vacuous under crash-kill | F15, F4a |
| `upstream-fault-never-exits-the-daemon` | P0 | Target function untested; day-1 assertion is a smoke test | F23, F5 |
| `shed-subscriber-resumes-without-loss` | P1 | Arm 1 unique; arm 2 unit-testable; counter unusable as `Always(==0)` | F8 |
| `cold-read-bounded-work-per-batch` | P2 | Known open bug; `Always` not implementable | F9, F3 |
| `witnessed-at-monotonic-under-concurrent-ingest` | P1 | Violation deterministically provable; vacuous pass without clock faults | F14, F4a |
| `cold-replay-spans-compaction-rewrite` | P2 | Unique; correctly priced | — |
| `segment-generation-changes-under-active-download` | P2 | Duplicate (`TestFetchSegmentGenerationSwapRestartsCleanly`); near-`Sometimes(true)` under mandated compaction | F11, F6 |
| `cutover-completes-under-upstream-disruption` | P1 | **Unique — structurally unreachable in existing harness; underpriced** | F18 |

---

## Passes

- **The single-node framing is right and consistently applied.** No property
  assumes replication, quorum, or leader election; replica count 1 is justified
  from `docs/README.md` §6 (replication DROPPED). No wasted distributed-systems
  properties.
- **Liveness cluster is well-matched to the platform.** All four use
  `ANTITHESIS_STOP_FAULTS` mid-run rather than `eventually_`, with the reason
  stated correctly (#299 recurred within one run, so a terminal branch samples
  once). Each pairs its `Always` with an anti-vacuity `Sometimes` proving the
  degraded regime was entered. This is the strongest-fitting category in the
  catalog and #289/#299 were, as claimed, unreachable by any existing tier.
- **Anti-vacuity discipline is unusually good for a first catalog.** Almost
  every `Always` has a named partner `Sometimes`, and several properties
  explicitly state that the `Always` is worthless without it
  (`backfill-loss-is-never-silent`, `did-markers-*`,
  `ranged-download-never-splices-generations`). That is the right instinct; F4 is
  about the table not carrying it through, not about the properties lacking it.
- **`Sometimes` conditions are semantic, not positional.** Checked all of them
  for `Sometimes(true)` smell: only two are near-trivial
  (`async-backfill`'s rotation counter, F21; `segment-generation-changes`'s
  ETag-differs under mandated 5s compaction, F11). The rest describe genuine
  states ("one block contains both `KindCreateResync` and live commit rows",
  "a pass is interrupted mid-chunk and the watermark does not advance",
  "consumer shed compression and continued uncompressed for its lifetime").
- **No `Sometimes` requires astronomically unlikely timing.** The candidate I
  expected to fail this test —
  `subscriber-seq-content-stable-across-restart`'s "post-restart `nextSeq`
  strictly below the highest seq previously delivered" — is in fact easy: the
  readable log serves `[baseSeq, tipSeq)` without consulting `l.durable`, so up
  to 4096 non-durable events are deliverable and the window is open on every
  crash-kill.
- **`AlwaysOrUnreachable` is used correctly where used.** All three instances
  (`cutover-seam`'s second-cutover monotonicity, `v2-zstd`'s deflate clause,
  `resync-tombstone`'s SUT-side `handleRepo` check) are on genuinely optional
  paths where "never executed" is acceptable.
- **The `Always`-vs-`AlwaysOrUnreachable` reasoning is explicit and mostly
  right.** Several properties justify `Always` by "the workload performs at
  least one pass per cycle, so never-encountered would itself be a harness bug"
  — that is sound reasoning and worth keeping.
- **Category 3 and 6 target areas the harness genuinely cannot reach**, and the
  reasons given are verifiable (the event-log tier normalises by upstream relay
  cursor and is therefore restart-tolerant, which does hide per-subscriber
  seq-keyed holes; `client_observer_test.go:150-156` does assert
  `downloadErrs == 0` because faults target the upstream path only).
- **The catalog does not build on the two rejected issues.** #57
  (maintainer-called hallucination) and #318 (feature proposal) are named as
  rejected in the frontmatter and no property depends on either. Verified #57 is
  absent from every property's evidence except as a counter-example.

---

## Uncertainties

- **Whether the residual server-side splice risk in F11 is real** depends on
  `http.ServeContent`'s behaviour when `If-Range` carries a date form and mtime
  matches at 1s granularity. I did not read the Go stdlib source for this. If
  ServeContent honours a date-form `If-Range` against a 1s-granularity mtime,
  the folded property in F11 has teeth; if not, the guarantee is stronger than
  stated and both properties can be dropped outright.
- **Whether `resume <= cursor` is genuinely the normal first-connect outcome
  under a seconds-scale lookback** (F7) I established from reading
  `engine.go:678-686` and the property's own partial investigation of
  `LastSeq()`'s fallback. I did not run the Part B tier with a squeezed lookback
  to observe five consecutive stalls empirically. The finding stands as "the
  `Unreachable` is not defensible given the stated uncertainty", which is
  independent of the empirical answer.
- **Whether the day-1 no-SDK plan can observe the nine panic tripwires reliably**
  depends on whether a `goroutineRoot` re-panic actually produces a non-zero
  container exit in the distroless image under Antithesis, and whether stderr
  from a distroless container reaches the log viewer. I did not verify either;
  `existing-assertions.md` asserts the log marker is watchable but no container
  run was done.
- **The exact vacuity behaviour of `Always` when its enclosing code never runs**
  is an Antithesis platform detail I reasoned about from the assertion semantics
  in `references/property-catalog.md` rather than from platform docs. Specifically:
  I treat "the assertion site executes and the condition is true" as a reported
  PASS, which is what makes F4a's "reports PASS" claim load-bearing. If the
  platform instead reports such properties as unfound/not-evaluated, F4a
  softens from "worse than absent" to "as the catalog says".
- **Whether `internal/oracle`'s always-on recorders survive the port to a
  container** (F2, F22) I could not assess from this lens. `durableOrderRecorder`
  needs `vfs.WithLogging` wrapping the SUT's own FS and a `StoreFaultInjector`
  hook — both are in-process seams. If they cannot be reached from a separate
  workload container, the "already covered" weight of F2/F22 shifts back toward
  the properties, because Antithesis would then be re-establishing coverage the
  container topology loses. This is Implementability's territory but it changes
  my two largest duplicate-coverage findings, so it should be checked.
- **Whether the maintainer considers #300 in scope for a fix** determines
  whether F9's recommendation (hold `cold-read-bounded-work-per-batch`) or the
  catalog's own OQ1 framing is right. Unresolvable here.
