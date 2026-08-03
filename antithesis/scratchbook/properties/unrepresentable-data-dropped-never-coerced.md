# unrepresentable-data-dropped-never-coerced

Evidence for the catalog property of the same slug.

## The claimed guarantee the catalog's claimed-guarantees table is missing

`AGENTS.md`, "Practices → Never crash, and never corrupt data":

> If upstream record data cannot be represented safely in Jetstream's internal
> format (for example a field exceeds a segment column width), **drop** that
> record or event, increment a warning/error metric, and log bounded diagnostic
> fields. **Do not silently truncate or coerce it.**

Three separate obligations — drop, account for it, do not coerce — and the
catalog asserts none of them. It is also the only claimed guarantee in the repo
that specifies *escalation granularity* per ingest path, which is the part that
can silently widen.

## The contract, as implemented

`internal/ingest/drop_metrics.go` defines a closed 5-reason × 2-source enum, with
the escalation rule written into each constant's doc comment. Verified against
the call sites:

| Reason | Live path | Backfill path |
|---|---|---|
| `invalid_rev` | drops the **whole event**, cursor advanced past it permanently (`consumer.go:610-627`) | **fails the whole repo**, retried (`backfill/handler.go:106-109`) |
| `invalid_collection` | drops the op, siblings survive (`events.go:93-98` → `consumer.go:631-654`) | drops the record, siblings survive (`handler.go:203-215`) |
| `invalid_rkey` | drops the op, siblings survive | drops the record, siblings survive |
| `field_too_long` | drops the op, siblings survive (`consumer.go:700-712`) | drops the record, siblings survive (`handler.go:165-179`) |
| `missing_block` | drops the op, siblings survive (`events.go:188,263,394`) | **never emitted — no call site exists** |

The last row is a verified structural asymmetry, not an omission in the docs.
`grep -rn 'IncDropped\|AddDropped'` over `internal/ingest/backfill/` yields
exactly three sites (`handler.go:107,167,209`) covering `invalid_rev`,
`field_too_long`, and the `splitRecordPath` pair. On the backfill path a missing
block is fail-loud twice over: `atmosrepo.LoadCompleteFromCAR`
(`backfill/selected.go:253`, `retry.go:380`) rejects a structurally incomplete
CAR up front, and a leaf whose block is absent errors out of the walk
(`handler.go:154-157`, `"get block %s/%s"`). So
`jetstream_ingest_dropped_events_total{source="backfill",reason="missing_block"}`
is a permanently-zero series, and an increment on it means the backfill path has
started silently dropping ops. That makes it a free, high-signal `Unreachable`.

### Q16 (2026-08-02): confirmed empty, confirmed intended — with three corrections

**(a) Where the assertion goes: the choke point, not the call sites.** Structural
emptiness is a claim about call sites that **do not exist yet**, so asserting at
today's call sites asserts nothing about tomorrow's. Put one
`dst.Unreachable("backfill drop counted as missing_block", …)` inside
`DropMetrics.AddDropped` (`internal/ingest/drop_metrics.go:123`) guarded on
`source == DropSourceBackfill && reason == DropReasonMissingBlock`. Verified this
is a true choke point: `IncDropped` (`:117`) is a one-line delegation to
`AddDropped`, so the single site covers both entry points and any future caller in
any package. Expected **PASS**.

**(b) Correction to this file's own evidence: `LoadCompleteFromCAR` guards only
two of three download paths — and that strengthens the assertion.** The two cited
above (`selected.go:253` selected-repo mode, `retry.go:380` failed-repo retry) are
real, but the **primary bootstrap path** goes through atmos's backfill engine,
which does `LoadFromCAR` + `rp.CheckComplete()` **inside the dependency** (fixed
in atmos v0.2.10, per the #168 diary). So the cell's emptiness partly rests on an
invariant enforced in a third-party module. That is not a weakness — it makes the
`Unreachable` double as a **tripwire on a careless atmos version bump**, which is
the single most likely way this cell ever becomes non-empty.

**(c) The fail-loud is *intended*, with strong primary evidence.** The #168 fix
**deliberately deleted** the handler's tolerate-ish bandaid ("both `handleRepo`
and `validateRepoMaterializations` no longer re-tag a missing block… completeness
is now guaranteed upstream") and **pinned fail-loud with a renamed regression
test**, `TestSegmentHandler_MissingDownloadedRecordBlockSurfacesError`. Tolerance
for missing blocks is explicitly scoped to the **live** path:
`drop_metrics.go:49-51` says "absent from the commit's **CAR diff** (partial CARs
are spec-permitted but unarchivable)" — diff CARs may legitimately omit blocks;
full-repo `getRepo` CARs may not. A future "tolerate partial full-repo CARs"
change would have to revert a pinned regression test and a documented decision, at
which point removing the `Unreachable` is a legitimate part of that change. **The
assertion forcing that conversation is it working as designed, not a false
alarm.**

**(d) Mandatory non-vacuity floor.** Pair the `Unreachable` with `Sometimes` on
each of the **four populated backfill cells** — `{backfill, invalid_rev}`,
`{backfill, field_too_long}`, `{backfill, invalid_collection}`,
`{backfill, invalid_rkey}`. The simulator's adversarial world generates all four
(`internal/simulator/world/adversarial.go:67`). Without that floor a passing
`Unreachable` is indistinguishable from the validation gate never having run at
all.

**(e) Honesty note that must survive into the catalog.** The dangerous direction
is a whole-repo failure silently downgraded to op-level drops, and it splits in
two. The **polite** downgrade — drop **and** count — is what this cell's
`Unreachable` catches. The **impolite** one — drop without counting — cannot be
caught by any counter-side assertion at all, and needs ground-truth comparison
(clause 1, the survivors check, and `firehose-ground-truth-coverage`). Do not let
the cell assertion be read as covering both.

The counter family is `jetstream_ingest_dropped_events_total{source,reason}`,
pre-registered for all ten pairs at construction so zero-valued series appear
immediately, and `IncDropped` **panics** on an unregistered pair (programmer
error, not upstream input).

## Everything needed to drive it already exists — and after Q6 it is all direct calls

> **Updated for Q6 (2026-08-02).** The simulator and the oracle workload are one
> process. Every generator and ledger accessor below is a **direct Go call on the
> `*world.World` pointer the workload constructed** — there is no
> `POST /_oracle/generate`, no `GET /_oracle/adversarial-ledger`, and no
> serialisation of `GeneratedChainOp` or `AdversarialEntry` over any wire. This
> property was one of the four clusters gated on `/_oracle/generate`; that gate is
> gone. The **only** HTTP left in the loop is scraping jetstream's `/metrics`,
> which crosses the one boundary that still exists.

- `world.GenerateAdversarialOpForTest(ctx, idx, badKey, reason)`
  (`world/adversarial.go:156`) emits one `#commit` carrying **two** create ops: a
  lie on `badKey` inserted via raw `mst.Tree.Insert` (bypassing `repo.Create`'s
  validation so the signed MST, the CAR diff, and the wire op all agree and the
  commit verifies cleanly), plus **a benign sibling**. Its doc names the sibling
  as "the survivors-contract probe" and returns it as a
  `world.GeneratedChainOp{Action, Collection, Rkey, Rev, Payload}` — i.e. the
  exact row the archive must contain, **as ground truth handed to the workload by
  the world**, not as anything read back from jetstream. `reason` accepts
  `"invalid_collection"`, `"invalid_rkey"`, `"field_too_long"`.
- `world.InjectAdversarialRecordForBackfill(ctx, idx, badKey, reason)`
  (`adversarial.go:227`) commits a lie **silently**, so it is served by `getRepo`
  without ever appearing on the firehose. The package header records why this
  exists: invalid UTF-8 cannot ride a live `#commit` `op.Path` (CBOR text string,
  rejected by atmos's decoder) but *can* sit in a getRepo CAR's MST node
  (`KeySuffix` is a CBOR byte string), so invalid-UTF-8 lies are backfill-only.
- `world.AdversarialLedger().Entries()` → `[]AdversarialEntry{Source, Layer,
  Reason, Seq, DID, Collection, Rkey, WholeEvent}`.
- `oracle.ExpectedDropFloors(entries)` (`oracle/adversarial.go:173`) folds the
  ledger into the minimum count each gate-owned `(source, reason)` series must
  show — **floors, not exact counts**, by its own doc, because independent drops
  (swarm-fault `missing_block`) share the family, and because a whole-event drop
  increments once regardless of how many rows it kills.
- `oracle.ScrapeDropCounters(ctx, client, baseURL)` (`adversarial.go:112`) already
  takes an `*http.Client` and a base URL and parses `/metrics` — proof that HTTP
  observation of this family was always the intended shape, and the one piece that
  is still HTTP after the merge (jetstream is a separate container; `/metrics` is
  on its debug listener, so `JETSTREAM_DEBUG_ADDR` remains a hard prerequisite).

All of `AdversarialLedger`, `ExpectedDropFloors`, and `ScrapeDropCounters` are
reusable unchanged. The two planned endpoints that would have carried the
generators and the ledger are **deleted, not deferred** (Q6).

**Fault-domain note (Q6).** This property lives in the **privileged
(sim+workload) container**: it needs the world to generate lies and the ledger to
know what it generated. That container also carries the upstream relay link, so a
partition between it and jetstream stops the lies *and* the metrics scrape at
once. Two consequences: the counter comparison must run in an
`ANTITHESIS_STOP_FAULTS` quiet window (which the reset-awareness question below
already wanted), and the *interesting* fault-steering — which ingest path delivers
a given repo — is driven by faulting that same link, so the generate and the
observe phases must be separated in time rather than interleaved.

## The five mutants this targets

Read from `testing/mutation/mutants/`:

- **m038** `live_op_path_gate_skipped` — `validateOpPath`'s result ignored, so
  `$`-prefixed collections and null-byte rkeys archive verbatim. Tier: default.
- **m039** `backfill_rkey_gate_skipped` — `splitRecordPath` stops classifying
  invalid rkeys (NSID half left intact: a partial-refactor model). Tier: default.
- **m040** `live_op_drop_escalated_whole_event` — a per-op drop escalated to an
  `InvalidEventError`, killing the benign siblings. The **wrong-severity** class.
  Tier: default.
- **m041** `identity_swallowed`.
- **m042** `missing_block_arm_discards_siblings` — the consumer's per-op-drop arm
  `continue`s instead of falling through to the append, so a single partial-CAR
  commit costs every record it carried. Its own failure-mode note is the sharpest
  statement of the stakes: *"permanent, metric-invisible data loss that the drop
  counters actively mask (they report exactly the drops the operator expects to
  see)."* Tier: **frames only** — not the default tier.

That the counters *mask* the loss is why the survivors clause cannot be replaced
by a counter check. Only an absolute assertion that a specific known-generated
row is present catches m040/m042.

## What Antithesis adds over the deterministic tier

The polite case is closed: #204 (child of #31) landed the adversarial world modes
and the oracle asserts reason labels, the survivors contract, cursor advance, and
per-mode anti-vacuity. #204's own DoD lists "Mutants against the new gate (e.g.
validation-skipped, wrong-severity) killed and banked."

What that tier cannot do:

1. **Fault-steer which path delivers a repo.** During bootstrap both paths see
   the same repo: the backfill engine downloads it via `getRepo` while the
   bootstrap-live consumer archives its `#commit` frames into
   `backfill/live_segments`. Which path a given record arrives by — and therefore
   which escalation rule applies — depends on whether `getRepo` succeeded. The
   deterministic swarm deliberately keeps faults inside atmos's retry budget so
   every faulted repo still completes (`SwarmFaultPlan.CheckWithinRetryBudget`);
   Antithesis does not respect that budget, which makes the budget-exceeding
   regime the default.
2. **Make the merge filter arbitrate.** `shouldKeep`
   (`orchestrator/merge_filter.go:44-57`) drops a bootstrap-live row when the
   DID's `repo/<did>.Backfill.Status == complete` and `ev.Rev <=
   st.Backfill.Rev`. `isBackfillRevFilteredKind` covers commit kinds **plus
   `KindSync`**, and `segment.KindDelete.IsCommit()` is true — so a backfill that
   completed at the head rev is licensed to erase the live rows for that rev,
   including deletes and sync tombstones. The predicate's own comment flags the
   cross-component dependency: its correctness "leans on
   `internal/ingest/backfill/handler.go` stamping `commit.Rev` … onto every
   synthetic Create event." A backfill that completes at head rev while having
   *gate-dropped* an op therefore erases the live row that carried it, and the
   only trace is `merge_events_dropped_total` plus the drop counter.
3. **Reach the `invalid_rev` divergence.** This is the one reason whose escalation
   is genuinely asymmetric: live drops the whole event and advances the cursor
   past it *permanently*, while backfill fails the repo and retries forever. A DID
   whose head commit carries a signed bad rev is archived by neither path (the
   world's own doc says such an account must be quiesced afterwards). Under
   Antithesis the retry is also being faulted, so the DID sits in `StatusFailed`
   across the merge boundary. The obligation that survives is accounting: the loss
   must be visible on `{backfill, invalid_rev}` and in the repo's failed status,
   never silent.
4. **Compaction as the terminal amplifier**, running concurrently with all of the
   above at the Profile interval (~20s) with a tombstone cap of 1 — the cap is the binding knob, and a 5s cadence is unreachable anyway since `minCompactionTriggerSpacing` is 30s.

## What "never coerce" means as a checkable clause

`segment.ValidateEvent` runs before append on both paths, so an archived row
always *satisfies* the column widths — checking the archived widths therefore
proves nothing. The coercion clause has to be stated against ground truth: the
workload knows `badKey` verbatim because it chose it, so it asserts that no
archived row carries a *prefix or truncation* of `badKey`, and no archived row
carries `badKey` itself. That distinguishes "dropped" (correct) from "truncated
to fit" (the forbidden coercion) from "archived verbatim" (m038/m039).

## Open questions, with what turns on the answer

- **Can a `field_too_long` lie be made to arrive by different paths in different
  runs?** The survivors clause is only escalation-*width* coverage unless the
  delivering path varies. `field_too_long` rides both paths (a legal 256–512 byte
  rkey passes the wire encoder); invalid UTF-8 is backfill-only by the recorded
  spike. Whether a truncated/failed `getRepo` reliably steers a given record to
  the live path only, and back again on retry, decides whether clause (4) — the
  merge-filter arbitration — is reachable at all or is decoration.
- ~~**Is `{backfill, missing_block}` provably unreachable, or merely unreached
  today?**~~ **ANSWERED (Q16).** Verified structurally empty and verified
  intended; the assertion moves to the `AddDropped` choke point and ships expected
  to PASS, with the four-cell `Sometimes` floor as its non-vacuity guard. See the
  Q16 subsection above and the investigation log below.
- **Do the drop counters survive a restart in a way the floors can tolerate?**
  Prometheus counters reset on process death, and Antithesis restarts jetstream
  routinely, while `ExpectedDropFloors` accumulates over the world's whole
  lifetime. So the floor comparison must either be reset-aware (track the last
  scrape and compare deltas across a restart-free interval) or be scoped to a
  window with no container restart. Getting this wrong produces a false failure
  every single kill, which would drown the real signal.
- **Does `world.GenerateAdversarialOpForTest`'s `mutationMu` still set a rate
  ceiling after the merge?** Reduced, not removed. Q6 deletes the HTTP hop, so the
  lock is no longer held across a request — but the workload goroutine and the
  simulator's own traffic generator are now goroutines in the **same process**
  contending on the same `w.mutationMu`, so a tight generate loop still throttles
  honest traffic. The ceiling is now a scheduling choice the workload owns rather
  than a protocol artefact, which is strictly better; it still needs a measured
  rate rather than a guessed one.
- **New (Q6): does the choke-point `Unreachable` need the `dst` wrapper, and is
  that acceptable in `internal/ingest`?** The assertion at `drop_metrics.go:123`
  is **SUT-side**, which Q2 makes available (paradedb-style `internal/dst`, real
  under `//go:build antithesis`, no-op otherwise). Worth confirming at
  implementation time that `internal/ingest` importing `internal/dst` is
  acceptable to the reviewers — `drop_metrics.go` is on the universal ingest path,
  so the stub arm must genuinely compile to nothing. `(needs human input)` only if
  the reviewers object to the import site; the mechanism itself is settled.
- **New: does an atmos version bump need a paired review of this assertion?** Per
  correction (b), the primary bootstrap path's completeness guarantee lives in
  atmos, not jetstream. The `Unreachable` firing after a bump is a *correct*
  finding, but nobody will expect it. Worth a one-line note next to the assertion
  and in `specs/gotchas.md`.

### Investigation Log

#### Is the escalation contract really 5 reasons × 2 sources with per-path granularity, and does the backfill path emit `missing_block`?

- Examined: `internal/ingest/drop_metrics.go` (full),
  `internal/ingest/backfill/handler.go:90-240`,
  `internal/ingest/live/consumer.go:595-720`,
  `internal/ingest/live/events.go:70-400` (drop construction sites),
  `internal/ingest/live/errors.go:30-100`, plus
  `grep -rn 'IncDropped\|AddDropped\|DropReason'` across the repo.
- Found: the enum is closed and pre-registered; each constant's doc states its
  escalation. Live `invalid_rev` → `continue` + `noteUpstreamSeq` (whole event,
  cursor advanced); backfill `invalid_rev` → `return fmt.Errorf` (whole repo).
  `field_too_long`, `invalid_collection`, `invalid_rkey` are op/record-level on
  both. The backfill package has exactly three drop-counter call sites and none of
  them is `missing_block`; a missing leaf block returns an error from the walk and
  `LoadCompleteFromCAR` guards structural completeness before the walk runs.
- Not found: any backfill path that degrades a missing block to an op-level drop.
- Conclusion: the 5×2 grid has one structurally-empty cell, which becomes an
  `Unreachable` assertion. Recorded as a contract table in this file so the
  escalation claims in the catalog entry are checkable.

#### Q16: is the empty cell's fail-loud intended, and where should the assertion sit?

- Examined: `internal/ingest/drop_metrics.go` in full, with attention to
  `IncDropped` (`:117`), `AddDropped` (`:123`) and `DropReasonMissingBlock`'s doc
  (`:48-51`); `internal/ingest/backfill/handler.go:107,151-153,167,209,226-232,
  259-261`; `internal/ingest/backfill/selected.go:253`; `retry.go:380`;
  `internal/simulator/world/adversarial.go:60-75`; the #168 diary entry and its
  renamed regression test.
- Found: `IncDropped` is a one-line delegation to `AddDropped`, so `:123` is a
  genuine single choke point for the whole counter family — one guarded
  `dst.Unreachable` there covers every present and future call site in every
  package. `DropReasonMissingBlock`'s own doc scopes tolerance to the commit's
  **CAR diff** ("partial CARs are spec-permitted but unarchivable"), i.e. to the
  live path, which is the intent statement this file previously said was missing.
  The adversarial ledger's `Reason` doc (`adversarial.go:65-69`) enumerates
  exactly the four gate reasons the `Sometimes` floor needs.
- Not found: any `LoadCompleteFromCAR` call on the **primary bootstrap** download
  path — that path's completeness check (`LoadFromCAR` + `rp.CheckComplete()`)
  lives inside atmos, so two of three paths are guarded in jetstream and one in
  the dependency. This file's earlier "twice over" phrasing was one path too
  generous.
- Conclusion: assertion confirmed valid and moved to `drop_metrics.go:123`; the
  atmos dependency reframed from a weakness into the assertion's most likely real
  catch; the four-cell `Sometimes` floor added as mandatory. Also confirms this
  file's own earlier correction — #53 and #168 were **loud failures at the wrong
  severity, not silent subsetting** — which Q16 independently reached. **Do not
  cite #168 as an observed instance of silent op-level subsetting**; the
  `Unreachable` guards a hypothetical worst-case regression, and that is fine as
  long as it is stated that way.

#### Are #53 and #168 the mechanism the gap brief describes?

- Examined: `gh issue view 53`, `gh issue view 168` (full bodies), and the code
  each names.
- Found: **#53** — a `len/2` CAR truncation landing mid length-varint produced a
  bare `errVarintTruncated` that did not wrap `io.ErrUnexpectedEOF`, so
  `xrpc.IsTransient` judged it permanent, `recordFail` dropped the entire repo,
  and a record present in the world was never archived
  (`oracle: missing did:plc:ofojtzs4… app.bsky.feed.post/22b467tcgarjs`). Fixed in
  atmos by wrapping the sentinel. **#168** — a truncation landing exactly on a
  block boundary "parses cleanly but is incomplete", and the missing interior MST
  node then surfaces at `Tree.Walk` as a **non-transient** `mst: loading node …:
  block not found`, so the DID went `StateFailed` and served an incomplete archive
  until the 4h `RunFailedRepoRetry`. Fixed in atmos v0.2.10 via `CheckComplete` /
  `LoadCompleteFromCAR` / `mst.ErrBlockNotFound`, consumed by jetstream at
  `selected.go:253` and `retry.go:380`. Both are maintainer-authored, closed with
  named fix commits and red-first repros — discriminating primary evidence, not a
  reporter's guess.
- Not found: any evidence that a boundary-truncated CAR produced a **silently
  complete backfill with fewer records**. It produced a *loud* failure at the
  wrong severity. This corrects the gap brief's framing.
- Conclusion: the "indistinguishable at the framing layer from a complete smaller
  CAR" quote is accurate about the CAR reader, but the ingest outcome is
  fail-loud-at-wrong-severity, not silent subsetting. The property is written
  against the *escalation* obligation (which is what actually broke twice) rather
  than against a silent-subset hypothesis that the evidence does not support.

#### Which mutants target this, and are they already killed?

- Examined: `testing/mutation/mutants/m038…m042*.patch` headers and diffs;
  `gh issue view 204`.
- Found: m038/m039/m040 are `expected-tier: default`; m042 is
  `expected-tier: frames` and `tiers: frames` only — i.e. it depends on one
  specific non-default tier plus a live-package unit test. m042's failure-mode
  note states the drop counters actively mask the loss it models. #204 is CLOSED
  with a DoD that includes killing wrong-severity mutants.
- Conclusion: the polite case is genuinely covered, so this property must earn
  its place on the fault-interleaving axis, not by re-asserting what the
  deterministic tier already proves. Framed accordingly, and the catalog entry
  says so explicitly.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
