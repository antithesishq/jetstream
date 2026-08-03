# ranged-download-never-splices-generations

Safety property. The wildcard find: a guarantee the code **asserts in prose, in a
comment, as the justification for a specific design choice**, with no test
anywhere in the repo that exercises the condition it defends against.

> **Merged property.** `segment-generation-changes-under-active-download` is
> merged into this file (by evaluation, confirmed at interview). Its content is
> the reachability/anti-vacuity half — *a generation actually changed under an
> active ranged download* — which is the precondition without which this
> property's `Always` is vacuous. That file is retained as a stub pointing here.
> Both halves are now stated against the **server-side range contract** per Q21.

> **Q21 reframe (2026-08-02).** The subject of this property has moved. The
> *client*-side splice logic already has real unit coverage — those tests set
> `segPartSize` directly (`internal/client/segmentfetch_test.go:42`) — so it is
> not the gap. The half with **zero black-box coverage** is the **server-side
> range contract** that makes splice-avoidance possible: `getSegment` serves a
> strong per-generation ETag derived from the header checksum and refuses to
> serve while stale (`internal/xrpcapi/getsegment.go:65-89`), with
> `http.ServeContent` handling `Range` / `If-Range`. The new shape works at
> **any** segment size, which matters because harness segments cannot be
> enlarged (see "Segment sizing" below).

## The claim, quoted

`internal/xrpcapi/getsegment.go:65-70`:

```go
// Download validators come from the fd we actually serve, never the
// manifest: during a compaction rename→refresh window the manifest
// ETag is stale, and an If-Range match against it would let a
// resuming client splice two file generations together.
// ReadSealedHeader validates magic/version, so a corrupt or
// foreign file errors instead of serving a confident strong ETag.
```

And the client half, `internal/client/segmentfetch.go:36-37, 55`:

```go
// The server's getSegment serves via http.ServeContent, so Range, If-Range,
// and a strong per-generation ETag are already part of the contract; the
// ...
// swaps the file's generation mid-download (detected via If-Range → 200).
```

Two components, two comments, one shared assumption: **a resuming ranged
download can never assemble bytes from two different generations of the same
segment file, because the ETag is per-generation and derived from the fd being
served.** That is a real, specific, falsifiable safety claim about a
data-integrity boundary. It is also exactly the kind of claim
`references/validating-claims.md` says to treat as *a claim to test, not a
verified fact*.

## Why it is worth a property rather than trusting the comment

**1. The mechanism has three moving parts and only one is in this repo.**

- `os.Open(ref.Path)` → `f.Stat()` → `segment.ReadSealedHeader(f)` →
  `ETag = checksumHex(hdr.Checksum)` → `http.ServeContent(w, r.HTTPReq, name,
  info.ModTime(), f)` (`getsegment.go:48-89`).
- Go's `http.ServeContent` decides whether `If-Range` matches and therefore
  whether to honour the `Range` or fall back to a full 200. That logic is
  stdlib, and it consults **both** the ETag *and* the modtime.
- The client's part-assembly loop and `If-Range` bookkeeping
  (`internal/client/segmentfetch.go`).

The comment's reasoning is sound for the fd itself (POSIX `rename(2)` over an
open path leaves the existing fd pointing at the old inode, so a single response
is internally consistent). The residual risk is not within one response — it is
**across** responses, where the client, not the server, owns correctness. A
multi-part download is by construction a stitch of N independent responses, and
#190's root-cause note is the general statement of exactly this hazard: *"the
lossy composite state … never exists at any single instant; the walker only
observes it by stitching together readings taken at two different times."*

**2. `info.ModTime()` is a second validator with different semantics.** A
compaction rewrite produces a new file with a new mtime and, if the compaction
was a no-op-shaped rewrite, potentially the same content checksum — or the
reverse: `segments_skipped_clean_total` exists
(`internal/ingest/orchestrator/metrics.go:180-183`) precisely because some
candidate segments are *not* rewritten. Whether `ServeContent`'s modtime path can
be reached with a stale-but-matching validator is a stdlib-behaviour question
this property answers empirically instead of by reading.

**3. This exact class has already produced a silent, large-scale loss in this
codebase.** #190 dropped one whole sealed segment (~256 MB) per catching-up
subscriber at the rotation seam, and it was **silent** because the forward-
progress guard never fired. The bug report notes `the race detector reports
nothing` — it is not a memory race, it is a cross-source TOCTOU. A spliced
segment download has the same signature: the assembled bytes might still parse
(the segment format is self-describing per block), so the failure surfaces later
as missing or duplicated records rather than as a download error.

**4. Nothing tests it.** The oracle's client tier drives the real client through
`planBackfill → getSegment/getBlock → cutover`
(`internal/oracle/client_observer_test.go`), but compaction in that harness runs
at explicit phase boundaries with `CompactionInterval: time.Hour` and
`CompactionTombstoneCap: 1` (`internal/oracle/harness_test.go:274-275`) — passes
are driven deliberately between phases, not concurrently with an in-flight
multi-part download. And §4.1 of `specs/notes/2026-06-20-oracle-report.md`
records that the client tier's *only* assertion is `CheckCompacted` on the
client's own output, which "returns `nil` on an empty or sparse slice" and would
pass a client that "drops half the archive's records, skips entire
DIDs/collections, or serves stale `RecordCBOR` payloads." A spliced download
producing a *subset* of records is squarely inside that blind spot.

## What "splice" would look like concretely

Assembled bytes containing block ranges from generation A (pre-compaction, with
superseded rows still present) followed by block ranges from generation B
(post-compaction, rows dropped, offsets shifted). Two distinguishable outcomes:

- **Detectable:** the assembled file's sealed footer/block-index no longer agrees
  with its byte content — `segment.Open` / `VerifySealedMetadata` /
  `checkSegmentStructure` (`internal/oracle/segments.go:143-204`) reject it. Bad,
  but loud.
- **Undetectable at the file level:** compaction "preserves block topology and
  historical sequence envelopes" by design
  (`specs/notes/2026-06-12-compaction-cache-invalidation-design.md`, Non-goals:
  "No block repacking"). If topology is preserved, a splice at a block boundary
  can produce a *structurally valid* segment whose contents are a mix — which is
  the #168 disease one layer up (a CAR truncation on a block boundary is
  "indistinguishable, at the framing layer, from a complete smaller CAR"). This
  is the dangerous outcome and the reason the property must check the checksum,
  not just parseability.

## How to check it, with zero SUT changes

**Agreed shape (Q21): a thin driver issuing two ranged requests with
`If-Range: <etag>` around a forced compaction.** Two requests are the minimum
stitch, so this works at any segment size and needs neither enlarged harness
segments nor an upstream change.

1. `listSegments` → pick a sealed index; record `checksum` and `sizeBytes`.
   (Prefer the largest, but size is no longer load-bearing.)
2. Fetch part 0 with `Range: bytes=0-(P-1)`; record the response `ETag` = `E`,
   status (expect 206), and the `Content-Range` total.
3. Force a compaction pass to land between the requests — see "Reachability"
   below.
4. Fetch the remainder with `Range` + `If-Range: E`. Exactly three outcomes are
   permitted, and the third is the violation:
   - **206 with `ETag == E`** — the generation did not change; the two parts
     belong together.
   - **200 (full body), any ETag** — the generation changed and `ServeContent`
     correctly ignored the `Range`. **Discard the partial and restart from
     step 2.** This is the correct behaviour and is the reachability event
     (formerly `segment-generation-changes-under-active-download`).
   - **206 with `ETag != E`** — a 206 crossing generations. **This is the
     violation**, and it is the sharpest single statement of the property:
     *never a 206 crossing generations.*
5. When every part came back 206 under one `E`: concatenate, then compute the
   segment's own header checksum from the assembled bytes with
   `segment.ReadSealedHeader` — the same function the server used at
   `getsegment.go:71` — and assert it equals `E`. Exact, not approximate.

**Assertions.**

- `Always("a ranged getSegment response is never a 206 whose ETag differs from
  the If-Range ETag it was issued under", …)` — the server-side range contract,
  the new headline.
- `Always("a ranged getSegment download assembled from parts that all validated
  against one ETag has that ETag's checksum", …)` — the original assembly check,
  now the corroborating clause. `Always` rather than `AlwaysOrUnreachable`
  because the workload always performs at least one ranged download per pass, so
  "never encountered" would itself be a harness bug worth failing on.
- `Sometimes("a segment's generation changed under an active ranged download —
  a part came back 200, or with an ETag differing from part 0's")` — **merged in
  from `segment-generation-changes-under-active-download`, and mandatory.**
  Without it both `Always` clauses pass vacuously, since neither can fail on a
  run where no generation ever changed mid-download.

## Segment sizing — and why it no longer matters (Q21)

`segmentPartSize = 16 << 20` (`internal/client/segmentfetch.go:44`). It seeds a
`Downloader.segPartSize` field (`downloader.go:66`, set at `:92`) that *is*
mutable — but only from inside the package, and the sole writer is
`segmentfetch_test.go:42`. The public API exposes `WithSegmentStripes` only. So
it is **not configurable by any external caller, including an in-module
workload**: unexported field, no setter.

**Enlarging harness segments to force real multi-part downloads is impossible,
confirmed.** The steady-state writer is given no `MaxSegmentBytes` at all
(`internal/ingest/orchestrator/steady.go:56-84` constructs `live.Config` without
it → `defaultMaxSegmentBytes = 256 << 20`). `BootstrapLiveMaxSegmentBytes` exists
on `jetstreamd.Options` (`internal/jetstreamd/options.go:63`) but has **no CLI
flag or env var** — `cmd/jetstream` never sets it; only the oracle harness uses
it programmatically. `--max-events-per-block` does not exist as a flag, and
events-per-block controls block granularity rather than seal size. Harness seals
are driven by the compaction force-rotate, so exceeding 16 MiB compressed per
interval would need sustained ~10⁵ events between passes under CPU throttling —
starving every other property to feed one.

Consequence for the *real* client: with KB–MB harness segments the whole file
arrives in the probe, so `fetchPart`, `fetchRemainderResumable`,
`errSegmentGenerationChanged` and the `maxGenerationAttempts = 2` loop
(`segmentfetch.go:54-58`) are **dead code in the run**. That is acceptable
because those arms already have unit coverage. The thin driver's own HTTP client
supplies the multi-part stitch instead.

**Optional upstream ask, not taken.** A ~5-LOC `SetSegmentPartSize` mirroring the
existing `SetSegmentStripes` would let the real client's generation-retry arms be
exercised under fault injection rather than staying dead code. Recorded here in
case the client-side arms later matter; the property does not depend on it.

## Reachability — what supplies the mid-download rename

Two independent sources, and the second was previously missing from this file:

1. **Compaction.** `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` plus a low
   `JETSTREAM_COMPACTION_INTERVAL` (~20s, matching Profile B) makes rewrites
   frequent; the pass also force-rotates the steady writer at its top
   (`internal/ingest/orchestrator/compact_deletes.go:56-60`), which is the only
   thing sealing segments in the harness at all.
2. **Operator timestamp import (Q4).** An import `segment.Patch` changes a sealed
   segment's generation — new header checksum, new ETag, same index — **while
   `jetstream_compaction_segments_rewritten_total` stays flat.** So this file's
   previous "requires a compaction rename" premise is **incomplete**, and a
   workload attributing every ETag change to compaction will mis-attribute during
   an import. `import-patch-is-a-generation-change-source` owns that signal and
   pairs `import_segments_patched_total` with the flat compaction counter.

## Antithesis-specific value

This property cannot fail without a specific timing coincidence — a compaction
rename must land between two of the workload's part requests — and it cannot be
provoked reliably by any means available to a `go test` harness, because on a
local disk the whole download is one `sendfile(2)`
(`getsegment.go:84-86`). Antithesis supplies exactly the missing ingredient
three different ways:

- **network latency/congestion** between workload and jetstream stretches each
  part request into the window where a rewrite can land;
- **node throttling** on the jetstream container slows the rename→manifest-refresh
  sequence *and* the serve, and independently varies which one wins;
- **a network fault mid-download** forces the resume path (`Range` + `If-Range`)
  instead of the happy path, which is the only path where splicing is possible
  at all.

None of these require faults beyond the always-on defaults — confirmed by Q1,
which establishes that the default fault set (network faults, congestion,
partitions, node hang, CPU throttling) is enabled. The property does not depend
on node termination, which is in any case DIY from an `anytime_` command rather
than a platform fault.

## Where it runs (topology)

Per Q6: the **thin client-driver** container. It is a serve-path property judged
entirely against **server-advertised state** — `listSegments` output, ETags,
`Content-Range`, HTTP status — with no world ground truth, which is exactly the
vantage point that container is defined by, and it is one of the three
properties the Q6 resolution names as the reason the container exists. Faults
must be able to hit the client↔jetstream link independently of the
upstream↔jetstream link; merging this into the privileged container would make
those the same link. There is no `/_oracle` control plane.

## Open questions and what changes on the answer

- **Can `http.ServeContent` honour a `Range` when `If-Range` carries a stale
  strong ETag but the modtime happens to match?** Go's implementation checks
  `If-Range` against the ETag when the header looks like an entity-tag and
  against the modtime when it looks like an HTTP-date. If a client (or an
  intermediary) ever sends a date-form `If-Range`, the ETag protection is
  bypassed and only mtime granularity (1s on many filesystems) stands between a
  resume and a splice. If that is reachable, the property's failure mode is real
  and the fix is server-side (reject date-form `If-Range` on getSegment); if it
  is not reachable, the guarantee is stronger than stated and the property
  becomes a cheap regression guard.
- **Does compaction preserve block *offsets*, or only block topology?** The
  design note says topology and seq envelopes are preserved and blocks are not
  repacked. If byte offsets are also preserved, a splice at a block boundary
  yields a structurally valid mixed file (the dangerous case). If offsets shift
  (rows dropped ⇒ smaller blocks), a splice yields a structurally invalid file
  (the loud case). This decides whether the checksum comparison in step 4 is
  load-bearing or merely belt-and-braces — and therefore how severe a violation
  would be.
- ~~**Is `partSize` in `internal/client/segmentfetch.go` small enough that a real
  client's downloads are multi-part at production segment sizes?**~~
  **Answered by Q21, and the question is no longer load-bearing.** Verified:
  `segmentPartSize = 16 << 20` (`segmentfetch.go:44`), so at ~256–280 MB
  production segments every real download is multi-part and the exposure is
  broad *in production* — but in the harness segments are KB–MB and the real
  client never multi-parts, and segments **cannot be enlarged** (see "Segment
  sizing"). The reframe removes the dependency: the driver's own two-request
  stitch tests the server-side range contract at any size. What is genuinely
  forgone is coverage of `maxGenerationAttempts = 2` and the client's retry arms,
  which stay dead code in the run and already have unit coverage.
- **New (from Q4).** Should the workload distinguish a compaction-driven ETag
  change from an import-driven one? An import `Patch` produces a generation
  change with the compaction rewrite counter flat, so "restart from step 2" is
  correct either way but the `Sometimes` clause's attribution is not. Cheapest
  answer: scope this property's runs to import-free windows and let
  `import-patch-is-a-generation-change-source` own the import-attributed signal.
  Decide at implementation time. `(partial: mechanism confirmed in Q4; the
  harness's import scheduling relative to this property's passes is unplanned)`

## Files

- `internal/xrpcapi/getsegment.go:48-91` — the whole serve path and the comment
  making the claim
- `internal/xrpcapi/checksum.go` — `checksumHex`, "the single source of truth for
  the wire representation"
- `internal/xrpcapi/listsegments.go:46-63` — advertised per-index checksum/size
- `internal/client/segmentfetch.go` — the client-side part assembly, `If-Range`
  bookkeeping, `errSegmentGenerationChanged`
- `internal/oracle/segments.go:130-204` — `segment.Open`,
  `VerifySealedMetadata`, `checkSegmentStructure` (the reusable structural
  validator for an assembled file)
- `specs/invariants.md` — "Sealed segments are immutable" (bytes in a file, not
  the index)
- `specs/notes/2026-06-12-compaction-cache-invalidation-design.md` — rename
  semantics, "No block repacking", the "Operational notes" ETag claim
- `specs/notes/2026-06-20-oracle-report.md` §4.1 — why the client tier would not
  catch a subset-producing splice
- `internal/client/segmentfetch_test.go:42` — the in-package `segPartSize`
  writer; the reason the client-side splice arms are *not* the coverage gap
- `internal/ingest/orchestrator/steady.go:56-84` — the steady writer's
  `live.Config`, which sets no `MaxSegmentBytes`
- `internal/jetstreamd/options.go:63` — `BootstrapLiveMaxSegmentBytes`, which has
  no flag or env var

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q21, Q6, Q1, Q4)

- Examined: `open-questions.md` Q21 (partSize / exposure breadth), Q6
  (topology), Q1 (faults), Q4 (import in scope); verified in code
  `internal/client/segmentfetch.go:40-58` (`segmentPartSize = 16 << 20`,
  `maxGenerationAttempts = 2`), `internal/client/downloader.go:66,92`
  (`segPartSize` field, unexported, seeded from the constant),
  `internal/client/segmentfetch_test.go:42` (the sole writer),
  `internal/xrpcapi/getsegment.go:65-89` (fd-derived strong ETag at `:81`,
  `http.ServeContent` at `:89`), `internal/ingest/orchestrator/steady.go:56-84`,
  `internal/jetstreamd/options.go:63`.
- Found (Q21): the constant is real and the field is settable **only
  in-package**, so no external caller — including an in-module workload — can
  change it. Harness segments cannot be enlarged: the steady writer gets no
  `MaxSegmentBytes`, `BootstrapLiveMaxSegmentBytes` has no flag, and
  `--max-events-per-block` does not exist.
- Found (Q21, the reframe): the client-side splice logic already has unit
  coverage; the uncovered half is the **server-side range contract**. New shape:
  two ranged requests with `If-Range: <etag>` around a forced compaction,
  asserting 206-with-same-ETag or a full 200 on generation change, **never a 206
  crossing generations** — valid at any segment size.
- Found (Q6): the property runs in the thin client driver against
  server-advertised state only, and is one of the three named as the reason that
  container is kept separate.
- Found (Q1): the default fault set covers everything needed; node termination
  is DIY and unnecessary here.
- Found (Q4): an import `Patch` is a second generation-change source that leaves
  `compaction_segments_rewritten_total` flat, so this file's "requires a
  compaction rename" premise was incomplete.
- Not found: any repo test that drives a compaction concurrently with an
  in-flight multi-part download (unchanged); any public setter for the part size.
- Conclusion: the property's headline assertion is restated as the server-side
  range contract; the reachability `Sometimes` from
  `segment-generation-changes-under-active-download` is folded in and made
  mandatory; a "Segment sizing" section records why enlargement is impossible and
  the ~5-LOC `SetSegmentPartSize` ask is recorded as not-taken; the partSize open
  question is retired and one import-attribution question added.
