# imported-timestamp-survives-rewrite

> **Scope changed by Q4 (2026-08-02) — read this first.** The import subsystem is
> **in scope**, but this property's headline mechanism is not the part Antithesis
> is good at, and the property splits in two along that line.
>
> **#269's mechanism is a *sequencing* bug, not a timing one.** #269's body says
> both scenarios were "confirmed with executable tests against the real patch →
> tombstone → rewrite pipeline," and #269's own DoD asks for an **oracle tier**,
> not a DST campaign. Fault injection adds nothing to a bug that reproduces
> deterministically from an ordering of operations.
>
> | Half | Mechanism | Where it goes |
> |---|---|---|
> | **Durability** — the imported value survives crash, restart, and resume | crash-timing | **In campaign**, folded into the `import-converges-under-crash-and-resubmission` crash-loop template |
> | **Erasure** — update→compaction and resync→compaction drop the row carrying the imported value | sequencing | **Out of campaign** — the oracle tier #269 already asked for and did not get. Repo work. |
>
> Two timing-shaped clauses stay in the campaign on their own merits and are
> **not** part of the erasure half: the `ReloadCollections` window (a row born
> unstamped *after* its rules are durable) and the witnessed-envelope invariance
> check. Both are genuinely interleaving-dependent. See "What survives in the
> campaign" below.
>
> This is a deliberate trade, recorded so it is not re-litigated: the campaign
> gives up the cheapest reproduction of a *known, already-fixed* defect in
> exchange for not building an import-plus-compaction-plus-resync scenario
> harness on top of fault injection. The regression risk moves to the repo's own
> test estate, where #269 put it in the first place.

## What led here

Two evaluation lenses independently flagged the timestamp-import subsystem
(`internal/timestamp` 1,332 non-test LOC + `internal/importer` 907 + 
`internal/ingest/orchestrator/import_pass.go` 526 + `segment/patch.go` 443) as the
largest zero-coverage subsystem in the catalog: zero properties, zero mutants.

The subsystem's own issue indicts itself. **#269** (CLOSED 2026-07-08, labels
`bug` + `epic`, maintainer-authored and maintainer-fixed) lists as an unchecked
Definition-of-Done item:

> - [ ] Oracle coverage for import-then-rewrite (**currently absent — why this
>   went unnoticed**): import → update/resync → compaction → restart tiers
>   asserting the imported display value survives in archive bytes and on the wire

Validation that this is a real defect and not a reporter's misunderstanding
(per `references/validating-claims.md`): the issue is maintainer-authored, and
its body states the mechanism was **"confirmed with executable tests against the
real patch → tombstone → rewrite pipeline for both scenarios"** — (1) record
update → compaction drops the superseded create that carried the imported value;
(2) `#sync` resync → compaction drops every materialization row for the DID and
the re-downloaded `KindCreateResync` rows are born with `IndexedAt = 0`. That is
primary evidence of a system defect, not a config or environment issue. The four
maintainer comments track the fix landing (durable rule map + append-time
stamper).

**The DoD item is verifiably still unimplemented at this commit.**
`grep -rn "RunImport\|ImportSelector\|ImportRules" internal/oracle/` returns
exactly one hit, a *comment* at `internal/oracle/restart_segmentfault_test.go:52`
("RunImport-level tests exercise the identical Patch seam"). No oracle tier
constructs an import. Every import test lives in-package
(`internal/ingest/orchestrator/import_pass_test.go`, 13 tests;
`internal/importer/importer_test.go`; `internal/timestamp/*_test.go`;
`cmd/jetstream/import_e2e_test.go`), and **none of the 13 combines an import with
a compaction pass, a resync, or a restart** — `grep -rn "func Test.*Import.*Compact\|func
Test.*Import.*Resync"` returns nothing. The closest is
`TestRunImport_ActiveSegmentBoundary`, which proves the rule/rotate hand-off but
never rewrites anything afterwards.

## The two mechanisms this property has to cover

The #269 fix has two halves, and they are asserted in different places:

1. **Sealed rows** — `segment.Patch` (`segment/patch.go:84`) rewrites the
   `IndexedAt` column in place. Verified: `Patch` never touches any other column
   (the `eventGuard` two-pass snapshot/verify at `:167-194` + `:414-436` rejects
   any mutation of Seq/WitnessedAt/Kind/DID/Collection/Rkey/Rev/Payload), and
   carries the header's witnessed/seq envelope over verbatim (`:259-273`).
2. **Rows born after activation** — `RuleStore.Stamp`
   (`internal/timestamp/rules.go:144-180`) runs from `Writer.appendLocked`
   (`internal/ingest/writer.go:415-420`) **under `w.mu`, before admission**, on
   every event whose `Kind.IsMaterialization()`. `IsMaterialization()` is
   `KindCreate|KindUpdate|KindCreateResync` (`segment/event.go:34-41`), so both
   #269 scenarios (an update, and a resync replacement) route through the
   stamper. A `Stamp` error is *not* swallowed: it increments `appendErrors` and
   returns, so the event is **never admitted** (`writer.go:416-419`).

`RunImport` orders them deliberately (`import_pass.go:182-226`): rule ingest →
`liveWriter.ForceRotate` → bucket → Phase C patch. The comment states the
argument: rules activate before rotation, so the just-sealed active segment is
patched and everything appended after is stamped at birth.

## What survives in the campaign (Q4 split)

Restating the property's in-campaign content precisely, because the catalog entry
still describes the pre-split shape.

**Kept:**

1. **Durability across crash and resume.** Once the job (or its auto-resumed
   continuation) reports every timestamp applied, every pinned path's served
   `time_us` equals its CSV target — read three ways (live tail, `cursor=0` cold
   replay, `listSegments`→`getSegment`/`getBlock` fold). This is asserted *from
   inside* the crash-loop template rather than as a separate scenario; see
   `import-converges-under-crash-and-resubmission.md`.
2. **The `ReloadCollections` window, `Always`.** `ImportRulesFromCSV` ingests SSTs
   (`rules.go:284`) and only then calls `ReloadCollections` (`:287`), so there is
   a window where the rules are durable but the resident collection filter is
   stale and `Stamp` returns early on the gate. A materialization appended inside
   that window is born **unstamped** with its rules already durable, and then
   supersedes a patched row. That is #269's exact outcome reached *post-fix*, and
   it is a real race — CPU throttling widens it, which is what Antithesis is for.
   Keep this clause; it is the property's strongest remaining Antithesis-shaped
   content.
3. **Witnessed-envelope invariance, `Always`.** `listSegments`'
   `minWitnessedAt`/`maxWitnessedAt` are unchanged across an import. Display time
   moves; the witnessed envelope must not. Cheap, and it is the clause that
   detects a `Patch` that started touching the wrong column.
4. **`Unreachable` SUT-side on the stamp-error branch** (`writer.go:416-419`),
   where a rule-store lookup failure refuses admission of a live firehose event.
   Available via Q2's `dst` wrapper.
5. **Anti-vacuity** — see the revised reachability section below.

**Moved out (repo work, not campaign):** the update→compaction clause, the
`#sync` resync→compaction clause, and the "no third value" clause that
distinguishes #269's erasure from the partial-rule-set stale-stamp mechanism.
That last one needs a ≥500k-row CSV straddling an SST chunk boundary
(`import-converges-under-crash-and-resubmission.md` §"Where a large file IS
needed") — expensive in a campaign, trivial in a table-driven oracle test.

## Where the wire value comes from

`segment.Event.DisplayTimeUS()` (`segment/event.go:99-104`) returns `IndexedAt`
when non-zero, else `WitnessedAt`. It is the sole source of the wire `time_us`
on both endpoints and in the client: `internal/subscribe/encoder.go:81,125,216,231`
and `internal/client/decode.go:39`. The v2 wire envelope
(`internal/subscribe/encoder.go:89-98`) carries **only** `time_us` — there is no
separate `witnessed_at` field on the wire.

## What goes wrong if violated

The imported value is the *product*. `docs/README.md` §8 frames it as a
trust-and-safety requirement: without carried-over timestamps "a post from 2022
looks like it was made today", and `createdAt` is "client-supplied and
spoofable". #269's own words: "Requiring operators to re-run imports after
rewrites is not acceptable. Once imported, `indexed_at` must permanently stick
to the record no matter how history is rewritten."

Erasure is **silent and permanent**: the row displays a plausible timestamp (its
own `witnessed_at`), no metric moves, and the operator's CSV has already been
consumed. The only detection is a differential check.

## Interaction with `witnessed-at-monotonic-under-concurrent-ingest` — **RESOLVED, conflict dissolved**

> **Updated by Q1 + Q10 (2026-08-02).** The conflict is gone, and it went away for
> two independent reasons, either of which would have sufficed:
>
> 1. **Q1 punted clock faults**, and with them the *wire clause* of
>    `witnessed-at-monotonic-under-concurrent-ingest`. That property is reclassified
>    **SUT-side-only**. The wire assertion this section was in conflict with is
>    no longer being written.
> 2. **Q10 re-rooted the surviving half on `witnessed_at`, not `time_us`.** The
>    pre-fix form is `Always(ev.WitnessedAt >= lastWitnessedAt)` at the top of
>    `appendLocked`; the post-fix form is
>    `Always(sealed.MinWitnessedAt >= prevSealed.MaxWitnessedAt)` at seal time.
>    Both read the witnessed column. As this file already verified — `Patch`
>    cannot move `WitnessedAt` (the `eventGuard` at `patch.go:414-436` rejects it)
>    and copies the header envelope verbatim — **an import cannot perturb either
>    form.**
>
> Q10 also found that property is **not a clock property at all**: it fires today
> with a perfect clock, because backfill takes one `now` per repo across 100
> concurrent workers interleaving into one seq stream. So it needs no scheduling
> coordination with this property whatsoever. The resolution this section
> recommended ("scope it to phases with no import, and/or move it SUT-side onto
> the witnessed column") is what Q10 independently chose — the second half of it,
> unconditionally.
>
> **No action remains.** The analysis is retained below because it is the reason
> the wire-`time_us` proxy must never be reintroduced as a monotonicity surface
> in any *other* property.

Verified conflict (as it stood before Q1/Q10). That property's workload-side assertion was
`Always(time_us non-decreasing as seq increases)` read from a `/subscribe-v2`
stream. Because `time_us == DisplayTimeUS()`, **any successful import makes that
assertion fire on correct behaviour**:

- A patched row inside a sealed segment now carries an arbitrary imported
  timestamp while its seq-neighbours still carry `witnessed_at`, so a
  `cursor=0` cold replay is non-monotonic at that row.
- The stamper makes it permanent at the tip: every future update of an imported
  path is born with the imported (historically *earlier*) value, so the live
  stream is non-monotonic for that path forever.

Can the CSV be built to preserve wire monotonicity? **No** — preserving it would
require each imported value to lie between its seq-neighbours' `witnessed_at`
values, which are wall-clock at ingest. (Q4 later moved CSV construction to
**runtime**, which would let a workload bracket a *single* row, but not a
population — so the answer is unchanged in substance, only in reason.)

Two clean resolutions, both to be applied to the *other* property, not this one
— **Q10 adopted the second, unconditionally**:

- Scope its workload-side clause to test phases with no import (mutually
  exclusive scheduling), **and/or**
- move it SUT-side onto the column the documented invariant actually names.
  `docs/README.md` §8 says it is **`witnessed_at`** that "has to stay honest and
  monotonic with the sequence number"; `indexed_at` is explicitly the operator-
  overwritable display value. The SUT-side variant that property already
  proposes (a `validateSegmentWitnessedAtMonotonicity` analogue over
  `Header.Min/MaxWitnessedAt`) is **unaffected by import** — `Patch` copies the
  envelope verbatim and the `eventGuard` rejects any `WitnessedAt` mutation.

Also verified: timestamp-cursor resolution is unaffected. `internal/subscribe/cursor.go:281-319`
binary-searches on `MinWitnessedAt`/`MaxWitnessedAt`, never on `IndexedAt`. So
the import breaks the wire-display proxy, not the cursor contract.

## Reachability — **simplified by Q4**

See `import-converges-under-crash-and-resubmission.md` for the full staging
analysis (it is shared by all three import properties). **Summary as of Q4:** two
env vars (`JETSTREAM_TIMESTAMP_IMPORT_TOKEN`, `JETSTREAM_TIMESTAMP_IMPORT_DIR`),
a CSV the workload **generates at runtime**, and one bearer POST over the public
listener, gated on steady state.

> **Superseded:** the previous summary said "a CSV baked into the SUT image at
> build time." Q4 removed that. Because the workload runs against a *live*
> server, it reads back which records exist (via the bundled client or
> `listRepos`) and writes the CSV then — so there is **no image change**, no
> ~40-line offline generator, and no pinned `JETSTREAM_SIM_SEED` /
> `JETSTREAM_SIM_INITIAL_RECORDS` derivation to keep in sync.

**The anti-vacuity risk changes shape but does not go away.** The old risk was
*derivation drift*: a baked CSV whose triples no longer matched the world. That
is eliminated — the workload observed the records it names. The remaining risk is
narrower and still real:

- a path that exists but whose rows are **all still in the active unsealed
  segment** yields `SegmentsExamined > 0, SegmentsPatched == 0`, because Phase C's
  unit of work is a *sealed* segment with an offset file. The preamble's
  `ForceRotate` mitigates this for rows appended before submission, but a path
  chosen from the live tail milliseconds earlier can still miss;
- a path whose rows were **compacted away** between read-back and submission.

So `Sometimes(jetstream_import_segments_patched_total > 0)` and
`Sometimes(jetstream_import_rows_mutated_total > 0)` remain **mandatory**, and
the workload should prefer paths it read from `listSegments`-backed sealed data
rather than from the live tail.

## Second-order finding: the stamper is a per-append pebble lookup inside the writer lock

Not asserted by this property, but discovered while validating it and recorded
here so it is not rediscovered. Once **any** rule is resident, `Stamp` runs for
every materialization event inside `w.mu`:

- `s.mu.RLock()` + a map probe on `ev.Collection` (`rules.go:151-156`) — the
  cheap gate;
- if the collection matched: `s.has(keyPath(ruleKeyHasSpecific, …))` → a pebble
  `Get`; if that hits, a **full `cbor.ComputeCID` over the event payload** plus a
  second `Get`; then a third `Get` for the all-versions key (`rules.go:158-179`).

The gate is per **collection**, not per path. One CSV line naming
`app.bsky.feed.post` therefore puts 1–3 pebble `Get`s inside the writer lock for
essentially all simulator traffic. This is structurally the #289 shape (a
per-append cost inside `appendLocked` that collapsed ingest to ~400 events/s),
on a code path with no throughput coverage and no existing metric.

> **Q4 dispositioned this: it is a *benchmark*, not a fault target.** The
> suggestion of a fourth Antithesis property
> (`import-stamper-does-not-collapse-ingest`) is **withdrawn**. Q4's wording: the
> cost is structurally #289's shape and "deserves its own throughput guard rather
> than an Antithesis property." Fault injection does not make a per-append pebble
> `Get` inside `w.mu` more or less expensive; a bench does. Recommended follow-up
> outside the campaign: a `just bench` target over `appendLocked` with one
> resident rule naming a high-traffic collection, plus a metric on `Stamp`
> latency so operators can see it. Keep the pairing note with
> `ingest-keeps-pace-with-firehose` only as a hint about *where* a regression
> would surface, not as a second property.

## Open questions and what changes on the answer

- ~~**Is the operator-triggered import in scope for this campaign at all?**~~
  **ANSWERED (Q4): yes**, as a dedicated crash-loop test template. All three
  import properties stay. The catalog corrections this file predicted would be
  needed if the answer were "no" are needed anyway — see
  `import-patch-is-a-generation-change-source.md`.
- ~~**Is `Always` or `AlwaysOrUnreachable` right for the post-resync clause?**~~
  **MOOT, twice over.** Q6 makes `world.GenerateSyncForTest`
  (`internal/simulator/world/traffic.go:552`) a **direct in-process call** — there
  is no endpoint to build and never was after the merge — so the trigger exists.
  But Q4 moved the resync clause **out of the campaign** into the repo-side
  oracle tier, where the same call was always available. Nothing here is gated any
  more.
- ~~**Does a compaction pass ever drop an imported row *and* fail to have a
  stamped successor?**~~ **Promoted out of open questions into a kept clause** —
  this is the `ReloadCollections` window, item 2 of "What survives in the
  campaign". It is the one clause where fault injection genuinely beats a
  deterministic test, so it survives the Q4 split while the rest of the
  compaction-erasure family moves to the oracle tier.
- **New (Q4): does the durability half need its own property entry at all, or is
  it a clause of the crash-loop?** Q4 folds it into
  `import-converges-under-crash-and-resubmission`'s template. The residual
  question is bookkeeping: if it is a clause there, this catalog entry shrinks to
  the `ReloadCollections` window plus the envelope check plus the stamp-error
  `Unreachable`, which is a **P1-sized** property, not the P0 the catalog
  currently lists. Recommend re-grading; flagged rather than decided because
  priority is a catalog-level call.
- **New: who owns the moved-out oracle tier, and does it block anything?** #269's
  DoD item stays unchecked until someone writes it. Nothing in the campaign
  depends on it, but the campaign no longer covers it either, so the honest
  statement in the catalog is "still absent, now explicitly out of scope" rather
  than "covered". `(needs human input)` on scheduling only.

### Investigation Log

#### Is the #269 "oracle coverage for import-then-rewrite" DoD item still absent?

- Examined: `gh issue view 269` (body, 4 comments, labels, closedAt);
  `grep -rn "RunImport\|ImportSelector\|ImportRules\|import-rules" internal/oracle/`;
  all 13 `func Test*` names in `internal/ingest/orchestrator/import_pass_test.go`;
  `grep -rn "func Test.*Import.*Compact\|func Test.*Compact.*Import\|func Test.*Import.*Resync\|func Test.*Stamp" --include='*_test.go' .`;
  `internal/ingest/writer_test.go:746,775`; `specs/oracle.md:212`.
- Found: zero oracle-tier import coverage. The only `internal/oracle` mention is
  a comment. The only stamper tests are two unit tests
  (`TestAppend_TimestampStamperRunsBeforeAdmission`,
  `TestAppend_TimestampStamperErrorLeavesEventUnadmitted`). `specs/oracle.md:212`
  documents `TestRunImport_StrictMemPowerLossPatchCrashpoints` as caller-level
  strict-FS, i.e. `segment.Patch` durability seams only — not import-then-rewrite.
- Not found: any test in the repo that runs an import and *then* a compaction
  pass, a resync, or a restart.
- Conclusion: the DoD item is genuinely unimplemented. This property is the
  regression target the closed issue asked for and did not get.

#### Does the import make `witnessed-at-monotonic-under-concurrent-ingest`'s workload assertion fire on correct behaviour?

- Examined: `segment/event.go:90-104` (`DisplayTimeUS`); all five
  `DisplayTimeUS()` call sites (`internal/subscribe/encoder.go:81,125,216,231`,
  `internal/client/decode.go:39`); the v2 wire structs
  (`internal/subscribe/encoder.go:89-120`) and
  `internal/client/livedecode.go:22`; `internal/subscribe/cursor.go:281-319`;
  `docs/README.md` §8 ("two timestamps per event"); `segment/patch.go:167-194,
  259-273, 414-436`.
- Found: `time_us` **is** `DisplayTimeUS()` on every wire path, and the wire
  envelope carries no separate witnessed field, so a workload cannot separate
  the two after an import. Cursor resolution uses `Min/MaxWitnessedAt` only, so
  it is unaffected. `Patch` provably cannot move `WitnessedAt` (guard) or the
  header envelope (copied verbatim).
- Not found: any wire field, header field, or endpoint exposing per-event
  `witnessed_at` alongside `time_us`.
- Conclusion: the conflict is real and one-directional — the import breaks the
  wire-`time_us` *proxy*, not the documented `witnessed_at` invariant. Fix
  belongs on the other property (scope it, or move it SUT-side onto the
  witnessed column). Recorded rather than tagged, since it is settled.

#### Q4/Q6/Q10: what does this property still own after the interview?

- Examined: `open-questions.md` Q4, Q6, Q10, Q1; then re-verified in code —
  `internal/timestamp/rules.go:144-180` (`Stamp`), `:284-291`
  (`ImportRulesFromCSV` ingest-then-`ReloadCollections` ordering);
  `internal/ingest/writer.go:415-420` (stamp before admission);
  `segment/patch.go:414-436` (`eventGuard.verify` rejects any `WitnessedAt`
  mutation) and `:250-278` (header envelope rebuilt from the source's own
  bounds); `internal/simulator/world/traffic.go:552`
  (`GenerateSyncForTest`); `internal/oracle/` (still zero import coverage).
- Found: the erasure half is deterministic and sequencing-driven, exactly as
  #269's own body and DoD describe, so it belongs in an oracle tier — Q4's split
  is well-founded. The `ReloadCollections` window is the opposite: it is a race
  between an SST ingest completing and a resident map refresh, widened by CPU
  throttle, and no deterministic tier targets it. `Patch` provably cannot perturb
  the witnessed column or the header envelope, which is what makes the
  Q10-reshaped `witnessed-at-monotonic` assertions immune to imports and
  dissolves the scheduling conflict this file previously carried as a blocker.
  `GenerateSyncForTest` is exported and in-process after Q6, so the trigger
  question was moot from two directions.
- Not found: any new oracle-tier import coverage since the previous entry — #269's
  DoD item is **still** unchecked at this commit, and the Q4 split does not change
  that; it relocates the obligation from the campaign to the repo.
- Conclusion: the property survives, materially smaller and honestly scoped. Its
  Antithesis-specific content is now one race (`ReloadCollections`), one cheap
  standing check (witnessed envelope), one SUT-side `Unreachable` (stamp error),
  and a durability assertion that lives inside the crash-loop template. Its
  headline mechanism is documented as forgone rather than covered.

#### Is the operator-triggered import in scope for this campaign?

> **ANSWERED by Q4 (2026-08-02): yes.** The finding below — that it was genuinely
> unresolvable from code, docs, issues, or the scratchbook — stands as the reason
> it had to be an interview question. Retained for the audit trail.

- Examined: `antithesis/scratchbook/deployment-topology.md` §Configuration,
  §Assumptions, §Open Questions, §Do not port; `property-catalog.md` §Assumptions
  and §Open Questions; `antithesis/scratchbook/evaluation/coverage-balance.md`
  §2.2; `antithesis/scratchbook/evaluation/wildcard.md:285-351, 924`;
  `docs/README.md` §8/§8.1; `specs/gotchas.md` import entries.
- Found: the evaluation artifacts flag the subsystem as the largest coverage gap
  and sketch the config needed, but nothing in the codebase or the research
  artifacts states whether an operator-triggered, token-gated maintenance
  operation is inside the campaign's boundary. `deployment-topology.md`
  §Configuration does not mention either import env var, so the subsystem is
  currently unreachable by construction. Nothing in the repo scopes an
  Antithesis campaign at all (no compose harness exists).
- Not found: any scope statement, in code, docs, issues, or the scratchbook.
- Conclusion: genuinely unresolvable from the code. Tagged
  `(needs human input)` on all three import properties. Not invented.
