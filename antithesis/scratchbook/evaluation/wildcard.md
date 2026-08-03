---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-07-28
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: Wildcard lens used the tracker to test whether the catalog inherited framing from the repo's own issue narratives, including whether a dismissed issue (#57) indicates the harness's own assertions are a weaker authority than the catalog assumes.
---

# Wildcard evaluation — jetstream property catalog

Lens 4. The other three lenses evaluate fit, portfolio balance, and
observability. This file is what is left: framing the catalog inherited,
perspectives nobody constructed, cross-cuts between domains, and things that are
simply odd.

Where a finding brushes another lens I say so and state the angle they would
miss.

---

## W1 — The catalog discards the existing harness's single most important methodological rule, and presents the discard as a virtue

**Scope:** catalog-wide. **Properties:** most of category 3, plus
`did-markers-bypass-collection-filter`, `cutover-seam-monotonic-and-gapless`,
`subscriber-seq-content-stable-across-restart`,
`witnessed-at-monotonic-under-concurrent-ingest`, and the over-retention arm of
`compaction-watermark-is-honest`.

The repo states its own oracle-design rule explicitly, in the epic that governs
the whole harness (issue #35, Notes):

> The oracle observation tiers must keep **expectations independent** of the
> system under test: ground truth is derived from simulator world state +
> firehose history, never from the client or server. The client (#77) and
> `atmos` are shared-code blind spots; the direct filesystem/segment observer is
> retained as a separate storage tier so a failure can distinguish a server bug
> from a client bug.

The catalog inverts all three clauses:

1. **Ground truth from the server.** The catalog's dominant observation
   technique is a *differential between two jetstream subscribers* — a
   "reference unfiltered `/subscribe-v2` subscriber" versus a test subscriber.
   `property-relationships.md` §Shared machinery names this "the single
   highest-leverage piece of workload infrastructure" and lists six properties
   built on it. Every one of those comparisons has jetstream on both sides.
2. **Ground truth through the client.** `deployment-topology.md` §Checker reuse
   replaces `ObserveSegments*` — the independent storage tier the epic says is
   *retained specifically so a failure can be attributed* — with "the thick
   client's full backfill stream plus `listSegments`". That routes the archive
   observation through `internal/client` and `atmos`, the two components #35
   names as shared-code blind spots.
3. **The trade is recorded as an asset, not a cost.** `property-catalog.md`
   §Assumptions: "Differential checks (reference subscriber vs. test subscriber,
   replay vs. live, v1 vs. v2) are acceptable where absolute ground truth is not
   reachable. Several serve-path properties are designed this way *deliberately*
   so they need no `world.World` access."

What this costs, concretely:

- **A uniform transformation is invisible.** Any defect that corrupts every
  served copy the same way — a zstd dictionary bound to the wrong ID, a payload
  re-encode, a column decode off-by-one, a `DisplayTimeUS` regression — passes
  clause (d) of `v2-replay-covers-retained-events` ("any seq seen by both
  carries the same payload hash"), passes
  `subscriber-seq-content-stable-across-restart`, and passes
  `did-markers-bypass-collection-filter`, because both sides of the differential
  are downstream of the defect. The archive's entire product claim is
  *byte-exact fidelity to upstream*; that claim is asserted by no property in
  the catalog.
- **A `internal/client` bug is invisible in the direction that matters.**
  `backfill-loss-is-never-silent` asserts "zero yielded errors ⟹ complete
  coverage of the retained set, established differentially" — but the
  differential baseline is a jetstream subscriber, so a client that drops rows
  *and* a server that never had them are indistinguishable. The repo built the
  storage tier precisely to tell those apart.
- **Triage cost.** When an assertion fires in Antithesis, "server or client?" is
  the first question, and the topology has deliberately removed the observer
  that answers it.

**Why the other lenses miss this.** Implementability asks "can the invariant be
observed?" and the answer is yes — a reference subscriber is easy. Coverage
Balance asks "is the risk area covered?" and it looks covered. The defect is in
the *epistemic status* of the observation, which is only visible if you read the
repo's own oracle-design rule against the topology's transport decisions.

**Suggested action.** The independence that matters is not filesystem access —
it is that expectations come from the simulator. The topology already builds
`GET /_oracle/expected-eventlog` (returns `[]EventLogRow` from
`oracle.ExpectedEventLogFromFirehose`) and `GET /_oracle/ground-truth`. Rewire
the differential baselines to those endpoints wherever the property allows, and
keep the reference subscriber only where the claim is genuinely about
*consistency between two jetstream views* (clause (d) of
`v2-replay-covers-retained-events` legitimately is). Add one catalog property —
end-to-end archive fidelity against simulator ground truth (`Compare` /
`CheckFoldConvergence` / `CompareEventLog*`, all listed as "reuse verbatim") —
which today exists only as an `eventually_converge` test command in
`deployment-topology.md` §Test template with no catalog entry, no assertion type,
and no priority. The strongest checker in the existing harness is the one
checker the catalog never turns into a property.

---

## W2 — The catalog treats the mutation campaign as an authority on coverage while applying the opposite standard to issue density

**Scope:** catalog-wide. Load-bearing for the self-justification of categories 3,
5, and 9 and for `v2-replay-covers-retained-events`,
`backfill-loss-is-never-silent`, `cursor-policy-v1-clamps-v2-rejects`,
`v2-zstd-negotiation-never-undecodable`, `did-markers-bypass-collection-filter`,
and all of C3.

`sut-analysis.md` §Bug-history framing gets the issue-tracker epistemics exactly
right: "**issue density measures where the author looked, not where bugs are, and
the absence of issues in a subsystem carries almost no reliability signal**"
(209 of 210 issues, one author). It then applies **no** equivalent discount to
mutation coverage, which is authored by the same person under the same
incentives. Mutant counts are used as a direct coverage proxy throughout:

- Category 5's header: "`internal/xrpcapi` is 1,117 non-test LOC … **zero
  mutants**"
- `v2-replay-covers-retained-events`: "`internal/subscribe` carries exactly one
  mutant."
- `did-markers-bypass-collection-filter`: "**Both mechanisms have zero mutation
  coverage.**"
- `property-relationships.md` C9: "Explicit wire promises with near-zero
  mutation coverage (`internal/subscribe`: 1 mutant; `internal/client`: 1;
  `internal/xrpcapi`: 0)."

Three pieces of primary evidence say the scorecard is a weaker authority than
this usage implies. All three come from `testing/mutation/RESULTS.md` itself.

**(a) The campaign has produced a documented vacuous scorecard, found only by
adversarial review.** From the 2026-07-05 (#203) section:

> **Re-run at `4f2c153` (same day) after an adversarial-review finding proved the
> `2450fec` result vacuous at the end-to-end tier.** m043 originally declared
> `tiers: tombstone,default`; the driver stops at the first killing tier, so the
> pre-existing tombstone unit matrix killed the mutant and
> `TestOracle_DefaultLifecycle` never gated the new #203 lifecycle coverage …
> The mutant's expected-detection block also cited a nonexistent test.

"The driver stops at the first killing tier" is a *structural* property, not a
one-off: a `KILLED` verdict does not tell you *which* tier killed it, so it
cannot support "this package's end-to-end behaviour is covered." The catalog
reasons at exactly that granularity.

**(b) The 43/43 figure is over a catalog the same team prunes, and at least one
pruning is an acknowledged unrecovered coverage loss.** 8 of 51 mutant IDs are
retired (m007, m010, m013, m014, m020, m021, m023, m025). Most retirements are
legitimate (the mutated code was deleted: `internal/overlay` in #177, unbounded
`SnapshotRange` in #178). But m025's retirement note says:

> #183's re-derivation analysis … concluded **no single-edit replacement
> exists**: the recorder is a regression assertion without a gated mutant.

And #35 records m003 as `SURVIVED (accepted-benign)` and m013/m014 as `SURVIVED
… dead paths in this config`, i.e. survivors resolved by re-disposition or
retirement rather than by new coverage. "43 killed, 0 survived" is a true
statement about a curated set, not a measurement of detection power over the
codebase.

**(c) One surviving mutant is a documented blind spot the catalog then builds a
property on.** See W7.

**Why the other lenses miss this.** Coverage Balance reads the catalog's
coverage claims and checks them against the SUT analysis — but both artifacts
cite the same mutant counts, so the claim and its check share a source.

**Suggested action.** Add a catalog-wide note applying the same discount to
mutant density that `sut-analysis.md` applies to issue density: *mutant presence
or absence in a package is evidence about the author's attention, not about
coverage; a `KILLED` disposition does not attribute detection to the end-to-end
tier.* Do not remove the zero-mutant arguments — they are still useful attention
signals, and the catalog's own §Open Questions already makes the right closing
move ("after these properties are implemented, mutants targeting the specific
paths they claim to cover should be added"). The change is to stop treating them
as measurements.

---

## W3 — The #57 negative is unvalidated by the catalog's own standard, and the repo's tracker records the opposite conclusion

**Scope:** catalog-wide (epistemics), with a specific consequence for
`cold-replay-spans-compaction-rewrite` and clause (c) of
`v2-replay-covers-retained-events`.

The catalog's provenance frontmatter and `sut-analysis.md` §Verified negatives
state:

> **#57 is not a defect.** Closed with no fix commit and a maintainer comment
> calling it "a hallucination caused by insufficiently rigorous oracle tests";
> the issue body contains its own disproof and the offending assertion was
> deleted a day later (`51871c6`). Do not build a property on it. The genuine
> member of that family is #156.

Three parts of that are not supported by the primary evidence.

**The issue body does not contain its own disproof.** It contains a section
headed, verbatim, `## Leading hypothesis (unverified)`, whose first open question
is "Confirm the hot-ring source hypothesis by instrumenting hot-vs-cold
provenance per served event." The body offers a plausible benign explanation and
explicitly asks for the discriminating measurement. That measurement was never
taken. Under `references/validating-claims.md`'s own bar — "If you cannot quote
the discriminating detail, you have not validated the claim" — the *negative* is
unvalidated too. The catalog applied a strict standard to promoting claims and a
lax one to demoting them.

**The maintainer comment is a belief, not evidence.** The entire closing comment
is one line: "I believe this to be a hallucination caused by insufficiently
rigorous oracle tests, need #35." It cites a dependency, not a mechanism.

**The tracker records that the symptom was a real production data-loss bug.**
Issue #35, section "### The `superseded record row survived` scheduled-sweep
incident — RESOLVED":

> The recurring `oracle: superseded record row survived` failure was
> **root-caused and fixed**, and it was **not** the `/subscribe`-transport
> torn-read theory originally hypothesized here (that theory motivated #77 but
> was not the cause). It was a genuine production **compaction data-loss bug**
> (#156, fixed in `ad37c8c`) … Surfaced by the #34 synctest bubble.

So the arc is: an oracle assertion fired → the sole maintainer dismissed it as a
harness artifact → the assertion was deleted (`51871c6`, under #77) → months
later the same symptom was re-surfaced by a *different* mechanism and turned out
to be a real compaction data-loss bug served to backfill clients as live records.

The catalog reaches the right *action* (don't build on #57; #156 is the real
one) via the wrong reasoning, and therefore draws the wrong lesson. The lesson
is not "the oracle hallucinates." It is: **this project has a demonstrated
triage failure mode — a true positive in an interleaving-dependent regime, with
a plausible benign explanation available, dismissed and the assertion removed.**

That matters for this catalog specifically, because Antithesis failures will
arrive in exactly that shape, and because the catalog has already pre-conceded
the region where #156 lived:

- `v2-replay-covers-retained-events` clause (c) excludes create/update because
  "compaction and the hot/cold split legitimately differ."
- `cold-replay-spans-compaction-rewrite` declines a safety claim entirely
  because "asserting 'no cold replay ever emits a compacted-away row' would
  contradict a documented non-goal."

Both exclusions are individually defensible (and #77's deletion of the
`cursor=0` replay is the repo's considered position that a live socket is not the
archive-observation surface). Collectively they carve out the precise envelope in
which the repo's worst compaction data-loss bug hid — and they do it *by
inheriting the framing of the dismissal*.

Note also that #57's own Definition of Done was never met: "Decide intended
`/subscribe` contract: is serving uncompacted superseded rows below W acceptable
… **with the chosen contract documented**." `51871c6` deleted the assertion; no
contract was documented. The catalog treats this as a settled non-issue.

**Suggested action.** Two cheap changes.

1. Rewrite the #57 note in `sut-analysis.md` §Verified negatives and the catalog
   frontmatter to say what the evidence supports: *the symptom class was real
   (#156); #57's specific benign hypothesis was never confirmed and the issue's
   DoD (document the `/subscribe`-vs-compaction contract) is still open; do not
   build a property on #57's description.* Keep the conclusion, fix the warrant.
2. `cold-replay-spans-compaction-rewrite` already plans to poll
   `jetstream_subscribe_cold_reads_total` / `hot_reads_total`. Extend it to carry
   **hot-vs-cold provenance per served event** — the exact instrumentation #57
   asked for and never got. That converts a reachability property into the
   settling experiment for a four-month-old open contract question, at roughly
   the cost of one extra label. It also gives clause (c)'s exclusion an
   *evidentiary* basis instead of a documentary one.

---

## W4 — The timestamp import is a runtime-triggerable, in-place mutation of sealed segments with zero catalog coverage

**Scope:** catalog-wide (a whole write path and a whole lifecycle operation are
absent). **Interacts with:** `shared-writer-multi-producer-seq-integrity`, all of
C3, `witnessed-at-monotonic-under-concurrent-ingest`, C5.

This is the largest hole I found, and it is not the generic "operational
scenarios are missing" observation Coverage Balance would make. It is specific,
and it is *cheap to reach*.

**What it is.** `internal/xrpcapi/importts.go` mounts two lexicon methods on
jetstream's **public** listener: `importTimestamps` (a procedure) and
`getImportStatus` (a query). They are gated by a bearer token
(`--timestamp-import-token`; empty default ⇒ always 401) and read a staged CSV
confined to `--timestamp-import-dir` (default `<data-dir>/imports`). Submitting a
job:

- runs `segment.Patch` over **already-sealed** segment files —
  `segment/patch.go:54`: "reorders rows and never changes any column other than
  `IndexedAt`"; `PatchResult.Patched` is "true iff the file was rewritten in
  place";
- calls `liveWriter.ForceRotate` (`internal/ingest/orchestrator/import_pass.go:214`)
  — this is the **fifth concurrent caller** that
  `shared-writer-multi-producer-seq-integrity` names in its Property field;
- checkpoints per-segment progress in pebble (`checkpointSegmentLocked`,
  `loadDoneSegments`, `dropSegCheckpoints`) and resumes across restart via
  `Manager.ResumeIncomplete`, wired as the `import_resume` goroutine root
  (`internal/jetstreamd/runtime.go:629`) — one of the six roots
  `bounded-shutdown-with-wedged-subsystem` proposes to instrument;
- carries `ErrJobInProgress` (409), `ErrNotReady` (503), path-escape rejection,
  and a `CrashInjector`/`IOFaultInjector` seam in `PatchOptions`.

**Why it matters, in four directions the catalog does not cover.**

1. **It is a second, independent violator of "sealed segments are immutable."**
   `sut-analysis.md` §Unproven assumptions correctly identifies that the
   invariant "is true of bytes and false of identity" — but attributes this
   *solely* to compaction rewrites. `segment.Patch` is a separate mutation
   mechanism with its own tmp-file/fsync/rename protocol. Every property in C3
   (`ranged-download-never-splices-generations`,
   `advertised-segment-always-servable`,
   `segment-generation-changes-under-active-download`) reasons about generation
   change as if compaction were the only source. An import running concurrently
   with a ranged download is a second, *operator-triggerable* path into the
   splice window — and unlike compaction it can be triggered at a chosen moment
   by the workload.
2. **It has an acknowledged-absent oracle tier.** `sut-analysis.md` itself
   quotes the issue: "Oracle coverage for import-then-rewrite (currently absent —
   why this went unnoticed)". So this is a self-declared blind spot in a 2,723
   LOC subsystem that mutates durable archive bytes, and the catalog's response
   is no property.
3. **It is a crash-resumable durable-checkpoint path.** Cluster C5's whole
   subject is fsync-then-commit ordering across crash. Import has its own
   ordering protocol (patch the file, rename, commit the segment checkpoint) on
   a code path C5 never touches, with `PatchOptions.CrashInjector` already
   present as the seam.
4. **It is the only way to make `shared-writer-multi-producer-seq-integrity`'s
   stated precondition true.** That property's Property field says "concurrent
   `ForceRotate` from the compactor **and import**". In the planned topology
   import can never run (no token, no staged CSV), so the property's five
   concurrent callers are four by construction — a silent narrowing of a P0
   property's scope.

**Implementability wrinkle, stated honestly.** The workload cannot write the CSV
into the jetstream container without a shared volume, which
`deployment-topology.md` §Compose-level gotchas correctly advises against. Two
clean routes: (a) `COPY` a small fixed CSV into the jetstream image at build
time (one Dockerfile line, no fault-domain coupling, and the topology already
accepts a `Dockerfile.instrumented` variant for day 2); or (b) set
`--timestamp-import-dir` to a path the workload can reach and accept a
narrowly-scoped volume for the *import staging directory only*, which holds no
durable SUT state. Either way the trigger is a plain authenticated POST from the
workload plus polling `getImportStatus`.

**Suggested action.** Add one property to category 1 or 5 — an import job either
completes with every targeted row's `IndexedAt` set and no other column changed,
or leaves the archive byte-identical to its pre-import state, across crash,
restart, and concurrent compaction; plus `Reachable` on the resume path and
`Sometimes` on "a patch landed between two part-requests of a ranged download."
Set `--timestamp-import-token` in the topology config table. And amend
`shared-writer-multi-producer-seq-integrity` to say four callers unless import is
wired.

---

## W5 — The catalog's #1 P0 property is likely vacuous under the fault it names, and the topology says so in a different section

**Scope:** property-specific but hits three P0s.
**Properties:** `durable-metadata-never-ahead-of-segment-data` (primary),
`async-backfill-flush-pipeline-crash-safety`,
`resync-tombstone-never-outlives-its-replacement-set`.

`durable-metadata-never-ahead-of-segment-data` is presented as "the highest-value
single instrumentation point found in the codebase." Its invariant is
`pebbleSeq <= maxSeq+1` after crash and restart — i.e. pebble metadata must never
describe events whose segment bytes are not durable. Its Antithesis Angle:

> Crash-kill inside the window between `segment.Writer.flushLocked`'s fsync and
> `Store.Commit(b, SyncWrites)` … The existing power-loss tier can only crash at
> named crashpoints on a modelled `vfs.MemFS`; **Antithesis crashes anywhere on a
> real filesystem.**

The second half of that sentence is the problem. For `pebbleSeq > maxSeq+1` to
become *observable*, the pebble commit must survive while written-but-unsynced
segment bytes are lost. A container crash-kill does not do that. The topology's
own §Fault seams table says exactly this, two files over:

> strict-mem power-loss VFS … **Stays uniquely valuable.** SIGKILL and a
> container kill **both preserve the OS page cache**; strict-FS reset proves the
> *written-vs-synced* boundary, which is the fsync-before-pebble invariant
> itself. Antithesis's per-directory durability behaviour is documented as
> non-deterministic. **Do not retire.**

`references/faults.md` is equally hedged: restarted containers "**may** lose
non-durable filesystem state."

So the two artifacts, written in the same pass, disagree about whether the
catalog's top-priority property is reachable. The honest reading: Antithesis's
node termination reliably exercises the **ordering** arm (a crash at an arbitrary
point in the multi-step commit sequence, which the enumerated-crashpoint tier
cannot reach) and only *possibly* exercises the **durability** arm (unsynced
bytes discarded), depending on undocumented, nondeterministic per-directory
behaviour. The `Fault requirements` table lists these properties under "node
termination (crash-kill)" with the consequence "these four pass **vacuously**" if
disabled — but does not record that they may pass vacuously *even when it is
enabled*.

**Why the other lenses miss this.** Antithesis Fit checks whether the property is
in the sweet spot (it is — crash-timing exploration). Implementability checks
whether the invariant is observable (it is — the two numbers are already
computed at `ingest.Open`). The gap is between the *fault's semantics* and the
*invariant's precondition*, which requires reading `faults.md` against the
topology's own seam analysis.

**Suggested action.** Two changes, both small.

1. Add a mandatory anti-vacuity partner to
   `durable-metadata-never-ahead-of-segment-data`: `Sometimes("a restart
   observed segment data behind the last pre-crash flush")` — i.e. prove the
   hazard precondition was ever created, not just that the invariant held.
   Without it the `Always` is satisfiable by a platform that never loses a byte.
2. Split the property's justification: the ordering arm is genuine new coverage
   (crash at unenumerated points, real filesystem, real timing); the durability
   arm should be explicitly recorded as *retained by the strict-mem VFS tier in
   CI, not replaced by Antithesis*. That is already the topology's conclusion;
   the catalog should not claim the stronger thing. Add a fault-requirements row:
   "Antithesis discards non-durable filesystem state on restart" as a distinct,
   unconfirmed platform assumption alongside "node termination is enabled."

---

## W6 — `witnessed-at-monotonic-under-concurrent-ingest` asserts on the wrong column, and the product intentionally makes that column non-monotonic

**Scope:** property-specific. Cross-cuts W4.

The property's workload-side invariant is:

> `Always(time_us non-decreasing as seq increases)` checked purely from a
> `/subscribe-v2` stream (each frame carries both `seq` and `time_us`, and
> `indexed_at` defaults to `witnessed_at`) — no SUT instrumentation required.

Verified in code: the wire `time_us` is **not** `WitnessedAt`. It is
`segment.Event.DisplayTimeUS()`, used at `internal/subscribe/encoder.go:81,125,216,231`
and `internal/client/decode.go:39`:

```go
// DisplayTimeUS resolves the timestamp shown to subscribers on the wire
// (the event's time_us). It applies the sentinel-0 fallback from
// docs/README.md §3.2: when an operator has imported an indexed_at value
// (IndexedAt != 0) that display value wins; otherwise it falls back to
// WitnessedAt, the immutable time Jetstream first saw the event.
func (e *Event) DisplayTimeUS() int64 {
	if e.IndexedAt != 0 { return e.IndexedAt }
	return e.WitnessedAt
}
```

Meanwhile every artifact the property's **Why It Matters** cites operates on
`WitnessedAt`, which the wire never exposes: the segment header envelope
(`MinWitnessedAt`/`MaxWitnessedAt`, `internal/manifest/manifest.go:29-30,397-398,439-443`),
`specs/invariants.md`'s cross-segment rule, and timestamp-cursor resolution
(`internal/subscribe/cursor.go:249,281,290-296,314` — `translateTimeUSToSeq`
binary-searches on `MinWitnessedAt`/`MaxWitnessedAt` and compares
`ev.WitnessedAt`).

Two consequences:

1. **The parenthetical is conditionally false, and the condition is a supported
   product operation.** "`indexed_at` defaults to `witnessed_at`" holds only
   until a timestamp import runs — and the import's entire purpose is to write
   operator-supplied `IndexedAt` values from a CSV. I found no monotonicity
   validation in `internal/timestamp` (`rules.go` sorts for SSTable ingest, not
   for seq order). So a legitimate import can make the wire `time_us`
   non-monotonic in seq, and this property's `Always` would fire on **correct
   behaviour** — a false positive on the one property whose justification is
   that "nothing enforces it."
2. **The two halves of the property are about different invariants.** The
   catalog presents the SUT-side
   `validateSegmentWitnessedAtMonotonicity` analogue as "complementary and
   strictly stronger" than the wire check. It is not stronger — it is a
   *different claim*, on the immutable column that the manifest and cursor
   resolution actually depend on. The wire check is a claim about the display
   column that clients sort and render by, which is separately interesting but
   has a documented legitimate exception.

**Why the other lenses miss this.** The observable exists and is trivially
readable, so Implementability passes it. The assertion type is right, so Fit
passes it. The area is covered, so Coverage Balance passes it. Only a check of
what the observable *is* catches it.

**Suggested action.** Split into two properties with distinct messages: (a)
`Always` SUT-side that `WitnessedAt` is non-decreasing in seq within blocks,
within segments, and across segment indices — the `specs/invariants.md` rule,
enforced where it is relied on; (b) a wire-level claim about `time_us`, scoped to
"no timestamp import has mutated a segment in the observed range" (checkable via
`PatchResult`/import metrics or by simply not running an import in that profile).
Also fold in the open question the split exposes: *is `time_us` monotonicity in
seq a client-facing contract at all, given that an import can legitimately break
it while cursors keep resolving on `WitnessedAt`?* `docs/README.md` §3.2 is the
place to check; if it is silent, this is a maintainer question and arguably a
docs defect.

---

## W7 — `ranged-download-never-splices-generations` builds its core assertion on a mutation-campaign survivor the repo has already labelled a closed-loop blind spot

**Scope:** property-specific. Cross-cuts W2.

The property's `Always` is:

> the assembled bytes' own header checksum equals the validated ETag's,
> recomputed with `segment.ReadSealedHeader` — **the same function the server
> used at `getsegment.go:71`, so the comparison is exact rather than
> approximate.**

"Same function" is presented as the source of rigour. Issue #35's survivor table
says the opposite about precisely this pattern:

| Mutant | Disposition | Owning gap |
|---|---|---|
| m009 checksum_range_off_by_one | SURVIVED | #32 — closed-loop checksum / golden corpus |

and, in prose: "Kills **m009** (`checksum_range_off_by_one`, SURVIVED) — the
symmetric write==read checksum is a **closed-loop blind spot** a golden corpus
breaks." `#32` (real-data corpus / golden segments) is still the owning gap.

So the catalog's splice detector inherits, verbatim, the one blind spot the
mutation campaign has an open survivor for: if the checksum's byte range is
wrong in the same way on both sides, a spliced file's recomputed checksum matches
its own header and the `Always` passes. Given that the property's own **Why It
Matters** argues the failure "would likely be **silent**" because "compaction
preserves block topology and does not repack, so a boundary splice can produce a
structurally valid segment containing a *mix* of rows" — the checksum is doing
all the work, and it is the weakest available witness.

**Suggested action.** Keep the checksum comparison (it is cheap and catches the
gross case) but add an independent witness that does not reuse the server's
range arithmetic. Cheapest options, in order:

1. Decode the assembled file's blocks and assert the **seq envelope is dense and
   matches the header's** `MinSeq`/`MaxSeq` and `BlockCount` — a mixed-generation
   file after a compaction drop has fewer rows than its header claims.
   `segment.VerifySealedMetadata` and `checkSegmentStructure` are already listed
   in `deployment-topology.md` §Checker reuse as reusable on a *downloaded*
   segment file, which is exactly this.
2. Fetch the same generation once **unranged** and compare bytes. One extra GET
   per pass; the topology already sizes the world small.
3. Compare the decoded rows against `/_oracle/expected-eventlog` for that seq
   range (see W1) — the only witness that is independent of jetstream entirely.

---

## W8 — No property asserts the ingest drop contract, although the machinery is complete, reusable, and the topology already builds an endpoint for it

**Scope:** catalog-wide (a claimed guarantee with no property).

`AGENTS.md` states a guarantee the `sut-analysis.md` §Claimed guarantees table
omits:

> If upstream record data cannot be represented safely in Jetstream's internal
> format (for example a field exceeds a segment column width), **drop that record
> or event, increment a warning/error metric, and log bounded diagnostic
> fields. Do not silently truncate or coerce it.**

This is implemented with unusual care. `internal/ingest/drop_metrics.go` defines a
**closed enum** of five reasons (`invalid_rev`, `invalid_collection`,
`invalid_rkey`, `field_too_long`, `missing_block`) × two sources (`live`,
`backfill`), pre-registered so "a typo'd label fails loud instead of minting a new
series," with per-reason doc comments specifying *escalation granularity*:

- `invalid_rev`: "Drops the whole event (live) **or fails the repo (backfill)**"
- `invalid_collection` / `invalid_rkey` / `missing_block`: "Drops the op;
  **well-formed siblings in the same event survive**"
- `field_too_long`: "Kept distinct from the spec-invalid reasons so operators can
  tell 'network sent garbage' from 'legal but we chose not to represent'"

And `segment/block.go:11-35` / `segment/errors.go:28-30` enforce the column
widths with `ErrFieldTooLong` rather than truncating.

Everything needed to test it exists and is already claimed as reusable:

- **Generators:** `World.GenerateAdversarialOpForTest(ctx, idx, badKey, reason)`
  takes the drop reason including `"field_too_long"`
  (`internal/simulator/world/adversarial.go:68,155-198`), plus
  `GenerateAdversarialSyncForTest`, `GenerateVerifierRejectedCommitForTest`,
  `GenerateMalformedIdentityForTest`.
- **Ledger + checker:** `w.AdversarialLedger().Entries()` and
  `oracle.ExpectedDropFloors`, both listed in `deployment-topology.md`
  §Checker reuse as "Unchanged."
- **Transport:** the topology builds `GET /_oracle/adversarial-ledger` and
  `POST /_oracle/generate` specifically to expose them.
- **Mutants:** five exist on exactly this contract — m038 (live op path gate
  skipped), m039 (backfill rkey gate skipped), **m040 (live op drop escalated to
  whole event)**, m041 (identity swallowed), m042 (missing-block arm discards
  siblings).
- **Upstream status:** issue #31 closed complete-by-children on 2026-07-08 (#202,
  #203, #204, #205, #206, #207), so the deterministic tier covers it.

And yet: **no property in the catalog asserts it.** The only adversarial-input
property, `upstream-fault-never-exits-the-daemon`, asserts *process survival*
(`Always(process alive)`), not *fidelity*. `/_oracle/adversarial-ledger` is an
endpoint the topology builds for a property that does not exist. The drop counter
appears once, as an exclusion clause in
`durable-metadata-never-ahead-of-segment-data`.

**The Antithesis-specific angle** — why this is not just "the deterministic tier
already covers it": the escalation granularity is *per-path*, and the two paths
see the same repo concurrently during bootstrap (live capture runs while backfill
paginates), then merge. A fault interleaving — a truncated CAR producing
`missing_block` on the live path while the backfill retry succeeds, or vice versa
— can make the same upstream record be dropped by one path and admitted by the
other, and the merge filter has to reconcile two different escalation decisions.
That is not reachable by the deterministic tier's polite ordering, and it is
exactly what `AddGetRepoCARTruncations` (which the topology calls "the
highest-value one on this list") plus network congestion produce.

**Suggested action.** Add one property: for every adversarial op in the ledger,
the record is either present in the archive **byte-exactly** or counted in
exactly one `(source, reason)` drop bucket — never both, never neither, never
present-but-altered; and a bad op never removes a well-formed sibling from the
same commit (m040/m042's contract) — asserted under upstream faults, with
`ExpectedDropFloors` as the reconciler. Add the missing row to
`sut-analysis.md` §Claimed guarantees. This is high value per unit of work: the
generators, ledger, checker, and transport are all already planned.

---

## W9 — jetstream ships an in-product cryptographic archive-fidelity oracle on its public port, and the catalog does not use it

**Scope:** catalog-wide (a missing property, and the cheapest strong one
available).

`internal/repoexport.Verify` reconstructs a DID's repo MST from the local archive
and compares the reconstructed root against the **authoritative** commit root
fetched from the account's real PDS via DID-document resolution
(`loadAuthoritativeRoot`). `VerifyReport` carries
`{Match bool, AuthoritativeRev, AuthoritativeRoot, LocalLatestRev, LocalRoot,
LocalRecordCount, Message}`, with
`rootMismatchMessage = "local reconstructed MST root does not match
authoritative repo root"`.

It is reachable with **no new SUT code, no `/_oracle` control plane, and no debug
listener**: `GET /status?tab=accounts&did=<did>` on the **public** listener
(`internal/web/handler.go:149-155, 181-194, 223-236`). `autoVerifyDID` fires
whenever `tab == "accounts"` and the account is found; `allowRepoAction` gates it
at 4/min/IP unless `--disable-repo-action-rate-limits` is set.

Why this is the strongest single check available:

- **Ground truth is authoritative and cryptographic.** The comparison is an MST
  root, resolved through the DID document to the PDS — in this topology, the
  simulator. That is precisely the independence W1 says the catalog abandoned,
  obtained for free, and it is *stronger* than `Compare` because it is a
  content-addressed root rather than a field-by-field fold.
- **It closes on the whole archive at once.** A single `Match == false` catches
  the entire compaction-erasure family — #156, #262, #168, #53, the
  `#account`/`#identity` rev-asymmetry cluster — from outside, without needing to
  know which one occurred.
- **It has its own Antithesis-shaped seams.** `VerifyConfig.PendingEvents` folds
  "the live writer's not-yet-flushed events … so a record created moments ago is
  reflected before the next compaction flush" — a hot/cold reconciliation race
  between the pending fold and the flush, which is precisely a CPU-throttle
  target. `maxAuthoritativeCommitBlocks = 8` is an unmeasured bound. And it
  depends on the jetstream→simulator link, which the topology already splits, so
  its *error* path is fault-exercised too.

**Caveats, stated honestly.**

- Output is HTML (`internal/web/templates/status.html:500-515` renders
  `{{with .RepoVerification}}`), so the workload must parse it. A machine-readable
  variant would be a small SUT change; regex on the rendered report is viable
  day 1.
- The assertion must distinguish `err != nil` (upstream unreachable — expected
  under faults) from `Match == false` (the archive is wrong). Shape:
  `Always(verifyErr != nil || report.Match)` plus
  `Sometimes(report.Match && report.LocalRecordCount > 0)` for anti-vacuity, plus
  `Unreachable`-flavoured attention on `rootMismatchMessage`.
- The 4/min/IP limiter means the workload needs
  `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true`. This is a **direct exception
  to the topology's blanket advice** in §Configuration ("Do not reuse the
  committed `.env`. It sets `JETSTREAM_SKIP_MERGE_DISCOVERY=true` **and**
  `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true`"). The advice is right about
  `SkipMergeDiscovery` and wrong-by-conflation about the rate limit: that one
  should be set true deliberately. Worth splitting in the topology.
- Verification is only meaningful for a *quiesced* DID (mid-commit divergence is
  legitimate), so this belongs in an `ANTITHESIS_STOP_FAULTS` window or
  `eventually_` command, over DIDs the workload has stopped generating traffic
  for — which the `/_oracle/generate` control plane makes controllable.

The catalog mentions this subsystem exactly once, obliquely, and only as a
performance concern: `ingest-keeps-pace-with-firehose`'s open question notes
"`PendingForDID` … the 4/min/IP fixed-window limiter bounds amplification, so the
honest target is /status latency not ingest rate." So the analysis walked past the
oracle and saw only the latency.

**Suggested action.** Add it as a P0 property in category 1 or 3. It is
plausibly the highest value-per-unit-work item in the entire catalog.

---

## W10 — No property is about one consumer harming another, and the topology makes the heterogeneous-consumer fault impossible

**Scope:** catalog-wide (a usage pattern the planned workload cannot represent).

jetstream's product is a public firehose with many independent consumers, and its
central serve-path design decision is **no per-client outbound queue** — every
subscriber pulls from the shared readable log or the shared cold reader through a
shared block-cache LRU. `internal/subscribe/doc.go`'s claim, per
`sut-analysis.md` §Claimed guarantees, is "A slow reader cannot blow up server
memory (no per-client queue)."

The catalog interrogates that claim in exactly two ways, both **single-consumer**:

- `shed-subscriber-resumes-without-loss` asserts a well-behaved client is never
  dropped — and its Invariant explicitly runs "**only** clients that read every
  frame without artificial delay." The mixed population is excluded by
  construction.
- `cold-read-bounded-work-per-batch` asserts bounded work *per delivered event*
  for a subscriber in the active region — a per-client cost bound, not an
  isolation bound.

Nothing asserts **isolation**: that a hostile or pathological consumer cannot
degrade a well-behaved one. Yet that is the production shape of the two open
serve-path issues the catalog leans on hardest. #300 measured "~1.5 s/batch
across **10 cold subscribers** burning ~11 cores while delivering almost
nothing"; #299's first comment records the coupling chain
(ingest stall → floor freezes → every reconnecting subscriber falls into #300's
grind → the slow detector sheds honest clients). The damage in both is
*cross-consumer*, and the resource the catalog itself identifies as unbounded is
CPU — a shared resource with no per-client accounting anywhere.

Compounding it, the topology has **one** workload container. Antithesis faults are
container-level, so no fault can fall between two consumers: you cannot slow one
consumer's socket while leaving the others fast. Slow consumers can be simulated
in-process (a reader that sleeps), which is enough for the assertion — but the
*fault-driven* version (congestion on one consumer only) is unreachable by
construction, and the topology's §"Why three, and why not fewer or more" does not
consider it.

**Why the other lenses miss this.** Coverage Balance checks risk areas against
the SUT analysis, and the SUT analysis frames #299/#300 as *liveness pathologies*
(§Failure-prone areas item 5) rather than as isolation failures — so the missing
property is invisible from inside that framing. Implementability would ask
whether a mixed population is constructible (it is), not whether anything asserts
its consequence.

**Suggested action.** Add a fairness/isolation property: with N honest
subscribers and one pathological one (a reader that stops consuming, or one
parked at a deep `?cursor=` in the active flushed region), the honest
subscribers' delivery rate and `jetstream_subscribe_adversarial_drops_total` are
unaffected beyond a bound — with `Sometimes` that the pathological consumer was
actually resident and cold. Consider a fourth container (`dstworkload-hostile`)
so the pathological consumer can be independently faulted and independently
partitioned; the cost is one compose service and it also gives
`ranged-download-never-splices-generations` a second observer vantage.

---

## W11 — The over-retention arm of `compaction-watermark-is-honest` is self-referential and cannot detect a lost tombstone

**Scope:** property-specific. Instance of W1, called out separately because the
fix is different.

The invariant:

> `Always` (over-retention): independently re-fold the archive up to W and
> assert `ShouldDrop` is false for every surviving row — an independent
> recomputation, never a reuse of the pass's own snapshot.

"Independent" here means independent of the *compaction pass's snapshot*, not
independent of the *archive*. The re-fold derives the tombstone set from rows in
the archive. So if a tombstone row itself was lost — never archived, or erased —
the re-fold computes no expected drop for that key, `ShouldDrop` is correctly
false, and the surviving superseded row is passed as legitimate. The check is
blind in exactly the direction where a lost delete marker matters most: a
superseded row retained *and* served because its tombstone is gone. Deletion
compliance is the stated stake.

`Kind.IsMaterialization()` guarantees marker rows cannot be dropped *by
compaction* (`sut-analysis.md` §Verified negatives), which narrows this — but the
loss paths the rest of the catalog is about (a crash between two `AppendBatch`
calls in `resync-tombstone-never-outlives-its-replacement-set`, a seq hole in
#244, a segment-aligned drop in #190) are all upstream of compaction and are all
capable of losing a marker row.

**Suggested action.** Derive the expected-drop set for the over-retention arm
from simulator ground truth — the account-delete/record-delete history is exactly
what `GroundTruthFromWorld` and `/_oracle/expected-eventlog` carry — rather than
from the archive's own tombstone rows. Keep the archive-internal re-fold as the
cheap continuous check; gate the ground-truth version on a quiet window. Note
that this also lets the property detect the `CompareEventLogsCompacted` over-drop
direction the topology already calls a "free win" ("**zero non-test call sites
today**").

---

## W12 — Odd: the catalog carries roughly four times the assertion surface its property count implies, with no minimum-viable subset

**Scope:** catalog-wide. Reported as a scoping signal; no single lens owns
aggregate cost.

`references/property-catalog.md` says "Aim for at least 15 properties. Enough to
be comprehensive, not so many that the catalog is overwhelming." The catalog
presents 25. Counting backticked assertion tokens in the file: 44 `Always`,
26 + 11 `Sometimes`, 9 `AlwaysOrUnreachable`, 9 `Always(`, 7 + 1 `Reachable`,
6 `Unreachable` — 113 mentions. Discounting the ~25 that are type-choice
justifications ("`Always` rather than `AlwaysOrUnreachable` because…"), the
distinct-assertion-message count is conservatively 70 and plausibly 90+. Several
single properties carry 8–13: `shared-writer-multi-producer-seq-integrity` alone
specifies nine `Unreachable`s plus two `Always`es plus two `Sometimes`es;
`did-markers-bypass-collection-filter` four `Always` clauses plus five
`Sometimes`; `cursor-policy-v1-clamps-v2-rejects` six plus three.

On top of that the implementation surface includes: ~150 LOC of new simulator
control plane, one flipped line in `cmd/simulator/main.go`, three new
Dockerfiles, a `cmd/dstworkload` binary, an instrumented SUT image for day 2,
SUT-side assertions in ~8 places, a `no_antithesis_sdk`-guarded dependency
addition that requires a maintainer policy decision, and two mutually
incompatible config profiles.

The priority key (P0/P1/P2) is applied **per property**, never per clause, so
there is no way to derive a first implementation pass. A reader trying to
sequence the work has 25 units of which 12 are P0 and none is decomposed.

Related and reinforcing: **16 `(needs human input)` tags** across the per-property
lists, on top of five catalog-wide ones. The catalog is admirably honest about
this — the format demands it — but the aggregate means no property set can be
implemented before a maintainer conversation, and the catalog-wide §Open Questions
batches only four of the sixteen.

**Suggested action.** Two additions that cost a paragraph each. (1) Per property,
mark the **minimum viable assertion** — the one clause worth writing first — so
the first pass is ~25 assertions rather than 90. (2) Consolidate the 16 + 5 human
questions into one ordered maintainer questionnaire, with each question annotated
by how many properties it unblocks. The fault-availability question alone gates
6; the SDK question gates ~8.

---

## W13 — Vague signal: the catalog's rhetoric about the existing harness is more dismissive than the topology's own conclusion

**Scope:** catalog-wide. Stated as vague; I could not turn it into a specific
defect beyond W5.

Almost every Antithesis Angle asserts that the existing harness *structurally
cannot* reach the state: "cannot be provoked by any means available to a `go
test` harness"; "the race detector reports nothing here, so interleaving
exploration is the only tool"; "unreachable by packet-level faults"; "the oracle
structurally cannot see this"; "neither was reachable by any seed sweep or fault
tier." Several of these are well-evidenced. But `deployment-topology.md` §Fault
seams reaches the opposite overall verdict — **five of eight existing seams "stay
uniquely valuable"**, including the strict-mem power-loss VFS ("Do not retire"),
the by-name+ordinal I/O fault injectors ("Antithesis has no 'make the 3rd fsync
of the merge-destination segment return ENOSPC' primitive"), and every
application-protocol `FaultPlan` mutator ("Antithesis drops and delays packets;
it never synthesises a valid-but-wrong response").

The two documents are not contradictory in general — they are describing
different axes — but the *aggregate impression* differs sharply, and in one
concrete case (W5) they contradict each other about the catalog's top-priority
property. My read: the catalog was written with the conclusion "Antithesis adds
value here" already fixed, and each property's Angle field was written to
justify that property rather than to locate it against the existing harness. That
is a normal and mostly harmless bias for a discovery pass. It becomes harmful
where it produces a claim about *what the platform does* (W5) rather than a claim
about what the property needs.

I flag it because it predicts where else to look: any Angle field that asserts a
platform capability rather than a system behaviour is worth re-checking against
`references/faults.md`. I spot-checked three (crash-kill page cache → W5; clock
jitter affects all containers equally → correctly handled in
`witnessed-at-monotonic-under-concurrent-ingest`'s Angle; thread pausing requires
instrumentation → correctly flagged in the Fault requirements table). Two of
three were right. That is a weak signal, not a finding.

---

## Passes

Things I checked from a wildcard angle and found sound:

- **The single-node framing is correct and correctly acted on.** No consensus, no
  replication, `docs/README.md` §6 records replication as DROPPED, replica count
  1. I looked for a hidden second-writer path and found the opposite: pebble
  `LOCK` plus read-only-or-server-only subcommands. The catalog's refusal to
  chase split-brain is right.
- **`segment/` is correctly deprioritised.** 5,280 LOC / 32 test files / 7,349
  test LOC / no format correctness defect ever, and the catalog spends no budget
  there. Correct even though it is the most invariant-dense package.
- **The reuse steer is correct on the evidence.** 41% of the tracker labelled
  `testing`, 23,327 lines of test code, and the checker library genuinely has no
  `testing` import. The topology's five empirical checks (no-`testing`
  dependency, unknown-env-var rejection, static simulator build, corpus fixture
  size, metric inventory) are real verification, not assertion.
- **The `--public-url` footgun, the unknown-`JETSTREAM_*`-env-var exit-1, and
  the "do not set `restart:`" warnings are each worth more than a property.**
  These would have cost days.
- **The anti-vacuity discipline is unusually good.** Nearly every `Always` has a
  mandatory `Sometimes` partner with a stated reason. W5 is a gap in that
  discipline, not an absence of it.
- **The `CheckInvariants` vs `CheckStructuralInvariants` trap is correctly
  identified and correctly generalised** to "anywhere a restart is possible."
  Getting this wrong would have poisoned every run.
- **The `#318` and `#57` non-defect determinations reach the right action.** W3
  disputes the warrant for #57, not the action.
- **`compaction-watermark-is-honest` is strengthened by evidence the catalog
  does not cite.** m025 (`compaction_overdrop_above_watermark`) was retired
  2026-06-29 and #183 concluded "no single-edit replacement exists: the recorder
  is a regression assertion without a gated mutant." So the over-drop direction
  is a *measured, unrecovered* coverage loss — a stronger argument for this
  property than the one the catalog makes.
- **The `api/` generated-code quiet zone** (4,648 LOC, zero tests, bitten twice
  via #141/#117) has no property, but I judge this correctly out of scope for
  Antithesis: generated-code drift is a `just lexgen` / CI concern, not a
  state-space concern.

---

## Uncertainties

- **Whether Antithesis's node termination actually discards non-durable
  filesystem state**, and if so with what granularity. This decides whether W5
  is a vacuity finding or a wording finding, and it cannot be settled from the
  repo — only from the platform. `references/faults.md` says "may lose";
  `deployment-topology.md` says "documented as non-deterministic." Needs a
  platform answer or an empirical probe in the first run.
- **Whether `time_us` monotonicity in seq is a client-facing contract.** W6
  establishes that the wire column is `DisplayTimeUS` and that an import can
  legitimately break its monotonicity, but not what the product promises. I did
  not read `docs/README.md` §3.2 in full. If it is silent, this is both a
  maintainer question and a docs defect; if it states a contract, one of the
  import path or the contract is wrong.
- **Whether the timestamp-import CSV can be staged without a shared volume.** W4
  proposes baking a CSV into the image; I did not verify that the import
  pipeline accepts a small hand-written CSV without additional preconditions
  (`internal/timestamp/parse.go` and the `testdata/` fixtures would settle it).
  If it needs a large realistic file, the property gets more expensive.
- **Whether `repoexport.Verify` works against the simulator's PDS.** W9's
  mechanism is verified in code (`loadAuthoritativeRoot` → DID doc → PDS), and
  the topology's simulator serves PLC+PDS+relay from one mux, so it should. But I
  did not confirm the simulator implements the specific sync endpoint
  `atmossync` requests, nor that `maxAuthoritativeCommitBlocks = 8` is
  satisfiable at the recommended `INITIAL_RECORDS ≥ 3000`. Both are cheap to
  check and both could reduce W9's value.
- **How much of the drop-exactness contract (W8) is already killed at the
  end-to-end tier.** Five mutants exist, but per W2(a) a `KILLED` disposition
  does not say which tier killed it. Reading `testing/mutation/baseline.json`'s
  per-mutant `result`/`note` for m038–m042 would tell you whether the
  Antithesis property is new coverage or a fault-timing extension of existing
  coverage. I did not read it.
- **Whether the workload can genuinely observe a spliced segment** (W7 option 1).
  I assert that a mixed-generation file has fewer rows than its header claims,
  based on the catalog's own statement that compaction "preserves block topology
  and does not repack" and drops rows. The catalog's own open question — "Does
  compaction preserve block *byte offsets* or only block topology?" — is
  unresolved and determines whether the block-decode witness works. My
  suggestion inherits that uncertainty.
- **Whether the cross-consumer isolation property (W10) has a defensible
  bound.** The same problem the catalog already names for
  `cold-read-bounded-work-per-batch`: under CPU throttling you cannot
  distinguish "throttled by the platform" from "degraded by a neighbour." The
  honest form is probably a *relative* bound (honest-client rate with a
  pathological neighbour present vs. absent, measured in adjacent quiet windows)
  rather than an absolute one. I did not work this out.
