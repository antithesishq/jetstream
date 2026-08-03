# segment-generation-changes-under-active-download

> **MERGED — not a standalone property.** This entry is folded into
> [`ranged-download-never-splices-generations`](./ranged-download-never-splices-generations.md)
> (by evaluation, confirmed at the 2026-08-02 interview). It survives there as
> that property's **mandatory anti-vacuity `Sometimes`**:
>
> `Sometimes("a segment's generation changed under an active ranged download — a
> part came back 200, or with an ETag differing from part 0's")`
>
> Nothing here is a separate assertion any more; this file is kept as the
> evidence and reasoning behind that clause. Implement it from the merged file.
>
> **Q21 also reframed the pair.** The subject is now the **server-side range
> contract** (`getSegment`'s fd-derived strong ETag +
> `http.ServeContent`'s `If-Range` handling, `internal/xrpcapi/getsegment.go:65-89`),
> not the client's part-assembly loop — that loop already has unit coverage
> (`internal/client/segmentfetch_test.go:42` sets `segPartSize` directly). The
> reachability observation below is unchanged by the reframe, because it was
> always stated on the wire; what changes is that the driver issues **two** ranged
> requests around a forced compaction rather than needing a genuinely multi-part
> download, so it works at any segment size.

Reachability / anti-vacuity property. Closes the "a segment sealed mid-replay" /
"a replay spanned a compaction pass" pair from
`specs/notes/2026-06-20-oracle-report.md:218` (§8.3), on the **archive-download**
surface (XRPC `getSegment`) rather than the websocket surface.

## What led to identifying this

Reading `internal/client/segmentfetch.go` top to bottom. The client already
implements a full multi-part resumable ranged download with generation
detection, and the code *names* the exact state this property asserts is
reached:

- `segmentfetch.go:23` — "mid-stream failure resumes with Range+If-Range from
  the last byte received"
- `segmentfetch.go:36-37` — "The server's getSegment serves via
  `http.ServeContent`, so Range, If-Range, and a strong per-generation ETag are
  already part of the contract"
- `segmentfetch.go:55` — "swaps the file's generation mid-download (detected via
  If-Range → 200)"
- `segmentfetch.go:66` — `errSegmentGenerationChanged` "signals that the
  segment's ETag changed between …"
- `segmentfetch.go:121` — `fmt.Errorf("%w after %d attempts (compaction
  churn?)", lastErr, maxGenerationAttempts)`

So there is a whole retry loop, a sentinel error, and a bounded attempt budget
(`maxGenerationAttempts`) built specifically for "a compaction rewrite landed
while I was downloading this segment." **Nothing in the repo proves that loop
has ever executed.** There is no test named for it in
`internal/client/segmentfetch_test.go`'s neighbourhood that drives a real
concurrent compaction, and the oracle's client tier
(`internal/oracle/client_observer_test.go`) runs the client against a
single-threaded lifecycle where compaction is triggered at explicit phase
boundaries, not concurrently with a download.

That matters twice over:

1. **Vacuity.** `maxGenerationAttempts` is a *liveness cliff*: exhausting it
   fails the download. If the loop never runs in testing, the budget's
   sufficiency is unmeasured. The oracle report's §10 already flags the
   structurally identical problem one layer up — the swarm fault schedule "sits
   at exactly the retry ceiling … with **zero margin** and **no assertion**".
   Same disease, different budget.
2. **The bug class is live history.** #132 observed a **126 GB** active segment
   because rotation's guard mixed a size term with pipeline-depth terms and
   effectively never fired. #190 dropped a whole ~256 MB sealed segment per
   catching-up subscriber at the rotation seam, and its root note is the
   general form of this property's concern: *"the lossy composite state … never
   exists at any single instant; the walker only observes it by stitching
   together readings taken at two different times."* A multi-part ranged
   download is *definitionally* a stitch across time.

## What "generation changed" means concretely

Compaction rewrites a sealed segment **in place at the same index**: write a
sealed temp file, then rename over the original path
(`specs/notes/2026-06-12-compaction-cache-invalidation-design.md` "Summary";
`specs/invariants.md` "Sealed segments are immutable" — immutable *bytes in a
given file*, but the *path/index* is re-pointed). Consequences visible from
outside:

- `getSegment`'s strong ETag is `checksumHex(hdr.Checksum)` read from the fd it
  actually serves (`internal/xrpcapi/getsegment.go:71-81`), not from the
  manifest. So the ETag is per-generation.
- `listSegments` reports `checksum` for the same index from the manifest entry
  (`internal/xrpcapi/listsegments.go:54`), via the same `checksumHex`
  (`internal/xrpcapi/checksum.go` — "This is the single source of truth for the
  wire representation").
- Therefore: **two `getSegment` requests for the same index returning two
  different ETags is a rewrite, observable with nothing but an HTTP client.**

## Why it is checkable with zero SUT changes

The workload issues its own ranged `getSegment` requests and reads the ETags —
it does not need the SUT to tell it anything. Concretely:

1. `GET /xrpc/network.bsky.jetstream.listSegments` → pick an index with a large
   `sizeBytes`.
2. `GET /xrpc/network.bsky.jetstream.getSegment?name=…` with
   `Range: bytes=0-<partSize-1>` → record the `ETag` (call it `E0`) and
   `Content-Range` total.
3. Continue fetching subsequent parts with `Range` + `If-Range: E0`.
4. If any part comes back **200** (full body) instead of **206**, or with an
   ETag ≠ `E0`, the generation changed under the download. That is the state.

`http.ServeContent` (driven at `getsegment.go:89`) implements the If-Range
semantics that make step 4 sound: a non-matching `If-Range` causes the Range to
be ignored and the full entity served with 200.

The state is made reachable by the same two config levers as the cold-read
property — `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` and a low
`JETSTREAM_COMPACTION_INTERVAL` (~20s, matching Q17's Profile B; the pass also
force-rotates the steady writer at its top,
`internal/ingest/orchestrator/compact_deletes.go:56-60`, which is the only thing
sealing segments in the harness) — plus a *small* `partSize` **on the driver's
own HTTP client**, which is where the reframe matters: the real client's
`segPartSize` is not settable from outside the package
(`internal/client/downloader.go:66,92`; sole writer
`internal/client/segmentfetch_test.go:42`), and harness segments cannot be
enlarged, so the multi-part stitch has to be the driver's. Two requests suffice.
Add Antithesis network latency/congestion and node throttling to stretch each
round trip.

**Second generation-change source, added by Q4:** an operator timestamp import's
`segment.Patch` also changes a sealed segment's generation — new header
checksum, new ETag, same index — **while
`jetstream_compaction_segments_rewritten_total` stays flat**. So "a compaction
rename landed under my download" is not the only way to reach this state, and a
workload that attributes every ETag change to compaction will mis-attribute
during an import.

## Antithesis-specific value

This is a two-events-must-overlap-in-time property, which is the single thing
Antithesis is better at than any seed sweep. Under `go test` on a fast machine
the whole segment download completes in one syscall's worth of `sendfile(2)`
(`getsegment.go:84-86` notes ServeContent "triggers sendfile(2)"), so the window
is effectively zero. Under Antithesis:

- baseline latency + congestion turn each part fetch into tens or hundreds of ms;
- node throttling on the jetstream container slows the compaction rewrite *and*
  the serve, changing which one wins;
- a network fault between workload and jetstream mid-download forces the exact
  resume path (`Range` + `If-Range`) the property targets, rather than the
  happy path.

No fault type beyond the always-on defaults is required — confirmed by Q1, which
establishes that the default fault set (network faults, congestion, partitions,
node hang, CPU throttling) is enabled. Node termination is not in the default set
and is DIY from an `anytime_` command, but nothing here needs it.

## Where it runs (topology)

Per Q6: the **thin client-driver** container, alongside the merged property. The
observation is pure server-advertised state — HTTP status, `ETag`,
`Content-Range` — so it respects that container's vantage-point rule, and the
client↔jetstream link must be its own fault domain for the mid-download fault to
mean anything. No `/_oracle` control plane is involved.

## What goes wrong if the state is never reached

`maxGenerationAttempts` and the whole `fetchSegmentGeneration` /
`errSegmentGenerationChanged` machinery in `internal/client/segmentfetch.go`
remain dead code in every test lane. A regression that makes generation
detection stop working — e.g. a change that moves the ETag back to the manifest
value, which `getsegment.go:65-68` explicitly warns against — would be invisible.
The companion safety property (`ranged-download-never-splices-generations`)
would pass vacuously, since it can only fail on a run where a generation
actually changed mid-download.

## Open questions and what changes on the answer

All three original questions are answered by Q21. Kept with their answers so the
reasoning is auditable; nothing here is still open.

- ~~**Should the property also assert the SUT-side/client-side loop was
  exercised, not just the wire condition?**~~ **No — Q21 decides against it.**
  The client-side loop is not the coverage gap: its splice logic already has real
  unit coverage, with those tests setting `segPartSize` directly
  (`internal/client/segmentfetch_test.go:42`). The uncovered half is the
  server-side range contract, which is exactly what the wire observation checks.
  So no `jetstream_client_segment_generation_changed_total` counter and no new
  downloader hook — the library's "deliberately minimal public surface"
  (`doc.go:47-50`) is preserved. The client's arms stay dead code in the run and
  that is accepted.
- ~~**What is `maxGenerationAttempts` and `partSize` in the implemented code?**~~
  **Read and verified:** `maxGenerationAttempts = 2` and
  `segmentPartSize = 16 << 20` (`internal/client/segmentfetch.go:44,58`). The
  feared third, liveness-flavoured entry ("a bounded number of concurrent
  rewrites must not permanently fail an archive download") is **not needed for
  this campaign**, because with KB–MB harness segments the whole file arrives in
  the probe and the generation loop never runs at all. It would become live only
  if the optional upstream `SetSegmentPartSize` ask (~5 LOC, mirroring
  `SetSegmentStripes`) were taken — recorded in the merged file as **not taken**.
- ~~**Is `partSize` client-configurable from outside?**~~ **No.** The
  `Downloader.segPartSize` field (`internal/client/downloader.go:66`, seeded at
  `:92`) is unexported with no setter; the public API exposes
  `WithSegmentStripes` and `WithDownloadConcurrency` only. Since the driver uses
  its own HTTP client, this does not matter — which is precisely the reframe's
  point.

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q21, Q6, Q1, Q4)

- Examined: `open-questions.md` Q21 (exposure breadth / reframe), Q6 (topology),
  Q1 (faults), Q4 (import as a generation-change source); verified in code
  `internal/client/segmentfetch.go:40-58`, `internal/client/downloader.go:66,92`,
  `internal/client/segmentfetch_test.go:42`,
  `internal/xrpcapi/getsegment.go:65-89`,
  `internal/ingest/orchestrator/steady.go:56-84`,
  `internal/jetstreamd/options.go:63`,
  `internal/ingest/orchestrator/compact_deletes.go:56-60`.
- Found: the merge into `ranged-download-never-splices-generations` is confirmed,
  and this entry's content survives there as the mandatory anti-vacuity
  `Sometimes`. It is no longer a separate property and no longer carries its own
  assertion.
- Found (Q21): the client-side loop already has unit coverage, so the reframe
  moves the subject to the server-side range contract; the wire observation
  described here is unaffected, but the driver now needs only **two** ranged
  requests around a forced compaction rather than a genuinely multi-part
  download. Harness segments cannot be enlarged, and the part size is not
  externally settable — both verified.
- Found (Q4): an import `Patch` is a second source of the observed state, with
  the compaction rewrite counter flat.
- Found (Q1, Q6): the default fault set suffices; the property runs in the thin
  client driver.
- Not found: any repo test driving a compaction concurrently with an in-flight
  ranged download (unchanged — that gap is what the merged property closes).
- Conclusion: file demoted to a merged-evidence note with a pointer banner; all
  three open questions closed; reachability section updated for the driver-side
  part size, the compaction force-rotate, and the import-driven rename.

## Files

- `internal/client/segmentfetch.go` — the whole generation-aware download loop
  (`errSegmentGenerationChanged`, `fetchSegmentGeneration`, `fetchPart`,
  `probeWithRetry`, `parseContentRange`, `maxGenerationAttempts`)
- `internal/client/downloader.go:68,94` — `partRetryDelay`
- `internal/xrpcapi/getsegment.go:65-89` — fd-derived ETag, ServeContent
- `internal/xrpcapi/checksum.go` — the shared wire checksum rendering
- `internal/xrpcapi/listsegments.go:46-63` — per-index checksum
- `specs/notes/2026-06-12-compaction-cache-invalidation-design.md` — rename
  semantics, "Operational notes" ETag claim
- `specs/notes/2026-06-20-oracle-report.md:218` — the gap this closes
