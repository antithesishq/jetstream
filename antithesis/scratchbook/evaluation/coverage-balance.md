---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Evaluation lens used the tracker to locate bug-history clusters that no cataloged property covers, and to check the coverage claims for quiet subsystems.
---

# Evaluation — Coverage Balance

Lens 2. The question is not "is each property good?" but "is this the right
set?" Method: walk `sut-analysis.md` section by section, and for every area it
flags as high-risk or failure-prone, check the catalog for a corresponding
property. Then check portfolio-level balance: assertion types, deployment
surfaces, over-investment, and the four gap patterns
`property-evaluation.md` §2 names specifically.

Verdict up front: the catalog is well-shaped for the areas it covers and its
priority ordering tracks the SUT analysis's evidence ranking closely. Two whole
subsystems and one whole bug-history family have zero properties, and the
assertion-type mix — which looks healthy on paper — degrades to two types under
the day-1 deployment plan.

---

## 1. Walk of `sut-analysis.md` §Failure-prone areas

The SUT analysis ranks eight failure-prone areas "by evidence strength, not by
intuition." Mapping each to the catalog:

| # | Failure-prone area | Properties | Verdict |
|---|---|---|---|
| 1 | Shared-writer / hot-tail visibility seam (#244) | `shared-writer-multi-producer-seq-integrity`, `subscriber-seq-content-stable-across-restart`, `v2-replay-covers-retained-events` | **Well covered.** 3 properties, ~13 planned assertions, all P0. |
| 2 | Compaction as terminal amplifier (#156, 4 of 8 worst data-loss bugs) | `compaction-watermark-is-honest`, `compaction-progress-and-tombstone-bound`, `cold-replay-spans-compaction-rewrite`, `segment-generation-changes-under-active-download` | **Well covered**, both directions (over-retain and over-drop). |
| 3 | **The `#account`/`#identity` rev asymmetry (#231, #254, #234, #262)** | **none** | **Gap — see §2.1.** Four validated defects, one named structural cause, zero properties. |
| 4 | Cold-read and rotation seams on the serve path (#190, #300) | `v2-replay-covers-retained-events`, `cold-read-bounded-work-per-batch`, `cold-replay-spans-compaction-rewrite`, `shed-subscriber-resumes-without-loss` | **Well covered.** Also correctly notes the mutation skew it is complementing (1 mutant in `internal/subscribe`). |
| 5 | Liveness pathologies that accrete (#289, #299) | `ingest-keeps-pace-with-firehose`, `ingest-watermark-bounded-progress`, `bounded-shutdown-with-wedged-subsystem` | **Well covered**, and correctly `ANTITHESIS_STOP_FAULTS`-shaped rather than `eventually_`. |
| 6 | Unbounded tombstone memory when compaction fails | `compaction-progress-and-tombstone-bound` | Covered; single property, appropriate. |
| 7 | Silent acceptance of the invariant-violating direction at `ingest.Open` | `durable-metadata-never-ahead-of-segment-data` | Covered; correctly identified as the highest-value single instrumentation point. |
| 8 | Stringly-typed fatal/transient classifier (`isLocalRetryError`) | `upstream-fault-never-exits-the-daemon` | Covered. |

Seven of eight areas map cleanly. Area 3 is the hole, and it is the one the SUT
analysis describes in the strongest structural terms ("four manifestations of
that one asymmetry, each patched with a bespoke seq ratchet — and the repo's own
#111→#112→#115→#173 chain is evidence that per-use-site sentinel fixes do not
converge").

### Walk of §Unproven assumptions

| Assumption | Property | Verdict |
|---|---|---|
| `witnessed_at` monotonicity stated and enforced nowhere | `witnessed-at-monotonic-under-concurrent-ingest` | Covered — but its wire-side observation premise is config-dependent; see §3.1. |
| Lookback floor is wall-clock-derived and assumed monotone | `cutover-seam-monotonic-and-gapless`, `cursor-policy-v1-clamps-v2-rejects` | Covered. |
| "Sealed segments are immutable" is true of bytes, false of identity | `ranged-download-never-splices-generations`, `advertised-segment-always-servable`, `segment-generation-changes-under-active-download` | Covered **for compaction only**. A second, independent identity-changing agent (`segment.Patch`) is uncovered; see §2.2. |
| Async backfill flush pipeline is the production default and end-to-end untested | `async-backfill-flush-pipeline-crash-safety` | Covered. |
| Nothing has ever run the production configuration | Addressed in `deployment-topology.md` §Configuration | Covered as a topology concern, correctly. |
| Harness flakiness fixes keep adding synchronisation production lacks | `cutover-completes-under-upstream-disruption` | Covered, and explicitly "do not port `BarrierBeforeCutover`". |

### Walk of §Bug-history framing — the four named quiet zones

The SUT analysis names four zones where "the absence of issues carries almost no
reliability signal":

| Quiet zone | LOC | Existing mutants | Catalog properties | Verdict |
|---|---|---|---|---|
| `internal/store` | 628 | — | 0 direct (2 adjacent) | **Defensibly zero** — see §4.3. |
| `internal/xrpcapi` | 1,117 | 0 | 3 | **Skew corrected.** Best example in the catalog of complementing rather than duplicating. |
| `api/` | 4,648 | 0 | 0 | **Defensibly zero** — see §4.2. |
| `internal/timestamp` + `internal/importer` | 2,723 | 0 | **0** | **Gap — see §2.2.** The skew is reproduced, not corrected. |

---

## 2. Gaps

Each gap below is written to be handed to a targeted discovery agent as an
attention focus.

### 2.1 Rev-less marker replay protection across a crash boundary (#231 / #254 / #234 residual)

**Affected**: catalog-wide (new property or properties). Adjacent:
`durable-metadata-never-ahead-of-segment-data`,
`subscriber-seq-content-stable-across-restart`.

`#commit` and `#sync` carry a rev, so atmos's verifier gives them rev-replay
protection. `#account` and `#identity` carry no rev, so jetstream had to build
its own per-DID seq ratchets. Three exist today:

- `dropReplayedAccountEvent` (`internal/ingest/live/consumer.go:254`) against
  `LoadAppliedAccountSeq`.
- `dropReplayedIdentityEvent` (`consumer.go:306`) against
  `LoadAppliedIdentitySeq`.
- Both ratchets are staged in `syncstate.PebbleStateStore.promotedAccount` /
  `promotedIdent` from the writer's `OnAppend` hook and flushed in the
  `StageFlush` durable batch (`internal/ingest/syncstate/store.go:253-336`).

The ordering comment at `store.go:313-319` makes an explicit durability claim:

> "That ordering guarantees the ratchet is staged before ANY cursor batch that
> could cover the row commits ... so a durable identity row always has a durable
> ratchet, and the flush batch commits after the segment fsync, so a durable
> ratchet value always has its row durable too."

The first half of that claim is false in exactly one window, and both #231 and
#234 say so verbatim in their own Notes / DoD residual:

- #231: "a crash that flushes verifier chain state but not the promoted hosting
  seq, followed by a relay regression, can still reproduce the reorder across
  restart. Root fix is ordered/coupled durability in atmos — **out of scope**."
- #234: "crash window where segment rows flushed but ratchet not, followed by
  relay regression across restart → duplicate possible; restart tier is
  at-least-once so this is **accepted**."

The window is the same fsync→pebble-commit gap that
`durable-metadata-never-ahead-of-segment-data` probes, entered once per 4096
events. But that property asserts metadata is never *ahead* of segment data.
This failure is metadata *behind* segment data — normally benign under
at-least-once, and **corrupting specifically for the rev-less kinds**, because
there is no rev for anything downstream to dedup on. #231's shape is not bloat:
a replayed account-delete archived at a jetstream seq *above* a recreate makes
the fold and the tombstone set treat the account as deleted after the recreate,
and compaction then erases the recreated record permanently. #231's own body
calls it "data corruption from valid-per-spec upstream behavior (a relay
restored from backup)."

Why the catalog missed it: the four defects are filed against three different
packages (`ingest`, `live`, `oracle`), the fixed direction is covered by
existing oracle tiers, and the residual lives in an issue's Notes block rather
than in any code comment or spec — so no single discovery focus owned it.

Two independent signals that this belongs in the catalog:

1. `deployment-topology.md` §Fault seams keeps `SetSubscribeReposReplaySchedule`
   and `SetSubscribeReposInjectSchedule` with the justification "**Directly
   load-bearing for the #231/#254/#234 replay-protection family**." The topology
   preserves a fault seam for a property family the catalog does not contain.
2. `internal/oracle/eventlog.go:231 CompareEventLogMultiset` is the exact-multiset
   zero-bloat contract #205 established and #231/#234 violated. It reuses
   verbatim per the topology's checker table.

**Discovery focus to hand off:** the durable archive contains at most one row per
`(DID, upstream #account seq)` and at most one per `(DID, upstream #identity seq)`
across crash-kill plus relay seq regression; and no `#account` row is ever
archived at a jetstream seq above a row for the same DID carrying a strictly
later hosting state. Requires crash-kill in the segment-fsync→pebble-commit
window plus a relay replay/regression after restart (`/_oracle/faults`
`SetSubscribeReposReplaySchedule`, or Antithesis network faults forcing an atmos
reconnect at a watermark behind the archived tip). Anti-vacuity is free:
`jetstream_livestream_replayed_identity_events_dropped_total` and its account
analogue already exist (`consumer.go:315`, `metrics`), so
`Sometimes(a replay was dropped by the guard)` proves the guard ran, and the
`Always` catches the case where the guard could not run because its ratchet was
rolled back.

### 2.2 The timestamp-import subsystem and `segment.Patch` — a second sealed-segment mutator

**Affected**: catalog-wide (new properties). Premise impact on
`ranged-download-never-splices-generations`,
`advertised-segment-always-servable`,
`segment-generation-changes-under-active-download`,
`cold-replay-spans-compaction-rewrite`,
`witnessed-at-monotonic-under-concurrent-ingest`.

Zero properties, zero existing mutants, 2,723 LOC across
`internal/timestamp` + `internal/importer`, plus `segment/patch.go` (the
mutate-mode sibling of `Rewrite`). The SUT analysis flags it as a quiet zone and
quotes one of its two issues indicting itself: "Oracle coverage for
import-then-rewrite (currently absent — why this went unnoticed)". Every gap
pattern §2 of the reference names applies at once — operator-triggered lifecycle
transition, optional/config-gated feature, cross-cutting across five subsystems,
and a bug-history area with no discovery owner.

What the path actually does (`internal/ingest/orchestrator/import_pass.go:156-500`):

1. Ingests an operator CSV into a durable timestamp rule map and **activates an
   append-time stamper** (`internal/timestamp/rules.go:177` sets
   `ev.IndexedAt` on every subsequent live append) — a permanent behavioural
   change to the ingest hot path.
2. `liveWriter.ForceRotate(ctx)` — the fifth concurrent caller on the shared
   writer named in the SUT analysis's concurrency model.
3. Buckets CSV row offsets per candidate segment using the segment and per-block
   DID blooms.
4. Phase C, under `withRewriteLock` (mutually exclusive with delete-compaction),
   with `CompactionRewriteWorkers` goroutines calling `segment.Patch` — which
   **rewrites a sealed segment in place** (tmp → fsync → rename → dir fsync),
   producing a new `Header.Checksum`, then fires
   `cfg.OnSegmentCompacted(idx, path)` to refresh the manifest.

Four distinct properties are available, none in the catalog:

**(a) Patch is a second, independent generation-changing agent.** Every
generation-related property in the catalog names compaction as the only cause.
`ranged-download-never-splices-generations` is stated as "cannot fail without a
compaction rename landing between two part requests";
`segment-generation-changes-under-active-download` is "requires a compaction
rename to land between two part requests"; `cold-replay-spans-compaction-rewrite`
asserts `rewrittenDelta > 0` from `jetstream_compaction_segments_rewritten_total`,
which a `Patch` does not increment. Import therefore changes an advertised
segment's ETag, invalidates the block cache, and races in-flight ranged
downloads and cold reads on a code path that shares only *some* of compaction's
ordering argument (`Patch` copies the footer tail verbatim and rebuilds only the
block index/offsets/checksum — a different failure surface from `Rewrite`).

**(b) Import checkpoint honesty across crash and resume.** `internal/importer`
persists `import/job/<id>/` progress with per-segment done markers and a
`Bucketed` flag so a restart auto-resumes (`importer.go` header comment;
`import_resume` is one of the named `goroutineRoot`s in
`bounded-shutdown-with-wedged-subsystem`). The ordering is documented at
`import_pass.go:352-364`: checkpoint fires *after* the patch is durable, and the
in-memory manifest refresh fires *after* the checkpoint. The property: a
durable per-segment done marker always describes a segment whose bytes on disk
are at the import's target value; a resumed job never skips an unpatched
segment; and the process never serves the old checksum/size for a file already
replaced on disk. There is a documented accepted limitation to test against
(`import_pass.go:204-210`): a graceful shutdown that closes the steady writer
before the import context cancellation is observed returns `ingest.ErrClosed`,
which `IsCancellationOnly` does not treat as a pause, so the job is marked
**terminally failed** instead of resuming next boot. That is a shutdown-race
outcome that depends on which of two events wins — exactly what node-termination
(graceful) explores.

**(c) Patch's own contract guard.** `Patch` snapshots every row's immutable
fields *before* running any callback and verifies *after* all callbacks
(`segment/patch.go:170-195`), specifically to close a cross-row window where a
callback retaining a `Payload` slice could mutate an earlier row after it passed
its guard. It also rejects a source whose `DIDBloomOffset != FooterOffset +
blockIndexLen` rather than reinterpret padding as bloom bytes under a freshly
valid checksum. These are `Unreachable`-shaped guards with messages already
written, in the same family as the nine tripwires `existing-assertions.md`
inventories — and none of the nine listed tripwires is from `patch.go`.

**(d) Concurrency with compaction and with egress.** `RunImport` is documented as
"safe to call from a request-handler goroutine concurrently with steady-state
compaction; the rewrite lock serializes the two passes." Antithesis can drive an
import via the XRPC endpoint while compaction is on a 5s cadence and a workload
is mid-ranged-download — the exact interleaving the rewrite lock claims to make
safe, with the lock's correctness argument stated only in a comment.

**Reachability blocker to flag:** the import surface is gated on
`JETSTREAM_TIMESTAMP_IMPORT_TOKEN` and `JETSTREAM_TIMESTAMP_IMPORT_DIR`
(`cmd/jetstream/main.go:382-392`), and `withBearer` rejects **every** request
with 401 when the token is empty (`internal/xrpcapi/auth.go:27-46`). Neither var
appears anywhere in `deployment-topology.md` §Configuration. So the whole
subsystem is unreachable in the planned topology, and making it reachable is
three cheap changes: set both vars, bake a small CSV into the `dstworkload`
image (or a shared import dir), and `POST` the import endpoint from an
`anytime_` command. `RunImport` additionally returns `ErrImportNotSteadyState`
unless the steady writer is published, so the workload must gate on phase.

### 2.3 No absolute end-to-end correctness property

**Affected**: catalog-wide.

All 25 properties are **relative**: differential (reference subscriber vs. test
subscriber, replay vs. live, v1 vs. v2), internal-consistency (re-fold the
archive and compare to itself), structural (`CheckStructuralInvariants` over
jetstream's own output), or metric-threshold. The one exception is narrow:
`resync-tombstone-never-outlives-its-replacement-set` compares one repo's fold
above one tombstone against ground truth for one rev.

There is no property of the form "the durable archive contains exactly the
events the network produced." The catalog states this as a deliberate choice
under §Assumptions ("Differential checks ... are acceptable where absolute
ground truth is not reachable ... designed this way deliberately so they need no
`world.World` access"). Two things make that choice worth re-examining at
portfolio level:

1. **Ground truth *is* reachable in the planned topology.** The entire
   `/_oracle` control plane (`deployment-topology.md` §The `/_oracle` control
   plane, ~150 LOC, "every backing function already exported from a non-test
   file") exists to deliver it, and `oracle.Compare`,
   `CompareEventLogCoverage`, `CompareEventLogMultiset`,
   `CompareEventLogsCompacted` reuse verbatim per the checker table. The
   topology's test template names `eventually_converge` — "final
   fold-convergence and event-log coverage against ground truth" — but **no
   catalog property corresponds to it**, so it has no slug, no assertion
   message, no priority, no fault requirement, and no anti-vacuity partner.
2. **A differential check cannot see a defect that affects both sides
   identically.** Every one of the 25 properties can pass on a run where
   jetstream silently drops a stable fraction of the network, as long as it
   drops it consistently for both the reference and the test subscriber. The
   failure class the SUT analysis ranks highest by dollar cost — #53 (permanent
   whole-repo drop) and #168 (record goes missing), both `getRepo` CAR
   truncation on a block boundary yielding a clean `io.EOF` — is precisely of
   that shape, and the topology calls
   `FaultPlan → AddGetRepoCARTruncations` "the highest-value one on this list"
   because packet-level faults cannot synthesise it. The catalog retains that
   fault under `upstream-fault-never-exits-the-daemon`, whose assertion is
   `Always(process alive)` — which a silently-truncated repo satisfies.

The topology also flags a free win the catalog never claims:
`CompareEventLogsCompacted` "has zero non-test call sites today (named as a
blind spot in the oracle's own report). Wiring it into the workload closes the
over-drop gap at no cost."

**Discovery focus to hand off:** an absolute-correctness property, quiet-window
gated (`ANTITHESIS_STOP_FAULTS` or `eventually_`), asserting
`CompareEventLogCoverage` / `CompareEventLogMultiset` of the incrementally-polled
`/_oracle/expected-eventlog` against the archive as read back over public XRPC,
with `ExpectedDropFloors` from `/_oracle/adversarial-ledger` accounting for
by-design drops and `ScrapeDropCounters` for shed rows. Must be paired with a
`Sometimes` proving the adversarial/truncation faults actually fired
(`AddGetRepoCARTruncations` fired-counter), or it degenerates into a check that
the happy path works. The `SwarmFaultPlan.CheckWithinRetryBudget` retirement
noted in the topology means the budget-exceeding regime is now the default, so
the expected-set computation must not assume the durable model is unchanged.

---

## 3. Premise and scope concerns on existing properties

### 3.1 `witnessed-at-monotonic-under-concurrent-ingest` — wire premise is import-dependent, and the cursor axis differs from the wire axis

The property's Invariant reads:

> `Always(time_us non-decreasing as seq increases)` checked purely from a
> `/subscribe-v2` stream (each frame carries both `seq` and `time_us`, and
> `indexed_at` defaults to `witnessed_at`) — no SUT instrumentation required.

`time_us` on the wire is `Event.DisplayTimeUS()`
(`internal/subscribe/encoder.go:81,125,216,231`; `internal/client/decode.go:39`),
which returns `IndexedAt` when non-zero and `WitnessedAt` otherwise
(`segment/event.go:99-104`). The parenthetical premise holds only while no
timestamp import has run. Once one has — either via `segment.Patch` on sealed
rows or via the append-time stamper for new rows — `time_us` becomes an
operator-supplied historical value with no monotonicity relationship to seq at
all, and the workload-side `Always` would fire on correct behaviour. Two
consequences: the property is sound only under a no-import workload (which
today's topology guarantees by accident, since import is unreachable), and it
becomes unsound the moment gap §2.2 is filled. The SUT-side companion assertion
the property already proposes (a `validateSegmentWitnessedAtMonotonicity`
analogue of `manifest.go:750`) is unaffected, because it reads `WitnessedAt`.

Separately, and worth its own property rather than a footnote: the wire exposes
`DisplayTimeUS` but `translateTimeUSToSeq` (`internal/subscribe/cursor.go:249-320`)
resolves a timestamp cursor by binary-searching block `MaxWitnessedAt` and then
comparing `ev.WitnessedAt >= timeUS`. `docs/README.md:331` states the coupling
deliberately ("it stays monotonic with the sequence number (our range scans and
the `?cursor=<timestamp>` lookback rely on that)") — but nothing reconciles the
two axes. After an import, a v1 consumer that resumes from the last `time_us` it
saw is resolving an `indexed_at` value against a `witnessed_at` index: imported
timestamps older than witnessed produce a large backwards jump and a replay
storm; newer produce a silent skip forward past events it never received.
Whether v1 consumers do resume on `time_us` is the claim to validate before this
becomes a property — `docs/README.md:593` only documents the v2 `?cursor=N`
idiom.

### 3.2 `/status` is the only public health surface and its cost is unbounded

**Affected**: catalog-wide (category 7 candidate). Adjacent:
`cold-read-bounded-work-per-batch`, `ingest-keeps-pace-with-firehose`.

`GET /status` is on the **public** listener (`internal/server/server.go:329-334`)
while `/healthz`, `/readyz`, and `/metrics` are on the opt-in debug listener.
`status.Collector` shares one in-flight build via singleflight but its comment
states plainly: "**completed snapshots are not cached**"
(`internal/status/collector.go:47`). Each build runs `InspectAll`, which "walks
the filesystem and calls `segment.Inspect` per file"
(`internal/status/inspect_all.go:1-10`) over every segment in the archive, and —
when a DID is supplied — `repoexport.Verify` MST reconstruction plus
`PendingForDID` (confirmed O(n) under `RLock` at `readlog.go:239` in the
catalog's own open question). Only the "explicit repo actions" are rate-limited
(`internal/web/handler.go:41-89`); the plain page is unauthenticated and
unlimited. #132 recorded `/status` taking >120 s at 6.8 GB / 4.2 GB segments.

This is squarely in category 7's territory (the messy states between fully-up
and fully-down) and squarely in Antithesis's: a workload polling `/status` at a
modest rate under node CPU throttle, asserting that the process stays alive and
that ingest keeps advancing. The catalog polls `/metrics` on the debug port
throughout and never touches `/status`, so nothing in the campaign reaches the
one surface an operator would.

Checked and deflated: I initially framed this as a "/readyz is dishonest during
a wedge" property, echoing #299's "every health surface green." That is not a
defect — `/readyz`'s own comment scopes it explicitly ("It is not an
ingest-health or steady-state signal; operators should use /status and /metrics
for ingestion health"), so asserting readyz-honesty would contradict a
documented non-goal, the same trap `cold-replay-spans-compaction-rewrite`
correctly avoids. The honest residual is the one above: the surface the
documentation redirects operators to is the expensive uncached one.

### 3.3 `?requireHello=true` decouples cursor validation from cursor use

**Affected**: `cursor-policy-v1-clamps-v2-rejects`,
`v2-replay-covers-retained-events`.

An optional protocol feature that changes delivery behaviour in a way the
default-path analysis did not explore. In `internal/subscribe/handler.go`:
`cursorPlan` — including the floor clamp, the v2 `RejectBelowFloor` 400 decision,
and the resolved `StartSeq` — is computed **before the websocket upgrade**
(`:165-200`, "Resolve cursor BEFORE upgrade so a bad cursor returns HTTP 400").
When `requireHello` is set, the handler then blocks on `<-helloCh` for an
unbounded, **client-controlled** interval (`:347-352`) before calling
`runSubscriberLoop(..., startSeq, ...)` at `:361`. The doc comment confirms
there is no buffering across the wait: "the pull loop only starts after the
hello arrives, so the first event a hello-mode client sees is one read from its
start cursor after the hello" (`internal/subscribe/doc.go:102-113`).

So the readable-log floor and the lookback floor can both advance past
`startSeq` during the wait, and the endpoint-specific too-old decision has
already been made and cannot be re-made. Antithesis widens this window for free:
a network fault or congestion on the workload↔jetstream link delays the hello by
seconds. Neither cursor property exercises `requireHello` — `cursor-policy`
tests ten boundary cases at connect time, and `v2-replay` uses a plain connect.

**Discovery focus to hand off:** for a `?cursor=N&requireHello=true` subscriber
whose hello is delayed until after the floor has advanced past N, the delivered
stream must either start at the smallest retained seq ≥ N with no hole, or the
connection must be terminated with a distinguishable signal — never silently
resume at a stale `startSeq` below the current floor. Both endpoints, since the
v1 clamp and the v2 400 were both decided pre-upgrade.

### 3.4 No property for the readiness gate across a crash-induced phase regression

**Affected**: `advertised-segment-always-servable`,
`cutover-seam-monotonic-and-gapless`, `backfill-loss-is-never-silent`.

An operational-lifecycle scenario rather than steady state, which is the third
gap pattern the reference names. All four archive endpoints are gated by one
shared `cfg.Ready` (`internal/xrpcapi/server.go:83-91` — `getSegment`,
`getBlock`, `listSegments`, `planBackfill` all wrapped in `withReady`; only
`getZstdDictionary` is deliberately ungated), and `/subscribe` is gated by
`lifecycle.IsSteadyState` in the handler. A crash during merge re-enters
`PhaseMerging` on restart (`crashpoint.AfterMergeCleanupComplete`'s comment,
cited in `cutover-completes-under-upstream-disruption`), so **the entire public
archive surface returns 503 again mid-run**, for however long recovery takes.

No property asserts the server side of this (no 2xx archive response is ever
served before steady state — a regression here hands clients a radically
incomplete archive they will then cursor past), and no property asserts the
client side (a mid-download 503 storm must be retryable, not fatal).
`backfill-loss-is-never-silent` is satisfied vacuously by a 503 storm, since its
implication's antecedent is "zero yielded errors."

This also resolves two of `advertised-segment-always-servable`'s open questions,
which a synthesizer can apply directly:

- "Must 503 be carved out?" — **Yes.** Both `listSegments` and `getSegment` are
  wrapped in the same `withReady(cfg.Ready, ...)`, so they cannot disagree
  *except* across a restart that lands between the two probes — which is exactly
  the case Antithesis creates. The carve-out is required.
- The related question in `did-markers-bypass-collection-filter` — "does the
  harness ever produce a segment with no block-collection index, so
  `blockHasAnyCollection` fails open (`plan.go:370-373`)?" — is **no**.
  `segment/seal.go:464-501` always writes a collection index, and
  `manifest.go:533-563` always sizes `blockCollections` to `len(blocks)` from the
  reader. The fail-open arm is defensive against an unreachable state, so clause
  (4) cannot pass for the wrong reason.

### 3.5 `--segment-cache-max-age` — a config-gated deletion-compliance window

**Affected**: `ranged-download-never-splices-generations`,
`advertised-segment-always-servable`. Low scope; recorded because it is the
"optional feature that changes behaviour" pattern and it sits in the
zero-defect `internal/xrpcapi`.

`getSegment` and `getBlock` set `Cache-Control: public, max-age=N` from
`SegmentCacheMaxAge` (`getsegment.go:82`, `getblock.go:119`,
`cacheControlHeader` at `getsegment.go:101`) on URLs whose bytes change under
compaction and under import patch. The flag's own usage string states the
consequence: "End-to-end deletion-compliance latency is the compaction watermark
lag plus this value, so keep it well under `--compaction-interval` (or wire a
CDN purge into the post-rewrite hook)." The default is **0**, which requires
revalidation on every request, so the safe-by-default posture holds and this is
not a latent defect. But the topology recommends
`JETSTREAM_COMPACTION_INTERVAL=5s`, which inverts the documented relationship
for any non-zero cache age, and a cache-compliant client is trivially
representable in the workload. If a run profile sets a non-zero value, the
property is: a client honouring the returned `Cache-Control` can never obtain a
row that compaction dropped more than `max-age` ago.

### 3.6 `planBackfill` and `getBlock` have no direct property

**Affected**: `backfill-loss-is-never-silent`. Low scope.

`docs/README.md` §3.3's claimed guarantee "planBackfill has no false negatives"
is mapped in the SUT analysis to `backfill-loss-is-never-silent`, which observes
the **thick client's emitted stream**. That composition can mask a plan defect:
`WholeSegmentThreshold` promotes a sufficiently-broad plan to a whole-segment
download, and the client's own generation-retry and per-entry error-and-continue
paths sit between the plan and the observation. The plan is directly checkable
against `listSegments` plus a reference subscriber with no faults at all
(every block containing an in-scope row for the requested DID/collection window
appears in the plan), and `planBackfill` has a fuzz target but zero mutants.
Worth one property or an explicit scope note on `backfill-loss-is-never-silent`
saying plan-level correctness is out of scope.

---

## 4. Checked and rejected — do not spend gap-fill budget here

Recorded so a synthesizer or a follow-up discovery agent does not re-chase these.
Both were named as leads in the evaluation brief.

### 4.1 Segment format versioning and migration (#217) — rejected

The lead was "`decodeHeader` rejects version ≠ 1, and #217 reportedly says the
migration story is a comment, not a plan." The quote is accurate but does not
support a property. Discriminating detail: #217 is **closed**, labeled
`documentation`, and its own Notes say "**Decision + documentation, not code**";
its DoD is entirely about writing a policy into `docs/README.md` §3.1. In the
code, `currentHeaderVersion uint16 = 1` (`segment/header.go:36`) is "the only
version produced by this package," and there is no writer, reader, or migration
vehicle for any other version anywhere in the repo. So there is no cross-version
state for Antithesis to explore: the `version != currentHeaderVersion` branch
(`header.go:87-90`) is reachable only from a hand-crafted byte array, which is
fixed-input unit-test territory and already covered by `segment/header_test.go`.

The adjacent *intra*-version format-evolution concern — segments predating the
per-block collection index — is also unreachable; see §3.4 for the evidence.
The real "same index, different content" concern is generation change, which is
covered for compaction and gapped for import (§2.2a).

### 4.2 `api/` generated code (#141, #117) — defensibly zero properties

4,648 LOC, zero tests, zero mutants, and the SUT analysis notes "this exact
class has bitten twice via sibling generated deps." Both instances are real
defects, and both are the wrong shape for Antithesis:

- #141: an atmos v0.2.2 bump changed generated JSON for bytes fields to DAG-JSON
  sentinel objects, turning `sync.blocks` from a base64 string into an object.
  Detected by the bump **breaking `internal/subscribe` tests**; DoD includes "the
  default `just test` target passes."
- #117: a gloom bump changed bloom disk serialization. DoD is "failing tests from
  the dependency bump pass via the justfile," with backwards compatibility
  explicitly out of scope.

Both are deterministic, fault-independent, first-frame-visible drifts caught at
build/test time by the existing suite. Fault injection adds nothing, and a
workload that decodes with the repo's own `internal/client` catches a recurrence
incidentally. One residual worth a sentence in the catalog rather than a
property: no property pins the `#sync` extended-payload **JSON shape**, and
`v2-replay-covers-retained-events` clause (d) compares payload hashes between
two subscribers of the same server, so a shape drift would be identical on both
sides and invisible to it.

### 4.3 `internal/store` as a subsystem — defensibly zero direct properties

628 LOC, zero issues, and the SUT analysis's observation that "four of the worst
data-loss bugs are about what gets written to pebble and in what order" is
correct. But `internal/store` is a thin pebble wrapper — `Get`, `Set`, `Delete`,
`Commit`, plus versioned-uint64 encoding and a fault injector — and every
durability-critical write in the repo passes `store.SyncWrites`: `lifecycle`
phase writes (`phase.go:116,138,166`), the live consumer's cursor batch
(`consumer.go:406`), `saveNextSeq` (`writer.go:851`) and the durable batch
(`writer.go:908`), all six `backfill/store.go` commits, both `syncstate`
flushes (`store.go:458,503`), and all four `importer/store.go` writes. I found no
critical key written without sync.

The risk therefore lives entirely at call-site *ordering*, and the catalog owns
three of the four orderings that matter (`durable-metadata-never-ahead-of-segment-data`
for `seq/next` + `relay/cursor`, `compaction-watermark-is-honest` for
`compaction/seq`, `resync-tombstone-never-outlives-its-replacement-set` for
`repo/<did>`). The fourth — the syncstate `#account`/`#identity` ratchets — is
gap §2.1. Filling that gap closes the `internal/store` quiet zone; a separate
store-focused discovery pass would rediscover the same thing.

---

## 5. Over-investment

**`segment/` — pass, and this is worth noting explicitly.** The SUT analysis's
verified negative is unambiguous: "`segment/` is the best-tested package in the
repo (5,280 LOC, 32 test files, 7,349 test LOC) with no correctness defect ever
recorded in the format itself. Least worth Antithesis budget." No catalog
property takes segment format correctness as its subject. `segment/*` appears
only as substrate: `ranged-download-never-splices-generations` reuses
`ReadSealedHeader` as a *checker*, `async-backfill-flush-pipeline-crash-safety`
targets the ingest writer's use of the sealer, and
`shared-writer-multi-producer-seq-integrity` borrows three prepared-block error
messages as `Unreachable` sites. This is the correct posture and it is a
deliberate departure from the existing suite's skew (8 of 43 mutants target
`segment/*`).

**No other over-investment found.** Property counts per subsystem track the
SUT analysis's evidence ranking:

| Subsystem | Properties (primary subject) | Existing mutants | Comment |
|---|---|---|---|
| `internal/ingest` (+ live, backfill, orchestrator, syncstate) | ~12 | 10 + 6 | Highest count for the highest-ranked risk area, and the existing suite is also heaviest here — some duplication, but the crash/timing axis is genuinely new. |
| `internal/subscribe` | ~7 | 1 | Skew corrected. |
| `internal/client` | 2 | 1 | Skew corrected. |
| `internal/xrpcapi` | 3 | 0 | Skew corrected. Best case in the catalog. |
| `internal/jetstreamd` / `lifecycle` | 1 | 0 | Thin but appropriate; #316 is open. |
| `segment/` | 0 | 8 | Correctly declined. |
| `internal/timestamp` + `importer` | **0** | **0** | Skew **reproduced** — gap §2.2. |
| `internal/status`, `web`, `repoexport`, `identity`, `api/`, `diskspace` | 0 | 0 | `status` is §3.2; the rest are defensibly zero (`api/` §4.2; `repoexport` is reachable only through the rate-limited `/status` repo action; `identity` is 143 LOC and the topology documents that identity faults cannot be isolated from relay faults without splitting the simulator). |

The mild concentration in `internal/ingest` overlaps the existing suite's
heaviest area, but the overlap is on *subject*, not on *method*: no existing
tier crashes at an arbitrary instruction on a real filesystem, and no existing
tier runs the async flush pipeline at all. Not over-investment.

---

## 6. Assertion-type balance

Counting every planned assertion in the Invariant fields (a property with four
`Always` clauses counts four; the nine `Unreachable` tripwires in
`shared-writer-multi-producer-seq-integrity` count nine):

| Type | Count | Share |
|---|---|---|
| `Always` | ~43 | 45% |
| `Sometimes` | ~32 | 33% |
| `Unreachable` | 12 | 12% |
| `Reachable` | 6 | 6% |
| `AlwaysOrUnreachable` | 3 | 3% |
| **Total** | **~96** | |

**On paper this is a good mix, and the pathologies the lens warns about do not
apply.** `Sometimes` is not an afterthought: 32 assertions, and the catalog
consistently pairs each `Always` with a mandatory anti-vacuity partner and
reasons explicitly about why (`backfill-loss-is-never-silent`: "without it the
implication is satisfiable by 'errors always happen'";
`did-markers-bypass-collection-filter`: "a run with no markers satisfies all
four trivially"). Liveness is a first-class category with four properties plus a
fifth typed Liveness in category 7. The type choices are argued rather than
asserted, including the non-obvious ones (`Always` over
`AlwaysOrUnreachable` for `v2-replay-covers-retained-events` because "cursor
replay is the primary product path, so 'never executed' is itself a failure";
`Sometimes` over `Reachable` in `cold-replay-spans-compaction-rewrite` because
"the condition — not merely the callsite — carries the information"). Type
balance is not this catalog's weakness.

**The real finding is that the mix collapses under the day-1 plan.** All 12
`Unreachable` assertions are SUT-side by construction — the five `readlog.go`
panics, three `segment` prepared-block errors, the completion batcher's
forced-checkpoint guard, `replay.go:167`, and `readlog.go:113`. Five of the six
`Reachable` are explicitly SUT-side ("no external observer can see the
tombstone/replacement *intent*"; "invisible from outside"; the
`isLocalRetryError` local-error branch). `deployment-topology.md`
§Instrumentation strategy makes day 1 "reuse the production image untouched" and
day 2 the instrumented image — and `existing-assertions.md` records that the SDK
is not on `AGENTS.md`'s 10-entry whitelist and requires `CGO_ENABLED=1` against
a deliberately static Dockerfile, i.e. day 2 may never arrive.

So the **day-1 realised mix is roughly 43 `Always`, 32 `Sometimes`, 0
`Reachable`, 0 `Unreachable`, ~2 `AlwaysOrUnreachable`** — about 18% of planned
assertions unimplementable, and two of the five types absent entirely. Two
consequences worth escalating:

1. **Nothing guides exploration.** `Reachable` and coverage instrumentation are
   the mechanisms by which Antithesis learns which branches are interesting. A
   day-1 run has neither: no `Reachable`, no coverage feedback, and therefore no
   thread pausing either (the topology notes thread pausing requires
   instrumentation and is "the best available tool for the unlocated race in
   #308"). The catalog's exploration story rests entirely on `Sometimes`
   conditions evaluated in the workload container, which can steer only on what
   is visible on the wire or in `/metrics`.
2. **The cheapest high-yield instrumentation yields nothing.**
   `existing-assertions.md` inventories nine internal tripwires with messages
   already written and calls them "the cheapest high-yield instrumentation in
   the codebase." All nine map to `Unreachable`, all nine are day-2 only. Under
   day 1 they remain panics, so the observable is a process crash with a
   `"panic in runtime goroutine"` stderr marker — which the workload can watch
   for, but which cannot distinguish *which* tripwire fired and loses everything
   downstream of it.

The catalog is honest about the day-1/day-2 split at the property level ("about
8 properties would be materially stronger with SUT-side assertions"). What is
missing is the portfolio-level statement: the assertion-type balance the catalog
reports is a day-2 balance, and the day-1 balance is materially worse in exactly
the dimension the lens flags ("a catalog with no `Reachable` assertions may not
be guiding Antithesis toward interesting code paths").

---

## 7. Distribution across the deployment topology

Three containers: `jetstream` (SUT), `simulator` (dependency), `dstworkload`
(client, holds the assertions).

- **All 25 properties target `jetstream`.** Correct for a single-node SUT with
  no consensus, no replication, and no leader election. `deployment-topology.md`
  is right that replica count is 1.
- **`dstworkload` holds every assertion**, and one property
  (`subscriber-seq-content-stable-across-restart`) explicitly depends on
  workload-container state surviving a jetstream kill — which is the load-bearing
  justification for the third container.
- **`simulator` appears in 6 properties**, all as a fault target or a
  ground-truth source: `upstream-fault-never-exits-the-daemon`,
  `ingest-watermark-bounded-progress`, `cutover-completes-under-upstream-disruption`
  (named "the strongest justification for the two-container split"),
  `ingest-keeps-pace-with-firehose` (`/_oracle/firehose-tip`),
  `did-markers-bypass-collection-filter` (`/_oracle/generate`), and
  `resync-tombstone-never-outlives-its-replacement-set` (ground truth for one
  repo). Zero properties assert anything the simulator must itself satisfy —
  correct; it is a dependency, and the topology explicitly rejected running
  checkers inside it.

No inter-container blind spot. The link coverage is also balanced, which is a
non-obvious strength: `backfill-loss-is-never-silent` deliberately faults the
**workload↔jetstream** link, and quotes the in-repo oracle's own admission that
it does not ("`client_observer_test.go:150-156` asserts `downloadErrs == 0`
because the swarm faults target the upstream relay→jetstream path, not the
client→jetstream path").

The one distribution concern is intra-SUT, and it is §3.2: within the
`jetstream` container the catalog observes the public wire and the debug
`/metrics` port, and never the public `/status` page — the only
operator-facing surface reachable without `JETSTREAM_DEBUG_ADDR`, and the one
whose cost is unbounded in archive size.

---

## 8. Passes

- **Seven of eight ranked failure-prone areas** have proportionate coverage; the
  P0/P1/P2 assignment tracks the SUT analysis's evidence ranking, not intuition.
- **`segment/` over-investment avoided** — zero properties take the best-tested
  package as their subject, an explicit departure from the existing mutation
  suite's skew.
- **Mutation-skew complement is real** for `internal/xrpcapi` (0 mutants → 3
  properties), `internal/subscribe` (1 → ~7), `internal/client` (1 → 2).
- **Safety / liveness / reachability are all represented**, with liveness a
  first-class category of four rather than an afterthought, and correctly
  `ANTITHESIS_STOP_FAULTS`-shaped rather than `eventually_` (the reasoning in
  `ingest-watermark-bounded-progress` about the #299 wedge recurring within one
  run is exactly right).
- **Anti-vacuity discipline is consistently applied** — most `Always` assertions
  carry a mandatory `Sometimes` partner with a stated reason, and category 9
  exists specifically to keep other categories non-vacuous.
- **The fault-requirements table** correctly names which properties pass
  vacuously without node termination and clock jitter, which is the right way to
  surface a tenant-configuration dependency.
- **Every critical pebble write uses `SyncWrites`** (verified across `lifecycle`,
  `ingest`, `backfill`, `syncstate`, `importer`), so the `internal/store` quiet
  zone is not hiding a missing-sync defect.

---

## 9. Uncertainties

- **Whether the absolute-correctness property (§2.3) fits the run budget.** It
  needs incremental `/_oracle/expected-eventlog` polling plus a full archive
  read-back per quiet window. `deployment-topology.md` sizes a full-payload
  `Model` at ~20 MB and recommends shrinking the world to ~200 accounts, but
  gives no figure for the read-back cost at Antithesis timeline scale. This may
  be a scheduling constraint rather than a coverage gap; I could not settle it
  from the artifacts.
- **Whether the timestamp-import path is in scope for this campaign at all.** It
  is operator-triggered, bearer-gated, and disabled by default, so a maintainer
  might reasonably scope it out. I am reporting it as a gap because it is the
  largest zero-coverage subsystem, it mutates already-sealed archive bytes, and
  its own issue records the absence of oracle coverage — but the scope call is
  not mine.
- **Whether `#231`'s residual is still live at this commit.** The mechanism is
  clear from the ordering (`store.go:313-319`) and the residual is documented in
  both issues, but I did not construct a repro, and `ingest.Open`'s reconcile
  might repair some cases I did not trace. Per `validating-claims.md` the
  property is justified either way — a residual the maintainers accepted is a
  property whose failure is informative, and a residual they closed without
  noting it is a regression guard. But I cannot state that the window is open
  today.
- **Whether v1 consumers resume on `time_us`** (§3.1). The two-axis mismatch
  between `DisplayTimeUS` on the wire and `WitnessedAt` in
  `translateTimeUSToSeq` is confirmed in code; whether any real consumer is
  exposed to it depends on a v1 client idiom the docs do not state. Needs human
  input before it becomes a property rather than a scope note.
- **Day-2 instrumentation probability.** My §6 finding's severity depends
  entirely on whether the instrumented image happens. If the SDK dependency is
  approved, the type balance is fine and §6 is informational. If it is refused,
  §6 is the catalog's largest structural problem. That is a maintainer decision
  already flagged in three artifacts and I cannot resolve it.
