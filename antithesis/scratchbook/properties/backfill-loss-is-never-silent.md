# backfill-loss-is-never-silent

## What led here

Reading the download pipeline's error contract against the public API's error
contract, they do not compose into "no silent loss."

`internal/client/downloader.go:107-127` (the `EntryResult` doc) and
`:335-376` (`frameBlocks`):

> "A fetch error is dispatched in order and **stops this entry**: the remaining
> futures are drained without dispatching."

and `Download`'s doc at `:173-178`:

> "per-block download/decode failures are reported through `EntryResult.Err` in
> order (not returned), so one bad block does not abort the backfill — the good
> prefix of that entry's blocks is emitted, then the error, then the entry stops
> and **the next entry continues**."

Meanwhile `internal/client/engine.go:470-522` (`sweepSealedArchive`) advances
`cursor = plan.PlannedThroughSeq` and returns the pinned `sealedTip`
**regardless of whether any entry errored**, and `runBackfillThenLive` then cuts
over to live at `max(sealedTip, cursor)` (`engine.go:618`). Nothing re-plans or
re-fetches the failed entry's tail.

So: a per-block fetch failure that survives the retry budget
(`internal/client/segmentfetch.go:336-357`, `:406-427`, bounded by
`WithMaxDownloadAttempts`) produces a **permanent hole** in the emitted stream
for blocks `k..N` of that segment, the sweep completes "successfully," and the
only trace is a recoverable error yielded to the consumer.

And the public API actively invites ignoring it — `specs/client.md` §"Public Go
API": "Recoverable errors are yielded with iteration continuing; terminal
failures satisfy `errors.Is(err, ErrFatal)`." The repo's own oracle used to do
exactly the wrong thing here and it was filed as a bug: issue **#102**, whose fix
comment still sits in `internal/oracle/client_observer_test.go:112-118` —

> "Count them rather than swallowing: a silent `continue` let a run where every
> `getSegment`/`getBlock` errored satisfy a coarse high-water guard with an
> incomplete window (issue #102)."

That is the shape of the property: **loss is allowed; silent loss is not.**

## The exact invariant

Run the real client (`jetstream.Subscribe` / `cmd/client subscribe`) over a
bounded, pinned window. Let `E` = the set of retained events in that window
(established differentially by an unfiltered reference `/subscribe-v2` subscriber
as in `v2-replay-covers-retained-events`, restricted to the immortal marker kinds
plus non-superseded create/update). Let `D` = what the client emitted, and `X` =
the count of errors the client yielded to the consumer.

**`E` is server-advertised state, deliberately.** Per Q6 this property runs in
the thin client-driver container, which has no access to world ground truth; the
reference subscriber *is* the oracle. That restriction is what makes the
container freely faultable, which is the whole point (see "Where it runs" below).

**Always:** `E \ D` non-empty ⟹ `X >= 1`.

Equivalently: if the client yielded **zero** errors, its emitted stream must
cover `E` completely. That is the assertion to write — it is a clean implication
with no fold ambiguity, and it is exactly the guard #102 added, generalized to
hold under injected faults.

Paired anti-vacuity: `Sometimes("a recoverable block/segment download error
occurred and the emitted stream was still complete")` — this proves the retry
budget sometimes rescues the entry, which is what stops the `Always` above from
being trivially satisfiable by "errors always happen, so the implication is
always vacuous."

Second paired liveness (needs `ANTITHESIS_STOP_FAULTS`): after a quiet period, a
fresh client run over the same pinned window must emit a complete `E`. If loss
persists with faults off, the archive itself lost the rows and this stops being a
client-path property.

## Why this is the right property rather than "backfill never loses rows"

"Never loses rows" is false by construction — the design deliberately trades
completeness for progress on a bad block. The testable guarantee is
*observability of the loss*. The failure modes this catches are:

- a fetch error path that returns a nil error alongside a short/empty frame;
- an entry-stop path that swallows the error instead of dispatching it (e.g.
  `frameBlocks`'s `failed` latch at `downloader.go:349-360` dispatches the first
  error then `continue`s the rest — if the *first* future's error were lost, the
  whole tail vanishes silently);
- the reassembler consuming a seq without emitting
  (`decodeResult.emit == false`, `downloader.go:147-154`) for a result that
  *should* have emitted;
- a regression of **#259** (validated defect, closed 2026-07-07, fixed by
  `57c6b01`): `decodeFrame` used to return one error for the **entire block** when
  a single selected row failed semantic record decode. Discriminating evidence that
  it was a client blast-radius bug and not jetstream corruption: "the same raw
  block bytes are present in both Jetstream's served segment block **and a fresh
  `com.atproto.sync.getRepo` CAR from the user's PDS**. That rules out Jetstream
  segment corruption for this case." (Trigger was real upstream data:
  `did:plc:74rmtmjzrm2rgfhojlk7cfkn` rkey `3mcvk4qrlik2z`, `cbor: text string
  contains invalid UTF-8`.) Today `internal/client/downloader.go:669-714` keeps the
  asymmetry deliberately: a `segment.DecodeBlockFrame` failure is still
  block-scope (`return nil, ...` at `:670-673`), while per-row semantic failures
  accumulate (`decodeErrs = append(...); continue` at `:705-706`) and are returned
  as `errors.Join(decodeErrs...)` **alongside** the surviving rows (`:710-713`);
  `runDecodeWorker` sets `res.emit = len(events) > 0 || res.err != nil`
  (`:592`). **Two live bypasses:** (i) the `len(out) == 0` branch (`:710-711`)
  returns `nil, joined` — a block where *every* selected row is malformed is
  indistinguishable at the `EntryResult` level from a structural block failure, so
  the count-based error budget cannot tell "we lost one row" from "we lost the
  block"; (ii) the **live tail is a separate decoder** (`internal/client/livedecode.go`,
  not `decodeFrame`) and the same class recurred there *after* #259 closed, fixed
  by `29da681` ("classify atmos DropError as verify-queue loss, not decode
  error"). So the property must be asserted over the **whole** emitted stream,
  archive and live, not just backfill.
- the fast path: `backfillEmitFunc` (`engine.go:425-446`) only calls `bf.Emit`
  when `res.Payload != nil` and only routes `res.Err` through the batcher — a
  result with a nil payload *and* a nil error is dropped with no trace. Whether
  that state is constructible is an open question below.

## What goes wrong if violated

The consumer's persisted `LastCursor` advances past rows it never received, and
because cursors are the only resume coordinate, those rows are unreachable
forever without a full re-backfill the consumer has no reason to run. This is the
`specs/notes/2026-06-20-oracle-report.md` §10 nightmare — "the most likely bug to
slip through today is a serving/client-path data-loss bug."

## Timing windows and subtle interactions

- Antithesis network faults between the **client container** and the
  **jetstream container** are the primary driver, and note the oracle explicitly
  does *not* cover this direction today: `client_observer_test.go:150-156` says
  "the swarm faults target the upstream relay->jetstream path, not the
  client->jetstream path, so the client should see none even under swarm." So the
  error budget assertion as written in-repo is `== 0`; under Antithesis it must be
  reframed as the implication above. **This is the single biggest reuse
  adaptation needed.** Q6 makes the direction *structurally* available: faults are
  container-level, so had the workload been merged into the simulator container
  the client↔jetstream link and the upstream↔jetstream link would be the **same
  link** and the two fault directions indistinguishable. The third thin-client
  container exists precisely so this property (named in the Q6 resolution as one
  of the three it protects) keeps a distinct fault domain.
- **Q1: the default fault set is enabled**, so congestion, loss, reorder,
  partition, node hang and CPU throttling — everything this property needs — are
  available with no tenant change. Node termination is not in the default set but
  is DIY from an `anytime_` command; this property does not require it.
- Congestion (reorder + loss) is more interesting than a clean partition: it
  drives partial reads, `Content-Range` mismatches
  (`segmentfetch.go:640-670`), and ETag-mismatch generation restarts
  (`segmentfetch.go:301-305`, `:369-371`) rather than a clean connection refusal.
- `maxGenerationAttempts = 2` (`segmentfetch.go:54-58`): two compaction swaps
  during one segment download surface the entry as an error. Drive compaction
  aggressively (small `--compaction-interval`, small
  `--compaction-tombstone-cap`) while a large segment download is in flight and
  this fires.
- `WithMaxDownloadAttempts(1)` is documented as "one attempt, no retries"
  (`segmentfetch.go:91-95`, `:240-246`) and the resumable single-stream path is
  "not resumed" at 1. Running one workload variant at `attempts=1` makes the loss
  path *easy* to reach, which is what you want for testing the implication's
  right-hand side. Running the default makes the `Sometimes` reachable.
- `--segment-stripes 1` vs default 8 select genuinely different fetch code
  (`segmentfetch.go`, resumable single stream vs parallel parts). Both need
  coverage; the striped path has the ETag-consistency logic, the single-stream
  path has the resume-budget-refund logic (`:280-281`).

## Where it runs (topology)

Per Q6: three containers — jetstream (SUT), a **merged sim + oracle workload**
(world by Go pointer, no `/_oracle` HTTP control plane; that design is deleted),
and a **thin client driver**. This property is one of the three the Q6 resolution
names as the reason the third container exists. It runs there, checks only
server-advertised state, and must **never** be moved into the privileged
container — doing so would collapse the two fault directions into one and
re-inherit exactly the gap `client_observer_test.go:150-156` admits to.

Two consequences: the privileged container must never be killed (it holds the
world), and `/metrics` polling is nominally the privileged container's job, so
the server-side attribution below (5xx vs. transport fault) either crosses that
boundary or the thin driver scrapes `/metrics` itself. Prefer the latter —
`/metrics` is server-advertised state, so it does not violate the vantage-point
rule.

## Instrumentation notes

**Client-side assertions are free (Q2), and this property is the clearest
beneficiary.** The SDK is approved behind a paradedb-style `internal/dst`
build-tag wrapper, and separately verified: `go list -deps ./cmd/jetstream`
shows the production binary does **not** depend on `internal/client` (re-run at
this commit: `grep -c internal/client` over that output returns **0**). So both
additions below live in code that is never linked into the SUT image, and cost
nothing there regardless of how the SUT-side SDK question had gone.

Mostly workload-side (the client is the thing under test and it already reports
errors through the public iterator). Two client-side additions pay for
themselves:

- `Reachable("backfill entry stopped early after a block fetch error")` at
  `internal/client/downloader.go:366` — confirms the loss path is actually being
  exercised rather than the run being a clean-network no-op.
- `Unreachable("plan result emitted neither payload nor error")` in
  `backfillEmitFunc`'s fast path (`internal/client/engine.go:425-441`) — see the
  open question.
- On the server side, `xrpcapi` already has `h.metrics.observeServe(result, ...)`
  with `resultError` / `resultNotFound` labels (`internal/xrpcapi/getblock.go:43-55`);
  scraping `/metrics` on the debug listener lets the workload attribute a client
  error to a server-side 5xx vs. a transport fault.

## Open Questions

- Can an `EntryResult` reach `backfillEmitFunc`'s fast path with `Payload == nil`
  **and** `Err == nil`? `downloader.go:147-154` documents `emit: false` for "a
  wholly filtered/suppressed block (no events, no error)" and says the
  reassembler "still consumes its seq to keep the space dense but calls no emit"
  — so a fully-filtered block correctly emits nothing. But if a *transform*
  returns nil for a non-empty block, the fast path drops it with no error. If
  reachable, that is a silent-loss path the implication above catches only if the
  workload can distinguish it; if unreachable, an `Unreachable` assertion
  documents it cheaply. `(partial: filtered-block case confirmed benign;
  nil-transform-output case not traced)`
- Does the `xrpc.Client` retry policy retry on a **truncated 200** (short body)
  or only on transport errors and 5xx? `segmentfetch.go:328` and `:397` mention
  "short body reads retry with the same budget" for the whole-segment paths, but
  block fetches go through `jetstream.JetstreamGetBlock` on the atmos xrpc
  client. If a truncated block frame surfaces as a decode error rather than a
  retryable fetch error, one truncated response permanently loses a block's rows
  — and `segment.ReadBlockFrame` failing is exactly what
  `downloader.go:324-327` turns into an entry-stopping error.
- **New (from Q4).** `import-patch-is-a-generation-change-source` is now in
  scope, and it corrects a premise shared with the download properties: an
  operator timestamp import's `segment.Patch` changes a sealed segment's
  generation (new header checksum, new ETag, same index) **while
  `jetstream_compaction_segments_rewritten_total` stays flat**. A workload that
  attributes every mid-download ETag change to compaction will mis-attribute
  during an import. Only matters if an import runs concurrently with a sweep;
  decide whether this property's runs are import-free windows or whether the
  attribution has to consult `import_segments_patched_total` too.
- None beyond the above. (A further candidate — "can retention delete a sealed
  segment inside the pinned `beforeSeq` window and silently empty a plan page?" —
  was investigated and ruled out; see the log.)

### Investigation Log

#### Can retention prune a sealed segment mid-pagination, emptying a plan page with no error?

- Examined: `grep -rn "retention|os.Remove|fs.Remove" --include=*.go internal
  segment cmd`; `internal/ingest/orchestrator/compact_deletes.go:640-670`;
  `docs/README.md` §3.3; `cmd/jetstream/main.go` flag list;
  `internal/manifest/manifest.go:670-686` (`OnSegmentSealed` /
  `OnSegmentCompacted`).
- Found: the only `Remove` on the segments path is
  `removeStaleCompactionTempsFS`, which deletes `*.jss.tmp` leftovers from a
  crashed rewrite — never a live sealed segment. There is no `--retention` /
  `--max-age` flag and no pruner. `--subscribe-read-log-retention-bytes`
  (`cmd/jetstream/main.go:328`) bounds the **in-memory** readable log only.
  Compaction is rewrite-in-place-by-rename and `docs/README.md` §3.3 states
  rewrites "preserve block topology and historical seq/witnessed-at envelopes,"
  with all-dropped blocks retained as `event_count=0`.
- Not found: any code path that shrinks `Manifest.segments`.
- Conclusion: ruled out. A pinned `(afterSeq, sealedTip]` window stays
  plannable for the life of the process, so an empty page inside the window is
  itself a bug signal rather than expected behavior. Question dropped from the
  list.

#### What the 2026-08-02 maintainer interview settled here (Q6, Q2, Q1, Q4)

- Examined: `open-questions.md` Q6 (topology), Q2 (SDK), Q1 (faults), Q4 (import
  in scope); re-verified `go list -deps ./cmd/jetstream` at commit `effb81c`.
- Found (Q6): the simulator and the oracle workload merge into **one** container
  with ground truth held by Go pointer; the `/_oracle` HTTP control plane is
  **deleted**, so nothing in this property may reference it. A **third thin
  client-driver container** is retained specifically because faults are
  container-level and merging the workload into the simulator would make the
  client↔jetstream and upstream↔jetstream links the same link. The Q6 resolution
  names this property as one of the three that motivated keeping it.
- Found (Q2): SDK approved behind an `internal/dst` build-tag wrapper. Verified
  independently that the production binary does not depend on `internal/client`
  (`go list -deps ./cmd/jetstream` → zero `internal/client` entries), so the
  `Reachable` at `downloader.go:366` and the `Unreachable` in
  `backfillEmitFunc` are free.
- Found (Q1): the default fault set is on — congestion, partition, node hang,
  CPU throttle — which covers everything this property drives. Node termination
  is DIY from an `anytime_` command and is not needed here. Clock faults are
  punted and are irrelevant to this property.
- Found (Q4): the timestamp import is in scope, and its `Patch` is a
  generation-change source that leaves the compaction rewrite counter flat —
  recorded above as a new open question about ETag-change attribution.
- Not found: any surviving justification for the in-repo `downloadErrs == 0`
  form of the check under Antithesis; the implication reframe stands.
- Conclusion: no clause changed. Container placement pinned to the thin client
  driver with an explicit "must not move" note; instrumentation re-labelled
  client-side and free; the fault-availability caveat removed; one new open
  question added for import-driven generation changes.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
