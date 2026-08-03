---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: User opted in to the issue tracker. Used for bug-history clustering, and as the primary-evidence source for validating the fixed defects that became regression-target properties (#262, #244, #289, #299, #156, #190, #132, #231/#234/#254, #53/#168, #111→#173). Every claim built on an issue was checked against its mechanism in code, its fix commit, or its attached logs/profiles — not its title.
---

# SUT analysis — jetstream

**Updated 2026-08-02** after the maintainer interview (`open-questions.md` Q1–Q21),
which verified several claims here, corrected two, and added four new findings. Items
the interview settled are marked inline.

Produced in single-orchestrator mode with four parallel discovery agents, one
per focus cluster: **(A)** architecture/state/concurrency on the ingest+storage
path, **(B)** serve path/client protocol/version compatibility, **(C)**
liveness/degradation/resources/unproven assumptions, **(D)** bug history/test
strategy/harness reuse/wildcard. Findings are attributed to the cluster that
surfaced them where attribution is useful.

## Summary

Jetstream is a **single-node** Go service (~55k non-test LOC) that archives
every record on an atproto network and serves it back as a replayable stream.
One static binary, one machine, one process holding an exclusive pebble lock on
its data directory. There is no replication, no consensus, no leader election —
`docs/README.md` §6 records the earlier replication design as **DROPPED**, and
`specs/notes/2026-06-27-high-availability-clustering.md` is exploration only.
Nothing in the code is clustered.

Consequences for Antithesis, stated up front:

- The classic distributed-systems targets (split-brain, quorum loss, stale
  leader) **do not exist here**. A second jetstream replica would add state
  space for zero coverage. Replica count is 1.
- The valuable fault surfaces are (i) the **network between jetstream and its
  upstream** relay/PDS/PLC, (ii) **process death and restart** against a real
  filesystem, and (iii) **CPU/scheduling pressure**. *(Interview Q1: clock faults are
  punted, so (iv) "the clock" is out of scope — though Q10 showed the property that
  motivated it is really about concurrency and needs no clock fault at all. Process
  death is DIY from an `anytime_` command rather than a platform fault, which is
  better: a workload-timed kill can be **aimed** at the fsync→commit window.)*
- The system's own test harness is unusually strong and is the reason to reuse
  rather than rebuild — see `deployment-topology.md`.

## Architecture and data flow

Three subsystems: ingest → storage → serve.

### Ingest — a three-phase lifecycle state machine

`internal/ingest/orchestrator` owns the machine and the durable commit points
between phases, so a crash mid-cutover re-enters at the right spot.

1. **Bootstrap** — the live firehose consumer starts *first* and captures
   `subscribeRepos` into a throwaway `backfill/live_segments/` tree, while the
   backfill engine paginates `listRepos` and pulls every repo via `getRepo`.
   The public listener returns 503 throughout. ~16h at full network scale.
2. **Merge** — drain captured live segments into permanent `segments/`, dropping
   events whose rev ≤ the DID's backfilled head (`merge_filter.go`), then run a
   tombstone compaction so the first archive view clients see is already
   delete-compliant. Ends with a post-merge `listRepos` discovery pass.
   `#262`'s fix added a one-shot pending-repo retry pass inside `runMerge`
   (`merge.go:117-138`).
3. **Steady state** — one live consumer pumps the firehose; a failed-repo retry
   runner re-downloads `StatusFailed` repos on the side; compaction runs on a
   cadence.

**Five concurrent callers share one `ingest.Writer` in steady state** (cluster
A, `internal/ingest/writer.go`): the live consumer (`Append`), the failed-repo
retry runner (`AppendBatch`, `DefaultFailedRepoRetryWorkers = 16`), the steady
compactor (`ForceRotate`), the timestamp-import preamble (`ForceRotate`), and N
`/subscribe` subscribers reading its log. This shared-writer seam is where #244
lived and is the highest-value concurrency target in the system.

A deliberate rule that repeatedly tempts "repairs": **a live first sighting is
not a `getRepo` trigger** (`specs/gotchas.md`, #247). An unbackfilled repo
appearing live gets its event archived and nothing else.

### Storage — segment files plus one pebble database

- **`.jss` segment files** — 256-byte fixed header, length-prefixed zstd blocks
  (4096 events; the documented "or 30s" timer **does not exist** — see interview
  finding 1 below), variable footer at seal carrying the block index, a
  segment-level DID bloom, per-block DID blooms (identically sized so they
  index by multiplication), and a collection block index. Columnar layout with
  byte-exact DAG-CBOR payloads, which is what makes the archive auditable.
- **`data/meta.pebble/`** — only what is not cheaply re-derivable:
  `relay/cursor`, `phase`, `repo/<did>`, `account/<did>`, `sync/<did>`,
  `compaction/seq`.
- **The manifest is deliberately not in pebble** — a directory scan plus each
  file's self-describing header, so it structurally cannot drift from disk.

### Serve — two transports

- **`/subscribe`** (v1-frozen wire) and **`/subscribe-v2`** (superset: `seq`,
  base64 `commit.record_cbor`, `#sync`). One handler, two `Subscription`
  configs differing by `V2: true` (`internal/jetstreamd/runtime.go:485-506`).
- **Archive over HTTP/XRPC** — `planBackfill` → `getSegment`/`getBlock`, plus
  `listSegments` and `getZstdDictionary`.
- Fan-out is **pull-based with no per-client outbound queue**. Each subscriber
  reads the writer's **readable log** (in-memory hot tail) or the **cold
  reader** (bounded disk walk through a shared decoded-block LRU).
- **Debug listener is opt-in** (`JETSTREAM_DEBUG_ADDR`, off by default since
  #281) and carries `/metrics`, `/healthz`, `/readyz`, pprof. `/status` is on
  the public listener but is **HTML only** — there is no JSON status. This is a
  hard prerequisite for observation: without the debug listener the workload is
  blind to phase, watermark, cold reads, compaction passes, and reconnects
  (cluster C, cluster D).

## Claimed guarantees — to be tested, not assumed

These are the system's own claims, gathered from `docs/README.md` §2,
`specs/invariants.md`, `specs/client.md`, and package `doc.go` files. Each is a
claim this research turns into a property; none is treated here as verified.

| Claimed guarantee | Where claimed | Property |
|---|---|---|
| fsync the segment block before committing to pebble; the cursor can never be ahead of durable data | `docs/README.md` §3.5, `specs/invariants.md` | `durable-metadata-never-ahead-of-segment-data` |
| Sealed segments are immutable; anything caching segment contents can trust the bytes are stable | `specs/invariants.md` | `ranged-download-never-splices-generations`, `advertised-segment-always-servable` |
| Per-DID order is preserved across every phase and every segment generation | `docs/README.md` §2, §3.4 | `shared-writer-multi-producer-seq-integrity` |
| Seqs never go backwards or duplicate, even on crash and restart | `docs/README.md` §3.1 | `subscriber-seq-content-stable-across-restart` — **Q9: false as written.** True only of *durable* seqs; property ships expected-to-fail |
| At-least-once delivery; no silent loss of in-scope retrievable data | `docs/README.md` §2 invariant 4 | `v2-replay-covers-retained-events`, `backfill-loss-is-never-silent`. **Q11: this also licenses duplicate rows *on disk*** (§2 invariant 1 note), not just on the wire |
| Deletion markers are positive events retained durably forever, never silent absences | `docs/README.md` §2, §3.3 | `did-markers-bypass-collection-filter` |
| Compaction removes only superseded Create/Update rows below the watermark | `docs/README.md` §3.3 | `compaction-watermark-is-honest` |
| DID-level markers bypass collection filters on both endpoints and in backfill | `docs/README.md` §4.5, `segment/sentinel.go` | `did-markers-bypass-collection-filter` |
| planBackfill has no false negatives | `docs/README.md` §3.3 | `backfill-loss-is-never-silent` |
| v1 silently clamps a below-floor cursor; v2 rejects it with a 400 | `docs/README.md` §5.1 | `cursor-policy-v1-clamps-v2-rejects` |
| The server never sends a frame the client cannot decode; compression degradation is never fatal | `internal/subscribe/doc.go`, `specs/client.md` | `v2-zstd-negotiation-never-undecodable` |
| Crash loud on our own corruption; never crash, stop, or exit on bad upstream data | `specs/invariants.md`, `AGENTS.md` | `upstream-fault-never-exits-the-daemon`, `no-unexplained-daemon-exit` — **Q15: crash-loud holds on only one of three goroutine paths** |
| `witnessed_at` stays monotonic with seq; every event in `seg_N` was witnessed before every event in `seg_N+1` | `specs/invariants.md`, `docs/README.md` §8 | **Q10: violated today with a perfect clock** — 100 concurrent backfill workers each freeze a per-repo stamp. `specs/invariants.md:19` is overclaiming |
| A slow reader cannot blow up server memory (no per-client queue) | `internal/subscribe/doc.go` | `cold-read-bounded-work-per-batch` (holds for memory; CPU is the unbounded resource) |
| Latency to clients is "tens of milliseconds"; the daemon is mission-critical and long-lived | `docs/README.md` §9 FAQ, `AGENTS.md` | `ingest-keeps-pace-with-firehose`, `ingest-watermark-bounded-progress` |

## Concurrency model

Ingest is by far the most concurrent area: `internal/ingest` alone has 83
sync/atomic references and 22 `go func` sites; `internal/subscribe` 49/12;
`orchestrator` 29/8.

Specific structure worth knowing (cluster A):

- **Lock protocol on the writer** (`writer.go:31-48`): `drainMu` is an
  admission barrier acquired *before* `mu` and held through async job
  submission. `rotateIfFull` (`async_flush.go:213-235`) takes `mu`, releases,
  takes `drainMu`, re-acquires `mu` — a release-then-acquire, not a nesting
  inversion; the under-lock re-check is the only thing preventing double
  rotation.
- **`OnAppend` runs inside `w.mu`** (`writer.go:433`) and calls into
  `tombstone.Set.mu` and the syncstate store mutex. This cross-package nesting
  is load-bearing for the compaction ordering argument
  (`compact_deletes.go:88-98`) and for the #234/#255 replay ratchets — and it is
  **nowhere stated as an invariant**.
- **Visibility precedes durability, deliberately.** `appendLocked` assigns the
  seq and appends to the readable log before any fsync;
  `ReadableLog.ReadFrom` serves `[baseSeq, tipSeq)` and does *not* consult
  `l.durable`, which bounds eviction only. So `/subscribe` can deliver up to
  4096 non-durable events. This is the adopted design
  (`specs/notes/2026-07-05-readable-log-writer-design.md` §5 option C) and it is
  the window `subscriber-seq-content-stable-across-restart` probes.
- **Ingest liveness has no deadline anywhere** (cluster C). `live.Consumer.Run`
  is a bare `for batch, err := range client.Events(ctx)`
  (`consumer.go:493-506`). If the iterator stops yielding, the loop parks
  forever; the wedge does not error, so neither `runSteadyState`'s `g.Wait()`
  (`steady.go:139`) nor `Runtime.Run`'s `g.Wait()` (`runtime.go:686`) returns.
  **Neither has a timeout.** This is the structural cause shared by #299
  (production, 30 min then 10h34m) and #316 (oracle, hangs to the package
  timeout under two toolchains).

## Failure-prone areas

Ranked by evidence strength, not by intuition.

1. **The shared-writer / hot-tail visibility seam.** #244: two producers, one
   allocator, but the tail was fed from a consumer-scoped hook — a retry punched
   a hole *inside* the resident window, lookups shifted by the hole width, and a
   cursor in the hole panicked while holding `Tail.mu` with no deferred unlock
   (**that lock-poisoning was fixed in `589f632`** — every `readlog.go` panic site is
   now under a deferred unlock and `Tail.ReadFrom` releases `t.mu` before touching the
   log; the history matters, the mechanism is no longer live),
   deadlocking every subscriber *and* `tail.Append`, so "the server stops
   ingesting while still holding its relay cursor." Trigger was not exotic: any
   successful failed-repo retry at the production-default interval. The
   post-fix structure is sound but its safety was "unreachable in production
   today only because the sink is wired solely on the sync steady writer" — a
   wiring accident, not an invariant (clusters A, B, D).
2. **Compaction as terminal amplifier.** Compaction is what converts a seq
   reorder into permanent erasure, and it is implicated in four of the eight
   worst data-loss bugs (#57, #156, #231/#262, #269) while being the reported
   *symptom* in almost none (cluster D). #156 was real: the steady compactor
   built its tombstone snapshot from the in-memory `Set`, which collapses a key
   to its global-max seq, so `SnapshotRange`'s upper bound excluded a key
   updated above the watermark and left a superseded row durably retained at or
   below a committed watermark — served to backfill clients as a live record.
3. **The `#account`/`#identity` rev asymmetry.** Commits and `#sync` carry a
   rev, so the verifier gives them replay protection and the merge filter can
   rev-filter them (`merge_filter.go:40` filters commit kinds + sync only).
   `#account` and `#identity` carry **no rev**. #231, #254, #234 and #262 are
   four manifestations of that one asymmetry, each patched with a bespoke seq
   ratchet — and the repo's own #111→#112→#115→#173 chain is evidence that
   per-use-site sentinel fixes do not converge (cluster D wildcard W3).
4. **Cold-read and rotation seams on the serve path.** #190 (a rotation-seam
   TOCTOU that could silently drop a whole sealed segment; the guard was
   deleted and re-added *within one PR*) and #300 (OPEN: the active flushed
   region is re-decoded from byte 0 per batch). `internal/subscribe` carries
   exactly **one** mutation-campaign mutant, `internal/client` one, and
   `internal/xrpcapi` **zero** — while the oracle report's own §10 names "a
   serving/client-path data-loss bug" as the most likely bug to slip through
   today (clusters B, D).
5. **Liveness pathologies that accrete rather than break.** #289: an O(n²)
   per-append metrics scan over a ~545k-entry readable log took 99.80% of CPU
   (5s profile) and produced a ~4-hour firehose lag on a box that was never
   down. #299: a per-DID verify lock held across an unbounded CAR fetch
   flatlined appends for 30+ minutes with `reconnects_total=0` and the socket
   still delivering 2.4 MB/s. **Neither was reachable by any seed sweep or
   fault tier** — both were found by an operator noticing a wrong number
   (cluster C, cluster D). Both DoDs ask for the same missing signal:
   live-consumer lag behind the firehose tip. It does not exist.
6. **Unbounded tombstone memory when compaction fails.** `runSteadyCompactor`
   logs and retries forever by design, and `Tombstones.Evict` is called *only*
   after `saveCompactionWatermark` succeeds — every earlier return path evicts
   nothing, while `Observe` runs on every appended event with **no cap check**
   (`--compaction-tombstone-cap` is a *trigger*, not a ceiling). The team
   reasoned about this leak in the compaction-*disabled* case
   (`steady.go:47-54`) but not the compaction-*failing* case (cluster C).
7. **Silent acceptance of the invariant-violating direction at startup.**
   `ingest.Open` (`writer.go:203-212`) reconciles `seq/next` *upward* from
   segment data, but if pebble is *ahead* of durable data — the load-bearing
   invariant broken — it silently accepts pebble's value and returns success.
   No assertion, no metric, no error (cluster A). This is the single
   highest-value instrumentation point found.
8. **A stringly-typed fatal/transient classifier.** `isLocalRetryError`
   (`retry.go:490-499`) decides process-exit-vs-retry by substring-matching the
   error message against four generic English fragments, and a `true` propagates
   to a non-zero process exit with no reclassification anywhere on the path
   (verified end to end). Both directions are failures: a false positive exits
   the daemon on upstream input, a false negative swallows real local
   corruption (cluster C).

## Findings added by the maintainer interview (2026-08-02)

Five defects verified in code during the Q&A that were not in the original analysis.
Each is independent of Antithesis and worth filing on its own merits.

1. **The documented 30-second block flush does not exist.** `docs/README.md:157`
   promises a flush at 4096 events *or* 30 s elapsed. The timer was deferred in
   `specs/notes/2026-05-21-live-firehose-consumer-design.md:24` and never landed — no
   flush ticker anywhere in `internal/ingest` or `internal/jetstreamd`. Consequence:
   the delivered-but-not-durable window is **unbounded in wall-clock** on a firehose
   stall, not the few seconds the event count implies. Fix the timer or fix the doc.
   *(Q9.)*

2. **`witnessed_at` monotonicity is violated in normal operation, with a perfect
   clock.** `backfill/handler.go:111` takes one timestamp per repo before the MST walk;
   atmos calls the handler from a worker pool
   (`atmos@v0.2.14/backfill/handler.go:10-12`); `DefaultBackfillWorkers = 100`; batches
   flush mid-walk every 1024 records into the **shared** writer. So inversions in seq
   order are the expected steady state during backfill. `segment/writer.go:720-734`
   even computes block bounds as a running min/max — code written by someone not
   assuming monotonic input. **`specs/invariants.md:19` is overclaiming**, which
   matters because that file is what agents are told to trust. One-line fix: ratchet at
   the `appendLocked` choke point. *(Q10.)*

3. **In production wiring, no budget bounds the shutdown path.** Every layer the team
   wrote chooses exit-dirty over wait-forever (`stopRun` selects on ctx and returns an
   error on timeout; the client drain is explicitly bounded). But `runServe`
   (`cmd/jetstream/main.go:481-503`) blocks on `rt.Run(runCtx)` **first** and creates
   the shutdown-timeout context only *after* Run returns — so if any errgroup member
   fails to unwind, `g.Wait()` blocks forever and `Close` never starts. The bounded
   machinery is unreachable. Adjacent doc defect: §7.1 tells operators to size
   container stop-grace off `SHUTDOWN_TIMEOUT` alone, but the true bound with defaults
   is ≥ `CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT`, so a compliant operator gets
   hard-killed mid-drain by a *healthy* shutdown. *(Q13.)*

4. **A recovered handler panic can wedge the block cache permanently.**
   `internal/subscribe/blockcache.go:113-141`: the first cold reader for a key installs
   `inf` in `c.inFlight`, unlocks, then runs `decode()`/`wrapEntries` with **no defer
   and no recover**. `close(inf.done)` happens only on the normal path, and waiters
   block at `<-inf.done` with **no ctx select**. So a panic there — which net/http
   recovers — leaves the key resident forever and every later cold reader of it blocks
   un-reclaimably, immune to client disconnect and to shutdown's drain budget. This is
   the modern descendant of #244's "a panic leaves shared state wedged". Fix: a `defer`
   closing `inf.done` with an error and deleting the key, plus a ctx select on the
   wait. *(Q14.)*

5. **`syncstate/store.go:313-319` states a false invariant.** "A durable identity row
   always has a durable ratchet" does not hold in the fsync→commit window;
   `ingest.Open` repairs only `seq/next` and never touches `sync/*`, and
   `RecordAccountSeq`/`RecordIdentitySeq` have one call site each with no repair path.
   The provable claim is the weaker "a durable relay cursor *covering* the row always
   has a durable ratchet." Both #231 and #234 record this residual verbatim and accept
   it; it has been filed zero times. Contrary to those issues' "root fix is in atmos",
   a **jetstream-only fix exists**: rebuild the ratchets from segment content at
   `Open`, where the at-risk rows are already being walked and carry
   `UpstreamRelayCursor` in their columns. *(Q11.)*

**One correction to this document's own earlier content:** the #244 lock-poisoning
described in the bug-history section was **fixed in `589f632`** and is historical only.
Every `readlog.go` panic site is now under a deferred unlock, and `Tail.ReadFrom`
releases `t.mu` before touching the log. Annotated inline where it appears. *(Q14.)*

**And one structural finding about the crash-loud posture** (Q15): only **two**
`recover()` sites exist repo-wide, so a panic's fate depends entirely on which
goroutine it lands in — the serve path is swallowed by net/http, errgroup goroutines
hit the exit-0 race (`g.Wait()` unblocks before `exit(2)`, and `g.err` was never set —
measured 133/150 runs exiting **0**), and only raw goroutines like `go p.commit()` are
deterministically loud. Related inversion: the **returned-error** guards are *more*
reliably loud than the panics, because they set `g.err`.

## Unproven assumptions

- **`witnessed_at` monotonicity is stated as an invariant and enforced nowhere.**
  It is stamped once per batch from `cfg.now()` and `appendLocked` never
  compares it to the previous event. The manifest validates **seq** monotonicity
  on load and every refresh (`manifest.go:232,750`, "refuse it loudly") with **no
  witnessed-at analogue** — while three `sort.Search` call sites depend on the
  ordering, and `cursor.go:295-301` silently falls back on the inconsistent case
  rather than failing loud. Sealed segments are immutable, so one clock
  excursion bakes a bad envelope in forever. `specs/gotchas.md` — the designated
  home for accepted limitations — has no clock entry (cluster C).
- **The lookback floor is wall-clock-derived and assumed monotone.**
  `manifest.go:657` computes `time.Now().UnixMicro() - lookback`. A forward jump
  larger than `--cursor-lookback` trips the all-segments-older clamp and refuses
  **every connected v2 client at once**; each re-backfills, and five
  non-advancing cycles reach `ErrFatal`. The client's own code comments assert
  "the floor only advances" (`live.go:409-411`) (cluster B).
- **"Sealed segments are immutable" is true of bytes and false of identity**
  (cluster D wildcard W4). Compaction rewrites at the *same index and same path*,
  so the content addressed by `seg_N` changes. `getSegment` knows this and
  derives validators from the fd it serves; the block cache keys on checksum.
  But `specs/invariants.md` — the file agents are told to read first — states the
  strong form without the caveat, so a reader who trusts it as written will
  build an index-keyed cache that serves stale rows.
- **The async backfill flush pipeline is the production default and is
  end-to-end untested** (cluster A). `DefaultBackfillAsyncFlushWorkers = 4`
  selects a wholly different code path, and no oracle tier sets it — every tier
  runs the sync writer. Compounding it, `async_flush.go:168` calls `os.Stat`
  directly instead of `w.cfg.FS`, and `activeBytes` is the only input to the
  async rotation decision — so the injected-FS test seam structurally cannot
  observe or drive async rotation. That is why #132's code path has no
  crash/power-loss coverage.
- **Nothing has ever run the production configuration**, and the repo says so
  (cluster D wildcard W1). `specs/gotchas.md`: `set dotenv-load` applies `.env`
  to every recipe including `run-prod`, and "a faithful production-config recipe
  is deferred to pre-1.0 vetting." The inversion is instructive: the *oracle* is
  more production-faithful than local dev (it never sets `SkipMergeDiscovery`),
  but three defaults differ from what any test exercises —
  `COMPACTION_INTERVAL` 4h, `COMPACTION_TOMBSTONE_CAP` 32,000,000, and
  `READ_LOG_RETENTION_BYTES` 256 MiB. **#289 only manifested at the 256 MiB
  production default, only after days.** A harness that copies the oracle's
  config inherits the oracle's blind spot; one that copies production's never
  compacts.
- **The harness's flakiness fixes keep adding synchronisation production does
  not have** (cluster D wildcard W7, offered as a vague-but-shaped signal):
  `BarrierBeforeCutover` in the restart child, a simulator fanout buffer sized
  to exceed the whole run, and `bubbleDrain = synctest.Wait` pacing. Each is
  individually justified by "production recovers differently." Collectively the
  deterministic tier tests a system that cannot fall behind, cannot drop, and
  cannot race its own cutover — three properties production does not have.

## Verified negatives — do not spend budget here

Recorded so downstream work doesn't re-chase them (mostly cluster A and B):

- `walkSealedSegment` mixing manifest block indexes with fresh-file offsets is
  safe because `segment.Rewrite` preserves `BlockCount` and the seq envelope
  1:1, and the cold block-cache key includes the fresh header checksum — so the
  `OnSegmentCompacted` → `InvalidateSegment` ordering cannot serve stale rows.
- Segment mutation is single-process by construction (pebble LOCK; only
  read-only or server subcommands exist).
- `Kind.IsMaterialization()` is exactly `{Create, Update, CreateResync}`, so
  sync/delete/account/identity marker rows can never be dropped by compaction.
- `MaxSegmentBytes == 0` means "default 256 MiB", not "unbounded."
- Genuinely bounded resources: readable-log bytes in steady state (synchronous
  flush keeps pinned ≈ one block), the async-flush channels and reorder map,
  stream-error metric label cardinality, and the repo-action limiter's entry map.
- **#57 is not a defect.** Closed with no fix commit and a maintainer comment
  calling it "a hallucination caused by insufficiently rigorous oracle tests";
  the issue body contains its own disproof and the offending assertion was
  deleted a day later (`51871c6`). Do not build a property on it. The genuine
  member of that family is #156.
- **#318 is a feature proposal, not a defect** (zero subprotocol code exists).
- `segment/` is the best-tested package in the repo (5,280 LOC, 32 test files,
  7,349 test LOC) with no correctness defect ever recorded in the format itself.
  Least worth Antithesis budget.

## Bug-history framing

**209 of 210 issues were authored by one person**, median time-to-close 7.9
hours, 138 of 202 closed inside 24h (cluster D). This is a solo-author work log,
not a triage queue. Therefore **issue density measures where the author looked,
not where bugs are, and the absence of issues in a subsystem carries almost no
reliability signal.** Two corollaries:

- Severity is not recoverable from labels: #53 (permanent whole-repo drop) and
  #156 (superseded rows served as live) are both labeled `testing`; #168 (record
  goes missing) is unlabeled.
- Bugs are filed against symptoms, not owners, so structural owners look clean:
  #190's root cause is manifest-publish ordering but it is filed under
  `subscribe`; #262 is a phase-transition ordering bug filed under `ingest`.

The quiet zones that matter most: **`internal/store`** (628 LOC, zero issues,
yet four of the worst data-loss bugs are about what gets written to pebble and
in what order — plus a defect deferred verbatim in *both* #231 and #234 and
never filed), **`internal/xrpcapi`** (1,117 LOC, zero recorded defects ever, in
the public CDN-facing egress path, while #26 "validate XRPC segment egress" sat
open 539 hours), **`api/`** (4,648 LOC of generated code, zero tests, and this
exact class has bitten twice via sibling generated deps — #141, #117), and
**`internal/timestamp`+`internal/importer`** (2,723 LOC, 2 issues, one of which
indicts itself: "Oracle coverage for import-then-rewrite (currently absent —
why this went unnoticed)").

**41% of the tracker is labeled `testing`**, and the oracle+simulator+mutation
trio is 68 issues and 23,327 lines of test code. The largest single subsystem in
this repo is the thing that finds bugs. That is the context for the reuse steer,
and it is the right read.

## Assumptions

- Single-node, single-process ownership of the data dir. The environment must
  not run two jetstream containers over a shared volume.
- The workload can set `JETSTREAM_DEBUG_ADDR` so `/metrics` is reachable.
  Several properties have no observable without it.
- Simulator defaults must be overridden (accounts down, traffic rate up,
  compaction interval down, firehose history up) — see `deployment-topology.md`
  §Configuration. With stock defaults, compaction never runs and most
  compaction-adjacent properties are vacuous.

## Open Questions

**All of the questions this document originally raised were answered in the
maintainer interview** — see `open-questions.md` for the full record with evidence.
Summary of the resolutions that bear on this analysis:

- **Faults (Q1):** the default set is enabled; node termination is DIY from an
  `anytime_` command; clock faults are punted; disk faults are descoped (Q7) and stay
  covered by the existing `segment.IOFaultInjector` tier.
- **SDK (Q2):** approved behind a paradedb-style `internal/dst` build-tag wrapper, so
  SUT-side assertions are available rather than deferred.
- **Coverage-claim bias (Q3):** accepted as-is — mutant counts in this document are
  **attention signals, not measurements**. The campaign driver stops at the first
  killing tier, one recorded result was proved vacuous, and 8 of 51 mutant ids are
  retired, so "43/43 KILLED" is a curated set. Properties justified by a production
  incident or a claimed guarantee are unaffected; the six clauses that cite mutant
  counts are the ones to read sceptically.
- **Topology (Q6):** the simulator and the oracle workload are merged into one
  process, so ground truth is a Go pointer and no HTTP control plane exists; a third
  thin client container keeps the client↔jetstream fault direction available.

What remains open is implementation-level and lives in `deployment-topology.md`
§Open Questions — chiefly whether `AGENTS.md`'s dependency whitelist means "not in the
shipped binary" or "not in the module graph", and how many config profiles the run
budget supports.
