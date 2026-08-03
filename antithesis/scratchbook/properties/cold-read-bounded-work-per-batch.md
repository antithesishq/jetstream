# cold-read-bounded-work-per-batch

> **Demoted by Q5 (2026-08-02). `Sometimes`-only.** #300 is **not being fixed soon**, so
> the mechanism stays live for the campaign — and the property's `Always` on bounded
> work-per-delivered-event is **not implementable**. Nothing exports active-path
> decompressed bytes or per-batch walk cost, and a workload-side throughput proxy
> conflates network latency, CPU throttling, and the defect itself. **The honest content
> of this property is reachability evidence: the degenerate regime was entered.** That is
> worth having — it demonstrates Antithesis reaches #300's conditions — but it is not a
> bound, and nothing downstream should imply otherwise.
>
> **`consumer-isolation-under-pathological-peer` is now the primary of the pair.** This
> was already the weakest of three siblings on this mechanism per
> `property-relationships.md`; Q5 confirms it as **the one to drop first under budget
> pressure.**

Added during the evaluation pass (coverage-balance lens) to fill a gap flagged
by the serve-path discovery pass as a "candidate 7th property I did not write."
It is the *server-cost* half of the cold-read story; the *client-consequence* half is
**`shed-subscriber-resumes-without-loss`** (renamed 2026-08-02 from
`no-false-adversarial-slow-drop`, and itself re-aimed by Q8 from "honest clients are never
shed" onto the drop-*recovery* contract).

## What led to this property

Issue **#300** (OPEN) with a confirmed, still-unfixed mechanism:

> `walkActiveRegion` (internal/subscribe/replay.go) serves the seq range
> between the last sealed segment and the readable-log floor from the active
> segment's flushed blocks via `segment.WalkActiveFS`, which linearly decodes
> the file from byte 0 on every call — there is no footer/block index to seek
> with on an unsealed file. The cold reader calls it once per bounded batch, so
> a subscriber whose cursor sits in the active flushed region costs
> O(active_bytes) decompression per batch.

Measured in production (cpu2-pop3, 2026-07-10, while ingest was wedged by
#299): a ~200 MB active segment with the floor frozen, 10 cold subscribers at
**~1.5 s per batch (~340 events/s each), burning ~11 cores** in
`segment.walkActiveFrames` / zstd block decode "while delivering almost
nothing."

## Verification of the mechanism (independent of the issue text)

- `segment.WalkActiveFS(fs vfs.FS, path string, fn func([]Event) error) error`
  (`segment/scan.go:116`) takes **no offset or resume parameter**. It opens the
  file and walks from the start. There is no seek-to-cursor path for an
  unsealed file because the block index lives in the footer, which only exists
  after seal.
- `walkActiveRegion` (`internal/subscribe/replay.go:220`) calls it once per
  invocation and is itself called once per bounded batch from `WalkFromCursor`
  (`replay.go:114` and `:147`).
- The in-code comment confirms the design is deliberate and states its
  assumption: *"Active-region entries are per-walk: the active tail is thin
  relative to a deep replay and its events are only immutable per flushed
  block, so sharing machinery isn't worth the bookkeeping."* The assumption is
  "the active tail is thin" — #300 is what happens when it isn't.
- The block cache does **not** cover this path. Its only `getOrDecode` call
  site is `decodeSealedBlock` (`replay.go:295-311`).

So the cost is O(active_bytes) per batch, and the batch default is
`SubscribeReadBatch` = 1024 events (`internal/subscribe/config.go:11`).

## What goes wrong

The bad state is not incorrectness — rows served are correct — it is a
self-amplifying resource sink that the system's own safety net cannot see:

1. Anything that widens the active-flushed-below-floor window (an ingest stall,
   a rotation stall, aggressive readable-log eviction, a small retention
   budget) makes every cold subscriber in that window pay O(active_bytes) per
   1024 events.
2. Cost scales with **subscriber count × active file size**, so it degrades
   super-linearly in exactly the conditions where the server is already sick.
3. #299's first comment records the coupling explicitly: with ingest stalled,
   the readable-log floor freezes, which pushes every *reconnecting* subscriber
   into the #300 grind. So the two production incidents compose.
4. The adversarial-slow detector is blind to it: per #300, *"the
   adversarial-slow detector did not fire (progress is steady, just slow)."*
   And the detector measures only the subscriber's cursor progress
   (`internal/subscribe/slowdetect.go:43-76`), charging server-side slowness to
   the client. **Q8 settles what that means:** the charging is *intentional*
   server protection, not a defect, so the sibling property no longer targets
   the drop — it targets recovery from it. The relevance to *this* property is
   unchanged: the detector provides no back-pressure on the grind, so nothing
   in the system bounds it.

The claimed guarantee this sits against is in `internal/subscribe/doc.go`: no
per-client outbound queue, so *"a slow reader can't blow up server memory."*
That appears to hold for **memory**. The unbounded resource a slow reader
consumes is **CPU**, and no doc claims a bound on it.

## Why Antithesis is the right tool

The precondition is a *widened* window, which is a consequence of other faults
rather than something a unit test sets up:

- **Node CPU throttling** on jetstream slows the sealer and the writer, which
  widens the active region and simultaneously makes each decode more expensive.
- **Network faults on the upstream link** stall ingest, which freezes the
  durable watermark and therefore the readable-log floor — #300's exact
  widening condition, and #299's shape.
- **Many concurrent cold subscribers** at spread cursors defeat both the
  block-cache Entry sharing (#295's fix, a 64 MiB LRU at `replay.go:362`) and
  any locality the active walk might have had.
- The combination — a stalled upstream *and* a fleet of reconnecting
  subscribers — is precisely what production hit and is trivial for Antithesis
  to arrange, since it controls both links independently.

A benchmark can measure the per-batch cost. It cannot produce the widening
condition, the reconnect storm, and the ingest stall at the same time.

## Instrumentation

Cross-referenced against `existing-assertions.md`: **no Antithesis SDK
assertions exist in the codebase**, so all of the below is missing.

- The honest assertion shape would be **not** "cold reads are fast" but bounded
  *work per delivered event*: `Always` that
  `(bytes decompressed on the active path) / (events delivered from it)` stays
  under a bound, or equivalently that a replay of N batches across a fixed
  active region does not scale with N × active_bytes.
- **That `Always` is not implementable, and Q5 makes that permanent for this
  campaign.** Nothing currently exports active-path decompressed bytes or
  per-batch walk cost. Existing observables get close but not there:
  `jetstream_subscribe_cold_reads_total` (`internal/subscribe/metrics.go:131`)
  counts cold reads without cost, and `/metrics` only exists if
  `JETSTREAM_DEBUG_ADDR` is set. A workload-side proxy — delivered events/sec
  per cold subscriber, correlated with active segment size from
  `listSegments` — is derivable today but conflates network latency, CPU
  throttling, and the actual defect.
- **Important correction to the earlier "deferred to day 2" framing (Q2).** The
  SDK is now approved behind an `internal/dst` build-tag wrapper, so **the SDK
  is no longer what blocks this.** What blocks it is the **counter that does not
  exist** — a `dst.Always` has nothing to assert over until someone instruments
  `walkActiveRegion`'s decompressed-byte cost. Q5 says #300 is not being fixed,
  and the fix is what would have brought that counter, so nobody is going to add
  it. The blocker is instrumentation work, not dependency policy; do not carry
  this as an SDK-gated item.
- **What ships: the `Sometimes` alone.** `Sometimes("the degenerate regime was
  entered — N subscribers in the active-flushed region with the readable-log
  floor frozen")`, workload-side, implementable today, needing no SUT change.
  Its value is exactly and only that it proves Antithesis reaches #300's
  conditions.
- A `Reachable` on the resume/caching path **if** #300 is fixed mid-campaign
  would confirm the fix is on the path the workload exercises. See the coupling
  warning below.

## Coupling warning: three properties, one live mechanism (Q5)

With #300 unfixed, **three** properties depend on the *same* live mechanism:

| Property | Depends on #300 for |
|---|---|
| `cold-read-bounded-work-per-batch` (this) | its entire content — the `Sometimes` *is* #300's regime |
| `shed-subscriber-resumes-without-loss` | reaching the shed at all: #300's ~340 ev/s sits only ~68× above the 5 ev/s floor, and CPU throttle closes that margin |
| `consumer-isolation-under-pathological-peer` | the pathological peer's ~1 core of CPU theft |

**A single #300 fix landing mid-campaign would invalidate or reshape all three at once.**
Worth watching the issue during the run, and worth stating in any report so a sudden
three-property change is not read as a harness regression.

## Topology (Q6)

This property lives in the **thin client-driver container** — reader-only, unprivileged,
freely partitioned/throttled/disconnected. It asserts nothing against world ground truth
(it only needs many cold subscribers and the server's own `listSegments`), so it does not
need the privileged merged sim+workload container and should not be placed there.

## Open Questions

- What is a defensible bound, **if the counter ever exists**? Production's
  ~340 events/s per subscriber is ~68× above the 5 events/s adversarial-drop
  floor, so a naive throughput bound cannot distinguish "throttled by
  Antithesis" from "quadratic grind." The bound has to be on work-per-event,
  not events-per-second. Retained as the note that would guide a future
  implementer, not as a question blocking anything now.
- Does the active region get a footer-equivalent index at any point before
  seal? If flushed-block offsets were recorded in memory as blocks are flushed
  (the writer knows them), the fix is small and the property becomes a cheap
  regression test. Not traced. **Now the highest-value follow-up in this file**,
  since it is the cheapest route from "reachability evidence" back to a real
  bound.
- Does `walkActiveRegion`'s per-walk `Entry` copy (`cp := *ev`, `replay.go:~255`)
  add a second, independent cost that scales with delivered events rather than
  file size? Separate from the O(active_bytes) rescan and would need its own
  bound.
- **Newly raised: is the `Sometimes` distinguishable from its sibling's?**
  `consumer-isolation-under-pathological-peer`'s anti-vacuity clause is
  `Sometimes(exactly one peer ground the active-flushed region while ≥N honest
  consumers live-tailed)` — a *mixed* population. This property's is a
  *uniformly* cold population. If both fire on the same run state the two
  reachability claims collapse into one, and the demoted property adds nothing.
  The distinction must be enforced in the workload (a dedicated all-cold phase),
  or this property should simply be dropped. `(not investigated)`

**Removed as answered:** "Is #300 expected to be fixed before this property is
implemented?" — Q5: **no**. The consequence (`Sometimes`-only, demoted, primary role moves
to the sibling) is recorded at the top of this file.

### Investigation Log

#### Does `WalkActiveFS` really re-decode from byte 0 per batch, with no cache?

- Examined: `segment/scan.go:116-131` (`WalkActiveFS` signature and body);
  `internal/subscribe/replay.go:94-150` (`WalkFromCursor` batch loop),
  `:210-285` (`walkActiveRegion`), `:295-311` (`decodeSealedBlock` — the only
  block-cache call site), `:362` (cache sizing), `:450-452` (empty-batch floor
  jump); `internal/subscribe/config.go:11` (batch default).
- Found: confirmed on all three counts. No offset/resume parameter on
  `WalkActiveFS`; one call per `walkActiveRegion` invocation and one
  `walkActiveRegion` per batch; the block cache is sealed-blocks-only. The
  in-code comment states the "active tail is thin" assumption explicitly, so
  this is a documented trade-off whose premise #300 falsifies rather than an
  oversight.
- Found: batch default is 1024, not the 512 the issue text says. Doubles the
  per-batch amortisation relative to the issue's arithmetic; does not change
  the asymptotics.
- Not found: any in-memory record of flushed-block offsets that a fix could
  seek with. Whether the writer retains them is untraced (see open question 3).
- Conclusion: mechanism verified independently of the issue report. The
  measured production numbers remain the issue's own evidence and are cited as
  such, not re-derived.

#### With #300 unfixed, is the `Always` blocked by the SDK or by missing instrumentation? (Q5 + Q2)

- Examined: Q5's resolution (#300 not being fixed soon; this property drops to
  `Sometimes`-only and is demoted); Q2's resolution (SDK approved behind an
  `internal/dst` build-tag wrapper, paired-definition discipline, `GhostState`);
  `internal/subscribe/metrics.go` for any cost-bearing series; the absence of
  `internal/dst` in the repo today (`ls internal/dst` → no such directory; no
  `antithesis` entry in `go.mod`).
- Competing reading named before looking: "Q2 unblocks every deferred SUT-side
  assertion, so the `Always` here is unblocked too and the property survives at
  full strength." That is the natural inference from Q2 and it is **wrong for
  this property**.
- Found (discriminating): Q2 removes a *policy* blocker. This property's blocker
  is a *measurement* one — there is no series, label, or counter anywhere in
  `internal/subscribe` that carries decompressed bytes or walk cost, so an
  approved SDK has nothing to assert over. `dst.Always` needs an operand.
- Found: the two blockers were coupled only through the fix. Q5's "the fix would
  almost certainly add that counter" is exactly why the counter's absence is now
  permanent for the campaign — no fix, no counter, no operand.
- Found: `internal/dst` does not exist yet and the SDK is absent from `go.mod`,
  so Q2 is a decision, not a landed change. Nothing in this file should assume
  the wrapper exists.
- Not found: any existing observable that could substitute — `cold_reads_total`
  counts reads, not their cost, and no `listSegments` field exposes the active
  segment's byte size to a client at read time.
- Conclusion: the demotion holds and its stated reason should be **"no counter
  exists and none is coming"**, not "the SDK is deferred." Correcting that
  matters, because the SDK-deferred framing would make the property look
  cheaply revivable when it is not.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
