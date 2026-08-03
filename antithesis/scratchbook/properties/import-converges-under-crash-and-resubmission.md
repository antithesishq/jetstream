# import-converges-under-crash-and-resubmission

This file also carries the **shared reachability analysis** for all three import
properties (`imported-timestamp-survives-rewrite`,
`import-patch-is-a-generation-change-source`, and this one). See
§"Making the subsystem reachable" below.

> ## Shape changed by Q4 (2026-08-02): this is now a crash-**loop**
>
> **In scope, and promoted from a property into the campaign's dedicated
> crash-loop test template.** The previously drafted shape — one crash plus one
> re-submission — is superseded. The agreed shape:
>
> > Seed segments and a CSV, start the import, then **loop random crashes until
> > the job reports all timestamps applied**, and assert convergence.
>
> This is crash-torture of an incremental, idempotent job — squarely what fault
> injection is for, and beyond the existing strict-FS tier's four named
> `CrashPointPatch*` seams on a `vfs.MemFS`. The conditional it rested on
> (that the import is incremental and crash-safe *by design*, not by accident) was
> verified in code and is recorded in §"The checkpoint machinery, verified" below;
> Q4 re-verified the same four facts independently.
>
> **Two mechanical corrections that shape the harness:**
>
> 1. **It is not a standalone command.** It is a bearer-authenticated XRPC POST
>    against a **live steady-state server**. So the loop crashes the whole
>    **jetstream container** repeatedly and relies on **boot-time auto-resume**
>    (`ResumeIncomplete`), rather than re-invoking a CLI. The template must gate
>    the submit on steady state first: a submit before then returns
>    `503 ImportNotReady` and **creates no job record**, so an ungated loop would
>    silently test nothing.
> 2. **The crash target is jetstream, never the privileged container.** Q6
>    requires that the sim+workload container is never killed — it holds the
>    world. That is consistent here: the SUT is a separate container and is the
>    only thing being crashed. Worth stating because "loop random crashes" reads
>    like a platform-wide instruction.
>
> **What the loop asserts on convergence:** every pinned path's served `time_us`
> equals its CSV target (this absorbs the durability half of
> `imported-timestamp-survives-rewrite` — see that file's Q4 split), a further
> submit of the same file reports `segmentsPatched == 0 && rowsMutated == 0`, and
> `segmentsApplied` never regressed across any restart.

## What led here

The import pipeline has three documented recovery contracts and two documented
*accepted limitations*. A property here must test the contracts **as documented**
— it must not assert that the accepted-limitation windows do not exist, because
the maintainer decided they do.

The claimed guarantees, quoted:

- `docs/README.md` §8.1 **Crash safety**: "Progress is checkpointed in the
  metadata store per segment, so a process restart auto-resumes the same job
  without re-submission and skips segments it already patched. Even if the
  checkpoint is lost the job is safe to re-run: an already-applied segment
  produces zero mutations and is skipped."
- `docs/README.md` §8.1 **When a job fails**: "The remedy is simple: fix the
  cause and re-submit the exact same CSV. Jetstream never modifies or deletes the
  staged file (only per-job scratch under `<data-dir>/import-scratch` is cleaned
  up), and every phase is idempotent — rule ingestion is last-write-wins over the
  full file and already-patched segments produce zero mutations — **so the re-run
  converges to the same end state as an uninterrupted import**."
- `segment/patch.go:80-83`: "A zero-mutation Patch … leaves the file
  byte-for-byte untouched, so a re-run over already-imported data is a genuine
  no-op — Patch is idempotent for a fixed mutate."

The two accepted limitations, both `specs/gotchas.md`, both dated (Jim,
2026-07-08):

1. **`specs/gotchas.md:45-49`** — "A shutdown racing the import preamble can
   terminally fail the job instead of pausing it." Mechanism verified in code: the
   preamble calls `liveWriter.ForceRotate(ctx)`
   (`internal/ingest/orchestrator/import_pass.go:214`), and the in-code ACCEPTED
   LIMITATION comment at `:207-213` names the outcome — if the orchestrator's
   close of the steady writer wins the race against the import context's
   cancellation, `ForceRotate` returns `ingest.ErrClosed`, which
   `IsCancellationOnly` (`import_metrics.go:110-141`) correctly refuses to
   classify as a pause, so `importer.run` (`internal/importer/importer.go:479-484`)
   takes the `m.finish(...)` branch and the job is **terminally failed** rather
   than resumable. The gotcha explicitly forbids the two obvious "fixes".
2. **`specs/gotchas.md:34-43`** — "A failed timestamp import can leave a partial
   rule set active." Mechanism verified: `ruleSSTBuilder.Ingest`
   (`internal/timestamp/rules.go:378-385`) loops `b.store.db.Ingest([]string{path})`
   one chunk at a time; each call is individually atomic and durable, and every
   chunk carries its collections' activation markers (`Add` at `:314` always
   appends a `collectionKey` entry). So a crash mid-loop leaves a committed
   *prefix* resident with no distinguishing marker, and `Stamp` runs against it on
   the next boot. Consequence named in the gotcha: "a path whose CSV
   last-write-wins winner lives in a not-yet-ingested chunk can carry a *stale*
   stamp into segment bytes and the live wire."

The remediation contract in both cases is **operator re-submission of the same
CSV**, and it is only sound because re-ingest is last-write-wins over the whole
file. That is the thing to assert.

> **Q7 consequence (2026-08-02): the terminal-failure arm loses its trigger.**
> Disk faults are **descoped** — Antithesis has no good way to simulate ENOSPC, so
> the campaign does not try. ENOSPC on the patch path
> (`ingest.WrapDiskFull` at `import_pass.go:470`) was the one *deterministic* way
> to produce a terminal failure and therefore to exercise limitation 2's
> re-submission contract. **Mark that `Sometimes` unreachable in this
> environment** and say so in the catalog, rather than shipping a clause that
> reports green because the state never occurred.
>
> Two things this does **not** touch:
>
> - **The main crash-loop shape is unaffected.** Q4 already reshaped it from "one
>   terminal failure + re-submit" to "N crashes until convergence", which runs on
>   **auto-resume**, not on a terminal failure. The property's spine does not
>   depend on ENOSPC at all.
> - **Limitation 1's `ErrClosed` `Sometimes` is unaffected** — it is a race
>   between the orchestrator's writer close and the import context's cancellation,
>   not a disk condition. See the open question below, which Q1 answers.
>
> ENOSPC coverage is not lost, only relocated: `segment.IOFaultInjector` wraps a
> chosen errno at a chosen (op, ordinal) and the existing segment-fault tier drives
> it end to end through a real runtime including the disk-full operator message.
> Q7 frames this as a **division of labour**, and the topology already retains that
> seam as "uniquely valuable — Antithesis has no equivalent primitive."

## The checkpoint machinery, verified

- Job records and the current-job pointer live in the metadata pebble under
  `import/job/<id>/` (`internal/importer/store.go`, `importer.go:2-21`).
- `Record.Bucketed` (`importer.go:109`) flips to `true` on entry to
  `ImportPhaseApply` (`onPhase`, `:523-539`) and is the *only* key deciding
  whether a resumed run skips Phase A+B (`run`, `:423`). The reason it must be
  durable-before-skip is spelled out at `import_pass.go:82-88`: re-running Phase
  A+B would `O_APPEND` a second copy of every offset onto the existing files.
- Per-segment done markers are written by `onSegmentApplied` (`:545-555`) from
  Phase C worker goroutines, **after** `segment.Patch` has fsync+rename+dir-synced
  (`import_pass.go:351-370` explains the ordering and why the manifest refresh
  comes after the checkpoint).
- `run` seeds the live `SegmentsApplied` from the durable done-set, not the
  record: "the record's persisted `SegmentsApplied` can lag it after a hard crash"
  (`importer.go:436-443`).
- A checkpoint write failure **aborts the whole job** — resume safety lost means
  stop loudly (`import_pass.go:366-370`, `ImportJob.OnSegmentApplied` doc at
  `:99-108`).
- Auto-resume: `ResumeIncomplete` (`importer.go:321-348`) relaunches the
  persisted current job iff non-terminal. It is driven from the `import_resume`
  goroutine root (`internal/jetstreamd/runtime.go:621-640`), which **waits for
  `steadyReady` first** and treats a resume failure as a `logger.Warn`, not fatal.
- Shutdown: `Runtime.Close` drains the importer **before** closing the metadata
  store (`runtime.go:738-758`), and on drain timeout deliberately leaves pebble
  open ("Closing pebble under it converts a slow shutdown into a panic").
- Terminal jobs do not auto-resume, by design: both `Submit`'s
  `beginJob` (`:272-291`) and `ResumeIncomplete` check `State.Terminal()`, and
  `finish`'s comment says re-running a deterministically-failing job would loop.

`PatchOptions.CrashInjector` (`segment/patch.go:20`) and the four
`CrashPointPatch*` seams already exist but are nil in production; Antithesis does
not need them — it crashes anywhere on a real filesystem, which is strictly
stronger than the `vfs.MemFS`-modelled strict tier
(`TestRunImport_StrictMemPowerLossPatchCrashpoints`, `specs/oracle.md:212`).

## Direction (d): the import is the 5th `ForceRotate` caller

Verified: `grep -rn "ForceRotate" --include='*.go' .` (excluding tests) yields
exactly two call sites — `compact_deletes.go:100` and `import_pass.go:214` —
against one definition at `internal/ingest/writer.go:634`.

`shared-writer-multi-producer-seq-integrity` states its premise as "Under
concurrent appends from the live consumer and 16 retry workers, **concurrent
`ForceRotate` from the compactor and import**, and concurrent reads from N
subscribers". Its heading says "Five concurrent callers". **Without an import
configured, only four of the five caller classes are reachable in the planned
topology**, and the one that is missing is one of the two `ForceRotate` callers —
i.e. exactly the caller class that seals a segment under a writer other producers
are appending to. Configuring the import (see below) is therefore a prerequisite
for that P0 property's stated premise, not just for these three.

## Making the subsystem reachable (shared analysis)

### The wire path — verified end to end

`cmd/jetstream/import_e2e_test.go` is a working recipe against the real
`jetstreamd.Build` runtime over real HTTP. Distilled:

```
POST /xrpc/network.bsky.jetstream.importTimestamps
Authorization: Bearer <JETSTREAM_TIMESTAMP_IMPORT_TOKEN>
Content-Type: application/json
{"path":"import.csv"}                      -> 200 {"job":"<id>"}

GET  /xrpc/network.bsky.jetstream.getImportStatus?job=<id>
Authorization: Bearer <token>              -> 200 {state, phase, bucketed,
                                              segmentsToApply, segmentsApplied,
                                              rowsTotal/Valid/Rejected,
                                              segmentsExamined, segmentsPatched,
                                              rowsMutated, rowsMatched*,
                                              specificCidsUnmatched,
                                              rowsCorruptOffset, error,
                                              submittedAt, finishedAt}
```

Both are registered on the **public** listener: `srv.RegisterPublicRoute("/xrpc/",
xrpcSrv.Handler())` (`runtime.go:546-547`), with `Import: xrpcapi.ImportConfig{...}`
at `:534-538`. **So the workload container can drive the whole subsystem over
:8080 — no debug port, no exec, no volume needed for the control path.** Verified.

Registration is unconditional in production (`importMgr` is always built,
`runtime.go:428-448`), and the endpoints are deliberately **not** behind the
readiness gate (`internal/xrpcapi/server.go:104-118`). Auth is
`withBearer` (`internal/xrpcapi/auth.go`): empty token ⇒ every request 401, on
the same code path and body as a wrong token, so a probe cannot distinguish
"disabled". Error mapping (`importts.go:74-88`): 409 `ImportInProgress`,
503 `ImportNotReady` (pre-steady-state), 400 `InvalidPath`.

`Ready` is `lifecycle.IsSteadyState(metaStore) && writerPtr.Load() != nil`
(`runtime.go:437-442`), so **the workload must gate the submit on steady state**
or it gets a 503 that creates no job record.

### The CSV — schema and minimum viable content

`internal/timestamp/parse.go` + `docs/README.md` §8.1. Header row is required and
**strict**: only `uri`, `timestamp`, `scope`, `cid` (any order; `scope`/`cid`
omittable); an unrecognized or duplicate column fails the whole file with
`ErrHeader` (`parse.go:306-338`). `uri` must be `at://<did>/<collection>/<rkey>`
with a **DID** authority (a handle is rejected, `ReasonURINotDID`) and non-empty
collection and rkey. `timestamp` is RFC3339 parsed to micros and must be `> 0`
(0 is the un-imported sentinel). `scope` defaults to `all_versions`;
`specific_version` requires a parseable `cid`.

**A two-line hand-written CSV suffices** for the whole happy path. Exact bytes,
from the e2e test (`import_e2e_test.go:109-111`):

```
uri,timestamp,scope,cid
at://did:plc:XXXX/app.bsky.feed.post/YYYY,2022-01-02T03:04:05Z,all_versions,
```

`all_versions` patches every create/update/resync sharing the URI (the e2e test
asserts `RowsMutated == 2` for a path with a create and an update).

**Where a large file IS needed — verified, and it is a hard blocker for one
clause.** The rule-map SST chunking is `defaultRuleSSTChunkRows = 1_000_000`
(`rules.go:35`) and `RuleIngestConfig.ChunkRows` is **never set** by the import
pass (`import_pass.go:199-202` passes only `CSVPath` and `ScratchDir`), so it is
always 1M. `ruleSSTBuilder.Add` (`:310-333`) appends **2 entries per
`all_versions` row** (a `collectionKey` marker + the path key) or **3 per
`specific_version` row**, and flushes when `len(b.chunk) >= chunkRows`.
Therefore:

- a CSV with fewer than **~500,000 valid `all_versions` rows** produces exactly
  **one** SST chunk, so `Ingest`'s loop runs once — and the
  **partial-rule-set accepted-limitation window of `specs/gotchas.md:34-43` is
  unreachable**;
- reaching ≥2 chunks needs ~500k rows (≈45 MB at ~90 B/row), or ~333k
  `specific_version` rows.

Those extra rows do **not** need to reference real records — any syntactically
valid `at://did:plc:…/coll/rkey` counts toward chunking. So one artifact can
serve both needs: a handful of real triples plus ~500k synthetic padding rows.

### The hard part: getting the CSV into the SUT container

`importTimestamps` takes only a **server-local path**, confined to the import dir
by `resolveImportPath` (`importer.go:673-747`: lexical `..` check, then
`EvalSymlinks`, then an `escapes(root, resolved)` check, then
`Mode().IsRegular()` — a FIFO is rejected specifically because it would wedge the
single job slot in an uninterruptible `open(2)`). There is **no upload endpoint**.
So the bytes must already be on the SUT's filesystem, and
`deployment-topology.md` §Compose-level gotchas says "**Avoid a shared volume
between jetstream and the workload** — it couples two containers the fault model
treats as independent."

> ## Q4 (2026-08-02): the *content* problem is solved; the *staging* problem is not
>
> **Solved — no baked CSV, no generator, no pinned seed.** Because the workload
> drives a **live** server, it reads back which records exist (via the bundled
> client or `listRepos`/`listSegments`) and **writes the CSV at runtime**. That
> deletes the whole offline-derivation apparatus analysed below: no image change,
> no ~40-line generator, no pinning of `JETSTREAM_SIM_SEED` /
> `JETSTREAM_SIM_INITIAL_RECORDS`, and no derivation-drift failure mode. The
> determinism analysis that follows is **superseded** — retained because it is the
> proof that the offline route *was* feasible, which is what makes discarding it a
> choice rather than a concession.
>
> Still required, unchanged: `JETSTREAM_TIMESTAMP_IMPORT_TOKEN` and
> `JETSTREAM_TIMESTAMP_IMPORT_DIR`.
>
> ### Unresolved: how do the runtime-generated bytes reach the SUT's filesystem?
>
> **Q4 says "plus the workload writing its CSV into the confinement dir" and does
> not say how.** Verified above that there is no upload endpoint and the path is
> server-local, so this is a real gap, not a wording quibble. Three routes, none
> free:
>
> | Route | Cost | Objection |
> |---|---|---|
> | **(a) Shared volume for the import dir** | zero code | The only route needing no new code, and it contradicts `deployment-topology.md`'s blanket "avoid a shared volume between jetstream and the workload". |
> | **(b) A small upload arm on `importTimestamps`** | ~30 LOC of *jetstream* | Reopens SUT-side additions that Q18 just finished closing out, and on the **bearer-authenticated operator surface** — the worst place to add an untested write path. |
> | **(c) Generate the CSV inside the SUT container** (entrypoint script, sidecar) | shell, plus a way to know the record set | The SUT container runs jetstream only, and the whole point of Q4's change is that the record set is known from *observation*, which the SUT cannot do about itself without becoming its own client. |
>
> **Route (a) is materially less objectionable here than the topology rule
> implies, for a reason worth recording.** The rule's stated rationale is
> fault-domain coupling, and its second argument (from
> `deployment-topology.md` §Ground-truth transport) is that "volume semantics
> under node faults are documented as 'may keep, may lose'." Neither bites as hard
> for this file as for ground truth:
>
> - **The import dir already lives inside the data dir.** Verified:
>   `JETSTREAM_TIMESTAMP_IMPORT_DIR` defaults to `<data-dir>/imports` and
>   `runtime.go:415-427` `MkdirAll`s it at startup. The crash-loop **requires** the
>   data dir to survive container kills anyway — the pebble checkpoint that makes
>   auto-resume work is in it. So the CSV can be given exactly the durability the
>   checkpoint already has, adding **no new fault-model assumption**. A "may lose"
>   data volume breaks this property long before it breaks the CSV.
> - **The coupling is one-directional and setup-only.** The workload writes once
>   before submitting and never reads; jetstream reads and never writes (the
>   contract is explicit that "Jetstream never modifies or deletes the staged
>   file"). That is much weaker coupling than a bidirectional ground-truth channel.
> - **The residual risk is honest and detectable.** If the CSV is lost, every
>   subsequent submit returns `400 InvalidPath` — a distinct, named error the
>   workload can classify and report as a harness fault rather than a finding.
>
> **Recommendation: route (a), scoped to a mount of the import dir only, with the
> `400 InvalidPath` classification wired in.** Flagged as `(needs human input)`
> below, because it needs an explicit exception to a topology rule this file is not
> entitled to amend.

**Superseded (Q4): bake the CSV into the SUT image at build time.** This was
viable because the simulator's bootstrap corpus is fully deterministic:

- `deriveAccount(seed, idx)` (`internal/simulator/world/accounts.go:34-59`) —
  doc comment: "Same (seed, idx) always returns the same DID + signing key,
  **regardless of OS or compilation flags**". DID = base32 of
  `sha256(compressed pubkey)[:15]` (`did.go:15-22`).
- `Bootstrap` (`internal/simulator/world/bootstrap.go:18-88`) derives every
  account, then for account `i` uses a dedicated per-account PCG
  `bootstrapRecordRand(seed, i) = rand.NewPCG(seed^0xb007, uint64(i)^0x1a17)`
  and, `counts[i]` times, draws `chooseCreateCollection(r)`, a target account, and
  `newRkey(r)` — a TID from that same RNG (`records.go:38-43`). Per-account
  streams exist precisely to keep this resume-deterministic.
- `initialRecordCounts` (`initial_records.go`) takes the `InitialRecords > 0`
  branch when `--initial-records-per-account` is set, giving every account
  exactly that many records with **no sampling at all**. The flag defaults to
  **5** (`cmd/simulator/main.go:67`, `JETSTREAM_SIM_INITIAL_RECORDS`), and
  `--seed` defaults to **42** (`JETSTREAM_SIM_SEED`).

So `(did, collection, rkey)` for account `i`'s bootstrap records is computable
offline from `(seed, accounts, initial-records-per-account)` by a ~40-line
generator in the same Go module, run at SUT image build time. Pin both env vars
in compose and pass the same values to the generator.

**Residual risk under the superseded shape, and why the anti-vacuity guards
survive anyway.** The baked CSV encoded an assumption about the simulator's
derivation. Any drift — a changed seed, a changed `initial-records-per-account`, a
change to `newRkey` or `chooseCreateCollection`, or `InitialRecordsMin/Max` being
used instead of the fixed count — made the import a **silent no-op**: rows parse
and validate, rules ingest, the collection filter activates, `ForceRotate` fires,
and Phase C either finds no offset file or finds one and patches nothing. `state`
is still `complete`.

**Q4's runtime CSV eliminates derivation drift entirely** — the workload names
records it just observed. But the *silent no-op* failure mode survives in a
narrower form, so the guards stay mandatory:

- a named path whose rows are all still in the **active unsealed segment** yields
  `SegmentsExamined > 0, SegmentsPatched == 0` (Phase C's unit is a sealed segment
  with an offset file). The preamble `ForceRotate` covers rows appended before the
  submit, but a path read off the live tail moments earlier can still miss;
- a named path **compacted away** between read-back and submit.

Hence `Sometimes(jetstream_import_segments_patched_total > 0)` and
`Sometimes(jetstream_import_rows_mutated_total > 0)` remain load-bearing, and the
workload should prefer paths it read from **sealed** data. `SegmentsExamined > 0
&& SegmentsPatched == 0` is the exact signature to distinguish, and
`import-patch-is-a-generation-change-source.md` records that `Patch`'s
zero-mutation early return is byte-for-byte a no-op that does **not** fire
`OnSegmentCompacted`, so the two states are cleanly separable.

**~~Rejected alternative: a shared volume for the import dir.~~ Reopened by Q4** —
see the staging table above. The original objection stands in principle
(fault-domain coupling; "volume semantics under node faults are documented as 'may
keep, may lose'"), but with the CSV now generated at runtime there is no baked
file to fall back on, and the import dir defaults *inside* the data dir the
crash-loop already requires to be durable. The `400 InvalidPath` outcome the
objection warns about is a **named, classifiable** error rather than an
indistinguishable flake, which materially weakens it.

### Segment count is the other reachability constraint

Phase C's unit of work is one sealed segment with an offset file
(`importTouchedSegments`, `import_pass.go:495-526`), so the per-segment
checkpoint/resume path — the core of *this* property — needs **more than one**
touched segment. The rotation threshold is `defaultMaxSegmentBytes = 256 << 20`
(`internal/ingest/config.go:31`) and **there is no CLI flag or env var to shrink
it**: `grep -n "max-segment-bytes" cmd/jetstream/main.go` returns nothing.
`orchestrator.Config.BootstrapLiveMaxSegmentBytes` exists and is validated
(`config.go:157`, `runtime.go:94-95, 373`) but has **no flag wired**, and
`merge.go:226` sets `MaxSegmentBytes: 0` (i.e. the 256 MiB default).

With the recommended small world (200 accounts × 5 records) and a short run, the
*bootstrap* archive will hold roughly 1–2 sealed segments.

> **Largely solved by Q17 + Q4, from two directions.** This was the property's
> stated reachability blocker; it is much smaller now.
>
> **(1) Harness seals come from compaction force-rotate, not from size.** Q17
> established this while resolving the lookback-floor question, and it was
> verified here: `runDeleteCompaction`'s own doc comment
> (`internal/ingest/orchestrator/compact_deletes.go:55-60`) says the live writer is
> "force-rotated at the top of every steady pass … instead of waiting for a
> size-based rotation." So **the number of sealed segments in a run is
> `run_duration / JETSTREAM_COMPACTION_INTERVAL`, not a function of
> `MaxSegmentBytes` at all.** At Q17's Profile B interval of ~20 s, a 30-minute run
> seals on the order of 90 segments. The 256 MiB threshold is simply never the
> binding constraint in this harness, which is why `segments_rotated_total` climbs
> despite the size bound being unreachable.
>
> **(2) A runtime CSV can target steady-state records, not just bootstrap ones.**
> Under the superseded baked-CSV shape the CSV could only name **bootstrap**
> records, which live in the 1–2 bootstrap segments — so extra steady segments
> would not have helped. With Q4's runtime generation the workload names records it
> read back from live traffic too, and `scope=all_versions` patches *every*
> create/update/resync sharing a URI, so an imported path's later updates land in
> later sealed segments. Phase C's work therefore spreads across the run's whole
> segment population.
>
> **Consequence:** option 1 below — a one-line SUT change wiring a
> `--bootstrap-live-max-segment-bytes` flag — is **no longer needed** for this
> property, which matters because Q18 closed out the last SUT-side additions and
> this would have reopened them. Q21 independently confirmed the knob does not
> exist and that enlarging harness segments is infeasible; the answer is that
> nobody needs to.
>
> **Residual:** the segment count is now adequate, but Phase C must still be *in
> flight* when a crash lands. That is a rate question (crash frequency vs. Phase C
> duration), not a structural one, and the crash-**loop** shape is precisely the
> mechanism that converts it from luck into repetition.

Two options were considered, in order of preference — both now superseded by the
above:

1. ~~**One-line SUT change:**~~ wire a `--bootstrap-live-max-segment-bytes` /
   `JETSTREAM_BOOTSTRAP_LIVE_MAX_SEGMENT_BYTES` flag to the already-existing,
   already-validated `Options` field. **Not needed** — see Q17 note above.
2. Accept 1–2 segments and lean on **repeated imports** (each preamble
   `ForceRotate` seals a segment) plus a long run. This was the weaker option;
   compaction force-rotation now does the same job continuously and for free.

## Open questions and what changes on the answer

- ~~**Is the operator-triggered import in scope for this campaign at all?**~~
  **ANSWERED (Q4): yes** — and this property is the template the whole category
  is built around. See the shape banner at the top of this file.
- ~~**Is the `ForceRotate` → `ErrClosed` window reachable without the graceful
  node-termination fault?**~~ **ANSWERED (Q1): yes, and the mechanism is better
  than a platform fault.** Graceful termination is not in the default fault set,
  but node termination is **reachable DIY** — the workload triggers its own from
  an `anytime_` command, and a workload-issued **SIGTERM** is exactly the graceful
  variant. Two consequences beyond mere availability: the workload *knows which
  signal it sent*, so the `Sometimes` can be attributed rather than inferred; and
  the signal can be **aimed** — sent immediately after observing the import enter
  its preamble — which a random platform fault cannot do, and this window is
  narrow enough ("cancellation usually surfaces first", `specs/gotchas.md:47`)
  that aiming is the difference between reachable and theoretical.
- ~~**How does the workload cause a *terminal* failure deterministically?**~~
  **ANSWERED unfavourably (Q7): it cannot, in this environment.** ENOSPC on the
  patch path was the one deterministic trigger and **disk faults are descoped** —
  Antithesis has no good way to simulate them. Mark the terminal-failure /
  re-submission `Sometimes` **unreachable in this environment** rather than
  shipping a clause that reports green because the state never occurred. The
  `ErrClosed` `Sometimes` is unaffected (a race, not a disk condition), and the
  property's spine — crash-loop plus auto-resume — never needed a terminal failure
  at all. The re-submission contract of `docs/README.md` §8.1 therefore remains
  **untested by this campaign**; that is a stated gap, not a covered clause.
- **New (Q4, `needs human input`): may the workload share a volume with the SUT
  for the import dir only?** The runtime-CSV shape has no way to place bytes on the
  SUT's filesystem — there is no upload endpoint and the path is server-local.
  Three routes costed in §"Unresolved: how do the runtime-generated bytes reach the
  SUT's filesystem?"; the recommendation is a narrow mount of
  `<data-dir>/imports`, which is inside the volume the crash-loop already requires
  to be durable, plus classifying `400 InvalidPath` as a harness fault. **This
  needs an explicit exception to `deployment-topology.md`'s no-shared-volume
  rule.** It is the single largest unresolved item for this property.
- **New (Q6): which container submits the import?** Q6 puts import submission in
  the **privileged sim+workload** container. Nothing about the submit needs the
  world — it is a bearer POST to jetstream's public listener — so it could equally
  live in the thin client. It matters for
  `import-patch-is-a-generation-change-source`, whose ranged fetcher is in the thin
  client and needs to bracket a Phase C; see that file's cross-container section.
  It also matters for the shared volume above: mounting the import dir into the
  *privileged* container is the safer of the two, since that container is never
  killed.
- **Is `SegmentsApplied` monotonic across a resume, given `run` reseeds it from
  the done-set?** `run` sets it to `len(done)` (`importer.go:436-443`) and
  `onPhase` computes `SegmentsToApply = segmentsToApply + SegmentsApplied`
  (`:530-537`). If a crash loses done markers (it should not — they are pebble
  writes), the count could regress across restarts and the monotonicity clause
  would be a real finding rather than a check. Worth asserting either way.
- **Does the "partial rule set ⇒ stale stamp" case produce an observable third
  value?** The gotcha says a path whose last-write-wins winner lives in a
  not-yet-ingested chunk "can carry a *stale* stamp". That is observable as a
  served `time_us` equal to neither the pre-import `witnessed_at` nor the CSV's
  final value for that path. To construct it you need a CSV with a **duplicate
  path across a chunk boundary** (≥500k rows, with the duplicate's two occurrences
  straddling row ~500,000) and a crash mid-`Ingest`. **Q4 made this cheaper, not
  harder:** a runtime-generated CSV writes ~45 MB of mostly synthetic padding in a
  loop, where the superseded baked shape would have added a 45 MB image layer. And
  the crash-loop supplies the mid-`Ingest` crash for free. **Note the ownership
  change:** the "no third value" clause it feeds has moved out of
  `imported-timestamp-survives-rewrite` and into the repo-side oracle tier (Q4's
  split), so if this is worth constructing it belongs to *this* property's
  convergence assertion — "after re-submission of the identical CSV, every path
  carries its CSV-final value" — rather than to a separate erasure check.
- **Does an interrupted job's scratch dir survive correctly?** `run` calls
  `os.RemoveAll(jobDir)` unless `resume && rec.Bucketed` (`importer.go:423-429`),
  and terminal cleanup removes the scratch dir and the seg checkpoint keys
  (`releaseJobResourcesLocked`, `:660-667`) as *warnings*, not failures. A leaked
  scratch dir from a killed job with `Bucketed == false` is cleared on the next
  attempt; with `Bucketed == true` it is reused. A crash *between* the last
  offset-file write and the `Bucketed` flip therefore leaves a
  partially-written offset-file set that the next run discards — correct, but the
  `O_APPEND` double-count hazard at `import_pass.go:82-88` is one wrong condition
  away.

### Investigation Log

#### Can the import be submitted from the workload container over the public listener?

- Examined: `internal/jetstreamd/runtime.go:428-448` (manager construction),
  `:498-547` (xrpc server config + `RegisterPublicRoute("/xrpc/", …)`);
  `internal/xrpcapi/server.go:20-36, 104-118`; `internal/xrpcapi/auth.go`;
  `internal/xrpcapi/importts.go`; `cmd/jetstream/import_e2e_test.go:33-217`.
- Found: yes. Both NSIDs are on the public mux, bearer-gated, not behind the
  readiness gate. The e2e test drives them over real HTTP with
  `{"path":"import.csv"}` and a `Bearer` header and polls
  `getImportStatus?job=<id>` to a terminal state. Submit is gated on steady state
  by `Ready` (503 `ImportNotReady`, no job record created).
- Not found: any upload/streaming input for the CSV — `input.Path` is the only
  field, and it is resolved server-local.
- Conclusion: the control path needs no volume and no debug port; the **data**
  path (the CSV bytes) does. Confirmed the gap brief's belief, with the CSV
  staging as the one part that is not just configuration.

#### Are the exact env var and flag names as stated, and are they absent from the topology?

- Examined: `cmd/jetstream/main.go:382-390, 451-452`;
  `internal/jetstreamd/options.go:127-132`; `internal/jetstreamd/runtime.go:419-427`;
  `docs/README.md:689`; `grep -n` over
  `antithesis/scratchbook/deployment-topology.md`.
- Found: flags `--timestamp-import-token` / `--timestamp-import-dir`, env
  `JETSTREAM_TIMESTAMP_IMPORT_TOKEN` / `JETSTREAM_TIMESTAMP_IMPORT_DIR`. Empty
  token ⇒ always 401. Empty dir ⇒ `<data-dir>/imports`, and `runtime.go:423-425`
  **MkdirAll**s it at startup, so the directory always exists. Per-job scratch is
  `<data-dir>/import-scratch`, separate by design. Neither var appears anywhere in
  `deployment-topology.md`.
- Conclusion: exactly as the gap brief states. The subsystem is unreachable in
  the planned topology today, and it is a pure-configuration fix apart from the
  CSV bytes.

#### Does a small hand-written CSV suffice, or is a large realistic file needed?

- Examined: `internal/timestamp/parse.go` (header strictness `:306-338`,
  validation `:344-426`, `MaxRowBytes` `:128`);
  `internal/timestamp/rules.go:35, 216-291, 310-333, 378-385`;
  `internal/ingest/orchestrator/import_pass.go:199-202`;
  `cmd/jetstream/import_e2e_test.go:109-111`; `internal/timestamp/testdata/`
  (fuzz corpus only — two seeds, `quoted_newline_uri` and
  `specific_version_cid`; **no sample CSV exists in the repo**).
- Found: a 2-line CSV drives the entire happy path, including a real `Patch` with
  `RowsMutated == 2`. But `ChunkRows` is never set from the import pass, so it is
  pinned at 1,000,000 *entries*; at 2 entries per `all_versions` row that is
  ~500,000 rows before a second SST chunk exists, and the partial-rule-set
  accepted-limitation window requires ≥2 chunks.
- Not found: any way to lower the chunk size from outside the process — no flag,
  no env var, no config field on `RunImport`/`ImportJob`.
- Conclusion: small CSV for the happy path and for both #269 mechanisms; ~500k
  rows (≈45 MB, mostly synthetic padding) for the partial-rule-set clause.
  Recorded as a per-clause reachability note rather than a blocker on the whole
  property.

#### Are the simulator's `(did, collection, rkey)` triples deterministic enough to bake a CSV at image build time?

> **SUPERSEDED by Q4 (2026-08-02)** — the CSV is generated at runtime from
> observed records, so no offline derivation is needed. The `/_oracle` remarks in
> this entry are also superseded by Q6 (control plane deleted;
> `world.Generate*ForTest` are direct calls). Retained because the determinism
> result itself is correct and is the proof the offline route was viable.

- Examined: `internal/simulator/world/accounts.go:27-72` (`deriveAccount`,
  `deriveScalar`); `internal/simulator/world/did.go:10-22`;
  `internal/simulator/world/bootstrap.go:18-95` (incl. `bootstrapRecordRand`);
  `internal/simulator/world/records.go:30-43` (`chooseCreateCollection`,
  `newRkey`); `internal/simulator/world/initial_records.go`;
  `internal/simulator/world/config.go:20-66`; `cmd/simulator/main.go:62-71, 89, 107, 120`.
- Found: fully deterministic for bootstrap records. `deriveAccount` is documented
  as platform- and flag-independent; `Bootstrap` uses a per-account PCG seeded
  from `(seed, accountIdx)` for record *content* deliberately kept separate from
  the live-traffic RNG; and `initialRecordCounts` bypasses its sampler entirely
  when `--initial-records-per-account > 0` (default 5). Seed defaults to 42, both
  exposed as `JETSTREAM_SIM_SEED` / `JETSTREAM_SIM_INITIAL_RECORDS`.
- Not found: any determinism for *live-traffic* records — `newRkey` there draws
  from the World's runtime RNG advanced by wall-clock-driven traffic, so live
  rkeys are not predictable. Also no `/_oracle` endpoint that would let a workload
  choose an rkey (the simulator mounts only `GET /_oracle/firehose-tip`;
  `POST /_oracle/generate` is planned in `deployment-topology.md`, not built, and
  `world.Generate*ForTest` picks targets itself).
- Conclusion: bake the CSV from the **bootstrap** corpus, pin
  `JETSTREAM_SIM_SEED` and `JETSTREAM_SIM_INITIAL_RECORDS`, and keep the
  anti-vacuity `Sometimes` guards to catch derivation drift. Avoids the shared
  volume the topology forbids. **SUPERSEDED by Q4** — the CSV is generated at
  runtime from observed records, so none of this is needed. The finding stands as
  proof the offline route was feasible; the reason it was abandoned is that a live
  workload simply does not need it.

#### Q4/Q7/Q17: does the crash-loop reshape hold up, and what does it break?

- Examined: `internal/importer/store.go:103-125` (`checkpointSegmentLocked`,
  `loadDoneSegments`); `internal/importer/importer.go:530-560` (`onSegmentApplied`
  and its "resume safety lost -> stop loudly" comment) and `:556-570` (`pause`
  leaving the record non-terminal with `import/current` set);
  `internal/jetstreamd/runtime.go:415-427` (import dir defaults to
  `<data-dir>/imports`, `MkdirAll`ed at startup);
  `internal/ingest/orchestrator/compact_deletes.go:50-65` (force-rotate at the top
  of every steady pass); `internal/manifest/manifest.go:645-668` (`LookbackFloor`
  resolving at sealed-segment granularity); `cmd/jetstream/main.go:289-294,
  363-368` (flag defaults).
- Found: all four crash-safety preconditions confirmed at this commit —
  per-segment done-set in pebble, resume-time skip, non-terminal pause for
  boot-time auto-resume, and a loud abort on checkpoint-write failure. The import
  dir defaulting **inside the data dir** is the fact that makes the shared-volume
  question tractable, since the data dir must already survive the crash loop.
  Force-rotation confirmed as the harness's only real seal driver, which retires
  the `MaxSegmentBytes` blocker.
- Not found: any upload endpoint, any writable server-side path for the CSV other
  than a pre-existing file in the confinement dir, and any documented resolution
  of how the workload places it there. Q4's "plus the workload writing its CSV
  into the confinement dir" has no mechanism behind it — **reported as the
  property's largest unresolved item.** Also not found: any non-ENOSPC
  deterministic terminal-failure trigger, confirming Q7's consequence that the
  re-submission `Sometimes` is unreachable here.
- Conclusion: the crash-loop shape is well-founded and its two mechanical
  corrections (live steady-state XRPC, crash the SUT container) are both borne out
  by the code. Two clauses change status: the terminal-failure arm goes
  **unreachable in this environment** (Q7) and the `ErrClosed` arm becomes
  **reachable and aimable** via a workload-issued SIGTERM (Q1). Two blockers
  dissolve: derivation drift (runtime CSV) and segment count (force-rotate). One
  new blocker appears: CSV staging.

#### What actually sets the seal cadence, and do the Q17 profiles supply enough segments?

- Examined: `cmd/jetstream/main.go:289-294` (`--cursor-lookback`, default
  **36h**), `:363-368` (`--compaction-interval`, default **4h**), `:369-374`
  (`--compaction-tombstone-cap`, default **32,000,000**);
  `internal/ingest/orchestrator/compact_deletes.go:37-43`
  (`minCompactionTriggerSpacing = 30 * time.Second`), `:55-65` (force-rotate at
  the top of every steady pass), `:480-521` (`runSteadyCompactor`'s two-arm
  select); `internal/ingest/orchestrator/steady.go:44-75` (cap and trigger wired
  into the live consumer).
- Found: the seal cadence is **not** simply `--compaction-interval`.
  `runSteadyCompactor` selects on the interval timer **and** on
  `o.compactionTrigger`; the trigger arm runs a pass immediately and resets the
  timer, rate-limited only by the hard-coded `minCompactionTriggerSpacing` of
  **30 s**. So with `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` a pass — and therefore
  a force-rotate seal — fires roughly every 30 s **regardless of the interval**.
  The shipped cap of 32,000,000 is what makes the trigger unreachable in
  production. Also confirmed the interval is a hard gate in the other direction:
  at `CompactionInterval == 0` both `runDeleteCompaction` (`:63-66`) and
  `runSteadyCompactor` (`:481-484`) no-op, and `steady.go:51-54` detaches the
  tombstone set entirely.
- Not found: any other seal driver in the harness — size-based rotation at 256 MiB
  is unreachable and there is no flag to lower it (Q21 confirmed independently).
- Conclusion: Phase C gets a large segment population under **either** Q17
  profile, provided the tombstone cap is lowered. That retires this property's
  `MaxSegmentBytes` blocker for good. **But the cap is named in neither profile**
  — Q17 defines Profile A as "shipped defaults", which leaves the cap at 32 M and
  the interval at 4 h, i.e. effectively no compaction. Flagged as a
  profile-definition gap; `cold-replay-spans-compaction-rewrite.md` carries the
  full argument and the recommended fix (add
  `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` to both profiles).

#### Is the import the 5th `ForceRotate` caller?

- Examined: `grep -rn "ForceRotate" --include='*.go' .`;
  `internal/ingest/writer.go:627-634`;
  `internal/ingest/orchestrator/compact_deletes.go:88-100`;
  `internal/ingest/orchestrator/import_pass.go:207-216`;
  `property-catalog.md` §`shared-writer-multi-producer-seq-integrity`;
  `antithesis/scratchbook/sut-analysis.md:66`.
- Found: exactly two non-test `ForceRotate` call sites — the compactor's
  pre-sweep seal and the import preamble. `sut-analysis.md:66` already lists
  "the timestamp-import preamble (`ForceRotate`)" among the writer's producers,
  and the P0 catalog property names "concurrent `ForceRotate` from the compactor
  **and import**" in its Property field.
- Conclusion: confirmed. Without the import configured, that P0 property's stated
  five-caller premise is short one caller class, and specifically the second of
  its two `ForceRotate` callers. This makes the configuration delta a prerequisite
  for an existing P0 property, not only for the three new ones.
