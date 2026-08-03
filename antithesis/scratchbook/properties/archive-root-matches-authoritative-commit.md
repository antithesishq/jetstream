# archive-root-matches-authoritative-commit — **DROPPED (Q18, 2026-08-02)**

> **This property is dropped from the campaign. Do not implement it.** The file is
> retained for the evidence trail only. `Compare` against
> `GroundTruthFromWorld` was judged sufficient, and dropping this removes the last
> SUT-side additions from the whole plan. See `open-questions.md` Q18.
>
> Everything below the banner is the pre-decision analysis. It is **not** wrong —
> the maintainer's decision does not dispute any of it — but it describes a
> property that will not be built. The two sections that are now actively
> *superseded* are flagged inline: the simulator XRPC prerequisite and the
> `?format=json` question are both moot, and the
> `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS` configuration dependency is
> retracted.

## What the decision removes from the plan

- **The ~50–60 LOC of simulator `com.atproto.sync.getLatestCommit` /
  `getBlocks` handlers are no longer needed anywhere.** They were the last
  remaining SUT-side additions after Q6 deleted the `/_oracle` control plane, so
  the simulator now needs **no new endpoints at all**. Anyone reading
  `deployment-topology.md`'s "still required, unaffected by the merge" note (Q6
  wrote it before Q18 landed) should treat it as superseded.
- **The `?format=json` arm on `/status` is not needed** — it existed only to make
  this property's HTML scrape trustworthy.
- **`JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true` is retracted**, and with it
  the "narrow exception to the do-not-reuse-`.env` advice" caveat. The blanket
  topology rule now stands unqualified.

## What is forgone, stated plainly

The decision does not dispute these; it judges the cost not worth paying.

1. **Different code under test.** `Compare`/`GroundTruthFromWorld` validate the
   *event archive* against the world model. `Verify` exercises `Reconstruct` —
   jetstream folding its own archive into an MST and producing a
   **content-addressed** root — plus DID-doc→PDS authority resolution. A bug where
   every event is archived correctly but *reconstruction* is wrong (fold order,
   tombstone handling, pending-event fold, MST build) is invisible to `Compare`.
2. **Three in-process concurrency seams become unreachable**: the
   `ActiveSegmentPaths`-before-`SelectBlocksForDID` snapshot ordering (whose
   comment names "the spurious-mismatch bug class"), the `PendingEvents` flush
   race, and a compaction rename landing between bloom selection and segment
   open. All three exist only inside the server process; the merged workload
   cannot reproduce them against ground truth.
3. **`repoexport` loses its only coverage.** It is the only enforcement of the
   spec's Goal 3 ("independent parties interrogate the validity of its data",
   `docs/README.md:20`), has one non-test caller, and zero test coverage.

**Follow-up suggested outside this campaign:** `repoexport.Verify` deserves
ordinary Go test coverage on its own merits, independent of Antithesis. That is
much cheaper than the property was and recovers most of item 1.

## What still covers the gap, and what it does not

Q18's warrant is that `Compare` is enough. Verified what that buys, because the
two mechanisms are **complementary, not nested**:

- `Compare` (`internal/oracle/compare.go:13`) is a **final-state record-set**
  comparison: per DID, per `(collection, rkey)`, payload equality plus
  extra/missing detection. Its own comment states that `Rev` is deliberately not
  compared and that "per-event rev correctness is therefore owned by the
  EVENT-LOG tier". So it says nothing about `#account`, `#identity` or `#sync`
  rows, nor about event history — those belong to
  `firehose-ground-truth-coverage`.
- `Compare` **is** wire-drivable from the merged container after Q6:
  `Reconstruct(events []ObservedEvent)` (`internal/oracle/reconstruct.go:8`)
  builds the observed side from a plain exported struct
  (`internal/oracle/model.go:36-46`) whose fields are all public `segment` types,
  so the workload can populate it from a `listSegments`→`getSegment`/`getBlock`
  fold decoded with the public `segment` reader. The only unexported piece is the
  8-field copy helper `observedEventFromSegment` (`segments.go:231`), trivially
  reproduced.
- What neither covers is the **content-addressed** root — that was this property's
  unique contribution and it is genuinely gone.

---

## What led here (pre-decision analysis, retained)

`internal/repoexport.Verify` (`internal/repoexport/verify.go:63`) is an
**in-product cryptographic fidelity oracle that the whole test estate never
uses.** It reconstructs a DID's repo MST from the local archive and compares the
recomputed root against the authoritative commit root resolved through the DID
doc to the account's PDS. Verified call-site inventory: the only non-test caller
anywhere is `internal/web/repo_actions.go:47`, reached from the `/status` page.
`internal/oracle` never touches it; there is no mutant against it.

That makes it the single strongest available answer to the catalog's structural
gap, because it is **content-addressed**. Every existing property compares rows;
this compares a Merkle root. A defect that transforms every row uniformly — a
payload re-encode, a wrong dictionary, a column decode off-by-one — is invisible
to a row-hash differential between two jetstream readers and moves the MST root.

## Mechanism, read end to end

`Verify`:

1. `loadAuthoritativeRoot` → `resolvePDSEndpoint` (DID doc via
   `identity.Resolver`, `#atproto_pds` `serviceEndpoint`) → `atmossync.Client`
   → `GetLatestCommit` → `(rev, commitCID)`.
2. `loadAuthoritativeCommit` → `com.atproto.sync.getBlocks` for that one CID,
   re-wrapped into a single-block CAR, `repo.LoadFromCAR`, with two
   cross-checks (`commit.DID == did`, `commit.Rev == rev`). Returns
   `commit.Data` — the **authoritative MST root**.
3. `Reconstruct` (`internal/repoexport/reconstruct.go:100`) folds the local
   archive: sealed segments pruned by manifest blooms via `Selector`, then the
   active unsealed segment files, then `backfill/live_segments`, then
   `cfg.PendingEvents`. `buildSnapshotBlocks` recomputes an MST from the folded
   record map, yielding `snap.Root`.
4. `report.Match = (authoritativeRoot == snap.Root)`; `report.Message =
   "local reconstructed MST root does not match authoritative repo root"` on
   mismatch. Not-found is soft: `ErrNoLocalRepo` returns a report with
   `Match == false` and a message, not an error.

Reachability: `/status` is on the **public** mux
(`internal/server/server.go:327-336`), not the debug listener — so this needs no
`JETSTREAM_DEBUG_ADDR`. `autoVerifyDID` (`internal/web/handler.go:223-236`) fires
verification automatically on `GET /status?tab=accounts&did=<did>` whenever the
account row is found. Production wiring is real:
`internal/jetstreamd/runtime.go:466` passes the manifest-backed selector and a
live-writer `pendingEventsForDID`.

## Negative finding: the simulator does not implement the two endpoints `Verify` needs

> **SUPERSEDED by Q18.** The finding itself is correct and was re-confirmed; what
> changed is its consequence. The ~50–60 LOC of handlers costed below are **not
> being written** — this section is now the record of *what the drop avoided*,
> not of work to schedule.

**This corrects the gap brief.** "Reachable with no new SUT code" is false.

Empirically probed against a running standalone simulator (3 accounts, 2 records
each, `--public-url http://127.0.0.1:7799`):

```
GET /xrpc/com.atproto.sync.listRepos?limit=2     -> 200
GET /xrpc/com.atproto.sync.getLatestCommit?did=… -> 404 page not found
GET /xrpc/com.atproto.sync.getBlocks?did=…       -> 404 page not found
GET /_oracle/firehose-tip                        -> 404 page not found
```

`internal/simulator/http/handler.go:62-64` registers exactly three XRPC methods
— `getRepo`, `listRepos`, `subscribeRepos` — plus a `/did:`-prefix router to the
PLC handler. There is no fallback, so anything else 404s. `Verify` therefore
fails at step 1 with a transport error and the `/status` template renders
`RepoVerificationError` and **no** `RepoVerification` block at all
(`templates/status.html:500,514`), meaning not even `LocalRoot` is emitted.

The DID doc half does work: the PLC handler advertises the public URL as the PDS
endpoint (observed:
`"service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":"http://127.0.0.1:7799"}]`),
and jetstream's resolver is pointed at it via `--plc-url`
(`internal/jetstreamd/runtime.go:252-256`). So only steps 1–2 are missing.

**Cost to close it.** Small, and the material already exists in the world:
`repoState` (`internal/simulator/world/repos.go:24-29`) persists `Rev`,
`DataCID`, and `CommitCID` per account, and `commitAndPersistStaged` explicitly
stages the commit block itself under `keyAccountBlock(idx, commitCID)`
(`repos.go:187-189`) alongside every MST and record block. So:

- `getLatestCommit` → `{rev, cid}` from `loadState`; ~20 LOC plus one exported
  accessor.
- `getBlocks` → a CAR of the requested CIDs from `keyAccountBlock`; ~30 LOC plus
  one exported accessor. `car.WriteAll` is already imported in
  `world/car_export.go`.

A useful accident: `listRepos` **already returns `head` (the commit CID) and
`rev`** — observed
`{"did":"did:plc:aundg…","head":"bafyreicrcd…","rev":"3ke6kg3wk2322","active":true}`.
So `getLatestCommit` is largely a per-DID projection of an endpoint that exists.

**Fallback that needs zero simulator code, and why it is weaker.** The workload
could compute the authoritative root itself from `getRepo` (already served) with
`atmosrepo.LoadCompleteFromCAR` and read `commit.Data`. But there is then no way
to get jetstream's *local* root: `/status`'s account tab without a successful
`Verify` shows only `Backfill rev` / `Latest rev` / `Records` / `Repo bytes`, and
those come from the `repo/<did>` pebble row (`internal/status/collect.go:362-366`),
i.e. **metadata, not a fold of the archive** — precisely the surface
`durable-metadata-never-ahead-of-segment-data` says can lie. So the degraded
variant is a rev-and-count comparison, which catches a whole-repo drop or a
missing record but not content divergence at equal count. `Verify` is the only
archive-fold surface in the product.

## Why the assertion is conditional on rev equality

`report.Match` is unconditional root equality, but the local archive
legitimately lags the authoritative head under live traffic — a bare
`Always(Match)` would fail on ingest lag, not on a defect. Equal revs pin both
sides to one commit, whose `data` root is fixed by the signature, so under
`LocalLatestRev == AuthoritativeRev` any archived-content divergence must move
the root. That includes the whole compaction-erasure family (#156, #262, #168,
#53) and any missing historical record, because the MST is over the *entire*
current record set, not just the newest commit.

## Antithesis-relevant seams inside `Verify` itself

> **SUPERSEDED by Q18** as a work item; retained because these three seams are
> exactly what item 2 of "what is forgone" refers to, and a future revisit should
> start here.

- **The `PendingEvents` flush race.** `VerifyConfig.PendingEvents` is documented
  as folding "the live writer's not-yet-flushed events … so a record created
  moments ago is reflected before the next compaction flush." `Reconstruct`
  additionally has a deliberate ordering argument: it snapshots
  `ActiveSegmentPaths()` **before** `SelectBlocksForDID()` so a segment that
  seals in the gap is covered twice (idempotent) rather than zero times, and the
  comment names the alternative "the spurious-mismatch bug class". Antithesis
  timing is the only tool that stresses that argument. A mismatch attributable to
  it is itself a finding, not a false positive.
- **`maxAuthoritativeCommitBlocks = 8`** (`verify.go:27`) caps how far into a
  `getBlocks` response the commit block may sit before `Verify` errors. Unmeasured
  against any real PDS; irrelevant against a purpose-built simulator handler that
  returns one block.
- **The split jetstream→simulator link.** Verification crosses it, so any
  network fault turns into a `RepoVerificationError` rather than a mismatch. The
  assertion must therefore fire only on reports that were produced without error,
  and the error path must not be asserted `Unreachable`.

## Configuration dependency — **RETRACTED (Q18)**

> The requirement below is withdrawn. No property now needs
> `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS`, so
> `deployment-topology.md`'s "do not reuse the committed `.env`" advice needs no
> exception clause. The measured facts are kept because they are the reason the
> property could not have been polled at any useful rate without the flag.

`JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true` (`cmd/jetstream/main.go:286`,
`internal/jetstreamd/options.go:72-74`). Without it, `defaultRepoActionRateLimit`
is **4 requests per minute per source IP**
(`internal/web/repo_action_limiter.go:12-15`), and over that limit the handler
returns `"repo action rate limit exceeded"` instead of a report
(`handler.go:186-188`). Polling more than four DIDs a minute is impossible.

This is a **narrow, specific exception** to `deployment-topology.md`'s blanket
"Do not reuse the committed `.env`". The reason for that advice is the *other*
setting in `.env` — `JETSTREAM_SKIP_MERGE_DISCOVERY=true`, which disables the
only producer of pending rows for bootstrap crash recovery (the #262 path). That
one must stay off. The rate-limit disable is orthogonal and required here.

## Open questions — all closed by the drop

All four are **moot**: they were shape questions for a property that will not be
built. Recorded with their disposition so a revisit does not re-derive them.

- ~~**Is HTML scraping acceptable, or does `/status` need a JSON mode?**~~
  **Moot (Q18).** Answered in passing while deciding: the verification block *is*
  a stable `<dl>` at `internal/web/templates/status.html:500-513` and is
  regex-able, but the vacuity risk is **worse than this file first stated** — on
  *any* `Verify` error a different block renders (`:514-516`), a rate-limited
  request produces a third message, and a post-header template failure is only
  slog-logged. A scraper cannot distinguish "no verification ran" from "my regex
  rotted." That is why the JSON arm would have been the right ask had the
  property stayed.
- ~~**Which DIDs, and how often?**~~ Moot.
- ~~**Does a deleted or deactivated account produce a report or an error?**~~
  Moot.
- **Is `Verify`'s own `LoadFromCAR` (not `LoadCompleteFromCAR`) at
  `verify.go:178` correct?** **Still open, and now a pure repo question rather
  than a property question** — it survives the drop because it is a latent
  correctness concern in `repoexport`, not a harness concern. It decodes a
  single-block CAR the function itself just constructed, so completeness is
  trivially satisfied today, but it is the only remaining `LoadFromCAR` call site
  after the #168 fix migrated the ingest loaders
  (`internal/ingest/backfill/selected.go:253`, `retry.go:380`). If a future change
  makes that CAR multi-block it reopens #168's exact hole inside the verifier.
  **Fold this into the suggested `repoexport.Verify` test-coverage follow-up.**

### Investigation Log

#### Does the simulator implement the endpoints `Verify` resolves to?

- Examined: `internal/simulator/http/handler.go` (full),
  `internal/simulator/http/pds.go` route surface, `internal/repoexport/verify.go`
  (full), `internal/repoexport/verify_test.go:270-300,360-370`. Then built
  `./cmd/simulator` and probed a live instance with curl.
- Found: the mux registers `com.atproto.sync.getRepo`, `listRepos`,
  `subscribeRepos` and nothing else; `getLatestCommit` and `getBlocks` both
  return `404 page not found` empirically. `verify_test.go` stands up its own
  `httptest` PDS serving exactly those two paths, which is what let the unit test
  pass while no integration path exists. The DID doc *does* carry a working
  `#atproto_pds` `serviceEndpoint`, and `listRepos` already returns `head` and
  `rev` per DID.
- Not found: any flag, option, or alternate handler that mounts the missing
  methods; any non-test caller of `Verify` other than the `/status` handler.
- Conclusion: the gap brief's "no new SUT code" premise is wrong. Recorded as the
  property's headline prerequisite, with a measured cost (~50–60 LOC of simulator
  handler plus two exported world accessors) and the material confirmed present
  in `repoState` / `keyAccountBlock`.

#### Is the output parseable, and does it need the rate-limit disable?

- Examined: `internal/web/handler.go:149-236`,
  `internal/web/templates/status.html:490-516`,
  `internal/web/repo_action_limiter.go`, `internal/web/repo_actions.go`,
  `cmd/jetstream/main.go:286`, `internal/jetstreamd/options.go:72-74`,
  `internal/jetstreamd/runtime.go:464-478`, `internal/server/server.go:327-336`,
  `internal/status/collect.go:340-370`.
- Found: HTML only — a `<dl>` of `<dt>`/`<dd><code>` pairs; no JSON arm anywhere
  in the handler. Auto-verify triggers on `tab=accounts` + a found account, GET
  only. The limiter default is 4/min/IP and a rejection replaces the report with
  a bare error string. `/status` is on the public mux. Without a successful
  `Verify` the page's only account numbers come from the `repo/<did>` pebble row,
  not from a fold.
- Conclusion: both config claims in the gap brief confirmed. Parseability is the
  weak point and is recorded as the top open question; the metadata-only fallback
  is recorded as materially weaker so nobody mistakes it for an equivalent.

#### Q18: does dropping this property leave a hole `Compare` cannot see, and does `Compare` survive Q6's merge?

- Examined: `internal/oracle/compare.go:1-60` (full `Compare` body and its
  `Rev`-exclusion comment); `internal/oracle/model.go:28-46` (`Model`,
  `ObservedEvent`); `internal/oracle/reconstruct.go:8`;
  `internal/oracle/groundtruth.go:18`; `internal/oracle/segments.go:206-243`;
  `internal/repoexport/verify.go` (re-read for the fold/authority split).
- Found: `Compare` is a **final-state record-set** comparator — per DID, per
  `(collection, rkey)`, payload equality plus extra/missing — and its own comment
  states `Rev` is deliberately excluded and that "per-event rev correctness is
  therefore owned by the EVENT-LOG tier." It therefore does **not** subsume
  `firehose-ground-truth-coverage` (which covers `delete`/`account`/`identity`/
  `sync` history), and it does not subsume the content-addressed root. It *is*
  fully wire-drivable after Q6: `Reconstruct` takes `[]ObservedEvent`, a plain
  exported struct of public `segment` types, so a workload folding
  `listSegments`→`getSegment`/`getBlock` can build the `got` side without any
  filesystem access to the SUT container.
- Not found: any other in-product surface that folds the archive into a
  content-addressed root. `repoexport` remains the only one, and it keeps its one
  non-test caller and zero tests.
- Conclusion: the drop is coherent — `Compare` plus
  `firehose-ground-truth-coverage` cover the record-set and event-history halves
  respectively — but "Compare is enough" is precise only about *record content*.
  The MST-fold and DID-doc→PDS-authority code paths are genuinely uncovered after
  this, which is why the `repoexport.Verify` unit-test follow-up is worth doing
  even though the property is not.
