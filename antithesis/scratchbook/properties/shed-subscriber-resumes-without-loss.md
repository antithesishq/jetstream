# shed-subscriber-resumes-without-loss

> **Renamed 2026-08-02 (Q8). Old slug: `no-false-adversarial-slow-drop`** (old filename
> `properties/no-false-adversarial-slow-drop.md`). The old name described an assertion that
> is now known to be a **guaranteed false positive**, so keeping it would have been the
> stalest claim in this file. References to the old slug still exist in
> `property-catalog.md`, `property-relationships.md`, `sut-analysis.md`,
> `evaluation/*.md`, `open-questions.md`, and
> `properties/hello-gated-cursor-never-resumes-below-floor.md`; they need the rename
> propagated.
>
> **Re-aimed, not deleted.** The property is now the **recovery contract**:
>
> > A subscriber dropped by the adversarial-rate detector reconnects and resumes with no
> > loss and no duplication beyond at-least-once.
>
> Q1 additionally removes the clock arm entirely, so this file no longer has two arms.

## Why the original assertion had to go (Q8)

The original property was `Always(no honest client is dropped)`, backed in the catalog by
`Always(jetstream_subscribe_adversarial_drops_total == 0)` under a well-behaved workload.
**Under this environment that is a guaranteed false positive.** Two independent reasons,
both from Q8:

1. **Shedding is intentional server protection.** A dedicated `slowDetector` type
   (`internal/subscribe/slowdetect.go`), a metric named `adversarial_drops_total`, and a
   documented trigger condition are not an accident. Asserting the counter stays at zero
   asserts that a deliberate protection never engages.
2. **Antithesis will make our own clients slow.** Packet-delay and congestion faults are in
   the default set (Q1). Our workload clients will legitimately become slow clients and
   will legitimately be shed. An `Always` that our clients are never shed is an assertion
   about the fault injector, not about jetstream.

## The detector is more forgiving than this file previously assumed

Verified against the source, and the doc comment states the contract verbatim
(`internal/subscribe/slowdetect.go:11-17`):

> "A drop requires BOTH far-behind AND below-floor-rate, sustained continuously for the
> full window. Any batch where the client is caught up (`lag <= lagThreshold`) OR advancing
> at/above `minRate` resets the bad-streak anchor."

With the pinned defaults (`internal/subscribe/config.go:13-23`): window **60 s**, `minRate`
**5.0 events/s**, `lagThreshold` **100,000** (no CLI flag —
`internal/jetstreamd/runtime.go:285-296` sets `SlowWindow` and `SlowMinRate` but not
`SlowLagThreshold`, so it is pinned at the package default).

**Consequence: transient packet delay will not trip it.** Only *sustained* congestion —
a full continuous 60 s of both conditions — will. That is what makes the re-aimed property
Antithesis-shaped rather than noise-driven: the drop happens only under sustained real
degradation, so when it happens it is a genuine event worth asserting recovery against.

`slowConfig.now` is injectable (`slowdetect.go:9`), and four existing tests drive it.

## The clock arm is dropped (Q1)

**Superseded, kept for the record.** This file previously carried a second, independent
trigger: a single **forward** clock jump larger than the 60 s window, landing while a
client is legitimately far behind, makes `elapsed` exceed the window instantly with almost
no `pos` progress, so `rate` collapses and the client is dropped on the next batch with no
sustained bad behaviour. The mechanism is real — the streak judgement is wall-clock with
no monotonic backstop.

It is nonetheless **out of scope**, for two reasons that agree:

- **Q1 punted clock faults.** They are not available on the tenant.
- **Evaluation had already reached the same place independently.** `slowdetect.go:9` has an
  injectable `now` already driven by four tests, so this arm is **deterministic unit-test
  territory** — a table test setting `now` is a strictly better instrument than a
  distributed fault injector would have been. Losing it costs nothing.

Reactivatable if clock faults are ever enabled, but it should be a unit test regardless.

## The recovery contract, and the machinery it rests on

Verified in `internal/client/live.go`, which is what the workload's clients will use:

- **Reconnect loop with bounded exponential backoff** (`:198-243`). A bare disconnect is a
  recoverable read failure: the loop reports it, sleeps `backoff`, and reconnects. The
  backoff resets after a connection that delivered (`:229-234`).
- **Resume anchored at `lastSeq`, not at the tip** (`:365-374`). The comment states the
  stakes: "`subscribeURL` is rebuilt on every reconnect, so anchoring at `lastSeq` is what
  keeps a stream from re-anchoring at the reconnect-time tip and silently dropping events
  produced while disconnected."
- **At-least-once dedup on the merged stream** (`:293-301`): `if ev.Seq <= c.lastSeq {
  continue }`. Cursors are inclusive, so the resume re-delivers `lastSeq` itself and dedup
  drops it — the overlap is by design.
- **One terminal case that is *not* a reconnect** (`:408-419`): `errLiveCursorTooOld`. A
  `/subscribe-v2` seq cursor below the lookback floor gets a pre-upgrade **HTTP 400**, and
  the client deliberately does **not** reconnect-loop on it — "the cursor will not become
  valid by retrying" — but returns it so the engine **re-backfills** from the last durably
  processed seq (`:134`).

So the assertion is over the **merged stream across reconnects**, not over one connection:

- `Always("across the shed subscriber's merged reconnecting stream, every seq the server
  held in the requested range was delivered at least once")` — no loss.
- `Always("no seq was delivered twice after dedup at the client's `lastSeq` floor")` — no
  duplication beyond at-least-once. Note this is a statement about the *client's* contract
  being sufficient, not about the server deduping.
- `Sometimes("a subscriber was shed by the adversarial-rate detector and subsequently
  resumed")` — mandatory anti-vacuity. Without it a green `Always` means only that nobody
  was ever dropped, which under a short or gentle run is the likely outcome.

**Cannot false-positive**, which was the original property's fatal flaw: being shed is now
a *precondition* of the assertion rather than its violation.

## The real observability gap (Q8) — worth raising as a product fix

The drop is a bare `return` at `internal/subscribe/handler.go:568-572`:

```go
if slowDetector.observe(cursor, lag) {
    deps.Metrics.incAdversarialDrops()
    logger.Warn("dropped adversarially slow subscriber", "cursor", cursor, "lag", lag)
    return
}
```

Server-side there is a counter and a log line. **Client-side there is nothing** — no close
frame, no reason. So a client cannot distinguish "the server shed me" from "the network
dropped me," which means our workload cannot classify its own disconnects.

**The fix is already sitting in the same file.** `truncateCloseReason`
(`handler.go:576-598`) is the *very next function*, and its doc comment says it exists to
fit "a reason string into the 123-byte limit imposed on websocket close-frame reason text
(RFC 6455 §5.5.1)". It is already used for the parse-error path at `handler.go:400`
(`conn.Close(websocket.StatusPolicyViolation, truncateCloseReason(err.Error()))`). Closing
the shed subscriber with a reason is a one-line change against machinery that exists for
exactly this purpose.

*(Correction to Q8's wording: it says `truncateCloseReason` is "two functions below"; it is
the immediately following function.)*

**Until that ships, attribution is best-effort:** correlate with
`jetstream_subscribe_adversarial_drops_total` (`internal/subscribe/metrics.go:139`,
incremented at `handler.go:569`), which is **process-global and unlabeled**. That means the
workload can attribute a drop only if **one client at a time** is a plausible candidate.
Design the run accordingly.

## Harness rule this imposes on every other property (Q8)

> **Every workload client must treat an unexplained disconnect as routine and reconnect
> from its last seq. Any property asserting on delivery continuity must be written against
> the *reconnecting* client's merged stream, not against a single connection.**

This is not local to this property — it is a global constraint. It bites hardest on
`consumer-isolation-under-pathological-peer` (whose honest cohort must keep reading across
a shed) and on `subscriber-seq-content-stable-across-restart` (whose `seq → payload-hash`
map must survive reconnects, not just restarts).

## Why the server may still be the bottleneck: issue #300 (OPEN)

Retained because it is what makes the drop *reachable at all*, and Q5 confirms **#300 is
not being fixed soon**, so the mechanism stays live for the campaign.

`walkActiveRegion` (`internal/subscribe/replay.go:220-285`) reads the active segment via
`segment.WalkActiveFS`, which **linearly decodes the file from byte 0 on every call** —
there is no footer/block index on an unsealed file. `ColdReader.Read`
(`replay.go:414-454`) calls it once per bounded batch. So a subscriber whose cursor sits in
the active flushed region costs O(active_bytes) of zstd decompression per batch.

Measured, from #300 (cpu2-pop3 2026-07-10, while ingest was wedged by #299): with a
~200 MB active segment and the readable-log floor frozen, **10 cold subscribers ground at
~1.5 s per batch (~340 events/s each), burning ~11 cores**.

340 events/s is ~68× above the 5/s floor, so #300 alone did not trip the detector.
**Antithesis CPU throttling closes that margin**, and the detector is blind to the cause
because it measures the client's cursor progress and never the cost the client imposes.
That is the intended route to reaching the shed: throttle until an honest deep-replay
client sustains <5 events/s for 60 s while >100k behind.

## What goes wrong if violated

If recovery does not work, a shed client silently loses the range between its last
delivered seq and wherever it lands on reconnect. The population affected is exactly the
one v2's reject-below-floor policy exists to serve: a backfilling client
(`docs/README.md` §5.1). And because the drop carries no reason, the client has no way to
know it was shed rather than partitioned — so a silently-lossy resume looks like an
ordinary network blip in every log the operator has.

The self-amplifying loop the original property described still applies as *context*: the
client reconnects, lands in the same active-flushed region, grinds again, and is shed
again — cost paid by the server, precisely when the server is already degraded. The
difference is that this is now the **expected** behaviour the property measures recovery
across, not the violation it reports.

## Timing window

- The bad streak must be **continuous for 60 s** at default settings, so the fault window
  has to be ≥ ~1 minute of sustained server slowness — well inside Antithesis's
  node-throttle and node-hang durations. Shrinking `--subscribe-slow-window` in the harness
  makes it reachable in seconds, and is probably necessary for a run of realistic length.
- The client must be `lag > 100,000` events, which requires either a deep `?cursor=` replay
  or a widened active-flushed region. Both are arrangeable: high simulator traffic plus a
  subscriber connecting with an old cursor. `SlowLagThreshold` has no flag, so this cannot
  be tuned down.
- After the shed, the recovery window must be long enough for backoff plus a full resume
  through the same expensive region — which under #300 can be minutes.

## Open questions

- **Under Q17 Profile B, does the shed subscriber's resume take the reconnect path or the
  re-backfill path?** This is now the property's sharpest unknown, and the two arms are
  different contracts. A shed subscriber is *by definition* >100k behind. Profile B runs
  `JETSTREAM_CURSOR_LOOKBACK=45s` with `JETSTREAM_COMPACTION_INTERVAL≈20s`, so the floor
  advances every pass — meaning the shed client's `lastSeq` is very likely **below the
  floor** by the time it reconnects. It then gets the `errLiveCursorTooOld` 400
  (`live.go:408-419`) and re-backfills rather than resuming. Both outcomes should satisfy
  "no loss," but they exercise entirely different code, and only the reconnect arm tests
  the resume machinery this property is named for. **Under Profile A (36 h lookback, floor
  never advances during a run) the reconnect arm is the one that fires.** Recommendation:
  make the reconnect arm a Profile A property and treat the re-backfill arm as a separate
  Profile B `Sometimes`. `(newly raised)`
- **Can attribution survive more than one shed client?** The counter is process-global and
  unlabeled, and until a close reason ships there is no per-connection signal. If the run
  needs several clients in the far-behind regime simultaneously (which
  `consumer-isolation-under-pathological-peer` does), attribution degrades to "someone was
  shed." Options: serialise the shed-inducing conditions, or ship the close reason first.
- **Is `SlowLagThreshold`'s absence from the CLI deliberate?** `(partial: confirmed
  `runtime.go:285-296` does not set it and no flag exists, so it is pinned at 100,000;
  intent unknown)`. It decides *who is even a candidate*, so the harness cannot lower the
  precondition without a code change — the only lever is traffic volume.
- **Does the shed leave any server-side state that a fast reconnect trips over?** The drop
  is a bare `return` from `runSubscriberLoop`; the deferred websocket teardown and registry
  removal decide what the reconnect sees. If a reconnect can land before the registry
  entry is reaped, the client-drain accounting and `Tail.Shutdown`'s closer fan-out could
  see a stale entry. Not traced. `(newly raised, not investigated)`

**Removed as answered:** "Is dropping a client for server-side slowness intended?" (Q8 —
yes, intentional server protection; the property is re-aimed at recovery), "Does #300's
per-batch rescan interact with the block cache?" (confirmed sealed-blocks-only at
`replay.go:295-311`, and Q5 confirms #300 is not being fixed, so the arm is stable), and
"What does the client observe on a drop — a close frame or an abrupt EOF?" (**answered: an
abrupt EOF**, verified at `handler.go:568-572`; recorded above as a product finding rather
than an open question).

### Investigation Log

#### Can the slow detector fire on server-side slowness rather than client-side?

- Examined: `internal/subscribe/slowdetect.go` (all), `internal/subscribe/handler.go:413-575`
  (`runSubscriberLoop`), `internal/subscribe/config.go:13-60`,
  `internal/jetstreamd/runtime.go:279-300`, `cmd/jetstream/main.go:328-360`,
  `internal/subscribe/replay.go:220-285,414-454`, `internal/subscribe/metrics.go:139`,
  issue #300 (open, with measured numbers), `internal/subscribe/doc.go:36-41`.
- Found: `observe(cursor, lag)` receives only the subscriber's cursor position. There is no
  term for how long `Tail.ReadFrom` itself took, no distinction between a hot read and a
  cold read, and no exemption while the cold path is active. The measured rate is therefore
  `min(client speed, server speed)` attributed entirely to the client.
- Found: the loop's read is bounded by `pingInterval` (`handler.go:458`), so a slow cold read
  surfaces as `context.DeadlineExceeded` → `continue` *without* calling `observe`. That
  partially mitigates the worst case: a batch that takes longer than `pingInterval` does not
  feed a zero-progress sample. But a batch that completes in, say, 1.5 s (#300's measured
  figure) does feed a low-progress sample.
- Found: `slowConfig.now` is `time.Now` with no monotonic-clock guard, so the streak
  judgement is wall-clock-sensitive.
- Not found: any test named for this case. `slowdetect_test.go` exists; I did not read it, so
  whether it covers a server-slow scenario is unverified.
- Conclusion: the mechanism is real. **Amended by Q8:** this is not a defect — it is
  intentional server protection, and the fact that the rate is `min(client, server)` is the
  cost the team accepted. The property therefore does not assert on *whether* the drop
  happens; it asserts on what happens *after*.

#### Is the detector's "sustained" guarantee real, and does the drop carry a reason? (Q8)

- Examined: `internal/subscribe/slowdetect.go:1-40` (config fields and the type doc
  comment); `internal/subscribe/handler.go:559-573` (the observe call site and the drop);
  `handler.go:576-598` (`truncateCloseReason` and its RFC 6455 §5.5.1 doc comment);
  `handler.go:400` (the existing close-with-reason call site);
  `internal/subscribe/config.go:13-23` (defaults).
- Competing reading named before looking: "the detector is a naive rate check, so ordinary
  packet delay will shed honest clients constantly and the recovery property will be
  swamped by noise."
- Found (discriminating): it is not naive. The doc comment at `:11-17` states the
  conjunction and the reset rule explicitly — a drop requires far-behind **and**
  below-floor-rate **sustained continuously for the full window**, and *any* batch that is
  caught up or at/above `minRate` re-anchors the streak. With a 60 s window that means a
  transient delay cannot trip it; only sustained degradation can. So the shed is a rare,
  meaningful event, which is what makes it a sound `Sometimes` precondition.
- Found (the gap): the drop path increments the counter and logs server-side, then takes a
  bare `return` — **no `conn.Close` with a status or reason**. The client sees an abrupt
  teardown. This closes the old `(not investigated)` question with a definite answer.
- Found: the remedy is already present and already used. `truncateCloseReason` is the next
  function in the same file and is called at `:400` for the parse-error path, so the
  precedent, the helper, and the 123-byte-limit handling all exist.
- Not found: any other signal a client could use to attribute the disconnect — no header,
  no trailing frame, no distinguishable close code. Confirms the counter is the only
  correlate and that it is unlabeled.
- Conclusion: the re-aimed property is sound and cannot false-positive, but its
  *attribution* is weak until a close reason ships. Recommend the close-frame fix as a
  small product improvement; design the run for one shed candidate at a time in the
  meantime.

#### Does the bundled client actually implement the recovery contract being asserted? (Q8)

- Examined: `internal/client/live.go:196-243` (the reconnect loop, backoff bounds and
  reset), `:255-305` (delivery and the `ev.Seq <= c.lastSeq` dedup at `:297`),
  `:355-380` (`subscribeURL` and the `seenAny`/`lastSeq` cursor choice at `:373-374`),
  `:117-135` (`lastSeq`/`seenAny` semantics), `:165-179` (`dedupFloor` seeding),
  `:408-419` (`errLiveCursorTooOld`).
- Competing explanation named before looking: "the client re-anchors at the tip on
  reconnect, so the property is asserting a contract the client does not implement and
  will fail for client reasons."
- Found (discriminating): the opposite. The cursor is explicitly anchored at `lastSeq` once
  anything has been delivered, and the comment at `:366-369` names tip-re-anchoring as the
  exact hazard it exists to prevent. Dedup is at the client's `lastSeq` floor, and the
  inclusive-cursor overlap is documented as deliberate at-least-once behaviour.
- Found (a distinction the property must respect): `errLiveCursorTooOld` is **terminal by
  design** and routes to re-backfill rather than reconnect. That is a *different* recovery
  path with a different assertion, and under Q17's Profile B it is the likelier one. Raised
  as the property's first open question.
- Not found: any client-side handling that distinguishes a shed from a network drop — which
  is the client-side confirmation of the server-side gap above.
- Conclusion: the machinery exists and the contract is implementable as written. The
  property's risk is not "the client cannot resume" but "the run reaches the re-backfill
  path instead of the resume path," which is a profile-selection question rather than a
  correctness one.
