---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
---

# hello-gated-cursor-never-resumes-below-floor

`?requireHello=true` decouples cursor **validation** from cursor **use**. The
endpoint-specific too-old decision is made before the websocket upgrade and can
never be re-made, while the client controls how long the handler waits before
using it.

**Status after Q12: a defect by omission, not an intended contract.** Neither
feature's design note considered the other, so nobody ever decided "validated as
of connect time." `specs/notes/2026-05-27-subscribe-require-hello-design.md`
lists under Non-goals: *"Cursor replay (no v2 implementation yet; `requireHello`
only gates live-tail in this spec)"* — the hello wait was designed against a
live-tail-only world where nothing stale could be held across it. When cursor
replay landed, `specs/notes/2026-05-27-cursor-replay-design.md:441` says *"The
existing options_update reader, requireHello flow, ping ticker, and write loop
are unchanged"* — carried forward without analysis.

**The tell is in the code.** It already re-derives stale pre-wait state for
exactly one mode — `handler.go:355-357` re-reads `deps.Tail.Tip()` for
`ModeLive` — and does not for `ModeReplaySeq` / `ModeReplayTimeUS`. The problem
was seen and half-fixed.

## The two clauses

1. **`Always` no-hole — both endpoints — expected PASS.** A hello-gated
   connection's stream begins at the smallest retained seq `>= N` and is gapless
   above it. Survives any resolution of the policy question and is the honest
   half. Checked differentially against an unfiltered reference subscriber,
   reusing `v2-replay-covers-retained-events`'s rig.
2. **`Always` v2 policy — `/subscribe-v2` seq cursors only — expected FAIL.** A
   v2 seq-cursor connection either received the connect-time 400, or its first
   delivered event is at or above the lookback floor **as of first delivery**.
   Fails on current code under hello-hold plus floor movement; a small
   `--cursor-lookback` suffices and no clock fault is needed. Same bucket as Q9
   and Q10: **the failing run is the evidence**, and the property becomes the
   regression test for the fix (re-check the floor after `<-helloCh`; re-clamp on
   v1, close with the too-old signal on v2, since a post-upgrade HTTP 400 is no
   longer possible).

**Do not assert the policy clause on the `time_us` path.** `cursor.go:219-234`
clamps timestamp cursors on **both** endpoints deliberately ("finding #14"), so
there is no rejection arm even in principle. The no-hole clause still applies
there.

**Do not assert anything about the unbounded `<-helloCh` wait.** Q12 settles
this as deliberate, not ambiguous: the design note lists it as a **Goal** ("No
timeout — the wait lasts until the client sends hello OR disconnects") and
dedicates two sections ("Pre-hello ping behavior", "Idle-proxy concern") to
accepting the exposure as v1 parity, with a hello-wait timeout explicitly out of
scope. The resource held is one goroutine, one registry entry, one socket — the
same as any idle live-tip subscriber — and shutdown is not blocked, because the
wait selects on `ctx.Done()` and `closeConn` (`handler.go:324-336`) cancels it.
Asserting a bound would tighten past the product's documented contract.

## The mechanism, in source order

`internal/subscribe/handler.go`, one request:

1. `:163` — `requireHello := parseRequireHello(values)`
   (`filter.go:219`: literally `values.Get("requireHello") == "true"`).
2. `:165-241` — the entire cursor decision, **pre-upgrade**:
   - `:170-176` the `deps.Lookback <= 0` arm (ignore cursor, serve live tip);
   - `:177-200` the warmup 503 arm and `deps.Manifest.Wait`;
   - `:207-217` `ResolveCursor(rawCursor, CursorEnv{… NextSeq:
     deps.writer().NextSeq(), Lookback: deps.Lookback, RejectBelowFloor:
     deps.V2})`;
   - `:232-240` the `ErrCursorTooOld` → HTTP 400 arm (v2 only) and
     `ErrCursorResolveFailed` → 503.
   Inside `ResolveCursor` (`cursor.go:184-198`) the floor comes from
   `env.Manifest.LookbackFloor(env.Lookback)`; under `RejectBelowFloor` (v2) a
   below-floor seq cursor returns `ErrCursorTooOld` carrying the floor, and
   without it (v1) `startSeq = floorSeq; plan.Clamped = true`.
3. `:311-313` — `helloCh` + `signalHello` are created.
4. websocket upgrade happens.
5. `:345` — `go runReader(...)`, which calls `signalHello()` at `:405` on the
   first valid `options_update`.
6. `:347-352` —
   ```go
   if requireHello {
       select {
       case <-helloCh:
       case <-ctx.Done():
           return
       }
   }
   ```
   **No timeout.** The only escape is client disconnect or server shutdown. The
   wait length is entirely client-controlled.
7. `:354-359` —
   ```go
   startSeq := cursorPlan.StartSeq
   if cursorPlan.Mode == ModeLive {
       startSeq = deps.Tail.Tip()
   }
   ```
   `ModeLive` **re-reads** the tip after the wait. `ModeReplaySeq` and
   `ModeReplayTimeUS` use the pre-upgrade `StartSeq` verbatim.
8. `:361` — `runSubscriberLoop(ctx, conn, deps, &filterPtr, startSeq, scheme,
   logger)`.

`doc.go:102-113` states the no-buffering half explicitly:

> Implementation note: the pull loop only starts after the hello arrives, so the
> first event a hello-mode client sees is one read from its start cursor after
> the hello — **there is no pre-hello buffering.**

## Why the floor moves during the wait

`Manifest.LookbackFloor` (`internal/manifest/manifest.go:648-667`) is
`time.Now()`-derived:

```go
floorTimeUS := time.Now().UnixMicro() - lookback.Microseconds()
i := sort.Search(len(m.segments), func(i int) bool {
    return m.segments[i].MaxWitnessedAt >= floorTimeUS
})
if i == len(m.segments) { … return last.MinSeq, last.MinWitnessedAt }
return m.segments[i].MinSeq, m.segments[i].MinWitnessedAt
```

Two independent movers, both active during an ordinary run:

- **Wall clock advance.** As `now` moves, older segments fall out of the window
  and the returned `MinSeq` steps up to the next segment.
- **Sealing.** Each newly sealed segment is published via `OnSegmentSealed`
  (`manifest.go:670`), so the segment list — and therefore the `sort.Search`
  result — changes underneath.

The all-segments-older clamp (`i == len(m.segments)`) is a step function: one
forward clock jump larger than `--cursor-lookback` moves the floor to the
freshest segment's `MinSeq` in a single move. That is the same clamp
`cutover-seam-monotonic-and-gapless` identifies as the highest-value clock-jitter
interaction in the serve cluster.

So during a long hello wait: the floor advances, `cursorPlan.StartSeq` does not,
and the v2 `RejectBelowFloor` decision that would now fire is unreachable.

## What actually goes wrong — over-serving, not a hole

**Q12 scoping correction, and it changes who is harmed: this is a policy/cost
defect, not a client-correctness defect.** The bypass **over**-serves and never
leaves a hole, so the injured party is the **server**, whose replay-storm cost
control is defeated in precisely the fallen-behind-client case it exists for.
Write the property up that way — a client-correctness framing would over-claim
severity and would not survive review.

I traced whether the stale `startSeq` can become *unservable* and concluded it
cannot, at this commit:

- Sealed segments are never retired. The only non-temp `Remove` on a segment path
  is `internal/ingest/orchestrator/compact_deletes.go:665`, the post-rewrite
  cleanup of the superseded file; compaction rewrites **in place at the same
  index**. There is no retention/prune path in `internal/manifest`.
- `LookbackFloor` is a **policy** floor consulted only by `ResolveCursor`. It is
  not a read barrier: the cold reader plans against the manifest, so seqs below
  the floor remain readable.

So the failure is a **policy bypass**: a `/subscribe-v2` connection that the
endpoint's own contract says must be refused with a `cursor too old` 400 is
instead silently served from below the floor, because the decision was made
before the client's hello and cannot be revisited.

That still matters, and it matters in the direction the whole §14 design exists
to control:

- The v2 reject exists so a fallen-behind client **re-backfills from the
  archive** rather than grinding a cold full-archive `/subscribe` replay. Serving
  it instead puts it on the cold path, where `shed-subscriber-resumes-without-loss` and
  `cold-read-bounded-work-per-batch` document the cost: #300 measured ~340
  events/s per subscriber and ~1.5 s/batch across 10 cold readers on ~11 cores,
  because `segment.WalkActiveFS` takes no resume offset.
- The adversarial-slow detector then plausibly kicks that client
  (`slowdetect.go`), producing exactly the self-amplifying reconnect loop
  `shed-subscriber-resumes-without-loss` describes — and `requireHello` is a legitimate
  v1-documented client behaviour, so the client is not misbehaving.
- On v1 the mirror case: the pre-upgrade clamp lands `startSeq` at a floor that
  has since moved, so a v1 client resumes further back than the policy allows.
  **Q12: this is legacy-consistent** — v1's contract is "never reject" — so
  **assert nothing v1-specific beyond the shared no-hole clause.** The one
  casualty worth recording is documentary: `doc.go`'s claim that the clamp is
  "made observable via the clamped metric label" is misleading, because the
  metric is incremented at `handler.go:252-254` for the *pre-upgrade* decision,
  not for what was served.
- **The endpoints differ, and that difference is the property.** On v2 the
  bypass defeats the endpoint's deliberate divergence — `RejectBelowFloor` is the
  whole point of the v2 seq-cursor contract (`docs/README.md:615`: "both are
  deliberate, per-endpoint contracts"). That is why clause 2 is v2-seq-only.

The safety half — no **hole** — must also hold and is what makes the property
worth an `Always` regardless of how the policy question is settled: the stream
must still begin at the smallest retained seq `>= N` and contain every retained
event above it.

## Why neither existing cursor property covers it

- `cursor-policy-v1-clamps-v2-rejects` probes the ten boundary cases through the
  **pre-upgrade** decision only. Every one of its six `Always` clauses is
  evaluated against the HTTP response or the first delivered seq of an
  immediately-delivering connection. It never sets `requireHello`.
- `v2-replay-covers-retained-events` connects at `?cursor=N` and compares against
  a reference subscriber. Its clause (b) ("first test seq equals the smallest
  reference seq `>= N`") would in fact still pass under the bypass, because the
  bypass serves *more* than policy allows, not less. It never sets
  `requireHello` and has no notion of the floor moving mid-connection.

Neither, therefore, can observe the decoupling.

## Antithesis angle

The workload controls the hello directly, so the core state needs no fault at
all: connect with `?cursor=N&requireHello=true`, hold the hello, watch the floor
move via a concurrent v2 probe connect (whose 400 body carries the current floor
seq), then send the hello. Faults widen and diversify:

- A **network fault** delaying the hello frame widens the window for free and
  makes the delay non-cooperative — a real client behind a congested link, not a
  test holding a write. In the default fault set (Q1).
- **~~Clock jitter~~ — out of scope (Q1: clock faults are punted.)** Recorded as
  reactivatable: a forward jump larger than `--cursor-lookback` moves the
  `time.Now()`-derived floor in a single step through the all-segments-older
  clamp, and if clock faults are ever enabled it becomes the sharpest single
  fault here. It is **not needed** — the floor already moves on ordinary traffic
  under Profile B, and an `anytime_` restart at a smaller `--cursor-lookback`
  produces the step-function jump without touching the clock (the same vector
  `cutover-seam-monotonic-and-gapless` now uses as its primary).
- **CPU throttle** on jetstream stretches the pre-upgrade `ResolveCursor`, which
  does **file I/O before the upgrade** for timestamp cursors (`cursor.go:203-214`
  → `translateTimeUSToSeq`), lengthening the interval between the floor read and
  the upgrade even before the hello wait begins. In the default fault set.
- A small `--cursor-lookback` **plus a short compaction interval** makes the
  floor move on ordinary traffic with no fault at all — see Config dependencies.

## Where it runs (topology)

Per Q6: the **thin client-driver** container. The workload holds the hello, runs
a concurrent probe connect to read the floor out of a 400 body, and compares
against a reference subscriber — all server-advertised state, no world ground
truth — so the container stays freely faultable. There is no `/_oracle` control
plane. SUT-side assertions, if wanted, are day-1 behind the `internal/dst`
build-tag wrapper (Q2), though this property needs none: both clauses are
wire-observable.

## Config dependencies

- **`--cursor-lookback` must be `> 0`.** At 0 the `Lookback <= 0` arm
  short-circuits the whole cursor path (`handler.go:170-176`) and the property is
  vacuous. Per Q17 that value is a *documented operator opt-out* rather than a
  hole (`cmd/jetstream/main.go:291`, `internal/subscribe/doc.go:132-134`), so
  **scope both clauses to `lookback > 0` and assert nothing at 0**; both campaign
  profiles satisfy this.
- **Reachability is joint on lookback AND compaction interval (Q17), and "small
  lookback" alone was not enough as previously written here.**
  `Manifest.LookbackFloor` (`manifest.go:648-668`) resolves at **sealed-segment
  granularity** — `sort.Search` over `MaxWitnessedAt`, returning that segment's
  `MinSeq` — so the floor only advances **when segments seal**, and in the
  harness sealing comes only from the compaction pass's force-rotate of the
  steady writer (`internal/ingest/orchestrator/compact_deletes.go:56-60`), never
  by size. **This property needs Profile B**: `JETSTREAM_CURSOR_LOOKBACK=45s`
  with `JETSTREAM_COMPACTION_INTERVAL≈20s`. Under Profile A (36h shipped default)
  the floor never advances during a run and clause 2 is inert — run it there only
  for the no-hole clause. Do not drop lookback below ~30s or honest reconnects
  start tripping the floor and the live-tail properties starve.
- Both endpoints must be probed for the no-hole clause; only v2 seq cursors carry
  the policy clause (see "The two clauses").
- No fault is strictly required, which makes this one of the cheaper P1 entries
  to land.

## Expected outcome

Clause 1 (no-hole) **PASS**. Clause 2 (v2 policy) **FAIL on current code** — that
is the deliverable, in the same bucket as Q9 and Q10. The fix is small and local:
re-run the floor check after `<-helloCh` and either re-clamp (v1) or close with
the too-old signal (v2), since a post-upgrade HTTP 400 is no longer possible.
This property then becomes the regression test.

Two things to get right so the failing run is *attributable*: the mandatory
anti-vacuity `Sometimes` — the v2 floor advanced strictly past `N` between the
pre-upgrade `cursorPlan` and the first post-hello delivery, read from a
concurrent probe connect's 400 body — and clamp evidence taken from the **first
delivered seq**, never from `cursor_requests_total{mode="clamped"}`, which
records the pre-upgrade decision rather than what was served.

### Investigation Log

#### Can the stale post-hello `startSeq` produce a genuine hole, or only over-serving?

- Examined: `internal/subscribe/handler.go:160-241,305-365`;
  `internal/subscribe/cursor.go:105-245`; `internal/subscribe/doc.go:90-130`;
  `internal/manifest/manifest.go:640-690`; grep for non-temp `Remove`/`Rename` on
  segment paths across `internal/manifest`, `segment`, `internal/ingest`; grep for
  retention/prune in `internal/manifest`.
- Found: no segment-retirement path exists. The only segment `Remove` is
  `compact_deletes.go:665` (post-rewrite cleanup of the superseded generation);
  compaction rewrites in place at the same index and preserves the MinSeq/MaxSeq
  envelope. `LookbackFloor` is consulted only inside `ResolveCursor` and is not
  enforced anywhere on the read path.
- Found: `ModeLive` re-reads `deps.Tail.Tip()` after the hello wait
  (`handler.go:355-357`) but `ModeReplaySeq`/`ModeReplayTimeUS` do not re-derive
  anything.
- Not found: any timeout, deadline, or handshake budget on the `<-helloCh` wait;
  any post-hello re-validation; any test covering a hello that arrives after the
  floor moved (the two named tests are
  `TestHandler_RequireHello_BlocksUntilOptionsUpdate` and
  `TestHandler_RequireHello_InvalidUpdateDisconnects`, neither of which moves the
  floor).
- Conclusion: the failure mode is over-serving / policy bypass, not a hole. The
  property is stated with two distinct `Always` clauses so the honest one
  (no-hole) and the contested one (policy re-decidability) are separately
  attributable. ~~The "is the bypass intended?" question is tagged
  `(needs human input)`.~~ **Answered by Q12 — see the next entry.**

#### What the 2026-08-02 maintainer interview settled here (Q12, Q1, Q17, Q6)

- Examined: `open-questions.md` Q12 (is the bypass intended), Q1 (faults), Q17
  (lookback profiles), Q6 (topology); re-verified in code
  `internal/subscribe/handler.go:163` (`requireHello` parse), `:311-313`
  (`helloCh`/`signalHello`), `:347-352` (the untimed wait), `:355-357` (the
  `ModeLive`-only tip re-read), `internal/subscribe/cursor.go:184-198` (the seq
  floor branch and `RejectBelowFloor`) and `:219-234` (the always-clamp
  timestamp path), `internal/manifest/manifest.go:648-668`,
  `internal/ingest/orchestrator/compact_deletes.go:56-60`.
- Found (Q12): the bypass is a **defect by omission**. Neither design note
  considered the other — `requireHello`'s Non-goals exclude cursor replay, and
  the cursor-replay note carried the hello flow forward "unchanged". The
  `ModeLive`-only re-derivation at `handler.go:355-357` is the tell that the
  problem was seen and half-fixed.
- Found (Q12, scoping correction applied above): this is a **policy/cost defect,
  not client-correctness**. The bypass over-serves and never leaves a hole
  (segments are never retired; `LookbackFloor` is consulted only in
  `ResolveCursor` and never enforced on the read path), so the harmed party is
  the server. The v1 mirror case is legacy-consistent and gets no v1-specific
  assertion. The `time_us` path is excluded from the policy clause because
  `cursor.go:219-234` clamps on both endpoints by design.
- Found (Q12, sub-question): the unbounded `<-helloCh` wait is **deliberate** —
  a design-note Goal with two sections accepting the exposure as v1 parity, and
  shutdown is not blocked because the wait selects on `ctx.Done()`. **Assert
  nothing about it**; a bound would tighten past the documented contract.
- Found (Q1): clock faults are punted, so the "highest-value single fault"
  claim in the Antithesis angle is withdrawn. Nothing is lost — Profile B moves
  the floor on ordinary traffic, and the `anytime_` smaller-lookback restart
  reproduces the step-function jump.
- Found (Q17): "a small `--cursor-lookback`" was insufficient as written; the
  floor moves only when segments seal, which in the harness means the compaction
  force-rotate. This property requires **Profile B** (45s + ~20s), and both
  clauses are scoped to `lookback > 0`.
- Not found: any post-hello re-validation, timeout, or handshake budget
  (unchanged); any test that moves the floor across a hello (still just
  `TestHandler_RequireHello_BlocksUntilOptionsUpdate` and
  `TestHandler_RequireHello_InvalidUpdateDisconnects`).
- Conclusion: the property is now stated as two clauses with explicit expected
  outcomes (no-hole PASS, v2-policy FAIL), the severity framing is corrected from
  client-correctness to server-side policy/cost, the untimed-wait sub-question is
  closed as deliberate, the clock fault is demoted to a reactivatable note, and
  the config section is rewritten around the joint lookback+compaction condition.

#### Is the readable-log floor a second, independent mover that could produce a hole?

- Examined: `internal/ingest/readlog.go` guard sites referenced in
  `existing-assertions.md` (`:142` durable regression, `:144` durable beyond tip,
  `:176` floor beyond durable, `:196` non-dense window); `handler.go:355-361`;
  `internal/subscribe/replay.go:167` (cold-replay no-progress).
- Found: the readable log's floor advancing past a cursor is the *normal*
  hot→cold transition — `runSubscriberLoop` falls through to the cold reader,
  which reads segment bytes. The readable log is a hot-tail cache over durable
  data, not the only copy, so its floor moving cannot by itself remove events.
- Not found: whether a seq that is simultaneously (a) below the readable-log
  floor and (b) in the active, flushed-but-unsealed region is reachable by the
  cold reader without a manifest entry — `cold-read-bounded-work-per-batch`
  establishes the active region *is* walked (`segment.WalkActiveFS`), so it
  appears servable, but the interaction with a manifest that has no entry for the
  active index was not traced.
- Conclusion: recorded as an untagged open question. It does not change the
  property's clauses — the no-hole `Always` covers it either way — but it decides
  whether a hole is reachable at all, which changes the severity if the clause
  ever fires.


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

> **Stage-3 implementation addendum (2026-08-08).** Landed: the hello-hold mode
> in `parallel_driver_subscribe` (1-in-8 draw, own 120s budget,
> `WORKLOAD_FORCE_HELLO=1` local override): floor probed via the new
> `probeFloorOK` (floor-inactive vs. transient failure are now distinct; skips
> fall through to the menu and never count), cursor = floor + δ with
> δ ∈ {1, 2, 16, 64}, hello held across concurrent floor polls, valid empty
> `options_update` as the hello, first-delivered-seq judgment, and a
> `process_start_time_seconds` restart guard that voids the whole attempt (Q9).
> Clause 2 ships expected-RED exactly as specified; the pre-upgrade too-old 400
> is its pass arm. The mode gate also requires tip headroom
> (tip > floor + max-delta + one segment) so a post-clamp floor near the writer
> next-seq can never turn the cursor into a future seq that ResolveCursor drops
> to ModeLive — that path delivers from the re-read tip and would benignly fail
> the expected-green first-seq bound. **Deferred by coordinator decision:** the
> differential no-hole clause against a reference subscriber `R` (smallest
> retained seq >= N plus retained-kind set inclusion) — the R-starvation risk
> under Profile B recorded above is unresolved; the implemented first-seq >= N
> bound is the client-observable stand-in. **Known rework for the post-fix
> regression test:** the anti-vacuity `Sometimes` ("the lookback floor advanced
> past a held hello cursor") sits after the mode's firstSeq==0 early return.
> Once the SUT fix lands — the server re-checks the floor after the hello and
> closes the connection with the too-old signal — a held session past the floor
> delivers nothing, the mode returns on the transient arm, and the `Sometimes`
> starves. The rework must evaluate it before the first read and add a
> close-signal pass arm to the policy clause.

> **Stage-3 findings addendum (2026-08-09).** The stage-3 gate run
> (1d4d81ecde6b9e03e240740e31b70cb4-60-0) and its review produced two
> recorded findings on this property's subject; both live in roadmap.md.
> **FINDING #2 — no floor re-check after the hello.** The server checks
> the cursor against the lookback floor before the upgrade only
> (handler.go:218-248). It then waits for the hello and starts delivery
> from the stale `cursorPlan.StartSeq` (handler.go:364-367). The floor
> moves during the wait. Result: the server replays from below the
> current floor, and the client never receives the too-old signal that
> steers it to the archive path. The gate run shows 44/44
> counterexamples with this signature. Fix: re-check the floor after
> `<-helloCh`; clamp on v1; close with the too-old signal on v2.
> **FINDING #3 — no timeout on the hello wait (possible DoS).** The
> handler blocks on `<-helloCh` with no deadline (handler.go:356-362),
> and keepalive pings start only after the hello. Each pre-hello
> connection holds two goroutines and a file descriptor for as long as
> the client wants. This entry supersedes the earlier scope note that
> treated the unbounded wait as a design-note Goal and forbade
> assertions on it — the prohibition on ASSERTING a bound stands until
> the maintainer sets one, but the wait is now a recorded finding, not
> an accepted goal. Workload impact when fixes land: a server hello
> deadline shorter than the mode's 90 s hold budget will close held
> connections early; the mode must treat a pre-hello close without the
> too-old signal as transient (skip), and the hold budget should track
> the server deadline.
