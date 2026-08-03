# did-markers-bypass-collection-filter

## What led here

This is the most explicitly-claimed correctness guarantee on the whole serve
path, stated four times in four places, and it is a *deletion-compliance*
guarantee rather than a convenience:

- `docs/README.md:549` — "`#account` and `#identity` are delivered
  **unconditionally** — regardless of `wantedCollections`, on **both**
  `/subscribe` (v1) and `/subscribe-v2`, and by the Go client (still gated by
  `wantedDids`). `#sync` is also unconditional with respect to
  `wantedCollections`, but it is only emitted on **`/subscribe-v2`**… The reason
  is correctness, not just intuitiveness: a DID-level marker … is what a folding
  consumer uses to purge a dead account's records, so it must reach every
  subscriber — including a collection-scoped one."
- `docs/README.md:547` — the v1 half: "regardless of `wantedCollections`, all
  subscribers receive `#account` and `#identity` events … This is intentional
  backwards compatibility and **must not change**."
- `internal/subscribe/filter.go:286-297` + `:314` — the implementation:
  `if !isCommitKind(evt.Kind) { return true }`, reached *after* the
  `wantedDIDs` check.
- `internal/client/filter.go:84-90` — the client-side mirror.
- `docs/README.md` §3.3 / `segment/sentinel.go:3-40` — the **archive** half:
  markers carry an empty `Collection`, so the seal/rewrite indexer tags their
  blocks with reserved sentinel collections `$account` / `$identity` / `$sync`,
  and `internal/manifest/plan.go:339-368` (`collectionIDsForSegment`)
  unconditionally unions a segment's sentinel ids into **every**
  collection-filtered query (`:352`).

Two independent mechanisms (a live-tail filter bypass and an archive index
sentinel) implement one guarantee. Both must hold, and the repo's own
`internal/oracle/foldconvergence.go:36-47` documents the exact failure this
guards: "A collection-filtered backfill that downloads an in-scope create C but
never receives C's DID-level killer D … folds to C-PRESENT while ground truth has
C PURGED."

## The exact invariant

Four clauses, three of them differential and workload-only.

Run a reference unfiltered `/subscribe-v2` subscriber `R`, plus test subscribers:

- `Tv2` on `/subscribe-v2?wantedCollections=<narrow NSID>&wantedDids=<subset>`
- `Tv1` on `/subscribe?wantedCollections=<narrow NSID>&wantedDids=<subset>`
- `B` a collection-filtered *backfill* client
  (`jetstream.Subscribe(..., WithCollections(narrow), WithBackfillOnly(), WithAfterSeq(0), WithBeforeSeq(pinned))`)

Then:

1. **Live v2 bypass — Always.** Every `#account` / `#identity` / `#sync` event
   `R` observed whose DID is in `Tv2`'s `wantedDids` and whose seq is in `Tv2`'s
   connected window appears in `Tv2`'s stream.
2. **Live v1 bypass + `#sync` asymmetry — Always.** Same for `#account` /
   `#identity` on `Tv1`; **and no frame with `kind == "sync"` ever arrives on
   `/subscribe`**. (`internal/subscribe/encoder.go:30-33` returns `errSkipEvent`
   for `KindSync`; `handler.go:512-515` counts and skips it.)
3. **DID gating still applies — Always.** No event with a DID outside
   `wantedDids` appears in `Tv1` or `Tv2` at all, marker or not
   (`filter.go:303-307` runs before the kind bypass).
4. **Archive sentinel path — Always.** Every `#account` / `#identity` / `#sync`
   event `R` observed at a seq inside `B`'s pinned sealed window, for a DID in
   `B`'s filter, appears in `B`'s emitted stream — even though `B`'s collection
   filter names a single unrelated NSID.

Anti-vacuity, all mandatory (this property is trivially satisfiable on a run that
produces no markers):

- `Sometimes("collection-filtered v2 subscriber received an account-delete marker (active=false)")`
- `Sometimes("collection-filtered v1 subscriber received an identity marker")`
- `Sometimes("collection-filtered backfill delivered a DID-level marker from a sentinel-tagged block")`
- `Sometimes("a #sync event was produced and delivered on v2")`

## Where it can break, in code

- `internal/subscribe/filter.go:299-333` — the ordering of the three checks in
  `Wants` *is* the contract. Moving the `wantedCollections == nil` early return
  or the `isCommitKind` bypass above the `wantedDIDs` check breaks clause 3;
  moving the bypass below the collection map lookup breaks clauses 1-2. There is
  exactly one mutation-campaign mutant in `internal/subscribe` today
  (`cursor.go`) and none in `filter.go`. **Per Q3, read that as an attention
  signal, not a measurement** — "nobody has probed here," not "a defect here
  would survive the existing suite." The mutant catalogue is curated by the same
  author whose issue density the analysis discounts, the driver stops at the
  first killing tier, and one recorded campaign result was proved vacuous. The
  *actual* strength evidence for this clause is the existing tests named below,
  which is why evaluation demoted the property to P2.
- `internal/subscribe/handler.go:489-498` — the per-event loop reloads
  `filterPtr.Load()` **inside** the batch loop, so a mid-batch `options_update`
  can narrow the filter between two events of the same batch. A client that
  *widens* its filter gets no retroactive delivery (documented: "there is no
  pre-hello buffering", `doc.go:110-112`) — so a marker that arrived while the
  filter was narrow is gone. Relevant if the workload exercises
  `options_update`.
- `internal/subscribe/handler.go:491-494` — the resync gate:
  `if e.Event.Kind.IsResyncReplacement() && !deps.V2 { continue }`. Combined with
  clause 2, a **v1** subscriber gets neither the `#sync` marker nor the
  `KindCreateResync` replacement rows. That is deliberate v1 parity, but it means
  a v1 consumer cannot fold a resync at all — worth recording as an accepted
  limitation, not asserting against.
- `internal/manifest/plan.go:352` — the single `if
  segment.IsDIDMarkerSentinelCollection(collection) { out[...] = struct{}{} }`
  line is the whole archive-side mechanism. Note it is inside the
  `if !collectionMatchAll` branch (`:278-283`): an unfiltered plan never needs
  it. Also note `blockHasAnyCollection` (`:370-380`) **fails open** when
  `blockIdx >= len(seg.BlockCollections)` — a segment sealed by an older writer
  with no block-collection index selects every block, which preserves the
  one-sided contract but hides a sentinel-indexing regression. So clause 4 can
  pass for the wrong reason on legacy segments.
- `internal/manifest/plan.go:273` + `:293` — the **DID bloom still narrows**
  marker-bearing blocks. `docs/README.md:361`: "the per-block DID bloom still
  narrows by DID." So clause 4 depends on the bloom being correct for the marker's
  DID. A bloom that was built from the block's *record* DIDs but not its *marker*
  DIDs would drop markers under a DID filter while passing without one — which is
  why clause 4 should run in **both** a DID-filtered and a DID-unfiltered
  variant.
- `segment/sentinel.go:36-40` — the sentinel strings are on-disk format. The
  comment: "once a segment is sealed with a sentinel, the value is load-bearing
  and must not be renamed without re-sealing every affected segment." A rename
  would break clause 4 only for *old* segments — i.e. a mixed-generation archive.

## What goes wrong if violated

A collection-scoped consumer (the overwhelmingly common case — "give me all
likes") never learns that an account was deleted and serves that account's records
forever. This is a GDPR/deletion-compliance failure with legal weight, not a
staleness bug, and it is invisible to the consumer: the missing event is an
*absence*, and the whole design of jetstream (§2 invariant 4, "positive deletion
markers rather than silent absences") exists to avoid exactly this.

## Timing windows and subtle interactions

- Markers are **rare** relative to commits. Without deliberate generation, the
  `Sometimes` clauses never fire and the `Always` clauses are vacuous.
  **Q6 resolves this, and it was the property's single biggest blocker.** The
  simulator and the oracle workload are **merged into one container**, so
  `world.Generate{AccountDelete,Sync,AdversarialOp,…}ForTest` become **direct Go
  calls** on an in-process `*world.World` — no new `cmd/simulator` flag, no
  HTTP poke at the PLC/PDS surface, and **no `/_oracle/generate` control plane**
  (that design is deleted, along with the ~150 LOC and three protocol designs it
  needed). Marker generation is now a function call in the same process that
  holds ground truth.
  Two carried consequences: `#identity` was already reachable on stock traffic
  (`DefaultTrafficMix` Identity:3) while `#account` and `#sync` were not — that
  asymmetry disappears; and the merged container **must never be killed**,
  because it holds the world.
- The archive half (clause 4) only exists once markers have been **sealed** into
  segments. A short run that never seals is clause-4-vacuous. Force sealing with
  a small segment-size target.
- Compaction interacts: rewrite must re-tag sentinels
  (`segment/sentinel.go:16-21` names "the seal **and rewrite** index paths"). A
  compaction that re-indexes a block and forgets the sentinel silently breaks
  clause 4 for that generation only — so run compaction *between* the reference
  observation and the backfill client.
- The block cache is keyed by segment header checksum
  (`internal/subscribe/replay.go:308`) and invalidated per segment on compaction
  (`:405-410`), so the live/cold path sees post-rewrite bytes; the plan path reads
  the manifest. A skew between those two views is where a marker could be visible
  to one clause and not the other.

## Where it runs (topology)

Per Q6 this property belongs in the **merged sim + oracle workload** container,
not the thin client driver, because its `Sometimes` clauses require *generating*
markers — a privileged, world-mutating capability. That container is the one
that "must not be killed."

Consequence worth stating: it shares a fault domain with the upstream link, so
its own client reads are disrupted by upstream faults. Run the differential
comparison in **quiet windows** (`ANTITHESIS_STOP_FAULTS`), which is the general
rule Q6 lays down for ground-truth-adjacent assertions. Clauses 1–3 are pure
wire checks and could in principle run in the thin driver, but they need the
markers the privileged container generates, so splitting them buys nothing.

## Instrumentation notes

**SUT-side assertions are available day-1 (Q2)**, behind a paradedb-style
`internal/dst` build-tag wrapper (`dst_enabled.go` / `dst_stub.go`, SDK imported
only in the enabled arm), so the `plan.go` and `handler.go` anchors below are no
longer a deferred ask.

Clauses 1-3 are pure workload. Clause 4's anti-vacuity genuinely needs SUT-side
help, because "the plan selected a block *because* of a sentinel" is not
observable from the wire:

- `Sometimes("plan admitted a block via a DID-marker sentinel collection id")` at
  `internal/manifest/plan.go:352-354`.
- `Reachable("collection-filtered plan selected zero blocks in a segment that holds a marker")` —
  the negative case, as a canary.
- `Sometimes("v1 subscriber skipped a #sync event")` at
  `internal/subscribe/handler.go:513` (there is already a metric,
  `events_skipped_total{reason="sync"}`, `internal/subscribe/metrics.go:77-87`, so
  a metrics-scraping workload can do this without code changes).
- `internal/oracle/foldconvergence.go`'s `CheckFoldConvergence` is a ready-made
  checker for the fold consequence of this property. **Q6 makes lifting it
  trivial**: with the simulator and the oracle in one process,
  `GroundTruthFromWorld(w)` and `Compare` operate on full payloads by Go
  pointer — no digest-then-drill-down protocol, no ~20 MB JSON per fetch, and
  no pagination against the firehose ring (whose 10,000-entry default cap was a
  live trap). The "if the simulator can be made to expose network truth"
  condition on this bullet is **discharged**.

## Open Questions

- ~~How does a containerized workload **cause** account deletes, identity
  changes, and `#sync` divergences?~~ **Answered by Q6.** Direct Go calls to
  `world.Generate…ForTest` inside the merged sim + oracle container. No
  `cmd/simulator` flag addition, no PDS/PLC HTTP poking, and no
  `/_oracle/generate` — the control plane is deleted. All four `Sometimes`
  clauses are reachable.
- ~~Does the per-block DID bloom include marker DIDs?~~ **Answered — verified in
  code, they do.** `segment/seal.go:377-393` adds `ev.DID` to `blockDIDs` (and
  the segment-level unique-DID set) for **every** event regardless of kind; the
  only exclusion is an *empty* DID, and the comment names the reason ("DIDs may
  be empty for some kinds (Identity, Account, Sync events sometimes carry no DID
  per atproto spec) … an empty bloom hit is meaningless"). So marker rows that
  carry a DID are in the bloom, and `internal/manifest/plan_test.go:137-145`
  (`TestPlanBackfill_CollectionAndDIDFilterNarrowsMarkerBlocks`) pins exactly the
  behaviour the sentinel comment claims: a collection+DID-filtered plan pulls
  only marker blocks whose bloom may contain the requested DID. **Clause 4's
  DID-filtered variant is therefore the stronger test and should be the primary
  one** — but note the residual: a marker with an **empty** DID is invisible to
  any DID-filtered query by construction, so keep one DID-unfiltered variant to
  cover that class rather than as the fallback it was previously framed as.
- **New (from Q18).** `archive-root-matches-authoritative-commit` was dropped and
  with it the last SUT-side simulator additions, so the simulator needs **no new
  XRPC endpoints at all** for this campaign. Nothing in this property depends on
  those endpoints; recorded so the "new simulator flag" ask is not revived from a
  stale reading elsewhere.
- Is `Kind.IsResyncReplacement()` skipping on v1 (`handler.go:491-494`)
  observable to a v1 client as anything at all? If not, a v1 consumer's fold
  silently diverges after any resync. Is that an accepted limitation or an
  unfiled gap? It is documented in `docs/README.md` §5.2 as a presentation-policy
  divergence, but not as a fold-correctness consequence. **Not covered by any
  Q1–Q21 resolution** — the interview did not reach it.
  `(needs human input)`

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q6, Q3, Q18, Q2)

- Examined: `open-questions.md` Q6 (topology / control plane), Q3 (mutant
  density as evidence), Q18 (dropped property), Q2 (SDK); verified in code
  `segment/seal.go:377-393` (bloom construction),
  `internal/manifest/plan_test.go:137-145`,
  `internal/oracle/foldconvergence_gate_test.go:107`
  (`TestFoldConvergence_CollectionFilteredDIDTombstoneGap`, which drives clause 4
  end-to-end with the real collection-filtered thick client over real sealed
  segments).
- Found (Q6): sim + oracle workload merge into one container; the `/_oracle`
  control plane — including `/_oracle/generate`, which this property's four
  `Sometimes` clauses were gated on — is **deleted** in favour of direct
  `world.Generate…ForTest` calls. This property moves to the privileged
  container, which must never be killed, and its differential comparisons belong
  in `ANTITHESIS_STOP_FAULTS` quiet windows.
- Found (Q3): mutant counts are accepted as attention signals only. The
  "no mutants in `filter.go`" line is re-labelled accordingly; the real strength
  evidence is the existing gate tests, which is why evaluation lowered this to
  P2.
- Found (verified independently, closing an open question): the per-block DID
  bloom includes marker DIDs whenever the DID is non-empty.
- Not found: any resolution touching the v1 resync-fold divergence; it stays
  open and is now explicitly tagged.
- Conclusion: the property's prerequisite blocker is gone, the marker-generation
  mechanism is rewritten from "needs a new simulator flag or HTTP poking" to
  "direct Go call in the merged container", clause 4's DID-filtered variant is
  promoted to primary with an empty-DID caveat, and two of three open questions
  are retired.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
