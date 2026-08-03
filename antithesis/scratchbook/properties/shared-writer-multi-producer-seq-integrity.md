# Evidence: shared-writer-multi-producer-seq-integrity

- Commit: `effb81ca91bddeaec01f22cce008ad865082de49`
- Cluster: storage / durability / concurrency
- Category: concurrency; data integrity under faults
- Validated history: #244 (`specs/oracle/2026-07-05-retry-appends-bypass-subscribe-tail.md`),
  #248/#249 (readable log), #190

## Why this seam is the concurrency hotspot

One `ingest.Writer` owns the active segment file, the seq allocator, and the in-memory
readable log. In steady state it has **five distinct callers on four different
goroutine families**:

| caller | entry point | goroutines | wired at |
|---|---|---|---|
| live firehose consumer | `Append` (per event) | 1 (`Consumer.Run`) | `steady.go:105` |
| failed-repo retry runner | `AppendBatch` (1024-row batches) + `DrainDurability` | `DefaultFailedRepoRetryWorkers = 16` | `steady.go:116-137`, `retry.go:29,178,342` |
| steady compactor | `ForceRotate` (every pass) | 1 | `compact_deletes.go:99-103` |
| timestamp import preamble | `ForceRotate` | 1 | `import_pass.go` (`RunImport`) |
| `/subscribe` subscribers | `ReadLog().ReadFrom` / `FloorSeq` | N (one per client) | `tail.go:145`, `replay.go:424` |

`internal/jetstreamd/runtime.go:320-333` states the contract that ties them together:

> The `/subscribe` tail reads the steady writer's readable log …, not the live consumer's
> `OnEvent` hook: **every producer sharing the steady writer — the live consumer AND the
> failed-repo retry runner — must become visible through the writer-owned seq stream.**

## The bug that established this seam is dangerous (#244, validated)

`specs/oracle/2026-07-05-retry-appends-bypass-subscribe-tail.md` is a full root-cause
record with a deterministic repro, and the discriminating evidence is quoted directly:
"the rows ARE durably archived: a direct segment scan shows the hidden DID's retry-resync
rows at seqs 85–87 … The REAL public client, replaying the full archive through
`/subscribe`, receives every seq except exactly `[85 86 87]`." That rules out an archival
bug and localizes it to serving. Mechanism: the subscribe hot ring was fed from the
*consumer-scoped* `OnEvent` hook while the allocator is *writer-scoped* and shared, so
retry rows punched a hole in a structure that assumed dense seqs; a cursor in the tip side
of the hole made `ReadFrom` panic **while holding `Tail.mu` with no deferred unlock**
(the lock-poisoning half was fixed in `589f632`; see the note at the end of this file),
wedging ingestion process-wide.

Contributing factor 2 from that diary is the reusable lesson: "`hotRing`'s dense-feed
assumption was enforced only by convention; its violation mode was silent wrong-serving
rather than a loud failure."

The fix moved visibility into the writer (`ReadableLog`) and replaced convention with
**five panics** — which is precisely what makes this property cheap to instrument.

## The tripwires (already in the code, as panics)

`internal/ingest/readlog.go`:

| line | condition | meaning if it fires |
|---|---|---|
| 112-114 | `ev.Seq != l.tipSeq` on append | seq allocation and read-log append were not atomic — a producer allocated outside `w.mu`, or two appends raced |
| 141-143 | `nextSeq < l.durable` | the durability watermark regressed — ordered async commits went out of order, or two commits raced |
| 144-146 | `nextSeq > l.tipSeq` | a commit claimed durability for seqs never appended |
| 175-177 | `l.baseSeq > l.durable` | eviction outran durability — a non-durable event was dropped from the only place it exists |
| 196 | `idx >= len(l.entries)` in `ReadFrom` | the exact #244 class: the resident window is not dense |

Plus `segment/writer.go` and `segment/seal.go` hard errors that encode the same class:
`"segment: prepared block order violation: got %d, want %d"` (writer.go:~648),
`"segment: prepared block already committed"`,
`"segment: seal with %d uncommitted prepared block(s)"` (seal.go:62-64),
`"segment: close with %d uncommitted prepared block(s)"` (writer.go:~424).

And `internal/ingest/backfill/completion_batcher.go:~100-112`:
`"forced durable batch at seq %d excludes appended completion %s with lastSeq %d (events
not durable)"` — a deliberate crash-loud guard whose premise is that a forced checkpoint
has drained the pipeline.

~~Each of these is an `Unreachable` (or `AlwaysOrUnreachable`) SDK assertion with a
message that already exists. Converting the panics to Antithesis assertions is a small,
high-yield instrumentation change — and it keeps the "crash loud on our own corruption"
contract (`specs/invariants.md`) while making the state visible to the fault explorer
instead of only to whoever reads the crash log.~~

**SUPERSEDED (Q15, 2026-08-02) on two points.** The verb "converting" is wrong, and
"each of these" is too many. See the two sections below; the table above stays as the
inventory it is.

### Q15 correction 1: assert *alongside*, never replace

The decision is **assert-then-panic** / **assert-then-return-the-error**. Never swap a
panic for an assertion. Three reasons, in the resolution's order: a DST build that
continues where production dies explores states production cannot reach; findings
downstream of a suppressed panic are untriageable; and it violates test-what-you-ship.

Mechanically, that means a site reads

```go
dst.UnreachablePanic("ingest: readable log append seq mismatch", details)  // helper
panic(fmt.Sprintf("ingest: readable log append seq %d, want %d", ev.Seq, l.tipSeq))
```

and Q15 specifically recommends the `dst.UnreachablePanic(msg, details)` helper so each
site stays **one statement** — the alternative (two hand-written strings per site) drifts
apart, and a panic string that no longer matches its assertion name is a triage trap.

### Q15 correction 2: a panic's destiny depends on which goroutine it lands in

This is the fact that reorders the whole list, and it was verified independently:
**only two `recover()` sites exist repo-wide** — `internal/jetstreamd/runtime.go:696`
(`goroutineRoot`) and `internal/client/downloader.go:610`. Re-verified here by grep over
all non-test Go. So:

| Panic site | Lands in | Outcome |
|---|---|---|
| `readlog.go:196` (`ReadFrom`) | **net/http handler goroutine** (via `Tail.ReadFrom` ← `runSubscriberLoop`) | recovered by the stdlib — one connection dies, **process survives and silently degrades** |
| `readlog.go:113/:142` (sync/live) | errgroup under `goroutineRoot` | the exit-0 race — 133/150 runs exit **0** |
| `readlog.go:142/:144` (async) | raw `go p.commit()` (`async_flush.go:53`, no recover above it) | **deterministically loud**, exit 2 |

So "the panics are our loud failure mode" holds on exactly **one of three** paths.

### Q15 correction 3 (an inversion): the returned errors are *more* reliably loud

The segment-writer trio and the completion-batcher guard propagate as errors →
`wrapSegmentPersistenceError` → `recordFatal`/orchestrator → **`g.err` is set** → `Run`
returns non-nil → deterministic nonzero exit. Errors take the one path the exit-0 race
cannot touch. **Converting them to panics would make them less reliable.** Assert at
the guard, keep the error, add no panic.

### Q15 correction 4: a tenth guard, and four that are not worth instrumenting

- **Missing from the list above:** `segment/seal.go:62-63` — `"segment: seal with %d
  uncommitted prepared block(s)"` (verified in place). Load-bearing: `rotateIfFull`'s
  comment documents that the entire `drainMu` + `asyncJobs.Wait()` protocol exists to
  make its precondition hold at rotation.
- **The four `segment/patch.go` guards: assert nothing.** They have no teeth — all four
  fire **before the tmp file is created** (`patch.go:135-140,:161-164,:208-211,:241-247`;
  tmp creation at `:284`) and leave the source byte-identical, so the error return *is*
  the corruption-prevention working. This also retires the catalog's planned
  "`Unreachable` × 4" in `import-patch-is-a-generation-change-source` as over-invested.

### Q15 correction 5: `readlog.go:176` is arithmetically dead

`evictLocked` only advances `baseSeq` while `baseSeq < durable`, and the empty-entries
branch requires `baseSeq == tipSeq`, which forces `durable == tipSeq`. It can fire only
if another invariant already broke — so its assertion would be a permanently-green row
purchased at the cost of a real one. **Do not instrument it.** `readlog.go:196` is
arithmetically similar but **earns its assertion anyway**, because it is the one whose
failure is currently *swallowed* by net/http.

## The synchronization design being tested

Documented lock protocol, `internal/ingest/writer.go:31-48`:

> `drainMu` is an admission barrier for appends and explicit flushes. **Acquire it before
> `mu`**, and hold it through async job submission so `DrainDurability` can safely wait for
> all already-admitted jobs without racing future `Add`.

Places the protocol is load-bearing and non-obvious:

- `Append` (async): `drainMu.Lock` → `mu.Lock` → `appendLocked` → `mu.Unlock` → submit →
  `drainMu.Unlock` → wait → `rotateIfFull` (writer.go:336-352).
- `rotateIfFull` acquires `mu`, **releases it**, then takes `drainMu` and re-acquires `mu`
  (async_flush.go:213-235). Release-then-acquire, not a nesting inversion, but the
  re-check under the lock (`if w.closed || w.active == nil || w.activeBytes <
  w.cfg.MaxSegmentBytes`) is the only thing preventing a double rotation from two
  concurrent appends.
- `DrainDurability` holds `drainMu` across `waitSubmittedAsyncFlushes` **and**
  `asyncJobs.Wait()` (writer.go:510-527, 548-556). Completion requires the pipeline's
  commit goroutine to take `mu`; nothing holds `mu` while blocked on `drainMu`, so this is
  currently deadlock-free — by argument, not by construction.
- `OnAppend` runs *inside* `w.mu` (writer.go:433) and does real work: `tombstone.Observe`
  and two syncstate ratchet writes (`consumer.go:99-116`). So the writer mutex is held
  across another package's locks (`tombstone.Set.mu`, the syncstate store's mutex) — a
  lock-ordering edge that only shows up under contention.
- `SetDurableBatchHook` (writer.go:562-566) mutates `w.cfg.OnDurableBatch` under `mu`
  while `SegmentsDir()` reads `w.cfg` **without** `mu` (writer.go:731-733, comment: "The
  cfg is read-only after Open"). Distinct fields, so not a data race today, but the
  comment is now false and a future field addition makes it one.

## What to assert

- ~~`Unreachable` (one per tripwire, distinct messages): each of the five readable-log
  invariant violations, the three prepared-block ordering violations, and the completion
  batcher's forced-checkpoint guard.~~
  **RESCOPED (Q15): ~6 sites plus two choke points, not 13.** Q15's reachability audit
  is the reason — nine never-firing `Unreachable`s are nine trivially-green rows, which
  buys the appearance of coverage rather than coverage. The surviving spine:

  | # | Site | Shape | Why it survives the audit |
  |---|---|---|---|
  | 1 | `readlog.go:113` | assert-then-panic | the seq-allocator ↔ durability-watermark protocol spans `w.mu`, `drainMu`, the async reorder buffer and five producers — exactly what thread-pausing and CPU modulation explore. Also the **#244 regression tripwire** |
  | 2 | `readlog.go:142` | assert-then-panic | same protocol, durability side |
  | 3 | `readlog.go:144` | assert-then-panic | same protocol, durability side |
  | 4 | prepared-block trio (`segment/writer.go`) + `segment/seal.go:63` | assert at the guard, keep the error | the assertion's job is **naming**: today an order violation surfaces as a generic persistence-shutdown, indistinguishable in a report from a disk fault |
  | 5 | completion batcher (`completion_batcher.go:104-112`) | assert at the guard, keep the error | **highest-value single site.** Continuing past it lets `saveBatchCursor` advance the listRepos cursor past a non-durable completion → crash → permanent silent archive gap. Needs the workload to drive graceful drains during backfill (`force=true`-only) |
  | 6 | `replay.go:167` | **mandatory if we add any assertion at all** | unique among the ten: the error is returned to **one subscriber connection** and dies there — no metric, no fatal escalation, no process signal. **Without an assertion Antithesis structurally cannot see it fire.** Needs cold subscribers below the floor concurrent with rotation |
  | 6b | `handler.go:477-484` | same reasoning | the sibling forward-progress check, currently just `logger.Error` and a disconnect (verified in place) |

  **Not instrumented, deliberately:** `readlog.go:176` (arithmetically dead) and the
  four `segment/patch.go` guards (no teeth). `readlog.go:196` is instrumented despite
  being near-dead, for the swallowed-by-net/http reason above.

- **Choke point A — `goroutineRoot`'s recover block.** `dst.Unreachable("runtime
  goroutine panicked")` with the goroutine name and stack as details, inside
  `internal/jetstreamd/runtime.go:696`'s recover and **before** the re-panic at `:712`
  (both verified in place). One line converts *every* errgroup-goroutine panic —
  including sites nobody instrumented and sites that do not exist yet — into a named
  property. Site assertions name the invariant; the choke point guarantees coverage.
  This is also the assertion the exit-0 race makes **necessary rather than
  nice-to-have**: the panic's process-level signal is racy (133/150 exit 0), so the
  synchronously-emitted assertion is the only race-immune evidence that it happened.
- **Choke point B — the workload-side companion, expected to FAIL.** *"If the daemon
  logged `panic in runtime goroutine`, its exit status is nonzero."* Q15 records this
  as expected-FAIL (133/150) and as **the artifact that motivates the product fix** —
  `goroutineRoot` should `os.Exit(2)` after logging, or surface an error into the
  group, rather than re-panic into the race. Owned by `no-unexplained-daemon-exit`;
  noted here because this property's spine assertions are what make it triageable.
- `Always`: seq uniqueness and density in the durable archive — reading all segments in
  index order, the concatenated seq sequence is strictly increasing with no repeats. This
  is `internal/oracle/invariants.go`'s existing check ("seq uniqueness/monotonicity") but
  run against an archive produced under real concurrency + real faults rather than a
  seeded scenario.
- `Always`: per-DID order preservation, the invariant `specs/invariants.md` calls out
  ("Events for a single DID are replayed in the same order they were ingested, across
  every phase and every segment generation"). Checkable as: for each DID, seqs are
  ascending in read order across segments, and `rev` never regresses for commit kinds
  (the existing `invariants.go` "per-DID rev non-regression").
- `Sometimes`: a retry-runner `AppendBatch` and a live-consumer `Append` interleave within
  one segment block (i.e. one block contains both `KindCreateResync` and live commit rows).
  This is the #244 shape; if it never happens the concurrency is not being exercised.
- `Sometimes`: a compactor `ForceRotate` seals a segment while at least one retry worker
  has appended rows to it in the same block. That is the exact race the compaction
  ordering comment (`compact_deletes.go:88-98`) claims is safe.
- `Reachable`: `DrainDurability` returns while ≥2 retry workers had rows in the same
  pending block — proving the prefix-durability sharing described in
  `resync-tombstone-never-outlives-its-replacement-set` is exercised.

## Faults that matter

- **CPU modulation** and **thread pausing** are the primary tools: they reorder goroutine
  execution without needing instrumentation-heavy scheduling control, and every hazard
  above is an interleaving hazard. **Both are available**: Q1 confirms the default fault
  set is enabled (which covers CPU throttling and node hang), and Q2's approval of the
  SDK behind the `internal/dst` wrapper restores **coverage-guided exploration and
  thread pausing**, which need the instrumentor. Before Q2 those were out of reach —
  that was this property's largest structural risk and it is now closed.
- **Node CPU throttle** creates sustained contention (16 retry workers + firehose + N
  subscribers on a starved container), which is how the readable log's O(n) append
  regression was originally found (see the `pinnedBytes` comment,
  `readlog.go:75-82`: a per-append linear scan "throttled live ingest into an O(n²)
  collapse that could not keep pace with the firehose").
- **Node hang** is the deadlock detector: if a `drainMu`/`asyncJobs` protocol violation
  wedges ingestion, the symptom is a liveness failure (no cursor advance) rather than a
  crash.
- Does **not** require node termination — this is a pure concurrency property. That makes
  it the one property in this cluster that runs usefully on a default fault menu, and
  Q1 confirms that menu is exactly what the tenant has. (Node termination is available
  too, as workload-DIY from an `anytime_` command, but this property does not need it —
  and the one place a restart *does* matter is noted in Open Questions below.)
- **Clock faults are punted (Q1)** and **disk faults are descoped (Q7)**; neither was
  ever part of this property.

## Why the existing rig does not cover it

`internal/ingest/writer_swarm_test.go` and `internal/ingest/orchestrator/merge_swarm_test.go`
do randomized concurrent appends, and `internal/ingest/live/events_swarm_test.go` swarms
event conversion. But: (a) they use `testing/synctest` bubbles and/or a fake clock, so
there is no real disk latency or preemption to reorder; (b) the swarm writer tests exercise
`ingest.Writer` in isolation, not the five-caller production topology; (c) nothing in the
oracle drives 16 concurrent retry workers against a live firehose under a real scheduler —
`specs/notes/2026-06-23-steady-state-failed-repo-retry.md` is 52 lines and the retry
coverage is `retry_test.go` unit-level. The `specs/gotchas.md` entry about
"package-global zstd encoders and `testing/synctest` bubbles" is a direct symptom of how
much of this code runs only inside bubbles.

## Open Questions

- ~~Should the five `readlog.go` panics stay panics under Antithesis, or become
  non-fatal assertions? … Probably: assert **and** panic. Confirm with the owner which
  they prefer, since it changes the observed failure shape. `(needs human input)`~~
  **ANSWERED (Q15, 2026-08-02): assert alongside, never replace — and the guess in this
  question was right but for incomplete reasons.** The full answer is folded into "The
  tripwires" section above: scope to ~6 sites plus two choke points (not 13); use a
  `dst.UnreachablePanic` helper so the panic string and the assertion name cannot
  drift; keep the returned errors as errors, because they are **more** reliably loud
  than panics (they set `g.err`, which the exit-0 race cannot touch); skip
  `readlog.go:176` and the four `patch.go` guards; and add the `goroutineRoot`
  choke-point assertion, which the exit-0 race upgrades from nice-to-have to necessary.
- Is `OnAppend` running under `w.mu` a documented requirement or an implementation detail?
  `compact_deletes.go:88-98` and `consumer.go:80-97` both *depend* on it for correctness
  (the tombstone-set/seal ordering argument), so it is load-bearing — but it also means
  `tombstone.Set.mu` is always acquired inside `w.mu`. If any path ever takes them in the
  other order, that is a deadlock. Grep for `Tombstones.` call sites outside `OnAppend`:
  `Evict` (compactor goroutine), `Replace` (`rebuildLiveTombstones`, before the consumer
  starts), `Len`/`ApproxBytes` (`maybeTriggerCompaction`, after `Append` returns). None
  hold `w.mu`, so the order is consistent today — worth an explicit invariant note.
### Investigation Log

#### Can a second process mutate `segments/` concurrently with `serve`?

- Examined: `cmd/jetstream/main.go:131-136` (the full command list),
  `cmd/jetstream/inspect_segment.go`, `cmd/jetstream/inspect_all.go`,
  `internal/store/store.go:94-140` (`Open`).
- Found: the binary exposes exactly four subcommands — `serve`, `version`,
  `inspect-segment`, `inspect-all`. Both inspect commands are read-only. There is no
  `timestamp import` CLI subcommand (despite the `AGENTS.md` repo-layout line); the
  timestamp import is driven over XRPC *inside* the serve process
  (`internal/importer`, `internal/ingest/orchestrator/import_pass.go`), so it shares the
  writer and the `withRewriteLock`. A second `serve` on the same data dir fails at
  `pebble.Open` on the directory LOCK.
- Conclusion: resolved — segment mutation is single-process by construction, so the
  `withRewriteLock` (an in-process mutex) is sufficient and no filesystem-level lock is
  needed. This also means the Antithesis environment must NOT run a second jetstream
  container against a shared volume; that would be testing a configuration the design
  excludes.

#### What the 2026-08-02 maintainer interview settled for this property (Q15, Q1, Q2, Q14)

- Examined: `open-questions.md` Q15 in full (the tripwire scope decision), Q14 (the
  net/http-recovered panic question, whose Correction 1 bears directly on the #244
  lock-poisoning note in this file), Q1 (faults) and Q2 (SDK/thread pausing).
  Re-verified in code: `grep -rn 'recover()' --include=*.go .` over non-test files —
  **exactly two hits**, `internal/jetstreamd/runtime.go:696` and
  `internal/client/downloader.go:610`; `internal/jetstreamd/runtime.go:693-715` (the
  recover block, the log call, and the re-panic at `:712`);
  `internal/ingest/readlog.go` panic lines `113/142/145/176/196` (note: the third is at
  `:145`, not `:144` — the resolution's `:144` is the `if` line, the panic is the next
  statement); `segment/seal.go:58-64`;
  `internal/ingest/backfill/completion_batcher.go:89-113`;
  `internal/subscribe/replay.go:160-172`; `internal/subscribe/handler.go:470-488`;
  `internal/ingest/async_flush.go:48-55` (the bare `go p.commit()`).
- Found (the scope cut): 13 candidate sites drop to **~6 plus two choke points**,
  because nine never-firing `Unreachable`s are nine trivially-green rows. Rewrote the
  "What to assert" spine as a table with the per-site justification and the reachability
  cost of each.
- Found (the destiny table): a panic's outcome depends entirely on which goroutine it
  lands in, and "crash loud on our own corruption" holds on **one of three** paths.
  `readlog.go:196` is **swallowed by net/http**; `:113/:142` hit the errgroup exit-0
  race; the async path is deterministically loud. Added as a section, because it
  changes how a failing run is read.
- Found (the inversion, and it is the single most counter-intuitive item): the
  **returned errors are more reliably loud than the panics**, since they set `g.err`.
  So the instinct to "make the guards louder by panicking" is exactly backwards.
  Recorded prominently.
- Found (a tenth guard): `segment/seal.go:62-63`, absent from this file's original
  nine-item table, and load-bearing — `rotateIfFull`'s drain protocol exists to make
  its precondition hold.
- Found (two subtractions): `readlog.go:176` is arithmetically dead, and the four
  `segment/patch.go` guards have no teeth (all fire before tmp-file creation, leaving
  the source byte-identical). Neither gets an assertion.
- Found (Q2 unblocks the fault tooling this property most wanted): coverage-guided
  exploration and **thread pausing** need the instrumentor, which the `internal/dst`
  wrapper now permits. That was this property's largest structural risk.
- Not found: any contradiction of this file's #244 analysis. Q14's Correction 1
  confirms the lock-poisoning half was fixed in `589f632`, which this file already
  states parenthetically — no edit needed, and the "hotRing's dense-feed assumption was
  enforced only by convention" lesson stands untouched.
- Conclusion: the property's spine is rebuilt — fewer, better-justified sites; a
  choke-point assertion that covers everything unlisted; and an explicit rule (assert
  alongside, never replace) that reverses the file's original "converting the panics"
  language. Its `Always`/`Sometimes` clauses are unaffected by every resolution.

#### Does a restart re-seed the readable log in a way that can trip `readlog.go:113`?

- Examined: `internal/ingest/writer.go:197-230` (the reconcile and
  `newReadableLog(reconciled, …)` at `:228`), and Q9's resolution (the seq-leasing fix).
- Found: `Open` re-seeds the log with `baseSeq = tipSeq = durable = reconciled`, so a
  stale in-flight producer holding a pre-crash seq would trip the append tripwire. This
  was raised as an open question on
  `subscriber-seq-content-stable-across-restart` and is re-homed here, since `:113` is
  this property's assertion.
- Found (interaction with Q9's fix): seq leasing moves the reseed point up to
  `max(durable evidence, leased ceiling)`. That makes a stale producer's seq *further*
  below the new `tipSeq` — so the tripwire becomes **more** likely to fire and **less**
  dangerous when it does, since the seqs it would have collided with are now leased
  away rather than reused. Worth re-running this property's assertions immediately
  after leasing lands.
- Not found: any in-process path that survives `Open` holding a pre-crash seq — the
  writer is recreated wholesale, so today this is cross-restart reasoning about a
  hypothetical, not a live hazard.
- Conclusion: keep `:113` instrumented (it is already #1 in the spine table) and note
  the Q9 coupling. No change to the property's shape.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
