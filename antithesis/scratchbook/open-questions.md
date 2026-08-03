---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Several questions below turn on whether a tracker-recorded residual or accepted limitation is still intended behaviour; the issue bodies are cited inline where they bear on the answer.
---

# Open questions — interview log

Consolidated from every `(needs human input)` tag across `property-catalog.md`,
`sut-analysis.md`, `deployment-topology.md`, and the 36 evidence files, plus the
one bias escalated by `evaluation/synthesis.md`. Exact duplicates are merged (the
import-scope question appeared three times; fault availability appeared in three
artifacts).

**21 questions.** Ordered by leverage: how many properties or how much work each
one unblocks. Q1–Q6 gate the shape of the whole campaign; Q7–Q16 flip individual
assertion *types* (so a property cannot be written until they are settled);
Q17–Q21 are config, harness, and product facts.

`(partial: …)`-tagged questions are **not** in this file. Those are code
investigations that were started and can be finished without you — 29 of them,
listed per property in the catalog.

## Status

| # | Question | Gates | Status |
|---|---|---|---|
| Q1 | Which fault types are enabled on the tenant? | 10 properties | **ANSWERED** — defaults on; node faults DIY via `anytime_`; clock punted |
| Q2 | Is the Antithesis SDK dependency acceptable? | ~11 properties' sharpest clause | **ANSWERED** — yes, behind a paradedb-style `dst` wrapper |
| Q3 | The escalated bias: how do we want coverage claims justified? | catalog orientation | **ANSWERED** — accept as-is, attention signals only |
| Q4 | Is the operator-triggered timestamp import in scope? | 3 properties (category 11) | **ANSWERED** — yes, as a dedicated crash-loop test template |
| Q5 | Is #300 expected to be fixed before implementation? | 2 properties | **ANSWERED** — not being fixed soon |
| Q6 | Should `/_oracle/*` ship in the production simulator binary? | the whole control plane | **ANSWERED** — moot: merge sim+workload, control plane deleted |
| Q7 | Compaction ENOSPC: retry-forever or crash-loud? | assertion type | **ANSWERED** — descoped; Antithesis can't do disk faults well |
| Q8 | Is shedding a client for *server*-side slowness intended? | assertion type ×2 | **ANSWERED** — intentional; re-aim the property at drop *recovery* |
| Q9 | Is seq→content stability across a restart an intended guarantee? | assertion type | **ANSWERED** — real bug; property ships expected-to-fail |
| Q10 | Is monotonic `witnessed_at` enforced or an environmental assumption? | fix location | **ANSWERED** — live bug (concurrency, not clocks); assert expected-to-fail |
| Q11 | Is a duplicate `#identity` row a violation or accepted at-least-once? | assertion type | **ANSWERED** — licensed; three-way split, none expected-to-fail |
| Q12 | Is the `requireHello` cursor bypass intended? | assertion type | **ANSWERED** — defect by omission; no-hole PASS + v2-policy FAIL |
| Q13 | Wedged subsystem: exit under own power, or accept hard-kill? | property viability | **ANSWERED** — bounded self-exit intended; write it, workload-signalled |
| Q14 | Should a net/http-recovered handler panic be a violation? | assertion type | **ANSWERED** — my premise was stale; fold into liveness |
| Q15 | Should the five `readlog.go` panics stay panics under Antithesis? | failure shape | **ANSWERED** — assert alongside, never replace; ~6 sites + 2 choke points |
| Q16 | Is `{backfill, missing_block}` fail-loud intended? | `Unreachable` validity | **ANSWERED** — verified empty + intended; assert at the counter |
| Q17 | Which `--cursor-lookback` profiles will the campaign run? | 3 properties | **ANSWERED** — two profiles: 36h default + 45s/20s floor-active |
| Q18 | Is HTML-scraping `/status` acceptable, or add `?format=json`? | 1 property's trustworthiness | **ANSWERED** — property DROPPED; `Compare` is enough |
| Q19 | Is a second image with a different zstd dictionary acceptable? | 2 recovery arms | **ANSWERED** — no second image; 4-byte ID patch, two binaries |
| Q20 | Do real v1 consumers still send timestamp cursors to v2? | scope of a contract | **ANSWERED** — my framing was wrong; keep the clause |
| Q21 | Is `partSize` small enough that real downloads are multi-part? | exposure breadth | **ANSWERED** — reframed onto the server-side range contract |

---

## Corrections to these resolutions (2026-08-02, from the reconciliation pass)

Four reconciliation agents re-derived every resolution against the code while updating
the evidence files. They found **six places where a resolution above is wrong or
incomplete.** Recorded here rather than silently patched, because two of them change a
recommended fix.

**C1 — `UpstreamRelayCursor` is NOT persisted in segments, which breaks two things in
Q11.** Verified at `segment/event.go:70-74`, whose own doc comment states it "is not on
any subscriber wire and **the current segment block format does not persist it**", and
at `segment/block.go` (the column set is Seq, WitnessedAt, IndexedAt, Kind plus four
string columns). The oracle can key on it only because `eventLogRecorder` accumulates
events **in-process** via a hook, never through a block decode. Consequences:
- Q11's agreed **clause 3** (`Always` uniqueness per `(DID, kind, UpstreamRelayCursor)`)
  is **not evaluable from the archive.** Re-specified as an in-process `GhostState` map
  in the `OnAppend` closure — which is also the right shape for "scoped to no-crash
  epochs", since a crash clears it.
- **Q11's recommended jetstream-only fix is wrong as written.** "Rebuild the ratchets
  from segment content at `Open` … they carry `UpstreamRelayCursor` and DID in their
  columns" — they carry DID, *not* the cursor. Doing it needs an **on-disk block format
  change**, not the "bounded, local, uses only data already in the archive" the
  resolution claims. **This changes the cost of the fix, not the diagnosis.**
  `(needs human input)` on whether a format change is acceptable, or whether a different
  fix (e.g. deriving from a durable side-index) is preferred.

**C2 — Q11's open reachability question is answered: the no-crash gap+regression erasure
route IS drivable, with zero Antithesis faults.** `internal/simulator/http/faults.go:41-58`
documents `SubscribeReposInjectFault` with *"SwallowNext only: a pure drop — the relay
consumed a seq the subscriber never receives, i.e. a genuine wire-level gap"*, and the
inject and replay faults compose deterministically on one connection. So: swallow the
delete frame, then `RegressToSeq` below it. Promote that route from "possibly
unanalyzed" to a concrete, cheap scenario.

**C3 — Q17's profile definitions omit the tombstone cap, and Profile A as written means
no compaction at all.** Shipped defaults are a 4h interval **and** a cap of 32,000,000,
so "Profile A = shipped defaults" silently kills `cold-replay-spans-compaction-rewrite`
plus the compaction arms of `compaction-watermark-is-honest` and
`compaction-progress-and-tombstone-bound`. **Set `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`
in *both* profiles** so the lookback floor is the only differing variable. Related: the
cap trigger is **not** subordinate to the interval — `runSteadyCompactor`
(`compact_deletes.go:480-521`) selects on both and the trigger arm resets the timer,
bounded only by `minCompactionTriggerSpacing = 30s`. So the **cap** is the binding knob.

**C4 — Q4's CSV staging has no mechanism.** The resolution says "the workload can read
back which records exist and generate the CSV at runtime… writing its CSV into the
confinement dir", but there is **no upload endpoint** — `importTimestamps` takes a
*server-local path*. With the workload in a different container it cannot write there.
Recommended: a narrow bind-mount of the import dir, which defaults to
`<data-dir>/imports` that the crash-loop already requires to be durable, so it adds no
new fault-model assumption. `(needs human input)` — the largest open item on that
property.

**C5 — Q1 and Q14 interact badly, and neither resolution says so.**
`no-unexplained-daemon-exit`'s quiet-window `Always` rested on "node termination cannot
be injected during `ANTITHESIS_STOP_FAULTS`, so a restart in the window is necessarily
self-inflicted." But Q1 makes kills **DIY from an `anytime_` command**, and
`ANTITHESIS_STOP_FAULTS` does **not** suppress the workload's own actions. The window is
therefore **no longer self-enforcing** — the workload must suppress its own kills for
the duration. That is a workload-implementation requirement, not just prose.

**C6 — smaller citation and framing fixes:**
- The `ctx.Err()` fold in `compact_deletes.go` is at **`:403-415`**, not `:405-419` as
  Q7 and the catalog both say (`g.Wait()` at `:403`, fold at `:410-412`).
- `truncateCloseReason` is the **immediately following** function to the drop
  (`handler.go:576-598` vs `:568-572`) and is already used for a close-with-reason at
  `handler.go:400` — so the Q8 fix is even cheaper than stated.
- **`internal/dst` does not exist and the SDK is absent from `go.mod`.** Q2 is a
  decision, not a landed change; files that assume the wrapper should say so.
- **Q2 does not unblock `cold-read-bounded-work-per-batch`'s `Always`.** The natural
  inference is wrong: the blocker is a **missing counter**, not the SDK, and Q5 means
  the counter is not coming.
- **Q6's "still required: the ~50–60 LOC of simulator XRPC additions" is superseded by
  Q18** within the same interview — no simulator endpoints are needed anywhere.
- **Q18's "Compare is enough" is precise only about record *content*.** `Compare` is a
  final-state record-set comparator and by its own comment defers event history to the
  event-log tier, so it does not subsume `firehose-ground-truth-coverage`, and the
  MST-fold and DID-doc→PDS-authority paths are genuinely uncovered. The decision stands;
  the justification should not be overstated.
- **Q17 Profile B may prevent `shed-subscriber-resumes-without-loss` from testing what
  it is named for**: a shed client is >100k behind by construction, so an advancing floor
  routes its reconnect to **re-backfill** rather than resume. Make the reconnect arm a
  Profile A property.

---

## Q1. Which fault types are enabled on the tenant?

**Gates:** crash-kill gates `durable-metadata-never-ahead-of-segment-data`,
`async-backfill-flush-pipeline-crash-safety`,
`resync-tombstone-never-outlives-its-replacement-set`,
`subscriber-seq-content-stable-across-restart`,
`revless-marker-replay-protection-survives-crash`,
`readiness-gate-consistent-across-phase-regression`,
`import-converges-under-crash-and-resubmission`. Graceful termination gates
`bounded-shutdown-with-wedged-subsystem` plus two `Sometimes` clauses elsewhere.
Clock jitter gates `witnessed-at-monotonic-under-concurrent-ingest` entirely and one
path each in `cutover-seam-monotonic-and-gapless` and
`shed-subscriber-resumes-without-loss`.

**Why it matters:** node termination and clock faults are commonly **disabled by
default**. When absent these properties do not fail — they **report PASS**, which
reads as coverage. That is strictly worse than not having written them.

**RESOLUTION (2026-07-28):** The **default fault set is enabled** — so network
faults, congestion, partitions, node hang, and CPU throttling are all available,
which covers the four liveness properties and every widening precondition.

**Node termination is not in the default set, but is reachable DIY**: the workload
can trigger its own node faults from an `anytime_` test command "with a small
amount of work." **Clock faults: punted for now.**

Consequences applied to the catalog:

- The seven crash-kill-gated properties stay in scope, but their fault vector
  changes from "platform node-termination" to "workload-driven kill from an
  `anytime_` command." That is *better* for two of them —
  `revless-marker-replay-protection-survives-crash` and
  `durable-metadata-never-ahead-of-segment-data` need the kill to land inside the
  fsync→pebble-commit window, and a workload-timed kill can be aimed at it
  (e.g. immediately after observing a block-flush metric tick) where a random
  platform kill cannot. Add the timing strategy to those properties' Angle.
- **Caveat that must be carried:** a self-inflicted kill via `docker kill`
  preserves less than a platform node-termination fault does *and* differs in
  what it does to non-durable filesystem state. The already-required
  `Sometimes("a restart observed segment data behind the last pre-crash flush")`
  in `durable-metadata-never-ahead-of-segment-data` becomes **mandatory rather
  than advisory** — it is now the only guard that the kill mechanism actually
  reaches the durability boundary. Q1 does not remove that uncertainty; it moves
  it from the platform to our own kill implementation, where we can at least
  measure it.
- `bounded-shutdown-with-wedged-subsystem`: a workload-issued SIGTERM is the
  graceful variant, so this property is *more* viable than assumed — and the
  workload knows which signal it sent, which resolves the "cannot distinguish the
  two termination variants from outside" vacuity finding. The
  per-`goroutineRoot` instrumentation remains valuable but drops from prerequisite
  to strong preference. **See Q13** for whether the property is worth writing at
  all.
- `witnessed-at-monotonic-under-concurrent-ingest`: the **wire clause is out of scope
  for now.** The SUT-side `validateSegmentWitnessedAtMonotonicity` manifest
  ratchet is the surviving half and it does not need clock faults — it is a
  standing assertion on a documented invariant with zero enforcement. Reclassify
  the property as SUT-side-only and note the wire clause as reactivatable if clock
  faults are turned on later. **See Q10** for where the fix belongs.
- `cutover-seam-monotonic-and-gapless`: loses its headline clock path. The
  documented approximation stands and is now the primary vector — a custom
  `anytime_` fault restarting jetstream with a smaller `--cursor-lookback` moves
  the lookback floor without moving the clock, reaching the all-segments-older
  clamp that refuses every connected v2 client at once. Promote that from
  "partial approximation" to the property's stated mechanism.
- `shed-subscriber-resumes-without-loss`: arm 2 (clock) is dropped entirely, which
  matches the evaluation finding that it was deterministic unit-test territory
  anyway (`slowdetect.go:9` has an injectable `now`). Only the CPU-throttle arm
  remains, and that fault is available.
- The `Preconditions and vacuity` table needs a new row distinguishing
  "platform-provided fault" from "workload-implemented fault", because the
  vacuity story differs: a platform fault absent from the tenant reports PASS
  silently, whereas a workload-implemented kill that never fires is detectable by
  the workload itself and should be asserted on.

---

## Q2. Is the Antithesis SDK dependency acceptable?

**Gates:** every `Unreachable` (12) and 5 of 6 `Reachable` assertions in the
catalog, i.e. the sharpest clause of roughly 11 properties. Also thread-pausing
faults, which need coverage instrumentation.

**Why it matters:** `AGENTS.md` maintains an explicit 10-entry dependency
whitelist and `github.com/antithesishq/antithesis-sdk-go` is not on it — so this
is a policy decision, not an implementation detail. It also conflicts with the
Dockerfile's deliberate posture: the SDK requires `CGO_ENABLED=1` while the
production image is `CGO_ENABLED=0` static distroless. Day-1 realised assertion
mix without it is 43 `Always` / 32 `Sometimes` / **0 `Reachable` / 0
`Unreachable`** — nothing guiding exploration.

Two facts that make the ask easier: the SDK ships a `no_antithesis_sdk` build tag
that stubs it for production builds, and `setup_complete` can be emitted with
**zero dependency** by writing one JSONL line. One that makes it harder:
cataloging via the instrumentor is *required* for the assertion types to work at
all. And one free win: `go list -deps ./cmd/jetstream` confirms the production
binary does **not** depend on `internal/client`, so client-side SDK assertions
cost nothing in the SUT image regardless of what you decide here.

**RESOLUTION (2026-07-28):** **Acceptable** — with a specific safety requirement:
copy the pattern of paradedb's `dst` crate
(<https://github.com/paradedb/paradedb/tree/main/dst>) so the whole SDK surface
"cleanly compiles out of the codebase when the feature is not set."

I inspected it. It is a Rust crate, 362 lines in a single `src/lib.rs`, whose
`Cargo.toml` states the contract exactly: *"Off by default the crate compiles to
nothing; `enabled` links the SDK + coverage shim."* The mechanism is a
paired-definition discipline — every public item is written twice, once under
`#[cfg(feature = "enabled")]` with a real body and once under
`#[cfg(not(feature = "enabled"))]` with an empty one — and the SDK is an
`optional = true` dependency pulled in only by that feature. It wraps both
`antithesis_sdk` and an `antithesis-instrumentation` coverage shim that "provides
the sancov symbols and loads libvoidstar at runtime."

**Go translation.** Build tags rather than Cargo features: an `internal/dst`
package with `dst_enabled.go` (`//go:build antithesis`) and `dst_stub.go`
(`//go:build !antithesis`), both exporting the same API, with the SDK import
appearing only in the enabled file. Production code calls `dst.Always(...)` /
`dst.Sometimes(...)` / `dst.Reachable(...)` and never imports the SDK directly —
which is also what keeps the assertion sites reviewable as ordinary jetstream code.

**One caveat that does not exist in Rust and must be stated against the
`AGENTS.md` whitelist concern:** a Go build tag removes the SDK from the *compiled
binary*, but **not from `go.mod`/`go.sum`**. `go mod tidy` resolves across build-tag
configurations, so the module stays in the dependency graph and is still downloaded
and checksum-pinned even for a default build. So this satisfies "not linked into the
shipped artifact" but not "absent from the module graph." If the whitelist's intent
is the latter, the wrapper alone does not deliver it — the ways to get there are a
separate module under `antithesis/` with its own `go.mod`, or vendoring the shim.
Worth confirming which reading applies; logged as a follow-up rather than a blocker,
since the wrapper is the right structure either way.

**Two things worth stealing beyond the compile-out mechanism:**

1. **`GhostState<T>`** — state that exists *only* when DST is enabled (a real `T`
   under the feature, `PhantomData` without it) plus `observe!` helpers to assert
   over it. Directly useful here: several properties need bookkeeping that should
   not exist in production — `subscriber-seq-content-stable-across-restart`'s
   `seq → payload-hash` map, `unrepresentable-data-dropped-never-coerced`'s ledger
   mirror, and the per-`goroutineRoot` exit-latency timers. Under the stub build
   those allocate nothing.
2. **The paired-definition discipline itself** is what makes "assertions are safe
   in production code" auditable — a reviewer sees the no-op arm next to the real
   one rather than trusting that a vendor SDK degrades gracefully.

**Consequences for the topology:** the two-image plan survives and gets simpler.
Same `Dockerfile`, one extra build arg flipping `-tags antithesis` +
`CGO_ENABLED=1` + a glibc base (`distroless/base-debian12` rather than `static`);
the default build path stays byte-for-byte what ships today. All 12 `Unreachable`
and 5 of 6 `Reachable` assertions return to scope, along with coverage-guided
exploration and thread pausing — the latter being the best available tool for the
still-unlocated race in **#308**.

---

## Q3. The escalated bias: how do we want coverage claims justified?

**Gates:** the orientation of the whole catalog.

**Why it matters:** `sut-analysis.md` correctly discounts issue density
("measures where the author looked") and then uses **mutant** density — curated by
the same author — as a coverage measurement in six places. Evidence against
treating it that way, all from `testing/mutation/RESULTS.md` and #35: the driver
**stops at the first killing tier**, so `KILLED` never attributes detection to the
tier being reasoned about; one recorded campaign result was proved **vacuous** at
the end-to-end tier; 8 of 51 mutant ids are retired, one noting "no single-edit
replacement exists"; m003 is `SURVIVED (accepted-benign)`. "43/43 KILLED" is a
curated set, not a measurement.

Compounding it, #57's rejection is right in conclusion but wrong in warrant: the
body's section is headed verbatim `## Leading hypothesis (unverified)` and the
discriminating measurement was never taken, while #35 records the same recurring
symptom *was* real (#156). The arc is **true positive dismissed as harness
artifact → assertion deleted → same symptom later proved a real data-loss bug.**

Options: (a) accept as-is, treating mutant counts as attention signals — the
softening language is already applied; (b) re-run discovery oriented on "where
would a defect be invisible regardless of what the harness claims" rather than
"where is there no mutant"; (c) extend the mutation campaign with mutants
targeting the paths these 35 properties claim to cover and require it to kill
them — the only option that produces evidence rather than opinion.

**RESOLUTION (2026-07-29):** **Option (a) — accept as-is, treat mutant counts as
attention signals only.** The softening language is already applied throughout the
catalog and `sut-analysis.md`, so no rewrite is needed. Recording what this decision
does and does not buy, so it is not re-litigated later:

- **What stands:** the catalog's *targets* are unchanged, and most of them do not
  rest on mutant counts at all. The properties justified by a validated production
  incident (#289, #299, #244, #262, #156, #300, #190) or by an explicitly claimed
  guarantee in `docs/README.md`/`specs/invariants.md` are unaffected by this
  decision — that is the large majority.
- **What is now explicitly unmeasured:** the *strength* claims. When a property
  says "`internal/xrpcapi` has zero mutants" it means "nobody has probed here,"
  not "a defect here would survive the existing suite." Six clauses in the catalog
  read that way and are flagged as such.
- **The residual risk this accepts:** a property could be implemented, go green,
  and be believed — while the existing suite would have caught the same defect
  anyway. That is wasted effort rather than a false negative, so it is a cost
  question, not a correctness one. Evaluation already found five concrete
  instances (which is why `did-markers`, `cursor-policy`, and `v2-zstd` were
  demoted and `segment-generation-changes-under-active-download` was merged), so
  the mechanism for catching those is a careful read of existing tests per
  property at implementation time — not a campaign extension.
- **Deliberately not doing:** adding mutants for the 35 properties' paths. If a
  future implementer wants that evidence for a specific property, the machinery
  exists (`testing/mutation/`, `just mutation-baseline`) and the per-property
  route is cheap; it just is not a precondition for this catalog.

**Consequence for #57:** the separate half of this bias — that the #57 rejection
is right in conclusion but wrong in warrant — is *not* resolved by "accept as-is,"
because it is a factual matter rather than an orientation one. It stays recorded in
`evaluation/synthesis.md` §B1.3 and in the `sut-analysis.md` verified-negatives
list, where the conclusion (do not build a property on #57) is stated with the
correct warrant (maintainer dismissal + deleted assertion + the real bug turning
out to be #156), rather than the incorrect one (the issue body disproves itself).
No further action.

---

## Q4. Is the operator-triggered timestamp import in scope for this campaign?

**Gates:** all three properties in category 11
(`imported-timestamp-survives-rewrite`,
`import-patch-is-a-generation-change-source`,
`import-converges-under-crash-and-resubmission`), and one clause of
`shared-writer-multi-producer-seq-integrity` (its stated five-caller premise is
short one caller class without an import running).

**Why it matters:** genuinely unresolvable from code, docs, issues, or the
scratchbook — nothing scopes an Antithesis campaign boundary. The subsystem is
~3,166 non-test LOC with **zero properties and zero mutants**, is the only path
besides compaction that mutates a sealed segment in place, and #269 records the
missing coverage as an unchecked DoD item ("Oracle coverage for
import-then-rewrite — currently absent, why this went unnoticed"). Against
including it: it is operator-gated, off by default, and needs two env vars plus a
baked CSV plus a ~40-line generator to reach.

**RESOLUTION (2026-07-29):** **In scope, as a dedicated crash-loop test template**
— conditional on the import being incremental and crash-safe by design, which was
then **verified in code**:

- `checkpointSegmentLocked` durably records a per-segment done-set in pebble, and
  `loadDoneSegments` (`internal/importer/store.go:112`) reads it on resume so
  already-patched segments are skipped → **incremental**.
- `pause` leaves the job record non-terminal with `import/current` set, so the next
  process boot auto-resumes from the checkpoint (`ResumeIncomplete`).
- A checkpoint-write failure aborts the job loudly — the comment at
  `internal/importer/importer.go:541-544` states the reasoning: *"A pebble write
  failure is returned so RunImport aborts the job (resume safety lost -> stop
  loudly)."*
- `segment.Patch` is atomic per segment (tmp-write → fsync → rename → dir-fsync)
  and re-application produces zero mutations → **idempotent**.

**The agreed test shape** (better than what the gap-fill agent specified, which was
a single crash plus re-submission): seed segments and a CSV, start the import, then
**loop random crashes until the job reports all timestamps applied**, and assert
convergence. This is crash-torture of an incremental idempotent job, which is
squarely what fault injection is for and is beyond the existing strict-FS tier's
four named `CrashPointPatch*` seams on a `vfs.MemFS`.

**Two mechanical corrections to that shape:**

1. It is **not a standalone command** — it is a bearer-authenticated XRPC POST
   against a live steady-state server, gated on `Ready`. So the loop crashes the
   whole SUT container repeatedly and relies on boot-time auto-resume, rather than
   re-invoking a CLI. A submit before steady state returns `503 ImportNotReady` and
   creates no job record, so the template must gate on phase first.
2. This shape **removes the baked-CSV and generator complexity** from the config
   delta. Since the workload is already running against a live server, it can read
   back which records exist (via the client or `listRepos`) and generate the CSV at
   runtime — no need to derive triples offline from a pinned
   `JETSTREAM_SIM_SEED`/`JETSTREAM_SIM_INITIAL_RECORDS`, and no image change to
   bake a file. Still needed: `JETSTREAM_TIMESTAMP_IMPORT_TOKEN` and
   `JETSTREAM_TIMESTAMP_IMPORT_DIR`, plus the workload writing its CSV into the
   confinement dir.

**Scope split within the category, from the backplane/Antithesis-fit analysis that
preceded this answer:**

- **`import-converges-under-crash-and-resubmission` — in, and is the template
  above.** Reshape it from "one crash + one re-submission" to "N random crashes
  until convergence." Keep the three documented-path `Sometimes` clauses (the
  `SkipBucket` resume arm, the terminal-failure re-submit contract, and the
  `ErrClosed` accepted limitation, which **must** be reachable because asserting it
  never happens would contradict `specs/gotchas.md`).
- **`import-patch-is-a-generation-change-source` — in.** It is nearly free and it
  **corrects three existing properties**: an import `Patch` changes a sealed
  segment's generation (new header checksum, new ETag, same index) while
  `jetstream_compaction_segments_rewritten_total` stays flat, so
  `cold-replay-spans-compaction-rewrite`'s conjunct *mis-reports* during an import,
  and both download properties' stated "requires a compaction rename" is
  incomplete. Also the only way to reach the `withRewriteLock` import↔compaction
  contention, a bare mutex whose entire correctness argument is a doc comment.
- **`imported-timestamp-survives-rewrite` — keep, but expect the deterministic
  half to move.** Its headline mechanism (#269: update→compaction, or
  resync→compaction, erases the imported value) is a **sequencing** bug, not a
  timing one — #269's body says both scenarios were "confirmed with executable
  tests against the real patch → tombstone → rewrite pipeline," and #269's own DoD
  asks for an **oracle tier**, not a DST campaign. The crash-loop template covers
  the durability half; the erasure half is cheaper and more reliable as the oracle
  tier the repo already owes itself. Recorded as repo work outside this campaign.

**Also noted and not resolved by this answer:** the per-append `Stamp` call sits
inside `w.mu` on the universal append path doing 1–3 pebble `Get`s (plus a payload
CID recompute on a `specific_version` hit), gated per *collection* — so one CSV
line naming `app.bsky.feed.post` puts that cost on essentially all traffic. That is
a **benchmark**, not a fault target, and it is structurally #289's shape. Flagged in
the property's open questions as deserving its own throughput guard rather than an
Antithesis property.

---

## Q5. Is #300 expected to be fixed before these properties are implemented?

**Gates:** `cold-read-bounded-work-per-batch` (determines its whole shape) and
one arm of `shed-subscriber-resumes-without-loss`.

**Why it matters:** if #300 is being fixed, `cold-read-bounded-work-per-batch`
inverts into a regression guard on the fix, and the fix will almost certainly add
the per-work counter that makes its `Always` implementable at all. If it is not
being fixed, only the `Sometimes` is implementable and the property's value is
reachability evidence for an open issue. Also: a fix removes the throttling arm of
`shed-subscriber-resumes-without-loss`, leaving only the clock arm.

**RESOLUTION (2026-07-29):** **Not being fixed soon.** So the mechanism stays live
for the duration of the campaign, which resolves both properties' shape:

- **`cold-read-bounded-work-per-batch` drops to `Sometimes`-only, and is
  demoted.** Its `Always` on bounded work-per-delivered-event is **not
  implementable today** — nothing exports active-path decompressed bytes or
  per-batch walk cost, and a workload-side throughput proxy conflates network
  latency, CPU throttling, and the defect itself. Since the fix (which would almost
  certainly add that counter) is not coming, the property's honest content is
  reachability evidence: *the degenerate regime was entered.* That is worth having —
  it demonstrates Antithesis can reach #300's conditions — but it is not a bound,
  and the catalog should not imply otherwise. Already the weakest of three siblings
  on this mechanism per `property-relationships.md`; this confirms it as the one to
  drop first under budget pressure.
- **`consumer-isolation-under-pathological-peer` becomes the primary of the pair.**
  It needs no new counter (all measurement is client-side, since every
  `internal/subscribe` metric is process-global with no per-connection label), needs
  no fault beyond the defaults (the pathology is a query parameter), and it targets
  the shape production actually hit — #300's measurement was *10 cold subscribers*,
  a mixed-population effect, not a single-client bound. With #300 unfixed, the
  ~1 core per pathological subscriber it measured is a standing property of the
  system rather than a transient, so the isolation question is live.
- **`shed-subscriber-resumes-without-loss` survives on the throttle arm.** Worth stating
  explicitly because Q1 punted clock faults and Q5 keeps #300 open — the *opposite*
  outcome would have gutted it. As it stands: the clock arm is out (Q1, and
  evaluation had already found it deterministic unit-test territory via
  `slowdetect.go`'s injectable `now`), and the CPU-throttle arm is in, resting on
  #300's ~340 events/s per subscriber sitting only ~68× above the 5 events/s drop
  floor. Throttling closes that margin, and the detector is blind to the cause
  because it measures the client's cursor progress and never the cost the client
  imposes.

**Consequence worth carrying into implementation:** with #300 unfixed, three
properties (`cold-read-bounded-work-per-batch`, `shed-subscriber-resumes-without-loss`,
`consumer-isolation-under-pathological-peer`) all depend on the *same* live
mechanism, so a single #300 fix mid-campaign would invalidate or reshape all three
at once. Also, per the `no-unexplained-daemon-exit` open question, #300's CPU burn
and the predicted unbounded tombstone growth both surface as an indistinguishable
exit-137, so those two properties can steal each other's evidence — resolvable only
by watching `process_resident_memory_bytes` before death.

---

## Q6. Should `/_oracle/*` ship in the production simulator binary behind a flag?

**Gates:** the entire control plane — ground-truth transport, marker generation,
and application-protocol fault arming. Four property clusters depend on it.

**Why it matters:** the repo's own precedent says yes —
`GET /_oracle/firehose-tip` already exists in `internal/simulator/http`, gated on
a `HandlerOptions` flag, namespaced off the xrpc surface so it cannot collide with
a lexicon method. Following it means ~150 LOC plus flipping
`cmd/simulator/main.go:128` from `NewHandler` to `NewHandlerWithOptions` behind
`--oracle-control`. The counter-argument is blast radius: it puts
ground-truth-dumping and traffic-generating endpoints in the shipped simulator
binary. The simulator is dev/test-only and not in the Dockerfile today, which
weakens that objection considerably.

**RESOLUTION (2026-08-02): the question is moot — the control plane is deleted.**
The user's counter-proposal: if the control plane exists only to cross a process
boundary, **merge the simulator and the oracle workload into one process.** Correct,
and it removes ~150 LOC plus three protocol designs.

**Revised topology — same container count, seam moved:**

```
[ jetstream ]          [ sim + oracle workload ]        [ thin client driver ]
   the SUT              world by Go pointer;             real Go client;
                        privileged client;               unprivileged client;
                        drives world + /metrics          independently faultable
```

**What merging wins:** `GroundTruthFromWorld(w)` and `Compare` operate on full
payloads in-process — no digest-then-drill-down protocol, no ~20 MB JSON per fetch,
no pagination against the firehose ring (whose default 10,000-entry cap was a live
trap). `world.Generate{AccountDelete,Sync,AdversarialOp,…}ForTest` become direct
calls, which alone unblocks the four property clusters that were gated on
`/_oracle/generate`. `FaultPlan` is mutated directly. And it removes a
false-positive source: with the simulator as its own fault domain, Antithesis could
partition the *workload from the simulator*, breaking ground-truth reads for reasons
unrelated to jetstream.

**What merging would have cost, and why the third container stays.** Faults are
container-level, so sim+workload in one container makes the client↔jetstream link
and the upstream↔jetstream link **the same link** — client-path faults become
indistinguishable from upstream-path faults. That would re-inherit precisely the gap
the in-repo oracle admits to (`client_observer_test.go:150-156`: "the swarm faults
target the upstream relay→jetstream path, not the client→jetstream path"), damaging
`backfill-loss-is-never-silent`, `ranged-download-never-splices-generations`, and
the client half of `readiness-gate-consistent-across-phase-regression`.

The resolution is that those three check the client's own behaviour against
**server-advertised state** (`listSegments`, ETags, a reference subscriber) rather
than against world ground truth — so they do not need the world, and a thin
unprivileged client container serves them while staying freely faultable.

**The organising principle, in the user's framing:** both non-SUT containers are
clients; they differ in *vantage point*, and therefore in what they can assert and
what may safely be done to them.

| | sim + oracle workload | thin client driver |
|---|---|---|
| Role | upstream **and** reader | reader only |
| Knows | ground truth (it published the events) | only what the server advertised |
| Asserts | absolute fidelity | relative / self-consistency |
| Also does | drives the world, arms faults, submits the import, polls `/metrics` | drives downloads and subscriptions, incl. the pathological peer |
| Fault posture | **must not be killed** — holds the world | freely partitioned, throttled, disconnected |

Property split, approximately: fidelity + liveness + import + marker-generation
properties in the privileged container; the serve-path, cursor, egress, cutover and
isolation properties in the thin client. `consumer-isolation-under-pathological-peer`
puts **both** the honest cohort and the pathological peer in the thin client, which
is where the earlier "no fourth container" decision lands — the adversary must be a
controlled variable, not its own fault domain.

**Three consequences to carry into implementation:**

1. **Ground-truth comparisons belong in quiet windows.** The privileged container
   shares a fault domain with the upstream link, so an upstream fault also disrupts
   its own client reads. Most of those assertions were already
   `ANTITHESIS_STOP_FAULTS`-scoped, so this is largely confirmation.
2. **The thin client must be resumable if killed.**
   `subscriber-seq-content-stable-across-restart` keeps a `seq → payload-hash` map
   that must survive a *jetstream* kill. A partition or throttle preserves it; a
   node-kill of the client container does not. Either exclude that container from
   kills or checkpoint the map.
3. **Never kill the privileged container.** It holds the world; killing it destroys
   ground truth mid-run, producing a false positive rather than a finding.

**Knock-on deletions from `deployment-topology.md`:** the entire "The `/_oracle`
control plane" section, the ground-truth transport options table, the payload-sizing
analysis, and the firehose-ring pagination trap. **Knock-on additions:** the merged
container needs `internal/simulator/world` *and* `internal/oracle` in one main
package (both are in-module, so this is a `cmd/` target, not a new module), and
`cmd/simulator`'s existing `NewHandler` call site is no longer the blocker it was —
the merged binary constructs its own handler with whatever `HandlerOptions` it wants.

**Still required, unaffected by the merge:** the ~50–60 LOC of simulator XRPC
additions (`getLatestCommit`, `getBlocks`) for
`archive-root-matches-authoritative-commit` — those are endpoints *jetstream* calls,
not the workload, so the process boundary was never what blocked them. See Q18.

---

## Q7. Compaction ENOSPC: is retry-forever intended, or should it be crash-loud?

**Gates:** the assertion type in `compaction-progress-and-tombstone-bound`.

**Why it matters:** `WrapDiskFull` emits "fatal persistence error: disk full
while … then restart jetstream" — and then `runSteadyCompactor` logs that error
and retries forever by design ("A pass error must never tear down the daemon").
The ingest path *does* crash loud on ENOSPC; compaction and timestamp-import do
not. The two readings give **opposite verdicts on the same run**, so the assertion
cannot be written until this is settled. Related: `Tombstones.Evict` is called
only *after* the watermark commit succeeds, so every failing pass evicts nothing
while `Observe` keeps adding — and the cap is a *trigger*, not a ceiling.

**RESOLUTION (2026-08-02): descoped — ignore disk faults for now.** Antithesis has
no good way to simulate ENOSPC, so the question does not need answering for this
campaign. It stays open as a maintainer question for the repo (the shared
`WrapDiskFull` message says "fatal … then restart jetstream" on a path that logs and
retries forever, which is at minimum an operator-facing inconsistency), but no
property depends on the answer now.

**This is a division of labour rather than a coverage gap.** ENOSPC is already
covered where it can be injected deterministically: `segment.IOFaultInjector` wraps a
chosen errno at a chosen (op, ordinal), and the topology already retains that seam as
"uniquely valuable — Antithesis has no equivalent primitive." The existing
segment-fault tier drives ENOSPC end-to-end through a real runtime including the
disk-full operator message. So Antithesis simply does not duplicate it.

**Three clauses die; two properties survive with a changed fault vector:**

- **`compaction-progress-and-tombstone-bound`** keeps its progress arm but changes
  how failure is induced: not ENOSPC, but **ctx cancellation and crash** — a node
  hang expiring mid-`segment.Rewrite`, or a crash-kill mid-pass, both of which
  exercise the `ctx.Err()` fold at `compact_deletes.go:403-415` that exists
  precisely so a cancelled chunk cannot commit its watermark. CPU throttle
  contributes slowness, not failure, so it widens the window without producing the
  error.
- **Its tombstone-memory arm becomes weakly reachable and should be flagged.**
  Unbounded growth needs *sustained* pass failure, and without ENOSPC the available
  inducers (crash, hang) are episodic rather than sustained — after each one the
  next pass succeeds and `Tombstones.Evict` runs. Keep the `Always` bound as a cheap
  standing check, but do not claim it exercises the leak; the honest statement is
  that the leak's precondition is not reliably reachable in this environment.
- **`import-converges-under-crash-and-resubmission`** is unaffected in its main
  shape, because Q4 already reshaped it from "one terminal failure + re-submit" to a
  **crash-loop until convergence**, which runs on auto-resume rather than on a
  terminal failure. Only its `Sometimes` on the terminal-failure-then-re-submission
  contract loses its trigger — ENOSPC on the patch path was the one deterministic
  way to produce it. Mark that clause unreachable in this environment; the
  `ErrClosed` graceful-shutdown `Sometimes` is unaffected since it is a race, not a
  disk condition.

---

## Q8. Is shedding a client for *server*-side slowness intended?

**Gates:** assertion type in both `shed-subscriber-resumes-without-loss` and
`consumer-isolation-under-pathological-peer`. Batched because they are the same
question from two directions.

**Why it matters:** `slowDetector.observe` receives only the subscriber's cursor —
no term for how long `Tail.ReadFrom` took, no hot/cold distinction, no cold-path
exemption — so the measured rate is `min(client speed, server speed)` charged
entirely to the client. If shedding is intended, the honest assertion is a bounded
*rate* of drops and the finding is that the metric is an operator's only warning
that honest clients are being shed. If not, `Always(no honest client closed)`
stands and today's behaviour is the defect. Second half: `internal/subscribe/doc.go`
bounds only **memory**; nothing anywhere bounds **CPU**, so
`consumer-isolation-under-pathological-peer` tests an *unclaimed* guarantee —
is CPU non-isolation a defect or an accepted trade?

**RESOLUTION (2026-08-02): intentional server protection — and the important
consequence is about our own clients, not about jetstream.** The user's reading is
that explicit shedding code is deliberate protection against slow clients, and that
**Antithesis will make our workload clients slow at some point via packet-delay
faults**, so the harness must treat being dropped as expected behaviour.

Verified explicit and deliberate: a dedicated `slowDetector` type
(`internal/subscribe/slowdetect.go`), a metric named `adversarial_drops_total`, and
a documented trigger condition. It is also **more forgiving than a naive rate
check** — `:14-16` requires the client to be *continuously* both far-behind
(`lag > lagThreshold`, pinned at 100,000) **and** below `minRate` (5 events/s) for a
**full sustained window** (60s), and *any* batch where the client is caught up or
advancing at/above the floor resets the streak anchor. So transient packet delay
will not trip it; only sustained congestion will.

**`shed-subscriber-resumes-without-loss` is re-aimed, not deleted.** Its
`Always(no honest client is dropped)` would be a **guaranteed false positive** under
this environment — our clients will legitimately become slow clients and legitimately
be shed. The valuable property in the same place is the recovery contract:

> A subscriber dropped by the adversarial-rate detector reconnects and resumes with
> no loss and no duplication beyond at-least-once.

That is genuinely Antithesis-shaped (the drop only happens under sustained real
degradation), it tests a path nothing exercises today, and it cannot false-positive.
Rename to something like `shed-subscriber-resumes-without-loss`.

**A real observability gap surfaced while verifying this.** The drop is a bare
`return` at `handler.go:568-572` — server-side it increments the counter and logs
`"dropped adversarially slow subscriber"`, but the client just sees the connection
close, with **no close frame and no reason**. So a client cannot distinguish "the
server shed me" from "the network dropped me," which means our workload cannot
classify its own disconnects. This is worth raising as a small product improvement
(a close frame with a reason, per RFC 6455 §5.5.1 — the file already has
`truncateCloseReason` for exactly this purpose two functions below). Until then the
recovery property must infer the cause by correlating with
`jetstream_subscribe_adversarial_drops_total`, which is process-global and unlabeled,
so attribution is best-effort with a single dropped client at a time.

**`consumer-isolation-under-pathological-peer` is unaffected, and its existing
design already handles this.** Its measurement runs in **paired windows inside one
`ANTITHESIS_STOP_FAULTS` quiet period** — with faults off, no client is artificially
slow, so a drop or a throughput collapse in that window is attributable to the
pathological peer rather than to packet delay. That was chosen to remove the
throttling confound and it removes this one for free. The CPU-non-isolation half of
the question stays open in the weaker sense: nothing bounds per-client CPU, and the
property tests an unclaimed guarantee — but with #300 unfixed (Q5) that is a live
condition worth measuring regardless of whether it is later called a defect.

**Carry into the harness design:** every workload client must treat an unexplained
disconnect as routine and reconnect from its last seq. Any property asserting on
delivery continuity has to be written against the *reconnecting* client's merged
stream, not against a single connection.

---

## Q9. Is seq→content stability across a restart of the same instance an intended guarantee?

**Gates:** assertion type and scope of
`subscriber-seq-content-stable-across-restart` (P0).

**Why it matters:** the docs claim at-least-once, inclusive cursors, and
instance-local seqs, and say seq values do not transfer across *instances* — they
never address restarts. But `specs/client.md` says the bundled client dedups by
seq (`ev.Seq <= lastSeq → drop`), which **only makes sense if the guarantee
holds**. If seqs can be rebound after a crash, the client's own dedup guarantees
it silently discards rows it never saw. If the answer is no, the property rescopes
to the durable-archive claim and this becomes a documented client caveat. If yes,
the fix is gating hot-tail delivery on `readLog.DurableSeq()` — which the design
note explicitly declined.

**RESOLUTION (2026-08-02): a real bug. The property ships expected-to-fail, and
that failing run is the deliverable.** Delegated to a fable sub-agent for
independent reasoning; its analysis is summarised here with the discriminating
citations.

**The `docs/README.md:161` claim is contradicted as written** — "sequence numbers
will never go backwards or be duplicated … (even on crash and restart)" holds only
for *durable* seqs. That the strong form was **intended** is overdetermined:
`writer.go:197-226`'s recovery reconcile is built specifically to prevent seq reuse
("this floor IS a corruption safety net", writer.go:116; "reuse seqs those lower
segments already own — the exact corruption this recovery path defends against",
writer.go:183), but it computes its floor from durable evidence only
(`ScanMaxSeqFS`, checksum-verified sealed headers), so it structurally cannot see
delivered-but-not-yet-durable seqs.

**Correction to a fact this analysis was seeded with — and the truth is worse.** The
park-on-future-cursor path (`readlog.go:206-208`) is *not* what fires on reconnect;
it applies only to an already-connected subscriber. A restart kills the socket, so
the reconnect goes through `ResolveCursor`, where `cursor >= NextSeq` silently
resolves to `ModeLive` (`cursor.go:165-167`, `handler.go:356-358`) — start at tip,
`Clamped=true`, no error. **So the server itself walks past `(tip, lastSeq]`**,
which by `docs/README.md:74`'s own definition ("if the server holds a matching event
and walks past it without delivering it, that's a bug") is a **server-side
at-least-once violation**, not merely an artifact of client dedup. Both paths are
silent, so the original conclusion stands, but the mechanism and the culpability
both change.

**The design note never adjudicated it.** `specs/notes/2026-07-05-readable-log-writer-design.md`
never mentions crash or restart. The implementation note
(`2026-07-06-readable-log-implementation-design.md:219-224`) has a "Restart" bullet
covering only ring bootstrap and concludes *"Confirmed no change needed"* — correct
about what it examined, and insufficient. The hazard also **predates the readable
log**: the pre-#248 ordered sink likewise fired at append time before fsync, so the
readable log inherited it rather than creating it. `specs/invariants.md` is silent
on seq→content stability.

**Blast radius.** ≤ `MaxEventsPerBlock` (4096) delivered-but-non-durable events at
any instant; ~1.4–4 s at the design notes' 1–3k ev/s figure, expected exposure about
half a block. **Crash-kill only** — graceful shutdown is safe, because
`Writer.Close` (writer.go:256-277) fsyncs the pending block then commits the
terminal durable batch. The bundled client carries `lastSeq` across reconnect
(`internal/client/live.go:366-374`, pinned by `live_test.go:368`) and drops
`ev.Seq <= lastSeq` (live.go:297), so post-restart it silently discards up to ~4k
events — and they are *different rows* than the ones it saw at those seqs.

**Two independent findings, both worth filing separately:**

1. **The documented 30-second block flush does not exist.** `docs/README.md:157`
   promises a flush at 4096 events *or* 30 s elapsed. The timer was explicitly
   deferred in `specs/notes/2026-05-21-live-firehose-consumer-design.md:24` and never
   landed — no flush ticker anywhere in `internal/ingest` or `internal/jetstreamd`
   (the only steady-state `Flush` callers are merge, `ForceRotate`/compaction, and
   `Close`). So the exposure window is **unbounded in wall-clock** on a firehose
   stall, not the few seconds the event count implies. Fix the timer or fix the doc.
2. **v1 consumers split two ways.** Those resuming by `time_us` (≥1e15 namespace)
   are largely immune — replayed events get fresh `witnessed_at` and the time cursor
   translates to a seq at or before their position. But the v1 envelope also emits
   `cursor: evt.Seq` (`internal/subscribe/encoder.go:82`), so a v1 client resuming
   from *that* field observes seqs going backwards on the wire — directly
   contradicting the v1-swap promise at `docs/README.md:727` ("ensuring that cursors
   only go forward").

**Recommended fix — seq leasing, not durable-gated delivery.** Do not relitigate the
design note's rejection of gating delivery on `DurableSeq()`; that would add up to a
full block-fill of latency (unbounded, per finding 1) to the live tail, which is the
product. Instead, in the durable batch that already exists
(`commitDurableBatchLocked`, writer.go:873), commit `seq/next` as a **ceiling**
(`committed nextSeq + MaxEventsPerBlock`, or a second key in the same batch), and
have `Open` reconcile to `max(durable evidence, leased ceiling)`. Re-ingested events
then always land *above* any seq that could have been delivered, so rebinding becomes
a permanent **gap** rather than a collision — and clients already tolerate gaps,
since compaction leaves holes in history. Cost: a few lines, ≤4096 phantom seqs per
crash, a docs update. The reconnecting subscriber then has a *past* cursor, replays
through the gap, and at-least-once is restored with seq dedup still sound. Optional
belt-and-braces: make the v2 future-cursor case a loud 400, symmetric with
`CursorTooOldMarker` — with leasing it should become unreachable except for
fabricated cursors.

**Also worth doing independently:** add a seq→content stability entry to
`specs/invariants.md` (it is currently an intended guarantee that no document
states).

**Property shape — split, and expected to fail today.**

- **`Always` (safety, primary):** using the workload's out-of-container
  `seq → payload-hash` map — when an event arrives at seq N and N is already in the
  map, the hash must match. *Absence is allowed* (a phantom/gap seq never redelivered
  is exactly what leasing produces); a **conflicting hash** is the violation. Add the
  cold twin: a post-restart `?cursor=N` replay of a previously-mapped seq returns the
  same hash or a gap, never a different row. **On current code this is expected to
  fail under the `anytime_` crash-kill from Q1 — that failing run is the evidence
  that justifies the fix.** After leasing lands it becomes the permanent regression
  guard.
- **Second, cheaper `Always`:** on every post-restart reconnect, the first *novel*
  event delivered has a seq strictly greater than the workload's pre-crash maximum
  delivered seq — the wire form of "seqs only go forward."
- **`Sometimes` (mandatory anti-vacuity):** a crash occurred while delivered seqs
  exceeded the durable watermark — concretely, after restart the workload observed a
  server tip at or below a seq it had already recorded. Without it a green `Always`
  is vacuous, and the oracle's deliberate upstream-cursor normalisation is proof that
  this bug class can pass every existing tier untouched.

The workload holding the map **outside** the SUT container is load-bearing: the bug
exists only from the subscriber's vantage point, so that is the only place it can be
judged from.

---

## Q10. Is monotonic `witnessed_at` a guarantee jetstream enforces, or an environmental assumption?

**Gates:** where the fix goes for `witnessed-at-monotonic-under-concurrent-ingest`; the
property runs either way.

**Why it matters:** `specs/invariants.md` lists "every event in `seg_N` was
witnessed before every event in `seg_N+1`" among seven rules that "must never
break", and `docs/README.md` §8 says it "has to stay honest and monotonic with the
sequence number" — yet **nothing enforces it**. The manifest validates *seq*
monotonicity on every refresh with no witnessed-at analogue, three `sort.Search`
call sites depend on the ordering, and `cursor.go` *silently falls back* on the
inconsistent case rather than failing loud. Sealed segments are immutable, so one
clock excursion bakes a bad envelope in forever. `specs/gotchas.md` — the
designated home for accepted limitations — has no clock entry. Sub-question: under
a backward jump, "honest" and "monotonic" conflict; which wins?

**RESOLUTION (2026-08-02): a live bug — and it is a *concurrency* bug, not a clock
bug.** Delegated to a fable sub-agent, whose central finding I then verified
independently because it is a claim about a present defect.

**The invariant is violated today, in normal operation, with a perfect clock.**
Three legs, all confirmed by reading the code:

1. `internal/ingest/backfill/handler.go:111` takes `now := h.now().UTC()` **once per
   repo**, before the MST walk, and holds that single stamp for every event in it.
2. atmos documents the concurrency contract explicitly
   (`atmos@v0.2.14/backfill/handler.go:10-12`): *"Implementations must be safe for
   concurrent use: the engine calls HandleRepo from its worker pool."*
3. **`DefaultBackfillWorkers = 100`** (`internal/jetstreamd/options.go:23`) — fable
   said 16, which is the *retry* pool (`retry.go:29`); the main backfill pool is 100,
   so the effect is larger than its analysis assumed. Batches flush mid-walk every
   1024 records (`handler.go:182`) into the **shared** writer, which assigns seqs in
   arrival order.

So during backfill, 100 workers each hold a frozen per-repo stamp and interleave
batches into one seq stream: `witnessed_at` inversions in seq order are the
**expected steady state**, with skew up to a whole repo's processing time. The
storage layer is even written to tolerate it — `segment/writer.go:720-734` computes
block bounds as a running min/max rather than asserting order, which is how code
looks when its author did not assume monotonic input.

**Verdict: environmental assumption wearing invariant language, and partly false as
written.** `specs/invariants.md:19` is **overclaiming**, which fable rightly calls
worse than a missing check — that file is what agents are told to trust before
touching ingest, storage, or serve.

**This makes the property independent of Q1's clock punt.** It is not a clock
property; it needs **zero faults** and fires on day one of any run that performs a
backfill. **Recategorise out of category 8 (clock sensitivity) into the concurrency
cluster.**

**The §8 conflict resolves to: monotonic wins.** Every load-bearing consumer uses
`witnessed_at` as an *ordering key* — the three `sort.Search` sites — and none as
authoritative wall time (display prefers `indexed_at`; network-creation time lives in
`Rev`). Choosing monotonic costs a bounded, self-healing error: after a backward step
of Δ, stamps run up to Δ ahead of the wall until it catches up. Choosing honesty
bakes permanent disorder into immutable sealed files. **Go's monotonic clock does not
help** — `UnixMicro()` reads the wall component, and the monotonic reading dies at
restart, which is exactly when backward steps land (clock corrected while the daemon
was down; snapshot restore). Rewrite §8: monotonic is the guarantee, "honest" means
"approximates wall time of first observation, within clock-step error."

**Fix location: (ii), the stamp-time ratchet — not (i).**

- **Primary:** one comparison at the choke point every event already passes through.
  In `appendLocked` (`writer.go:407`), beside the seq assignment, set
  `candidate.WitnessedAt = max(candidate.WitnessedAt, w.lastWitnessedAt)`, seeded on
  writer open from the previous segment's `MaxWitnessedAt` header field and the
  recovered active-segment tail. Prevents bad envelopes ever reaching immutable
  files, **repairs the backfill-concurrency violation for free**, is structurally
  parallel to seq assignment, and absorbs clock steps in the same line. Do *not*
  ratchet at the four scattered stamp sites (live consumer, backfill handler, merge
  runner, sync tombstone) — that is how the invariant drifted in the first place.
- **Option (i) as originally framed would be actively wrong.** A hard load/refresh
  refusal mirroring `validateSegmentSeqMonotonicity` would refuse to start on
  backfill-era segments current code routinely produces. Viable only as
  **warn + metric**, to detect segments written by pre-ratchet builds.
- **Option (iv) is a no-op for the real hazard.** `cursor.go:295-301`'s fallback is
  genuinely unreachable-unless-corrupt; the dangerous case is well-formed
  *mis-ordered* metadata that `sort.Search` navigates confidently, returning a
  wrong-but-plausible block and silently skipping or over-replaying. No fallback can
  see that.
- **An extra fix outside the original option list:** `LookbackFloor`
  (`manifest.go:657`) compares segment data against raw `time.Now()`, and the ratchet
  does nothing for *forward* jumps. Compute it against the data clock —
  `min(time.Now().UnixMicro(), newestSegment.MaxWitnessedAt) - lookback` — so a
  forward excursion can never evict every connected client at once. Two lines at the
  exact blast-radius site. Note this would also neutralise the clock path
  `cutover-seam-monotonic-and-gapless` probes, so sequence the two together.
- **Docs:** correct `specs/invariants.md:19` and `README.md` §8 to state what is
  actually guaranteed and by what mechanism, and add the `specs/gotchas.md` clock
  entry it currently lacks (residue: stamps may run ≤Δ ahead of the wall after a
  backward step; pre-ratchet segments may contain per-event disorder).

**Property shape — two phases, honestly different.**

- **Pre-fix (now): `Always(ev.WitnessedAt >= lastWitnessedAt)` at the top of
  `appendLocked`.** Expected to **fail** under any run with backfill workers > 1, no
  fault injection required. That failing run is the cheapest possible proof the
  `invariants.md` claim is currently false — same treatment as Q9.
- **Post-fix: the append assertion becomes tautological** (it would assert the line
  above it) and moves to seal time:
  `Always(sealed.MinWitnessedAt >= prevSealed.MaxWitnessedAt)`. It will never be
  *driven* by the campaign with clock faults punted, and is still worth keeping,
  because its threat model is not clocks but **new stamp sites** — four already exist
  and the backfill path drifted out from under the documented invariant without
  anyone noticing. Keep exactly that one; a suite of never-triggered clock properties
  would be dead weight.

---

## Q11. Is a duplicate `#identity` row a contract violation or accepted at-least-once?

**Gates:** assertion type in `revless-marker-replay-protection-survives-crash`
(P0) — `Always` on uniqueness versus a bounded-bloat `Sometimes`.

**Why it matters:** the two tracker records disagree. #234's DoD calls the crash
residual accepted ("restart tier is at-least-once"), while #205's exact-multiset
contract says otherwise. Note the residual itself is **confirmed open at this
commit**: `syncstate/store.go:313-319`'s claim "a durable identity row always has a
durable ratchet" is false in the fsync→commit window, `ingest.Open` never repairs
`sync/*`, and both #231 and #234 record this verbatim and accept it — filed zero
times. For `#account` the shape is erasure rather than duplication, which is not
in doubt; this question is only about `#identity`.

**RESOLUTION (2026-08-02): duplicates are spec-licensed — and this reverses two
things in the drafted property.** Delegated to fable; its two load-bearing claims
verified independently.

**Reversal 1 — the #205/#234 "contradiction" does not exist, and duplicates are
permitted.** `docs/README.md:64-66` addresses **disk**, not just delivery: *"it's
okay to have the same event written to disk multiple times because we don't enforce
exactly once delivery."* `specs/invariants.md:15` repeats it and names a
durable-archive case as its own example ("a re-merge can re-emit a row. This is a
deliberate non-goal, not a bug"). #205's DoD asks for **bounded** bloat, not zero;
"exact multiset" is #234's gloss. And the oracle's restart comparator
`CompareEventLogCoverage` (`internal/oracle/eventlog.go:237-248`) is
duplication-blind *by design*, citing that same contract. #234's "restart tier is
at-least-once so this is accepted" is therefore consistent with the spec.

**This puts Q11 in the opposite category from Q9 and Q10.** Those are *documented
guarantees the code fails to enforce* → properties ship expected-to-fail. This is
*documented permission the code exercises* → an expected-to-fail `Always` here would
assert something the spec disclaims, and "fixing" it would tighten the product past
its own contract.

**Reversal 2 — the erasure mechanism in the drafted property is structurally
foreclosed at this commit.** `revless-marker-replay-protection-survives-crash.md`
claims crash + relay regression yields erasure. It cannot. Erasure requires
**chain fresh + ratchet stale**, and that state is unreachable, verified directly:

- `RecordAccountSeq`/`RecordIdentitySeq` are called from the `OnAppend` closure
  (`internal/ingest/live/consumer.go:104-119`), which runs at append time inside
  `w.mu` — *before* the row's block can flush. Chain promotion (`promoteSyncState`)
  stages *after* its group is appended. Since account frames precede the recreate in
  relay-seq order, the ratchet is always staged strictly before the chain rev.
- `StageFlush` (`internal/ingest/syncstate/store.go:378-410`) writes **all four**
  promoted maps — chain, hosting, ident, account — into **one** `*pebble.Batch`,
  committed with `SyncWrites`. So any batch making chain durable also makes the
  ratchet durable. Chain may durably *lag* the ratchet (the safe direction); it can
  never lead.

A crash therefore rolls chain and ratchet back **together**, so on redelivery — plain
prefix *or* `RegressToSeq`, which re-serves the whole window including the recreate
— the recreate re-verifies and re-archives above the replayed delete. The fold
converges: duplicates, not erasure. **The #231/#234 residual notes are stale relative
to the code they were written against.**

**Also:** `#identity` cannot participate in erasure at all — `internal/tombstone`'s
observe switch creates DID tombstones only from `KindSync` and `KindAccount`.

**Two erasure routes survive and are worth keeping in view:**

1. **The #262 bootstrap route (crash-only, no regression).** Re-backfill lands the
   recreated record at a low seq; replayed account frames land high and are not
   rev-filtered (`merge_filter.go` still admits only commit kinds + `KindSync`); the
   ratchet does not help because it is *first delivery*, not replay. Fixed — but by
   an ordering argument across crash recovery, which is exactly the argument class
   crash-timing perturbation probes. Needs the bootstrap→merge lifecycle and
   `/_oracle/generate`; no replay seam.
2. **A no-crash gap+regression route fable believes is previously unanalyzed.** The
   relay gaps the delete/reactivate frames (atmos's gap check is forward-only, per
   #205) and delivers the recreate → chain fresh, ratchet still 0. A later
   `RegressToSeq` re-serves the delete; the guard's `applied == 0` arm correctly
   passes it as first delivery; the recreate is verifier-dropped (chain fresh) → the
   delete archives above the recreate → erasure, **with no crash at all**.
   Reachability depends on whether the simulator can *drop* frames — the
   retained-frame replay seam alone cannot — so check
   `SetSubscribeReposInjectSchedule` before claiming it is drivable.

**Agreed shape: three properties, none expected-to-fail.**

1. **Erasure (`#account`), `Always`, expected to PASS** — no durable account-delete
   tombstone erases a record present in upstream ground truth (equivalently: the
   post-quiesce folded archive matches ground truth on record presence). This is the
   load-bearing spec invariant (invariants 1 and 4, both unconditional). Run through
   the full bootstrap→merge→steady lifecycle with crash-kill, generated `#account`
   traffic, and the replay seam. If Antithesis falsifies it, that is a **new P0**,
   filed immediately — not a documented residual.
2. **The true durability invariant, `Always`, expected to PASS** — after restart, the
   durable ratchet covers every `#account`/`#identity` row at or below durable
   `relay/cursor`. This asserts the *provable* weaker claim (batch atomicity) and is
   the regression guard for the async-knob hazard already documented in the evidence
   file, and for the by-convention `Flush()` ordering.
3. **Duplicates** — `Always` uniqueness per `(DID, kind, UpstreamRelayCursor)`
   **scoped to no-crash epochs** (that is #234's actual guard contract, exactness
   under reconnect replay, expected to PASS), plus `Sometimes` on the existing drop
   counters for anti-vacuity and `Sometimes` "a crash landed in the fsync→commit
   window and produced a duplicate" — recording the accepted residual as observed
   telemetry rather than a failure.

**Fix — and the issues' "root fix is ordered/coupled durability in atmos — out of
scope" framing is wrong for this residual.** A jetstream-only fix exists: **rebuild
the ratchets from segment content at `Open`.** The at-risk rows are exactly the ones
the recovery scan already walks (the active tail above persisted `seq/next`, ≤ one
block), they carry `UpstreamRelayCursor` and DID in their columns, and writing
`sync/acct/<did>` / `sync/ident/<did>` = `max(existing, row cursor)` into the same
reconcile batch closes the window. Bounded, local, uses only data already in the
archive, and ratchets only rows *proven durable*. One addendum fable caught:
`SealActiveAndClose` seals **before** committing the terminal batch
(`writer.go:295-330`), so the scan must also cover the last *sealed* segment's tail
above `pebbleSeq`, not just the active file.

Rejected alternatives: moving the ratchet write before the block fsync **inverts the
cardinal invariant** and converts the residual into its worse mirror — ratchet
durable, row not → redelivery *dropped* → an account-delete that never lands, a
silent deletion-compliance failure. Deriving the ratchet from `relay/cursor` does not
work, because the at-risk rows are precisely those durable *above* the rolled-back
cursor.

**Two corrections to make regardless of whether the fix ships:** rewrite the false
comment at `syncstate/store.go:313-319` to the true weaker claim, and record the
residual (or its fix) in `specs/gotchas.md`, its designated home, which is currently
silent on it.

---

## Q12. Is the `requireHello` cursor bypass intended?

**Gates:** assertion type in `hello-gated-cursor-never-resumes-below-floor`.

**Why it matters:** `cursorPlan` — the clamp, the v2 `RejectBelowFloor` 400, and
the resolved `StartSeq` — is computed entirely *before* the websocket upgrade. The
handler then blocks on `<-helloCh` with **no timeout** (only escapes are client
disconnect and server shutdown, so the wait is client-controlled and unbounded),
then uses `StartSeq` verbatim. So both floors can advance past it and the
endpoint-specific too-old decision cannot be re-made — a v2 client the contract
says must be refused is served from below the floor instead. If "validated as of
connect time, full stop" is the intent, clause (2) drops to a `Sometimes` and the
finding is documentary (the `requireHello` contract and the `clamped` metric
description both need correcting). If not, the fix is local: re-check the floor
after the hello.

**RESOLUTION (2026-08-02): a defect by omission — not an intended contract.**
Analysed by fable. Neither feature's design note considered the other, so nobody
ever decided "validated as of connect time":

- `specs/notes/2026-05-27-subscribe-require-hello-design.md` Non-goals: *"Cursor
  replay (no v2 implementation yet; `requireHello` only gates live-tail in this
  spec)."* The hello wait was designed against a live-tail-only world where nothing
  stale could be held across it.
- `specs/notes/2026-05-27-cursor-replay-design.md:441`, when cursor replay landed:
  *"The existing options_update reader, requireHello flow, ping ticker, and write
  loop are unchanged"* — carried forward without analysis.
- **The tell:** the code *already* re-derives stale pre-wait state for exactly one
  mode — `handler.go:355-358` re-reads `Tail.Tip()` for `ModeLive` — and does not for
  `ModeReplaySeq`/`ModeReplayTimeUS`. The problem was seen and half-fixed.

**Important scoping correction: this is a policy/cost defect, not a
client-correctness defect.** The bypass **over**-serves and never leaves a hole
(segments are never retired, and `LookbackFloor` is consulted only in
`ResolveCursor`, never enforced on the read path). The harmed party is the *server*,
whose replay-storm cost control is defeated in precisely the fallen-behind-client
case it exists for.

**The endpoints differ.** On v2 the bypass defeats the endpoint's deliberate
divergence — `RejectBelowFloor` is the whole point of the v2 seq-cursor contract
(`docs/README.md:615`: "both are deliberate, per-endpoint contracts"). On v1 the
mirror case is legacy-consistent (v1's contract is "never reject"), so assert nothing
v1-specific beyond the shared no-hole clause. One casualty worth noting: `doc.go`'s
claim that the clamp is "made observable via the clamped metric label" is misleading —
the metric records the *pre-upgrade* decision, not what was served.

**Agreed shape:**

1. **`Always` no-hole, both endpoints, expected PASS** — a hello-gated connection's
   stream begins at the smallest retained seq ≥ N and is gapless above it. Survives
   any resolution of the policy question.
2. **`Always` v2 policy, seq-cursor only, expected FAIL** — a `/subscribe-v2`
   seq-cursor connection either received the connect-time 400, or its first delivered
   event is at or above the lookback floor *as of first delivery*. Fails on current
   code under hello-hold plus floor movement (small `--cursor-lookback` suffices; no
   clock fault needed). Same bucket as Q9/Q10: the failing run is the evidence, and
   the property becomes the regression test for the fix (re-check the floor after
   `<-helloCh`; re-clamp on v1, close with the too-old signal on v2, since a
   post-upgrade HTTP 400 is no longer possible).
3. **Do not** assert the policy clause on the `time_us` path — `cursor.go:222-235`
   clamps timestamps on both endpoints deliberately, so there is no rejection arm
   even in principle.

**Sub-question (the unbounded `<-helloCh` wait): deliberate — assert nothing.** Not
ambiguous: the design note lists it as a **Goal** ("No timeout — the wait lasts until
the client sends hello OR disconnects") and dedicates two sections ("Pre-hello ping
behavior", "Idle-proxy concern") to accepting the exposure as v1 parity, with "a
hello-wait timeout" explicitly out of scope. The resource held is one goroutine, one
registry entry, one socket — the same as any idle live-tip subscriber — and shutdown
is not blocked, since the wait selects on `ctx.Done()` and `closeConn`
(`handler.go:324-336`) cancels it. Asserting a bound would tighten past the
product's documented contract, i.e. the Q11 bucket.

---

## Q13. For a wedged subsystem, is the intended end-state "exit under its own power" or "hang and be hard-killed"?

**Gates:** whether `bounded-shutdown-with-wedged-subsystem` is a real property at
all.

**Why it matters:** `Runtime.Close`'s own comments read as though hard-kill is
accepted ("the process is exiting regardless"; it deliberately leaves pebble open
rather than convert a slow shutdown into a panic). If that is the intent, the
property is nearly vacuous — a SIGKILL satisfies `exit_latency <= budget`.
Evaluation found it is vacuous *even with the graceful fault enabled*, because the
workload cannot distinguish the two termination variants from outside, which is why
per-`goroutineRoot` exit-latency instrumentation became a prerequisite rather than
a preference. Also worth a decision: `ClientDrainTimeout` (10s) exceeds
`ShutdownTimeout` (5s), while §7.1 tells operators to size stop grace off
`SHUTDOWN_TIMEOUT` alone — so documented guidance may under-specify grace by 2x.

**RESOLUTION (2026-08-02): bounded self-exit IS the intent — and the defect is
compositional, sharper than the framing above.** Analysed by fable.

**Every layer the team wrote chooses "exit dirty, WAL recovers" over "wait
forever":** `stopRun` (`runtime.go:798-815`) selects on the caller's ctx and on
timeout logs "leaving shared stores open" and returns an error (`:729-733`); the
import drain uses the same degrade-don't-hang pattern (`:743-758`); the client drain
is explicitly bounded so "a wedged client can't delay exit past the budget"
(`:649-651`). So hang-and-be-hard-killed is **not** the accepted design, and the
reading in the question above (based on `Close`'s "the process is exiting regardless"
comments) was too generous to the current behaviour.

**The real finding: in production wiring, none of those budgets bound the actual exit
path.** `runServe` (`cmd/jetstream/main.go:481-503`) blocks on `rt.Run(runCtx)`
**first**, and creates the `shutdown-timeout` context only *after* Run returns
(`:494`). So the bounded `stopRun` machinery is **unreachable in production**: if any
errgroup member fails to unwind on ctx cancel — `steady.go:139`, `runtime.go:686`, or
the bare `for batch, err := range client.Events(ctx)` at `consumer.go:493-506` —
`g.Wait()` blocks forever and `Close` never even starts. #299 proves the
wedged-consumer state is reachable in production; #316 proves `g.Wait` can block
indefinitely even if its injection mechanism is not. Q9/Q10 bucket: intent
documented and partially implemented, not enforced end to end.

**The 10s-vs-5s relationship: both readings are true and they compose into a
documentation defect.** The drain being outside the shutdown budget is deliberate —
separate flag (`main.go:199-204`), separate `Background`-rooted context
(`runtime.go:649-654`), defaults pinned by `serve_test.go:70-71`. But
`docs/README.md:643-645` names only `JETSTREAM_SHUTDOWN_TIMEOUT` for sizing
stop-grace, while the graceful path's true bound with defaults is ≥10s (drain) plus
`Close`'s work — and pebble's `Close` fsyncs are not ctx-bounded at all. **An
operator following §7.1 exactly (stop-grace = 5s) gets hard-killed mid-drain by a
perfectly healthy shutdown.** Separate doc fix: stop-grace ≥
`CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT` + slack.

**Agreed: write the property, workload-signalled and guarded.**
`Always("after the workload sends SIGTERM and nothing else, the process exits within
CLIENT_DRAIN_TIMEOUT + SHUTDOWN_TIMEOUT + slack, with no SIGKILL issued")` — suggest
2× the summed budget as slack. **Guard it on the workload having sent the signal**, so
a SIGKILL run is excluded rather than trivially passing; this is exactly what Q1's
DIY `anytime_` kill capability makes possible, and it resolves the earlier vacuity
finding (the workload knows which signal it sent). Companion
`Sometimes("a graceful shutdown completed with the drain finishing inside its
budget")` keeps the `Always` honest about coverage.

**Expected outcome: passes on the nominal path, genuinely at risk under faults.** The
consumer's blocking read *is* ctx-aware (`coder/websocket.Read(ctx)` force-closes via
`AfterFunc`, and `consumer.go:476-491` documents clean-cancel teardown). But a
disk-latency fault stalling an fsync inside `processBatch` or pebble `Close` is not
cancellable, and #299 implies a non-ctx-aware block exists somewhere inside atmos —
2.4 MB/s arriving that never became events means something between socket and iterator
was not ctx-shaped. Either failure is a real finding: the first justifies a
budget-vs-fsync analysis, the second is the #299-class watchdog gap.

**Separate fix worth recommending:** a freshness watchdog on the live consumer. The
metric already exists (`jetstream_livestream_last_seen_upstream_event_timestamp_seconds`,
`docs/README.md:647-663`) but only as an *operator alert* — #299's 10h34m wedge is the
argument that the process itself should reconnect or crash on staleness rather than
waiting for a human to read a dashboard.

---

## Q14. Should a net/http-recovered handler panic be a violation or a reported degradation?

**Gates:** whether `no-unexplained-daemon-exit`'s day-2 assertion is `Unreachable`
or `Sometimes`.

**Why it matters:** `specs/invariants.md` demands crash-loud on internal
corruption; net/http gives the exact opposite — it recovers a handler panic and
keeps serving. The same `readlog.go` panic is therefore **fatal on the ingest path
and swallowed on the serve path**, and per #244 the serve-path outcome is a wedge
behind a poisoned mutex rather than a crash. Today's recovery is stdlib-internal,
so observing it at all needs a recovery middleware.

**RESOLUTION (2026-08-02): two of the premises in this question were stale, and fable
found the real residual.** Both corrections verified independently.

**Correction 1 — the #244 lock-poisoning claim is historical, fixed in `589f632`.** It
had been carried as a live finding across several artifacts. At this commit every
`readlog.go` panic site sits under a **deferred** unlock (`:110-113` append,
`:139-145` advanceDurable, `:191-196` ReadFrom under `defer l.mu.RUnlock()`), and
`Tail.ReadFrom` (`tail.go:123-176`) snapshots state under `t.mu` and **releases it**
before touching the log, so the `out[len(out)-1]` at `:141` runs lock-free and cannot
see an empty slice (`readlog.go:193-204` guarantees `ok` implies non-empty). The
failure diary records the two-layer fix with red-first tests
(`specs/oracle/2026-07-05-retry-appends-bypass-subscribe-tail.md:61-77`). **A recovered
serve-path panic today poisons no mutex.** Corrected wherever it appeared.

**Correction 2 — observability needs no middleware.** `server.go:125-136` already
routes `http.Server.ErrorLog` through slog, and its comment cites "panic recovery"
explicitly as the reason, so stdlib's `http: panic serving …` line is already in the
structured log stream and a property can key off it as-is. That comment is also the
evidence for intent: the team **knows** net/http recovers handler panics and chose to
make them observable rather than fatal. Awareness without enforcement still puts this
in the Q9/Q10 bucket — nothing in `specs/invariants.md:21` carves out the serve path —
but it is not pure oversight.

**Verdict: violation, but expect it to pass vacuously.** Ship
`Unreachable("recovered handler panic")` keyed off the `http: panic serving` log line.
Fable found no reachable serve-path panic on current code (`readlog.go:196` needs
corrupt internal state whose only known producer was #244's bypass, now structurally
impossible since the tail is fed from the writer's ordered sink). Its value is
converting a silent recovery into a triaged finding if some *other* bug produces one —
do not expect a red run from it alone. Worth flagging to the team: `runReader` is a
bare `go` statement (`handler.go:345`), so a panic *there* is process-fatal while the
same panic on the handler goroutine is swallowed — the serve surface carries both
semantics at once.

**The real residual is not a mutex — it is the block-cache single-flight latch.**
Verified at `internal/subscribe/blockcache.go:113-141`: the first cold reader for a key
installs `inf` in `c.inFlight`, unlocks, then runs `decode()` and `wrapEntries` **with
no defer and no recover**; `close(inf.done)` happens only on the normal path, and
waiters block at `<-inf.done` (`:125`) **with no ctx select**. So a panic in the decode
path on a handler goroutine — which net/http recovers — leaves `inf.done` unclosed and
the key resident in `inFlight` forever: every subsequent cold reader of that key blocks
permanently, un-reclaimable by client disconnect and immune to shutdown's drain budget.
This is the modern descendant of #244's "a panic leaves shared state wedged," and it
composes with Q13 — an un-cancellable wait is exactly what makes `g.Wait()` hang.

**Fix (recommend separately):** a `defer` closing `inf.done` with an error and deleting
the key, plus a ctx select on the wait.

**Agreed shape:** correct the stale artifacts; ship the `Unreachable`; and **fold the
blockcache latch into an `Always` liveness check** — while the relay is delivering, the
durable watermark advances *and* a fresh subscriber can connect and receive within a
bound — rather than a bespoke "no mutex held after a panic" assertion, which is not
black-box observable. That liveness form would also have caught #244 and #299, so it
earns its place independently.

**Unaffected:** the exit-0-after-`goroutineRoot`-panic finding (133/150 runs in a
faithful replica) stands — `goroutineRoot` re-panics after logging (`runtime.go:712`)
and nothing sets `g.err` on that path.

---

## Q15. Should the five `readlog.go` panics stay panics under Antithesis?

**Gates:** the observed failure shape for `shared-writer-multi-producer-seq-integrity`
and, indirectly, several downstream properties.

**Why it matters:** Antithesis assertions do **not** terminate the process, so
converting these to `Unreachable` lets a run continue into any worse downstream
state (more information) while abandoning the crash-loud-over-corrupt posture the
invariant demands. Probably the answer is both, in different lanes — but it changes
what a failing run looks like. Nine internal tripwires total are candidates
(`readlog.go:113,142,144,176,196`, three `segment/writer.go` prepared-block errors,
the completion-batcher guard); the four `segment/patch.go` guards are already
returned errors, so converting *those* changes nothing.

**RESOLUTION (2026-08-02): assert *alongside*, never replace; scope to ~6 sites plus
two choke points.** Analysed by fable; its central fact-checks verified.

**Fact correction — "crash loud on our own corruption" holds on exactly one of three
paths.** Only **two** `recover()` sites exist repo-wide (`runtime.go:696` =
`goroutineRoot`, `client/downloader.go:610`), so a panic's destiny depends entirely on
which goroutine it lands in:

| Panic site | Lands in | Outcome |
|---|---|---|
| `readlog.go:196` (`ReadFrom`) | **net/http handler goroutine** (via `Tail.ReadFrom` ← `runSubscriberLoop`) | recovered by stdlib — one connection dies, **process survives and silently degrades** |
| `readlog.go:113/:142` (sync/live) | errgroup under `goroutineRoot` | the exit-0 race — 133/150 exit 0 |
| `readlog.go:142/:144` (async) | raw `go p.commit()` (`async_flush.go:53`), no recover | **deterministically loud**, exit 2 |

**Second correction, an inversion:** the **returned errors are more reliably loud than
the panics.** The segment-writer trio and the completion-batcher guard propagate as
errors → `wrapSegmentPersistenceError` → `recordFatal`/orchestrator → **`g.err` is
set** → `Run` returns non-nil → deterministic nonzero exit. Errors take the one path
the exit-0 race cannot touch. So converting them to panics would make them *less*
reliable.

**A tenth guard was missing from the list:** `segment/seal.go:62-63` ("seal with %d
uncommitted prepared block(s)"), which is load-bearing — `rotateIfFull`'s comment
documents that the whole `drainMu` + `asyncJobs.Wait()` protocol exists to make its
precondition hold at rotation.

**Per class:**

- **Readlog panics (5): add `dst.Unreachable` immediately before the panic; keep the
  panic.** Assert-then-panic gets both a named property and the existing behaviour.
  **Never replace** — a DST build that continues where production dies explores states
  production cannot reach, findings downstream of a suppressed panic are untriageable,
  and it violates test-what-you-ship. Two real catches: nine never-firing
  `Unreachable`s are nine trivially-green rows (hence the scoping below), and message
  drift between panic string and assertion — mitigate with a
  `dst.UnreachablePanic(msg, details)` helper so each site stays one statement.
- **Segment-writer returned errors (3, + `seal.go`): assert at the guard, keep the
  error, do not add a panic.** The assertion's job here is *naming* — today an
  order violation surfaces as a generic persistence-shutdown, indistinguishable in a
  report from a disk fault.
- **Patch guards (4): assert nothing.** No teeth: all four fire **before the tmp file
  is created** (`patch.go:135-140,:161-164,:208-211,:241-247`; tmp creation at `:284`)
  and leave the source byte-identical, so the error return *is* the
  corruption-prevention working. This retires the catalog's planned "`Unreachable` × 4"
  in `import-patch-is-a-generation-change-source` as over-invested.
- **Completion batcher: assert — highest-value single site.** Continuing past
  `StageDurable`'s force guard is precisely the failure it names
  (`completion_batcher.go:104-107`): `saveBatchCursor` advances the listRepos cursor
  past a completion whose events are not durable → crash → **permanent silent archive
  gap**, afterwards detectable only by full ground-truth comparison.
- **`replay.go:167`: mandatory if we add any.** Unique among the ten — the error is
  returned to **one subscriber connection** and dies there; no metric, no fatal
  escalation, no process signal. **Without an assertion Antithesis structurally cannot
  see it fire.** Same reasoning for the sibling forward-progress check at
  `handler.go:477-484`, currently just `logger.Error`.

**Reachability audit — instrument ~6, not 13.** Worth instrumenting:
`readlog.go:113/:142/:144` (the seq-allocator ↔ durability-watermark protocol spans
`w.mu`, `drainMu`, the async reorder buffer and five producers — exactly what
thread-pausing and CPU modulation explore; `:113` is also the #244 regression
tripwire); the prepared-block trio + `seal.go:63`; the completion batcher (needs the
workload to do graceful drains during backfill, since it only fires on `force=true`
paths); and `replay.go:167` (needs cold subscribers below the floor concurrent with
rotation). **Arithmetically dead:** `readlog.go:176` — `evictLocked` only advances
`baseSeq` while `baseSeq < durable`, and the empty-entries branch requires
`baseSeq == tipSeq`, forcing `durable == tipSeq`; it can only fire if another invariant
already broke. `readlog.go:196` is similar but **earns its assertion anyway**, because
it is the one whose failure is currently swallowed by net/http.

**The exit-0 finding changes three things at the tripwires — none of them "go
non-fatal":**

1. It **upgrades assert-before-panic from nice-to-have to necessary.** The panic's
   process-level signal is racy; the synchronously-emitted assertion is the only
   race-immune evidence. (It does *not* argue for converting the returned errors to
   panics — see the inversion above.)
2. It argues for **one choke-point assertion inside `goroutineRoot`'s recover block**
   (`runtime.go:696`, before the re-panic at `:712`):
   `Unreachable("runtime goroutine panicked")` with name and stack as details. One line
   converts *every* errgroup-goroutine panic — including sites we did not instrument
   and future ones — into a named property. Site assertions name the invariant; the
   choke point guarantees coverage.
3. The workload-side property *"if the daemon logged `panic in runtime goroutine`, its
   exit status is nonzero"* is **expected to FAIL** (133/150) and is the artifact that
   motivates the product fix — `goroutineRoot` should `os.Exit(2)` after logging, or
   surface an error into the group, rather than re-panic into the race.

---

## Q16. Is `{backfill, missing_block}` fail-loud intended, i.e. provably unreachable?

**Gates:** validity of an `Unreachable` assertion in
`unrepresentable-data-dropped-never-coerced`.

**Why it matters:** the backfill path's only three drop-counter sites are
`invalid_rev`, `field_too_long`, and the `splitRecordPath` pair — so that
`(source, reason)` cell is **structurally empty**, and a missing block is fail-loud
twice over (`LoadCompleteFromCAR` rejects an incomplete CAR; an absent leaf errors
out of the MST walk). That makes a free, high-value `Unreachable` whose violation is
exactly the silent op-level subsetting the #168 fix exists to prevent. But the
intent is nowhere stated, and a future "tolerate partial CARs" change would flip the
assertion from a contract into a false alarm.

**RESOLUTION (2026-08-02): verified structurally empty, and the fail-loud is
*intended*. Assert at the counter, not the call sites.** Analysed by fable.

**(a) Emptiness verified.** The backfill package has exactly four drop-counter call
sites and none is `missing_block`: `handler.go:107` (`invalid_rev`), `:167`
(`field_too_long`), and `:209` via `splitRecordPath` (`:226/:229/:232`,
`invalid_collection`/`invalid_rkey`). A missing block errors out of the walk at
`handler.go:151-153` and again at `:259-261` in `validateRepoMaterializations`.
Meanwhile the live path populates all five reasons, so the 5×2 grid has exactly one
empty cell.

**Correction to my evidence:** "`LoadCompleteFromCAR` rejects an incomplete CAR up
front" is directly true for only **two of three** download paths — `selected.go:253`
(selected-repo mode) and `retry.go:380` (failed-repo retry). The **primary bootstrap
path** goes through atmos's backfill engine, which does `LoadFromCAR` +
`rp.CheckComplete()` **inside the dependency** (fixed in atmos v0.2.10, per the #168
diary). So the cell's emptiness partly rests on an invariant enforced in a third-party
module — which **strengthens** the case for the assertion: it doubles as a tripwire on
a careless atmos version bump.

**(b) Intended, not incidental — strong primary evidence.** The #168 fix
**deliberately deleted** the handler's tolerate-ish bandaid ("both `handleRepo` and
`validateRepoMaterializations` no longer re-tag a missing block… completeness is now
guaranteed upstream") and **pinned fail-loud with a renamed regression test**
(`TestSegmentHandler_MissingDownloadedRecordBlockSurfacesError` — "pins the post-fix
handler contract: a missing block surfaces plainly… fails loud"). Tolerance for
missing blocks is explicitly scoped to the **live** path: `drop_metrics.go:49-51`
says "absent from the commit's **CAR diff** (partial CARs are spec-permitted but
unarchivable)" — diff CARs may legitimately omit blocks; full-repo `getRepo` CARs may
not. A future "tolerate partial full-repo CARs" would have to revert a pinned
regression test and a documented decision, at which point removing the `Unreachable`
is a legitimate part of that change. **The assertion forcing that conversation is it
working as designed, not a false alarm.**

**Second correction to my framing** (which my own evidence file had already noted):
#53 (mid-varint truncation misclassified as permanent → whole repo dropped) and #168
(boundary-truncated CAR indistinguishable from a complete smaller one) were both
**loud failures at the wrong severity**, not silent subsetting. Silent op-level
subsetting on backfill has never been observed. The `Unreachable` guards a
hypothetical worst-case regression — which is fine, but do not cite #168 as an
observed instance of it.

**Agreed shape:** place the assertion at the **choke point**, not the call sites —
`dst.Unreachable("backfill drop counted as missing_block", …)` inside
`DropMetrics.AddDropped` (`drop_metrics.go:123`) when
`source == DropSourceBackfill && reason == DropReasonMissingBlock`. Structural
emptiness is a claim about call sites that do not exist *yet*; one line at the counter
catches any future one automatically, in any package. Expected **PASS**. Pair with
`Sometimes` non-vacuity on the four populated backfill cells (the simulator's
adversarial world generates them, `simulator/world/adversarial.go:67`) — without that
floor, a passing `Unreachable` is indistinguishable from the validation gate never
having run.

**(c) Nothing better on escalation width, and one honesty note.** "An op-level drop
keeps its siblings" is already held by the oracle machinery
(`internal/oracle/expected_eventlog.go:81` models exactly this); an in-handler
assertion would just restate `return nil`. The dangerous direction — a whole-repo
failure silently downgraded to op-level drops — splits in two: the *polite* downgrade
(drop **and** count) is what this cell's `Unreachable` catches; the *impolite* one
(drop without counting) cannot be caught by any counter-side assertion and needs
ground-truth comparison. **Say so in the catalog** rather than implying the cell
assertion covers both.

---

## Q17. Which `--cursor-lookback` profiles will the campaign run?

**Gates:** `cursor-policy-v1-clamps-v2-rejects`,
`v2-replay-covers-retained-events` clause (b), and the reachability of
`hello-gated-cursor-never-resumes-below-floor` without clock faults.

**Why it matters:** two sub-decisions. (a) A seconds-scale lookback makes the
below-floor and timestamp-clamp cases reachable but makes long-window backfill
fight constant churn; the 36h default is the opposite. Two profiles are probably
needed and whether the run budget supports both is a scheduling call. (b) Should
the topology ever run `JETSTREAM_CURSOR_LOOKBACK=0`? If yes,
`v2-replay-covers-retained-events` clause (b) fails on day one — and the finding is
real: `handler.go:170-176` takes the `Lookback <= 0` arm *before* consulting
`deps.V2`, so `RejectBelowFloor` is unreachable and v2 silently honours a cursor it
cannot serve. If 0 is an operator opt-out that v2 clients are never pointed at, the
clause must be scoped to `lookback > 0`.

**RESOLUTION (2026-08-02): two profiles.** Analysed by fable, and it corrected one of
my facts.

**Reachability is a joint function of lookback AND compaction interval.**
`Manifest.LookbackFloor` (`manifest.go:648-668`) resolves at **sealed-segment
granularity** — a `sort.Search` over `MaxWitnessedAt >= now - lookback` returning that
segment's `MinSeq` — so the floor only advances **when segments seal**. In the harness
that happens via the compaction force-rotate (`compact_deletes.go:56-60`, "force-rotated
at the top of every steady pass"), never by size, since 256 MiB is unreachable. So
tuning lookback alone does nothing.

- **Profile A — shipped defaults.** `JETSTREAM_CURSOR_LOOKBACK=36h`. The floor never
  advances during a run. Covers backfill, handoff, live tail, and the *non-floor*
  timestamp clamp (a pre-1e15-era timestamp still exercises
  `translateTimeUSToSeq`'s own clamp at `cursor.go:207/216`, which needs no floor
  movement). Worth keeping precisely because `specs/gotchas.md` records that nothing
  currently runs production config.
- **Profile B — floor-active.** `JETSTREAM_CURSOR_LOOKBACK=45s` (30–60s) with
  `JETSTREAM_COMPACTION_INTERVAL≈20s`. The floor advances every pass, making
  `RejectBelowFloor`, the lookback-floor clamp (`cursor.go:229-231`), the client's
  re-backfill loop, and `hello-gated-cursor-never-resumes-below-floor` reachable.
  **Do not go below ~30s** or honest reconnects start tripping it and the live-tail
  properties starve.

A single ~90–120s compromise exists but was rejected: it loses the shipped-default
fidelity, which is the more valuable of the two.

**Correction to my sub-question (b): `lookback=0` is a documented operator opt-out, not
a hole.** The server does not "silently honour a cursor it cannot serve" — it
**ignores** the cursor and serves the live tip, by design, documented twice: the flag
usage (`main.go:291`, "0 disables cursor lookback (cursor query parameter resolves to
live tip)") and `internal/subscribe/doc.go:132-134` ("a cursor param is then accepted
but resolves to the live tip rather than 400-ing, so v1 clients that always send a
cursor still connect"). The arm ordering at `handler.go:170-176` is deliberate.
**Scope the property clause to `lookback > 0` and assert nothing at 0.**

**One genuine adjacent finding to report to maintainers.** `lookback=0` on
`/subscribe-v2` silently defeats the **thick client's backfill-handoff gap detection**:
the engine's `(S, tip]` gap check depends on the 400, so against a `lookback=0` server
the handoff connect at `cursor=S` is served from tip and the gap is undetectable — seq
dedup cannot fill a gap. Nothing guards the combination: no startup validation, no
caveat in `specs/client.md`. A docs/validation gap rather than a code bug. **Never
point the client-driver container at a `lookback=0` server.**

---

## Q18. Is HTML-scraping `/status` acceptable, or should a `?format=json` arm be added?

**Gates:** how much `archive-root-matches-authoritative-commit` (P0) can be
trusted.

**Why it matters:** `repoexport.Verify` is the only content-addressed fidelity
oracle in the product and it is reachable *only* through the HTML `/status` page.
The verification block is a stable `<dl>` so a regex works — but a silently
unparseable page makes the assertion **pass vacuously**, which is the failure mode
this whole catalog is most careful about. `VerifyReport` is already a plain struct,
so a JSON arm is ~15 LOC. (Note this property also needs ~50–60 LOC of new
simulator XRPC handlers regardless — both `getLatestCommit` and `getBlocks` 404
today, verified empirically.)

**RESOLUTION (2026-08-02): the property is DROPPED — `Compare` against ground truth is
judged sufficient.** This goes against fable's recommendation, which was to keep it;
recording the trade explicitly so it is visible if revisited.

**What this removes from the plan** — a welcome simplification:

- `archive-root-matches-authoritative-commit` leaves the catalog (category 10 goes from
  three properties to two).
- The ~50–60 LOC of new simulator XRPC handlers (`com.atproto.sync.getLatestCommit`,
  `getBlocks`) are **no longer needed**. Those were the last remaining SUT-side
  additions after Q6 deleted the control plane, so the simulator now needs *no* new
  endpoints at all.
- The `?format=json` arm on `/status` is not needed, and neither is
  `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true` — which also retires the "narrow
  exception to the do-not-reuse-`.env` advice" caveat.

**What is forgone, stated plainly** (fable's three arguments, none of which the
decision disputes — it judges the cost not worth it):

1. **Different code under test.** `Compare`/`GroundTruthFromWorld` validate the *event
   archive* against the world model. `Verify` exercises `Reconstruct` — jetstream
   folding its own archive into an MST and producing a **content-addressed** root —
   plus DID-doc→PDS authority resolution. A bug where every event is archived
   correctly but *reconstruction* is wrong (fold order, tombstone handling,
   pending-event fold, MST build) is invisible to `Compare`.
2. **Three in-process concurrency seams become unreachable**: the
   `ActiveSegmentPaths`-before-`SelectBlocksForDID` snapshot ordering (whose comment
   names "the spurious-mismatch bug class"), the `PendingEvents` flush race, and a
   compaction rename landing between bloom selection and segment open. These exist only
   inside the server process; the merged workload cannot reproduce them against ground
   truth.
3. `repoexport` is the only enforcement of the spec's Goal 3 ("independent parties
   interrogate the validity of its data", `docs/README.md:20`), has one non-test
   caller, and zero test coverage.

**Verified along the way, for whoever revisits this:** the `/status` verification block
*is* a stable `<dl>` at `internal/web/templates/status.html:500-513` and is regex-able —
but the vacuity risk is worse than first stated, because on *any* `Verify` error a
different block renders (`:514-516`), a rate-limited request produces a third message,
and a post-header template failure is only slog-logged. A scraper cannot distinguish
"no verification ran" from "my regex rotted", which is why the JSON arm would have been
the right ask had the property stayed.

**Suggested follow-up outside this campaign:** `repoexport.Verify` deserves ordinary
test coverage on its own merits, independent of Antithesis.

---

## Q19. Is a second jetstream image with a different embedded zstd dictionary acceptable?

**Gates:** the two `refreshDict` recovery arms of
`v2-zstd-negotiation-never-undecodable`.

**Why it matters:** `DictionaryV2ID` is parsed at init from the **embedded** blob
with no runtime knob, so a rotation cannot be triggered from config. Two images
plus a network fault steering the client's next reconnect is the only way to reach
the mixed-version-fleet arm the client's own comment speculates about (refetch
returns the very ID just rejected ⇒ shed compression rather than 400-loop). Without
it, the property degrades to server-strictness plus the wrong-ID 400 and leaves
`refreshDict` — 25 lines with zero mutation coverage — entirely untested. Costs:
build time, registry space, compose config.

**RESOLUTION (2026-08-02): no second image — patch four bytes instead.** Fable found a
materially cheaper route and I verified the mechanism.

`internal/zstddict/zstddict.go:15-30` shows `ParseID` reads **only** the RFC 8878
structured-dictionary header: magic in bytes 0–4, then
`binary.LittleEndian.Uint32(dict[4:8])` as the dictionary ID (with 0 reserved). So
copying the embedded blob and overwriting bytes 4–8 with a different nonzero uint32
yields a dictionary with **identical compression content and a different ID** — which is
all rotation semantics require: the server 400s the old ID (`handler.go:139-145`) and the
client's `refreshDict` accepts the new blob because `id != rejected` (`live.go:336`).

**Agreed setup:** one image containing `jetstream-dictA` and `jetstream-dictB`, entrypoint
selecting by a marker file, and an `anytime_` command that flips the marker and restarts
the process (Q1 already established DIY node faults). ~4 lines of Dockerfile between two
`go build`s. That reaches **both** recovery arms:

- **refetch-and-reconnect-compressed** (`live.go:334-347`) fires naturally on the first
  reconnect after a flip.
- **shed-compression-permanently** (`live.go:348-353`) fires when the refetch fails or
  returns the just-rejected ID — reachable via a network fault in the 400→refetch window,
  or a fast A→B→A flip. Both Antithesis-native.

**`testing/dicttrain` genuinely cannot help** — it captures 100k+ frames from a *live*
`/subscribe-v2` and shells out to the `zstd` CLI, so it is unusable headlessly. There is
no flag, env var, or file override for the dictionary anywhere; it is `//go:embed` with
`DictionaryV2ID` parsed at init (`compress.go:75-104`).

**Keep the cheap probe regardless:** a thin-driver connect with a bogus
`?zstdDictionary=` asserts server strictness and the `ZstdDictRejectedMarker` body for
near-zero cost. It never reaches the client recovery arms — the real client only sends
IDs it just fetched from that same server — so it complements rather than replaces the
flip.

---

## Q20. Do real v1 consumers still send timestamp cursors to `/subscribe-v2`?

**Gates:** whether one clause of `cursor-policy-v1-clamps-v2-rejects` guards a
live contract or a vestigial behaviour.

**Why it matters:** the v1-timestamp / v2-seq namespace split at 1e15 and the
"timestamp cursors clamp on **both** endpoints" asymmetry exist to serve v1
consumers pointed at v2. If nobody does that in practice, the clause is guarding
an unnecessary behaviour and the property shrinks further. Purely a
product/deployment fact; not determinable from the code.

**RESOLUTION (2026-08-02): my framing was wrong; keep the clause.** Fable corrected the
premise.

**"Transparently replace v1 instances at the same URLs" (`docs/README.md:9`) means
existing v1 clients keep hitting `/subscribe`** — the v1-parity endpoint — after the
swap. Their timestamp cursors land on v1's silent-clamp path (`docs/README.md:599`),
which is the load-bearing migration behaviour and is uncontroversial. **They never see
`/subscribe-v2`.** So "what cursors will v1 clients hold at the swap" is answered by the
code and does not bear on this question at all.

Timestamp acceptance *on v2* serves a narrower population: a consumer that
**voluntarily switches endpoints** (a v1 client upgrading to the v2 payload) while
holding a saved timestamp cursor. The repo treats this as a deliberate per-endpoint
contract, specified three times with rationale — `docs/README.md:600` ("The v2
timestamp-cursor path still clamps (legacy timestamp translation)"),
`internal/subscribe/doc.go:128-130`, and `cursor.go:219-227` citing the design note.

`cmd/compare` is not evidence either way: it compares the v2 server's `/subscribe`
against legacy v1, i.e. it validates the same-URL swap, not endpoint migration. There is
no issue history on the point.

**Decision: keep the clause.** A documented public contract is worth a property whether
or not its current user population is empty, and the cost is one extra connect with a
`>=1e15` value checking `Clamped` behaviour instead of a 400.

**If anyone wants the human answer**, the precise question for bluesky ops is: *"When
consumers migrate from `/subscribe` to `/subscribe-v2`, is 'carry your saved v1
timestamp cursor across the endpoint switch' a supported path, or must migrating
consumers re-anchor?"* Not blocking.

---

## Q21. Is `partSize` small enough that real client downloads are multi-part at production segment sizes?

**Gates:** exposure breadth of `ranged-download-never-splices-generations`.

**Why it matters:** `segmentPartSize = 16 MiB` and is not configurable. At
production segment sizes (~256 MiB) real downloads are multi-part, so the splice
exposure is broad — every download. But in the planned topology segments will be
KB–MB, so the **real client never multi-parts** and `maxGenerationAttempts = 2`
stays dead code; the property would test the wire contract only, via the
workload's own HTTP client. Sets whether this is a broad-exposure P1 or a narrow
failure-and-resume-only case, and whether the workload should drive the real client
or a purpose-built fetcher.

**RESOLUTION (2026-08-02): reframed onto the server-side range contract.** Fable
verified the constant and then reframed what is actually worth testing.

**(a) Verified, with a nuance.** `segmentPartSize = 16 << 20`
(`internal/client/segmentfetch.go:44`). It seeds a `Downloader.segPartSize` field that
*is* settable — but only from inside the package, and the sole writer is
`segmentfetch_test.go:42`. The public API exposes `WithSegmentStripes` only. So it is
**not configurable by any external caller, including an in-module workload** (unexported
field, no setter).

**(b) The reframe.** With KB–MB harness segments the whole file arrives in the probe, so
`fetchPart`, `fetchRemainderResumable`, `errSegmentGenerationChanged` and the
`maxGenerationAttempts = 2` loop are all dead code in the run. But the client-side splice
logic **already has real unit coverage** (those tests set `segPartSize` directly). The
half with **zero black-box coverage** is the **server-side range contract** that makes
splice-avoidance possible: `getSegment` serves a strong per-generation ETag derived from
the header checksum and refuses to serve while stale
(`internal/xrpcapi/getsegment.go:67-89`), with `http.ServeContent` handling
`Range`/`If-Range`.

**Agreed shape:** a thin driver issuing two ranged requests with `If-Range: <etag>`
around a forced compaction, asserting **206-with-same-ETag, or a full 200 on generation
change — never a 206 crossing generations**. This tests the load-bearing invariant **at
any segment size**, so it needs no enlargement of harness segments and no upstream change.

**(c) Enlarging harness segments is impossible, confirmed.** The steady-state writer is
given no `MaxSegmentBytes` at all (`orchestrator/steady.go:56-84` → `defaultMaxSegmentBytes
= 256 << 20`). `BootstrapLiveMaxSegmentBytes` affects only the bootstrap-live writer and
**has no CLI flag or env var** — it exists on `jetstreamd.Options` but `cmd/jetstream`
never sets it; only the oracle harness uses it programmatically. `--max-events-per-block`
does not exist as a flag, and events-per-block controls block granularity, not seal size.
Harness seals are driven by compaction force-rotation, so exceeding 16 MiB compressed per
interval would need sustained ~10⁵ events between passes under CPU throttling — starving
every other property to feed one.

**Optional upstream ask, not taken:** a ~5-LOC `SetSegmentPartSize` mirroring the existing
`SetSegmentStripes` would let the real client's generation-retry arms be exercised under
fault injection rather than staying dead code. Recorded in case the client-side arms
later matter.
