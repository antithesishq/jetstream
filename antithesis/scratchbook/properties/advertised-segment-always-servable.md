# advertised-segment-always-servable

Safety property. The second wildcard find: a **cross-surface consistency
(metamorphic) invariant between two existing public endpoints**, where the
server's own error path is documented as "a real inconsistency" and there is no
test that drives the window in which it can occur.

This is the concrete instance of recommendation §8.5 of
`specs/notes/2026-06-20-oracle-report.md` — *"Metamorphic relations (cheap, no
second implementation needed)"* — and it belongs to no single subsystem: it is a
manifest ↔ compaction ↔ serve interaction.

## The claim, quoted

`internal/xrpcapi/getsegment.go:48-56`:

```go
f, err := os.Open(ref.Path)
if err != nil {
    // Manifest believes this segment exists but we cannot open it: a
    // real inconsistency (rotation/deletion race). Surface it loudly.
    h.logger.Error("getSegment: open sealed file failed", ...)
    return xrpcserver.InternalError("failed to open segment")
}
```

The code names its own 500 as *"a real inconsistency (rotation/deletion race)"*.
Two more 500s follow the same shape at `:58-64` (`f.Stat()` failed) and `:71-77`
(`segment.ReadSealedHeader(f)` failed → "a corrupt or foreign file").

So: **any 500 from `getSegment` is, by the author's own classification, a bug —
either a stale manifest entry or a corrupt file.** That makes it an ideal
`Always`/`Unreachable`-shaped target: there is no ambiguity about whether the
observation is a violation.

## Why this is a property and not already covered

**The manifest and the filesystem are updated by different code at different
times, and the gap is documented.** Compaction's contract
(`specs/notes/2026-06-12-compaction-cache-invalidation-design.md`) is:

1. rewrite → write sealed temp file → **rename over the original path**;
2. `Manifest.OnSegmentCompacted(idx, path)` — reopen, verify header/footer
   checksum, rebuild resident metadata, replace the entry under the manifest
   lock;
3. `coldRd.InvalidateSegment(idx)`.

And the failure behaviour is explicit: *"Rewrite succeeds, manifest refresh
fails: compaction returns an error, the watermark does not advance, and the next
pass reconciles the manifest by comparing resident and on-disk checksums."*
Meanwhile `getsegment.go:65-68` says out loud that *"during a compaction
rename→refresh window the manifest ETag is stale."*

So there is an acknowledged interval in which the manifest and the disk disagree.
The design's position is that this is safe because getSegment reads validators
from the fd, not the manifest — which addresses the *ETag* correctness (see
`ranged-download-never-splices-generations`) but says nothing about the
*existence/openability* of `ref.Path`. Whether the rename-based swap makes the
path continuously openable throughout the window is a property of the
implementation, not of the design note.

**The manifest side has almost no bug history — and that is the reason to look,
not the reason not to.** `internal/manifest` is 1,472 non-test lines with 10 test
files and 2 issues, neither a manifest correctness defect. Yet **#190's actual
root cause was manifest-publish-vs-`activeIdx` ordering** and it was filed under
`subscribe`; the discriminating detail in that report is that
`rotateLocked` does `seal(N) → publish N to manifest → activeIdx = N+1`, and the
fix *"rests entirely on `rotateLocked` publishing segment N to the manifest
before bumping `activeIdx`"* — an ordering invariant with no enforcement other
than the current call order. When a subsystem's bugs are all filed against the
symptom, its own tracker looks clean.

**#132 shows the manifest and disk can diverge spectacularly under load.** A
single **126 GB** active segment was observed because rotation's guard mixed a
size term with pipeline-depth terms and never fired: `segments_rotated_total`
stuck at 0 while `active_segment_bytes` climbed unbounded. The listing was
bimodal (6.8G, 402M, 4.2G, 2.2M). A rotation/seal/publish path that can be
starved indefinitely is a path whose orderings are under-explored.

## How to check it, with zero SUT changes

Purely two public XRPC endpoints, no `/metrics`, no volume, no instrumentation:

1. `GET /xrpc/network.bsky.jetstream.listSegments` (paginate with `cursor`; page
   limit is `listDefaultLimit=100`, `listMaxLimit=1000`,
   `internal/xrpcapi/listsegments.go:14-15`). Record each
   `{index, name, sizeBytes, checksum, eventCount, minSeq, maxSeq}`.
2. For each advertised `index`, immediately `GET
   /xrpc/network.bsky.jetstream.getSegment?name=<name>` — a `HEAD`-equivalent is
   enough: a `Range: bytes=0-0` request returns 206 with the ETag and
   `Content-Range` total without transferring the body.
3. Assert `Always`:
   - the response status is **not 5xx other than the typed readiness 503** (500
     is the documented "real inconsistency"; see the carve-out below), and
   - the response status is **not 404 `SegmentNotFound`**
     (`getsegment.go:41-43`) for an index that `listSegments` advertised in the
     same or an earlier poll.

**The readiness carve-out, now settled in code.** All four archive endpoints are
wrapped with `withReady(cfg.Ready, …)` from **one** shared `cfg.Ready` value —
`getSegment` (`internal/xrpcapi/server.go:83`), `getBlock` (`:86`),
`listSegments` (`:90`), `planBackfill` (`:91`) — and the gate returns a *typed*
error: `xrpc.Error{StatusCode: 503, Name: "ServiceUnavailable"}` with the message
prefixed `service not ready: ` (`server.go:125-140`). So the carve-out is exact
rather than a blanket "exclude 503": match on the error **name plus the message
prefix**, and treat any other 5xx — including an untyped 503 — as a violation.
Note `getZstdDictionary` is deliberately **ungated** (`server.go:97`), which is
what makes the discrimination checkable from outside.

Two residuals the shared gate does *not* remove: the four endpoints cannot
disagree on gate **logic**, but they are evaluated per request, so a phase
regression landing between step 1 and step 2 legitimately produces
"listSegments answered, getSegment 503s" — the carve-out must be time-scoped, not
just status-scoped. And that regression is not a startup-only event:
`readiness-gate-consistent-across-phase-regression` records that a crash between
the `PhaseMerging` and `PhaseSteadyState` writes re-enters `PhaseMerging` on
restart, so the whole public archive surface 503s again mid-run, repeatedly.

The complementary weaker check, worth recording as *guidance* rather than a
second assertion: the `Content-Range` total should converge to the advertised
`sizeBytes`, and the `ETag` should converge to the advertised `checksum`. They
may legitimately differ *transiently* — that is the documented rename→refresh
window — so the interesting form is bounded convergence ("they agree again within
N seconds / by the next successful compaction pass"), not equality.

Reachability levers, all already env-exposed: `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`
and a low `JETSTREAM_COMPACTION_INTERVAL` (~20s, matching Q17's Profile B) to make
rewrites frequent; a small `JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES` and
heavy delete/update traffic from the simulator to produce tombstones. Note the
compaction pass also force-rotates the steady writer at its top
(`internal/ingest/orchestrator/compact_deletes.go:56-60`), which is the only
thing sealing segments in the harness at all — so the compaction interval
controls both how often the rename→refresh window opens *and* whether there is
anything advertised to probe.

**A second source of the same window (Q4):** an operator timestamp import's
`segment.Patch` also mutates a sealed segment in place, and
`import-patch-is-a-generation-change-source` asserts the same "an advertised
index never returns 404 or a non-readiness 5xx" claim during an import Phase C —
but entered from a **request-handler goroutine** rather than the compaction
runner, so it uses a **distinct assertion message**. Keep the messages distinct
here too; a shared one could not localise which mutator was in flight.

## Antithesis-specific value

The rename→refresh window is microseconds under a `go test` on a warm local
disk. It becomes *seconds* under Antithesis:

- **node throttling** on the jetstream container stretches the interval between
  the `rename(2)` and `Manifest.OnSegmentCompacted` returning — this is the
  single most valuable fault for this property, and Q1 confirms it is in the
  **default fault set**, so it needs no special tenant configuration;
- **node termination** lands a restart in the middle of the window, which
  exercises the design's "Rewrite succeeds, process crashes before refresh:
  startup reads the rewritten segment from disk into the manifest" path from a
  *client's* point of view rather than from a unit test's. **Q1: this is not a
  platform fault** — it is DIY, triggered by the workload from an `anytime_`
  command "with a small amount of work." That is an upgrade for this property,
  because a workload-timed kill can be aimed at the window (e.g. immediately
  after observing a rewrite tick) where a random platform kill cannot. Carry the
  caveat: a self-inflicted `docker kill` preserves less than a platform
  node-termination fault and differs in what it does to non-durable filesystem
  state — and because the fault is workload-implemented, its *absence* is
  detectable by the workload itself, unlike a platform fault missing from the
  tenant, which would report PASS silently. Assert that the kill fired.
- **network faults** between workload and jetstream desynchronise step 1 from
  step 2 above, widening the observation gap and making a stale advertisement
  more likely to be acted on — which is what a real CDN or client cache does
  anyway. Also in the default set.
- **clock faults are punted (Q1)** and are not needed here; nothing in this
  property is wall-clock derived.

## Where it runs (topology)

Per Q6: the **thin client-driver** container. Both steps are public XRPC calls
judged on status codes, `ETag` and `Content-Range` — entirely
**server-advertised state**, no world ground truth — which is exactly this
container's vantage point, and it is what lets the container be freely
partitioned and throttled while the privileged sim + oracle container (which
holds the world and **must never be killed**) is not. There is no `/_oracle`
control plane; the simulator and the oracle workload are merged into one process
this property never touches.

## What goes wrong if it is violated

A 500 on `getSegment` is a client-visible archive-download failure with no
retry-safe interpretation: the client cannot distinguish "transient, retry" from
"this segment is gone." The thick client's part loop has a bounded attempt budget
(`internal/client/segmentfetch.go`, `partAttempts()` from
`d.xc.Retry…MaxAttempts.ValOr(3)`), so a window wide enough to exhaust it turns a
transient inconsistency into a failed backfill. Worse for a 404: a client that
treats `SegmentNotFound` as authoritative (it is a *declared lexicon error*, so
clients are explicitly encouraged to match on it — `getsegment.go:41-43`) would
skip the segment and produce a silent hole, which is the #190 failure mode
reached by a different route.

## Open questions and what changes on the answer

- **Can an index ever legitimately disappear from `listSegments`?** Compaction
  rewrites in place at the same index, so no. Merge consumes the bootstrap-live
  tree into the primary tree — whether that can retire a *primary* index was not
  traced. If some path legitimately retires an index, the 404 half of the
  assertion is wrong as written and must be weakened to "not 404 for an index
  advertised in the *current* poll," which is a much weaker property. This is the
  single most important thing to settle before implementing.
  `(partial: compaction confirmed to rewrite in place at the same index; the merge and cleanup paths not traced)`
- ~~**Does the readiness gate produce 503s that must be excluded?**~~
  **Answered — verified in code.** Yes, and the carve-out is required but exact.
  All four archive endpoints share **one** `cfg.Ready`
  (`internal/xrpcapi/server.go:83,86,90,91`), so they cannot disagree on gate
  *logic*; the gate returns a typed `xrpc.Error{StatusCode: 503, Name:
  "ServiceUnavailable"}` with the `service not ready: ` message prefix
  (`server.go:125-140`), which makes the exclusion precise — name plus prefix,
  with any other 5xx (including an untyped 503) still a violation. They *can*
  disagree on **timing**, since the gate is evaluated per request, so a phase
  regression between step 1 and step 2 legitimately yields "listSegments
  answered, getSegment 503s"; the carve-out must therefore be time-scoped too.
  `getZstdDictionary` is deliberately ungated (`server.go:97`), which supplies an
  independent control. The "I can enumerate what I cannot serve" state is real
  but is now owned by `readiness-gate-consistent-across-phase-regression`, whose
  mandatory `Sometimes` — a readiness 503 on an archive endpoint **after** an
  earlier 2xx on that same endpoint in the same run — is precisely this
  property's carve-out precondition.
- **New (from Q4).** An import `Patch` opens the same rename→refresh window from
  a request-handler goroutine while `compaction_segments_rewritten_total` stays
  flat, so a violation observed during an import is not attributable to
  compaction. Keep this property's assertion messages distinct from
  `import-patch-is-a-generation-change-source`'s, and decide whether this
  property's probing runs in import-free windows.
- **Is `Always` or `AlwaysOrUnreachable` right?** `Always` as written, because the
  workload always performs at least one `listSegments`→`getSegment` pass, so
  "never encountered" indicates a broken workload. If the archive can be
  legitimately empty for a long stretch of a run (before the first seal),
  `AlwaysOrUnreachable` would be more honest — but then a workload bug that
  never reaches step 2 would pass silently. Prefer `Always` plus a separate
  cheap `Reachable("listSegments returned at least one sealed segment")` if
  empty-archive runs turn out to be common.

## Files

- `internal/xrpcapi/getsegment.go:39-77` — the 404 and the three 500s, each with
  its own classification comment
- `internal/xrpcapi/listsegments.go` — the advertised view and its paging limits
- `internal/xrpcapi/checksum.go` — the shared checksum rendering that makes the
  two surfaces directly comparable
- `internal/xrpcapi/server.go:119-140` — `Handler()` and the `withReady` gate
- `internal/manifest/` — resident segment metadata, `OnSegmentCompacted`
- `internal/ingest/orchestrator/metrics.go:180-190` —
  `segments_skipped_clean_total`, `manifest_reconciled_total` (the reconcile
  counter is the observable for "the manifest and disk had diverged and were
  repaired")
- `specs/notes/2026-06-12-compaction-cache-invalidation-design.md` — the refresh
  contract and its failure behaviour table
- `specs/invariants.md` — "Segment files sort in creation order", "The block
  topology … is self-describing … and does not depend on any external index
  staying in sync"
- `internal/ingest/orchestrator/compact_deletes.go:56-60` — the steady-pass
  force-rotate, the only thing sealing segments in the harness

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q6, Q1, Q4, Q2)

- Examined: `open-questions.md` Q6 (topology), Q1 (faults), Q4 (import in scope),
  Q2 (SDK); verified in code `internal/xrpcapi/server.go:83-97` (which endpoints
  are wrapped in `withReady` and which are not) and `:125-140` (the typed 503
  and its message prefix), `internal/xrpcapi/getsegment.go:39-89` (the 404 and
  the three 500s, and the fd-derived ETag at `:81`),
  `internal/ingest/orchestrator/compact_deletes.go:56-60`.
- Found (verified, closing an open question): `getSegment`, `getBlock`,
  `listSegments` and `planBackfill` all sit behind one shared `cfg.Ready`;
  `getZstdDictionary` does not. The 503 is typed, so the carve-out can be exact
  rather than a blanket status exclusion — but it must also be time-scoped,
  because the gate is evaluated per request and a phase regression between the
  two steps is legitimate.
- Found (Q1): node throttling — this property's most valuable fault — is in the
  default set. Node termination is **DIY from an `anytime_` command**, not a
  platform fault, which is an upgrade here (the kill can be aimed at the
  rename→refresh window) but carries two caveats: a self-inflicted kill
  preserves less than a platform one, and because the fault is
  workload-implemented its absence is detectable, so assert that it fired.
  Clock faults are punted and are irrelevant to this property.
- Found (Q6): the property runs in the thin client driver against
  server-advertised state only; the privileged sim + oracle container holds the
  world and must never be killed; the `/_oracle` control plane is deleted.
- Found (Q4): the timestamp import opens the same window from a request-handler
  goroutine with the compaction counter flat — recorded as a message-distinctness
  requirement and a new open question.
- Not found: any path that retires a *primary* segment index (the merge and
  cleanup paths remain untraced — that question stays `(partial: …)` and is still
  the single most important thing to settle before implementing).
- Conclusion: the readiness carve-out is specified precisely and its open
  question retired; the fault section is rewritten for the DIY node-kill and the
  confirmed default set; container placement pinned; the import-driven window
  and its message-distinctness requirement added.
