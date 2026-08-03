---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Evaluation lens consulted the tracker where a property's implementability depends on whether an open issue's mechanism is still present (notably #300 and #316).
---

# Evaluation — Implementability (Lens 3)

Question asked of every one of the 25 properties: **can the invariant actually be
checked, given the planned 3-container topology, the workload's reach, the 10 GB
machine budget, and the codebase as it exists at `effb81ca`?**

Method: every observable named in a property's **Invariant** row was checked
against the code — metric names reconstructed from `Namespace`+`Subsystem`+`Name`
in the nine `metrics.go` files, exported symbols checked with `grep '^func [A-Z]'`
over non-test files, cited line numbers read directly, env-var levers enumerated
from `cmd/jetstream/main.go` and `cmd/simulator/main.go`. Two GitHub issues were
checked for still-open status because a property's value depends on it.

The headline result is not that the catalog is wrong about what exists — the
metric-name inventory and the checker-reuse claim both hold up almost perfectly.
It is that **the topology's day-1 promise ("every property can be asserted from
the workload container") is contradicted by the catalog's own Invariant rows for
four properties and one whole tripwire set**, and that **the ground-truth
comparison plan has a seq-space problem whose only bridge is unexported and
in-process.**

---

## Catalog-wide findings

### CW-1. The day-1 "reuse the production image untouched" claim is false for 4 properties plus the tripwire set

`deployment-topology.md` §"Instrumentation strategy: day 1 / day 2":

> **Day 1 — reuse the production image untouched.** Every property in the catalog
> can be asserted from the workload container using existing Prometheus counters
> and existing public endpoints.

The catalog's own Invariant rows contradict this. Four properties name an
in-process check as their **primary** assertion, with no external observable that
carries the same information:

| Property | Primary assertion | Why no external observable |
|---|---|---|
| `durable-metadata-never-ahead-of-segment-data` | `Always` at `ingest.Open` on `!foundEvents \|\| pebbleSeq <= maxSeq+1` | Both operands are locals in `Writer.Open` (`internal/ingest/writer.go:196-210`). `Open` **repairs** the benign direction (`reconciled > pebbleSeq → saveNextSeq`) before anything is published, so `jetstream_ingest_next_seq` reads the *post*-reconcile value and `maxSeq` is never exposed at all. |
| `async-backfill-flush-pipeline-crash-safety` | `Always` in `rotateIfFull`/`commitAsyncFlush` on `activeBytes <= MaxSegmentBytes + oneBatchBytes`; `Reachable` on the "async flush stopped before job %d committed" error string | `jetstream_ingest_active_segment_bytes` exists, so the bound is *samplable* — but a transient overshoot between two flushes is invisible to a scraper, and the error string is log-only. |
| `compaction-watermark-is-honest` | over-drop `Always`, whose named reuse point is `OnBeforeCompactionPass` | See P-1: it is a Go func field with no path from the production binary. |
| `cold-read-bounded-work-per-batch` | The catalog itself says the `Always` "needs SUT-side instrumentation to be checkable at all" | Confirmed: see P-8. |

Plus `shared-writer-multi-producer-seq-integrity`'s entire `Unreachable` set — the
five `readlog.go` panics, the three `segment` prepared-block errors, the
completion-batcher guard — is in-process by construction.

The production image is `CGO_ENABLED=0` + `-extldflags=-static` +
`gcr.io/distroless/static-debian12:nonroot` (`Dockerfile:37,44,58`), and the
Antithesis Go SDK needs CGO. So all of the above land in the deferred
`Dockerfile.instrumented`.

**Suggested action:** make the day-1/day-2 split per-property and explicit. For
each of the five, state what day-1 residue survives (for `compaction-watermark-is-honest`,
a periodic-XRPC-snapshot substitute does exist — see P-1) and mark the rest
day-2-only. Alternatively promote the instrumented SUT image to day 1, which the
catalog's own "Open Questions" already flags as a `(needs human input)` decision.

### CW-2. `internal/client` instrumentation is free — no `Dockerfile.instrumented` needed, and the catalog treats it as blocked

```
$ go list -deps ./cmd/jetstream | grep -E 'jetstream/internal/client|jetstream$'
github.com/bluesky-social/jetstream/api/jetstream
github.com/bluesky-social/jetstream/cmd/jetstream
```

The production binary does **not** depend on `internal/client`. The thick client
runs inside `dstworkload`, which the topology already builds
`CGO_ENABLED=1` + instrumented + glibc base. So SDK assertions placed directly in
`internal/client/*.go` cost nothing in the SUT image and require no second SUT
Dockerfile.

Concretely this dissolves or downgrades four stated blockers:

- `v2-zstd-negotiation-never-undecodable`: "The two `refreshDict` arms are internal
  to the client and need SDK calls at those lines; a workload can only infer them
  from the absence of binary frames after a reconnect, which is fragile." The two
  arms are at `internal/client/live.go:334-346` (refetch → new decoder → swap) and
  `:348-352` (`zstdDecoder.Close()`, `zstdDictID = 0`, warn "continuing
  uncompressed"). Both are directly assertable on day 1.
- `cutover-seam-monotonic-and-gapless`: `max()` at `engine.go:618`,
  `maxRebackfillStalls` fatal at `engine.go:677-684` (`maxRebackfillStalls = 5`,
  `engine.go:24`; `ErrFatal` at `internal/client/errors.go:15`, re-exported at
  `/home/exedev/jetstream/client.go:23`). The `Unreachable` on "re-backfill made
  no progress after `maxRebackfillStalls` cycles" is a one-line SDK call.
- `backfill-loss-is-never-silent`: the per-entry stop-and-continue is at
  `downloader.go:358-376` (`failed = true` at `:365`, error dispatched `:366`,
  remaining futures drained without dispatch `:358-360`); the recoverable-error
  emit is `engine.go:415,437`.
- `segment-generation-changes-under-active-download`: its open question "Should the
  property also prove the *client's* recovery loop ran?" — yes, and cheaply, via a
  `Reachable` at `errSegmentGenerationChanged` (`segmentfetch.go:69`). (Subject to
  CW-10, which says the loop still won't *fire* in this topology.)

**Suggested action:** add a note to the topology's instrumentation section
distinguishing "SUT-side (needs instrumented image)" from "in-module but
workload-linked (free on day 1)". Roughly a third of the catalog's SUT-side wishes
fall in the second bucket.

### CW-3. Ground-truth event-log comparison has a seq-space problem, and the only bridge is unexported and in-process

Three facts, each verified:

1. `oracle.ExpectedEventLogFromFirehose(w, cursor, limit)` stamps
   `segEvents[i].Seq = uint64(evt.Seq)` — the **simulator's firehose seq**
   (`internal/oracle/expected_eventlog.go:87`).
2. `oracle.NormalizeEventLog(events []ObservedEvent)` copies `ev.Seq` straight
   through (`internal/oracle/eventlog.go:174-181`) — for anything derived from
   jetstream's archive that is **jetstream's local seq**.
3. The only code that reconciles the two rewrites `ev.Seq = uint64(ev.UpstreamRelayCursor)`
   and lives in `eventLogRecorder.RowsByUpstreamCursor` (`eventlog.go:127`),
   `rowCountInRangeLocked` (`:73`), and `ObservedUpstreamCursors` (`:151`) —
   **unexported methods on an unexported type**, fed by an in-process
   `Observe(*segment.Event)` hook on the live append path.

And `UpstreamRelayCursor` cannot be recovered from the archive by anyone.
`segment/event.go:70-74`:

```go
// UpstreamRelayCursor is the relay subscribeRepos cursor that produced
// this event. It is carried in memory for internal consumers (sync-state
// hosting promotion, the simulator oracle); it is not on any subscriber
// wire and the current segment block format does not persist it.
UpstreamRelayCursor int64
```

`oracle.ObservedEvent` (`internal/oracle/model.go:36-45`) has no such field either.

Consequences for the topology's checker-reuse table, which lists "all five
`CompareEventLog*`" as **Unchanged**:

| Checker | Verdict in this topology |
|---|---|
| `CompareEventLogCoverage` | **Usable.** Its doc (`eventlog.go:238-249`) says coverage matches on `kind+did+collection+rkey+rev+payload-hash` but "NOT seq, so it is seq-space-agnostic: **callers should zero the Seq field on both sides**". Note the implementation keys a `map[EventLogRow]struct{}` on the whole struct, so the zeroing is the caller's obligation, not automatic. This is the loss detector and it survives. |
| `CompareEventLogs`, `CompareEventLogMultiset` | **Not usable across the two spaces.** Positional/sorted comparison over the full struct including `Seq`. Zeroing `Seq` destroys the ordering information the positional compare exists for. |
| `CompareEventLogsCompacted`, `CompareEventLogsCompactedMultiset` | **Not usable against `ExpectedEventLogFromFirehose`.** `filterCompactedExpectedRows` decides droppability with `if row.Seq > watermark { continue }` (`eventlog.go:~283`) against a *jetstream* compaction watermark. With `Seq` zeroed every row is ≤ watermark; with `Seq` left as the firehose seq the comparison is meaningless. The doc on `CompareEventLogsCompactedMultiset` says the intended inputs are "two physical scans of the same stream (e.g. pre- and post-compaction disk snapshots)" — i.e. both in jetstream's space. This is exactly the "free win" the topology claims closes the over-drop gap ("zero non-test call sites today"), and it is not free. |

Also: `durable-metadata-never-ahead-of-segment-data`'s second `Always` clause —
"compares persisted `relay/cursor` against the max `UpstreamRelayCursor` in the
archive" — is **unimplementable by any observer**, including an in-process one
reading segments, because the field is not persisted. It is checkable only from the
live-append hook, i.e. it is a fundamentally different (and narrower) assertion
than the row states.

**Suggested action:** rewrite the topology's checker table to mark the four
seq-sensitive comparators as needing a bridge that does not exist outside the
package; either export a `RowsByUpstreamCursor` equivalent (which still needs an
SUT-side hook to feed it) or scope the workload to `CompareEventLogCoverage`.
Restate or drop the `relay/cursor` clause. This is the single highest-impact
correction in this document because the topology's whole "ground truth is mostly
already solved by a type designed for it" argument rests on it.

### CW-4. `MaxSegmentBytes` (256 MiB) has no flag or env var — one P0 `Always` is vacuous and its anti-vacuity `Sometimes` fires for the wrong reason

`internal/ingest/config.go:31`: `const defaultMaxSegmentBytes int64 = 256 << 20`,
applied at `:194-195`. `grep -n 'MaxSegmentBytes\|SegmentBytes' cmd/jetstream/*.go`
returns nothing; `jetstreamd.Options` exposes only `BootstrapLiveMaxSegmentBytes`
(`options.go:63`), itself unflagged. `MaxEventsPerBlock` is likewise unflagged.

Effects on `async-backfill-flush-pipeline-crash-safety` (P0):

- `Always(activeBytes <= MaxSegmentBytes + oneBatchBytes)` is trivially satisfied
  on any run writing < 256 MiB of *compressed* segment bytes. At the topology's
  recommended 200 accounts, that threshold is never approached, so the property's
  central bound is vacuous — which is the opposite of what a P0 wants.
- `Sometimes(segments_rotated_total > 0 under sustained backfill)` cannot
  distinguish a size-triggered rotation (the #132 shape) from a `ForceRotate`.
  Both funnel through `Writer.rotateLocked`, and `incSegmentsRotated()` is called
  once, at `internal/ingest/writer.go:689`. The compaction pass force-rotates on
  *every* pass (`internal/ingest/orchestrator/compact_deletes.go:100`), so at the
  topology's `JETSTREAM_COMPACTION_INTERVAL=5s` the counter climbs every 5s
  regardless of anything the property cares about.

The same force-rotate is a *load-bearing benefit* elsewhere: it is why a
200-account run produces sealed segments at all, which every read-path,
compaction, and egress property needs. Worth stating explicitly in the topology,
because it is currently an accidental dependency.

**Suggested action:** add "`MaxSegmentBytes` needs a flag (one line)" to the
topology's Configuration section alongside the three existing verified blockers,
or restate the property's `Always` as an active-bytes bound that does not require
reaching the threshold. Separately, either add a `reason` label to
`segments_rotated_total` or replace the `Sometimes` with one keyed on
`active_segment_bytes` crossing the threshold.

### CW-5. The topology's readable-log sizing structurally excludes `ingest-keeps-pace-with-firehose`'s bug regime

`internal/ingest/readlog.go:14`: `DefaultReadLogRetentionBytes int64 = 256 << 20`.
The #289 mechanism and its scale are recorded in the code at `readlog.go:73-79`:

> `pinnedBytes` is the running sum … Maintained incrementally so
> `publishMetricsLocked` stays O(1): a prior per-append linear scan of every
> resident entry made append O(n) and, as the resident set grew to the byte cap
> (**~500k entries**), throttled live ingest into an O(n^2) collapse.

256 MiB / 500k ≈ 537 B/entry. The topology's sizing table recommends **8–16 MiB**
(`JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES`), i.e. ~15k–30k resident entries —
3–6% of the regime, and the quadratic term is ~1000× smaller. The catalog's
anti-vacuity guard `Sometimes(readable_log_bytes >= 0.9 * retention_cap)` then
passes trivially at 8 MiB while never entering the regime it exists to prove was
entered. It measures the wrong quantity: #289's cost is in *entries*, and there is
no `readable_log_entries` gauge (`internal/ingest/metrics.go:65-87` exports
`readable_log_bytes`, `_pinned_bytes`, `_pinned_overrun_bytes`, `_floor_seq`,
`_durable_seq` — all bytes or seqs).

Note also that the two artifacts want opposite things from the same knob: 8–16 MiB
is recommended precisely *because* it "forces cold reads, which several
reachability properties need."

**Suggested action:** accept that this needs a dedicated throughput profile at
256 MiB (a third profile, on top of the two `--cursor-lookback` profiles the
catalog already flags), and restate the `Sometimes` in resident-entry terms
(needs a new gauge, ~3 lines, day-2) or in `readable_log_pinned_bytes` terms
against 256 MiB.

### CW-6. `/status` is HTML-only — confirmed, and one property's wording relies on it

`internal/web/handler.go:149-156` routes only `/status` and `""`; `serveStatus`
never reads `Accept` (no `r.Header.Get("Accept")` anywhere in `internal/web/*.go`);
`Content-Type` is unconditionally `text/html; charset=utf-8` at `:197` (and `:175`
on the 503 path). `internal/status` builds a `status.Snapshot` struct but exposes
no JSON route.

`upstream-fault-never-exits-the-daemon`'s `Always(process alive … `phase` still
`steady_state`)` should read `jetstream_orchestrator_phase == 3`
(`PhaseGaugeSteadyState = 3`, `internal/ingest/orchestrator/metrics.go:36`), not
`/status`. Minor wording refinement; the observable exists.

### CW-7. The simulator's marker gap is one-third smaller than the catalog says, and one P0 has a producer the catalog doesn't credit

`buildTrafficMixTables` (`internal/simulator/world/traffic.go:56-68`) builds the
live kind mix from `TrafficMix{Create, Update, Delete, Identity}` only.
`generateOneLocked` (`:81-99`) can emit exactly two things: a `#commit` or an
`#identity` frame. `TrafficMix` is a `world.Config` field with **no CLI flag**, and
`cmd/simulator serve` never sets it (`cmd/simulator/main.go:87-95`), so it is
pinned at `DefaultTrafficMix() = {Create:75, Update:15, Delete:10, Identity:3}`.

Three corrections follow:

1. **`#identity` IS reachable from the stock binary**, at ~2.9% of live events. So
   `did-markers-bypass-collection-filter`'s clause-(2) anti-vacuity ("a v1
   identity marker") is free, and its open question "How does a containerized
   workload **cause** account deletes, identity changes, and `#sync`?" overstates
   the gap by one of three. That matters because that open question currently
   carries a `(needs human input)` and concludes "without an answer all four
   `Sometimes` are unreachable and the property is decoration."
2. `#account` (delete/status) and `#sync` are genuinely unreachable from live
   traffic — the `/_oracle/generate` control plane is a hard dependency for those
   two arms.
3. **`KindSync` tombstones have a second producer the catalog does not credit.**
   `SegmentHandler.HandleRepoResync` (`internal/ingest/backfill/handler.go:89`)
   emits a synthetic `KindSync` DID tombstone (`syncTombstoneEvent`, `:279-300`)
   followed by `KindCreateResync` rows — and it is called from the **failed-repo
   retry runner** at `internal/ingest/backfill/retry.go:339`, not from any `#sync`
   frame. That path is reachable with nothing but network faults on the
   jetstream↔simulator link. So `resync-tombstone-never-outlives-its-replacement-set`
   (P0) does **not** hard-depend on `/_oracle/generate`, which its Open Questions
   and Why-It-Matters framing imply. Confirmed the ordering the property relies on:
   `retry.go:339-346` is `HandleRepoResync` → `DrainDurability` → `OnComplete`
   (catalog cites `:342-348`, off by 3).

### CW-8. The initial-records lever is misnamed in both artifacts; the real lever works but is uniform and expensive

Catalog (`resync-tombstone-...` open question): "`world.DefaultConfig()` caps
`InitialRecordsMax` at 1000, strictly below the 1024 batch size. Requires
`--initial-records-max` ≥ 3000 or the property is vacuous."
Topology sizing table: "`JETSTREAM_SIM_INITIAL_RECORDS` max | 1000 | ≥3000".

Both describe a mechanism that isn't in play:

- `cmd/simulator serve` never calls `world.DefaultConfig()`. It constructs
  `world.Config` literally (`cmd/simulator/main.go:87-95`) and sets only
  `InitialRecords`. `InitialRecordsMin`/`InitialRecordsMax` are therefore Go
  zero values (**0**), not `DefaultConfig()`'s 0/1000
  (`internal/simulator/world/config.go:64-66`).
- `initialRecordCounts` (`internal/simulator/world/initial_records.go:6-11`) takes
  the `cfg.InitialRecords > 0` branch and gives **every** account exactly that
  many records — a flat count, not the 0/1–10/10–100/100+ distribution at `:23-37`.
  Default is 5.
- There is no `--initial-records-max` flag. `InitialRecordsMin/Max` are reachable
  only from the in-process oracle harness via
  `JETSTREAM_ORACLE_MIN/MAX_INITIAL_RECORDS` → `oracle.Config`
  (`internal/oracle/config.go:12-13`) → `world.Config`, and that harness does not
  run in this topology.
- **Good news:** the working lever is `JETSTREAM_SIM_INITIAL_RECORDS` (flag
  `--initial-records-per-account`), and `Config.validate()` imposes only `>= 0`
  (`config.go:103-104`). `segmentHandlerAppendBatchSize = 1024`
  (`internal/ingest/backfill/handler.go:42`). So `JETSTREAM_SIM_INITIAL_RECORDS=1025`
  makes the multi-batch resync window reachable **with an existing env var and no
  code change** — a stronger position than the catalog claims.
- **Cost:** it is uniform. 200 accounts × 3000 = 600k bootstrap records, all of
  which jetstream must backfill before cutover. On a 10 GB budget that pushes the
  interesting steady-state window a long way into the run and may not complete at
  all. If this property is the target, `JETSTREAM_SIM_ACCOUNTS=20` +
  `INITIAL_RECORDS=3000` (60k records, still 3 batches per repo) is the cheaper
  shape — i.e. a fourth config profile.

**Suggested action:** correct both artifacts' knob name and default; add the
20-account variant as an explicit profile for the resync property.

### CW-9. The real client's ranged download is single-part in this topology, so two properties' client-recovery arm is unreachable

`segmentPartSize = 16 << 20` (16 MiB) at `internal/client/segmentfetch.go:44`.
It is **not configurable**: copied into the unexported `Downloader.segPartSize`
(`downloader.go:66,92`), whose only other writer is
`segmentfetch_test.go:42`. No `Option`, no setter, no flag. (Contrast:
`SetSegmentStripes` exists.)

With compaction force-rotating every 5s (CW-4), sealed segments in this topology
will be kilobytes to a few MB. The real client therefore never issues a multi-part
ranged request, and `maxGenerationAttempts = 2` (`segmentfetch.go:58`),
`errSegmentGenerationChanged` (`:69`), and `fetchSegmentGeneration` (`:125`) stay
dead — the exact loop `segment-generation-changes-under-active-download`'s
Why-It-Matters cites as "nothing in the repo proves that loop has ever executed."

Both properties remain implementable **workload-side** with a bespoke HTTP client
issuing small explicit `Range` + `If-Range` requests, which is what their Invariant
rows actually describe. So the safety and reachability assertions survive; the
claim about the client's recovery loop does not.

**Suggested action:** state in both properties that they test the *wire contract*,
not the client's generation-retry loop, and either add a part-size option to
`internal/client` (small, and per CW-2 free to instrument) or record the loop as an
accepted blind spot.

### CW-10. Arming DID-keyed application faults has a startup-ordering problem

The `/_oracle/faults` plan is sound on the concurrency axis — verified: every
`FaultPlan` mutator takes a mutex and is additive (`AddGetRepoHTTPFailures`
`internal/simulator/http/faults.go:196-206` does `st.remaining += count` under
`p.getRepo.mu`; same shape at `:210`, `:250`, `:274`, `:298`; the schedule setters
at `:323`, `:442`, `:508` reset under `p.subscribeRepos.mu`). A runtime POST
endpoint mutating a live plan is safe.

The problem is *when*. Every mutator is keyed by an **exact DID**
(`AddGetRepoHTTPFailures(did, …)`, `AddGetRepoCARTruncations(did, …)`,
`AddPLCFault(did, …)`) — no pattern, no wildcard. `upstream-fault-never-exits-the-daemon`
needs `StatusFailed` rows for its steady-state retry loop to run over, which means
the fault must be armed **before jetstream's bootstrap worker reaches that DID**.
But the workload must first learn DIDs from the simulator, all three containers
start together, and `dstworkload` is the container that emits `setup_complete` —
there is no primitive that orders `first_seed_world` ahead of jetstream's
bootstrap. At 200 accounts × 5 records bootstrap may finish in seconds.

Workarounds, none free: raise `INITIAL_RECORDS` so bootstrap is long enough to arm
into (interacts with CW-8's cost); arm a PLC fault for a DID so *identity
resolution* fails on later re-attempts (the retry runner re-resolves); or accept
that the row is created by an Antithesis network fault rather than an
application-protocol one, which loses the property's whole point (the
application-protocol faults are what carry upstream-controlled text into
`isLocalRetryError`'s substring match).

Affects `upstream-fault-never-exits-the-daemon` primarily, plus the
`AddGetRepoCARTruncations` arm of `ingest-watermark-bounded-progress` and the
partition arm of `did-markers-bypass-collection-filter` clause (4).

---

## Property-specific findings

### P-1. `compaction-watermark-is-honest` — `OnBeforeCompactionPass` is unreachable from the production binary

The Invariant row: "`OnBeforeCompactionPass` (`compact_deletes.go:135-137`) exists
to let a harness snapshot the pre-compaction stream at exactly the right instant
and **is the reuse point**."

Verified: the hook exists at `compact_deletes.go:135-136` and is declared at
`internal/ingest/orchestrator/config.go:267` and forwarded from
`internal/jetstreamd/options.go:137` → `runtime.go:395`. But
`grep -rn 'OnBeforeCompactionPass' cmd/` returns **nothing** — `cmd/jetstream`
never sets it. Its only non-orchestrator caller in the repo is
`internal/oracle/harness_test.go:279`. So it needs (a) the instrumented SUT image
*and* (b) a new mechanism to publish the snapshot out of process — neither is in
the plan.

**An implementable substitute exists** and is worth writing into the property:
the workload periodically snapshots the whole archive over
`planBackfill`→`getSegment`/`getBlock`, records the max jetstream seq `S` in the
snapshot, and later re-scans and runs
`CompareEventLogsCompactedMultiset(snapshot, rescan_trimmed_to_Seq<=S, W_current)`.
Both sides are in jetstream's own seq space, so unlike CW-3 this composition is
sound, and the tombstones needed to compute droppability are *in* the snapshot
stream. Cost: repeated whole-archive downloads racing a 5s compaction cadence,
and a snapshot that is always somewhat stale (which biases toward false
over-retention reports, not false over-drop reports — the safe direction).

Two open questions also resolve: `SkipChecksum: true` is confirmed at
`compact_deletes.go:236`; the `ctx.Err()` fold is confirmed at `:404-415` with the
comment stating exactly the reason the catalog cites.

### P-2. `durable-metadata-never-ahead-of-segment-data` — clause 2 is unimplementable as written

See CW-3. Clause 1 needs the instrumented image (CW-1). The property's own open
question ("Can `relay/cursor` legitimately exceed the max archived
`UpstreamRelayCursor`…") is moot: there is no max archived `UpstreamRelayCursor`.
`jetstream_livestream_upstream_cursor` (`internal/ingest/live/metrics.go:133`,
"Last persisted upstream relay cursor", set at `consumer.go:392`) gives the
persisted side but there is nothing to compare it against on the archive side.

### P-3. `shed-subscriber-resumes-without-loss` — the precondition is only half-tunable and needs ≥100k events

Resolves the property's second open question definitively. `SlowLagThreshold` is
declared at `internal/subscribe/config.go:38`, defaulted to
`DefaultSlowLagThreshold = 100_000` (`:23`, applied `:58-59`), consumed as
`lagThreshold` at `internal/subscribe/tail.go:81`. The only production
construction site, `internal/jetstreamd/runtime.go:285-291`, sets `Logger`,
`Metrics`, `ReadBatch`, `SlowWindow`, `SlowMinRate` — and **not**
`SlowLagThreshold`. No flag, no env var anywhere in `cmd/` or
`internal/jetstreamd/`.

`SlowWindow` and `SlowMinRate` *are* tunable
(`JETSTREAM_SUBSCRIBE_SLOW_WINDOW`, `JETSTREAM_SUBSCRIBE_SLOW_MIN_RATE`), so the
window and rate dimensions can be squeezed. The lag dimension cannot: the clock
arm needs a subscriber genuinely ≥100,000 seqs behind, which needs ≥100k events to
exist and be sustained while a forward clock jump lands.

The detector's shape is confirmed exactly as the catalog describes
(`internal/subscribe/slowdetect.go:43-76`): `observe(pos, lag uint64)` — cursor and
lag only, no term for how long `Tail.ReadFrom` took, no hot/cold distinction. And
the metric side needs nothing new: `jetstream_subscribe_adversarial_drops_total`
confirmed at `internal/subscribe/metrics.go:138`.

### P-4. `advertised-segment-always-servable` — one open question resolved, and the `Always` as written will fail on a legitimate not-ready window

"Must 503 be carved out? XRPC handlers can be wrapped with `withReady`; whether
`getSegment` and `listSegments` are both gated, and whether they can disagree,
decides this."

Resolved: `getSegment`, `getBlock`, `listSegments`, and `planBackfill` are **all**
wrapped in the *same* `withReady(cfg.Ready, …)` (`internal/xrpcapi/server.go:83-91`),
and `withReady` returns an `xrpc.Error` with `StatusCode: http.StatusServiceUnavailable`
and `Name: "ServiceUnavailable"` (`:125-139`). One shared `ReadyFunc`, so they
cannot disagree.

But that makes the stated `Always(getSegment status < 500, and never 404 for an
advertised index)` **wrong as written**: 503 is ≥ 500 and is the correct answer
during startup or a restart, so the assertion would fire on healthy behaviour.
Refinement: `Always(status != 404 && (status < 500 || status == 503))`, or gate
sampling on `/readyz`. The 5xx-is-a-defect argument still holds for the three
genuine 500 paths, all confirmed labelled in situ at
`internal/xrpcapi/getsegment.go:48-51` ("Manifest believes this segment exists but
we cannot open it: a real inconsistency (rotation/deletion race). Surface it
loudly"), `:58-64` (`f.Stat()`), `:70-77` (`ReadSealedHeader`).

### P-5. `ingest-keeps-pace-with-firehose` — a better, exact observable already exists

The Invariant row computes `tip_lag` workload-side "by comparing the newest
`/subscribe-v2` frame's `time_us`/`rev` TID against the simulator's own firehose
tip (`/_oracle/firehose-tip`)", and the property's own open question flags that
this "conflates lag with clock skew — and this property must then never run
concurrently with clock faults."

Both sides of a much cleaner comparison already exist and are in the **same seq
space**:

- `GET /_oracle/firehose-tip` returns `{seq: w.CurrentSeq()}`
  (`internal/simulator/http/firehose_tip.go:29-33`; `World.CurrentSeq()` at
  `internal/simulator/world/world.go:96`) — the simulator's firehose seq.
- `jetstream_livestream_upstream_cursor` (`internal/ingest/live/metrics.go:131-134`)
  is the last **persisted** upstream relay cursor, i.e. jetstream's position in
  *that same* firehose seq stream.

So `Always(sim_tip - upstream_cursor <= D_events)` is a two-gauge subtraction with
no clock in it at all. It lags by up to one durable block (it is set after the
persist at `consumer.go:392`), which is a known, bounded, harmless bias.

This is strictly better than what the row specifies, removes a `(needs human
input)`, and removes the constraint that the property cannot co-run with clock
faults. The catalog's separate wish for a `jetstream_livestream_tip_lag_seconds`
gauge remains a nice-to-have but is no longer necessary.

The `Sometimes` guard is still broken by CW-5.

### P-6. `bounded-shutdown-with-wedged-subsystem` — the budget formula overstates the code's own bound

`Always(observed_exit_latency <= budget)` where budget is
"`ShutdownTimeout` + `ClientDrainTimeout` + margin". Verified defaults:
`shutdown-timeout` 5s (`cmd/jetstream/main.go:194-198`), `client-drain-timeout`
10s (`:199-204`). But `cmd/jetstream/main.go:494` builds `shutdownCtx` from
`shutdown-timeout` **alone** and passes it to `rt.Close`, so the enclosing deadline
is 5s, not 15s. A 12s exit would satisfy a 15s budget while already having blown
the code's own contract by 2.4×.

This also part-answers the property's third open question: the two timeouts are not
additive in the implementation; the drain runs *inside* the 5s context. So the
documented operator guidance in §7.1 (size stop-grace off `SHUTDOWN_TIMEOUT`) is
arguably right and the 10s `ClientDrainTimeout` is the value that is
under-specified.

Refinement: assert against the enclosing 5s bound (plus container-teardown margin),
and separately assert that the drain completed rather than being cut off.

#316 verified still **OPEN** (`gh issue view 316` → `"state":"OPEN"`,
`"closedAt":null`, title "oracle: bound steady-phase strict-memory crashpoint
shutdown"), so the mechanism is present and this is a live target rather than a
regression guard — as the property's first open question says.

### P-7. `cold-read-bounded-work-per-batch` and `cold-replay-spans-compaction-rewrite` — the block cache is fully opaque

`internal/subscribe/blockcache.go` exists and has `generationBySegment
map[uint64]uint64` at `:35` (initialised `:71`, read `:82`, incremented in
`invalidateSegment` `:90`, staleness-compared `:151`) — but **every symbol in the
file is unexported and the file imports no prometheus**, and
`internal/subscribe/metrics.go` defines no cache metric. The only externally
visible knob is `ColdReaderConfig.BlockCacheBytes` (set at
`internal/jetstreamd/runtime.go:283`).

So:
- `cold-replay-spans-compaction-rewrite`'s open question "Can the block cache's
  `generationBySegment` counter be exported to give an exact rather than inferred
  signal?" answers to: not without an SUT change. The inferred signal (changed
  `checksum` at unchanged `index` across two `listSegments` polls) is the only
  day-1 option, and it is what the Invariant row already specifies. That property
  is implementable as written.
- `cold-read-bounded-work-per-batch` has **no numerator available at all**.
  `cold_reads_total` (`metrics.go:133`) is a bare count of `ReadFrom` calls that
  fell to disk — no bytes, no blocks decoded, no events walked, no duration
  histogram. `bytes_encoded_total` (`:72`) is egress-side pre-compression JSON, not
  decompression work. And because the cache emits nothing, `cold_reads_total`
  cannot even distinguish a cache-served read from a fresh decode — which weakens
  the `Sometimes` too, not just the deferred `Always`. The catalog's "only the
  `Sometimes` is implementable" verdict is correct but should note this.

#300 verified still **OPEN** (`"state":"OPEN"`, created 2026-07-10, title
"subscribe: cold reads in the active flushed region re-decompress the whole active
file per batch"), and the mechanism is intact: `WalkActiveFS(fs vfs.FS, path
string, fn func([]Event) error)` at `segment/scan.go:116` takes no offset or resume
parameter. So the property's "Is #300 expected to be fixed before this property is
implemented?" resolves to "not yet."

### P-8. `shared-writer-multi-producer-seq-integrity` — tripwires confirmed, one line off by one, one `Sometimes` partly workload-reachable

All five `readlog.go` panics confirmed, at **113, 142, 145, 176, 196** — the
catalog says 144 for the third (`"readable log durable %d beyond tip %d"`). All
five are inside `ReadableLog` methods under `l.mu`, so all need the instrumented
image.

One anti-vacuity `Sometimes` is cheaper than the row implies: "one block contains
both `KindCreateResync` and live commit rows" is checkable from a **downloaded**
block via `getBlock`, since `segment.Event.Kind` is persisted
(`segment/event.go:75`). Only the second `Sometimes` ("a `ForceRotate` sealed a
segment a retry worker had just appended to") genuinely needs SUT-side signal.

### P-9. `v2-replay-covers-retained-events` — the `Lookback <= 0` finding is confirmed exactly; the topology should pin the value

`internal/subscribe/handler.go:170` is `case deps.Lookback <= 0:` — the **first**
arm of the switch — returning `cursorPlan = CursorPlan{Mode: ModeLive}` at `:176`.
`deps.V2` is consulted only in the default arm, at `:216`
(`RejectBelowFloor: deps.V2`). So with `JETSTREAM_CURSOR_LOOKBACK=0`,
`ResolveCursor` is never called and `RejectBelowFloor` is unreachable: a v2 client
sending a stale seq cursor is silently served the live tip instead of the documented
`cursor too old` 400. The catalog's finding is verbatim correct.

Practical note: the topology's Configuration section never names a
`JETSTREAM_CURSOR_LOOKBACK` value, and the catalog's two-profile plan implies a
squeezed one. It must be > 0 in both profiles or clause (b) of this P0 fails on day
one for a config reason rather than a code reason.

`replay.go:167` confirmed — the "cold replay made no progress at seq %d before
readable-log floor %d (rotation seam invariant violated)" error is at `:167-169`,
guarded by `noProgress >= 2`.

### P-10. `cursor-policy-v1-clamps-v2-rejects` — clamp conflation confirmed and worse than described; one open question resolves against the row's premise

`handler.go:252-254` (`if cursorPlan.Clamped { mode = "clamped" }`) overwrites the
`seq`/`time_us`/`live` label **unconditionally**, so
`cursor_requests_total{mode="clamped"}` merges at least four causes: future or
unstarted-writer seq (`cursor.go:166`), seq-0 floored to 1 (`cursor.go:179`),
below-lookback-floor v1 silent clamp (`cursor.go:196`), and future `time_us`
(`cursor.go:205`) — plus whatever `translateTimeUSToSeq` clamps. The mode dimension
is lost entirely. The Invariant row's insistence on using the wire observable
(first delivered seq) is right and should be stated as mandatory, not preferred.

The property's second open question — "Is `NextSeq` guaranteed `> 0` in steady
state? `(partial: cursor.go:171-176 asserts the writer floors NextSeq to 1)`" —
misreads the code. Lines 169-176 are a **comment** explaining that the writer
floors `NextSeq` to 1; the code at `:177-180` floors the *client's* `startSeq`
(`if startSeq == 0 { startSeq = 1; plan.Clamped = true }`). A separate
`NextSeq == 0` case at `:165` drops to live mode, not to seq 1. So the
future-cursor-goes-to-live-tip contract is satisfied by two different code paths
and the assertion should distinguish them — otherwise a regression that makes
`NextSeq` read 0 would pass the property.

Distinct labels *do* exist for `unavailable` (`handler.go:205`), `resolve_failed`
(`:229`), `too_old` (`:236`), `disabled` (`:256`), so the too-old
anti-vacuity `Sometimes` has a clean signal.

Pre-upgrade file I/O confirmed: `segment.Open` at `cursor.go:303` and
`r.DecodeBlock(blockI)` at `:309`, reached from `ResolveCursor`, which
`handler.go:211` calls before the upgrade ("Resolve cursor BEFORE upgrade so a bad
cursor returns HTTP 400", `handler.go:165`). The only observability is the
`cursor_resolve_seconds` histogram (`handler.go:218`). So the node-throttle → 503-not-400
arm is checkable.

### P-11. `witnessed-at-monotonic-under-concurrent-ingest` — the workload-side form needs nothing new

`/subscribe-v2` frames carry both `seq` (`internal/subscribe/encoder.go:94`) and
`time_us` (`:91`), and `Event.DisplayTimeUS()` (`segment/event.go:99-104`) returns
`WitnessedAt` whenever `IndexedAt == 0`, which holds absent a timestamp import. So
`Always(time_us non-decreasing as seq increases)` is implementable from the wire
with zero SUT change, exactly as claimed. The stronger SUT-side analogue is
well-targeted: `validateSegmentSeqMonotonicity` confirmed called at
`internal/manifest/manifest.go:750` inside the refresh path, so a witnessed-at twin
would sit next to it — but `internal/manifest` is linked into `cmd/jetstream`, so
it needs the instrumented image.

`manifest.go:657` confirmed: `floorTimeUS := time.Now().UnixMicro() - lookback.Microseconds()`
followed by the all-segments-older clamp at `:663-665` returning
`last.MinSeq` — the mechanism `cutover-seam-monotonic-and-gapless`'s headline
clock path depends on.

### P-12. `v2-zstd-negotiation-never-undecodable` — the second-image mechanism is confirmed cheap, with one caveat

`//go:embed zstd_dictionary_v2` at `internal/subscribe/compress.go:75`;
`var DictionaryV2ID = mustParseDictID(zstdDictionaryV2)` at `:94`; server
strictness at `internal/subscribe/handler.go:139-143` (rejects
`uint32(id) != DictionaryV2ID` with a 400 carrying `ZstdDictRejectedMarker` and the
current ID). `internal/subscribe/zstd_dictionary_v2` is a checked-in 64 KiB file,
and `justfile:319-320` provides `train-subscribe-dict` (`go run ./testing/dicttrain
--host {{host}}`).

So the property's open question — "Is building a second image with a different
embedded dictionary acceptable (build time, registry, config)?" — is a pure
build-cost question with **no code change**: swap the file, rebuild. Caveat:
`dicttrain` needs a live `:8080` firehose to train against, so producing a
*legitimately different* dictionary has its own prerequisite. If only the *ID* must
differ (which is all the property's server-strictness and rejection arms need), a
trivially perturbed dictionary is sufficient and cheaper.

Per CW-2, the `refreshDict` arms are day-1 assertable in the workload container.

### P-13. `checkSegmentStructure` is unexported — the topology's reuse claim needs a route

Topology §Checker reuse: "keep `checkSegmentStructure` / `segment.VerifySealedMetadata`
for validating a *downloaded* segment file, which is reuse with no volume at all."

`checkSegmentStructure` is lowercase at `internal/oracle/segments.go:163` and is
reachable only through `ObserveSegments*`. A route does exist and should be
written down: `ObserveSegmentsFS(fs vfs.FS, dataDir string)` (`segments.go:23`)
accepts an injected FS, so the workload can write downloaded segment files into a
`vfs.MemFS` directory and call it. `segment.VerifySealedMetadata(r *Reader)`
(`segment/verify.go:22`) is genuinely exported and directly usable.

---

## Passes — claimed observables verified to exist

**Every metric name the catalog's Invariant rows depend on exists**, with the full
`jetstream_<subsystem>_<name>` form reconstructed from
`Namespace`/`Subsystem`/`Name`:

| Catalog name | Verified at | Type |
|---|---|---|
| `jetstream_ingest_next_seq` | `internal/ingest/metrics.go:61` (subsystem `ingest`) | Gauge |
| `jetstream_ingest_segments_rotated_total` | `internal/ingest/metrics.go:46` | Counter |
| `jetstream_ingest_active_segment_bytes` | `internal/ingest/metrics.go:56` | Gauge |
| `jetstream_ingest_readable_log_bytes` (+`_pinned_bytes`, `_pinned_overrun_bytes`, `_floor_seq`, `_durable_seq`) | `internal/ingest/metrics.go:66,71,76,81,86` | Gauges |
| `jetstream_compaction_watermark_seq` | `internal/ingest/orchestrator/metrics.go:199-201` (subsystem `compaction`) | Gauge |
| `jetstream_compaction_segments_rewritten_total` | `internal/ingest/orchestrator/metrics.go:176` | Counter |
| `jetstream_compaction_tombstone_set_entries` / `_bytes` | `internal/ingest/orchestrator/metrics.go:151,161` — `GaugeFunc` over `ts.Len()` / `ts.ApproxBytes()` | GaugeFunc |
| `jetstream_compaction_passes_total{result}` / `passes_early_total` / `rows_dropped_total{reason}` | `metrics.go:130,141,191` | Counters |
| `jetstream_orchestrator_phase_transitions_total{from,to}` | `metrics.go:88`, labels `[]string{"from","to"}` `:90`, incremented `:245`; label values are `lifecycle.Phase` strings `"bootstrap"`/`"merging"`/`"steady_state"` (`internal/lifecycle/phase.go:19,26,31`) | CounterVec |
| `jetstream_orchestrator_phase` | `metrics.go:83`; `PhaseGaugeSteadyState = 3` `:36` | Gauge |
| `jetstream_subscribe_cold_reads_total` / `hot_reads_total` / `subscribers` / `adversarial_drops_total` / `cursor_requests_total` | `internal/subscribe/metrics.go:133,128,52,138,117` | Counters/Gauge |
| `jetstream_livestream_events_received_total` / `reconnects_total` / `sequence_gaps_total` / `upstream_cursor` | `internal/ingest/live/metrics.go` (subsystem `livestream`) | Counters/Gauge |
| `jetstream_backfill_failed_total` | `internal/ingest/backfill/metrics.go:61` (subsystem `backfill`) | Counter |
| `jetstream_ingest_dropped_events_total{source,reason}` | required by `oracle.ScrapeDropCounters`, which errors if absent (`internal/oracle/adversarial.go:136-138`) | CounterVec |

So the metric-name inventory in the topology's Assumptions ("the metric-name
inventory" as one of five empirical checks) holds. `cutover-completes-under-upstream-disruption`
in particular needs no new instrumentation: all four of its observables exist with
the right label dimensions.

**The checker-reuse claim holds, verified two ways.** `go list -deps ./internal/oracle | grep -x testing`
is empty. Of the 18 non-test files in `internal/oracle`, only `doc.go:25` and
`pipelistener.go:18` mention `testing` at all, and both are prose in comments
("a `testing/synctest` bubble"). An in-module `cmd/` binary can import the
checkers directly.

**Every oracle function the topology names is exported from a non-test file**, at
these exact locations: `Compare` (`compare.go:13`), `Reconstruct`
(`reconstruct.go:8`), `CheckStructuralInvariants` (`invariants.go:32`),
`CheckInvariants` (`:21`), `CheckCompacted` (`compacted.go:20`),
`CheckFoldConvergence` (`foldconvergence.go:54`), `NormalizeEventLog`
(`eventlog.go:174`), `CompareEventLogs` (`:200`), `CompareEventLogMultiset`
(`:231`), `CompareEventLogCoverage` (`:249`), `CompareEventLogsCompacted` (`:266`),
`CompareEventLogsCompactedMultiset` (`:275`), `ExpectedEventLogFromFirehose`
(`expected_eventlog.go:21`), `GroundTruthFromWorld(w *world.World)`
(`groundtruth.go:18`), `ScrapeDropCounters(ctx, *http.Client, baseURL)`
(`adversarial.go:112`), `ExpectedDropFloors([]world.AdversarialEntry)` (`:173`),
`ClassifyCompactedFailure` (`bisect.go:88`), `BuildSwarmFaultPlan`
(`faults.go:58`), `ObserveSegments`/`ObserveSegmentsFS`/`ObserveSealedSegments*`/
`ObserveBootstrapSegments*` (`segments.go:17,23,33,39,46,52`), `NewTrace(io.Writer)`
(`trace.go:29`), `Trace.Record` (`:35`), `ConfigFromEnv`/`ParseConfigFromEnv`/
`ParseConfigFromLookupEnv` (`config.go:41,59,52`). `EventLogRow` is JSON-tagged as
claimed (`eventlog.go:16-27`, payload reduced to `payload_len` +
`payload_sha256_64`).

**Every `world.Generate*ForTest` the `/_oracle/generate` plan names exists,
exported, non-test**: `GenerateRecordOpForTest` (`traffic.go:310`),
`GenerateMultiOpCommitForTest` (`:371`), `GenerateSyncForTest` (`:552`),
`GenerateSilentMutationThenSyncForTest` (`:566`),
`GenerateSilentMutationThenCommitForTest` (`:583`), `GenerateAccountDeleteForTest`
(`account_view.go:212`), `GenerateAccountReactivateForTest` (`:222`),
`GenerateAccountStatusForTest` (`:233`), `GenerateIdentityForTest` (`:245`),
`GenerateMalformedIdentityForTest` (`:263`), `GenerateOneForTest` (`:208`),
`GenerateAdversarialOpForTest` (`adversarial.go:156`), `GenerateAdversarialSyncForTest`
(`:300`), `GenerateVerifierRejectedCommitForTest` (`:427`).
`w.AdversarialLedger()` at `adversarial.go:140` returning `*AdversarialLedger` with
`.Entries()` at `:130`. `AdversarialEntry` (`:71-80`) has all-exported fields and
its two enum types are `string`-based (`:47`, `:58`), so it JSON-round-trips with
no tags needed.

**The `/_oracle` precedent and the one-line blocker are exactly as described.**
`internal/simulator/http/firehose_tip.go` exists; `oracleFirehoseTipURLPath =
"/_oracle/firehose-tip"` (`:15`); mounted only behind
`HandlerOptions.EnableFirehoseTip` (`handler.go:41-46`, mount at `:66-68`).
`NewHandlerWithOptions(w, publicURL, opts)` at `handler.go:60`; `HandlerOptions` at
`:21` carrying `Faults *FaultPlan`, `OnGetRepoServed`, `EnableFirehoseTip`,
`ListReposPageLimit`. And `cmd/simulator/main.go:128` is
`mux := simhttp.NewHandler(w, publicURL)` — confirming that one line is why no
`HandlerOptions` hook is reachable from the standalone binary (catalog/topology say
line 131; it is 128).

**`FaultPlan` is safe to mutate at runtime** — see CW-10 for the details; every
mutator is mutex-guarded and additive, so the POST endpoint design is sound.

**All configuration levers the topology names exist as env vars** in
`cmd/jetstream`: `JETSTREAM_DEBUG_ADDR`, `JETSTREAM_COMPACTION_INTERVAL`,
`JETSTREAM_COMPACTION_TOMBSTONE_CAP`, `JETSTREAM_COMPACTION_REWRITE_WORKERS`,
`JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES`,
`JETSTREAM_SUBSCRIBE_BLOCK_CACHE_BYTES`, `JETSTREAM_SUBSCRIBE_READ_BATCH`,
`JETSTREAM_SUBSCRIBE_SLOW_WINDOW`, `JETSTREAM_SUBSCRIBE_SLOW_MIN_RATE`,
`JETSTREAM_CURSOR_LOOKBACK`, `JETSTREAM_BACKFILL_ASYNC_FLUSH_WORKERS`,
`JETSTREAM_SHUTDOWN_TIMEOUT`, `JETSTREAM_CLIENT_DRAIN_TIMEOUT`,
`JETSTREAM_SKIP_MERGE_DISCOVERY`, `JETSTREAM_SEGMENT_CACHE_MAX_AGE`. And in
`cmd/simulator`: `JETSTREAM_SIM_ADDR`, `_DATA_DIR`, `_RESET`, `_SEED`, `_ACCOUNTS`,
`_INITIAL_RECORDS`, `_COMMITS_PER_SEC`, `_TRAFFIC_RATE_MULTIPLIER`,
`_FIREHOSE_HISTORY`, `_PUBLIC_URL`.

**The unknown-env-var blocker is exactly as described.**
`knownForeignJetstreamEnvPrefixes` is exactly `{"JETSTREAM_APP_", "JETSTREAM_SIM_"}`
(`cmd/jetstream/main.go:74-80`), consulted at `:527`. `cmd/simulator` has no
`Before` hook and therefore no rejection, so a shared `.env` breaks jetstream only —
matching the topology's fix. `.dockerignore` excludes `.env`, `*.md`, `Dockerfile`,
`.git`, `bin/` — and does **not** exclude `internal/`, so the simulator build and
the embedded zstd dictionaries are both in the context.

**`/metrics` placement confirmed.** `mux.Handle("GET /metrics", promhttp.HandlerFor(...))`
is on `debugMux()` (`internal/server/server.go:370`), alongside `/healthz` (`:374`)
and `/readyz` (`:382`); `publicMux()` (`:327-341`) carries only `/`, `/status`, and
registered extra routes. `/subscribe` and `/subscribe-v2` are both registered
(`internal/jetstreamd/runtime.go:486,496`). So `JETSTREAM_DEBUG_ADDR=:6060` is
correctly identified as a hard prerequisite for roughly half the catalog, and
`Dockerfile:80` already `EXPOSE`s 6060.

**Spot-checked line references resolve within ±3 lines in every case**:
`writer.go` reconcile (~196-210 vs. cited ~203), `readlog.go` panics
(113/142/145/176/196 vs. 113/142/144/176/196), `async_flush.go:168`
(`info, statErr := os.Stat(path)` — the bare `os.Stat` bypassing `w.cfg.FS`,
confirmed exactly), `compact_deletes.go:135-137`/`:236`/`:404-415`,
`replay.go:167`, `manifest.go:657`/`:750`, `filter.go:302-316`, `plan.go:352`/
`:369-372`, `getsegment.go:48-77`, `slowdetect.go:43-76`, `retry.go:490-499`
(exactly), `retry.go:339-346` (cited 342-348), `engine.go:618` (exactly),
`engine.go:677-684` (cited 680-683), `live.go:135`/`:179`/`:334-352`,
`cursor.go:204`/`:295-301`/`:303-317`, `handler.go:170-176`/`:252-254`,
`subscribe/metrics.go:138`, `segment/sentinel.go`, `internal/subscribe/compress.go:75,94`.

**Both open issues the lens depends on are still open**, so the mechanisms are
present rather than historical: #300 (`"state":"OPEN"`, created 2026-07-10,
"cold reads in the active flushed region re-decompress the whole active file per
batch") and #316 (`"state":"OPEN"`, "bound steady-phase strict-memory crashpoint
shutdown"). `WalkActiveFS` still takes no offset (`segment/scan.go:116`),
confirming #300's mechanism independently of the issue text.

**Container split is adequate for every stated fault vector.** Every fault a
property names is either a jetstream↔simulator link fault (reachable: separate
containers), a jetstream↔workload link fault (reachable: separate containers), a
whole-container node fault on jetstream (reachable), or a clock fault (global). No
property in the catalog requires a fault to land *between* two services that the
plan co-locates. The one documented ceiling — PLC/PDS/relay share one mux
(`internal/simulator/http/handler.go:60-80`) so identity-resolution faults always
arrive with relay faults — is not load-bearing for any of the 25 properties as
written.

---

## Uncertainties

- **Whether `client_drain` runs inside the 5s `shutdownCtx`.** I traced
  `cmd/jetstream/main.go:494` building the context from `shutdown-timeout` and
  passing it to `rt.Close`, but did not follow `Runtime.Close` through to the
  `client_drain` goroutine root. If the drain uses its own independent 10s timer
  the catalog's additive budget is right and P-6 is wrong. This decides a
  `(needs human input)` in the property.
- **Whether the periodic-whole-archive-snapshot substitute for
  `compaction-watermark-is-honest` (P-1) fits the budget.** It depends on how fast
  the archive grows at the topology's raised `COMMITS_PER_SEC`, which I did not
  measure. If the archive reaches hundreds of MB the repeated download cost may
  dominate the run.
- **Whether a 600k-record bootstrap (CW-8) completes inside an Antithesis run.** I
  did not benchmark bootstrap throughput. If it does not, the multi-batch resync
  precondition needs the 20-account variant, which changes the world shape every
  other property assumes.
- **No deadline constants are proposed anywhere for the four liveness properties.**
  Each says "within a bounded deadline" and each open-questions the value. Whether
  an `ANTITHESIS_STOP_FAULTS` quiet window can be long enough to distinguish
  "advancing slowly under residual load" from "wedged" is unresolved, and it is the
  same question for all four. This is a portfolio-level gap in the liveness
  cluster, not a per-property one.
- **Whether the workload can reliably arm DID-keyed application faults before
  bootstrap reaches those DIDs (CW-10).** Depends on Antithesis's container start
  ordering and `setup_complete` semantics, which I took from the topology rather
  than verifying.
- **Whether `testing/dicttrain` can produce a valid alternate dictionary without a
  live `:8080` firehose** (P-12). I read the justfile recipe but not the tool.
- **`AdversarialLedger.Entries()` returns a snapshot under a mutex
  (`adversarial.go:130`), but `ExpectedDropFloors` computes *floors* from it.** In a
  long open-ended Antithesis run with the ledger growing continuously, whether the
  floor comparison stays meaningful (the oracle uses it in a closed run) is not
  something I could determine from the code alone.
- **`prometheus.GaugeFunc` for `tombstone_set_entries` reads `ts.Len()` at scrape
  time.** Whether `tombstone.Set.Len()` takes a lock that could contend with the
  writer under the load `compaction-progress-and-tombstone-bound` needs is
  untraced; if it does, high-frequency scraping is itself a perturbation.
