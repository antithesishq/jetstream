# consumer-isolation-under-pathological-peer

> **Promoted by Q5 (2026-08-02): this is now the primary property of the #300 pair.**
> #300 is not being fixed, so the ~1 core per pathological subscriber it measured is a
> **standing property of the system**, not a transient, and the isolation question is
> live. Three things make this the primary rather than `cold-read-bounded-work-per-batch`:
> it needs **no new counter** (all `internal/subscribe` metrics are process-global with no
> per-connection label, so measurement is necessarily client-side and therefore already
> possible), it needs **no fault beyond the defaults** (the pathology is a query
> parameter), and it targets the shape production actually hit — #300's measurement was
> *10 cold subscribers*, a **mixed-population** effect, not a single-client bound.
>
> **Q8 leaves the design intact and removes one confound for free** — see "What Q8
> changed" below. **Q6 confirms the no-fourth-container decision** and moves the fault
> control plane in-process.

## Why this property exists

The central design decision on jetstream's serve path is that there is **no
per-client outbound queue** (`internal/subscribe/doc.go:5-14`). The claimed
guarantee is stated in the same paragraph:

> Backpressure is implicit: a client that reads slowly simply advances its
> cursor slowly. Nothing buffers on its behalf, so a slow reader cannot grow
> unbounded server memory.

`property-catalog.md` already establishes (via `cold-read-bounded-work-per-batch`)
that this holds for **memory** and that the unbounded resource is **CPU**. What it
does not do — and what nothing in the catalog did before this property — is ask
the *isolation* question: can one consumer's CPU consumption degrade a different
consumer's service?

Both existing interrogations of the serve path exclude the mixed population by
construction:

- `shed-subscriber-resumes-without-loss` ran "**only** clients that read every frame
  without artificial delay" (its own Invariant row). One cohort, all honest.
  **That property has since been renamed to `shed-subscriber-resumes-without-loss`
  and re-aimed by Q8** onto the drop-recovery contract, which removes its honest-cohort
  framing entirely — so it no longer even nominally touches the mixed-population question.
- `cold-read-bounded-work-per-batch` bounds *per-client* cost. It says nothing
  about what a client's cost does to a neighbour, and its `Sometimes` describes
  "many subscribers in the active-flushed region" — a uniformly pathological
  population, not a mixed one. **Q5 demoted it to `Sometimes`-only**, so the
  per-client bound it was going to supply does not exist at all now.

`sut-analysis.md` §"Failure-prone areas" item 5 files #289/#300/#299 under
"**Liveness pathologies** that accrete rather than break." That framing is what
hid the gap: read as liveness, the question is "does the system make progress";
read as isolation, the question is "whose progress, and at whose expense" — and
the production shapes were explicitly multi-consumer.

## Validated production shapes

**#300 (OPEN, maintainer-authored, mechanism verified in code).** Discriminating
primary evidence from the issue body, not its title:

> with a ~200 MB active segment and the floor frozen, 10 cold subscribers ground
> at ~1.5 s per batch (~340 events/s each), burning ~11 cores in
> `segment.walkActiveFrames` / zstd block decode while delivering almost nothing.

Mechanism confirmed in code: `segment.WalkActiveFS` takes no offset or resume
parameter, and the block cache's only call site is `decodeSealedBlock` — so the
active flushed region is re-decoded from byte 0 once per bounded batch. The
competing explanation ("the box was just busy") is ruled out by the attribution:
~11 cores *in* `walkActiveFrames`/zstd decode, with 10 subscribers, i.e. ~1 core
per subscriber, matching O(active_bytes) per batch exactly.

**#299 (CLOSED, fixed in atmos v0.2.14 + jetstream 16f9133).** Validated by
goroutine dumps with the same goroutine IDs across two dumps 90 s apart, workers
blocked 3 min → 6 min in `Verifier.lockDID`, with `reconnects_total=0` and the
relay socket still delivering ~2.4 MB/s. Its first comment supplies the link to
the serve path:

> with ingest stalled the readable-log floor freezes, which also pushes every
> reconnecting subscriber into the #300 active-region grind.

**Honest limit on that chain.** #299 documents the *precondition* for honest
clients being harmed (floor frozen → every reconnecting subscriber lands in the
grind). It does **not** record `adversarial_drops_total` incrementing, and #300's
measured ~340 events/s is ~68× above the 5 events/s drop floor, so no production
evidence of honest clients actually being *shed* exists. The shedding step is
inference from `slowdetect.go` plus those two numbers. This property therefore
asserts degradation and non-drop; it does not claim shedding was observed.

## Mechanism: the harmful neighbour is a *fast* client, not a slow one

This is the most important refinement to the suggested shape, and it is verified
from code:

- A **truly slow reader** causes the server to block in
  `conn.Write(writeCtx, ...)` under `frameWriteTimeout = 5 * time.Second`
  (`handler.go:33,549`). A blocked write consumes no CPU, and on `werr != nil`
  the loop takes a bare `return` — so a reader that stalls entirely is
  disconnected after ~5 s, long before the 60 s slow window is even judged. The
  "no per-client queue" claim genuinely protects against this client: it costs
  the server neither memory nor CPU, and it is capped at 5 s of exposure.
- A **fast reader at a deep cursor in the active-flushed region** drains every
  frame promptly and yet forces the server to re-walk and re-decompress up to the
  whole active segment per 1024-event batch. It is the CPU thief. It is also
  entirely legitimate traffic: `?cursor=N` deep replay is precisely the client
  population v2's reject-below-floor policy exists to serve
  (`doc.go:119-129`).

So the pathological consumer should be a deep `?cursor=` replayer, not a
sleeping reader.

### The detector does not stop it

With the topology's recommended `JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES`
of 8–16 MiB and a cursor set ~300k seqs back:

- `lag = 300_000 > DefaultSlowLagThreshold = 100_000` (`config.go:23`), so the
  detector classifies the peer as "far behind" **continuously**.
- Its scan rate (#300's measured ~340 events/s) is ~68× `DefaultSlowMinRate =
  5.0` (`config.go:19`), so `observe` takes the `rate >= minRate` arm, re-anchors,
  and never returns true (`slowdetect.go:66-74`).

The adversary therefore survives indefinitely while burning ~1 core, and
`~300_000 / 340 ≈ 15 minutes` of sustained grind per connection. The detector
measures *the client's own rate*, never *the cost the client imposes*, so it
cannot see this at all.

### Nothing bounds concurrency or accounts per client

Verified by reading, not assumed:

- `Tail.ReadFrom` copies `t.readLog`/`t.notify`/`t.nextSeq` under `t.mu` and
  **releases `t.mu` before delegating to the cold reader** (`tail.go:118-140`).
  So concurrent cold walks are fully parallel — consistent with #300's ~11 cores
  for 10 subscribers.
- `grep -rn "SetLimit\|semaphore\|singleflight"` over `internal/subscribe/replay.go`,
  `blockcache.go`, `encoderpool.go` returns **only** `blockcache.go:29`'s
  `sync.Mutex` guarding the LRU map. There is no admission control, no cap on
  concurrent cold walks, and no in-flight decode dedup.
- Every series in `internal/subscribe/metrics.go` is process-global. The only
  labels in the package are `compression` (none/deflate/zstd), `reason`, and
  `mode`. There is **no per-connection label anywhere**, so there is no
  server-side per-client accounting of any resource. Consequence for the
  workload: the honest cohort's delivery rate must be measured client-side. That
  is fine — the workload owns those clients — and it means this property needs
  zero SUT changes.

### The precondition is reachable with zero faults

`MaxSegmentBytes` is **not** exposed as a CLI flag or env var for `serve`: the
only segment-size knob in `jetstreamd.Options` is `BootstrapLiveMaxSegmentBytes`
(`options.go:63`, `runtime.go:94-95,373`), and the steady writer falls through to
`internal/ingest/config.go:194-195`'s `defaultMaxSegmentBytes` (256 MiB). With
the topology's 8–16 MiB readable log, the region between the last sealed segment
and the readable-log floor is naturally hundreds of MB once the run has been
going for a while — roughly 670k events at ~400 B/event. So #300's regime needs
only configuration, not an ingest stall. An ingest stall (upstream network fault)
*widens* it further and is the production shape, but it is an amplifier, not a
prerequisite.

## Measurement design, and why it must be relative

An absolute throughput bound on the honest cohort cannot distinguish three
causes: (a) Antithesis throttled the jetstream container, (b) Antithesis
throttled the workload container, (c) the pathological peer stole the CPU. This
is the same confound `cold-read-bounded-work-per-batch` already names ("a
throughput bound cannot distinguish 'throttled by Antithesis' from 'quadratic
grind'").

The design that removes it:

1. **Both measurement windows live inside one `ANTITHESIS_STOP_FAULTS(N)` quiet
   period**, after a settle interval. No platform fault differs between the two
   windows, which eliminates (a) and (b) by construction. Note that
   `ANTITHESIS_STOP_FAULTS` pauses only *platform* faults — the simulator's own
   application-protocol fault behaviour keeps running, so the run stays realistic.
   **(Q6: that behaviour is now armed by mutating the `FaultPlan` directly, by Go
   pointer, inside the merged sim+workload container. The `/_oracle/faults` HTTP
   control plane this file previously named is deleted.)**
   **Q1 adds one obligation the earlier design did not need:** node termination is now a
   *workload-implemented* fault (a DIY `anytime_` kill), and `ANTITHESIS_STOP_FAULTS`
   does not suppress the workload's own actions. The workload must therefore **refrain
   from issuing kills inside its own quiet windows**; the platform will not do it for us.
2. **The precondition is established before the quiet window.** A wide
   active-flushed region persists across the STOP_FAULTS boundary (the sealer has
   to catch up to shrink it), so a fault-created widening is still present during
   the clean measurement.
3. **Connection count and client-side goroutine count are held constant across
   the two windows.** The baseline window runs N+1 honest consumers; the test
   window runs N honest + 1 pathological, by *switching one client's mode* at the
   window boundary rather than adding a client. Otherwise the test window has one
   more client contending for the workload container's CPU and the comparison is
   systematically biased toward a false positive.
4. **The pathological client is deliberately cheap client-side**: drain frames
   and count bytes, never JSON-decode. It then consumes strictly less
   workload-container CPU than the honest client it replaced, so any degradation
   in the honest cohort is server-side by construction.
5. **Windows the workload cannot vouch for are discarded, not asserted.** The
   client self-times its loop; a window containing an unexplained wall-clock gap
   in the workload's own scheduler is thrown away.

The absolute cross-check becomes available for free once both windows are quiet:
honest live-tail consumers should each receive approximately the simulator's
configured commits/sec. That is useful for *choosing* α; the paired relative
bound remains the assertion because it survives machine-speed variation.

## Intra-cohort spread as a second, cheaper signal

All honest consumers are honest by construction and live-tailing, so the newest
seq any of them has received is a good estimate of the tip. `spread = max_i(seq_i)
- min_i(seq_i)` over the honest cohort is then computable with no ground truth,
no `/metrics`, and no SUT change. Two things it buys:

- It detects the case where *one* honest consumer falls behind while its peers do
  not — intra-cohort isolation failure, which the aggregate rate hides.
- Crossing `DefaultSlowLagThreshold` (100k) is the necessary first step to being
  shed by the detector, so bounding the spread is the early-warning form of the
  non-drop clause and strictly stronger than it.

Limitation, stated honestly: if *every* honest consumer slows uniformly, the
spread stays near zero. That is why the paired relative-rate clause is the
primary assertion and the spread clause is a complement.

## What Q8 changed (and, mostly, did not)

**The design survives unmodified, and gains one thing for free.** Q8 establishes that
shedding a slow client is *intentional server protection*, and that Antithesis will
legitimately make our own clients slow via packet-delay faults — which would poison any
"no honest client is dropped" assertion measured while faults are running. This property
was already immune: its measurement runs in **paired windows inside one
`ANTITHESIS_STOP_FAULTS` quiet period**, chosen originally to remove the *throttling*
confound, and the same choice removes the *packet-delay* confound at no cost.

**But clause (a) must be explicitly scoped, and its wording tightened:**

> `Always("inside the quiet window, no honest consumer's connection was closed by the
> server while it was reading every frame promptly")`

Outside the quiet window, an honest consumer being shed is **expected behaviour**, not a
violation. Q8 also verifies the detector is more forgiving than this file assumed — it
requires far-behind **and** sub-5-events/s **continuously for a full 60 s window**, with
any caught-up-or-fast batch resetting the streak (`slowdetect.go:11-17`) — so a shed
inside a fault-free window really is attributable to the peer, which is what makes clause
(a) sound at all.

**Attribution caveat carried over from Q8:** the drop is a bare `return` with **no close
frame and no reason** (`handler.go:568-572`), so an honest client cannot itself tell a
shed from a network drop. Inside a quiet window there are no platform network faults, so
the inference holds; outside one it does not. And the corroborating counter
(`jetstream_subscribe_adversarial_drops_total`) is process-global and unlabeled, so it
cannot say *which* client was shed. This is why clause (a) is detected **per connection,
client-side** and must not share an assertion message with
`shed-subscriber-resumes-without-loss`.

**Harness rule this property must obey (Q8, global):** every workload client — including
the honest cohort here — **must treat an unexplained disconnect as routine and reconnect
from its last seq.** An honest consumer that gives up on a shed would silently shrink the
cohort mid-window and bias the paired comparison. The reconnect itself must be counted:
a window in which an honest client reconnected is still assertable for clause (b) (rates
are measured over the merged stream) but its clause-(a) verdict is already determined.

**The CPU half of Q8's question stays open in a weaker sense.** Nothing bounds per-client
CPU, so this property still tests an **unclaimed** guarantee — but with #300 unfixed (Q5),
that is a *live condition worth measuring* regardless of whether it is later called a
defect. See "Is it even a defect?" below, which is amended accordingly.

## What goes wrong if the property is violated

The population harmed is exactly the population the endpoint exists for. An
AppView live-tailing `/subscribe-v2` sees its delivery rate collapse because an
unrelated consumer opened a legitimate deep-replay connection. If the honest
consumer's lag then crosses 100k while its scan rate falls below 5/s **and stays
there continuously for 60 s**, the *honest* client is dropped, reconnects, lands in the
same region, and grinds again — a self-amplifying reconnect loop triggered by a neighbour
rather than by the server's own slowness. Because the drop is a bare `return` from
`runSubscriberLoop`, the victim cannot distinguish it from a network fault, and the
operator's only signal is a global counter with no per-client attribution.

**Cross-link:** the *recovery* half of that loop — does the shed client resume without
loss? — is now `shed-subscriber-resumes-without-loss`'s subject. This property owns the
question of whether the shed should have happened at all.

There is no mitigation available to an operator today: there is no per-client CPU
accounting, no cap on concurrent cold walks, no admission control on deep
cursors, and no metric that names the offending connection.

## Is it even a defect?

This is the property's central unknown and it must not be papered over. A
single-process server sharing one CPU pool is *expected* to slow under load; the
docs bound only memory, never CPU. So the property tests an **unclaimed**
guarantee. What makes it worth testing anyway is that the cost is superlinear in
the active file size and unbounded per client, with no accounting anywhere.

**Amended 2026-08-02 (Q8).** This was previously batched with
`shed-subscriber-resumes-without-loss`'s "is dropping a client for server-side slowness
intended?" as one maintainer ask. **That half is now answered — yes, intentionally** — and
the two questions have come apart rather than resolving together:

- The *shedding* question is closed. Shedding is deliberate protection, so nothing here
  should treat a drop as prima facie evidence of a defect.
- The *CPU-isolation* question is **not** closed, and Q8 explicitly leaves it open "in the
  weaker sense": nothing bounds per-client CPU, and this property tests an unclaimed
  guarantee. Q8's own conclusion is that with #300 unfixed it is "a live condition worth
  measuring regardless of whether it is later called a defect."

So: α remains a **policy choice, not a derived constant**, and the prose must claim only
what is measured. The honest framing of a red run is "one consumer's legitimate query
degraded another's service by more than α, with no accounting anywhere in the system to
attribute it" — a finding worth filing, phrased as a measurement rather than as a contract
violation.

## Topology consequence (confirmed by Q6)

`deployment-topology.md` §"Why three" reasons only about which services must be
*separable by faults*. It does not consider whether a pathological consumer needs
its own container. The recommendation was **no fourth container**: the pathology is
produced by a query parameter, not by a fault, so the constraint that forced the other
three apart does not apply — and putting the adversary in a fault domain would let
Antithesis throttle, hang, or partition the one variable the measurement needs held
constant.

**Q6 adopts exactly this**, and places both cohorts concretely: the **thin client-driver
container** holds *both* the honest cohort and the pathological peer — "the adversary must
be a controlled variable, not its own fault domain." Two further consequences of the Q6
topology that this property must respect:

- The thin client is **reader-only and unprivileged**: it knows only what the server
  advertised, and asserts relative / self-consistency claims. That is exactly the shape of
  this property (paired relative rates, intra-cohort spread) — it needs no world ground
  truth, so it sits correctly on the unprivileged side.
- The thin client is **freely faultable, including killable**. A kill of the client
  container mid-window destroys the measurement. Since the two windows must be comparable,
  a window spanning a client-container kill has to be **discarded, not asserted** — which
  is the same discipline point 5 of the measurement design already applies to unexplained
  scheduler gaps. Extend that rule to cover container restarts.

**Q2 note:** the SDK is now approved behind an `internal/dst` wrapper, so SUT-side
assertions are available. This property still needs **none** — and that remains a virtue,
not an oversight. Per-connection CPU accounting would require new labeled series in
`internal/subscribe`, which is a product change, not an assertion; the client-side
measurement is what an operator could also do, and its absence server-side *is* part of
the finding.

### Investigation Log

#### Do concurrent cold reads serialize on a shared lock, or run in parallel with no cap?

- Examined: `internal/subscribe/tail.go` (`ReadFrom`, lines 118-140), `replay.go`
  (`WalkFromCursor`, `walkActiveRegion`), `blockcache.go`, `encoderpool.go`;
  `grep -rn "SetLimit|semaphore|Semaphore|GOMAXPROCS|singleflight"` across those files.
- Found: `ReadFrom` takes `t.mu` only to snapshot `readLog`/`notify`/`nextSeq`
  and releases it before the read, so cold walks are fully concurrent. The only
  lock found on the cold path is `blockcache.go:29`'s `sync.Mutex` around the LRU
  map. No limiter, no semaphore, no in-flight decode dedup.
- Not found: any per-connection resource accounting, and any cap on the number of
  simultaneous cold walks.
- Conclusion: parallel and uncapped, consistent with #300's "~11 cores" for 10
  subscribers. The isolation failure mode is CPU contention, not lock
  contention — which matters, because lock contention would have been visible as
  a latency plateau rather than as CPU starvation.

#### Which pathological client shape actually harms neighbours — a slow reader or a fast deep-cursor reader?

- Examined: `handler.go:31-33` (`frameWriteTimeout`), `handler.go:540-556` (the
  write + bare `return` on error), `slowdetect.go:43-76`, `config.go:9-24`,
  `internal/subscribe/doc.go:5-14`.
- Found: a stalled reader blocks the server in a write bounded at 5 s and is then
  disconnected, consuming no CPU. A fast deep-cursor reader drains promptly and
  forces the O(active_bytes) walk per batch. The detector's arithmetic
  (lag 300k > 100k threshold; ~340 ev/s ≫ 5 ev/s floor) shows the fast reader is
  permanently classified far-behind and permanently *not* dropped.
- Not found: any code path that bounds the total work a single connection can
  cause the server to perform.
- Conclusion: the pathological consumer must be a fast deep-`?cursor=` replayer.
  The suggested "deliberately slow reader" arm is a dead end and is dropped from
  the property; the reason is recorded above so it is not re-proposed.

#### Is the #300 regime reachable in the harness without an ingest stall?

- Examined: `cmd/jetstream/main.go` flag list, `internal/jetstreamd/options.go`,
  `internal/jetstreamd/runtime.go:94-95,373`, `internal/ingest/config.go:194-195`,
  `deployment-topology.md` §Sizing.
- Found: `MaxSegmentBytes` has no CLI flag or env var for `serve`; only
  `BootstrapLiveMaxSegmentBytes` is plumbed. The steady writer therefore uses the
  256 MiB default. Combined with the recommended 8–16 MiB readable log, the
  active-flushed-below-floor region grows to hundreds of MB naturally.
- Not found: any way to shrink the active segment from outside the binary, so the
  harness cannot tune the region's width downward as a control.
- Conclusion: the precondition is config-reachable with zero faults, which makes
  this a day-1 property. Faults (upstream network stall) remain the production
  shape and widen the region further, but are amplifiers rather than
  prerequisites.

#### Can the honest cohort's delivery rate be measured server-side?

- Examined: all of `internal/subscribe/metrics.go`, including the label sets on
  `Subscribers`, `EventsSent`, `BytesSent`, `CursorRequests`, `HotReads`,
  `ColdReads`, `AdversarialDrops`.
- Found: every series is process-global; the only labels in the package are
  `compression`, `reason`, and `mode`. `hot_reads_total`/`cold_reads_total` are
  bare counters shared by all connections, so the pathological peer's cold reads
  are indistinguishable from an honest client's.
- Not found: any per-connection or per-cohort label, and any metric that
  attributes CPU or decompressed bytes to a connection.
- Conclusion: measurement must be client-side. This is a benefit for day-1
  implementability (no SUT change, no SDK in the SUT) and simultaneously the
  reason the *operator* has no way to diagnose this in production — worth saying
  in the finding, not just in the harness design. **Q5 makes this the reason this
  property, not `cold-read-bounded-work-per-batch`, is the primary of the pair:
  the sibling's `Always` needs a counter that does not exist and is not coming,
  while this property's measurement is complete today.**

#### Does Q8's "shedding is intentional" reasoning break clause (a)? (Q8)

- Examined: Q8's resolution (intentional server protection; Antithesis will make our
  clients slow; `shed-subscriber-resumes-without-loss` re-aimed); `internal/subscribe/slowdetect.go:11-17`
  (the type doc comment stating the conjunction and the reset rule) and `:5-9` (config
  fields, injectable `now`); `internal/subscribe/handler.go:559-573` (the observe call
  site and the drop's bare `return`); `internal/subscribe/config.go:13-23` (60 s / 5.0 /
  100,000); this file's measurement design, points 1–5.
- Competing reading named before looking: "if shedding is intended and our clients will be
  shed, clause (a) is the same guaranteed false positive that killed the sibling
  property's `Always`, so it must be deleted here too."
- Found (discriminating): the two properties differ in **where** the assertion is
  evaluated, and that is decisive. The sibling asserted a global counter across the whole
  run, including fault windows; clause (a) is evaluated **only inside a
  `ANTITHESIS_STOP_FAULTS` quiet window**, where no platform packet-delay or throttle is
  active. Q8's false-positive mechanism is "Antithesis made our client slow" — which by
  construction cannot happen there.
- Found (strengthening): the detector requires the bad condition **continuously for a full
  60 s** with any caught-up-or-fast batch re-anchoring the streak. So even a brief
  scheduling hiccup inside the quiet window cannot trip it, which further tightens the
  attribution to sustained peer-induced starvation.
- Found (a real constraint the earlier design missed): Q8's harness rule that all clients
  reconnect on unexplained disconnect interacts with clause (a). A shed honest client that
  reconnects mid-window changes the cohort composition. Recorded above: the clause-(a)
  verdict for that window is already determined, and clause (b) must be computed over the
  merged stream.
- Not found: any per-connection close signal that would let an honest client self-attribute
  a shed — confirming the bare `return` at `handler.go:568-572` and the unlabeled counter
  are the whole observability surface, which is why detection is per-connection and
  client-side.
- Conclusion: clause (a) survives, **explicitly scoped to the quiet window**, with wording
  corrected above. The unscoped form would indeed have been a false positive; the scoping
  was already present in the design for an unrelated reason and now carries a second
  load.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
