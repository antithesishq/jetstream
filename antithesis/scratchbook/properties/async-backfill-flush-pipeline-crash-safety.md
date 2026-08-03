# Evidence: async-backfill-flush-pipeline-crash-safety

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: data integrity under faults; failure recovery / restart correctness; concurrency
- Regression target: #132 (validated below)

## The coverage gap that makes this the highest-leverage property in the cluster

The bootstrap backfill writer runs the **async flush pipeline by default in
production** and **is never exercised by any end-to-end / crash / power-loss test.**

Evidence chain:

1. `internal/jetstreamd/options.go:25` — `DefaultBackfillAsyncFlushWorkers = 4`.
2. `cmd/jetstream/main.go:245` — the `--backfill-async-flush-workers` flag defaults to
   that constant; `cmd/jetstream/serve_test.go:75,244` pin `opts.BackfillAsyncFlushWorkers == 4`.
3. `internal/ingest/orchestrator/bootstrap.go:60` — forwarded as
   `AsyncFlushWorkers: o.cfg.BackfillAsyncFlushWorkers` to the backfill `ingest.Writer`.
4. `internal/ingest/writer.go:233` — `if cfg.AsyncFlushWorkers > 0 { w.async = ... }`;
   every `Append`/`Flush`/`Close`/`ForceRotate` then takes a **different code path**
   (`async_flush.go`).
5. `grep -rn AsyncFlushWorkers --include=*_test.go` returns hits **only** in
   `internal/ingest/{config_test,writer_test,writer_swarm_test,writer_bench_test}.go` and
   `cmd/jetstream/serve_test.go`. Nothing in `internal/oracle/`, nothing in
   `internal/ingest/orchestrator/`.
6. `internal/oracle/powerloss_runtime_test.go:266-...` builds
   `jetstreamd.Options{...}` and never sets `BackfillAsyncFlushWorkers`, so it is the Go
   zero value `0` → **the power-loss oracle runs the SYNC writer**. Same for
   `internal/oracle/harness_test.go`.

There is also a hard structural reason the strict-FS oracle *cannot* cover it:
`internal/ingest/async_flush.go:168` calls **`os.Stat(path)` directly**, bypassing
`w.cfg.FS`:

```go
path := filepath.Join(w.cfg.SegmentsDir, SegmentFilename(w.activeIdx))
info, statErr := os.Stat(path)          // <-- not statFS(w.cfg.FS, path)
```

Every other size probe in the package goes through `statFS(w.cfg.FS, ...)`
(`writer.go:92`, `writer.go:595`, `internal/ingest/fs.go:19`). Under the oracle's
injected `vfs.MemFS` this `os.Stat` looks at the host filesystem, where the segment file
does not exist — so `commitAsyncFlush` would fail. That is why the async path was never
wired into the FS-injecting tiers, and it means `activeBytes` (the *only* input to the
async rotation decision) is unobservable through the test seam.

Antithesis needs no FS seam: it crash-kills a real process on a real filesystem, so it
exercises the production configuration directly.

## Validating #132 from primary evidence

The issue's stated cause is confirmed by the current code's *fix* and its comments, not
just the report:

- The old lever the issue quotes (a conjunction in `commitAsyncFlush` on
  `activeBytes >= MaxSegmentBytes && asyncPrepared <= 1 && Pending() == 0`) is **gone**.
- `internal/ingest/async_flush.go:174-179` now carries the counter-comment: "Rotation
  deliberately does NOT happen here. A prepared block may still be in flight
  (`preparedOutstanding > 0`), which `segment.Seal` refuses…".
- The refusal is real: `segment/seal.go:62-64` returns
  `"segment: seal with %d uncommitted prepared block(s)"`.
- The replacement lever is `rotateIfFull` (`async_flush.go:208-251`), called from
  `Append` (writer.go:351) and `AppendBatch` (writer.go:404) *after* their flush jobs
  complete, and it drains to quiescence (`drainMu` + `asyncJobs.Wait()`) before sealing.

So #132 was a real defect (rotation keyed on transient pipeline depth instead of
accumulated bytes) with a real, mechanism-level fix. The residual risk is that the new
lever is a **three-part synchronization argument** (`drainMu` is the admission barrier;
`asyncJobs.Wait()` proves depth zero; therefore `preparedOutstanding == 0` and
`w.nextSeq == trailing block MaxSeq+1`) that has only ever been checked by in-package
tests with 1-4 workers and a fake clock.

## The concrete assertions

Four sub-claims (the fourth added by Q15), all on the async writer's path:

1. **Bounded rotation.** `activeBytes` never exceeds
   `MaxSegmentBytes + (one append/batch worth of events)`. `segmentHandlerAppendBatchSize
   = 1024` (`internal/ingest/backfill/handler.go:42`) bounds the overshoot. Best place:
   inside `rotateIfFull` / `commitAsyncFlush` right after the re-stat, since only the
   writer knows `MaxSegmentBytes`. Externally observable as
   `jetstream_ingest_active_segment_bytes` vs the configured max, and
   `jetstream_ingest_segments_rotated_total` (the exact two signals #132 called out).
2. **Crash safety across the ordered-commit pipeline.** After a crash-kill during
   sustained backfill and a restart, `seq/next` must not exceed
   (max durable seq)+1 — the same check as
   `durable-metadata-never-ahead-of-segment-data`, but on the async path where the
   ordering argument is materially different: `commitAsyncFlush` commits
   `job.nextSeq = prepared.MaxSeq()+1` (async_flush.go:116) rather than the writer's live
   `w.nextSeq`, and the ordering is enforced by the `commit()` goroutine's
   `nextID`/`pending` reorder buffer (async_flush.go:74-96).
3. **No dropped prepared block.** `PrepareFlush`'s contract
   (`segment/writer.go:~605`): "The caller must later call `CommitPreparedFlush` for
   every non-nil `PreparedBlock` … Dropping a prepared block would drop memory-only rows
   whose metadata has not yet become durable." The pipeline's shutdown path
   (`async_flush.go:92-95`) explicitly fails any job still in `pending` when `results`
   closes. That error path is `Reachable` and should be observed at least once; it must
   never coincide with a committed `seq/next` covering that job's seqs.
   **Q2 (2026-08-02) makes this clause implementable now** — `dst.Reachable` is a
   day-1 assertion behind the `internal/dst` wrapper, not a day-2 aspiration.

4. **(Added by Q15, 2026-08-02) The forced-checkpoint guard, asserted at the guard.**
   Q15 names `completion_batcher.go:104-112` the **highest-value single tripwire site
   in the repo**, and it lives on this property's path. Verified in place: the guard
   fires only on `force=true` and returns
   `"backfill: forced durable batch at seq %d excludes appended completion %s with
   lastSeq %d (events not durable)"`. What it prevents is precise —
   `saveBatchCursor` advancing the listRepos cursor past a completion whose events are
   not durable → crash → **permanent silent archive gap**, afterwards detectable only
   by full ground-truth comparison.
   Shape mandated by Q15: **assert at the guard, keep the returned error, do not add a
   panic.** The assertion's job here is *naming* — today the violation surfaces as a
   generic persistence shutdown, indistinguishable in an Antithesis report from a disk
   fault. And per Q15's inversion, the **returned error is already more reliably loud
   than a panic** would be: it propagates → `wrapSegmentPersistenceError` →
   `recordFatal`/orchestrator → **`g.err` is set** → `Run` returns non-nil →
   deterministic nonzero exit, which is the one path the exit-0 race
   (`no-unexplained-daemon-exit`) cannot touch. Converting it to a panic would make it
   *less* reliable.
   Reachability cost, stated by Q15 and carried here as a workload requirement: the
   guard only fires on `force=true` paths, so **the workload must perform graceful
   drains during backfill** (SIGTERM mid-bootstrap, or an import preamble) or this
   assertion is trivially green.

## Specific hazards this explores that unit tests do not

- `asyncJobs` is a `sync.WaitGroup` whose `Add` happens in `prepareAsyncFlushLocked`
  (async_flush.go:121, under `w.mu`) and whose `Done` happens in
  `waitSubmittedAsyncFlushes` (async_flush.go:141, in the *submitting* goroutine, after
  `drainMu` is released). Any path that prepares a job and then fails to submit-and-wait
  leaks the counter and wedges `ForceRotate`/`DrainDurability`/`closeAsync` forever on
  `asyncJobs.Wait()`. Today `appendLocked` only returns a non-nil job with a nil error,
  and `AppendBatch` submits collected jobs unconditionally (writer.go:380-396), so the
  leak is not reachable — but it is one refactor away, and a hang is exactly what
  Antithesis's node-hang/CPU-throttle faults make visible as a liveness failure.
- `ForceRotate` (writer.go:634-654) is called by the **steady compactor** on every pass
  (`compact_deletes.go:99-103`) and by the **import preamble**
  (`import_pass.go`) — both from goroutines other than the append producers. In the async
  case it does `drainMu.Lock()` → `asyncJobs.Wait()` → `mu.Lock()`. Lock order is
  documented as drainMu-before-mu (writer.go:32-34); `rotateIfFull` acquires `mu`,
  releases it, then takes `drainMu` — a release-then-acquire, not a nesting inversion,
  but it is the kind of thing CPU modulation and thread pausing are good at breaking.

## A failure on this path is deterministically loud (Q15)

Worth stating because it is unusual in this codebase and it changes how a failing run
reads. Q15 established that only **two** `recover()` sites exist repo-wide
(`internal/jetstreamd/runtime.go:696` = `goroutineRoot`, and
`internal/client/downloader.go:610` — verified by grep). The async commit goroutine is
launched as a bare `go p.commit()` (`internal/ingest/async_flush.go:53`, verified) with
**no recover above it**, so a `readlog.go:142`/`:144` panic reached from
`commitAsyncFlush` is **deterministically process-fatal, exit 2** — unlike the same
panic on the sync path, which lands in the errgroup and hits the exit-0 race (133/150),
and unlike `readlog.go:196`, which lands in a net/http handler goroutine and is
**swallowed by the stdlib**.

So this property is the one place where "crash loud on our own corruption" actually
holds today. Two consequences: (a) the `dst.Unreachable` beside those panics is
belt-and-braces here rather than the only race-immune evidence, and (b) an
Antithesis run that sees the SUT exit 2 with the async pipeline active should be
triaged against this property first.

Q15 also adds a **tenth guard** missing from the earlier tripwire list and it is
directly load-bearing here: `segment/seal.go:62-63` ("seal with %d uncommitted prepared
block(s)", verified in place). `rotateIfFull`'s comment documents that the entire
`drainMu` + `asyncJobs.Wait()` protocol exists to make that guard's precondition hold at
rotation — i.e. this property's sub-claim 3 *is* that guard's precondition. Assert at
the guard, keep the error.

## Fault requirements

- Sub-claim 1 (bounded rotation): no special faults; needs **sustained backfill load**,
  which means the workload must drive a simulator relay with enough repos that bootstrap
  runs long enough to rotate several segments. CPU throttle makes the pipeline deeper and
  is directly on-point (#132's "sustained load" case). All of this is in the **default
  fault set**, which Q1 confirms is enabled.
- Sub-claims 2 and 3: ~~**require node-termination faults.**~~
  **REVISED (Q1, 2026-08-02).** Node termination is **not** a platform fault on this
  tenant — it is DIY, triggered by the workload from an `anytime_` test command. The
  original phrasing implied a tenant capability to be flagged to the user; it is
  instead a small amount of workload work.
  **This is an improvement for sub-claim 2.** The async ordering argument is a
  *pipeline-depth* property, so the interesting kill is one that lands while
  `preparedOutstanding > 0` and the reorder buffer holds out-of-order jobs. A random
  platform kill cannot target that; a workload kill can be armed on
  `jetstream_ingest_active_segment_bytes` climbing between rotations, or immediately
  after a rotation counter tick, which is when the pipeline is deepest.
  Carry Q1's caveat: a `docker kill` preserves less non-durable filesystem state than a
  platform node-termination would, so — as in
  `durable-metadata-never-ahead-of-segment-data` — pair sub-claim 2 with a mandatory
  `Sometimes` proving a restart actually observed segment data behind the last pre-crash
  flush. Without it the async arm can be vacuous in exactly the way the sync arm can.
- Sub-claim 4 (forced-checkpoint guard): **no kill at all** — it needs graceful drains
  during backfill (`force=true` paths). SIGTERM is a workload-issued signal, also DIY.
- **Clock faults are punted (Q1)** and this property never wanted them.
- **Disk faults are descoped (Q7)** — Antithesis cannot do ENOSPC well. That does not
  touch this property: ENOSPC on the flush path stays covered by the existing
  `segment.IOFaultInjector` tier, which Q7 frames as a division of labour rather than a
  coverage gap. Do not add a disk-full arm here.

## Open Questions

- Is the `os.Stat` at `async_flush.go:168` an intentional exception or an oversight? If
  it is an oversight, fixing it to `statFS(w.cfg.FS, path)` would let the existing
  strict-FS power-loss tier cover the async path cheaply, which changes the priority of
  this property (Antithesis would still add real-timing coverage, but the cheapest fix is
  a one-line change upstream). `(needs human input)` unless a test asserts the current
  behaviour. **Not raised at the interview — still open.**
- ~~Does the completion batcher's `force`-path guard … ever fire on the async path? …
  this is a ready-made `Unreachable` assertion with a precise message. Worth pinning as
  a sub-assertion of this property.~~
  **ANSWERED by Q15 (2026-08-02): yes, pin it — it is the highest-value single
  tripwire site available.** Promoted out of Open Questions into assertion sub-claim 4
  above, with Q15's mandated shape (assert alongside the returned error, never replace
  it, never add a panic) and its reachability requirement (the workload must drive
  graceful drains during backfill, since the guard is `force=true`-only). The
  "does a rotation racing a drain break the premise?" half stays as the *hypothesis the
  assertion tests* rather than as a question to answer by reading code.

**New, raised by the interview:**

- Q1's caveat needs measuring on this path specifically: does a workload `docker kill`
  during a deep async pipeline discard the page cache for the prepared-but-unflushed
  blocks? If not, sub-claim 2's window is never observed and the mandatory `Sometimes`
  is the only thing that will say so. `(needs human input)`
- Q15 scoped tripwire instrumentation to ~6 sites, and three of them
  (`readlog.go:113/:142/:144`) sit on this property's path. `readlog.go:176` is
  **arithmetically dead** per Q15 (`evictLocked` only advances `baseSeq` while
  `baseSeq < durable`, and the empty-entries branch requires `baseSeq == tipSeq`,
  forcing `durable == tipSeq`) — do **not** spend an assertion on it here. Recorded so
  a future implementer does not re-add it as a fourth "free" `Unreachable`.

### Investigation Log

#### Does the backfill writer ever see `MaxSegmentBytes == 0` (meaning "unbounded")?

- Examined: `internal/ingest/config.go:28-31, 174-176, 193-203`
  (`defaultMaxSegmentBytes`, `validate`, `applyDefaults`),
  `internal/ingest/orchestrator/merge.go:217-231` (`sealActiveMergeSource`).
- Found: `applyDefaults` substitutes `defaultMaxSegmentBytes = 256 << 20` whenever
  `MaxSegmentBytes == 0`, and `validate` rejects negatives. So there is no "unbounded"
  encoding — `sealActiveMergeSource`'s explicit `MaxSegmentBytes: 0` just means "take the
  default", and it never appends anyway (it opens the writer only to seal).
- Conclusion: resolved. The bounded-rotation assertion applies uniformly with the
  effective (post-`applyDefaults`) value, which the writer must expose or the assertion
  must live inside the writer. Prefer the latter.

#### What the 2026-08-02 maintainer interview settled for this property (Q1, Q2, Q7, Q15)

- Examined: `open-questions.md` Q1 (faults), Q2 (SDK), Q7 (disk descope), Q15 (tripwire
  scope). Re-verified in code: `internal/ingest/async_flush.go:48-55` (the bare
  `go p.commit()`); `grep -rn 'recover()' --include=*.go .` excluding tests, which
  returns exactly two hits — `internal/jetstreamd/runtime.go:696` and
  `internal/client/downloader.go:610`; `internal/ingest/readlog.go` panic lines
  `113/142/145/176/196`; `segment/seal.go:62-63`;
  `internal/ingest/backfill/completion_batcher.go:89-113` (the `force=true` guard and
  its full message).
- Found (Q1): node termination is workload-DIY via `anytime_`, not a platform fault.
  Rewrote sub-claims 2/3's fault requirement from "requires node-termination faults"
  (which implied a tenant capability to escalate) to an aimable workload kill, and
  added Q1's mandatory-`Sometimes` caveat about how much a `docker kill` preserves.
- Found (Q15, and it lands harder here than anywhere else): the async commit goroutine
  has **no recover above it**, so a readable-log panic on this path is deterministically
  exit-2 — while the same panic on the sync path hits the errgroup exit-0 race and
  `readlog.go:196` is swallowed by net/http. Added a section stating this, because it
  changes how a failing run is triaged.
- Found (Q15): the completion-batcher guard this file had filed as an *open question*
  is the interview's highest-value single tripwire site. Promoted it to a fourth
  assertion sub-claim with the mandated shape (assert alongside the returned error; do
  not convert to a panic — returned errors set `g.err` and are the *more* reliable
  signal), plus its reachability precondition (graceful drains during backfill).
- Found (Q15): `segment/seal.go:62-63` is a tenth guard that the earlier nine-tripwire
  list omitted, and it is this property's sub-claim 3 restated as a precondition.
  Also recorded that `readlog.go:176` is arithmetically dead so nobody re-adds it.
- Found (Q7): disk faults are descoped, but this changes nothing here — ENOSPC on the
  flush path is the `segment.IOFaultInjector` tier's job. Stated explicitly so the
  descope is not later read as a hole in this property.
- Not found: any interview material bearing on the `os.Stat` bypass at
  `async_flush.go:168`. That question survives untouched and stays
  `(needs human input)`.
- Conclusion: the property gains a fourth assertion clause, a sharper fault story, and
  a triage note; loses nothing. Its structural claim — the async pipeline is
  production-default and never crash-tested — is unaffected by every resolution.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
