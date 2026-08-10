---
sut_path: /home/exedev/jetstream
commit: 463d7df (branch antithesis-dst, stage-4 merged-workload changes uncommitted on top)
updated: 2026-08-10
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: User opted in to the issue tracker. Used to source and validate regression-target properties. Every issue-derived property cites primary evidence (mechanism in code, fix commit, attached logs/profiles), not the issue's description. Two issues were checked and rejected as non-defects — #57 (maintainer-confirmed oracle hallucination) and #318 (feature proposal) — and no property is built on either.
---

# Property catalog — jetstream

34 active properties in 11 categories (35 catalogued, 1 dropped at interview). Read `sut-analysis.md` first for the system model
and `deployment-topology.md` for the container plan and the configuration these
properties assume. **Post-evaluation and post-interview.** `evaluation/synthesis.md` records the 18
refinements, 6 gaps filled, and the bias escalated. `open-questions.md` then records a
21-question maintainer interview that **supersedes parts of this catalog** — where the
two disagree, the interview wins. Its structural effects: one property dropped (Q18),
one merged earlier, category 8 dissolved into concurrency (Q10), **six properties now
ship expected-to-fail**, and the fault menu narrowed (Q1/Q7).

**Priority key.** P0 = data loss or process death on the critical path, with
validated bug history. P1 = correctness or progress on a real product path,
weaker or no prior incident. P2 = reachability/anti-vacuity, or a boundary case
whose blast radius is contained.

**Preconditions.** Several properties report a PASS rather than failing when a
required fault, config value, or workload capability is absent. That is worse
than an absent property, because a vacuous pass reads as coverage. See
"Preconditions and vacuity" at the end — read it before trusting any green run.

**SUT-side assertions are available (Q2).** The earlier day-1/day-2 split is retired:
the SDK is approved behind a paradedb-style `internal/dst` build-tag wrapper
(`dst_enabled.go` / `dst_stub.go`), so every `Unreachable` and `Reachable` in this
catalog is implementable, and coverage-guided exploration plus thread-pausing faults
become available. **Status: `internal/dst` does not exist in the repo yet and the SDK is
absent from `go.mod` — Q2 is a decision, not a landed change.** Production code calls `dst.Always(...)` and never
imports the SDK directly; the default build is byte-for-byte what ships today.

**Expected-to-fail assertions.** **Four** assert a documented guarantee the code does not
enforce and are expected to go **red** on current code — that failing run is the
deliverable, and each becomes the regression guard after its fix:

1. `subscriber-seq-content-stable-across-restart` (Q9) — fix is seq leasing.
2. `witnessed-at-monotonic-under-concurrent-ingest` (Q10) — fix is a one-line
   `appendLocked` ratchet. Needs **zero faults**.
3. `hello-gated-cursor-never-resumes-below-floor`'s **v2-policy clause** (Q12) — the
   no-hole clause in the same property is expected to pass.
4. `no-unexplained-daemon-exit`'s **"logged the panic marker ⇒ nonzero exit"** clause
   (Q15) — measured 133/150 exiting 0.

Do **not** treat a red run on these as a harness bug.

**Where a mutation-campaign count is cited** as evidence that an area is
under-tested, treat it as an *attention signal, not a measurement*. The campaign
driver stops at the first killing tier, one recorded campaign result was proved
vacuous at the end-to-end tier, and 8 of 51 mutant ids are retired — so
"43/43 KILLED" is a curated set. See `evaluation/synthesis.md` §B1.

## Category index

| Category | Properties | Why this area |
|---|---|---|
| 1. Durability and crash recovery | 4 | The fsync-before-pebble invariant is the system's load-bearing rule; #262 proved a crash here erases records permanently |
| 2. Concurrency and compaction integrity | 2 | Five callers share one writer (#244); compaction is the terminal amplifier in 4 of 8 worst data-loss bugs (#156) |
| 3. Read correctness and client protocol | 4 | The product is replay. Oracle report §10 names a serving/client-path data-loss bug as the most likely escape today |
| 4. Protocol and version compatibility | 2 | Two deliberately contradictory cursor contracts behind one parameter; v2's only compression is dict-negotiated |
| 5. Archive egress integrity | 2 | `internal/xrpcapi`: 1,117 LOC, zero recorded defects ever, public CDN-facing path, zero mutants |
| 6. Liveness and progress | 4 | #289 and #299 were real multi-hour production outages that no seed sweep or fault tier could reach |
| 7. Degradation and resource boundaries | 3 | The messy states between fully-up and fully-down, including the repo's loudest claimed guarantee |
| 8. ~~Clock sensitivity~~ → folded into concurrency (Q10) | 1 | A documented invariant with zero enforcement, and sealed segments bake a violation in forever |
| 9. Reachability and anti-vacuity | 2 | Closes the gap oracle report §8.3 names by name and verifiably never implemented |
| 10. Absolute fidelity to upstream | 2 (1 dropped) | **Added by evaluation.** Every other property is *relative* — differential, self-consistency, or threshold. Nothing asserted fidelity to what upstream actually published |
| 11. Operator-triggered archive mutation | 3 | **Added by evaluation.** The timestamp-import subsystem is the only path besides compaction that mutates a sealed segment in place, and it has zero properties and zero mutants |

Plus 5 properties added by evaluation into existing categories:
`revless-marker-replay-protection-survives-crash` (cat. 1),
`hello-gated-cursor-never-resumes-below-floor` (cat. 3),
`readiness-gate-consistent-across-phase-regression` (cat. 5),
`consumer-isolation-under-pathological-peer` (cat. 7), and
`no-unexplained-daemon-exit` (cat. 7).

---

## 1. Durability and crash recovery

The fsync-then-commit ordering and the recovery paths that depend on it. Every
property here is about state that survives — or fails to survive — process death
against a real filesystem.

### durable-metadata-never-ahead-of-segment-data — Metadata never describes events that are not durable

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | After any crash and restart, no durable metadata value (`seq/next`, `relay/cursor`, syncstate ratchets) describes an event that is not present in durable segment bytes. |
| **Invariant** | `Always` at `ingest.Open` (`internal/ingest/writer.go:~203`) on `!foundEvents \|\| pebbleSeq <= maxSeq+1` — the two numbers the reconcile already computes. `Always` rather than `AlwaysOrUnreachable` because `Open` runs on every process start including the fresh-dir case, so the check is never unreached. **This one clause is the property's genuinely-new coverage; it is also the minimum-viable clause.** Evaluation narrowed the rest: the fsync-before-commit *ordering* is already asserted continuously, on a real filesystem, on every oracle run, by an always-on `durableOrderRecorder` wrapping `vfs.Default` (`harness_test.go:172-173,294,544`) whose `checkDurableOrder` carries its own anti-vacuity guard — so the ordering arm is a port, not new coverage, and its value here is real timing plus unenumerated crash points. The second clause (persisted `relay/cursor` vs. max `UpstreamRelayCursor` in the archive) is **not implementable by any observer** — `segment/event.go:70-74` states that column "is not on any subscriber wire and the current segment block format does not persist it" — so it is withdrawn. Assertion messages must name `cfg.SeqKey`; the same code runs for `BootstrapSeqKey` and `SteadySeqKey`. **Required `Sometimes`**: a restart observed segment data behind the last pre-crash flush — without it this property can be vacuous *even with node termination enabled*, because whether Antithesis discards non-durable filesystem state is an unconfirmed platform assumption (`faults.md` says "may lose"; the topology says "non-deterministic"). |
| **Antithesis Angle** | Crash-kill inside the window between `segment.Writer.flushLocked`'s fsync and `Store.Commit(b, SyncWrites)` — entered once per 4096 events, so constantly. CPU throttle and node hang widen it; graceful shutdown never samples inside it because the commit uses `context.WithoutCancel` (`writer.go:883`). The existing power-loss tier can only crash at named crashpoints on a modelled `vfs.MemFS`; Antithesis crashes anywhere on a real filesystem. |
| **Why It Matters** | This is *the* invariant `docs/README.md` §3.5 and `specs/invariants.md` are built on. Violation means a permanent seq hole and a `relay/cursor` that resumes the firehose past events never archived — unrecoverable loss with no metric. `ingest.Open` today repairs the benign direction and **silently accepts the violating one**: no assertion, no error, no metric. That specific silent acceptance is the highest-value single instrumentation point found in the codebase; the surrounding ordering guarantee is already covered (see Invariant). |

**Open Questions:**

- What should the system *do* when `pebbleSeq > maxSeq+1`? `specs/invariants.md` argues fatal; `Open` currently proceeds. Decides whether this is also a proposed behaviour change.
- Can `relay/cursor` legitimately exceed the max archived `UpstreamRelayCursor` because the verifier's `DropError` path advances the watermark past shed events? `(partial: consumer.go:~527 documents this as permanent by-design local loss, so the cursor clause must exclude those seqs via the drop counter)`
- Is `ingest.Open` the intended sole chokepoint for `seq/next` writes outside the durable batch? `saveNextSeq` has one caller today but nothing enforces it.

### async-backfill-flush-pipeline-crash-safety — The production-default async writer bounds segment size and survives crashes

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Reachability |
| **Property** | With the async flush pipeline enabled (the production default, 4 workers), segments rotate at `MaxSegmentBytes` within one batch of overshoot, no prepared block is dropped, and a crash mid-pipeline leaves `seq/next` no further ahead than one block. |
| **Invariant** | `Always` in `rotateIfFull`/`commitAsyncFlush` after the re-stat: `activeBytes <= MaxSegmentBytes + oneBatchBytes`. `Always` on the post-restart seq check, tagged distinctly from the sync path — the async commit stages `job.nextSeq` through a reorder buffer (`async_flush.go:74-116`), a materially different durability argument. `Reachable` on the shutdown-abandonment error ("async flush stopped before job %d committed"), which must be observed and must never coincide with a committed `seq/next` covering that job. `Sometimes(segments_rotated_total > 0 under sustained backfill)` — #132's exact signal. |
| **Antithesis Angle** | Node CPU throttle keeps the pipeline deep, which is #132's sustained-load regime where the old rotation conjunction failed; crash-kill during bootstrap exercises the ordered-commit argument. The `drainMu` + `asyncJobs.Wait()` quiescence proof is what makes `segment.Seal`'s `preparedOutstanding == 0` precondition hold — if it ever fails, `asyncJobs.Wait()` hangs and the symptom is a liveness failure a node-hang fault surfaces. |
| **Why It Matters** | #132 produced a 126 GB single active segment locally and 6.8 GB / 4.2 GB segments in production with `/status` taking >120 s. Beyond the regression: **this code path is the production default and no end-to-end, crash, or power-loss test in the repo exercises it** — no oracle tier sets `AsyncFlushWorkers`, so every tier runs the sync writer. Compounding it, `async_flush.go:168` calls `os.Stat` directly instead of `w.cfg.FS`, and `activeBytes` is the only input to the async rotation decision, so the injected-FS seam structurally cannot drive it. |

**Open Questions:**

- Is the bare `os.Stat` at `async_flush.go:168` an oversight? A one-line change to `statFS(w.cfg.FS, path)` would let the existing strict-FS power-loss tier cover the async path cheaply, which lowers this property's priority (Antithesis would still add real-timing coverage).
- Can the completion batcher's forced-checkpoint guard fire on the async path? Its premise is that a forced checkpoint drained all in-flight jobs; if a rotation racing a drain breaks that, it is a ready-made `Unreachable` sub-assertion.

### resync-tombstone-never-outlives-its-replacement-set — A durable resync tombstone always has its full replacement set

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Liveness |
| **Property** | Whenever a repo's `repo/<did>` row reads `Backfill.Status == complete`, the durable archive holds the complete replacement record set above that repo's highest `KindSync` tombstone; and any repo left in the truncated intermediate state eventually reaches that state. |
| **Invariant** | `Always` on the conditional (status complete ⇒ the fold above the tombstone equals ground truth for that rev) — correct because `tryRepo` orders `DrainDurability` before `OnComplete` (`retry.go:342-348`), making it a real implication rather than a rare path. `Reachable` on the intermediate state (durable tombstone + non-complete status) so the safety assertion is not vacuous. `Reachable` on "a `HandleRepoResync` emitted more than one `AppendBatch`" to prove the repo-size config took effect. `Sometimes` (liveness, quiet window) that every DID entering the intermediate state converges. `AlwaysOrUnreachable` SUT-side in `handleRepo` — no external observer can see the tombstone/replacement *intent*. |
| **Antithesis Angle** | Crash-kill between two of the up-to-5 `AppendBatch` calls of one resync, with 16 retry workers interleaving on the shared writer and a compaction pass racing to physically apply the tombstone. Post-#262 the window sits on the **crash-recovery** path: bootstrap-recovery `StatusPending` rows route through `RunPendingRepoRetryPass` inside `runMerge`, so a second crash lands in the most fault-dense moment of the lifecycle. |
| **Why It Matters** | `tombstone.observeLocked` turns a `KindSync` row into a DID tombstone that erases *every* materialization for that DID below its seq across every sealed segment. A truncated replacement set therefore deletes real history and does not restore current state. `HandleRepoResync` is not atomic across batches: the tombstone is `batch[0]` and replacements flush every 1024 rows, each flush able to fsync and commit. The codebase states this invariant three times but only for malformed input and only on the live path. Heal latency if it does break is 4h up to 7d. |

**Open Questions:**

- Is `StatusPending` genuinely unreachable for the steady-state retry loop after a merge-phase crash? `isRetryEligibleStatus` admits only `StatusFailed` and `specs/gotchas.md` says pending must not be eligible — deliberate. If a pending row survives into steady state nothing repairs it, and the liveness `Sometimes` becomes a real bug rather than a check.
- Does `Writer.DrainDurability` give the same prefix guarantee on the async writer? `(partial: the steady and merge writers the retry runner uses are sync, so it is moot today; the coupling is implicit and would silently reopen)`
- The simulator cannot reach the multi-batch window at defaults: `world.DefaultConfig()` caps `InitialRecordsMax` at 1000, strictly below the 1024 batch size. Requires `JETSTREAM_SIM_INITIAL_RECORDS` ≥ 1025 (there is no `--initial-records-max` flag; `cmd/simulator` never calls `DefaultConfig()`, and 1024 is the batch size that must be exceeded) or the property is vacuous.

### subscriber-seq-content-stable-across-restart — A delivered seq is never rebound to different content

> **Q9: confirmed live bug — ships EXPECTED TO FAIL.** The reconnect path resolves
> `cursor >= NextSeq` silently to `ModeLive`, so the *server* walks past `(tip, lastSeq]`
> — a server-side at-least-once violation by `docs/README.md:74`'s own definition, not
> merely a client-dedup artifact. Recommended fix is **seq leasing** (commit
> `seq/next + MaxEventsPerBlock` as a ceiling; `Open` reconciles to `max(durable
> evidence, leased ceiling)`), which turns rebinding into a permanent gap that clients
> already tolerate — **not** the durable-gated delivery the design note rejected.

| | |
|---|---|
| **Priority** | P0 — expected to fail |
| **Type** | Safety + Reachability |
| **Property** | A seq value already delivered to a live subscriber is never later bound to a different event, and no event durable in the final archive is assigned a seq below a cursor a subscriber had already passed. |
| **Invariant** | `Always`: a long-lived `/subscribe-v2` subscriber persists `seq → hash(did, collection, rkey, rev, payload)` **outside the jetstream container** (so a termination fault does not clear it) and asserts a match on every delivery. `Always` (loss form): after the run, a full replay from `cursor=0` folds to the same materialized state as the subscriber's live-tail fold; a divergence localized below a restart point is the signature. `Sometimes`: post-restart `nextSeq` is strictly below the highest seq previously delivered — the hazard window, easy to hit since the durable watermark trails the tip by up to a full block. `Reachable` (SUT-side): a retry `AppendBatch` allocates a seq previously delivered — the interleaving that converts the window into loss, invisible from outside. |
| **Antithesis Angle** | **Requires crash-kill.** Graceful shutdown drains the writer, so `nextSeq` never rolls back and the window never opens. After a kill, `relay/cursor` rolls back with `seq/next` (same pebble batch), the firehose replays, and which rows land in the reopened slots depends on verifier completion-order batching, on which of 16 retry workers wins, and on whether merge-time pending retry injects rows. |
| **Why It Matters** | `specs/client.md` states the bundled client dedups by seq (`ev.Seq <= lastSeq → drop`). If seqs are rebound, the client's own dedup **guarantees it silently discards rows it never saw**. `ReadFrom` returns `atTip=true` for any cursor above the tip, so a client ahead of the restarted server parks and resumes at its own cursor with no error — silent on both sides. The oracle structurally cannot see this: its event-log tier normalizes by *upstream relay cursor* precisely to be restart-tolerant, which is right for archive correctness and is exactly what hides a per-subscriber seq-keyed hole. |

**Open Questions:**

- Is seq→content stability across a restart of the same instance an intended guarantee? Docs claim at-least-once, inclusive cursors, and instance-local seqs, and say seq values do not transfer across *instances* — never across restarts. The client's seq dedup only makes sense if it holds. If no, rescope to the durable-archive claim and document a client caveat; if yes, the fix is gating hot-tail delivery on `readLog.DurableSeq()`, which the design note explicitly declined. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Does the bundled client's live-tail dedup reset `lastSeq` on reconnect or carry it across? If it resets, the window closes for the bundled client but not for third-party v1 consumers — the population the endpoint exists for.
- Does the cursor-replay handler reject a cursor above the writer's tip, or park at tip? Rejection would turn silent loss into a visible reconnect.

---

## 2. Concurrency and compaction integrity

### shared-writer-multi-producer-seq-integrity — Five concurrent callers on one writer preserve seq and per-DID order

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Reachability |
| **Property** | Under concurrent appends from the live consumer and 16 retry workers, concurrent `ForceRotate` from the compactor and import, and concurrent reads from N subscribers, every allocated seq appears exactly once in the durable archive, per-DID order is preserved, and none of the writer's structural tripwires is reachable. |
| **Invariant** | **Assert alongside, never replace** (Q15) — a DST build that continues where production dies explores states production cannot reach, and findings downstream of a suppressed panic are untriageable. `Unreachable` at each site *before* the existing panic, using the message already in the code: `readlog.go:113` (append-seq mismatch), `:142` (durable regression), `:145` (durable-beyond-tip), `:196` (non-dense window). **`:176` is skipped — arithmetically dead**, it can only fire if another invariant already broke; the three `segment` prepared-block errors; the completion batcher's forced-checkpoint guard. `Unreachable` is right because each encodes an impossible internal state. Note the Q15 inversion: the **returned-error** guards (the `segment/writer.go` prepared-block trio plus `seal.go:63`, and the completion batcher) are *more* reliably loud than the panics, because they set `g.err` and take the path the exit-0 race cannot touch — so name them, do not convert them to panics. Add the two choke points: one in `goroutineRoot`'s recover block, one in `DropMetrics.AddDropped`. `Always` on seq uniqueness and strict monotonicity across segments in index order, and on per-DID seq ascent plus rev non-regression (reusing `internal/oracle/invariants.go`). `Sometimes` on "one block contains both `KindCreateResync` and live commit rows" (the #244 shape) and on "a `ForceRotate` sealed a segment a retry worker had just appended to" (the race `compact_deletes.go:88-98` claims is safe). |
| **Antithesis Angle** | CPU modulation and thread pausing reorder these interleavings; node CPU throttle creates the sustained contention that originally exposed the readable log's O(n²) append collapse. Node hang is the deadlock detector for the `drainMu`/`asyncJobs` protocol — a wedge shows up as a stalled cursor, not a crash. **This property needs no node-termination fault**, so it runs usefully on a default fault menu. |
| **Why It Matters** | #244 is a validated, seq-exact instance of this seam: retry rows durable at seqs 85–87, invisible to the real client, because visibility was fed from a consumer-scoped hook while the allocator is writer-scoped and shared; a cursor in the hole panicked **while holding `Tail.mu` with no deferred unlock** and wedged ingestion process-wide. Its own contributing-factor list says the density assumption "was enforced only by convention; its violation mode was silent wrong-serving rather than a loud failure." The fix replaced convention with the panics this property asserts on. |

**Open Questions:**

- ~~Should the panics stay panics or become non-fatal assertions?~~ **Answered (Q15): assert alongside, never replace.** Scope is ~6 sites plus two choke points; `:176` and the four `patch.go` guards are out.
- Is `OnAppend` running under `w.mu` a documented requirement or an implementation detail? Two independent correctness arguments depend on it and it fixes the lock order `w.mu` → `tombstone.Set.mu`. All other `Tombstones.*` call sites are outside `w.mu`, so the order is consistent today — but it is nowhere stated.

### compaction-watermark-is-honest — `compaction/seq` never overstates what was achieved

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Reachability |
| **Property** | For every committed `compaction/seq` value W, no superseded materialization row survives at or below W, no unsuperseded row was dropped, and W is never advanced past a chunk whose segment rewrites did not all complete. |
| **Invariant** | `Always` (over-retention): independently re-fold the archive up to W and assert `ShouldDrop` is false for every surviving row — an independent recomputation, never a reuse of the pass's own snapshot. `Always` (over-drop): every row in the pre-pass durable stream that is not justified-droppable at W is still present; `OnBeforeCompactionPass` (`compact_deletes.go:135-137`) exists to let a harness snapshot the pre-compaction stream at exactly the right instant and is the reuse point. `Always`: `compaction/seq` is non-decreasing across restarts. `Sometimes`: a pass is interrupted mid-chunk and the watermark does *not* advance — proves the abort path is reached. `Reachable`: at least one segment rewritten on disk while `compaction/seq` still lags, so recovery must re-run the chunk idempotently. |
| **Antithesis Angle** | The #156 fix rests on an ordering argument stated in a comment, and every leg is timing-sensitive: `OnAppend`-under-`mu` making `Observe` atomic with seq allocation; `ForceRotate` sealing before the sweep; up to 8 rewrite workers; and `compact_deletes.go:403-415`'s `ctx.Err()` fold. Node hang and CPU throttle stretch `g.Wait()`; SIGTERM lands mid-chunk; *(clock faults punted — Q1; reactivatable)* clock jitter perturbs both the pass timer and the 30s trigger spacing. A small tombstone cap multiplies intermediate watermark commits and therefore crash points. `runSteadyCompactor` swallows pass errors by design, so an assertion is the only detector. |
| **Why It Matters** | #156 was a real data-loss bug whose mechanism the fix's own comment confirms: the in-memory `Set` collapses each key to its *global*-max superseding seq, so `SnapshotRange(low, target)` excluded a key updated above the watermark, leaving an earlier superseded row durably retained at a committed watermark. Backfill clients read segments ≤ W **without overlay suppression**, so a surviving superseded row is served as a live record. The over-drop direction was invisible to every wired oracle tier as of the 2026-06-20 report and is now covered only for seeded scenarios. |

**Open Questions:**

- Is `SkipChecksum: true` in `listSealedCompactionSegments` (`:236`) intentional, given `ingest.Open` deliberately *verifies* for the analogous floor with the comment "this floor IS a corruption safety net"? Antithesis injects no disk-corruption faults, so if intentional this sub-concern drops out.
- Can `targetWatermark` exceed the highest seq the tombstone fold actually covered? Harmless if so, but the independent checker must model it or it reports a false over-retention.
- Does `Snapshot.Merge` pick the right *reason* when a sync and an account tombstone exist for one DID at different seqs? The drop decision is right; the `compaction_rows_dropped{reason}` label may not be.

---

## 3. Read correctness and client protocol

### v2-replay-covers-retained-events — Cursor replay loses no retained event

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | A `/subscribe-v2` connect at `?cursor=N` that upgrades delivers, in ascending seq order starting at the smallest retained seq `>= N`, every event at seq `>= N` that the archive retains permanently — otherwise the connect must have been refused pre-upgrade with an HTTP 400 containing `cursor too old`. |
| **Invariant** | `Always`, checked differentially: an unfiltered reference subscriber records `(seq → payload-hash, kind)`; a test subscriber connects at `?cursor=N`. Clauses: (a) test seqs strictly increasing and all `>= N`; (b) first test seq equals the smallest reference seq `>= N`; (c) every reference event at seq `>= N` of kind delete/account/identity/sync appears in the test stream with an identical payload hash — these kinds are retained forever, so absence has no legitimate excuse; (d) any seq seen by both carries the same payload hash (the #244 wrong-events killer). Create/update are excluded from (c) because compaction and the hot/cold split legitimately differ. `Always` not `AlwaysOrUnreachable`: cursor replay is the primary product path, so "never executed" is itself a failure. Paired SUT-side `Unreachable` on `replay.go:167` (cold replay made no progress) and `readlog.go:113` (seq hole) — internal guardrails no external observer can see. |
| **Antithesis Angle** | The #190 rotation seam is a sub-millisecond TOCTOU between the manifest snapshot and the `ActiveIndex()` read inside one `WalkFromCursor` pass; **thread pausing and CPU modulation** widen exactly that window and **node throttling** slows the sealer to widen it further. The race detector reports nothing here, so interleaving exploration is the only tool. The hot/cold boundary is a byte budget, so ingest bursts plus a CPU-starved subscriber push the test reader onto the cold path. Aggressive compaction makes (c)/(d) read a rewritten generation and exercises block-cache invalidation. Spreading test cursors defeats the #295 Entry sharing and forces re-decode. |
| **Why It Matters** | This is the product. A violation of (c) means a consumer never learns an account was deleted and serves its records forever — deletion-compliance, not staleness. A violation of (d) means the consumer wrote the wrong record body under a seq it will never revisit. Validated targets: #244 (durable on disk, absent on the wire at exactly seqs 85–87, plus a mutex-poisoning panic) and #190 (segment-aligned holes; guard deleted and re-added inside one PR). `internal/subscribe` carries exactly one mutant. |

**Open Questions:**

- Should the topology ever run `JETSTREAM_CURSOR_LOOKBACK=0`? Clause (b) fails on day one if so, and the finding is that v2 silently honors a cursor it cannot serve (`handler.go:170-176` takes the `Lookback <= 0` arm *before* consulting `deps.V2`, so `RejectBelowFloor` is unreachable from there). If 0 is an operator opt-out v2 clients are never pointed at, clause (b) must be scoped to `lookback > 0`. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Is `Tail.Tip()` guaranteed `>=` the readable-log floor when a `ModeLive` subscriber starts? The plan was resolved against `writer().NextSeq()` earlier in the same request.
- Can the reference subscriber itself be dropped by the adversarial-slow detector, putting holes in the baseline and producing false clause-(c) positives?

### backfill-loss-is-never-silent — A missing row always comes with an error

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | If the client's emitted stream is missing a retained event inside its requested window, the client must have yielded at least one error to its consumer. Loss is permitted by design; **silent** loss is not. |
| **Invariant** | `Always`: zero yielded errors ⟹ complete coverage of the retained set, established differentially. Stated as an implication because "backfill never loses rows" is false by construction — `downloader.go:173-178` stops an entry after a block error and continues to the next, and `engine.go:470-522` advances `plannedThroughSeq` and cuts over regardless. Mandatory partner `Sometimes("a recoverable block/segment download error occurred and the emitted stream was still complete")` — without it the implication is satisfiable by "errors always happen." Liveness partner under `ANTITHESIS_STOP_FAULTS`: a fresh run over the same pinned window after a quiet period must be complete; persistent loss with faults off relocates the bug from the client to the archive. |
| **Antithesis Angle** | Faults on the **client↔jetstream** link — the direction the in-repo oracle explicitly does not cover (`client_observer_test.go:150-156` asserts `downloadErrs == 0` because "the swarm faults target the upstream relay→jetstream path, not the client→jetstream path"). Congestion (loss + reorder) is richer than a clean partition: it drives partial reads, `Content-Range` mismatches, and ETag-mismatch generation restarts. Aggressive compaction during a large download exhausts `maxGenerationAttempts = 2`. Two workload variants matter: `WithMaxDownloadAttempts(1)` makes the loss path easy so the implication's RHS is tested; the default makes the `Sometimes` reachable. |
| **Why It Matters** | The consumer persists `LastCursor` past rows it never received, and cursors are the only resume coordinate — those rows are unreachable forever. This is issue #102's exact mechanism (the oracle's own vacuity bug, whose fix comment still sits in `client_observer_test.go:112-118`) generalized to hold under injected faults. `internal/client` carries one mutant total. |

**Open Questions:**

- Can an `EntryResult` reach the fast path with `Payload == nil` **and** `Err == nil`? A fully-filtered block correctly emits nothing, but a transform returning nil for a non-empty block would be dropped with no trace. `(partial: filtered-block case confirmed benign; nil-transform-output case not traced)`
- Does the xrpc retry policy retry a **truncated 200** on `getBlock`, or does it surface as a `ReadBlockFrame` decode error that permanently stops the entry?

### cutover-seam-monotonic-and-gapless — One ordered stream across cutover and re-backfill

> **Implementation status (2026-08-08, stage 3): IMPLEMENTED WITH DEFERRALS.**
> `parallel_driver_backfill` gains a 1-in-4 cutover mode (120s budget,
> `WithAfterSeq(0)`, never BackfillOnly; `WORKLOAD_FORCE_CUTOVER=1` local override)
> with streaming per-batch checks — strictly increasing seqs across cutover and
> re-backfill seams (duplicate vs. regression classified in details, with
> `rebackfill_cycles` at violation time) and non-empty rev on every commit — the
> CheckStructuralInvariants clauses restated stream-wise; the plain draw's
> BackfillOnly bias drops from 1-in-2 to 1-in-4 so more sessions can cut over.
> dst probes inside `internal/client` (verified absent from the SUT binary):
> `AlwaysOrUnreachable` on cutover-cursor monotonicity at the `max()` site,
> `Sometimes` on the `max()` resume branch, `Sometimes` on the seam flush pushing
> buffered live rows (new `batcher.pending()` accessor), and a report-only
> `Sometimes` on the exhausted stall budget (the evidence correction forbids
> `Unreachable` there). Anti-vacuity: `Reachable` "cutover mode crossed the
> backfill-to-live seam"; the existing too-old re-backfill `Reachable` and the
> SUT-side planBackfill-pagination probe cover the remaining `Sometimes` clauses.
> **Deferred:** the differential reference-subscriber `R` clauses (no-gap
> set-inclusion) — unresolved R-starvation false-positive risk under Profile B —
> and the `anytime_` lookback-restart fault vector (harness work outside this
> stage). Per-DID rev monotonicity is deliberately not implemented (forbidden
> under too-old churn).

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety |
| **Property** | Across the backfill→live cutover and every too-old-triggered re-backfill cycle, the client emits one stream: strictly increasing in seq, no duplicates at the public API, no gap in the retained set, with a cutover cursor that is monotonic non-decreasing. |
| **Invariant** | `Always` on strictly increasing non-duplicate seqs — reuse `internal/oracle/invariants.go`'s `CheckStructuralInvariants` verbatim. `Always` on no retained event missing from the covered window. `AlwaysOrUnreachable` on "each cutover cursor >= the previous one" (`engine.go:618`) — a run with no re-backfill never evaluates a second cutover, and that is acceptable. **Corrected by evaluation:** what was an `Unreachable` on "re-backfill made no progress after `maxRebackfillStalls` cycles" (`engine.go:680-683`) targets a state reachable **by design** — open question 2 confirms `resume == cursor` exactly when the too-old rejection lands on first connect, which is the *normal* outcome under the seconds-scale lookback this catalog's own config requires. It is now `Sometimes("re-backfill exhausted maxRebackfillStalls and surfaced ErrFatal")` plus an `Always` that a stream which exhausted the budget did so only after the resume cursor genuinely failed to advance across all five cycles. Asserting `Unreachable` there would have produced a guaranteed false positive. Anti-vacuity: `Sometimes` a too-old 400 triggered a cycle; `Sometimes` cutover took the `max()` branch; `Sometimes` the seam flushed buffered live rows before the next sweep; `Sometimes` planBackfill returned a truncated page. Per-DID rev-monotonicity must **not** be asserted under too-old churn — that checker's own doc restricts it to non-replayed streams. |
| **Antithesis Angle** | **The clock-jitter path is the highest-value interaction in the serve cluster.** The lookback floor is `time.Now()`-derived (`manifest.go:657`); a forward jump larger than `--cursor-lookback` refuses every connected v2 client simultaneously via the all-segments-older clamp, each re-backfills, and `resume <= cursor` drives `maxRebackfillStalls` to `ErrFatal` — clock moves, every consumer's stream dies. Absent clock faults: congestion during the sweep advances `sealedTip` while the client pages, and node throttling slows sealing — both reach the `max()` branch naturally. |
| **Why It Matters** | `engine.go:604-688` carries four distinct inline safety arguments — `max()` monotonicity, the pre-sweep flush, the matcher seq-floor bump for the straddling plan unit, and the per-run state reset — in a package with one mutant. Each is a small edit with compounding effect: dropping `max()` regresses the dedup floor *and* the matcher floor, silently re-enabling the duplicate delivery the matcher floor guards. `Engine.Stats()` already exposes `RebackfillCycles`, so the first `Sometimes` is a free metric poll. |

**Open Questions:**

- Are clock faults enabled on this tenant? Without them the headline path is unreachable; a custom fault restarting jetstream with a smaller `--cursor-lookback` approximates the floor jump without moving the clock. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Is `resume <= cursor` genuinely pathological, or the *normal* outcome when the too-old rejection lands on the first connect? `(partial: LastSeq()'s fallback to the seeded dedupFloor confirmed at live.go:135/:179 and engine.go:733, giving resume == cursor exactly; whether five consecutive non-advancing sweeps occur in practice is unresolved)` — if normal, `ErrFatal` is reachable after five legitimate fast cycles with no clock fault at all.
- Does any realistic workload call `Client.Events()` twice on one client? The per-run reset of matcher and stall counter is only reachable on a sequential re-iteration.

### did-markers-bypass-collection-filter — DID-level markers reach every subscriber

| | |
|---|---|
| **Priority** | **P2** (lowered from P0 by evaluation: every clause has an existing gate, including clause (4) — the one described here as "a second independent mechanism with no coverage" — which `foldconvergence_gate_test.go:107` drives end-to-end with the real collection-filtered thick client over real sealed segments against independent ground truth, and `plan_test.go:138` answers open question 2. **Rescope to** the mid-batch `filterPtr.Load()` filter swap and the `plan.go:370-373` fail-open case; note that evaluation separately proved the fail-open arm unreachable, since `seal.go:464-501` always writes a block-collection index and `manifest.go:533-563` always sizes it to `len(blocks)`) |
| **Type** | Safety |
| **Property** | `#account` and `#identity` are delivered regardless of `wantedCollections` on **both** endpoints and by the backfill path; `#sync` likewise but **only** on `/subscribe-v2`; all three remain gated by `wantedDids`. |
| **Invariant** | Four `Always` clauses with distinct messages: (1) a collection-filtered v2 subscriber received every DID-level marker for its wanted DIDs; (2) a collection-filtered v1 subscriber received every account/identity marker, **and** no sync-kind frame is ever delivered on v1; (3) no event outside `wantedDids` reaches a filtered subscriber — the DID gate runs *before* the kind bypass (`filter.go:303-307` then `:314`), so both orderings need pinning; (4) a collection-filtered backfill delivered every DID-level marker in its sealed window, via the sentinel index — a second independent mechanism. Mandatory anti-vacuity, because a run with no markers satisfies all four trivially: `Sometimes` on a v2 account-delete marker, a v1 identity marker, a backfill marker from a sentinel-tagged block, and a `#sync` delivered on v2. SUT-side beats workload for (4)'s anti-vacuity: "the plan admitted this block *because of* a sentinel" is invisible on the wire — `Sometimes` at `internal/manifest/plan.go:352`. |
| **Antithesis Angle** | Less about faults than about reaching a rare state under adverse conditions. Markers must be **sealed** for (4) to exist, and compaction must re-tag sentinels on rewrite (`segment/sentinel.go:16-21` names the seal *and rewrite* index paths), so run compaction *between* the reference observation and the backfill client. Faults matter at the seam: a partition during the marker's block download exercises (4) against the loss path from `backfill-loss-is-never-silent`. If the workload exercises `options_update`, the per-event `filterPtr.Load()` inside the batch loop lets a mid-batch filter swap interleave with marker delivery. |
| **Why It Matters** | The most explicitly-claimed guarantee on the serve path (`docs/README.md:547,549`, `filter.go:286-297`, `internal/client/filter.go:84-90`, `segment/sentinel.go:3-40`) and the only one with legal weight: a collection-scoped consumer that misses an account-delete serves deleted records forever. `internal/oracle/foldconvergence.go:36-47` documents the exact divergence this guards. **Both mechanisms have zero mutation coverage.** |

**Open Questions:**

- How does a containerized workload **cause** account deletes, identity changes, and `#sync` divergences? `cmd/simulator serve` exposes no marker-rate flag. Without an answer all four `Sometimes` are unreachable and the property is decoration. **Q6: answered** — the sim+workload merge makes `world.Generate{AccountDelete,Sync,…}ForTest` direct Go calls, so marker generation needs no endpoint and no flag.
- Does the per-block DID bloom include **marker** DIDs? If built only from commit rows, a DID-filtered collection-filtered backfill drops markers even though the sentinel selected the block — in which case (4) must be asserted without a DID filter and a separate bug filed.
- `blockHasAnyCollection` fails **open** when a segment has no block-collection index (`plan.go:370-373`), so (4) can pass for the wrong reason on legacy-generation segments. Does the harness ever produce such a segment?

---

## 4. Protocol and version compatibility

### cursor-policy-v1-clamps-v2-rejects — Ten cursor boundary cases, two endpoint contracts

> **Implementation status (2026-08-03): PARTIALLY IMPLEMENTED.**
> `parallel_driver_subscribe` (antithesis/workload) draws from the 13-value
> cursor menu and asserts: malformed→400 on both endpoints, v1 never 400s a
> well-formed cursor, timestamp cursors never rejected as too old, in-window
> replay starts at/after the cursor, v2 too-old body carries the floor.
> SUT probes landed at every resolver branch (internal/dst): v1 clamp, v2
> reject, future-seq live-tip, NextSeq==0 `Unreachable`, timestamp floor
> clamp, translate-opened-segment. **Not yet:** the paired same-floor
> v1-vs-v2 comparison, first-delivered-seq-below-floor check on v1, and
> Profile B (floor-active) runs that make cases 4/6 reachable.

| | |
|---|---|
| **Priority** | **P2** (lowered from P1 by evaluation: 9 of 10 boundary cases are already pinned by named tests in `cursor_test.go`/`handler_integration_test.go`, plus `FuzzResolveCursor`, plus KILLED mutant `m032_v2_below_floor_silent_clamp` — which is verbatim this property's Why-It-Matters. `TestResolveCursor_ZeroLookbackDisablesClamp` also resolves open question 1. **Rescope to** the one clause faults reach: cursor resolution doing file I/O before the upgrade under CPU throttle, where an I/O fault must produce a retryable 503 and not a permanent 400) |
| **Type** | Safety |
| **Property** | The same `?cursor=` value produces the documented, deliberately-divergent behaviour on each endpoint across all ten boundary cases: below-floor seq clamps on v1 and 400s on v2; timestamp cursors clamp on **both**; the seq/timestamp namespace splits exactly at 1e15; future cursors go to live tip; cursor 0 replays everything; malformed and negative are 400s. |
| **Invariant** | Six `Always` assertions with distinct messages, one per contract rather than one message reused: a below-floor seq cursor on v2 is refused with a cursor-too-old 400; a below-floor seq cursor on v1 never refuses **and** never starts below the floor (both halves matter — a v1 400 breaks legacy consumers, a v1 start below the floor means the clamp did not happen); a timestamp cursor is never refused as too old on either endpoint; a cursor at or above the writer next-seq yields live-tip behaviour not replay; the namespace boundary is exactly 1e15 (probe `1e15-1` and `1e15`); a malformed or negative cursor is a 400, never a silent live-tip start. `Always` throughout: unconditional wire contracts on the primary path. Anti-vacuity `Sometimes` on each of: v2 refused too-old, v1 silently clamped, a timestamp cursor translated into a sealed segment. Clamp evidence must come from the **wire observable** (first delivered seq), not `cursor_requests_total{mode="clamped"}`, which conflates four different clamp causes (`handler.go:252-254`). |
| **Antithesis Angle** | The floor moves between the two endpoint probes, so the workload must read it from the v2 rejection body (which carries it) and treat an advance as a retry. *(clock faults punted — Q1; reactivatable)* Clock jitter moves the boundary between cases mid-test — a hazard for the test and a real hazard for the system. Node throttling targets the one cursor path that does **file I/O before the websocket upgrade** (`cursor.go:303-317`), where an I/O fault must produce a 503 (retryable), not a 400 (permanent — and on a pure-live stream, `ErrFatal`). Many clients reconnecting with timestamp cursors against a throttled instance is a plausible self-inflicted DoS. |
| **Why It Matters** | `?cursor=` is the only resume coordinate in the system, and this is the one place jetstream knowingly ships two contradictory behaviours behind one parameter. A v2 clamp regression is the exact silent gap the whole §14 design exists to prevent, and the client's seq dedup makes it undetectable. A v1 rejection regression breaks the never-reject contract at `docs/README.md:599`. A 1e15 boundary regression turns a resume into a full-window replay — a cold-read thundering herd at fleet scale. `cursor.go` holds the only mutant in `internal/subscribe`. |

**Open Questions:**

- Will the topology run `--cursor-lookback` small enough (seconds) for the below-floor and timestamp-clamp cases to be reachable, and does that distort the long-window backfill properties? Likely two workload profiles; whether the run budget supports both is a scheduling question. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Is `NextSeq` guaranteed `> 0` in steady state? `(partial: cursor.go:171-176 asserts the writer floors NextSeq to 1; the floor-setting code in internal/ingest was not traced)` — a published-but-uninitialized writer would silently turn the future-cursor cases into live-tip.
- Do real v1 consumers still send timestamp cursors to `/subscribe-v2`? If not, the asymmetry guards an unnecessary behaviour rather than a live contract. `(needs human input — check `open-questions.md` first; most were settled in the interview)`

### v2-zstd-negotiation-never-undecodable — The server never sends a frame the client cannot decode

> **Implementation status (2026-08-08): ROTATION CLAUSES IMPLEMENTED (stage 2).**
> `parallel_driver_subscribe` negotiates dict-zstd on ~40% of v2 connects,
> asserts every binary frame decodes under the negotiated dictionary,
> asserts a never-negotiated binary frame is a violation, probes a bogus
> `?zstdDictionary=` (expects 400 + `unknown zstd dictionary id` marker),
> and `Reachable`-marks the first decoded frame (anti-vacuity). SUT probes:
> zstd negotiated, dict rejected.
> **New in stage 2 (Q19):** rotation 400s driven for real — one image, two
> binaries (`jetstream-dictb` = bytes-4-8 ID patch, build-verified), marker-file
> entry script, `anytime_flip_dictionary` (quiet-suppressed, 1-in-8 dice,
> ledger'd) with a 1-in-4 A→B→A double-flip sub-draw relayed through the entry
> script (the command dies with its own kill); `Reachable` probes at BOTH
> `refreshDict` arms (`internal/client/live.go` — not linked into the SUT
> binary); a stale-real-id rejection `Reachable` in the raw driver (the id menu
> now spans current / bogus-neighborhood / stale-real); and a rotation-crossing
> client bound — the first thick-client batch after an observed in-session
> reconnect (dict-rejection flagged in details) never regresses below delivered
> seqs. **Still not:** the deflate-offer `AlwaysOrUnreachable` (deliberate —
> pinned by `TestHandlerV2_NeverNegotiatesDeflate`); the full retained-events
> no-loss clause (needs stage-4 ground truth — the client-observable bound above
> is deliberately NOT a no-gap claim, since compaction makes gaps legitimate);
> the degradation-is-never-fatal `Always` (not implemented — `ErrFatal` is
> surfaced as a `Reachable` only, because fault injection makes a legitimate
> fatal indistinguishable from a compression-caused one without cause parsing).

> **Q19: no second image needed.** Rotate by copying the embedded dictionary and
> overwriting **bytes 4–8** — the little-endian uint32 ID per RFC 8878, verified at
> `internal/zstddict/zstddict.go:15-30` — giving identical compression content with a
> different ID. One image, two binaries, entrypoint picks by marker file, an `anytime_`
> command flips and restarts. Reaches **both** `refreshDict` arms. `testing/dicttrain`
> cannot help (needs a live firehose and the `zstd` CLI).

| | |
|---|---|
| **Priority** | **P2** (lowered from P1 by evaluation: 3 of 4 clauses are pinned by existing tests, including the exact proposed `AlwaysOrUnreachable` — `TestHandlerV2_NeverNegotiatesDeflate` — which also answers open question 3. **Rescope to** the `encoderPool`/`frameWriteTimeout` throttle arm, which is how #295 hid. Good news from evaluation: `go list -deps ./cmd/jetstream` shows the production binary does **not** depend on `internal/client`, so SDK assertions on the two `refreshDict` arms cost nothing in the SUT image — the stated blocker is dissolved) |
| **Type** | Safety |
| **Property** | Every BINARY frame on a `/subscribe-v2` connection decodes under the dictionary ID that connection negotiated; an unknown or retired ID is refused pre-upgrade with a 400; permessage-deflate is never negotiated on v2; and a dictionary rotation costs zero events and never ends the stream. |
| **Invariant** | `Always`: every v2 binary frame decodes under the negotiated dictionary — the core server-strictness claim. `Always`: no retained event is lost across a dictionary renegotiation (the reconnect resumes at `lastSeq`, so a rotation must be free). `Always`: no fatal error is yielded whose cause is a dictionary fetch, parse, decode, or rejection — the "degradation is never fatal" claim from `specs/client.md` step 5. `AlwaysOrUnreachable` on "the v2 handshake never accepts permessage-deflate" — it requires a raw client that deliberately offers the extension, and a run without one legitimately never evaluates it. Mandatory anti-vacuity `Sometimes` on each of: server refused a stale ID; consumer refetched and reconnected compressed (`live.go:336-345`); consumer shed compression and continued uncompressed for its lifetime (`live.go:348-352`); a v2 connection delivered at least one binary zstd frame — the last is the floor without which the whole property passes on an uncompressed run. The two `refreshDict` arms are internal to the client and need SDK calls at those lines; a workload can only infer them from the absence of binary frames after a reconnect, which is fragile. |
| **Antithesis Angle** | Rotation needs a mechanism: `DictionaryV2ID` is parsed at init from the **embedded** blob with no runtime knob. Best fidelity: **two jetstream images with different embedded dictionaries**, both running, with a network fault steering the client's next reconnect to the other — the only way to reach the mixed-version-fleet arm that `live.go:326-328` speculates about (refetch returns the very ID just rejected ⇒ shed rather than 400-loop). Cheap start: connect with a deliberately wrong `?zstdDictionary=<id>` — reaches server strictness and the rejection `Sometimes`, but not the recovery arms. CPU throttling turns the `encoderPool.get()` block at `min(GOMAXPROCS,32)` busy encoders into per-frame latency that can trip the 5s `frameWriteTimeout` — a compression pathology surfacing as connection churn, which is exactly how #295 hid. Running v1-zstd and v2-zstd subscribers concurrently is the only way to reach the shared-`*Entry` four-way memoization, whose collapse would emit wrong-dictionary frames. |
| **Why It Matters** | If server strictness breaks, every compressed consumer's tail dies on undecodable frames — and because the client surfaces each as *recoverable* and continues, the stream stays "up" while delivering nothing. A silent total outage that looks healthy from outside; the client's forgiveness is what hides it. Conversely, if degradation is made fatal, a dictionary hiccup takes down every consumer. `compress.go` and the client's 25-line `refreshDict` have zero mutation coverage. |

**Open Questions:**

- Is building a second image with a different embedded dictionary acceptable (build time, registry, config)? If not, the property degrades to server-strictness plus the wrong-ID 400 and leaves `refreshDict` entirely untested. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Can `refreshDict`'s decoder swap race a live session read? `(partial: call-site analysis shows refreshDict runs only between sessions on Run's goroutine; no second caller found, but zstd.Decoder's Close-while-idle concurrency contract was not verified)`
- Does the v2 handshake response **omit** the deflate extension rather than echoing it? Needs one raw-client confirmation.

---

## 5. Archive egress integrity

`internal/xrpcapi` is 1,117 non-test LOC with four issues, all feature work, and
**zero recorded defects ever**, in the public CDN-facing path — while #26
("validate XRPC segment egress") sat open 539 hours. When a serving path finally
*was* audited hard (#190) it yielded a silent ~256 MB drop.

### ranged-download-never-splices-generations — A ranged segment download never mixes two generations

> **Q21: reframed onto the server-side range contract.** The client-side splice logic
> already has unit coverage (its tests set `segPartSize` directly), and at harness segment
> sizes the real client never multi-parts — `segmentPartSize = 16 MiB` is settable only
> in-package, and harness segments **cannot** be enlarged (the steady writer gets no
> `MaxSegmentBytes`; `BootstrapLiveMaxSegmentBytes` has no flag). The untested half is the
> server contract: a thin driver issues two ranged requests with `If-Range: <etag>` around
> a forced compaction and asserts 206-with-same-ETag or a full 200 on generation change,
> **never a 206 crossing generations** — which works at any segment size.

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety |
| **Property** | A multi-part ranged `getSegment` download whose every part validated against a single ETag yields bytes belonging entirely to that one segment generation. |
| **Invariant** | `Always`: the assembled bytes' own header checksum equals the validated ETag's, recomputed with `segment.ReadSealedHeader` — the same function the server used at `getsegment.go:71`, so the comparison is exact rather than approximate. `Always` rather than `AlwaysOrUnreachable` because the workload performs at least one ranged download per pass, so "never encountered" would itself be a harness bug worth failing on. A part returning 200 or a differing ETag is **not** a violation: it is the correct generation-change signal, and the partial is discarded and restarted. |
| **Antithesis Angle** | Cannot fail without a compaction rename landing between two part requests, and cannot be provoked by any means available to a `go test` harness because the whole download is one `sendfile(2)` locally. Antithesis supplies it via network latency and congestion stretching each part request, node throttling varying whether the rename or the serve wins, and mid-download network faults forcing the resume path — the only path on which splicing is possible at all. No faults beyond the defaults required. |
| **Why It Matters** | The guarantee is asserted in a code comment as the justification for a design choice — `getsegment.go:65-70`: "Download validators come from the fd we actually serve, never the manifest: during a compaction rename→refresh window the manifest ETag is stale, and an If-Range match against it would let a resuming client splice two file generations together" — with no test that drives the window. The failure would likely be **silent**: compaction preserves block topology and does not repack, so a boundary splice can produce a structurally valid segment containing a *mix* of rows. That is the #168 disease one layer up, and oracle report §4.1 establishes that a subset-producing client stream passes the client tier's only assertion. |

**Open Questions:**

- Can `http.ServeContent` honour a `Range` when `If-Range` carries a stale strong ETag but the modtime matches? A date-form `If-Range` from a client or intermediary bypasses ETag validation entirely, leaving only 1s-granularity mtime between a resume and a splice. If reachable, the fix is server-side; if not, the guarantee is stronger than stated.
- Does compaction preserve block *byte offsets* or only block topology? Decides whether a boundary splice yields a structurally *valid* mixed file (dangerous, and the checksum comparison is load-bearing) or an invalid one (loud). `(partial: the design note confirms topology and seq envelopes are preserved and blocks are not repacked; offset behaviour not confirmed)`
- Is `partSize` small enough that real client downloads are multi-part at production segment sizes? Sets whether exposure is broad (every download) or narrow (failure-and-resume only). `(needs human input — check `open-questions.md` first; most were settled in the interview)`

### advertised-segment-always-servable — An advertised segment is always servable

| | |
|---|---|
| **Priority** | **P0** (raised from P1 by evaluation: best fit-to-cost in the catalog — zero SUT changes, needs only default-on CPU throttling, the window is genuinely undrivable deterministically, and the server labels all three 500 paths as defects in situ so no maintainer arbitration is needed) |
| **Type** | Safety |
| **Property** | A sealed segment index advertised by `listSegments` is never subsequently unservable by `getSegment`, other than by the typed readiness 503 that a phase regression legitimately produces. |
| **Invariant** | `Always`: `getSegment` returns no 5xx **other than** the typed readiness 503 (`xrpc.Error{Name: "ServiceUnavailable"}` with the `service not ready:` message prefix), and never 404 for an advertised index. The carve-out is required and its shape is sharper than "exclude 503": all four archive endpoints share **one** `cfg.Ready` value, so they cannot disagree on gate *logic* — but `withReady` evaluates per request against mutable state, and both of its flip-to-false paths are restart-only, so **a `listSegments` 200 followed by a `getSegment` readiness 503 is a restart signature, not a gate inconsistency.** Occurrence of the carved-out 503 must be proved by `readiness-gate-consistent-across-phase-regression`'s `Sometimes` rather than used as a blanket excuse. `Always` because the workload performs at least one `listSegments`→`getSegment` pass per cycle. **Minimum-viable clause:** the never-404-for-an-advertised-index half. The 5xx half is unambiguous by the server's own classification — all three 500 paths are labelled defects in situ: `getsegment.go:50-51` ("Manifest believes this segment exists but we cannot open it: a real inconsistency (rotation/deletion race). Surface it loudly"), plus `f.Stat()` failure and `ReadSealedHeader` failure. A `Range: bytes=0-0` request suffices, so the check costs no bandwidth. |
| **Antithesis Angle** | The rename→manifest-refresh window is microseconds on a warm local disk and becomes seconds under Antithesis. Node throttling on jetstream is the single most valuable fault here — it stretches the interval between `rename(2)` and `Manifest.OnSegmentCompacted` returning, and needs no special tenant configuration. Node termination, if enabled, lands a restart inside the window, exercising the crash-before-refresh recovery path from a *client's* point of view. Network faults desynchronise the `listSegments` poll from the `getSegment` probe, widening the observation gap exactly as a real CDN or client cache would. |
| **Why It Matters** | A concrete instance of oracle report §8.5's "metamorphic relations (cheap, no second implementation needed)", over two existing public endpoints with zero SUT changes. A 500 turns a transient inconsistency into a failed backfill once it outlasts the client's bounded part-attempt budget; a 404 is worse, because `SegmentNotFound` is a *declared lexicon error* clients are encouraged to match on, so an authoritative-looking 404 produces a silent hole. |

**Open Questions:**

- Can an index ever legitimately disappear from `listSegments`? If some path retires a primary index, the 404 half must weaken to "not 404 for an index advertised in the *current* poll" — much weaker. Most important thing to settle before implementing. `(partial: compaction confirmed to rewrite in place at the same index; the merge and post-merge cleanup paths were not traced)`
- Must 503 be carved out? XRPC handlers can be wrapped with `withReady`; whether `getSegment` and `listSegments` are both gated, and whether they can disagree, decides this.
- `Always` or `AlwaysOrUnreachable`? `Always` as written, since the workload always reaches step 2. If empty-archive stretches turn out to be common, `AlwaysOrUnreachable` plus a cheap `Reachable("listSegments returned at least one sealed segment")` is more honest.

---

## 6. Liveness and progress

The least-covered area of the whole system. #289 and #299 were real multi-hour
production outages; **neither was reachable by any seed sweep or fault tier**, and
both were found by an operator noticing a wrong number. Antithesis node
throttling, node hang, and congestion are purpose-built for this class.

### ingest-watermark-bounded-progress — Ingest advances within a deadline after faults clear

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Liveness |
| **Property** | While the upstream relay is delivering events, the archive's ingest watermark advances within a bounded deadline; a stalled-but-uncorrupted ingest path recovers without operator action. |
| **Invariant** | Mid-run `ANTITHESIS_STOP_FAULTS(N)` window: sample `jetstream_ingest_next_seq` and `jetstream_livestream_events_received_total`, wait a settle period, resample, then `Always(next_seq_after > next_seq_before)`. `Always` rather than `Sometimes`: inside a fault-free window with live upstream traffic, advance must hold on *every* evaluation — a single non-advance is the #299 wedge. Pair with `Sometimes(events_received frozen > T while the relay connection is alive and reconnects_total unchanged)` to prove the interesting state was explored rather than the `Always` passing vacuously. Must be `ANTITHESIS_STOP_FAULTS`, not `eventually_`: the wedge is reachable repeatedly within one run (#299 recurred ~30 min after a restart) and a terminal branch samples it once. |
| **Antithesis Angle** | The #299 shape is "one DID's repo fetch is slow while events for that DID keep arriving" — reproduce with **congestion** or an **asymmetric bad-node** fault on the SUT↔simulator path (slow the CAR body without killing the socket, matching the production profile of 750 KB/s over 261 MB with a mid-transfer reset), plus **node CPU throttling** to widen every lock hold. **Node hang** tests whether the pump resumes at all after a total freeze. Key interleaving: the relay socket must stay alive (`reconnects_total` flat) while ingest stops — an outright partition triggers the verifier's reconnect and *hides* the bug, so the fault must degrade rather than sever. |
| **Why It Matters** | #299: 30+ min then 10h34m of total ingest outage on two production instances simultaneously, with every health surface green, discovered by a human reading a dashboard. There is **no timeout around either enclosing `g.Wait()`** (`steady.go:139`, `runtime.go:686`), so a wedged consumer parks forever. Oracle report §8.6 asks for exactly this contract so "a stuck-but-not-corrupt regression fails loud instead of hanging to a test timeout", and #299's own DoD ("the stall is observable") is recorded as still-open in its closing comment. |

**Open Questions:**

- What deadline constant, and must it scale with post-fault backlog? A long fault window produces a catch-up burst (#299 replayed 10.5h in 24 min), so "caught up within D" would false-positive where "advanced within D" would not.
- Is `client.Events(ctx)` cancellable out of the wedge, or does the pump need its own watchdog? Decides whether the recovery arm may assume no restart.
- Does the pinned atmos version actually contain the v0.2.14 lock split? If not this reproduces an unfixed bug rather than guarding a regression.
- Can the #299 shape be induced without arming the simulator's `FaultPlan`, which `cmd/simulator` cannot reach today?

### ingest-keeps-pace-with-firehose — Ingest throughput does not collapse superlinearly

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Liveness |
| **Property** | The newest event jetstream serves stays within a bounded interval of the newest event upstream has produced, under sustained traffic and CPU pressure. |
| **Invariant** | `Always(tip_lag <= D)` evaluated in a mid-run `ANTITHESIS_STOP_FAULTS` window after a settle period. **Better observable found by evaluation:** compute `tip_lag` from `jetstream_livestream_upstream_cursor` against the world's firehose tip read **in-process** (Q6) — the two are in the **same seq space**, giving an exact lag with **no clock term at all**. That resolves this property's ground-truth open question and removes its "must not run concurrently with clock faults" restriction. The earlier plan (decode the newest frame's `time_us`/`rev` TID against local wall clock) is unnecessary now and would reintroduce a clock confound. `Always` because lag ≤ D must hold on every quiet-window evaluation. Add `Sometimes(readable_log_bytes >= 0.9 * retention_cap)` — #289's cost was proportional to *resident entries*, so without this the property can pass while never entering the regime where the bug lives. **SUT-side instrumentation would be strictly better**: a `jetstream_livestream_tip_lag_seconds` gauge is the metric #289 explicitly asks for and would turn a derived comparison into a direct read. |
| **Antithesis Angle** | **Node CPU throttling** is the direct probe — it tests whether throughput degrades linearly or collapses. Combined with high simulator traffic it drives the resident readable-log set toward its cap, which is #289's precondition. Thread pausing and CPU modulation stress the `appendLocked` critical section (append + readLog append + tombstone `Observe` + a synchronous block flush, all under `w.mu`). Congestion on the relay link creates burst-then-catch-up, which is where a ~1x-real-time consumer never recovers. |
| **Why It Matters** | #289: an O(n²) per-append metrics scan (~545k-element scan on every event; a 5s profile attributed **99.80% of CPU** to one function) throttled ingest to ~400 events/s and accreted a **~4 hour** firehose lag over days on a box that was never down; fixed to ~6,700 events/s. The fix is an accumulator anyone can regress by adding one loop to `readlog.go`. The one existing freshness gauge **cannot detect this failure mode**: it records the *local* time we processed an event, so during #289 it stayed perfectly fresh and the documented alert would never have fired. |

**Open Questions:**

- What ground truth does the workload compare against? Without the simulator's tip over HTTP, the fallback (decoding `rev` TIDs vs. local wall clock) conflates lag with clock skew — and this property must then never run concurrently with clock faults.
- What bound is defensible? Production's lesson was that ~1x real time is insufficient margin; D must survive baseline latency and congestion yet catch a 2x slowdown.
- Does `PendingForDID` deserve its own property? `(partial: confirmed O(n) under RLock at readlog.go:239, and the 4/min/IP fixed-window limiter bounds amplification, so the honest target is /status latency not ingest rate; #289's promised follow-up issue was never filed)`
- Does any other per-append hook carry superlinear cost? A 32M-entry tombstone map's rehash pauses land inside the writer lock; unmeasured.

### compaction-progress-and-tombstone-bound — Compaction resumes and tombstone memory stays bounded

> **Q7: disk faults descoped** — Antithesis has no good ENOSPC, so failure is induced
> by **ctx-cancellation and crash** instead (a node hang expiring mid-`segment.Rewrite`,
> or a crash-kill mid-pass, both exercising the `ctx.Err()` fold at
> `compact_deletes.go:403-415`). CPU throttle gives slowness, not failure. **The
> tombstone-memory arm is only weakly reachable and must be flagged as such:** unbounded
> growth needs *sustained* pass failure, and crash/hang are episodic — after each one the
> next pass succeeds and `Tombstones.Evict` runs. Keep the bound as a cheap standing
> check; do not claim it exercises the leak. ENOSPC stays covered by the existing
> `segment.IOFaultInjector` tier.

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Liveness |
| **Property** | After a fault window that causes repeated compaction-pass failures, the compaction watermark resumes advancing within a deadline, the daemon neither exits nor OOMs, and the live tombstone set does not grow without bound. |
| **Invariant** | In a mid-run `ANTITHESIS_STOP_FAULTS` window: `Always(compaction_watermark_seq_after > before)`. Separately and throughout: `Always(tombstone_set_entries <= K * configured_cap)` — a distinct assertion with its own message, since progress and memory are different failures. `Sometimes(passes_total increased while watermark_seq unchanged)` proves the degraded regime was entered; without it both `Always`es pass on a run where compaction never failed. |
| **Antithesis Angle** | Node CPU throttling makes passes exceed the interval and interact with the 30s trigger-spacing floor and the cap-triggered early-pass path. Node hang expiring mid-`segment.Rewrite` exercises the ctx-fold at `compact_deletes.go:403-415` that exists specifically so a cancelled chunk cannot commit its watermark. *(Q7: a small data-dir volume was the earlier plan for ENOSPC; disk faults are descoped, so induce failure by ctx-cancellation and crash instead.)* Harness must set the compaction interval to seconds (default 4h) and the tombstone cap to thousands (default 32,000,000) or none of this is reachable. |
| **Why It Matters** | Two silent bad outcomes, neither crash-loud. OOM of a mission-critical long-lived daemon whose recovery then has to re-fold the backlog that grew while it was stuck; or unbounded disk growth where deleted records are never physically removed — a T&S obligation, not just capacity. `Tombstones.Evict` is called **only** after `saveCompactionWatermark` succeeds, so every earlier return path evicts nothing, while `Observe` runs on every appended event with **no cap check** — the cap is a *trigger*, not a ceiling. The team reasoned about this leak in the compaction-*disabled* case but not the compaction-*failing* case. |

**Open Questions:**

- Is retry-forever on compaction ENOSPC intended, or should it be crash-loud like the ingest path? `WrapDiskFull` emits "fatal persistence error … then restart jetstream" and then the error is logged and retried. The two readings give opposite verdicts on the same run, so this must be settled before the assertion is written. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Is unbounded `tombstone.Set` growth an accepted trade (shedding a tombstone would permanently over-retain a deleted row — a correctness bug) or a defect? Determines whether memory is an `Always` bound or a `Sometimes` observation.
- How does Antithesis produce sustained write failure — small volume, CPU throttle, or exposing `SegmentIOFaultInjector` via env var?
- Does the timestamp-import ENOSPC path share the retry-forever posture or fail the job terminally? Divergent behaviour on identical conditions would be its own finding.

### bounded-shutdown-with-wedged-subsystem — Shutdown completes within budget even with a degraded subsystem

> **Q13: reframed onto #299, and now non-vacuous.** #316's mechanism (an injected
> crashpoint on a strict-memory VFS) is structurally unreachable here — production wires
> a nil injector. The real finding is **compositional**: `runServe`
> (`cmd/jetstream/main.go:481-503`) blocks on `rt.Run(runCtx)` *first* and creates the
> shutdown-timeout context only after Run returns, so the bounded `stopRun` machinery is
> **unreachable in production**. The earlier vacuity concern is resolved because the
> workload issues the signal itself (Q1's DIY kill) and therefore knows which it sent —
> guard the `Always` on having sent SIGTERM. Expected **PASS** on the nominal path,
> genuinely at risk under faults. Doc defect: stop-grace should be sized
> `CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT`, not `SHUTDOWN_TIMEOUT` alone.

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Liveness |
| **Property** | On a shutdown signal the process exits within its configured budget (`ShutdownTimeout` + `ClientDrainTimeout` + margin) even when a subsystem is blocked, degraded, or mid-operation. |
| **Invariant** | `Always(observed_exit_latency <= budget)` measured from signal delivery to container exit. `Always` because the budget is a stated contract that must hold on every shutdown. Pair with `Sometimes(shutdown signalled while ingest was not advancing or a compaction pass was in flight)` — otherwise the property only ever measures the easy path. **SUT-side instrumentation strongly preferred**: #316's own DoD asks for "a bounded test assertion [that] identifies the blocked lifecycle component instead of relying on the package-wide 10-minute timeout", and a per-`goroutineRoot` exit-latency observation (the names already exist: `manifest_wait`, `orchestrator`, `http_server`, `client_drain`, `verifier_async_errors`, `import_resume`) turns "it hung" into "component X did not return", which a black-box check never can. |
| **Antithesis Angle** | **Uses the DIY SIGTERM from an `anytime_` command (Q1)** — node termination is not a platform fault here, which is an advantage: the workload knows which signal it sent, so the earlier vacuity concern (a crash-kill trivially satisfying `exit_latency <= budget`) is resolved by guarding the `Always` on having sent SIGTERM. Per-`goroutineRoot` exit-latency instrumentation remains valuable but drops from prerequisite to strong preference. Highest-value interleaving is signalling shutdown *while* a fault has a subsystem degraded — network fault on the relay link, node hang expiring, CPU throttle, or a compaction rewrite in flight. |
| **Why It Matters** | **Reframed by evaluation onto #299.** #316's specific mechanism is *structurally unreachable in this topology*: the issue blocks "instead of firing or completing the **injected steady-phase crashpoint**" under the **strict-memory** VFS, and `crashpoint.go:1-3` states production wires a nil injector — neither ingredient exists here. What does carry over is the structural cause #299 shares: a wedged consumer goroutine returns no error, so neither `steady.go:139` nor `runtime.go:686` ever returns, and **neither `g.Wait()` has a timeout**. A container that won't exit gets hard-killed: pebble torn down mid-write and subscribers losing the close frames `client_drain` exists to deliver. In a rolling restart that converts a routine deploy into an availability event. |

**Open Questions:**

- Which goroutine blocks in #316? `(partial: confirmed the hang is at Run's g.Wait() and reproduces under Go 1.26.4 and 1.26.5 and under two test wrappers; the blocked component is not named in the issue and no failure-diary entry exists yet)` — without it this is a detector, not a regression test, and it determines where instrumentation goes.
- Is the intended end-state for a wedged subsystem "exit under its own power" or "hang and be hard-killed"? `Close`'s comments read as though hard-kill is accepted, in which case the property is nearly vacuous — a SIGKILL satisfies it. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Does `ClientDrainTimeout` (10s) exceeding `ShutdownTimeout` (5s) mean shutdown always overruns its stated budget when subscribers are connected, while §7.1 tells operators to size stop grace off `SHUTDOWN_TIMEOUT` alone? If so the documented guidance under-specifies grace by 2x.
- Can an in-flight `segment.Rewrite` delay exit past budget? `removeStaleCompactionTempsFS` existing suggests abandonment is expected, but the timing is unmeasured.

---

## 7. Degradation and resource boundaries

### upstream-fault-never-exits-the-daemon — An upstream-only fault never takes the process down

> **Q15 context:** crash-loud holds on only one of three goroutine paths — the serve path
> is swallowed by net/http, errgroup goroutines hit the exit-0 race, and only raw
> goroutines are deterministically loud. Note the inversion: the **returned-error** guards
> are *more* reliably loud than the panics, because they set `g.err`. So do not treat
> "the process died" as the signal; use the assertion plus the stderr marker.

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | No sequence of upstream (relay/PDS/PLC) faults causes the jetstream process to exit; and conversely, a genuine local persistence failure is not silently swallowed into a retry-with-backoff loop. |
| **Invariant** | `Always(process alive)` across an upstream-only fault window — container running, `/metrics` answering, `phase` still `steady_state`. Sufficient to catch the false-positive direction and needs nothing new in the SUT. Anti-vacuity `Sometimes(a retry attempt failed and was recorded with backoff)` from the backfill retry counters, otherwise the `Always` passes on a run where the retry loop never ran. **SUT-side is much stronger and cheap**: a `Reachable` on the local-error branch of `isLocalRetryError` plus an `Always` that the branch was not taken for an error wrapping an upstream transport error — that distinguishes "classified correctly" from "never exercised", which the black-box check cannot. |
| **Antithesis Angle** | Needs many differently-shaped upstream failures arriving at unpredictable points in the retry loop's lifecycle. Network faults, congestion, and asymmetric bad-node produce timeouts, resets, and partial bodies whose library-generated messages vary run to run. The simulator's `FaultPlan` (once reachable) adds the *application-protocol* faults the network layer cannot: a well-formed XRPC error envelope, a 503 with a body, a truncated CAR, a malformed PLC endpoint — the messages most likely to carry upstream-controlled text into the classifier. The retry loop only runs in steady state over `StatusFailed` rows, so the workload must first cause failures during bootstrap and then keep them failing. |
| **Why It Matters** | This tests the repo's single loudest claimed guarantee, at the one seam where the fatal/transient boundary is decided by **substring-matching an error message**: `isLocalRetryError` (`retry.go:490-499`) matches four generic English fragments (`"ingest:"`, `"append batch"`, `"drain durable repo rows"`, `"complete repo"`), and a `true` propagates — verified end to end — through `processCandidate` → the retry errgroup → `steady.go:117-135` (which swallows only `context.Canceled`) → both enclosing `g.Wait()` calls → **non-zero process exit**. `specs/gotchas.md` already records that error classification here is fragile ground ("There are several copies of the 'is this just cancellation?' classifier — grep them all"). |

**Open Questions:**

- Are the four substrings reachable from an upstream-controlled string? The crux: if xrpc error wrapping cannot place a PDS-supplied body into such a message, the false-positive direction is unreachable and the property collapses to the swallowing direction only. Needs a trace of every error-wrapping site between the xrpc client and `processCandidate`'s `err`.
- Is `isLocalRetryError` intended as a *fatal* classifier or merely a "don't record backoff" classifier? The name says the latter; the propagation path implements the former. If the latter, the defect is at `steady.go:116-136` and the fix location changes.
- Should `scanDue`'s `ParseDID` failure be fatal? A DID from `listRepos` is upstream data; one that failed to round-trip through pebble is our corruption. The code cannot currently tell them apart.

### shed-subscriber-resumes-without-loss — A shed subscriber resumes without loss

> **Q8: RE-AIMED. Shedding is intentional server protection**, and Antithesis *will*
> make our own clients slow, so `Always(no honest client dropped)` would be a guaranteed
> false positive. The property becomes the **recovery contract**: a subscriber dropped by
> the detector reconnects and resumes with no loss and no duplication beyond
> at-least-once. Suggested slug: `shed-subscriber-resumes-without-loss`. The detector is
> also more forgiving than assumed — it needs a *sustained 60s window* of continuously
> far-behind **and** below-floor, with any good batch resetting the streak, so transient
> packet delay will not trip it. The clock arm is dropped (Q1, and it was unit-test
> territory anyway). **Observability gap found:** the drop is a bare `return` with no
> close frame and no reason, so a client cannot distinguish it from a network fault —
> worth a small product fix, since `truncateCloseReason` already exists for it.

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety |
| **Property** | A subscriber dropped by the adversarially-slow detector reconnects and resumes with no loss and no duplication beyond at-least-once. *(Q8 re-aim: the old form — "a prompt client is never disconnected" — is a **guaranteed false positive**, because Antithesis will make our own clients slow and shedding is intentional server protection.)* |
| **Invariant** | **Corrected by evaluation.** `Always(jetstream_subscribe_adversarial_drops_total == 0)` is **unevaluable as written**: `metrics.go:136-141` shows the counter is process-wide and unlabeled, while the topology runs three drivers concurrently and two other properties (`cold-read-bounded-work-per-batch`, `consumer-isolation-under-pathological-peer`) *require* badly-behaved cold readers that would legitimately increment it. The assertion moves to **per-connection, client-side**: `Always("no honest consumer's connection was closed by the server while it was reading every frame promptly")`, with each honest client tracking its own close cause. The global counter is retained only as a corroborating `Sometimes`. `Always` rather than `AlwaysOrUnreachable`: the workload always runs at least one honest consumer. Arm 2 (clock) additionally does **not** need a clock fault — `slowdetect.go:9` has an injectable `now` already driven by four existing tests, so that arm is deterministic unit-test territory and is dropped from the Antithesis scope. |
| **Antithesis Angle** | **One trigger** after Q1/Q8 (arm 2, clock, is dropped — clocks are punted and it was deterministic unit-test territory anyway, since `slowdetect.go:9` has an injectable `now` already driven by four tests). **Node CPU throttling** slows the server's cold path; #300 measured ~340 events/s per subscriber with 10 cold readers on ~11 cores, only ~68x above the 5 events/s drop floor — throttling closes that margin. The detector is also more forgiving than first assumed: `slowdetect.go:14-16` needs a *sustained 60s window* of continuously far-behind **and** below-floor, with any good batch resetting the streak — so transient packet delay will not trip it, and reaching the drop at all takes real sustained degradation. **Profile caveat:** a shed client is >100k behind by construction, so under Profile B's advancing floor its reconnect likely takes the **re-backfill** path rather than the resume path this property is named for — make the reconnect arm a **Profile A** property. |
| **Why It Matters** | The client kicked is exactly the backfilling client that v2's reject-below-floor policy exists to serve. It reconnects, lands in the same active-flushed region, grinds again, is kicked again — a reconnect loop whose cost the *server* pays, self-amplifying precisely when the server is already degraded. The detector receives only the subscriber's cursor (`slowdetect.go:43-76`) — no term for how long `Tail.ReadFrom` took, no hot/cold distinction, no cold-path exemption — so the measured rate is `min(client speed, server speed)` charged entirely to the client. #299's first comment documents the coupling to #300 explicitly. |

**Open Questions:**

- ~~Is dropping a client for server-side slowness intended?~~ **Answered (Q8): yes, intentional server protection.** The property is re-aimed at the recovery contract accordingly.
- The drop sends **no close frame and no reason** (a bare `return` at `handler.go:568-572`), so a client cannot distinguish it from a network fault and the workload must infer via the global counter. Worth a small product fix — `truncateCloseReason` is the *immediately following* function (`:576-598`) and is already used for a close-with-reason at `handler.go:400`.
- Is `SlowLagThreshold`'s absence from the CLI deliberate? `(partial: confirmed runtime.go:285-296 does not set it and no flag exists, so it is pinned at 100,000; intent unknown)` — if an oversight, the harness cannot tune the precondition without a code change.
- Does the block cache cover the active region at all? `(partial: confirmed sealed-blocks-only per replay.go:295-311)` — if #300 is fixed mid-campaign, only the clock arm survives.
- Does the client observe a close frame or a bare EOF on a drop? Decides whether the workload can attribute a disconnect independently.

### cold-read-bounded-work-per-batch — A cold read does not re-do work proportional to the whole active file per batch

> **Q5: #300 is not being fixed soon**, so the mechanism stays live — but this property
> **drops to `Sometimes`-only and is demoted.** Its `Always` on bounded work-per-event is
> not implementable (nothing exports active-path decompressed bytes, and a throughput
> proxy conflates network latency, CPU throttling and the defect). Its honest content is
> reachability evidence that the degenerate regime was entered.
> `consumer-isolation-under-pathological-peer` becomes the primary of the pair.

| | |
|---|---|
| **Priority** | P2 |
| **Type** | Liveness |
| **Property** | A subscriber whose cursor sits in the active flushed region makes progress at a cost bounded per delivered event, rather than proportional to the size of the active segment on every batch. |
| **Invariant** | The honest shape is bounded *work per delivered event*, not "cold reads are fast": `Always` that decompressed-bytes-on-the-active-path divided by events-delivered-from-it stays under a bound — equivalently, that replaying N batches across a fixed active region does not scale with N × active_bytes. **This needs SUT-side instrumentation to be checkable at all**; nothing currently exports active-path decompressed bytes or per-batch walk cost. So the implementable-today form is a `Sometimes` that the degenerate regime was entered (many subscribers in the active-flushed region with an ingest stall), with the `Always` deferred until a counter exists. A workload-side throughput proxy is derivable but conflates network latency, CPU throttling, and the defect, which makes it a poor assertion and only a decent reachability signal. |
| **Antithesis Angle** | The precondition is a *widened* window, which is a consequence of other faults rather than something a test sets up. Node CPU throttling slows the sealer (widening the region) and makes each decode more expensive. Network faults on the upstream link stall ingest, freezing the durable watermark and therefore the readable-log floor — #300's exact widening condition and #299's shape. Many concurrent cold subscribers at spread cursors defeat the 64 MiB block-cache Entry sharing. The combination — stalled upstream plus a fleet of reconnecting subscribers — is what production hit and is trivial for Antithesis to arrange since it controls both links independently. |
| **Why It Matters** | #300 (OPEN, mechanism verified independently): `segment.WalkActiveFS` takes **no offset or resume parameter** and the block cache's only call site is `decodeSealedBlock`, so the active flushed region is re-decoded from byte 0 once per bounded batch. Production measured ~1.5 s/batch across 10 cold subscribers burning ~11 cores "while delivering almost nothing." The claimed guarantee it sits against — no per-client queue, so a slow reader cannot blow up server memory — appears to hold for **memory**; the unbounded resource is **CPU**, which no doc bounds. |

**Open Questions:**

- Is #300 expected to be fixed before this property is implemented? If yes it inverts into a regression guard on the fix and the `Always` becomes implementable because the fix will almost certainly add the counter. If no, only the `Sometimes` is implementable. Determines the whole shape. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- What is a defensible bound? Production's ~340 events/s is ~68× above the adversarial-drop floor, so a throughput bound cannot distinguish "throttled by Antithesis" from "quadratic grind". The bound must be work-per-event, which is why the counter matters more than the threshold.
- Does the active region get a footer-equivalent index at any point before seal? If flushed-block offsets were recorded in memory as blocks are flushed, the fix is small and this becomes a cheap regression test.
- Does the per-walk `Entry` copy add a second cost scaling with delivered events rather than file size?

---

## 8. ~~Clock sensitivity~~ → the sole member moved to concurrency (Q10)

### witnessed-at-monotonic-under-concurrent-ingest — `witnessed_at` stays monotonic with seq

> **Q10: this is a CONCURRENCY property, not a clock property, and it ships EXPECTED TO
> FAIL.** Verified violated today with a perfect clock: `backfill/handler.go:111` freezes
> one timestamp per repo, atmos calls the handler from a worker pool, and
> `DefaultBackfillWorkers = 100`. Inversions in seq order are the expected steady state
> during backfill, so this needs **zero faults** and is unaffected by the clock punt.
> **Recategorised out of category 8 into the concurrency cluster.** The wire clause is
> additionally scoped to runs with no timestamp import (Q4 makes imports reachable, and
> wire `time_us` is `DisplayTimeUS()`). Fix: a one-line ratchet at the `appendLocked`
> choke point; post-fix the assertion moves to seal time.

| | |
|---|---|
| **Priority** | P1 — expected to fail |
| **Type** | Safety |
| **Property** | Event timestamps are non-decreasing in seq order — within blocks, within segments, and across segment indices — so timestamp-cursor replay resolves correctly. |
| **Invariant** | **Corrected by evaluation — the two clauses assert different columns and must not be described as one.** (1) Wire clause: `Always(time_us non-decreasing as seq increases)` from a `/subscribe-v2` stream, **scoped to a run in which no timestamp import mutated the observed range.** Wire `time_us` is `segment.Event.DisplayTimeUS()`, which returns `IndexedAt` when non-zero — so once an import runs (which category 11 now makes reachable) this clause **fires on correct behaviour**, and no baked CSV can avoid it. Enforced as a scheduling constraint, not a caveat. (2) The stronger and import-immune clause is SUT-side and is on the column the documented invariant actually names: a `validateSegmentWitnessedAtMonotonicity` analogue of the existing `validateSegmentSeqMonotonicity` (`manifest.go:750`), wrapped in `Always`, because the manifest is where the ordering is *relied on* by three `sort.Search` call sites and where a violation becomes durable and unfixable. Verified unaffected by import: `segment.Patch` copies the witnessed envelope verbatim and its `eventGuard` rejects any `WitnessedAt` mutation, and timestamp-cursor resolution searches `Min/MaxWitnessedAt` only. **Minimum-viable clause:** (1), under the no-import scope. |
| **Antithesis Angle** | **No fault required at all (Q10).** The violation is produced by ordinary concurrent backfill: `backfill/handler.go:111` freezes one timestamp per repo, atmos calls the handler from a worker pool, and `DefaultBackfillWorkers = 100` (`jetstreamd/options.go:23`), with batches flushing mid-walk every 1024 records into the **shared** writer. So the assertion trips on any run that performs a backfill. CPU throttling widens the interleaving but is not needed. The former clock framing is retained in the evidence file as reactivatable if clock faults are ever enabled. |
| **Why It Matters** | `specs/invariants.md` lists "every event in `seg_N` was witnessed before every event in `seg_N+1`" among seven rules that "must never break", and `docs/README.md` §8 says witnessed_at "has to stay honest and monotonic with the sequence number" — yet **nothing enforces it**. It is stamped once per batch from `cfg.now()` and `appendLocked` never compares it to the previous event; the manifest validates seq monotonicity on every refresh with no witnessed-at analogue. Sealed segments are immutable, so one excursion bakes a bad envelope in forever, and `cursor.go:295-301` *silently falls back* on the inconsistent case rather than failing loud. A forward jump > lookback additionally makes `LookbackFloor` clamp to the newest segment, silently skipping all history for v1 clients and returning the too-old wire contract to v2 clients. |

**Open Questions:**

- Is monotonic `witnessed_at` a guarantee jetstream enforces or an environmental assumption? Documentary evidence says it is a stated rule (and `specs/gotchas.md`, the designated home for accepted limitations, has no clock entry), but zero enforcement exists. Decides whether the fix is a code ratchet or a deployment-docs note; the property runs either way. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Should `witnessed_at` use the monotonic clock? A ratchet preserves "monotonic" at the cost of "honest" — the two halves of the §8 contract conflict under a backward jump and the docs don't say which wins. Decides whether the assertion is "monotonic" or "within ε of true time".
- Does the future-cursor check (`cursor.go:204`) make a backward jump silently demote recent timestamp cursors to live mode, skipping everything to the tip with only `Clamped: true` as evidence? Looks like a third distinct arm that may deserve splitting out.
- Does `segment.Open`/`Reader.Header()` sanity-check `MinWitnessedAt <= MaxWitnessedAt` within a file? If so the intra-file case fails loud and only the cross-segment case is silent.

---

## 9. Reachability and anti-vacuity

These close the gap `specs/notes/2026-06-20-oracle-report.md:218` names by name —
"Nothing proves the *interesting states* were reached: a cold-batch read
happened, a replay spanned a compaction pass, a cutover occurred, a segment
sealed mid-replay" — which `existing-assertions.md` confirms was never
implemented. They are also the preconditions that keep several `Always`
properties above from passing vacuously.

### cold-replay-spans-compaction-rewrite — Cold replay overlaps a compaction rewrite

| | |
|---|---|
| **Priority** | P2 |
| **Type** | Reachability |
| **Property** | At least once per run, a cold (disk-backed) `/subscribe` replay is in flight over a sealed segment index at the moment a compaction pass rewrites that same index. |
| **Invariant** | `Sometimes(coldReadsDelta > 0 && subscribers > 0 && rewrittenDelta > 0 && rewrittenIndexWithinReplayBand)`. `Sometimes` is correct because this is a rare *semantic state* that should occur at least once, not an invariant holding on every evaluation; `Reachable` would be weaker since the condition — not merely the callsite — carries the information. All observables exist: `jetstream_subscribe_cold_reads_total`, `hot_reads_total`, `subscribers`, `jetstream_compaction_segments_rewritten_total`, plus a changed `checksum` at an unchanged `index` across two `listSegments` polls to identify *which* index was rewritten and whether its band contains the subscriber's cursor. |
| **Antithesis Angle** | The interleaving is microseconds wide on a warm local disk and cannot be forced by a `go test` harness. Node throttling stretches the cold block-decode enormously (#300: ~1.5 s/batch for 10 cold subscribers against a ~200 MB active file) and independently slows the rewrite, varying which wins; a network fault between workload and jetstream stalls the websocket writer mid-batch. Reachability levers are all env-exposed: tombstone cap 1, low compaction interval, small readable-log retention. No fault beyond the always-on defaults required. |
| **Why It Matters** | Closes the first state named unproven in the oracle report. The compaction/serving interleaving is the mechanism behind #156 and the dismissed #57, and the live-tail `/subscribe` tier (#25) is still absent/partial after 455+ hours open. `specs/notes/2026-06-12-compaction-cache-invalidation-design.md` explicitly declines to cancel in-flight subscriber reads, so there is a **documented open window whose width nobody can currently measure** — which is why this is reachability rather than safety: asserting "no cold replay ever emits a compacted-away row" would contradict a documented non-goal. |

**Open Questions:**

- Is "the rewrite landed inside the band the replay was reading" observable precisely enough by polling, or does it need a ~5-line SUT-side counter in the block-cache invalidation path?
- Can the block cache's `generationBySegment` counter be exported to give an exact rather than inferred signal? `(partial: the counter is specified in the design note; the implemented internal/subscribe/blockcache.go was not read)`
- Should the narrow safety contract the design note *does* claim ("new cold reads after the refresh hook cannot hit stale blocks") be its own catalog entry? Deliberately excluded here to avoid one assertion message covering two claims.

### segment-generation-changes-under-active-download — A segment is rewritten under an active ranged download

> **MERGED into `ranged-download-never-splices-generations` by evaluation.**
> `segmentfetch_test.go:339` (`TestFetchSegmentGenerationSwapRestartsCleanly`)
> already swaps the file mid-download via If-Range→200 and asserts no splice —
> a **stronger** assertion than this property's `Sometimes`, with sibling tests
> covering If-Range-ignoring proxies and mid-body resume. The residual risk is
> server-side and narrow (date-form `If-Range` against 1s-granularity mtime).
> Evaluation also found the compaction-only framing wrong: an import `Patch` is
> a second generation-change source that does **not** increment
> `jetstream_compaction_segments_rewritten_total`. That survives as
> `import-patch-is-a-generation-change-source` in category 11. Retained below
> for its evidence trail; do not implement separately.

| | |
|---|---|
| **Priority** | ~~P2~~ merged |
| **Type** | Reachability |
| **Property** | At least once per run, a sealed segment's generation changes (its `getSegment` ETag differs) between two part-requests of a multi-part ranged download of that segment. |
| **Invariant** | `Sometimes(partETag != firstPartETag \|\| partStatus == 200)`. `Sometimes` because it is a rare, meaningful, non-trivial state — and it is the precondition for `ranged-download-never-splices-generations`, so a vacuous `Sometimes` here would make that `Always` vacuous too. Observed entirely workload-side: fetch part 0 with `Range: bytes=0-(P-1)`, record `ETag = E`, then fetch subsequent parts with `Range` + `If-Range: E`; a 200 instead of 206, or a differing ETag, is the state. `http.ServeContent` supplies the If-Range semantics that make this sound. |
| **Antithesis Angle** | Requires a compaction rename to land *between* two part requests. Under `go test` the whole download is one `sendfile(2)` so the window is effectively zero. Antithesis supplies the missing ingredient three ways: baseline latency and congestion stretch each part fetch into tens-to-hundreds of ms; node throttling slows the rewrite and the serve independently; a network fault mid-download forces the resume path rather than the happy path. Needs no faults beyond the defaults. |
| **Why It Matters** | Closes the "a segment sealed mid-replay" / "a replay spanned a compaction pass" pair on the archive-download surface. `internal/client/segmentfetch.go` contains a complete generation-detection retry loop built for exactly this state — `errSegmentGenerationChanged`, `fetchSegmentGeneration`, `maxGenerationAttempts` with the error text "(compaction churn?)" — and **nothing in the repo proves that loop has ever executed.** `maxGenerationAttempts` is a liveness cliff whose sufficiency is therefore unmeasured, structurally identical to the swarm fault plan's "zero margin, no assertion" retry ceiling. |

**Open Questions:**

- Should the property also prove the *client's* recovery loop ran, not just the wire condition? As specified it is workload-only; covering the client's loop needs a counter or hook in a library whose public surface is deliberately minimal.
- What are the concrete values of `maxGenerationAttempts` and `partSize`? They govern both the reachability rate and whether frequent rewrites turn the companion safety property into a legitimate download *failure*, which would need a third liveness-flavoured entry.
- Is part size configurable from outside the client? Irrelevant if the workload uses its own HTTP client; load-bearing if it drives the real client.

### cutover-completes-under-upstream-disruption — Cutover completes while the upstream link is disrupted

| | |
|---|---|
| **Priority** | **P0** (raised from P1 by evaluation: the only property reaching a seam the existing harness structurally cannot — `BarrierBeforeCutover` removes the race by design and the topology refuses to port it, while `SetSubscribeReposDisconnectSchedule` fires at a fixed frame count so never at the deciding moment. Needs no clock or termination faults and no SUT changes) |
| **Type** | Reachability |
| **Property** | At least once per run, the `merging → steady_state` phase transition completes in a window during which the upstream relay/PDS link was actually disrupted. |
| **Invariant** | `Sometimes(phaseTransition_merging_to_steady_delta > 0 && (reconnectsDelta > 0 \|\| backfillFailedDelta > 0 \|\| sequenceGapsDelta > 0))`. `Sometimes` because it is a meaningful state that must occur at least once; the disruption conjunct is what keeps it from degenerating into `Sometimes(true)` — a bare "a cutover occurred" is true of every healthy run and would not have caught #262, #115, #112 or #111. Observables all exist: `jetstream_orchestrator_phase_transitions_total{from="merging",to="steady_state"}`, `livestream_reconnects_total`, `backfill_failed_total`, `livestream_sequence_gaps_total`. |
| **Antithesis Angle** | The disruption is native to the platform and needs no simulator fault plan: a network fault or partition between the jetstream and simulator containers hits the `subscribeRepos` websocket and the `getRepo`/`listRepos` calls simultaneously and asymmetrically, at a platform-chosen moment. Strictly stronger than `SetSubscribeReposDisconnectSchedule`, which fires at a deterministic per-connection frame count and therefore never at the moment cutover is deciding. **This property is also the strongest justification for the two-container split** — faults are container-level, so co-locating jetstream and the simulator makes it unreachable by construction. |
| **Why It Matters** | Closes "a cutover occurred" and strengthens it. Cutover is where the expensive bugs live: #262 (crash mid-backfill after delete→reactivate; merge-tail compaction erases the re-backfilled create) and the #111/#112/#115 seq-seed triad. The existing harness reaches cutover only *quiesced*, behind a `BarrierBeforeCutover` gate production does not have — added because the un-barriered version was flaky, justified by a production recovery mechanism (steady-state re-fetch from the persisted cursor) that the tier then never runs. |

**Open Questions:**

- Which disruption signal is the right conjunct? All three candidates are process-lifetime counters, so attributing an increment to the merge window depends on sampling at phase edges — and a container restart resets them. If none attributes cleanly, the fallback is for the workload to record the disruption from its own side.
- Can `merging → steady_state` legitimately occur more than once on one data directory? `crashpoint.AfterMergeCleanupComplete`'s comment says recovery re-enters `PhaseMerging` and must converge, so at least once is legitimate — but a repeated transition might itself deserve an `Unreachable`.
- Does an un-barriered cutover under Antithesis actually lose a record, and if so is that a production bug or proof the barrier encodes a real requirement? `(partial: the gate's mechanism and justification were read in restart_harness_test.go; the production steady-state re-fetch path was not traced)`

---

## 10. Absolute fidelity to upstream

**Added by evaluation.** Every property in categories 1–9 is *relative* —
differential between two jetstream readers, self-consistency, structural, or a
metric threshold. That inverts the existing harness's own rule (issue #35:
ground truth "derived from simulator world state + firehose history, **never
from the client or server**") and means any *uniform* transformation defect
passes: a wrong dictionary, a payload re-encode, a column decode off-by-one.
These three restore an absolute reference.

### firehose-ground-truth-coverage — Retained events match what upstream actually published

> **Implementation status (2026-08-10, stage 4): IMPLEMENTED.** Lives in the
> merged sim+oracle binary (`cmd/simoracle`, serve mode in the simulator
> container). Expected side: a continuous in-process drain of
> `ExpectedEventLogFromFirehose` restricted to kinds
> `delete`/`account`/`identity`/`sync`, with the mandatory ring guard (an
> `Always` that fails loud if the ring floor overtakes the drain watermark,
> plus a backlog `SometimesGreaterThan` pressure gauge). Lower bound C0 =
> `jetstream_livestream_upstream_cursor` at first `phase == 3`, re-baselined
> forward on any `sequence_gaps_total` increment (an upstream gap is
> environment loss, not SUT loss). **Upper bound via settling**: a cursor
> sample taken at time T becomes assertable only after `listSegments` later
> shows a segment absent from the listing at T — a seal strictly after the
> sample proves every row durable at T is in sealed segments; samples are
> discarded on restart (process-start-time change), phase exit, or cursor
> regression. Checks run from `anytime_ground_truth_check` (1-in-8 draw,
> `ANTITHESIS_STOP_FAULTS` quiet window, client → loopback control endpoint);
> an attempt is VOIDED (logged + `Reachable`-marked, retried in-budget, never
> asserted) on restart/phase-exit/cursor-regression/archive-read failure.
> The `Always` is `CompareEventLogCoverage` with `Seq` zeroed both sides for
> `delete`/`account`/`identity`; **sync rows get absorption semantics**
> (exact, or a same-DID sync row at a strictly greater rev; otherwise
> deferred to the trace, never asserted) because a fault-failed inline
> resync legitimately defers or stale-drops the row while the durable
> cursor passes it — found empirically, mechanism in the evidence file.
> Anti-vacuity `Sometimes` on an account-delete row and a sync row in the
> window, fed by a steady-state marker pump (silent-mutation syncs on
> dedicated hidden accounts only — honest no-op syncs are
> verifier-replay-dropped and would false-positive).
> Full `Compare`/`Reconstruct` deliberately NOT gated: trace-only behind
> `SIMORACLE_FULL_COMPARE=1`. Ordering/duplication stay uncheckable
> (seq-space finding unchanged).

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | Every permanently-retained event the simulator's firehose actually published, at a relay cursor jetstream reports as durably persisted and above the merge cutover, is present in jetstream's served archive with a byte-identical payload — measured against simulator firehose history, not against a second jetstream reader. |
| **Invariant** | **(As shipped, stage 4 — the durable-cursor upper bound did not survive implementation; the earlier wording is retained in the evidence file's history.)** `Always` via `oracle.CompareEventLogCoverage(want, got)` with `Seq` zeroed on both sides for kinds `delete`/`account`/`identity`; **sync rows get absorption semantics** (exact, or a same-DID sync row at a strictly greater rev, else deferred to the trace — never asserted), because a fault-failed inline resync defers the repair asynchronously while the ordered stream and cursor advance: "durable-or-lost, never in-flight" is false for sync rows. `want` = accumulated `ExpectedEventLogFromFirehose` called **in-process** (Q6), restricted to firehose seqs in `(C0, settledU]`. **Upper bound `settledU` is a settling watermark, not the raw durable cursor `C`**: a `C` sample taken at time T becomes assertable only after `listSegments` later shows a segment absent from the listing at T (a seal strictly after the sample puts every row durable at T into sealed segments — the raw gauge alone cannot exclude rows still in the invisible active segment); samples are discarded on restart, phase exit, or cursor regression. `C0` = the **simulator tip** at first observation of `jetstream_orchestrator_phase == 3` (the merge filter legitimately drops bootstrap-era rows — `isBackfillRevFilteredKind` covers commit kinds **plus `KindSync`**, `KindDelete.IsCommit()` is true — and the tip also excludes every bootstrap-era gap or shed), **re-baselined forward to the tip on any increment of `sequence_gaps_total` or `verify_queue_dropped_events_total`** (relay-floor gaps and atmos verify-queue shedding are designed loss the check must not blame on the SUT; both counters are also compared pre/post inside each check, voiding on delta). `got` = `NormalizeEventLog` over the workload's own sealed-archive fold, `Seq` zeroed. Mandatory anti-vacuity `Sometimes` on an account-delete row and a sync row in the window, plus `Sometimes` that a check found every sync row exact-or-absorbed. **Explicitly not** `CompareEventLogs`/`Multiset` (seq spaces differ) and **not** `CompareEventLogsCompacted*` (jetstream-space watermark — retires the topology's "free win" claim for the over-drop gap). |
| **Antithesis Angle** | The value is the *absoluteness*, not a specific fault. Two seams matter as shipped: aggressive compaction concurrent with the read tests whether a retained-forever kind can be collateral damage of a rewrite; and crash-kill is where the settling watermark earns its keep — settled rows live in sealed segment files, so a rollback can regress `relay/cursor` and `seq/next` without touching them, while every unsettled sample is discarded on the restart. (The pre-Q6 "partition pushes the observed side through `backfill-loss-is-never-silent`, so the two cross-check" angle is retired: that cross-check needed two independently faultable readers, and after the merge the privileged container's archive read shares the upstream fault domain — Q6 consequence 2. The check runs in `ANTITHESIS_STOP_FAULTS` quiet windows instead, with the void discipline absorbing DIY kills the window cannot suppress.) |
| **Why It Matters** | The archive's core product claim, asserted by nothing before this. A missing `account`-delete row means a consumer never learns an account was deleted and serves its records forever — deletion compliance, not staleness. |

**Open Questions:**

- Ordering and duplication are not checkable from a container. `(partial: the only bridge is an unexported method on an unexported type whose eight call sites are all _test.go, fed by an in-process hook; segment/event.go:70-74 states UpstreamRelayCursor "is not on any subscriber wire and the current segment block format does not persist it". Coverage/loss survives; order and duplication do not.)`
- `create`/`update`/`create_resync` rows are excluded because compaction legitimately erases superseded materializations and the compacted comparators cannot be driven from firehose-derived rows. `(partial: root-caused to filterCompactedExpectedRows' seq-space assumption)`
- `C0` approximates the merge cutover cursor by sampling at first `phase == 3`; no metric exposes it directly. The approximation errs toward shrinking the window, which is safe but unquantified.
- ~~If the workload falls behind the simulator's firehose ring, expected rows disappear and the check **silently narrows rather than failing**. Needs its own ring-coverage guard, or a very large ring.~~ **SATISFIED (stage 4):** both. The drain owns a loud ring guard (`Always("the ground-truth firehose drain never falls behind the simulator ring floor")`, plus a backlog-pressure `SometimesGreaterThan` and trace stats), further checks are refused after a violation, and the compose ring is 200,000 deep.

### archive-root-matches-authoritative-commit — The archive reconstructs the authoritative repo root

> **DROPPED (Q18, 2026-08-02).** `Compare` against `GroundTruthFromWorld` is judged
> sufficient, and dropping this removes the last SUT-side additions from the plan: the
> ~50–60 LOC of simulator `getLatestCommit`/`getBlocks` handlers, the `?format=json`
> arm on `/status`, and the `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS` exception.
> **Forgone, deliberately:** `Reconstruct`'s MST fold and the DID-doc→PDS authority
> resolution are different code from `Compare` (a bug that archives every event
> correctly but reconstructs wrongly is invisible to `Compare`); three in-process
> concurrency seams become unreachable; and `repoexport` loses its only coverage.
> Retained below for the evidence trail. See `open-questions.md` Q18.

| | |
|---|---|
| **Priority** | ~~P0~~ dropped |
| **Type** | Safety |
| **Property** | Whenever jetstream's reconstruction of a DID's repo from its own archive reports the same head rev as the authoritative PDS, the MST root it computes equals the authoritative commit's `data` root. |
| **Invariant** | `Always` on the implication `LocalLatestRev == AuthoritativeRev ⟹ Match`, per DID over `repoexport.VerifyReport` from `GET /status?tab=accounts&did=<did>` on the **public** port. Conditional because the archive legitimately lags the authoritative head under live traffic; equal revs pin both sides to one signed commit whose `data` root is fixed, so any archived-content divergence becomes a root change. Mandatory anti-vacuity `Sometimes(a report was produced with LocalLatestRev == AuthoritativeRev)` — otherwise the implication is satisfiable by "the revs never match". Reports that returned an error are excluded and must **not** be asserted `Unreachable`: verification crosses the jetstream→simulator link, so injected faults produce errors legitimately. Strictly stronger than any row-by-row compare because it is **content-addressed** over the DID's entire current record set. |
| **Antithesis Angle** | Three seams inside `Verify` need real timing. `Reconstruct` deliberately snapshots `ActiveSegmentPaths()` **before** `SelectBlocksForDID()` so a segment sealing in the gap is covered twice rather than zero times — its comment names the alternative "the spurious-mismatch bug class". `PendingEvents` folds the writer's unflushed events, putting a flush race inside the oracle. And a crash-kill mid-verification, or a compaction rename between bloom selection and segment open, tests `replaySelectedBlocks`' claim that a stored block index never points past the file. |
| **Why It Matters** | An in-product cryptographic fidelity oracle with exactly one non-test caller and zero test or mutation coverage. It is the only surface in the product that *folds the archive* rather than reading metadata — without it, `/status` reports rev and record counts from the `repo/<did>` pebble row, precisely the surface `durable-metadata-never-ahead-of-segment-data` says can lie. One `Match == false` catches #156, #262, and the #53/#168 family in a single number. |

**Open Questions:**

- **The simulator does not implement the two XRPC methods `Verify` resolves to.** `(partial: empirically confirmed 404 on both com.atproto.sync.getLatestCommit and com.atproto.sync.getBlocks against a running standalone simulator; the DID-doc/PDS half works and listRepos already returns head+rev, and repoState already persists Rev/DataCID/CommitCID, so the cost is ~50–60 LOC plus two exported world accessors)` — corrects the gap description's "no new SUT code" premise.
- Is HTML scraping of `/status` acceptable, or should a `?format=json` arm be added? A silently-unparseable page makes the assertion pass vacuously; `VerifyReport` is already a plain struct so the JSON arm is ~15 LOC. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Which DIDs, at what rate? Each call is a full bloom-pruned archive fold competing with ingest for CPU. If the answer is a rotating sample per quiet window, this is a sampling detector rather than a full audit and the catalog should say so.
- Does a deleted or deactivated account yield an error, or a report with an empty authoritative rev that could compare equal on both sides and produce a spurious pass?
- `verify.go:178` is the last remaining `LoadFromCAR` (not `LoadCompleteFromCAR`) call site after the #168 migration. Safe today (single-block CAR it just built); confirming it is deliberate matters because a multi-block change reopens #168's hole inside the verifier.

**Config dependency:** needs `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true` (default 4 req/min/IP). This is a **narrow, specific exception** to the topology's "do not reuse the committed `.env`" — that advice targets `JETSTREAM_SKIP_MERGE_DISCOVERY`, which must stay off.

### unrepresentable-data-dropped-never-coerced — Unrepresentable data is dropped, accounted for, and never coerced

> **Q16: assert at the choke point, not the call sites.** Put the `Unreachable` inside
> `DropMetrics.AddDropped` (`drop_metrics.go:123`) for
> `source == backfill && reason == missing_block` — structural emptiness is a claim about
> call sites that do not exist *yet*, so one line at the counter catches any future one in
> any package. Two corrections: `LoadCompleteFromCAR` guards only **two of three** download
> paths (the bootstrap path relies on atmos doing `CheckComplete` internally, which makes
> this also an atmos-bump tripwire), and #53/#168 were **loud failures at the wrong
> severity, not silent subsetting** — do not cite #168 as an observed instance. Be honest
> that the cell catches only the *polite* downgrade (drop **and** count).

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | On upstream data that is spec-invalid or unrepresentable in jetstream's segment columns, the archive contains the surviving siblings, never a coerced or truncated form of the offending value; every drop is accounted for on `jetstream_ingest_dropped_events_total{source,reason}`; and the escalation is the width the path's contract specifies, never wider — no matter which ingest path delivered the repo. |
| **Invariant** | Four `Always` clauses plus one `Unreachable`. (1) **Survivors, against ground truth:** for every lie the workload generated, the benign sibling's exact coordinates — handed to the workload by the world, never read back from jetstream — are present. This is the escalation-width assertion. (2) **No coercion:** no archived row carries a ledgered lie's coordinates, nor a prefix or truncation of them; stated against ground truth because `ValidateEvent` runs before append on both paths, so checking archived column widths would prove nothing — a truncating encoder would pass. (3) **Accounting:** scraped counters ≥ `oracle.ExpectedDropFloors(ledger)` for every pair; floors not exact counts, per that function's own doc. (4) **No silent whole-repo loss:** a DID whose lie escalated to a repo failure appears in a failure surface, never merely absent. And `Unreachable("ingest dropped an event on the backfill path for reason=missing_block")` — that series is **structurally empty** (the backfill package's only three drop sites are `invalid_rev`, `field_too_long`, and the `splitRecordPath` pair, and a missing block is fail-loud twice), so an increment means the backfill path has begun silently dropping ops. Anti-vacuity `Sometimes` per `(source, reason)` pair the workload generated. |
| **Antithesis Angle** | The deterministic tier reaches the polite case; the **fault interleaving** is new. During bootstrap both paths see the same repo, so which path a record arrives by — and therefore which escalation applies — depends on whether `getRepo` succeeded. Antithesis does not respect the budget the deterministic swarm sizes faults against, so the budget-exceeding regime becomes the default. The merge filter then arbitrates: a backfill that completed at head rev while having gate-dropped an op is licensed to erase the live row that carried it, with `merge_events_dropped_total` as the only trace. |
| **Why It Matters** | `AGENTS.md` states this guarantee in three parts and it was absent from the claimed-guarantees table. It is also the only claimed guarantee specifying **per-path escalation granularity**, which is the part that silently widens. m042's own failure-mode note is the sharpest statement of stakes: escalating the per-op arm to discard siblings is "permanent, metric-invisible data loss that the drop counters **actively mask** (they report exactly the drops the operator expects to see)." That masking is why clause (3) cannot substitute for clause (1). |

**Open Questions:**

- Can a lie be steered to arrive by different paths across runs? Without it, clause (1) is escalation-width coverage only and the merge-filter arbitration is decoration. `(partial: field_too_long rides both paths; invalid UTF-8 is backfill-only — CBOR text string on the wire vs. byte string in an MST node; whether a truncated getRepo reliably steers a specific record live-only is untraced)`
- Is `{backfill, missing_block}` provably unreachable or merely unreached? `(partial: confirmed structurally fail-loud with zero call sites; intent nowhere stated, and a future "tolerate partial CARs" change would flip the assertion from a contract to a false alarm)` `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Prometheus counters reset on process death while `ExpectedDropFloors` accumulates over the world's lifetime. The comparison must be reset-aware or scoped to a restart-free interval; getting it wrong produces a false failure on every kill.
- `GenerateAdversarialOpForTest` holds `w.mutationMu` for its duration, so the generate endpoint serialises against the simulator's own traffic generator — an unmeasured rate ceiling.

## 11. Operator-triggered archive mutation

**Added by evaluation.** The timestamp-import subsystem (~2,723 non-test LOC plus
`segment/patch.go`) is the only path besides compaction that mutates a sealed
segment in place, the only bearer-authenticated surface in the system, and it has
**zero properties and zero mutants**. Its own issue #269 records the missing
coverage as an unchecked DoD item: *"Oracle coverage for import-then-rewrite
(currently absent — why this went unnoticed)."* Verified still absent.

### imported-timestamp-survives-rewrite — An imported display timestamp survives every later rewrite of history

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Reachability |
| **Property** | Once an import job reports `complete` for a CSV row naming a path, every event jetstream subsequently serves for that path carries the imported `time_us` — in sealed segment bytes, on `/subscribe-v2`, and through the archive-download client — and keeps carrying it across a later update of the same record, a `#sync` resync, a delete-compaction pass, and a process restart. |
| **Invariant** | `Always`, differential against the CSV the workload itself submitted: after each of {update, resync, compaction pass, restart}, re-read the path three independent ways — live tail, `cursor=0` cold replay, and a `listSegments`→`getSegment`/`getBlock` fold — and assert `time_us == importedMicros` on every occurrence. Second `Always` with its own message: no served row for the path ever carries a **third** value, which is what separates #269's erasure mechanism from the stale-stamp mechanism of the documented partial-rule-set limitation. Third `Always`: `listSegments`' `minWitnessedAt`/`maxWitnessedAt` are unchanged across the import — display time moves, the witnessed envelope must not. `Unreachable` SUT-side on the `ingest: timestamp stamp` append-error branch (`writer.go:416-419`), where a rule-store lookup failure refuses admission of a live firehose event. Mandatory anti-vacuity: `Sometimes(import_segments_patched_total > 0)`, `Sometimes(import_rows_mutated_total > 0)`, `Sometimes(a post-import update of an imported path was delivered)`, `Sometimes(a compaction pass rewrote a segment holding an imported row)`. |
| **Antithesis Angle** | The fix's correctness rests on an ordering argument in a comment — rules activate, *then* `ForceRotate`, *then* patch — so the interesting interleavings are all timing. CPU throttling stretches the gap between `db.Ingest` making SSTs durable and `ReloadCollections` refreshing the resident collection filter; a record updated inside that gap is born unstamped *after* its rules are durable and then supersedes a patched row. Crash-kill between rule ingest and rotate leaves rules resident with the active segment unsealed. The stamper is the sharpest target: it runs **inside `w.mu`** for every materialization whose collection is resident, doing 1–3 pebble `Get`s and, on a `specific_version` hit, a full `cbor.ComputeCID` over the payload — and the gate is per *collection*, so one CSV line naming `app.bsky.feed.post` puts that cost on essentially all traffic. |
| **Why It Matters** | #269 is a validated, maintainer-fixed data-loss defect whose body states the mechanism was "confirmed with executable tests against the real patch → tombstone → rewrite pipeline for both scenarios": an update→compaction drops the superseded create carrying the imported value, and a `#sync` resync→compaction drops every materialization row and re-downloads with `IndexedAt = 0`. The fix's second half is on the **universal critical path** — `Stamp` runs from `appendLocked` for every event and a failure there refuses admission — which is why this is P0 despite the subsystem being operator-gated. Erasure is silent and permanent: the row displays a plausible `witnessed_at`, no metric moves, and the operator's CSV is already consumed. `docs/README.md` §8 frames the imported value as a trust-and-safety requirement. |

**Open Questions:**

- Is the operator-triggered import in scope for this campaign at all? `(needs human input — check `open-questions.md` first; most were settled in the interview)` — genuinely unresolvable from code, docs, issues, or the scratchbook.
- Must the resync clause be `AlwaysOrUnreachable`? **Q6 resolves the trigger** — `world.GenerateSyncForTest` is a direct in-process call now, so the clause can be a plain `Always`. `(partial: confirmed KindCreateResync is a materialization so the stamper covers it)`
- Can a row be born **unstamped** after its rules are already durable? `ImportRulesFromCSV` ingests SSTs and only then calls `ReloadCollections`; inside that window `Stamp` returns early on the stale collection gate. If reachable, that row supersedes a patched row and compaction erases the imported value — #269's exact outcome, post-fix.
- Does the per-append stamper collapse ingest throughput? A pebble `Get` (plus possibly a CID recompute) inside the writer lock, with no metric and no throughput test — structurally #289's shape. Probably deserves its own property paired with `ingest-keeps-pace-with-firehose`.
- **Scheduling conflict:** verified that any successful import makes `witnessed-at-monotonic-under-concurrent-ingest`'s wire clause fire on correct behaviour, and no baked CSV can avoid it.

### import-patch-is-a-generation-change-source — Import rewrites sealed segments too, and the compaction-only signals miss it

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety + Reachability |
| **Property** | A `segment.Patch` changes a live sealed segment's generation in place — same index, new header checksum, new `getSegment` ETag — while `jetstream_compaction_segments_rewritten_total` stays flat; across that window an advertised index stays servable, a multi-part ranged download validated against one ETag never yields mixed-generation bytes, and no compaction rewrite is ever in flight on the same segment path simultaneously. |
| **Invariant** | `Sometimes(a sealed index's getSegment ETag changed while compaction_segments_rewritten_total was unchanged and import_segments_patched_total increased)` — the import-attributed generation-change signal three existing properties lack, and the precondition keeping the two `Always`es below non-vacuous. `Always`: the assembled bytes' own `ReadSealedHeader` checksum equals the single validated ETag — the exact check `ranged-download-never-splices-generations` specifies, now with an import supplying the rename. `Always`: an advertised index never returns 404 or non-readiness 5xx during an import Phase C — same window as `advertised-segment-always-servable` but entered from a request-handler goroutine, so a distinct message. ~~`Unreachable` × 4 using the messages already in `segment/patch.go`~~ — **retired by Q15**: all four fire *before* the tmp file is created (`patch.go:135-140,:161-164,:208-211,:241-247`; tmp at `:284`) and leave the source byte-identical, so the error return *is* the corruption-prevention working — the cross-row `eventGuard` violation (`:186-189`), the `DIDBloomOffset` padding rejection (`:135-140`), the changed-uncompressed-size guard, the block-index-length guard. Unlike the five `readlog.go` panics these are already returned errors, so converting them does **not** change failure shape. Fifth `Unreachable`, SUT-side: a compaction `Rewrite` and an import `Patch` in flight on the same path at once. `Sometimes`: an import Phase C blocked on the rewrite lock held by a compaction pass, and the converse — otherwise the mutual-exclusion assertions pass because the two never met. |
| **Antithesis Angle** | The rename→refresh window is microseconds on warm local disk and the whole download is one `sendfile(2)`, so a `go test` harness cannot force it. Antithesis supplies it via baseline latency and congestion stretching each part fetch, node throttling varying whether the patch or the serve wins, and a mid-download fault forcing the resume path — the only path on which splicing is possible. The import path adds a surface compaction lacks: Phase C runs `CompactionRewriteWorkers` goroutines each doing decompress→mutate→recompress→fsync→rename, so throttling multiplies windows per pass, and `withRewriteLock` serialises it against compaction — a lock the workload can actively contend by submitting an import while compaction fires every 5s. |
| **Why It Matters** | Three existing catalog entries attribute sealed-segment mutation solely to compaction and are wrong at this commit. `jetstream_compaction_segments_rewritten_total` has exactly one increment site and **an import `Patch` does not touch it** (import folds into a disjoint `Subsystem: "import"` family), so during an import-driven generation change `cold-replay-spans-compaction-rewrite`'s workload sees a changed checksum at an unchanged index with `rewrittenDelta == 0`: its reachability signal does not merely miss the state, it **mis-reports** it. The `DIDBloomOffset` guard is the loudest single finding: its own comment explains that source padding between the block index and the bloom "would be silently reinterpreted as bloom bytes **under a freshly-valid checksum**" — the one place a corrupt file could persist with a checksum that verifies. And `withRewriteLock` is a bare mutex whose entire correctness argument is a doc comment, the posture #244's post-mortem condemned. |

**Open Questions:**

- Is the operator-triggered import in scope at all? `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Should the three affected entries be amended rather than layering a correction here? Minimal fix: add `import_segments_patched_total` as an alternative conjunct to `cold-replay-spans-compaction-rewrite`'s `Sometimes`, and change both download properties' Angle from "compaction rename" to "compaction or import rename".
- Is `importTouchedSegments`' vanished-segment skip a silent partial import? A segment removed between Phase B and Phase C is skipped with a `logger.Warn` only and the job still reports `complete`.
- Does the zero-mutation early return need its own reachability marker? `Patch` skips the rename and does **not** fire `OnSegmentCompacted`, so `SegmentsExamined > 0 && SegmentsPatched == 0` is the "matched nothing" signature the anti-vacuity guards must distinguish from success.

### import-converges-under-crash-and-resubmission — An interrupted import converges to the same end state

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety + Liveness |
| **Property** | An import job interrupted by a crash, a graceful shutdown, or a terminal failure converges to the same end state as an uninterrupted import — automatically for a crash or pause, and after one re-submission of the identical CSV for a terminal failure — with the same imported display value on every affected path and no segment double-patched or left unpatched. |
| **Invariant** | `Always`: end-state equality — once the job (or its re-submitted successor) reports `complete`, every pinned path's served `time_us` equals its CSV target, and a further submit of the same file reports `segmentsPatched == 0` and `rowsMutated == 0`. `Always`, distinct message, on the invariant the checkpoint exists for: `segmentsApplied` is non-decreasing across restarts of the same job and equals `segmentsToApply` at `complete` — a regression means done markers were lost. `Unreachable`: a job reported `complete` while any pinned path still serves its pre-import value — the "checkpoint lied" failure, and the only one an operator would never notice. **Two** mandatory `Sometimes` (the third lost its trigger to Q7 — see below), each proving a **documented** path was taken rather than that a bug is absent: the `SkipBucket` resume arm; a terminal failure followed by a successful re-submit (the §8.1 remediation contract); and the failed job's error naming the `ForceRotate`/`ErrClosed` accepted limitation — which **must be reachable**, because asserting it never happens would contradict `specs/gotchas.md`. |
| **Antithesis Angle** | Crash-kill during Phase C between two `OnSegmentApplied` checkpoints is the core interleaving; unlike the strict-FS tier, which models power loss at four named `CrashPointPatch*` seams on a `vfs.MemFS`, Antithesis crashes anywhere on a real filesystem, so it also reaches the pebble checkpoint write, the manifest refresh, and the record persist. The `ErrClosed` window needs the **graceful** termination variant specifically — it opens only when the orchestrator's close of the steady writer beats the import context's cancellation. Node hang expiring during `Runtime.Close`'s import drain exercises the deliberate "leave pebble open rather than panic under a late checkpoint" branch, whose timing nothing measures. |
| **Why It Matters** | The convergence claim is stated verbatim as a guarantee in `docs/README.md` §8.1 and it is **load-bearing for two accepted limitations that would otherwise be defects**: a shutdown racing the preamble marks a resumable job terminally failed, and a failed rule ingest leaves a committed *prefix* of the rule map resident so a path can carry a **stale** timestamp onto the live wire. Both were accepted *on the strength of the re-submission contract*, and that contract has no end-to-end test — every existing test uses a fake runner or drives `RunImport` directly, and none crosses a real process restart. Convergence failing means an operator whose import was interrupted has a silently, permanently partially-imported archive: CSV consumed, job green, detection only by a differential replay nobody runs. |

**Open Questions:**

- Is the operator-triggered import in scope at all? `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- How does the workload cause a **terminal** failure deterministically? The `ErrClosed` race is narrow ("cancellation usually surfaces first"); the other documented cause is ENOSPC on the patch path, needing a small data-dir volume. The property's biggest practical risk.
- Is the per-segment resume path reachable in the planned topology? `(partial: confirmed no knob exists to shrink MaxSegmentBytes below 256 MiB, so a 200-account world yields 1–2 sealed segments and a crash may never land between two checkpoints)`
- Is the partial-rule-set window reachable? `(partial: confirmed ChunkRows is pinned at 1,000,000 entries with no override, so ~500k all_versions rows — a ≈45 MB CSV — are needed before a second SST chunk exists and the window can open)`
- Does a crash between the last offset-file write and the `Bucketed` flip leave a double-count hazard? Discarded correctly today, but one wrong condition away.

## Properties added by evaluation into existing categories

### revless-marker-replay-protection-survives-crash — Rev-less DID markers keep replay protection across a crash

*Category 1 (durability and crash recovery).*

> **Q11: three-way split, and NONE is expected to fail.** Duplicates are **spec-licensed**
> (`docs/README.md:64-66` addresses disk, not just delivery), so the unscoped uniqueness
> `Always` below would go **red on accepted behaviour**. Scope it to **no-crash epochs**
> only. The `#account` erasure route via crash+regression is **structurally foreclosed**
> at this commit — `StageFlush` commits all four promoted maps in one `SyncWrites` batch,
> so chain can never be durably fresher than the ratchet — which makes the #231/#234
> residual notes stale. Two erasure routes survive: the #262 bootstrap route, and a
> no-crash gap+regression route that **correction C2 confirms is drivable with zero
> Antithesis faults** (`SubscribeReposInjectFault` SwallowNext is "a pure drop … a genuine
> wire-level gap", then `RegressToSeq` below it). Agreed shape: (1) `Always` no
> account-delete tombstone erases a record present in ground truth — expected PASS, a new
> P0 if falsified; (2) `Always` the durable ratchet covers every marker row at or below
> durable `relay/cursor`; (3) duplicates — `Always` uniqueness **scoped to no-crash
> epochs** plus `Sometimes` telemetry on the accepted residual.

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety + Reachability |
| **Property** | Across process crash-kill plus a relay seq regression, the durable archive holds at most one row per `(DID, upstream #account seq)` and per `(DID, upstream #identity seq)`, and no relay-sourced row for a DID is archived at a jetstream seq above another relay-sourced row for the same DID carrying a higher upstream seq. |
| **Invariant** | **Corrected by Q11 + correction C1.** The original spec read these clauses "over durable bytes … (`UpstreamRelayCursor` **is** a segment column)" — **false**: `segment/event.go:70-74` states the field "is not on any subscriber wire and the current segment block format does not persist it", and the oracle keys on it only via an in-process hook. So the clauses are **not evaluable from the archive** and move to an in-process `GhostState` map in the `OnAppend` closure — which is also the right shape for no-crash-epoch scoping, since a crash clears it. (1) **Uniqueness:** group `KindAccount`/`KindIdentity` rows by `(DID, UpstreamRelayCursor)`; every group has exactly one member. (2) **Co-monotonicity:** per DID, walking in jetstream-seq order, `UpstreamRelayCursor` is non-decreasing, restricted to rows with `UpstreamRelayCursor > 0` so backfill and `KindCreateResync` rows keep their legitimate low-seq placement. Mandatory anti-vacuity `Sometimes` on each of `jetstream_livestream_replayed_account_events_dropped_total` and `..._identity_...` incrementing — proving the guards fired and the replay fault landed. A third `Sometimes` names the hazard state: after a restart, a durable marker row whose `UpstreamRelayCursor` exceeds the persisted `sync/acct/<did>` or `sync/ident/<did>` value. That clause needs a pebble read and is the one part that is not workload-only. |
| **Antithesis Angle** | **Requires crash-kill** — graceful shutdown runs `commitTerminalDurableBatchLocked` and `syncstate.Flush()`, so the window never opens. The window is between `w.active.Flush()` and `Store.Commit(b, SyncWrites)`, entered once per block, so constantly; CPU throttle and node hang widen it. Uniqueness follows from crash-kill alone; **co-monotonicity additionally needs the relay seq regression** (`SetSubscribeReposReplaySchedule`, whose own comment calls it "the wire shape of a relay restored from backup") — the two seams the topology retained for this family, now armed by direct Go calls rather than an endpoint (Q6). `#identity` is reachable on stock traffic (`DefaultTrafficMix` Identity:3); `#account` needs explicit generation via `world.GenerateAccountDeleteForTest`. |
| **Why It Matters** | The only one of eight ranked failure-prone areas with no property, and it has four validated defects. `syncstate/store.go:313-319` claims "a durable identity row always has a durable ratchet" — **evaluation confirmed this false at this commit**; the provable claim is the weaker "a durable relay *cursor covering* the row always has a durable ratchet." `ingest.Open`'s reconcile repairs only `seq/next` from headers and never touches `sync/*`; `RecordAccountSeq`/`RecordIdentitySeq` have exactly one call site each and no repair path exists. Both #231 and #234 record this residual verbatim and accept it; it has been filed zero times. For `#identity` the cost is permanent duplicate rows (#234 observed upstream cursor 244 at jetstream seqs 1735 and 1762). For `#account` the shape is **erasure**: a replayed account-delete archived above a recreate becomes a DID tombstone whose `ShouldDrop` erases every materialization below it. |

**Open Questions:**

- Does the v2 wire frame carry `UpstreamRelayCursor`? If yes a live-tail differential works and the archive-download route becomes optional. `(partial: confirmed the field is a segment column read by the oracle's event-log tier; the v2 frame schema was not traced)`
- Is a duplicate `#identity` row a contract violation or accepted at-least-once? #234's DoD calls the crash residual accepted while #205's exact-multiset contract says otherwise. Decides `Always` vs. a bounded-bloat `Sometimes`. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Should the false stated invariant at `store.go:313-319` be corrected as part of this work? It is how the residual stayed unfiled.
- Adding an `AsyncFlushWorkers` knob to `live.Config` would convert this residual into **silent marker loss** rather than duplication. `(partial: confirmed closed today — AsyncFlushWorkers is set only on the backfill writer, which holds no SyncStateStore; the coupling is implicit and nothing enforces it)`

### hello-gated-cursor-never-resumes-below-floor — A hello-gated cursor is never silently served below the floor

*Category 3 (read correctness and client protocol).*

> **Implementation status (2026-08-08, stage 3): IMPLEMENTED WITH DEFERRALS.**
> `parallel_driver_subscribe` gains a 1-in-8 hello-hold mode with its own 120s
> budget (`WORKLOAD_FORCE_HELLO=1` local override): probe the floor via the new
> `probeFloorOK` (distinguishes floor-inactive from transient failure; both skip
> arms fall through without counting), connect
> `/subscribe-v2?cursor=floor+δ&requireHello=true` with δ from {1, 2, 16, 64}
> (all inside the one-segment floor step), hold the hello while polling the floor
> through concurrent probe connects, then send a valid empty `options_update` and
> judge the first delivered seq. The v2 policy clause ships **EXPECTED RED**:
> `Always` "refused pre-upgrade or first delivers at or above the floor at
> delivery time" with cursor / floor_at_connect / floor_hold / first_seq /
> held_ms details; a pre-upgrade too-old 400 is its pass arm and routes through
> `assertFloorCarried`. Expected-green clauses: first seq at or above the
> requested cursor, and strictly increasing seqs in a bounded tail (≤200 events /
> ≤30s). `Sometimes` (anti-vacuity): the floor advanced past a held hello cursor.
> `Reachable`: the hello was held across at least one floor poll. A
> `process_start_time_seconds` change across the attempt voids the whole
> evaluation (Q9 floor regression); nothing is asserted on the `time_us` path,
> the hello wait itself, or the clamped-mode metric; everything is scoped to
> floor > 1. **Deferred:** the differential no-hole clause against a reference
> subscriber `R` (smallest-retained-seq equality plus retained-kind set
> inclusion) — the same unresolved R-starvation risk under Profile B; the
> client-observable first-seq >= cursor bound stands in.

> **Q12: defect by omission — two clauses with different expectations.** The no-hole
> clause is expected to **PASS**; the v2-policy clause (seq-cursor only) is expected to
> **FAIL**. The tell that this was seen and half-fixed: the code already re-derives stale
> pre-wait state for `ModeLive` (`handler.go:355-358` re-reads `Tail.Tip()`) and not for
> the replay modes. **Scoping correction: policy/cost defect, not client-correctness** —
> the bypass *over*-serves and never leaves a hole, so the harmed party is the server.
> The unbounded `<-helloCh` wait is a documented design-note Goal — assert nothing about
> it. Do not assert the policy clause on the `time_us` path.

| | |
|---|---|
| **Priority** | P1 — one clause expected to fail |
| **Type** | Safety |
| **Property** | A `?cursor=N&requireHello=true` subscriber whose hello arrives after the lookback floor has advanced past `N` either starts at the smallest retained seq `>= N` with no hole and at or above the floor in effect at first delivery, or is refused/terminated distinguishably — never silently resumed from below the floor. |
| **Invariant** | Two `Always` clauses, because one is uncontested and one is the finding. (1) **No hole:** first delivered seq equals the smallest retained seq `>= N`, seqs strictly increase, and every retained-kind event at seq `>= N` appears — differentially against an unfiltered reference subscriber, reusing `v2-replay-covers-retained-events`'s rig. (2) **Policy re-decidability, v2 only:** if the v2 floor at first delivery exceeds `N`, the stream started at or above that floor or the connection was terminated distinguishably. Mandatory anti-vacuity `Sometimes`: the v2 floor advanced strictly past `N` between the pre-upgrade `cursorPlan` and first post-hello delivery — read from a concurrent probe connect's too-old 400 body, which carries the floor seq. `Reachable` on a hello landing more than D after the upgrade. Clamp evidence must come from the first delivered seq, not `cursor_requests_total{mode="clamped"}`, which records the *pre-upgrade* decision rather than what was served. |
| **Antithesis Angle** | The core state needs **no fault** — the workload holds the hello and watches the floor move — so this runs on a default fault menu. Faults widen it: a network fault delaying the hello frame makes the delay non-cooperative (a real client behind a congested link rather than a test withholding a write); *(clock faults punted — Q1; reactivatable)* clock jitter moves the floor in a single step via the all-segments-older clamp; CPU throttle stretches the pre-upgrade `ResolveCursor`, which does file I/O before the upgrade for timestamp cursors. Sealing alone moves the floor, so a small `--cursor-lookback` reaches it with no fault at all. |
| **Why It Matters** | `cursorPlan` — the clamp, the v2 `RejectBelowFloor` 400, and the resolved `StartSeq` — is computed entirely before the upgrade (`handler.go:165-241`). The handler then blocks on `<-helloCh` (`:347-352`) with **no timeout**: the only escapes are client disconnect and server shutdown, so the wait is client-controlled and unbounded. It then uses `cursorPlan.StartSeq` verbatim; only `ModeLive` re-reads the tip. So the endpoint-specific too-old decision cannot be re-made, and a v2 client the contract says must be refused is instead served from below the floor — onto the cold path, where #300 measured ~340 events/s, and where the slow detector plausibly kicks it into the self-amplifying reconnect loop. Neither existing cursor property touches it: one probes only the pre-upgrade decision and never sets `requireHello`; the other's clause (b) still passes because the bypass **over**-serves. |

**Open Questions:**

- Is the bypass intended — "validated as of connect time, full stop"? If yes, clause (2) drops to a `Sometimes` and the finding becomes documentary (the `requireHello` contract and the `clamped` metric description both need correcting). If no, the fix is local: re-check the floor after `<-helloCh`. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Should the `<-helloCh` wait have a deadline at all? An unbounded client-controlled wait holds a registered connection, a goroutine, and a reader — a separate resource-exhaustion concern.
- Can a stale `startSeq` ever be genuinely *unservable* rather than merely below policy? `(partial: confirmed sealed segments are never retired, so the failure is over-serving rather than a hole; the below-readable-log-floor-in-active-flushed-region interaction was not traced)`
- Does the timestamp-cursor case deserve splitting out? Timestamp cursors clamp on **both** endpoints by design, so clause (2) is inapplicable there and only clause (1) binds.

### readiness-gate-consistent-across-phase-regression — The archive readiness gate is honest and survivable on both sides

*Category 5 (archive egress integrity).*

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety + Reachability |
| **Property** | No gated archive endpoint returns a 2xx while the durable phase is not `steady_state`; and a readiness-503 storm caused by a crash-induced phase regression is retryable for a client mid-download, never terminal. |
| **Invariant** | Four `Always` clauses, **one per NSID with its own message** (`getSegment`, `getBlock`, `listSegments`, `planBackfill`) rather than one reused — a regression here is per-registration, a dropped `withReady` on a single line, and a shared message could not localise it: a 2xx implies `phase == steady_state` at request time, cross-checked against the phase gauge. One `Always` client-side: a download or sweep interrupted by readiness 503s completes after the storm clears, and any error yielded is not terminal for the stream. One `Unreachable`: `getZstdDictionary` returns a readiness 503 — it is deliberately ungated, and the typed error name plus message prefix makes the discrimination exact. Mandatory `Sometimes`: a readiness 503 observed on an archive endpoint **after** an earlier 2xx on that same endpoint in the same run — the phase regression itself, which is the precondition for every clause and the state that answers `advertised-segment-always-servable`'s carve-out question. |
| **Antithesis Angle** | **Crash-kill during merge is the mechanism and graceful termination is not a substitute** — a clean shutdown after the `PhaseSteadyState` write restarts straight into steady state. Merge is already the catalog's densest crash target, and a crash there is *also* what regresses the gate. CPU throttle lengthens the re-run merge, widening the 503 window from milliseconds to the whole merge duration — which is what converts a 3-attempt client retry budget into a terminal error. The workload must run a real `internal/client` download concurrently with the crash, or the client-side clause is unexercised. |
| **Why It Matters** | All four archive endpoints share **one** `cfg.Ready` value gating on the **durable** phase marker, and a crash between the `PhaseMerging` and `PhaseSteadyState` writes re-enters `PhaseMerging` on restart, so **the entire public archive surface 503s again mid-run** — repeatedly, not just at startup. Nothing asserts either side. Server-side, `internal/xrpcapi` is 1,117 non-test LOC with zero recorded defects and zero mutants on the public CDN-facing path; a dropped `withReady` would serve a partially-merged archive as authoritative. Client-side, `backfill-loss-is-never-silent` is satisfied **vacuously** by a 503 storm — its antecedent is "zero yielded errors" — while the client's real posture is retryable-on-5xx with `MaxAttempts` defaulting to **3** and `sweepSealedArchive` returning a `planBackfill` error directly as terminal. A recovery path working as designed becomes a fleet-wide consumer outage. |

**Open Questions:**

- Does `Client.Events()` wrap the sweep's terminal plan error in `ErrFatal`, and does the §14 re-backfill loop re-enter after it? Decides whether the client-side clause fires or passes. `(partial: confirmed 503 is classified retryable, attempts default to 3, and the sweep returns plan errors directly as terminal per its own doc; the ErrFatal wrapping and re-entry were not traced)`
- Is "no 2xx before steady state" the intended contract for `planBackfill` specifically? It is a procedure, and the import endpoints are ungated on the reasoning that an operator must drive work in any phase.
- Can `mft.Wait(ctx)` fail on a healthy steady-state instance from request-context cancellation alone? That would be a third 503 source, per-request and client-attributable, which must be excluded from the `Sometimes`.
- What is a defensible "storm clears" bound? A re-run merge under CPU throttle has no natural ceiling, so the honest form may be an `ANTITHESIS_STOP_FAULTS` window rather than a fixed deadline.

### consumer-isolation-under-pathological-peer — One consumer cannot starve another

*Category 7 (degradation and resource boundaries).*

| | |
|---|---|
| **Priority** | P1 |
| **Type** | Safety + Liveness |
| **Property** | While a pathological peer is connected — a *fast* reader at a deep `?cursor=` inside the active-flushed region — the honest live-tail cohort's delivery rate stays within a factor α of the rate it achieves with no such peer, no honest consumer is disconnected by the server, and no honest consumer falls far enough behind to become a drop candidate. |
| **Invariant** | Three `Always` clauses, distinct messages. (a) No honest consumer's connection was closed by the server while it was reading promptly — detected **per connection, client-side**; deliberately **not** the global drops counter, because the pathological peer is itself a legitimate drop candidate and would pollute it, which is also why this message must not be shared with `shed-subscriber-resumes-without-loss`. (b) Honest-cohort delivery rate with a pathological peer ≥ α × the rate in the adjacent peer-free window — paired windows **both inside one `ANTITHESIS_STOP_FAULTS` quiet period**, with connection count and goroutine count held constant by *switching one client's mode* rather than adding a client, and the pathological client doing no JSON decode so it consumes strictly less workload-side CPU than the honest client it replaced. (c) Seq spread across the honest cohort ≤ `SlowLagThreshold` (100,000) — computable with no ground truth because all honest consumers live-tail, and crossing the threshold is the necessary first step to being shed, making (c) the early-warning form of (a) and the one clause that catches *one* honest consumer falling behind, which (b)'s aggregate hides. Anti-vacuity `Sometimes(exactly one peer ground the active-flushed region while ≥N honest consumers live-tailed)` — a **mixed** population, which is what distinguishes it from `cold-read-bounded-work-per-batch`'s uniformly-cold `Sometimes`. Needs no SUT change: all subscribe metrics are process-global with no per-connection label, so measurement is necessarily client-side. |
| **Antithesis Angle** | The pathology needs **no fault** — it is a query parameter — so this runs on a default menu. Faults do two jobs: they create and widen the precondition (an upstream fault stalls ingest, freezing the readable-log floor, which is #299's measured mechanism for pushing reconnecting subscribers into the region; CPU throttling slows the sealer, widening the region *and* making each decode dearer), and they are the confound, which is why measurement runs inside a quiet period after a settle — the widened region persists across the boundary because the sealer must catch up to shrink it. Peer count must be sized to the container's core count: the harm is CPU contention, so with spare cores the honest cohort absorbs one peer. |
| **Why It Matters** | #300 measured "10 cold subscribers ground at ~1.5 s per batch (~340 events/s each), burning ~11 cores … while delivering almost nothing" — ~1 core per subscriber. Nothing bounds it: `Tail.ReadFrom` releases `t.mu` before the cold read so walks are fully parallel, and there is **no semaphore, admission control, or in-flight decode dedup anywhere in `internal/subscribe`**. The detector cannot see it — it measures the client's scan rate, never the cost the client imposes, so at lag 300k and ~340 ev/s the adversary is permanently classified far-behind and permanently not shed, burning a core for ~15 minutes per connection. And with no per-client accounting of any resource, an operator has no signal naming the offending connection. The victim is exactly the population the endpoint exists for. |

**Open Questions:**

- Is CPU non-isolation a defect or an accepted trade? `doc.go:12-14` bounds only *memory*; nothing anywhere bounds CPU, so this tests an **unclaimed** guarantee. Decides whether (b) is an `Always` at a meaningful α or a `Sometimes`. Identical in shape to `shed-subscriber-resumes-without-loss`'s question — batch them into one maintainer ask. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Does the honest cohort measurably degrade at the harness's core count? `(partial: #300 measured ~1 core per pathological subscriber and the cold path is confirmed uncapped and lock-free, so the arithmetic says one peer per spare core; the container's actual CPU allocation was not determined)` — sets both peer count and α.
- Can an honest live-tail consumer be *pushed* onto the cold path by a peer's CPU consumption, and is that observable? `cold_reads_total` is global so the peer's own reads mask it; attribution needs a ~5-line SUT counter.
- Is #300 expected to be fixed first? A fix inverts this into a regression guard and will likely supply the per-client counter the contagion clause needs.

### no-unexplained-daemon-exit — Every process exit has a legitimate cause

*Category 7 (degradation and resource boundaries).*

| | |
|---|---|
| **Priority** | P0 |
| **Type** | Safety |
| **Property** | Every jetstream process exit is explained by exactly one legitimate cause — an operator- or platform-initiated shutdown signal, or a deliberate crash-loud on internal corruption. No exit is caused by upstream data, by adversarial client traffic, or by an infrastructure fault; and no internal-corruption panic is silently absorbed. |
| **Invariant** | `Always("jetstream did not restart during a fault-free quiet window")`: inside `ANTITHESIS_STOP_FAULTS(N)` after readiness, `process_start_time_seconds` is unchanged at window end while the workload drives adversarial *client* traffic (malformed cursors, oversized `options_update`, bad `?zstdDictionary=`, abrupt disconnects, deep replays) **and** the simulator's application-protocol faults, which `ANTITHESIS_STOP_FAULTS` does **not** pause. This clause has zero attribution ambiguity **only if the workload suppresses its own kills for the window** (correction C5): Q1 makes kills DIY, and `ANTITHESIS_STOP_FAULTS` pauses the platform's faults, not the workload's. Outside quiet windows, `Sometimes("the daemon restarted while platform faults were active")` — deliberately a *report*, not an `Always`, because the workload cannot distinguish an Antithesis kill from a self-inflicted exit and an `Always` there false-positives on every kill. Anti-vacuity floor: `Sometimes("adversarial upstream and client input was delivered and the daemon stayed up")`. **SUT-side is much stronger and removes the exit-code race entirely** (available via the `internal/dst` wrapper, Q2): `Unreachable("a jetstream runtime goroutine panicked")` inside `goroutineRoot`'s recover block before the re-panic — the reference's documented use of `Unreachable` — plus `Unreachable("an HTTP handler panic was recovered by net/http")` — **no middleware needed** (Q14 correction 2): `internal/server/server.go:125-136` already routes `http.Server.ErrorLog` through slog citing panic recovery, so the `http: panic serving` line is observable today. |
| **Antithesis Angle** | The one property that wants the *whole* menu and its combinations rather than a named fault: congestion and partitions on the **client↔jetstream** link (the direction the in-repo oracle explicitly does not cover), node throttling, node hang expiring mid-operation, *(clock faults punted — Q1; reactivatable)* clock jumps both directions, all overlapping the phase transitions where the lifecycle is least settled. `ANTITHESIS_STOP_FAULTS` must be mid-run rather than `eventually_`: a self-inflicted death is reachable repeatedly within one run. Thread pausing is the best available tool for the bug class most likely to produce an unexplained death — see #308. |
| **Why It Matters** | `specs/invariants.md:21` and `AGENTS.md` state it twice. Evaluation found **the crash-loud half is not reliably loud**: `goroutineRoot` logs then re-panics, but errgroup's `defer g.done()` runs during unwinding and unblocks `g.Wait()` *before* the runtime reaches `exit(2)` — and `g.err` was never set, because errgroup records only errors a function *returns*. So `g.Wait()` returns **nil**, `Run` returns nil, and `runServe` takes the clean-shutdown path. Measured in a faithful minimal replica: **133/150 runs exited 0**; the runtime traceback appeared only in the 17 that exited 2; the `"panic in runtime goroutine"` marker appeared in **150/150**. Separately, the same `readlog.go` panic is fatal on the ingest path and **swallowed** on the serve path, where net/http recovers it. (#244's *lock-poisoning* was fixed in `589f632` and is historical; the live residual is the block-cache single-flight latch at `blockcache.go:113-141`, which has no defer, no recover, and no ctx select on the wait.) A daemon that exits on upstream data is a remote availability kill switch, and the exit-code race means the restart may be logged as a *clean* shutdown. |

**Open Questions:**

- Should `Run` treat a nil `g.Wait()` as success when a `goroutineRoot` recorded a panic? `(partial: measured 133/150 exit 0 in a faithful replica; confirmed g.Wait() returns nil because errgroup records only returned errors; real rt.Close work biases production strongly toward exit 2 — 100/100 with ~20 ms of post-Wait work — but nothing enforces the ordering)` — **practical consequence already applied to the topology: never use exit status as the day-1 signal.**
- Is an exit-137 OOM separable from an Antithesis crash-kill? Only by a pre-death `process_resident_memory_bytes` trend. Matters because `compaction-progress-and-tombstone-bound` predicts unbounded tombstone growth, which surfaces here as an indistinguishable 137 — the two properties can steal each other's evidence.
- Should a net/http-recovered handler panic be a violation or a reported degradation? The invariant demands crash-loud on internal corruption; net/http gives the opposite. Decides whether the assertion is `Unreachable` or a `Sometimes`. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Is #308's race in production wiring or test scaffolding? `(partial: validated as a real race — two CI failures on branches whose diffs touch no Go code, 13 clean local repros, trace-capture DoD bullet DONE at 2e0825e; but both failing tests boot simulator+jetstream in one process, so attribution is impossible today)`

## Preconditions and vacuity

**Updated post-interview (Q1, Q4, Q6, Q7, Q17, Q18).** The column that matters is the
last one: a property whose precondition is absent usually *reports a PASS*, and a
vacuous pass reads as coverage.

**A distinction that now matters:** a *platform* fault absent from the tenant reports a
silent PASS, whereas a *workload-implemented* fault that never fires is detectable by
the workload itself — and should be asserted on. Node termination moved from the first
category to the second.

| Precondition | Kind | Required by | What happens when absent |
|---|---|---|---|
| **DIY crash-kill** from an `anytime_` command | workload capability (Q1) | `durable-metadata-never-ahead-of-segment-data`, `async-backfill-flush-pipeline-crash-safety`, `resync-tombstone-never-outlives-its-replacement-set`, `subscriber-seq-content-stable-across-restart`, `revless-marker-…`, `readiness-gate-…`, `import-converges-…` | Detectable by the workload, so **assert it fired**. Aim it at the fsync→commit window (fire after a block-flush metric ticks) — better than a random platform kill. |
| **DIY SIGTERM** from an `anytime_` command | workload capability (Q1) | `bounded-shutdown-with-wedged-subsystem`, the `ErrClosed` `Sometimes` in the import trio, `compaction-watermark-is-honest`'s interrupted-pass `Sometimes` | Same — and knowing which signal was sent is exactly what makes the shutdown property non-vacuous. |
| Antithesis actually **discards non-durable FS state** on a kill | *unconfirmed platform assumption* | `durable-metadata-never-ahead-of-segment-data` | **PASS.** Guard with the required `Sometimes` in that property; a DIY `docker kill` may preserve more than a platform fault would. |
| **Clock jitter** | **PUNTED (Q1)** | formerly the `witnessed_at` wire clause and the `cutover-seam` floor jump | The `witnessed_at` property no longer needs it (Q10: it is a concurrency bug). `cutover-seam` falls back to its documented approximation — an `anytime_` restart at a smaller `--cursor-lookback`. `shed-subscriber-resumes-without-loss`'s clock arm is dropped. |
| **Disk faults / ENOSPC** | **DESCOPED (Q7)** | formerly `compaction-progress-and-tombstone-bound`, the import terminal-failure `Sometimes` | Failure is induced by ctx-cancellation and crash instead. ENOSPC stays covered by `segment.IOFaultInjector` — division of labour, not a gap. The import's terminal-failure `Sometimes` is **unreachable in this environment**; mark it so. |
| **CPU throttle / node hang / congestion** | platform fault, **available** | all 4 liveness properties; the widening preconditions of the cold-read, isolation, egress and cold-replay properties | The core of what Antithesis buys here. |
| **Thread pausing** | platform fault + instrumentation | strengthens `v2-replay-covers-retained-events`, `shared-writer-multi-producer-seq-integrity`, `no-unexplained-daemon-exit` | **Now available** — Q2 approved the SDK, so coverage instrumentation exists. Best available tool for the unlocated race in #308. |
| **SDK in the SUT image** | **RESOLVED (Q2)** | every `Unreachable` and 5 of 6 `Reachable` | Available via the `internal/dst` build-tag wrapper. No longer a gating precondition. |
| **In-process world access** | topology (Q6) | `firehose-ground-truth-coverage`, `unrepresentable-data-dropped-never-coerced`, `revless-marker-…` (`#account` clause), `did-markers-bypass-collection-filter`, the import trio | Satisfied by the sim+workload merge; `world.Generate*ForTest` and `FaultPlan` are direct calls. **No HTTP control plane exists.** |
| **Seq-space limits on the event-log comparators** | structural (Q6) | `firehose-ground-truth-coverage` | `CompareEventLogCoverage` works (zero `Seq` both sides); `CompareEventLogs`/`Multiset` do **not**; `CompareEventLogsCompacted*` cannot be driven from firehose-derived rows at all. Retires the earlier "free win" claim on the over-drop gap. |
| `JETSTREAM_DEBUG_ADDR=:6060` | config | roughly half the catalog | **Unimplementable**, not vacuous — no observable at all. |
| **Config profile A vs B** (Q17) | config | the cursor-floor properties need B; shipped-default fidelity needs A | Floor movement is a **joint** function of lookback *and* compaction interval, because the floor only advances when segments seal and harness seals come from compaction force-rotate. Never run `lookback=0` — it is a documented opt-out that disables the surface under test. |
| Readable log at the **256 MiB default** | config, conflicts with the 10 GB budget | `ingest-keeps-pace-with-firehose` (#289's regime) | **PASS.** The recommended 8–16 MiB reaches 3–6% of the ~500k-resident-entry regime. Needs a third profile. |
| `MaxSegmentBytes` shrinkable | **missing knob** | `async-backfill-flush-pipeline-crash-safety` (rotation bound), the import per-segment resume path | **PASS for the wrong reason.** No flag or env var exists; force-rotate and size-rotate share the counter, so `segments_rotated_total` climbs regardless. One-line SUT change would fix it. |
| `--initial-records-per-account` ≥ 1025 | config | `resync-tombstone-…` multi-batch window | **PASS.** `cmd/simulator` never calls `DefaultConfig()`, so `JETSTREAM_SIM_INITIAL_RECORDS` is the working lever. |
| Import token + dir | config (Q4) | all 3 of category 11 | **Unimplementable** without them. No CSV generator or image change needed — the crash-loop workload writes the CSV at runtime. |
| No import concurrent with the `witnessed_at` **wire** clause | scheduling (Q4/Q10) | `witnessed-at-monotonic-under-concurrent-ingest` | **FALSE FAILURE** — the one precondition whose absence produces a false positive rather than a vacuous pass, because wire `time_us` is `DisplayTimeUS()`. The SUT-side clause is unaffected. |

## Assumptions

- The `internal/oracle` checkers are reused as a library from an in-module workload
  binary that also links `internal/simulator/world`. Verified feasible: no non-test file
  in `internal/oracle` imports `testing`.
- The configuration in `deployment-topology.md` §Configuration is applied, including the
  two profiles.
- Differential checks (reference vs. test subscriber, replay vs. live, v1 vs. v2) are
  acceptable for the thin-client properties, which by design check only against
  server-advertised state. Absolute fidelity lives in the privileged container.

## Open Questions

Catalog-wide questions, as distinct from the per-property lists. **All the blocking ones
were answered in the interview** (`open-questions.md`); these are what remains:

- Whether `AGENTS.md`'s dependency whitelist means "not in the shipped binary" — which
  the `dst` wrapper satisfies — or "not in the module graph", which needs a separate
  module or vendoring. `(needs human input — check `open-questions.md` first; most were settled in the interview)`
- Whether the run budget supports three config profiles (A, B, and a #289-regime
  readable-log profile) or only two.
- Whether to take the one-line SUT change wiring `BootstrapLiveMaxSegmentBytes` to a
  flag, which would un-vacuum the rotation bound.
- **The mutation campaign remains the honest scorecard.** Q3 accepted the catalog's
  mutant-count reasoning as attention signals only, which explicitly leaves the coverage
  claims unmeasured. If evidence is wanted later, adding mutants for the paths these
  properties claim to cover is the mechanism — and the repo already owns it.
- Whether `repoexport.Verify` gets ordinary test coverage as follow-up, given Q18
  dropped its property and it remains the only content-addressed fidelity check in the
  product, with one non-test caller and no tests.
