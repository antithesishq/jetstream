# cold-replay-spans-compaction-rewrite

Reachability / anti-vacuity property. Closes the first of the four states named as
**unproven** in `specs/notes/2026-06-20-oracle-report.md:218` (§8.3):

> "Nothing proves the *interesting states* were reached: a cold-batch read
> happened, a replay spanned a compaction pass, a cutover occurred, a segment
> sealed mid-replay."

## What led to identifying this

Two independent threads converge here.

**Thread 1 — the oracle itself says nothing proves this state is reached.** The
default lifecycle harness (`internal/oracle/harness_test.go:28`) has an
anti-vacuity discipline for *faults* (`assertFaultPlanFired`, and the
`Unfired*` accounting on `SwarmFaultPlan` at `internal/oracle/faults.go:271-302`)
but **no equivalent for semantic states**. A verified scan of the repo found
zero reachability/`Sometimes`-style assertions anywhere
(`grep -rnE "\b(Always|Sometimes|Reachable|Unreachable)\("` → 0 hits). So a
config change that stopped ever producing a cold read, or stopped ever running a
compaction pass while a subscriber was mid-replay, would leave every existing
assertion green.

**Thread 2 — the compaction/serving interleaving is an explicitly documented
non-goal, and the boundary of what *is* guaranteed has never been probed.**
`specs/notes/2026-06-12-compaction-cache-invalidation-design.md` "Non-goals":

> "**No cancellation of already-running subscriber reads.** A subscriber that
> decoded an old block before invalidation may still emit it. Preventing that
> requires reader/compactor coordination across active websocket reads and is
> outside this change. The required contract is that new cold reads **after**
> the compaction refresh hook completes cannot hit stale decoded blocks for the
> compacted segment."

So there is a deliberately narrow contract with a deliberately open window on
one side of it. You cannot evaluate whether that window is acceptable — or
whether the "new reads after the hook" half actually holds — until you can
demonstrate the interleaving happens at all. Right now nothing does.

The same design note's own "Oracle tests" section asks for exactly this scenario
("Start a cold replay before compaction to warm the subscribe decoded block
cache … Run steady-state compaction … Start a new cold replay"), and the
06-20 report's tier map (§6) lists the live-tail `/subscribe` tier (#25) as
absent/partial. Issue #57 was closed as *"I believe this to be a hallucination
caused by insufficiently rigorous oracle tests, need #35"* — a `/subscribe`
replay serving superseded rows below the watermark. The genuinely durable
instance of that same class was later found as #156. That pair is the reason
this reachability marker matters: the class is real, one instance was dismissed
for want of a rigorous test, and the socket-replay surface still has the
thinnest coverage.

## Why it is checkable with zero SUT changes

Every observable already exists on the running server. This is the central
harness-reuse finding for this property: no new instrumentation, no new
endpoint, no shared volume.

| Observable | Source | Notes |
|---|---|---|
| a cold (disk) read happened | `jetstream_subscribe_cold_reads_total` — `internal/subscribe/metrics.go:131-134` | Help text: "Number of ReadFrom calls that fell through to the cold (disk) reader." |
| a hot read happened (contrast) | `jetstream_subscribe_hot_reads_total` | lets the workload prove it really went cold, not hot |
| subscribers currently attached | `jetstream_subscribe_subscribers` | gauge |
| a compaction pass rewrote a sealed segment | `jetstream_compaction_segments_rewritten_total` — `internal/ingest/orchestrator/metrics.go:174-178` | counter; `segments_skipped_clean_total` is the no-op sibling |
| compaction pass boundaries and result | `jetstream_compaction_passes_total{result}` | `internal/ingest/orchestrator/metrics.go:128-132` |
| the current watermark | `jetstream_compaction_watermark_seq` gauge | this is the `watermark` argument `oracle.CheckCompacted` needs |
| which segment index holds which seq band | `network.bsky.jetstream.listSegments` → `{index, minSeq, maxSeq, checksum, eventCount, sizeBytes}` | `internal/xrpcapi/listsegments.go:46-63`; public, JSON |
| *which* index was rewritten | change in `checksum` for a given `index` across two `listSegments` polls | `checksumHex` is shared with getSegment's ETag — `internal/xrpcapi/checksum.go` |

The last row is the load-bearing trick: compaction rewrites a sealed segment
**in place at the same index** (tmp-write + rename over the same path), so a
changed `checksum` at an unchanged `index` is an unambiguous, externally
visible "this segment was just rewritten" event. Combined with the segment's
`minSeq`/`maxSeq` band and the subscriber's own cursor position, the workload
can decide whether the rewrite landed *inside* the band the replay was reading.

Two configuration levers make the state actually reachable rather than
astronomically rare — both already env-exposed on `cmd/jetstream serve`:

- `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` — the oracle harness uses exactly this
  (`internal/oracle/harness_test.go:275` `CompactionTombstoneCap: 1`) to force
  an early pass off a single tombstone. Metric: `jetstream_compaction_passes_early_total`.
- `JETSTREAM_COMPACTION_INTERVAL` — the harness pins it to `time.Hour`
  (`harness_test.go:274`) precisely *because* it drives passes explicitly via
  the cap. A container harness should instead set it low (seconds).
- `JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES` small — shrinks the hot
  readable-log window so a replaying subscriber falls to the cold reader
  quickly. This is the knob that makes "cold" reachable at all.

## Q17 (2026-08-02): the profile decision, and a gap in it this property falls through

Q17 chose two config profiles and established the mechanism that governs them:
**reachability of the lookback floor is a joint function of `--cursor-lookback`
and `--compaction-interval`**, because `Manifest.LookbackFloor`
(`internal/manifest/manifest.go:648-668`) resolves at **sealed-segment
granularity** — a `sort.Search` over `MaxWitnessedAt >= now - lookback` returning
that segment's `MinSeq` — so the floor only advances **when segments seal**, and
in this harness segments seal only via the compaction force-rotate
(`internal/ingest/orchestrator/compact_deletes.go:55-60`, "force-rotated at the
top of every steady pass"), never by size. Tuning lookback alone does nothing.

- **Profile A — shipped defaults.** `JETSTREAM_CURSOR_LOOKBACK=36h`. Floor never
  advances during a run.
- **Profile B — floor-active.** `JETSTREAM_CURSOR_LOOKBACK=45s` (30–60 s) with
  `JETSTREAM_COMPACTION_INTERVAL≈20s`. Do not go below ~30 s or honest reconnects
  start tripping the floor.

**What that means for this property, verified against the three shipped
defaults:**

| Flag | Shipped default | Cite |
|---|---|---|
| `--cursor-lookback` | **36h** | `cmd/jetstream/main.go:289-294` |
| `--compaction-interval` | **4h** | `cmd/jetstream/main.go:363-368` |
| `--compaction-tombstone-cap` | **32,000,000** | `cmd/jetstream/main.go:369-374` |

**Correction to a plausible-but-wrong reading of Profile A.** "Shipped defaults"
implies a 4h compaction interval, from which it looks as though no pass fires in a
run and the property is dead in Profile A. That is **not** what the code does,
because the cap trigger is *not* subordinate to the interval timer.
`runSteadyCompactor` (`compact_deletes.go:480-521`) selects on **both** a
`time.Timer(CompactionInterval)` **and** `o.compactionTrigger`; the trigger arm
runs a pass immediately and then *resets* the interval timer, bounded only by

```go
const minCompactionTriggerSpacing = 30 * time.Second   // compact_deletes.go:43
```

So with this property's already-listed lever
`JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`, **the effective cadence is one pass per
~30 s regardless of `--compaction-interval`** — the interval becomes a ceiling on
idle passes, not a floor on triggered ones. The shipped cap of 32,000,000 is what
makes the trigger unreachable in production, and this property was already
overriding it.

Restated per profile:

- **Profile A (36h lookback) + tombstone cap 1: the property runs at full
  strength.** Passes every ~30 s from the cap trigger, and the replay band is
  unbounded because the floor never advances. This is the profile the property
  wants, and it needs **one** deviation from shipped defaults — the cap — not two.
  (Optionally also lower `--compaction-interval`, but per the above it changes
  nothing while the cap is triggering.)
- **Profile B (45 s lookback, ~20 s interval): reachable but narrowed.** With a
  45 s lookback a subscriber's `?cursor=N` is clamped (v1) or rejected (v2) unless
  N lies within the last ~45 s of sealed data, so the replay band is roughly the
  newest two or three segments. The property then fires only when compaction
  rewrites *within that band* — recent churn (a record created and then
  deleted/updated inside the window). A rewrite of an older segment, the common
  case for a bootstrap-era record deleted later, lies outside the band and cannot
  overlap a replay at all.

**Consequence to carry, and the one thing worth flagging upward:** Q17's Profile A
is described only as "shipped defaults", and the tombstone cap is not mentioned in
either profile. As written, Profile A does **not** include
`JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`, and without it Profile A has no compaction
at all — which silently kills this property, the compaction half of
`compaction-watermark-is-honest`, and `compaction-progress-and-tombstone-bound`.
**Recommend adding `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` to *both* profiles
explicitly**, so the only variable distinguishing A from B is the floor — which is
what Q17 actually cares about. Recorded as an open question below rather than
assumed, since it amends a decision this file does not own.

## Where this runs after Q6, and the import conjunct

**Container: the thin client driver.** Q6 merged the simulator and the oracle
workload into one privileged container and kept a third, unprivileged
client-driver container for serve-path work. This property is pure serve-path — a
subscriber plus `listSegments` polling plus `/metrics` — and needs **no world
access at all**, so it belongs in the thin client. Two things follow:

- **The subscriber is freely faultable**, which is exactly what this property
  wants: throttling and partitioning the client↔jetstream link is how the replay
  window gets stretched from microseconds to seconds. Under the pre-merge topology
  that link was shared with the upstream feed; it no longer is.
- **`/metrics` polling from the thin client is on a different container pair than
  the upstream link**, so an upstream fault does not blind the observer. Worth
  stating because several of this property's conjuncts
  (`compaction_segments_rewritten_total`, `cold_reads_total`) are sampled from
  `/metrics` on jetstream's **debug** listener, so `JETSTREAM_DEBUG_ADDR=:6060`
  remains a hard prerequisite and the thin client must be able to reach it.

**The `rewrittenDelta > 0` conjunct needs an import alternative.**
`import-patch-is-a-generation-change-source` verified that
`jetstream_compaction_segments_rewritten_total` has exactly one increment site
(`compact_deletes.go:422`) and that a `segment.Patch` from a timestamp import
**does not touch it** — the import folds into a disjoint `Subsystem: "import"`
family. So during an import-driven generation change this property's workload sees
a changed checksum at an unchanged index while `rewrittenDelta == 0`: the
reachability signal does not merely miss the state, it **mis-reports** it. Fix, as
that file recommends: make the conjunct
`(rewrittenDelta > 0 || importSegmentsPatchedDelta > 0)`. Q4 put the import in
scope, so this is now a live condition rather than a hypothetical.

## What goes wrong if the state is never reached

Nothing fails. That is the whole point, and it is the failure mode the 06-20
report is warning about: the run is green, the dashboards are green, and the
compaction-vs-serving interleaving — the mechanism behind #156 (superseded rows
durably served as live records) and the dismissed #57 — was never exercised.
Will Wilson's warning quoted in §8.4 of that report is the same concern:
*"terrifyingly easy to build a DST system that appears to test a lot but
explores little."*

## Antithesis-specific value

This state is hard to hit deliberately and easy to hit accidentally *if* the
scheduler cooperates. That inverts under Antithesis: node throttling on the
jetstream container stretches a cold `WalkActiveFS`/block-decode enormously
(issue #300 measured `~1.5 s per batch` for 10 cold subscribers against a
~200 MB active file), and network faults between the workload and jetstream
stall the websocket writer mid-batch. Both widen the replay window from
microseconds to seconds, which is what turns a ~never interleaving into a
routine one. That is exactly the class of state the platform is good at
manufacturing and a `go test` harness is bad at.

**Q5 confirmed #300 is not being fixed soon**, so the ~1.5 s/batch cold-read
degeneracy stays live for the whole campaign and this property's primary widening
lever is guaranteed available rather than at risk of being patched out
mid-campaign. Q1 confirmed the faults it needs — CPU throttle, node hang,
congestion, partitions — are all in the **default** fault set, so this property
requires no DIY fault work at all. Worth carrying the flip side Q5 records: three
other properties depend on the same live #300 mechanism, so a single fix would
reshape all of them at once, and this one along with them.

### Investigation Log

#### Q17: which knob actually governs compaction cadence in the harness, and do the two profiles supply it?

- Examined: `cmd/jetstream/main.go:289-294` (`--cursor-lookback`, default 36h),
  `:363-368` (`--compaction-interval`, default **4h**), `:369-374`
  (`--compaction-tombstone-cap`, default **32,000,000**);
  `internal/ingest/orchestrator/compact_deletes.go:37-43`
  (`minCompactionTriggerSpacing = 30 * time.Second`), `:55-65`
  (`runDeleteCompaction`'s force-rotate comment and the `CompactionInterval == 0`
  early return), `:480-521` (`runSteadyCompactor`'s two-arm select and the
  trigger arm's `timer.Reset`); `internal/ingest/orchestrator/steady.go:44-75`
  (cap + `CompactionTrigger` wired into `live.Open`);
  `internal/manifest/manifest.go:645-668` (`LookbackFloor`).
- Found: the interval timer is **not** the only pass driver. The cap trigger runs
  a pass immediately and resets the timer, bounded only by a hard-coded 30 s
  spacing — so with `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` the effective cadence is
  ~30 s **whatever `--compaction-interval` is set to**. Confirmed Q17's underlying
  mechanism independently: `LookbackFloor` searches sealed segments by
  `MaxWitnessedAt`, so the floor moves only on seals, and seals come only from the
  force-rotate at the top of each steady pass.
- Not found: the tombstone cap named anywhere in Q17's profile definitions. Also
  not found: any size-driven seal path reachable in this harness (256 MiB, no
  flag — Q21 reached the same conclusion from the download side).
- Conclusion: this property is reachable at **full strength in Profile A** and in
  a **narrowed form in Profile B**, but only if the cap is lowered — and Q17's
  "shipped defaults" phrasing for Profile A leaves it at 32 M. Reported upward as
  a profile-definition gap affecting three compaction properties, with the
  one-line fix (name the cap in both profiles).

#### Q6/Q2: where does this property run, and is the exact in-SUT signal available?

- Examined: `internal/subscribe/blockcache.go:15,35,71,82,90,151`;
  `open-questions.md` Q2 (the `internal/dst` wrapper) and Q6 (the three-container
  split).
- Found: `generationBySegment` is implemented as the design note specified —
  stamped into the cache key at insert (`:82`), bumped on invalidation (`:90`),
  compared on lookup (`:151`) — and is **not exported as a metric**. The exact
  "generation bumped while a cold read was in flight" signal is therefore a
  few lines at `:90`, which Q2's build-tagged wrapper makes free in the shipped
  binary. This property needs no world access, so Q6 places it in the thin client
  driver, whose link to jetstream is a distinct container pair from the upstream
  link — meaning `/metrics` sampling survives an upstream fault.
- Not found: any exported per-segment generation, and no metric on the
  invalidation path at all.
- Conclusion: both open questions on observability resolve toward "start
  workload-only, escalate to a `dst`-guarded bump counter at
  `blockcache.go:90` if poll resolution is too coarse" — no longer a last-resort
  SUT change, and keyed off the mechanism the design note names rather than a
  bespoke counter.

## Open questions and what changes on the answer

- **Is "the rewrite landed inside the band the replay was reading" observable
  precisely enough from outside, or does it need an SUT-side counter?** Still the
  design choice, but **the SUT-side option is now cheap and sanctioned**: Q2
  approved the Antithesis SDK behind a paradedb-style `internal/dst` wrapper that
  compiles out under the default build tag, so a `dst.Reachable`/counter in the
  compaction invalidation hook costs nothing in the shipped binary. The polling
  limitation is unchanged — a rewrite and a batch delivery inside one poll window
  are indistinguishable from "adjacent but not overlapping" — so the recommendation
  is now to **start workload-only and escalate to the in-SUT signal if the
  `Sometimes` proves unconvincing**, rather than treating the SUT change as a last
  resort.
- ~~**Does the block-cache `generation` counter give a cheaper exact signal?**~~
  **ANSWERED — it exists as implemented.** Verified in
  `internal/subscribe/blockcache.go`: `generationBySegment map[uint64]uint64`
  (`:35`, initialised `:71`), stamped into each cache key on insert (`:82`),
  incremented by the invalidation path (`:90`), and compared on lookup (`:151`) so
  a stale-generation entry is rejected. It is **not** exported as a metric today.
  The exact signal this property wants — "a generation bumped for segment `idx`
  while a cold read of `idx` was in flight" — is a comparison between `:90` and an
  in-flight read, i.e. a few lines at `:90` behind `dst`, which is the same change
  as the previous bullet. Prefer this over a bespoke counter: it keys off the
  mechanism the design note actually specifies.
- **New (Q17): do the two config profiles both carry
  `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`?** As written they do not — Profile A is
  "shipped defaults", and the shipped cap is 32,000,000 with a 4h interval, which
  means **no compaction at all** and silently kills this property plus the
  compaction arms of `compaction-watermark-is-honest` and
  `compaction-progress-and-tombstone-bound`. The cap, not the interval, is the
  binding knob (`minCompactionTriggerSpacing = 30s` bounds triggered passes, and
  the trigger arm resets the interval timer). Recommend naming the cap explicitly
  in both profiles. `(needs human input)` — it amends Q17.
- **New (Q17): is the narrowed Profile B form worth running at all?** With a 45 s
  lookback the replay band is the newest two or three segments, so the property
  only catches rewrites driven by *recent churn*. It is not vacuous, but it tests a
  materially different population than Profile A does. If run budget is tight, run
  this property in Profile A only and say so, rather than counting the Profile B
  execution as equivalent coverage.
- **Should the companion safety assertion be in this property or its own?**
  The narrow contract the design note *does* claim ("new cold reads started
  after the refresh hook completes cannot hit stale decoded blocks") is an
  `Always` and deserves its own catalog entry; keeping it separate avoids
  reusing one assertion message for two different claims. Left out of this
  property deliberately.

## Files

- `internal/subscribe/metrics.go:131-134` — `cold_reads_total`
- `internal/subscribe/blockcache.go` — the decoded-block LRU and its
  generation/checksum keying
- `internal/subscribe/tail.go:16-93` — the hot/cold boundary (`coldReader` func
  type, injected)
- `internal/subscribe/doc.go:23-37` — the hot/cold design summary
- `internal/ingest/orchestrator/metrics.go:128-205` — every compaction metric
- `internal/xrpcapi/listsegments.go` — the public per-segment manifest view
- `specs/notes/2026-06-12-compaction-cache-invalidation-design.md` — the
  contract and its explicit non-goals
- `specs/notes/2026-06-20-oracle-report.md:218` — the gap this closes

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
