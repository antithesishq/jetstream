# v2-replay-covers-retained-events

## What led here

Three separate claims in the codebase converge on one testable guarantee, and all
three have bug history:

1. `specs/invariants.md` — "**The cursor is inclusive, and seq 0 means 'nothing
   yet.'** `?cursor=N` replays starting at the event with seq N (we deliver
   events with seq >= N)."
2. `internal/subscribe/replay.go:75` — "Every seq below StopSeq is durable and
   file-visible by the readable-log invariant, so the walk must serve the whole
   `[StartSeq, StopSeq)` range gap-free."
3. `docs/README.md` §3.3 — "Delete, account, identity, and sync rows are retained
   so mid-stream clients and future audit tooling can observe the event history."
   Compaction physically removes **only** superseded `KindCreate`/`KindUpdate`
   rows below the watermark.

(3) is what makes the property *checkable without simulator ground truth*: the
marker kinds are immortal, so a differential check against a
continuously-connected reference subscriber has no legitimate excuse for their
absence.

Bug history in exactly this code path (each validated from primary evidence — see
the Investigation Log):

- **#244 (validated defect).** Steady-state retry appends bypassed the live tail,
  leaving a seq hole in the hot ring. Discriminating evidence: the failure diary
  `specs/oracle/2026-07-05-retry-appends-bypass-subscribe-tail.md:8` — "The record
  IS durably archived: a direct segment scan shows the hidden DID's retry-resync
  rows at seqs 85–87 … The REAL public client, replaying the full archive through
  `/subscribe`, receives every seq except exactly `[85 86 87]`." Same seqs on
  disk, absent on the wire ⇒ a *serving* defect, not archiving and not config.
  Second, independent proof: `ReadFrom` panicked on `out[len(out)-1]` **while
  holding `Tail.mu` with no deferred unlock**, and `tail.Append` ran on the live
  consumer's per-event path, so the poisoned mutex wedged ingest process-wide.
  **Historical only: the lock-poisoning was fixed in `589f632`** (deferred unlocks at
  every `readlog.go` panic site; `Tail.ReadFrom` releases `t.mu` before touching the
  log). The seq-hole/wrong-events half is what this property still guards.
  Root cause was structural: the tail was bound to a *consumer-scoped* hook while
  the seq allocator is *writer-scoped and shared by two producers*.
- **#190 (validated defect).** A rotation seam in `WalkFromCursor` silently
  dropped whole sealed segments. Discriminating evidence: reproducer output
  `HOLE: walk(start=1) emitted ...[13 14 15 16] -> 33 (skipped 17..32);
  writerNextSeq=89 activeIdx=5`, with holes always **segment-aligned** — and the
  issue explicitly rules out the adjacent suspect (`WalkActive` racing `Seal` was
  verified benign across ~80k attempts: `Seal` only appends a footer, so a run-off
  fails the zstd magic check loudly and emits zero partial events). It is a
  time-of-check/time-of-use bug across two independently-locked sources; the race
  detector reports nothing. The lossy composite state ("N absent from manifest"
  AND "activeIdx already N+1") never exists at any single instant.
- **#57 — NOT a defect; do not build on it.** "/subscribe replay serves
  superseded rows below compaction watermark" was **closed with no fix commit**
  and the maintainer's own comment: "I believe this to be a hallucination caused
  by insufficiently rigorous oracle tests." The issue body labels its mechanism
  "Leading hypothesis (unverified)" and contains the disproof: the offending seqs
  "sit within ~5k of W=28720, consistent with being **ring-resident at read
  time**" — i.e. `/subscribe` was serving recent seqs from the *uncompacted*
  in-memory tier while `CheckCompacted` asserts a *physical-segment* guarantee.
  The offending assertion was deleted a day later (`51871c6`, removing
  `internal/oracle/subscribe_replay_test.go`). **Consequence for this property:**
  the hot tier legitimately serves create/update rows that a later cold read of
  the same range will not, so any "replay ⊇ live" clause **must** exclude
  create/update. That is exactly why clause (c) below is restricted to the
  immortal marker kinds. A genuine member of this bug family was found eight days
  later by a different mechanism (`ad37c8c`, "compaction: fold the on-disk window
  for steady passes": the steady compactor's in-memory tombstone set collapsed
  each record key to the *global* max superseding seq, so a key updated above the
  pass watermark was excluded by `SnapshotRange`'s upper bound and its below-W
  superseded row survived a committed watermark) — that one is a compaction
  property, not a serve-path one.

## The exact invariant

Let `R` be a reference `/subscribe-v2` subscriber, no filters, connected from
early in the run and recording `(seq -> payload-hash, kind)` for everything it
receives. Let `T` be a *test* subscriber that connects later at `?cursor=N`.

**Scope: `--cursor-lookback > 0` only.** Per Q17, `lookback=0` is a documented
operator opt-out in which the server *ignores* the cursor and serves the live
tip; the property asserts nothing at 0 (see "Where it can break" below).

Then **either**:

- the connect was refused pre-upgrade with HTTP 400 whose body contains
  `cursor too old` (`internal/subscribe/cursor.go:114`), **or**
- the connect upgraded (101) and:
  - **(a)** every seq `T` delivers is `>= N`, and `T`'s seqs are strictly
    increasing;
  - **(b)** `T`'s first delivered seq equals the smallest seq `>= N` present in
    `R`'s record (no silently-higher start) — **scoped to `lookback > 0`**;
  - **(c)** every event `R` recorded at seq `>= N` whose kind is
    `delete / account / identity / sync` also appears in `T`'s stream with the
    **same payload hash**;
  - **(d)** every seq `T` delivers that `R` also recorded carries the **same
    payload hash** (`seq -> payload` is a function; this is the #244 killer).

Create/update rows are deliberately excluded from (c): compaction can legally
delete them. They are still covered by (d).

## Where it can break, in code

- `internal/subscribe/handler.go:170-176` — **the live-tip branch under
  `deps.Lookback <= 0`.** The handler discards the cursor entirely and sets
  `cursorPlan = CursorPlan{Mode: ModeLive}` — for **both** endpoints.
  **~~Superseded reasoning (kept for the record):~~** this file previously argued
  that "from the v2 client's side it *is* a silent gap … this branch alone makes
  clause (b) fail," and asked whether that is a protocol-contract hole.
  **Q17 corrects it:** `lookback=0` is a *documented operator opt-out*, not a
  hole. The server does not silently honour a cursor it cannot serve — it
  **ignores** the cursor and serves live tip, stated in two places:
  `cmd/jetstream/main.go:291` ("0 disables cursor lookback (cursor query
  parameter resolves to live tip)") and `internal/subscribe/doc.go:132-134` ("a
  cursor param is then accepted but resolves to the live tip rather than 400-ing,
  so v1 clients that always send a cursor still connect"). The arm ordering
  ahead of `deps.V2` is deliberate. **Clause (b) is therefore scoped to
  `lookback > 0` and this branch is not a target.** Both campaign profiles run
  `lookback > 0` (Q17: Profile A = 36h shipped default, Profile B = 45s), so the
  branch is never entered.
  **The genuine adjacent finding that survives, and is worth reporting to
  maintainers:** `lookback=0` on `/subscribe-v2` silently defeats the *thick
  client's* backfill-handoff gap detection. The engine's `(S, tip]` gap check
  depends on receiving the 400; against a `lookback=0` server the handoff connect
  at `cursor=S` is served from tip and the gap is undetectable, because seq dedup
  cannot fill a gap. Nothing guards the combination — no startup validation, no
  caveat in `specs/client.md`. A docs/validation gap rather than a code bug.
  **Harness rule: never point the client-driver container at a `lookback=0`
  server.**
- `internal/subscribe/handler.go:356-358` — a `ModeLive` plan starts at
  `deps.Tail.Tip()`, i.e. the live edge. That is correct for a no-cursor client
  and wrong for a cursor client, which is precisely why the branch above matters.
- `internal/subscribe/replay.go:220-285` (`walkActiveRegion`) — the rotation-seam
  guard, annotated `issue #190` at `:90`. `emitOne` stops at a hole with `current`
  **unchanged** (`:238-249`) and `WalkFromCursor` re-enters the sealed sweep. The
  convergence argument rests on `ingest.Writer.rotateLocked` doing
  `seal(N) -> publish N to manifest -> activeIdx = N+1` under the writer lock. If
  that ordering ever changes, the no-progress guard at `:164-173` fires an error
  (loud) rather than a silent skip — a perfect `Unreachable` anchor.
  **Two live bypasses of this guard, both worth aiming at:**
  1. **`StopSeq == 0` disables every hole check.** `:155` returns after one pass
     when `StopSeq == 0`, and all three hole/boundary branches at `:234-249` are
     gated on `input.StopSeq != 0`. An unbounded walk silently jumps gaps — the
     exact pre-fix behavior. Production always passes
     `w.ReadLog().FloorSeq()` (`:424`), which is `>= 1` once any event exists, so
     this is currently unreachable from `/subscribe`; it is one refactor away.
  2. **Block repacking during compaction.** `:313-319` warns that
     `walkSealedSegment` mixes the *manifest's* block index (iteration order, skip
     decisions) with offsets from a *freshly-opened file*, safe **only** because
     `Rewrite` preserves block topology: "Block repacking — merging thinned
     blocks — must migrate this call site (or generation-check the manifest entry)
     first."
  Note also that the guard was **deleted and re-added inside a single PR**
  (`2a26010`): the readable-log refactor removed the #190 machinery on the premise
  that the `StopSeq` floor bound closed the seam, and the same PR's next commit
  restored it — "It does not … an egress data-loss regression." A guard with that
  history is worth an assertion, not just a test.
- `internal/subscribe/replay_floor_test.go:162` records why clause (c) must be a
  *completeness* check and not merely a contiguity check: "The single-pass seam bug
  (issue #190 regression) manifests as an early clean stop below floor-1, which a
  contiguity-only check cannot see."
- `internal/subscribe/replay.go:450-452` — `if len(batch) == 0 && floor > cursor
  { next = floor }`. A cold read that legitimately finds nothing (all rows in the
  range were compacted away) jumps the cursor to the readable-log floor. This is
  correct *only if* the emptiness is genuine. It is the one place a cold-read bug
  turns into a silent cursor jump rather than a loud error.
- `internal/subscribe/tail.go:145` — the hot/cold decision:
  `if !atTip && cursor < log.FloorSeq()` → cold. The window between
  `log.FloorSeq()` and the durable watermark is where a hot/cold mis-routing
  would serve from the wrong tier.
- `internal/ingest/readlog.go:112-114` — `append` panics when
  `ev.Seq != l.tipSeq`. This is the post-#244 guard: a seq hole in the hot tier is
  now loud instead of serving wrong events. The old #244 panic site is
  structurally dead — `ReadFrom` returns `ok=true` only on the
  `cursor >= baseSeq && cursor < tipSeq` branch (`:193-204`), which always yields
  at least one entry, so `internal/subscribe/tail.go:141`'s
  `out[len(out)-1].Event.Seq + 1` cannot index an empty slice. And there is now
  exactly one seq-allocation site (`internal/ingest/writer.go:414`, `:428`) feeding
  exactly one `readLog.append` (`writer.go:431`), all under `w.mu`, so "a producer
  forgot to feed the tail" is no longer constructible. It is still a *panic in a
  mission-critical daemon* (AGENTS.md: "Never crash"), so an SDK `Unreachable`
  immediately before it is strictly better instrumentation than the crash.
  **The residual #244 hole is writer *identity*, not seq density:**
  `tail.SetReadLogSource` closes over the steady writer instance
  (`internal/jetstreamd/runtime.go:406`) and `ColdReader` reads
  `writerRef.Load()` (`replay.go:418`). A producer appending to a *different*
  `*ingest.Writer` — the bootstrap/backfill writer, or a re-opened steady writer
  while a producer still holds the old handle — is invisible to subscribers. That
  fails **safe** (stalled tip / `errColdUnavailable`, never a wrong-seq serve), so
  it shows up as clause (b)/(c) staleness plus a liveness stall, not corruption.
  The lesson is recorded verbatim in `runtime.go:322-330`.
- `internal/subscribe/handler.go:483-487` — the handler disconnects on a
  non-advancing `ReadFrom`. A subscriber silently disconnecting mid-replay looks
  like a network blip to the client, which reconnects at `lastSeq` — so this
  masks a serving bug as churn. Count these disconnects in the workload.

## What goes wrong if violated

A consumer building an AppView from jetstream loses records permanently and has
no signal that it did. Clause (c) is the worst case: a missing `#account
active=false` or `#sync` marker means the consumer keeps a deleted account's
records forever — a *deletion-compliance* failure, not just staleness. Clause (d)
violated means the consumer wrote the wrong record body under a seq it will never
revisit.

## Timing windows and subtle interactions

- The rotation seam is a sub-millisecond window between the manifest snapshot and
  the `ActiveIndex()` read inside one `WalkFromCursor` pass. Antithesis thread
  pausing / CPU modulation is the tool; it widens exactly this window. Node
  throttling on the jetstream container widens it further by slowing the sealer.
- The hot/cold boundary is driven by the readable log's **byte** budget
  (`internal/ingest/readlog.go:83`, `maxBytes`), not a seq count. A traffic burst
  evicts the ring faster and pushes more subscribers onto the cold path. A
  slow/throttled test subscriber falls off the hot tier and starts exercising the
  cold walk — combine "subscriber is CPU-starved" with "ingest is bursting."
- Compaction runs every `--compaction-interval` (default 4h) or early at
  `--compaction-tombstone-cap`. For a short Antithesis run, set the interval to
  seconds and the cap to a small number so compaction actually races the replay —
  otherwise clauses (c)/(d) never read a rewritten generation and the
  block-cache-invalidation class of bug is unreachable. **Q17 makes this
  load-bearing for a second reason:** the compaction pass **force-rotates the
  steady writer at the top of every pass**
  (`internal/ingest/orchestrator/compact_deletes.go:56-60`), and in the harness
  that is the *only* way segments seal — the 256 MiB size trigger is unreachable.
  Since `Manifest.LookbackFloor` resolves at **sealed-segment granularity**
  (`manifest.go:648-668`: a `sort.Search` over `MaxWitnessedAt` returning that
  segment's `MinSeq`), sealing frequency is what makes the hot/cold split, the
  sealed-region cold walk, and the floor itself move at all. Tuning
  `--cursor-lookback` alone does nothing.
- **Two config profiles (Q17), and this property runs in both.** Profile A =
  shipped defaults (`JETSTREAM_CURSOR_LOOKBACK=36h`); the floor never advances
  during a run, and the property covers backfill, handoff, live tail and the
  cold walk. Profile B = `JETSTREAM_CURSOR_LOOKBACK=45s` with
  `JETSTREAM_COMPACTION_INTERVAL≈20s`; the floor advances every pass, which is
  what makes the `cursor too old` 400 arm of the invariant's first branch
  reachable at all. Do not go below ~30s lookback or honest reconnects start
  tripping the floor and the live-tail clauses starve.
- The block cache's sharing benefit collapses when subscribers sit at **widely
  spread** cursors (the #295 fix was measured with many subscribers on the *same*
  cursor; the 64 MiB LRU at `replay.go:362` evicts each block before the next
  reader arrives). That is a performance property, not a correctness one, but it
  selects which code path serves clause (d): a hit returns the block's SHARED
  `*Entry` with a memoized encode, a miss re-decodes. Run the test subscribers at
  deliberately spread cursors to exercise the miss path.
- The default read batch is **1024**, not 512 (`internal/subscribe/config.go:11`
  `DefaultReadBatch`, `--subscribe-read-batch`). Batch size sets how often the
  cold path re-enters `WalkFromCursor` and therefore how often the rotation seam
  can be hit; a small `--subscribe-read-batch` multiplies seam attempts per
  replayed range.
- The block cache keys on `(segIdx, header checksum, blockIdx)`
  (`internal/subscribe/replay.go:308`) and is invalidated per segment on
  compaction (`:405-410`). A missed invalidation serves pre-compaction bytes —
  visible as a clause (d) payload mismatch between two subscribers reading the
  same seq at different times.

## Where it runs (topology)

Per Q6 the harness is three containers: jetstream (the SUT), a **merged
sim + oracle workload** holding the world by Go pointer (no `/_oracle` HTTP
control plane — that design is deleted), and a **thin client-driver** container.

This property lives in the **thin client driver**. Both `R` and `T` are ordinary
`/subscribe-v2` subscribers and every clause is checked against
**server-advertised state** — `R`'s own record, the 400 body, the delivered
seqs — never against world ground truth. That is exactly what lets the container
be freely partitioned, throttled, and disconnected, and it is what makes the
client↔jetstream fault direction available at all (the in-repo oracle explicitly
does not cover that direction — `client_observer_test.go:150-156`).

Consequence to carry: the thin client may be killed, so if this property's
`(seq → payload-hash)` map must survive a *jetstream* kill, either exclude the
driver from kills or checkpoint the map.

## Instrumentation notes

**SUT-side assertions are available (Q2), not deferred to a day-2 image.** The
SDK is approved behind a paradedb-style `internal/dst` build-tag wrapper
(`dst_enabled.go` under `//go:build antithesis`, `dst_stub.go` under
`//go:build !antithesis`), so production code calls `dst.Unreachable(...)` and
the SDK compiles out of the default build entirely. The anchors below are
therefore day-1.

Workload-only gets clauses (a)-(d) fully. SUT-side adds two high-value anchors
that no external observer can see:

- `Unreachable("cold replay made no progress before the readable-log floor")` at
  `internal/subscribe/replay.go:167` (replacing/alongside the returned error).
- `Unreachable("readable log append observed a seq hole")` at
  `internal/ingest/readlog.go:113`, before the panic.
- `Sometimes("cold read served a batch from the sealed region")` and
  `Sometimes("cold walk hit the rotation seam")` — the latter has a ready-made
  hook: `WalkInput.OnSeamRetry` (`internal/subscribe/replay.go:50`), which the
  doc comment already calls "a natural hook point."

## Open Questions

- ~~Should the Antithesis topology ever run with `JETSTREAM_CURSOR_LOOKBACK=0`?~~
  **Answered by Q17.** No — both profiles run `lookback > 0` (36h and 45s), and
  `lookback=0` is a documented operator opt-out rather than a hole, so clause (b)
  is scoped to `lookback > 0` and asserts nothing at 0. The adjacent finding
  (`lookback=0` defeats the thick client's handoff gap detection, unguarded) is
  recorded above as a maintainer report, not a property.
- ~~Does the reference subscriber `R` itself stay on the hot tier for the whole
  run?~~ **Answered by Q8.** No, and it must not be assumed to. Shedding a slow
  client is deliberate server protection (`internal/subscribe/slowdetect.go`, a
  dedicated `slowDetector` type, an `adversarial_drops_total` metric, and a
  documented trigger), and Antithesis packet-delay faults *will* make workload
  clients slow. So `R` must be written as **reconnect-and-stitch**: treat an
  unexplained disconnect as routine and resume from `lastSeq`, merging across
  connections. The detector is more forgiving than a naive rate check —
  `slowdetect.go:14-16` requires the client to be *continuously* both
  `lag > 100,000` and below 5 events/s for a full 60s window, and any caught-up
  batch resets the streak anchor — so transient delay will not trip it. Note the
  observability gap Q8 surfaced: the drop is a bare `return`
  (`handler.go:568-572`) with **no close frame and no reason**, so the workload
  cannot classify its own disconnects and must correlate with
  `jetstream_subscribe_adversarial_drops_total` (process-global, unlabeled) —
  best-effort, and only with one droppable client at a time.
- Is `Tail.Tip()` guaranteed `>=` the readable log floor at the moment a
  `ModeLive` subscriber starts? `Tip()` reads `log.TipSeq()` or falls back to
  `nextSeq()` (`internal/subscribe/tail.go:180-194`) while the cursor plan was
  resolved against `writer().NextSeq()` earlier in the same request
  (`handler.go:214`). If the two can disagree across a rotation, a live
  subscriber could start below the floor and dive cold — the "replay storm" the
  warmup 503 exists to prevent. If they cannot disagree, the property needs no
  extra clause.
- **New (from Q6).** The thin client driver is freely killable, but `R`'s
  `(seq → payload-hash)` record is the property's whole oracle. Decide per run
  whether to exclude the driver from `anytime_` kills or to checkpoint `R`'s map
  to disk — the same decision
  `subscriber-seq-content-stable-across-restart` faces, and it should be made
  once for both. `(needs human input)` — a harness-scheduling call, not a code
  question.

### Investigation Log

#### Does the `Lookback <= 0` branch really apply to /subscribe-v2, or is it v1-only?

- Examined: `internal/subscribe/handler.go:167-242` (the cursor-resolution
  switch), `internal/subscribe/doc.go:132-134`, `cmd/jetstream/main.go:289-294`,
  `internal/jetstreamd/runtime.go:485-506` (both route registrations).
- Found: the `switch` on `deps.Lookback <= 0` is evaluated **before** any use of
  `deps.V2`, and both `/subscribe` and `/subscribe-v2` are registered from the
  same `subscribe.Subscription` shape with the same `Lookback: opts.CursorLookback`
  (`runtime.go:494`, `:505`). `deps.V2` only reaches `ResolveCursor` via
  `RejectBelowFloor` in the `default:` arm (`handler.go:216`), which the
  `Lookback <= 0` arm never reaches. So yes: with lookback disabled, v2 silently
  drops the cursor.
- Found: `doc.go:132-134` documents the intent — "a cursor param is then accepted
  but resolves to the live tip rather than 400-ing, so v1 clients that always
  send a cursor still connect." The rationale is v1-shaped; v2 inherits it
  without discussion.
- Not found: any note in `docs/README.md` §5.1 or `specs/client.md` §14 telling a
  v2 client that a 101 upgrade does *not* imply the cursor was honored.
- Conclusion: mechanism confirmed in code. Whether it is a *bug* or an accepted
  operator opt-out was the open question above — **now answered: accepted
  operator opt-out (Q17).** See the next entry.

#### What the 2026-08-02 maintainer interview settled here (Q17, Q2, Q6, Q8)

- Examined: `open-questions.md` Q17 (lookback profiles), Q2 (SDK), Q6
  (topology), Q8 (adversarial-slow shedding); re-verified in code
  `cmd/jetstream/main.go:291`, `internal/subscribe/doc.go:132-134`,
  `internal/subscribe/handler.go:167-176`,
  `internal/manifest/manifest.go:648-668`,
  `internal/ingest/orchestrator/compact_deletes.go:56-60`,
  `internal/subscribe/slowdetect.go:9-16`.
- Found (Q17): `lookback=0` is documented twice as an operator opt-out that
  resolves the cursor to live tip; the arm ordering ahead of `deps.V2` is
  deliberate. The previously-recorded claim that this is a v2 protocol hole is
  **withdrawn**. Reachability of the floor-dependent arms is a **joint** function
  of lookback *and* compaction interval, because `LookbackFloor` resolves at
  sealed-segment granularity and harness segments seal only via the compaction
  force-rotate (256 MiB is unreachable). Two profiles: A = 36h shipped default,
  B = 45s lookback + ~20s compaction interval.
- Found (Q2): the SDK is approved behind an `internal/dst` build-tag wrapper, so
  the two `Unreachable` anchors and both `Sometimes` clauses are day-1, not
  day-2. Separately verified here: `go list -deps ./cmd/jetstream | grep -c
  internal/client` returns **0**, so client-side assertions cost nothing in the
  SUT image.
- Found (Q6): sim and oracle workload merge into one container with ground truth
  by Go pointer; the `/_oracle` HTTP control plane is deleted. This property does
  not need the world at all — it is differential against `R` — so it lives in the
  third, freely-faultable thin client driver.
- Found (Q8): shedding a slow subscriber is intentional and will fire on our own
  clients under packet delay, so `R` must reconnect-and-stitch rather than be
  assumed continuous.
- Not found: any remaining reason to run `lookback=0`; any close frame or reason
  code on the adversarial drop path (`handler.go:568-572` is a bare `return`,
  even though `truncateCloseReason` exists two functions below).
- Conclusion: clause (b) scoped to `lookback > 0`; the `lookback=0` bullet
  rewritten from "hole" to "opt-out" with the surviving thick-client
  gap-detection finding recorded; two-profile config note added; instrumentation
  promoted to day-1; topology placement fixed to the thin client driver; `R`
  respecified as reconnect-and-stitch.


> **C3 (tombstone cap) — required for the profiles to mean anything.** Shipped defaults
> are a 4h compaction interval **and** a cap of 32,000,000, so a "Profile A = shipped
> defaults" that omits the cap leaves compaction **off entirely**. Set
> `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` and `JETSTREAM_COMPACTION_INTERVAL=20s` in
> **both** profiles, so the lookback floor is the only variable that differs. Note the
> **cap is the binding knob, not the interval**: `runSteadyCompactor`
> (`compact_deletes.go:480-521`) selects on both, and the cap-triggered arm resets the
> timer, bounded only by `minCompactionTriggerSpacing = 30s` (`:43`).

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.


> **Open risk carried from the fable sanity check (2026-08-02): the reference subscriber
> `R` can starve under Profile B.** `R` is used differentially by this property. A lagging
> `R` is >100k behind by construction, so its own reconnect at `lastSeq` can receive the
> v2 too-old 400 and be unable to stitch — the same hazard
> `shed-subscriber-resumes-without-loss` handles for itself, and which no file yet
> addresses for `R`. Either give `R` a re-anchor strategy (accept the 400, re-backfill,
> and resume the map at the new floor) or run the differential clauses under **Profile A**
> only. Unresolved.
