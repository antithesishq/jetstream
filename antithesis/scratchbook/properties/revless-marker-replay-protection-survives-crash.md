---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
---

# revless-marker-replay-protection-survives-crash

Rev-less DID markers (`#account`, `#identity`) keep their replay protection
across a crash boundary.

> **STATUS AFTER THE 2026-08-02 INTERVIEW (Q11): this file's headline claim is
> reversed, and the property splits into three — none expected to fail.**
>
> 1. **Duplicates are spec-licensed**, not a contract violation. `docs/README.md:64-66`
>    addresses **disk**, not just delivery. So an expected-to-fail `Always` on
>    uniqueness would assert something the spec disclaims. This puts the property in
>    the **opposite** bucket from Q9 and Q10.
> 2. **The erasure mechanism this file claims — crash + relay regression — is
>    structurally foreclosed at this commit.** It requires *chain fresh + ratchet
>    stale*, and that state is unreachable. See "Reversal 2" below, verified in code.
> 3. **The #231/#234 residual notes are stale** relative to the code they were written
>    against.
>
> The original analysis is retained in full below because two of its four legs are
> still correct and load-bearing (the fsync→commit window *is* open; duplicates *are*
> produced by it). Superseding annotations are inline. The agreed three-property shape
> and a **serious implementability contradiction the interview did not catch** are at
> the end.

## Why this property exists

`sut-analysis.md` names eight failure-prone areas. Area #3 — the
`#account`/`#identity` rev asymmetry — was the only one with **no property at
all** in the 25-entry catalog. It has four validated defects (#231, #254, #234,
#262), a documented accepted residual recorded twice and filed zero times, and
two simulator fault seams that `deployment-topology.md` retains specifically for
this family (`SetSubscribeReposReplaySchedule`, `SetSubscribeReposInjectSchedule`,
justified verbatim as *"Directly load-bearing for the #231/#254/#234
replay-protection family"*) — a preserved fault seam for a property family that
did not exist.

## The structural asymmetry

`#commit` and `#sync` carry a per-event **rev**. Three independent mechanisms
key off it:

- atmos's verifier replay-drops duplicate `#commit`/`#sync` deliveries
  (rev-replay protection in `VerifyCommit`/`VerifySync`).
- The merge filter rev-filters them: `isBackfillRevFilteredKind`
  (`internal/ingest/orchestrator/merge_filter.go:26-28`) admits **only** commit
  kinds and `KindSync`; `shouldKeep` compares `ev.Rev > st.Backfill.Rev`.
- Chain promotion is rev-keyed (`PebbleStateStore.PromoteChain`,
  `internal/ingest/syncstate/store.go:346-355`).

`#account` and `#identity` carry **no rev**. Each therefore got a bespoke
per-DID **seq ratchet** instead:

| | `#account` | `#identity` |
|---|---|---|
| Guard | `dropReplayedAccountEvent` (`internal/ingest/live/consumer.go:254`) | `dropReplayedIdentityEvent` (`:306`) |
| Staged in | `promotedAccount` (`syncstate/store.go:78`) via `RecordAccountSeq` (`:332`) | `promotedIdent` (`:72`) via `RecordIdentitySeq` (`:320`) |
| Pebble key | `sync/acct/<did>` (`acctPrefix`, `:20`) | `sync/ident/<did>` (`identPrefix`, `:19`) |
| Read via | `LoadAppliedAccountSeq` (`:287`) | `LoadAppliedIdentitySeq` (`:259`) |
| Metric | `jetstream_livestream_replayed_account_events_dropped_total` | `jetstream_livestream_replayed_identity_events_dropped_total` |
| Fired at | `consumer.go:681` | `consumer.go:688` |

Both are staged from the writer's `OnAppend` hook (`consumer.go:113` / `:115`,
inside the closure built in `live.Open`) and flushed by `StageFlush`
(`syncstate/store.go:378-410`) in the consumer's durable batch
(`onDurableBatch`, `consumer.go:~360-393`).

## The residual window — and it is genuinely open

`syncstate/store.go:313-319` claims:

> Callers must invoke it from the writer's OnAppend hook — after the row is
> buffered, before its block can flush. That ordering guarantees the ratchet is
> staged before ANY cursor batch that could cover the row commits (a full-block
> flush inside Append stages the durable batch synchronously), **so a durable
> identity row always has a durable ratchet**, and the flush batch commits after
> the segment fsync, so a durable ratchet value always has its row durable too.

The bolded clause is **false at this commit**. The provable statement is the
weaker one: *a durable relay cursor covering the row always has a durable
ratchet.*

Discriminating evidence, in order:

1. `internal/ingest/writer.go:611-624` (`flushBlockLocked`): `w.active.Flush()`
   (the block fsync) returns, **then** `commitDurableBatchLocked` runs.
2. `internal/ingest/writer.go:873-915` (`commitDurableBatchLocked`): stages
   `seq/next`, calls `w.cfg.OnDurableBatch` (which is the consumer's
   `onDurableBatch` → `b.Set(CursorKey, …)` + `SyncStateStore.StageFlush(b)`),
   then `w.cfg.Store.Commit(b, store.SyncWrites)`.
3. Therefore a crash after step 1 and before the `Commit` in step 3 leaves the
   `#account`/`#identity` **row durable in the segment** while
   `sync/acct/<did>` / `sync/ident/<did>` hold their **pre-window** values.
4. Nothing repairs it. `ingest.Open`'s reconcile (`writer.go:~196-230`) computes
   `maxSeq` from `ScanMaxSeq` / sealed headers and repairs **only** `seq/next`
   (`reconciled = max(pebbleSeq, maxSeq+1)`, then `saveNextSeq`). It never reads
   row payloads and never touches the `sync/*` keyspaces. `grep` for
   `RecordAccountSeq|RecordIdentitySeq` across all non-test Go finds **exactly
   one call site each** — the `OnAppend` closure. There is no reconcile, no
   backfill from segment content, no repair path.
5. `relay/cursor` is in the same batch, so it rolls back too — the relay
   redelivers the event, `LoadAppliedIdentitySeq` returns the stale value (often
   0 for a DID's first marker), the guard's `applied == 0 || seq > applied` arm
   returns `false`, and the row is appended **again at a fresh jetstream seq**.

That is #234's observed shape (upstream cursor 244 archived twice, at jetstream
seqs 1735 and 1762) reproduced across a **restart** instead of across a
reconnect. #234's own DoD records it:

> Residual documented (same as #231): crash window where segment rows flushed
> but ratchet not, followed by relay regression across restart → duplicate
> possible; restart tier is at-least-once so this is accepted, root fix is atmos
> ordered durability.

and #231's Notes record the same class:

> Residual (narrow): a crash that flushes verifier chain state but not the
> promoted hosting seq, followed by a relay regression, can still reproduce the
> reorder across restart. Root fix is ordered/coupled durability in atmos — out
> of scope.

Accepted twice. Filed zero times. No test exercises it: the repo's power-loss
tier crashes only at named `internal/crashpoint` seams on a modelled
`vfs.MemFS`, and no crashpoint sits between the block fsync and the durable
batch commit.

### Why bloat escalates to erasure for `#account`

> **SUPERSEDED (Q11, 2026-08-02) — this whole subsection describes a state that cannot
> occur at this commit.** Retained because the *mechanism* it describes (a stale
> account-delete archiving above a recreate → `ShouldDrop` erases the recreate) is
> real and is exactly what the surviving erasure routes produce; what is wrong is the
> claim that **crash + relay regression** is a way to reach it. See "Reversal 2:
> erasure by crash + regression is structurally foreclosed" immediately below.

For `#identity` the consequence is bounded bloat: identity rows never fold and
are never tombstone sources (#234 says so explicitly). ~~It still breaks the
zero-bloat exact-multiset contract #205 established.~~

**CORRECTED (Q11): there is no zero-bloat contract to break.** `docs/README.md:64-66`
is explicit that duplicates on **disk** are permitted: *"it's okay to have the same
event written to disk multiple times because we don't enforce exactly once delivery."*
`specs/invariants.md:15` repeats it and names a durable-archive case as its own example
("a re-merge can re-emit a row. This is a deliberate non-goal, not a bug"). #205's DoD
asks for **bounded** bloat, not zero; "exact multiset" is #234's gloss, not #205's
requirement. And the oracle's restart comparator `CompareEventLogCoverage`
(`internal/oracle/eventlog.go:237-248`) is duplication-blind *by design*, citing that
same contract. So #234's "restart tier is at-least-once so this is accepted" is
**consistent with the spec**, and the "#205 vs #234 contradiction" this file was partly
built on does not exist.

Also verified independently (re-checked here at
`internal/tombstone/tombstone.go:200-225`): **`#identity` cannot participate in erasure
at all.** The observe switch creates DID tombstones only from `KindSync` and
`KindAccount`; there is no `KindIdentity` arm. So the identity half is bounded,
spec-licensed duplication and nothing more.

For `#account` it is **erasure, not bloat**. #231's reproduced sequence: relay
serves seqs 1..5 where 3 = account-delete, 4 = reactivate, 5 = recreate commit;
the relay regresses and re-serves 3..5. The replayed commit (5) is
rev-replay-dropped by the verifier, but the replayed account-delete (3) archives
at a jetstream seq **above** the recreate. `tombstone.observeLocked` folds the
`active=false, status=deleted` payload into a DID tombstone at that high seq and
`ShouldDrop` erases **every** materialization row for the DID below it — the
recreated record is permanently destroyed. #262's diary walks the identical
mechanism from a different entry point (stale account frames at seqs 14/15
erasing a re-backfilled create at seq 11 via
`internal/tombstone/tombstone.go:217`).

### The crash alone is not sufficient for erasure — say which clause needs what

A crash-only prefix redelivery from the rolled-back cursor re-delivers 3,4,5 **in
order**, so the new tombstone lands below the new recreate and the net fold is
correct. What it *does* produce unconditionally is duplicate durable
`#account`/`#identity` rows and erasure of the pre-crash history rows below the
new tombstone.

~~Erasure of a *live* record needs the crash **plus** a relay seq regression that
re-serves the older `#account` frame without the frames above it in the same
position … So: **Uniqueness clause** — provable from crash-kill alone.
**Ordering/erasure clause** — needs crash-kill **and** a relay seq regression.~~

## Reversal 2 (Q11, 2026-08-02): erasure by crash + regression is structurally foreclosed

Erasure requires **chain fresh + ratchet stale**. That state is unreachable at this
commit. Both legs re-verified directly in code:

1. **The ratchet is always staged strictly before the chain rev.**
   `RecordAccountSeq`/`RecordIdentitySeq` are called from the `OnAppend` closure
   (`internal/ingest/live/consumer.go:104-119`, verified — a `switch ev.Kind` on
   `KindAccount`/`KindIdentity` inside the closure), which runs at append time inside
   `w.mu`, **before the row's block can flush**. Chain promotion (`promoteSyncState`)
   stages *after* its group is appended. Since account frames precede the recreate in
   relay-seq order, the ratchet is staged first, always.
2. **One batch, four maps.** `StageFlush`
   (`internal/ingest/syncstate/store.go:378-410`, verified) writes **all four** promoted
   maps — chain, hosting, ident, account — into **one** `*pebble.Batch`, committed with
   `SyncWrites`. So any batch that makes chain durable also makes the ratchet durable.
   Chain may durably *lag* the ratchet (the safe direction); it can never lead.

A crash therefore rolls chain and ratchet back **together**. On redelivery — plain
prefix *or* `RegressToSeq`, which re-serves the whole window including the recreate —
the recreate re-verifies and re-archives above the replayed delete. The fold converges:
**duplicates, not erasure.**

**Consequence for the tracker:** the #231 and #234 residual notes quoted above are
**stale relative to the code they were written against**. They should not be cited as
live evidence of an erasure hazard. The narrower thing they describe — a crash in the
fsync→commit window producing a duplicate — is real, open, and *spec-licensed*.

### Two erasure routes that do survive

1. **The #262 bootstrap route — crash-only, no regression.** Re-backfill lands the
   recreated record at a low seq; replayed account frames land high and are **not**
   rev-filtered (`merge_filter.go` still admits only commit kinds + `KindSync`, which
   this file's second Investigation Log entry already verifies); the ratchet does not
   help because this is *first delivery*, not replay. Fixed — but by an ordering
   argument across crash recovery, which is exactly the argument class crash-timing
   perturbation probes. Needs the bootstrap→merge lifecycle and generated `#account`
   traffic; **no replay seam at all**.
2. **A no-crash gap+regression route, believed previously unanalysed.** The relay
   *gaps* the delete/reactivate frames (atmos's gap check is forward-only, per #205)
   and delivers the recreate → chain fresh, ratchet still 0. A later `RegressToSeq`
   re-serves the delete; the guard's `applied == 0` arm correctly passes it as first
   delivery; the recreate is verifier-dropped (chain is fresh) → the delete archives
   above the recreate → **erasure, with no crash at all**.
   Q11 flagged reachability as conditional on whether the simulator can *drop* frames
   and asked for `SetSubscribeReposInjectSchedule` to be checked before claiming it is
   drivable. **Checked — it is drivable.**
   `internal/simulator/http/faults.go:41-70` documents `SubscribeReposInjectFault` and
   names the exact shape: *"SwallowNext only: a pure drop — the relay consumed a seq
   the subscriber never receives, i.e. a genuine wire-level gap."* The two faults also
   compose deterministically on one connection — the replay fault's doc comment says
   re-sent frames "do not count toward AfterFrames or the disconnect schedule's
   thresholds", and injected/swallowed frames "bypass the write accounting entirely".
   So: arm a `SubscribeReposInjectFault{SwallowNext: true}` on the delete frame, then a
   `SubscribeReposReplayFault{RegressToSeq: …}` below it. **This route needs zero
   faults from Antithesis** — it is pure simulator wire shaping, like Q10's property.

## Secondary finding: the async writer opens the *opposite* direction

`StageFlush` reads the live `promotedIdent` / `promotedAccount` maps at commit
time; it is **not** snapshotted per flush job, unlike the relay cursor, which
*is* snapshotted at prepare time (`prepareAsyncFlushLocked`,
`internal/ingest/async_flush.go:105`, sampling
`sampleDurableBatchPrepareValueLocked`; the consumer's comment at
`consumer.go:~355` says the sample exists precisely "so async commits cannot
persist a cursor that covers events in a later, not-yet-durable prepared
block").

On the async path `AppendBatch` (`writer.go:373-403`) runs `OnAppend` — and
therefore `RecordAccountSeq`/`RecordIdentitySeq` — for **every** event in the
batch while holding `w.mu`, releases the lock, then submits jobs whose
`commitAsyncFlush` (`async_flush.go:149-182`) fsyncs block N and calls
`StageFlush`. That `StageFlush` writes ratchets for rows in blocks N+1..N+k that
are **not yet fsynced**. A crash there leaves the ratchet **ahead** of the row —
and on redelivery the guard **drops** an event that was never archived. That is
silent loss of an `#account`/`#identity` row, strictly worse than a duplicate:
an account-delete that never lands means the archive never learns the account was
deleted (a deletion-compliance failure), the mirror image of #231.

**This is closed by construction today, narrowly and implicitly.** `live.Config`
has no `AsyncFlushWorkers` field; `AsyncFlushWorkers` is set at exactly one
non-test site, `internal/ingest/orchestrator/bootstrap.go:60`
(`BackfillAsyncFlushWorkers`, default 4 per
`internal/jetstreamd/options.go:25`), on the **backfill** writer. The two live
consumers (`bootstrap.go:81`, `steady.go:70`) are the only holders of a
`SyncStateStore` and always run the **sync** writer, where `appendLocked` runs
`OnAppend` and `flushAndRotateLocked` back to back under a single `w.mu` hold, so
no append can interleave between the fsync and the `StageFlush`.

Consequence: adding an async knob to `live.Config` — a one-line config change
with no visible relationship to syncstate — silently converts the accepted
duplicate-row residual into silent marker loss. This belongs in the property's
Open Questions and is worth a `Sometimes`/`Unreachable` guard if the SDK lands
SUT-side.

## Interaction with the existing catalog

- `durable-metadata-never-ahead-of-segment-data` checks metadata **ahead of**
  data (`pebbleSeq <= maxSeq+1`). This property checks metadata **behind** data
  in the same window. Genuinely distinct: behind-ness is benign under
  at-least-once for rev-carrying kinds (the relay redelivers, the verifier
  rev-drops) and corrupting for rev-less ones (nothing drops the redelivery).
- `subscriber-seq-content-stable-across-restart` shares the crash-kill
  requirement and the rolled-back-`relay/cursor` mechanism but is about
  per-subscriber seq→content binding, not durable-archive multiplicity.
- `resync-tombstone-never-outlives-its-replacement-set` covers the `KindSync`
  (rev-carrying) tombstone; this covers the `#account` (rev-less) tombstone.
- `did-markers-bypass-collection-filter` covers marker **delivery**; this covers
  marker **multiplicity and ordering in the durable archive**.

## Reachability and config dependencies

- **Crash-kill is mandatory for the duplicate/durability clauses, and it is
  workload-DIY (Q1), not a platform fault.** Graceful shutdown runs `Close` →
  `commitTerminalDurableBatchLocked` and `syncstate.Flush()`, so the window never
  opens. The DIY form helps: the window is one `Store.Commit` wide and can be **aimed**
  — arm the `anytime_` kill on an observed block-flush tick (see
  `durable-metadata-never-ahead-of-segment-data`'s Fault requirements, which shares the
  same window and the same trigger).
  **But note the scope change (Q11):** the two *erasure* routes that survive need
  either no crash at all (the gap+regression route) or a crash on the
  bootstrap→merge path rather than in this window (the #262 route). So crash-kill is
  no longer the property's single gating fault; it gates one of three clauses.
- **`#identity` is reachable with stock simulator traffic.**
  `world.DefaultTrafficMix()` (`internal/simulator/world/config.go:54`) is
  `{Create: 75, Update: 15, Delete: 10, Identity: 3}` — ~3% of events are
  `#identity`. #234 was found this way ("#identity frames in the default traffic
  mix").
- **`#account` is NOT in the traffic mix.** Account frames come only from
  `World.GenerateAccountDeleteForTest` and `World.GenerateAccountStatusForTest`
  (`internal/simulator/world/account_view.go:212,229`) — exported, non-test, but
  not driven by the pump. ~~The account clause therefore needs `POST
  /_oracle/generate` from `deployment-topology.md` §The `/_oracle` control plane.~~
  **SUPERSEDED (Q6, 2026-08-02): the `/_oracle` control plane is deleted and this is
  now a direct Go call.** The simulator and the oracle workload are merged into one
  process/container, so `World.Generate{AccountDelete,AccountStatus}ForTest` are called
  on an in-process pointer. Q6 names "the four property clusters that were gated on
  `/_oracle/generate`" as the main thing the merge unblocks, and this is one of them.
  The account clause is no longer scoped-down or blocked; it is free.
- **Relay seq regression** ~~needs `POST /_oracle/faults` →~~ **is a direct
  `FaultPlan` mutation (Q6)**: `SetSubscribeReposReplaySchedule` with `RegressToSeq`
  (regress mode replays every retained frame in `(RegressToSeq, tip]`,
  `internal/simulator/http/relay_subscribe.go:251-254`). Same for the frame-drop seam
  the no-crash erasure route needs, `SetSubscribeReposInjectSchedule`
  (`faults.go:503-508`).
- **All three clauses live in the privileged (merged sim + oracle workload) container**
  — they need ground truth and they arm the simulator's faults. Q6 consequence 3
  applies with full force: **that container must never be killed.** Every crash this
  property wants is a crash of *jetstream*.
- **Anti-vacuity is free**: both drop counters already exist with the exact names
  above (`internal/ingest/live/metrics.go:108-124`, namespace `jetstream`,
  subsystem `livestream`).
- Small `MaxEventsPerBlock` widens the crash window's *frequency* (a block flush
  per N events); the window's *width* is a single `Store.Commit` and is widened
  by CPU throttle / node hang.

## How the check reads the archive

> **WRONG AS WRITTEN — verified 2026-08-02, and this contradicts Q11's own agreed
> shape.** See "The implementability contradiction" below. The paragraph is kept intact
> so the error and its correction are both visible.

~~`UpstreamRelayCursor` is a `segment.Event` column, not obviously a wire field.
The dependable route is over durable bytes: `listSegments` → `getSegment` (or
`getBlock`) and decode with the public `segment` reader, which is what
`internal/oracle`'s event-log tier already does (it normalizes by upstream relay
cursor precisely to be restart-tolerant). Keying on `(DID, kind,
UpstreamRelayCursor)` gives the uniqueness clause directly; walking rows in
jetstream-seq order gives the ordering clause.~~

Rows with `UpstreamRelayCursor == 0` must be excluded from the ordering clause:
backfill rows and `KindCreateResync` replacement rows are not relay-sourced, and
#262 establishes that a re-backfilled create legitimately lands at a low
jetstream seq below replayed live rows. *(This caveat survives — it just applies to an
in-process observation point rather than an archive read.)*

### The implementability contradiction (found while verifying Q11)

**`UpstreamRelayCursor` is not persisted in segments.** It is an in-memory-only field:

- `segment/event.go:70-74` says so in its own doc comment — *"It is carried in memory
  for internal consumers (sync-state hosting promotion, the simulator oracle); it is
  **not on any subscriber wire and the current segment block format does not persist
  it**."*
- Confirmed against the encoder: `segment/block.go:150-165`'s `eventColumns` exposes
  exactly `Seq`, `WitnessedAt`, `IndexedAt`, `Kind`, and the
  Collection/DID/Rkey/Rev/Payload lengths and bytes. There is no cursor column.
- The oracle's event-log tier does **not** read it from disk either. `eventLogRecorder`
  accumulates `segment.Event` values **in-process** via an observe hook and then
  normalizes them (`internal/oracle/eventlog.go:70-145`). It never round-trips through
  a block decode, which is why it can key on the cursor and an archive reader cannot.

**Two things break, one of them in Q11's resolution itself:**

1. **Q11's agreed clause 3** — *"`Always` uniqueness per `(DID, kind,
   UpstreamRelayCursor)` scoped to no-crash epochs"* — cannot be evaluated by any
   observer reading the archive. It **is** evaluable **in-process**, and that is the
   fix: with Q2's `internal/dst` wrapper, keep a `GhostState` map keyed on
   `(DID, kind, UpstreamRelayCursor)` in the `OnAppend` closure
   (`consumer.go:104-119`), which is precisely where the value is live. An in-memory
   map is also *exactly right* for "scoped to no-crash epochs", since a crash clears it
   and the epoch boundary is the clear. Under the stub build it allocates nothing.
2. **Q11's recommended jetstream-only fix does not work as described.** The resolution
   says: *"rebuild the ratchets from segment content at `Open` … the at-risk rows …
   carry `UpstreamRelayCursor` and DID in their columns."* They do not. Rebuilding the
   ratchets from segment content would require **adding a column to the block format**
   — a change to the on-disk format that `AGENTS.md` singles out as needing
   `docs/README.md` read first, and that invalidates every existing segment. That is a
   materially larger fix than "bounded, local, uses only data already in the archive."
   The rejected alternatives are unaffected (moving the ratchet write before the block
   fsync still inverts the cardinal invariant; deriving from `relay/cursor` still fails
   because the at-risk rows are durable *above* the rolled-back cursor).
   **This is worth taking back to the maintainer** — it changes the cost of the fix,
   not the diagnosis. `(needs human input)`

**Consequences for the other two clauses:**

- Clause 1 (erasure vs ground truth) is unaffected — it compares *record presence*, not
  cursors, and Q6 makes ground truth an in-process Go pointer.
- Clause 2 ("after restart the durable ratchet covers every `#account`/`#identity` row
  at or below durable `relay/cursor`") is **not** evaluable from the archive for the
  same reason. Implementable form, both halves in-process and both reading only pebble
  or live memory:
  (a) an `Always` at `commitDurableBatchLocked`/`StageFlush` that every ratchet staged
  in the batch is `>=` the max upstream cursor of any account/identity row in the
  blocks that batch covers — all values are in memory at that instant; and
  (b) an `Always` at `Open`/`live.Open` that no `sync/acct/*` or `sync/ident/*` value
  **exceeds** the recovered durable `relay/cursor` — both readable from pebble
  (`LoadAppliedAccountSeq`/`LoadAppliedIdentitySeq` plus a `NewIter` over the prefix).
  Half (b) is the more valuable of the two: it is the **silent-loss direction**, the
  one the async-knob hazard below would open, and the one whose failure means an
  account-delete never lands.

## What goes wrong if the property is violated

~~Uniqueness: permanent duplicate rows in an immutable archive that every
downstream consumer folds — an exact-multiset contract violation, and unbounded
if relay reconnects are frequent.~~

**REVISED (Q11):** duplicate rows on disk are **spec-licensed**
(`docs/README.md:64-66`, `specs/invariants.md:15`), so their presence is not a
violation. What *would* be a violation is duplication **inside a no-crash epoch**,
because that is #234's actual guard contract — exactness under reconnect replay. The
unboundedness worry stands as a *bloat* concern (#205 asks for bounded, not zero) and
is best expressed as telemetry on the two existing drop counters rather than as a
failure.

Ordering: a stale account-delete above a recreate makes compaction erase a live
record permanently, with the record present in upstream ground truth. There is no
recovery: sealed segments are immutable and compaction's deletion is physical.
**Still true, and still the property's centre of gravity** — but reachable only via
the two surviving routes (#262 bootstrap, or no-crash gap+regression), not via
crash + relay regression. If Antithesis falsifies clause 1, Q11 says that is a
**new P0, filed immediately** — not a documented residual.

## The agreed shape: three properties, none expected to fail (Q11)

1. **Erasure (`#account`), `Always`, expected to PASS.** No durable account-delete
   tombstone erases a record present in upstream ground truth — equivalently, the
   post-quiesce folded archive matches ground truth on record presence. This is the
   load-bearing spec invariant (invariants 1 and 4, both unconditional). Run it through
   the full bootstrap→merge→steady lifecycle with crash-kill, generated `#account`
   traffic, and both simulator wire seams.
2. **The true durability invariant, `Always`, expected to PASS.** After restart, the
   durable ratchet covers every `#account`/`#identity` row at or below durable
   `relay/cursor`. This asserts the *provable* weaker claim (batch atomicity) and is
   the regression guard for the async-knob hazard documented below and for the
   by-convention `Flush()` ordering. **See the implementability note above** — this
   must be split into an in-batch `Always` and an at-`Open` `Always`; it cannot be
   evaluated from the archive.
3. **Duplicates.** `Always` uniqueness per `(DID, kind, UpstreamRelayCursor)` **scoped
   to no-crash epochs** (#234's actual contract; expected to PASS), evaluated
   **in-process via `GhostState`**, not from the archive. Plus `Sometimes` on the
   existing drop counters for anti-vacuity, and `Sometimes` "a crash landed in the
   fsync→commit window and produced a duplicate" — recording the accepted residual as
   observed telemetry rather than as a failure.

## Two corrections to make in the repo regardless of whether the fix ships (Q11)

1. **Rewrite the false comment at `syncstate/store.go:313-319`** to the true weaker
   claim. This file already establishes the bolded clause is false; Q11 makes fixing it
   a standing recommendation independent of the property.
2. **Record the residual (or its fix) in `specs/gotchas.md`**, its designated home,
   which is currently silent on it.

## Open Questions

- **The ratchet-rebuild fix needs a segment format change, contrary to Q11's
  framing.** Q11 recommends "rebuild the ratchets from segment content at `Open`" on
  the premise that the at-risk rows "carry `UpstreamRelayCursor` and DID in their
  columns." They carry DID; they do not carry the cursor
  (`segment/event.go:70-74`, `segment/block.go:150-165`). Adding it is an on-disk
  format change. Does the maintainer still want the fix at that price, or is the
  cheaper route to persist the ratchet differently (e.g. stage `sync/*` in the same
  batch as the *segment* fsync rather than the metadata commit — which Q11 rejects for
  inverting the cardinal invariant)? `(needs human input)`
- **Is duplication inside a no-crash epoch actually #234's guard contract?** Clause 3
  rests on that reading. #234's DoD language quoted in this file is about the *restart*
  tier being at-least-once, which is the licensed case; the no-crash exactness claim is
  inferred rather than stated. Worth pinning before shipping an `Always` on it.
  `(needs human input)`
- The async-knob hazard (see "Secondary finding" above) is unchanged by every
  resolution and is the reason clause 2 exists. Adding an `AsyncFlushWorkers` field to
  `live.Config` — a one-line config change with no visible relationship to syncstate —
  silently converts the licensed duplicate residual into **silent marker loss**. Q2
  makes the guard implementable today (`dst.Unreachable` at the `StageFlush` call site
  when the writer is async and holds a `SyncStateStore`). `(partial: closed by
  construction today, see the first Investigation Log entry; the guard is cheap
  insurance against a future config change, not a live defect)`


### Investigation Log

#### Is the fsync→pebble-commit window that #231/#234 record as a residual genuinely open at this commit, or does something (e.g. `ingest.Open`'s reconcile) repair it?

- Examined: `internal/ingest/syncstate/store.go` in full; `internal/ingest/live/consumer.go:70-135` (the `OnAppend` closure), `:194-201` (`promoteSyncState`), `:241-330` (both drop guards), `:355-410` (`onDurableBatch`, `saveCursorAndSyncState`); `internal/ingest/writer.go:54-250` (`Open` + reconcile), `:300-330` (`SealActiveAndClose` ordering), `:335-455` (`Append`, `AppendBatch`, `appendLocked`), `:570-625` (`flushAndRotateLocked`, `flushBlockLocked`), `:865-915` (`commitDurableBatchLocked`); `internal/ingest/async_flush.go` in full;
  `internal/ingest/orchestrator/bootstrap.go:52-95`, `merge_filter.go:1-56`;
  `internal/ingest/live/metrics.go:95-130`; `internal/simulator/http/faults.go:26-40,437-520`; `internal/simulator/world/config.go:40-70`, `account_view.go:200-240`; GitHub issues #231, #254, #234, #262 (bodies in full); `specs/oracle/2026-07-06-rebackfill-erased-by-stale-account-tombstone.md`.
- Found: the window is open. `flushBlockLocked` fsyncs the block, then
  `commitDurableBatchLocked` stages `seq/next` + cursor + `StageFlush` and
  commits — two separate durability events with no coupling. `ingest.Open`
  repairs `seq/next` only (`reconciled = max(pebbleSeq, maxSeq+1)`), from segment
  *headers* and `ScanMaxSeq`, never from row content, and never writes any
  `sync/*` key. `RecordAccountSeq`/`RecordIdentitySeq` have exactly one call site
  each (the `OnAppend` closure) — no reconcile path exists. `relay/cursor` shares
  the batch, so redelivery is guaranteed and the guard reads a stale `applied`.
- Found (secondary): the async pipeline opens the *opposite* asymmetry —
  `StageFlush` is not snapshotted per job while the cursor is — but
  `live.Config` exposes no async knob and `AsyncFlushWorkers` is set only on the
  backfill writer (`bootstrap.go:60`), which holds no `SyncStateStore`. Closed by
  construction, implicitly.
- Not found: any crashpoint between the block fsync and the durable batch commit
  (`internal/crashpoint` seams are named lifecycle points); any test asserting
  ratchet durability; any issue filed for either residual.
- Conclusion: the property is a **regression/defect probe on a confirmed open
  window**, not a speculative probe. The `store.go:313-319` comment is factually
  wrong as written and the correct weaker claim should replace it. The uniqueness
  clause follows from crash-kill alone; the erasure clause additionally needs a
  relay seq regression, which is why both simulator fault seams were retained.

#### Does the merge filter's rev-blindness to account/identity still exist after #262's fix?

- Examined: `internal/ingest/orchestrator/merge_filter.go:19-56`; #262 body; the
  diary's Fix section.
- Found: yes — `isBackfillRevFilteredKind` is still `isCommitKind(k) || k ==
  segment.KindSync`. #262 was fixed by **reordering** (deferring inherited
  `not_started` rows to the pending-retry path so `KindSync` +
  `KindCreateResync` replacements land *above* the stale replayed account
  frames), not by making the filter rev-aware. The issue's own alternative fix
  direction ("suppress/clamp account frames whose upstream seq predates the
  repo's backfill snapshot cursor") was explicitly not taken, with the reason
  "account frames carry no rev".
- Conclusion: the defense against #262's shape is now an **ordering** argument
  across a crash-recovery path, which is exactly the class of argument Antithesis
  crash timing perturbs. This strengthens the ordering clause's value and is why
  the property should run through a full bootstrap→merge→steady lifecycle rather
  than steady state only.


#### What the 2026-08-02 maintainer interview settled, and what it got wrong (Q11, Q1, Q2, Q6)

- Examined: `open-questions.md` Q11 in full, plus Q1 (faults), Q2 (SDK + `GhostState`),
  Q6 (sim/workload merge; `/_oracle` deleted). Then re-verified every load-bearing
  claim in the resolution against the repo:
  `internal/ingest/live/consumer.go:100-125` (the `OnAppend` closure and its
  `KindAccount`/`KindIdentity` switch); `internal/ingest/syncstate/store.go:378-410`
  (`StageFlush` writing chain, hosting, ident and account into **one** `*pebble.Batch`);
  `internal/tombstone/tombstone.go:200-225` (DID tombstones from `KindSync` and
  `KindAccount` only — no `KindIdentity` arm); `internal/simulator/http/faults.go:1-70`
  and `:503-508` (the replay and inject fault shapes, and their composition rules);
  `segment/event.go:66-88`; `segment/block.go:150-165`;
  `internal/oracle/eventlog.go:55-145`.
- Found (Reversal 1): duplicates are **spec-licensed** on disk, so the uniqueness
  clause cannot ship as an expected-to-fail `Always`. Corrected the "zero-bloat
  exact-multiset contract" language in place; the "#205 vs #234 contradiction" this
  file partly rested on does not exist.
- Found (Reversal 2, verified in code): erasure via **crash + relay regression** is
  structurally foreclosed. The ratchet is staged in `OnAppend` before the block can
  flush, and `StageFlush` commits all four maps in one `SyncWrites` batch, so chain can
  never be durably fresher than the ratchet. A crash rolls both back together and the
  fold converges to duplicates. Annotated the two subsections that claimed otherwise
  and added the two surviving erasure routes.
- Found (answering the reachability question Q11 left open): the no-crash
  gap+regression route **is** drivable. `faults.go:41-70` documents
  `SubscribeReposInjectFault` with *"SwallowNext only: a pure drop — the relay consumed
  a seq the subscriber never receives, i.e. a genuine wire-level gap"*, and the two
  fault types compose deterministically on one connection (injected and swallowed
  frames bypass the write accounting; re-sent frames do not count toward thresholds).
  So: swallow the delete frame, then `RegressToSeq` below it. This route needs **zero
  Antithesis faults**.
- **Found (contradicts the resolution — the most important item here):**
  `UpstreamRelayCursor` is **not persisted in segments**. `segment/event.go:70-74` says
  so and `segment/block.go:150-165` confirms the column set. This breaks two things:
  (a) Q11's agreed clause 3 cannot be evaluated from the archive — it must be an
  in-process `GhostState` map in the `OnAppend` closure, which is also the right shape
  for "scoped to no-crash epochs"; and (b) **Q11's recommended jetstream-only fix does
  not work as described** — "rebuild the ratchets from segment content at `Open`"
  requires adding a cursor column to the on-disk block format, which is a far larger
  change than the resolution's "bounded, local, uses only data already in the archive."
  Clause 2 needed re-specifying for the same reason, into an in-batch `Always` plus an
  at-`Open` `Always` over pebble. Raised as the first open question.
- Found (Q6): the `/_oracle` control plane is deleted, so `#account` generation is a
  direct `World.Generate*ForTest` call and the fault seams are direct `FaultPlan`
  mutations. The account clause was the one this file had scoped down as blocked on
  `POST /_oracle/generate`; it is now free. Added Q6's rule that the privileged
  container must never be killed.
- Found (Q1): crash-kill is workload-DIY and aimable, but its role shrinks — it now
  gates one of three clauses rather than the whole property, since both surviving
  erasure routes need either no crash or a crash elsewhere in the lifecycle.
- Not found: any evidence that the async-knob hazard has changed. It remains closed by
  construction and remains the motivation for clause 2.
- Conclusion: the property is reshaped rather than weakened. It loses its
  expected-to-fail status and its headline mechanism; it gains two better-founded
  erasure routes (one needing no faults at all), a spec-grounded reading of what a
  violation even is, and a corrected — larger — cost estimate for the fix.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
