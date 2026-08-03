# import-patch-is-a-generation-change-source

> **Status after the 2026-08-02 interview.** **In scope** (Q4). Two of its four
> planned assertion clusters changed:
>
> - **The planned `Unreachable` × 4 on the `segment/patch.go` guards is retired**
>   (Q15) — they have no teeth. See "Direction (c)" below, which is now a negative
>   result rather than a work item.
> - **The two ranged-download conjuncts are re-aimed** (Q21) — the real client
>   never multi-parts at harness segment sizes, so the assertion moves onto the
>   *server-side* range contract, driven by a purpose-built fetcher in the thin
>   client container.
>
> **What survives and is still the property's whole point:** the
> import-attributed reachability `Sometimes`, the `withRewriteLock` mutual
> exclusion `Unreachable`, the advertised-segment-servable `Always` across Phase
> C, and — unchanged and still the most valuable output — the **correction to
> three other catalog entries** that attribute sealed-segment mutation solely to
> compaction.

## What led here

The catalog attributes sealed-segment mutation entirely to compaction. Three
properties are written as if compaction were the only source of a generation
change, and **all three are wrong at this commit**:

| Property | The claim | Why it is wrong |
|---|---|---|
| `ranged-download-never-splices-generations` | Antithesis Angle: "Cannot fail without a **compaction** rename landing between two part requests" | `segment.Patch` also renames over a live sealed segment |
| `segment-generation-changes-under-active-download` | Antithesis Angle: "Requires a **compaction** rename to land between two part requests" | same |
| `cold-replay-spans-compaction-rewrite` | Invariant: `Sometimes(… && rewrittenDelta > 0 && …)` over `jetstream_compaction_segments_rewritten_total` | **an import Patch does not increment that counter** — verified below |

`docs/README.md` §467 already treats the two as siblings ("a compaction rewrite,
or a timestamp-import patch … write a sibling `.tmp`, fsync, then rename"), so
the code's own documentation contradicts the catalog's framing.

## Verified: import is a second, metrically-invisible generation-change source

`segment.Patch` (`segment/patch.go:84-373`) performs exactly the compaction
durability dance on a **live, advertised, sealed** segment:

- writes `path + ".tmp"` (`:280-319`), fsyncs it (`:336-341`), `rename(2)`s over
  the original (`:349-354`), fsyncs the parent dir (`:358`);
- computes a **new `Header.Checksum`** (`:276-278`) — `xxh3` over the rebuilt
  header+footer, because a re-compressed block's frame size shifts every block
  `Offset`/`CompressedSize` and therefore the section offsets;
- the caller then fires `o.cfg.OnSegmentCompacted(r.idx, r.path)`
  (`internal/ingest/orchestrator/import_pass.go:421-425`) — the *same* manifest
  refresh hook compaction uses.

On the wire that is indistinguishable from a compaction rewrite. `getSegment`
derives its strong ETag from the fd it serves, not the manifest:
`hdr, err := segment.ReadSealedHeader(f)` then
`w.Header().Set("ETag", fmt.Sprintf("%q", checksumHex(hdr.Checksum)))`
(`internal/xrpcapi/getsegment.go:71-81`), and `checksumHex` is documented as the
single source of truth shared with `listSegments`'s `checksum` field
(`internal/xrpcapi/checksum.go`). So **same index, new ETag, new
`listSegments.checksum`** — a generation change by every observable the two
download properties use.

But the reachability signal is absent. `jetstream_compaction_segments_rewritten_total`
has exactly one increment site: `o.cfg.Metrics.incCompactionSegmentsRewritten()`
at `internal/ingest/orchestrator/compact_deletes.go:422`. The import path
increments a **different, separately-registered** family
(`Namespace: "jetstream"`, `Subsystem: "import"` —
`internal/ingest/orchestrator/import_metrics.go:33-104`,
`metrics.go:12-15`): `jetstream_import_segments_patched_total`,
`jetstream_import_bytes_rewritten_total`, `jetstream_import_segments_examined_total`.

Consequence, stated precisely: an import-driven generation change makes
`cold-replay-spans-compaction-rewrite`'s `Sometimes` conjunct **unsatisfiable
while the interesting state is actually occurring** — the workload sees a changed
checksum at an unchanged index (its own "which index was rewritten" observable)
while `rewrittenDelta == 0`. The property is not merely incomplete; its
reachability signal actively mis-reports.

## Direction (d): mutual exclusion argued only in a comment

`RunImport` claims safety against a concurrent compaction pass through the
shared rewrite lock. The whole mechanism is:

```go
func (o *Orchestrator) withRewriteLock(fn func() error) error {
	o.rewriteMu.Lock()
	defer o.rewriteMu.Unlock()
	return fn()
}
```
(`internal/ingest/orchestrator/orchestrator.go:157-166`, whose doc comment is
the entire correctness argument: "delete-compaction and timestamp-import passes
are mutually exclusive on the tmp+fsync+rename of any segment file".)

Phase C takes it (`import_pass.go:231-233`); compaction's cleanup takes it with a
matching comment ("Cleanup must hold the rewrite lock: a timestamp-import Phase C
in …", `compact_deletes.go:78`, and again at `:172`). Note what is *outside* the
lock on the import side: Phase A+B (parse + bucket) reads the manifest while
compaction may be renaming, which `bucket.go`'s header comment addresses with a
`Generation()`-tagged cache and an explicit soundness proof ("we read the
generation BEFORE calling SelectBlocksForDID … so the cached selection is never
from an OLDER manifest than its tag"). And `importTouchedSegments` tolerates a
segment that vanished between Phase B and Phase C by skipping it with a warning
(`import_pass.go:495-526`) — a *silent* skip of import work whose only trace is a
log line.

Both `.tmp` paths are `path + ".tmp"` — literally the same filename for the same
segment. If the lock were ever bypassed, a compaction `Rewrite` and an import
`Patch` would race on the same temp file and the same rename target. That is
worth an explicit `Unreachable`.

**This one survives Q15 and is now the property's only SUT-side `Unreachable`.**
Note the contrast that makes it survive where the four `patch.go` guards did not:
there is **no guard here at all**. The `patch.go` guards are assertions that would
duplicate an existing check; this is a claim currently held by nothing but a
mutex and a doc comment, whose violation mode is silent wrong-serving rather than
a returned error. Q2 approved the SDK behind a paradedb-style `internal/dst`
wrapper, so `dst.Unreachable` at the lock acquisition — plus the paired
`Sometimes` on contention in both directions — is available on day 1 rather than
deferred.

## Direction (c): the patch.go guards — **RETIRED as assertion sites (Q15)**

> **Do not add `Unreachable` assertions to any `segment/patch.go` guard.** Q15's
> verdict: they have **no teeth**. Every one of them fires *before the tmp file is
> created* and leaves the source segment byte-identical, so **the error return
> *is* the corruption-prevention working**. Asserting `Unreachable` on a guard
> that already prevents the corruption it names buys a trivially-green row, not
> coverage. This retires the catalog's planned "`Unreachable` × 4" for this
> property as over-invested.
>
> **Verified independently, and the citation set needs one correction.** Tmp
> creation is at `segment/patch.go:284`
> (`f, err := createSegmentFileExclusive(opts.FS, tmp)`). Every candidate guard is
> above it:
>
> | Guard | Line | Before `:284`? |
> |---|---|---|
> | `DIDBloomOffset` padding rejection | `:138` | yes |
> | decoded-events vs. index `EventCount` | `:161-164` | yes |
> | cross-row `eventGuard` verify | `:187` (via `verify` at `:414-436`) | yes |
> | uncompressed-size change | `:210` | yes |
> | patched block-index length | `:246` | yes |
>
> Q15 enumerates the four as `:135-140, :161-164, :208-211, :241-247` — i.e. it
> substitutes the **decoded-events/index-count** guard for the **cross-row
> `eventGuard`** that this file's list named. That is a five-candidate set between
> the two documents, not four, and it does not matter: the `eventGuard` verify
> loop runs at `:187`, also comfortably before tmp creation, so the "no teeth"
> reasoning covers it too. **Conclusion holds for all five.** Flagged only so
> nobody later reconciles the two lists by assuming one is wrong.
>
> **The one nuance worth keeping.** Guard 1 (`DIDBloomOffset`) is still the
> loudest *finding* in this file — its own comment explains that source padding
> "would be silently reinterpreted as bloom bytes under a freshly-valid checksum",
> the single place a corrupt file could persist with a checksum that verifies. Q15
> does not dispute that; it observes that the guard already prevents it, so the
> assertion adds nothing. If anyone wants coverage here, the right instrument is a
> **fuzz seed** feeding `Patch` a padded source footer, not a DST assertion.

The analysis below is retained as the description of what those guards do and why
they exist.

`existing-assertions.md` inventories nine internal tripwires; **none is from
`patch.go`**, so these would have been additive:

1. **Cross-row `eventGuard` violation** — `segment/patch.go:186-189`, message
   `segment: patch block %d row %d: …: mutate changed <field>`. The two-pass
   design (snapshot every row, run every callback, *then* verify every row) exists
   specifically to close a window the comment spells out at `:167-172`: a
   callback that retains a pointer or `Payload` slice to an earlier row could
   mutate a forbidden field during a later row's callback, after that row already
   passed its guard. Nine fields are checked, including an `xxh3` of the payload
   so an equal-length content mutation is still caught (`:414-436`).
2. **`DIDBloomOffset` padding rejection** — `:135-140`, message
   `did_bloom_offset %d != footer_offset+block_index_len %d`. The comment at
   `:128-134`: `Open` only checks that footer section offsets are monotonic, not
   that the DID bloom begins immediately after the block index. Patch copies
   `srcFooter[blockIndexLen:]` verbatim and re-derives `DIDBloomOffset`, so
   padding in the source "would be silently reinterpreted as bloom bytes under a
   freshly-valid checksum" — a corrupt file with a *correct* checksum, the worst
   possible failure shape.
3. **Two width invariants** — `:208-212` (`block %d uncompressed size changed
   %d->%d under patch`) and `:241-248` (`patched block index %d bytes != source
   %d`). Both exist because the verbatim-copied footer tail lands at a computed
   offset; a mismatch means a desynced footer.

## What goes wrong if violated

A boundary splice between two generations of a segment produces a **structurally
valid** file containing a mix of rows: compaction preserves block topology and
does not repack (per `ranged-download-never-splices-generations`), and `Patch`
preserves it even more strongly — the block count, order, per-block event count,
and every seq/witnessed bound are invariant by construction (`:215-227`), and only
`Offset`/`CompressedSize` move. So a spliced boundary yields a file whose block
index disagrees with its bytes but whose header checksum verifies for one of the
two generations. That is the #168 disease one layer up, and the catalog's own
note on it applies: a subset-producing client stream passes the client tier's
only assertion.

Guard (2) is the loudest single finding available here: it is the one place where
a *silently corrupt* file could be persisted under a freshly-computed valid
checksum, and it is currently a returned error with no assertion and no metric.
**Q15 accepts the finding and declines the assertion** — the guard fires at
`:138`, long before the tmp file exists at `:284`, so the hazard it names is
already closed. Route it to a fuzz seed instead.

## The two ranged-download conjuncts, re-aimed (Q21)

This property's `Always` was written as "the assembled bytes' own
`ReadSealedHeader` checksum equals the single validated ETag — the exact check
`ranged-download-never-splices-generations` specifies, now with an import
supplying the rename." Q21 reframed that sibling property, and the reframe
propagates here.

**What Q21 established:** `segmentPartSize = 16 << 20`
(`internal/client/segmentfetch.go:44`) seeds an unexported `Downloader.segPartSize`
whose only writer outside the package is a test. At the KB–MB segment sizes this
harness produces, **the whole file arrives in the probe**, so `fetchPart`,
`fetchRemainderResumable`, `errSegmentGenerationChanged` and the
`maxGenerationAttempts = 2` loop are all dead code in the run — and that
client-side splice logic **already has real unit coverage**. Enlarging harness
segments was confirmed impossible (no flag for `MaxSegmentBytes`,
`BootstrapLiveMaxSegmentBytes` unwired, seals driven by compaction force-rotation).

**So the assertion moves to the half with zero black-box coverage: the
server-side range contract.** `getSegment` serves a strong per-generation ETag
derived from the header checksum and refuses to serve while stale
(`internal/xrpcapi/getsegment.go:67-89`), with `http.ServeContent` supplying
`Range`/`If-Range`. Restated for this property:

> Two ranged requests with `If-Range: <etag>` bracketing an **import Phase C**
> return either 206-with-the-same-ETag, or a full 200 on generation change —
> **never a 206 crossing generations.**

That is testable at any segment size, needs no client-side dead code to execute,
and it is the *same* invariant with an import supplying the rename instead of a
compaction pass. Keep it; just do not phrase it as driving the real client's
retry loop, which will not run.

**New cross-container coordination problem (Q6 + Q21).** The two halves of that
assertion now live in **different containers**: the import is submitted from the
**privileged sim+workload** container (it is world-adjacent and Q6 puts import
submission there), while the ranged fetcher lives in the **thin client driver**
(serve-path, freely faultable, and Q21's fetcher is purpose-built rather than the
real client). So "issue part 1, run Phase C, issue part 2" spans a container
boundary with no shared clock or channel. Options, none free:

1. **Poll, don't coordinate.** The thin client fetches parts continuously against
   a chosen index while the privileged container submits imports on its own
   schedule; the overlap is statistical. Cheap, and consistent with how the
   compaction-driven sibling already works (compaction fires on a timer nobody
   coordinates with either). Costs reachability confidence, which the
   `Sometimes` conjunct then has to earn.
2. **Move import submission to the thin client.** The submit is a bearer POST to
   jetstream's public listener — it needs *no* world access, so nothing about Q6's
   vantage-point split forbids it. But it puts a privileged-ish operator action in
   the container that gets killed and partitioned, and the import token would have
   to be readable there.
3. **Move the ranged fetcher to the privileged container.** Then the fetcher
   shares a fault domain with the upstream link, which is exactly what Q6's third
   container exists to avoid.

**Recommendation: option 1, with option 2 as the fallback if the `Sometimes`
proves unreachable.** Recorded as an open question below.

## Open questions and what changes on the answer

- **Should the three affected catalog properties be amended, or should this
  property carry the correction?** Still open as a catalog-editing decision, and
  the target list has **shrunk to two**: `segment-generation-changes-under-active-download`
  was merged into `ranged-download-never-splices-generations` by evaluation, so
  the remaining edits are (a) add `jetstream_import_segments_patched_total` as an
  alternative conjunct to `cold-replay-spans-compaction-rewrite`'s `Sometimes`,
  and (b) change `ranged-download-never-splices-generations`' Angle from
  "compaction rename" to "a compaction or import rename". Note that Q21
  independently rewrote (b)'s property onto the server-side range contract, so the
  Angle edit should land in the same pass rather than fighting it. Left as an
  orchestrator decision — it edits top-level entries this file must not touch.
- **New (Q6 + Q21): how do the import and the ranged fetcher meet, given they are
  in different containers?** Three options costed in the section above;
  recommendation is uncoordinated polling with a `Sometimes` that has to earn its
  reachability. If it cannot, move the bearer POST to the thin client.
  `(needs human input)` on whether the import token may live in the freely-killed
  container.
- **New (Q4): does the crash-loop shape help or hurt this property?**
  `import-converges-under-crash-and-resubmission` now loops random crashes of the
  **jetstream container** until the import converges. Every crash aborts an
  in-flight Phase C and every restart auto-resumes it, so the number of
  rename-and-refresh windows per run goes **up** — good for the reachability
  `Sometimes`. But a mid-download crash also produces connection failures the
  ranged fetcher must not misread as a splice. The `Always` must therefore be
  stated over *completed* two-part sequences only, and a torn sequence is
  discarded, not failed.
- **Is `Patch`'s early-return-on-zero-mutations path a third observable state?**
  `:232-234` returns `Patched: false` and leaves the file byte-for-byte
  untouched, so `OnSegmentCompacted` is *not* fired (`import_pass.go:410-412`
  `continue`s on `!r.patch.Patched`). That makes the idempotent re-run a genuine
  no-op — but it also means `SegmentsExamined > 0 && SegmentsPatched == 0` is the
  signature of "the import matched nothing", which the anti-vacuity guards
  depend on being able to tell apart from success.
- **Can a `getSegment` land between the rename and `OnSegmentCompacted`?** Yes by
  construction (Phase C fires the hook from `runImportApply`, after the worker's
  `Patch` already renamed — `import_pass.go:351-370` explains the ordering is
  deliberate). This is the identical window `advertised-segment-always-servable`
  targets, but reached from a *request-handler* goroutine rather than the
  compactor's timer, so the timing distribution differs.
- **Is the `importTouchedSegments` vanished-segment skip observable?** It is a
  `logger.Warn` only (`import_pass.go:513-515`). A compaction that removes a
  segment between Phase B and Phase C silently drops that segment's import work,
  and the job still reports `complete`. Whether compaction *can* remove (rather
  than rewrite in place) a segment index is itself an open question on
  `advertised-segment-always-servable`. If it can, this is a silent
  partial-import path and deserves its own metric.

### Investigation Log

#### Does a `segment.Patch` increment `jetstream_compaction_segments_rewritten_total`?

- Examined: `grep -rn "segments_rewritten\|SegmentsRewritten" --include='*.go' internal/`;
  `internal/ingest/orchestrator/metrics.go:12-15, 64, 174-176, 226, 321-323`;
  `internal/ingest/orchestrator/compact_deletes.go:422`;
  the whole of `internal/ingest/orchestrator/import_metrics.go`;
  `internal/ingest/orchestrator/import_pass.go:405-435` (the result fold).
- Found: **no.** One increment site, in the compaction rewrite loop. Import folds
  into a disjoint `Subsystem: "import"` family — `segments_patched_total`,
  `segments_examined_total`, `bytes_rewritten_total`, `rows_mutated_total`,
  `phase`, `jobs_total{result}`. No cross-wiring.
- Conclusion: verified as stated in the gap brief.
  `cold-replay-spans-compaction-rewrite`'s `Sometimes` conjunct cannot be
  satisfied by an import-driven generation change, and its "changed checksum at
  unchanged index" observable will fire while `rewrittenDelta == 0`.

#### Is an import Patch observable as a generation change on the public wire?

- Examined: `segment/patch.go:250-278` (header rebuild + `xxh3HeaderFooter`);
  `internal/xrpcapi/getsegment.go:40-92`; `internal/xrpcapi/checksum.go`;
  `internal/ingest/orchestrator/import_pass.go:421-425`.
- Found: the ETag is `checksumHex(hdr.Checksum)` read from the served fd, and
  `checksumHex` is shared with `listSegments`'s `checksum` field. `Patch`
  recomputes the checksum whenever `rowsMutated > 0`, and fires the same
  `OnSegmentCompacted` manifest hook compaction uses.
- Not found: any mechanism that would keep the checksum stable across a patch
  (the section offsets necessarily move when a re-compressed frame changes size).
- Conclusion: yes — same index, new ETag, new `listSegments.checksum`. The two
  ranged-download properties' preconditions are satisfiable by an import.

#### Is the compaction/import mutual exclusion enforced anywhere beyond the comment?

- Examined: `internal/ingest/orchestrator/orchestrator.go:157-173`;
  `internal/ingest/orchestrator/import_pass.go:228-233`;
  `internal/ingest/orchestrator/compact_deletes.go:78-100, 168-175`;
  `internal/ingest/orchestrator/import_pass_test.go:521-556`
  (`TestRunImport_MutualExclusionWithRewriteLock`);
  `internal/timestamp/bucket.go:1-35` (the Phase A+B generation-tag proof).
- Found: enforcement is a single `sync.Mutex` (`rewriteMu`) with no assertion,
  no metric, and no lock-ordering documentation. One in-package test proves an
  in-flight import holds the lock. Phase A+B deliberately runs *outside* it,
  guarded instead by a `Generation()`-tagged cache with a written soundness
  argument. Both temp paths are `path + ".tmp"`.
- Not found: any tripwire that would fire if the lock were bypassed, and any
  metric for lock contention between the two passes.
- Conclusion: the claim is comment-only, which is the same posture #244's
  post-mortem criticised ("enforced only by convention; its violation mode was
  silent wrong-serving rather than a loud failure"). Justifies the `Unreachable`
  on simultaneous in-flight rewrite/patch and the `Sometimes` on lock contention.

#### Do any of the nine inventoried internal tripwires come from `patch.go`?

- Examined: `existing-assertions.md` §"Existing internal tripwires worth
  converting" (all nine entries); `segment/patch.go` in full.
- Found: the nine are five `internal/ingest/readlog.go` panics,
  `segment/writer.go`'s three prepared-block errors, `segment/seal.go:62-64`,
  `backfill/completion_batcher.go:~100-112`, and
  `internal/subscribe/replay.go:167`. None is in `patch.go`. `patch.go` contains
  four distinct guard messages (cross-row `eventGuard`, `DIDBloomOffset`
  padding, uncompressed-size change, block-index length), all returned errors
  rather than panics.
- Conclusion: additive as the gap brief states. Note the difference in posture —
  these are errors, not panics, so converting them to `Unreachable` does not
  change the observed failure shape (unlike the five `readlog.go` panics, which
  is an open question on `shared-writer-multi-producer-seq-integrity`).
  **Superseded by Q15:** "does not change the failure shape" was the argument that
  the conversion was *cheap*; Q15 answered the prior question of whether it was
  *worth anything*, and it is not. See the next entry.

#### Q15: do the `patch.go` guards deserve `Unreachable` assertions?

- Examined: `segment/patch.go` in full, with exact line resolution via
  `grep -n` on each guard's message string —
  `:138` (`did_bloom_offset %d != footer_offset+block_index_len %d`),
  `:161-164` (`block %d decoded %d events, index claims %d`),
  `:187` (the cross-row `guards[j].verify(ev)` loop, implemented at `:407-436`),
  `:210` (`block %d uncompressed size changed %d->%d under patch`),
  `:246` (`patched block index %d bytes != source %d`), and the tmp-file creation
  at `:284` (`createSegmentFileExclusive(opts.FS, tmp)`).
- Found: **all five** candidate guards return before `:284`. No tmp file exists at
  the moment any of them fires, nothing has been renamed, and the source segment
  is byte-identical — so the error return is itself the corruption-prevention
  mechanism, and an `Unreachable` on it asserts that a working guard worked. Also
  found that Q15's four-guard enumeration and this file's four-guard enumeration
  are **not the same four**: Q15 lists the decoded-events/index-count guard
  (`:161-164`) where this file listed the cross-row `eventGuard` (`:186-189`,
  actually `:187`). Five distinct guards across the two lists.
- Not found: any guard in `patch.go` that fires *after* the tmp file is created or
  after the rename — the post-rename path has no validation at all, which is
  consistent with the design (validation is complete before any byte is written).
- Conclusion: Q15's verdict is correct and, because the discrepancy resolves in
  its favour, **stronger than stated** — the reasoning covers five guards, not
  four. The planned `Unreachable` × 4 is retired. The `DIDBloomOffset` hazard is
  reclassified from "assertion target" to "fuzz seed", and the property's
  remaining assertions are the reachability `Sometimes`, the `withRewriteLock`
  `Unreachable`, the advertised-servable `Always`, and Q21's re-aimed range
  contract.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
