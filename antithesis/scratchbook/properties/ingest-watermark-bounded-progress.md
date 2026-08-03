# ingest-watermark-bounded-progress

## What led here

Two sources, both primary:

1. `specs/notes/2026-06-20-oracle-report.md` §8.6 asks for exactly this contract:
   "Generalize the existing 'watermark advanced' check (`harness_test.go:266`) into an
   explicit contract: under a bounded recoverable fault set, the archive *must* advance
   its watermark within a deadline — so a stuck-but-not-corrupt regression fails loud
   instead of hanging to a test timeout." Today there is no such deadline anywhere; the
   oracle's only protection is the package-wide `go test -timeout`.

2. Issue **#299** (closed, fixed in atmos v0.2.14 + jetstream 16f9133) is the production
   instance of the missing contract. Validated against the competing explanation
   ("relay-side outage / reporter's environment") and ruled out by discriminating
   evidence in the issue thread:
   - `jetstream_livestream_events_received_total` frozen 30+ min on BOTH instances with
     `reconnects_total=0` **and the relay TCP socket still ESTAB delivering ~2.4 MB/s**.
     Bytes arriving that never become events is local, not upstream.
   - Goroutine dumps (`/data/jcalabro/comptest/wedge-2026-07-10/`): 4 atmos
     `Verifier.worker → runResyncJob → resync → repo.LoadFromCAR` goroutines parked in
     `http2.(*pipe).Read` under `jttp.guardedBody.Read`, and 4 `VerifyCommit` workers
     blocked in `Verifier.lockDID` (atmos `sync/verifier.go:1154`) behind them — same
     goroutine IDs across two dumps 90s apart, block duration growing 3 min → 6 min.
   - Root cause quantified: the four trigger DIDs all resolve to `pds1.podping.at`;
     `getRepo` for one of them delivered 261 MB in 350 s at ~750 KB/s and was still going.
     The per-DID lock was held for the whole download.
   - One recurrence lasted **10h34m** and *self-recovered* when the socket finally died,
     then replayed 10.5h of backlog in ~24 min — which is why it reads like an upstream
     blip unless you know the signature. That catch-up burst cost ~11,700 permanent
     verify-queue drops.

The fix bounds the fetch (`VerifierOptions.ResyncTimeout`, default 5 min) and splits the
lock. **The issue's own "Definition of done" is only half met**: the closing comment
records the residual — "the freshness metric (#215) exists and tracked both outages
perfectly, but no Grafana alert has been created on it yet — that detection gap is what
turned a 5-minute problem into a 10-hour one, twice."

So: the mechanism is patched, the *contract* is unwritten and untested. A regression in
atmos (or a new lock/queue/backpressure seam in jetstream) reproduces it silently.

## Code involved

- `internal/ingest/live/consumer.go:493-506` — `Run`'s `for batch, err := range client.Events(ctx)`
  loop. This is the single-producer pump; if atmos's iterator stops yielding, the loop
  simply parks forever. There is no watchdog, no deadline, no self-healing reconnect.
- `internal/ingest/live/consumer.go:532-571` — `noteStreamError`. The `*streaming.DropError`
  arm at :559 is what fires during the pre-wedge phase (verify queue overflow). Once the
  wedge is complete nothing flows at all, so **even the drop warnings stop** — the
  "warnings stopping is the wedge moment" observation in #299.
- `internal/ingest/live/consumer.go:677` — `OnUpstreamEventSeen` fires only when
  `evt.Resync == streaming.ResyncNone && len(segEvts) > 0`. This is the *only* feed for
  `jetstream_livestream_last_seen_upstream_event_timestamp_seconds`.
- `internal/ingest/orchestrator/steady.go:102-139` — the steady-state errgroup: live
  consumer, compactor, failed-repo retry. A wedged consumer goroutine does not error, so
  `g.Wait()` blocks and the process stays "healthy" from every listener's point of view.
- `internal/ingest/writer.go:711` `NextSeq()` and `internal/ingest/readlog.go:221` `TipSeq()`
  are the in-process watermarks; `internal/subscribe/tail.go:180` `Tip()` exposes them to
  the serve path.

## Observable signals a workload can use

Externally visible without any new instrumentation:

| Signal | Where | Notes |
|---|---|---|
| `jetstream_ingest_next_seq` (writer `setNextSeq`) | `/metrics` | debug listener only |
| `jetstream_livestream_events_received_total` | `/metrics` | the #299 freeze signal |
| `jetstream_livestream_upstream_cursor` | `/metrics` | persisted relay cursor |
| `jetstream_livestream_last_seen_upstream_event_timestamp_seconds` | `/metrics` | freshness |
| `/subscribe-v2` live tip advancing | public listener | `seq` field per frame |
| `/status` HTML `Last upstream event` | public listener | HTML only, no JSON |

**Harness requirement:** `/metrics` lives on the debug listener, which is **off by
default** since #281. The Antithesis compose must set `JETSTREAM_DEBUG_ADDR=:6060`, or the
workload is reduced to `/subscribe-v2` tip-watching. `docs/README.md` §7.1 states this
explicitly ("fresh production deploys have no metrics, health, readiness, or pprof
endpoint until the operator explicitly enables the operator port"). **Q6 confirms this
requirement survives the topology merge** — the merged sim+workload container polls
`/metrics`, and `JETSTREAM_DEBUG_ADDR` remains a hard prerequisite.

## Second conjunct, added by Q14: a fresh subscriber can connect and receive

Q14 folds the block-cache single-flight wedge
(`internal/subscribe/blockcache.go:113-141`) into an **`Always` liveness check** rather
than a bespoke assertion, because that wedge is only observable through its symptom. The
agreed form is two conjuncts under one property:

> While the relay is delivering, (a) the durable watermark advances **and** (b) a fresh
> subscriber can connect and receive its first event within a bound.

Conjunct (a) is this property as originally written. **Conjunct (b) is new and this file
is its home** — it is the same "is ingest→serve alive" question measured one layer out,
and it costs one extra client connect per probe. Verified mechanism it guards
(`blockcache.go:113-141`): the first cold reader for a key installs `inf` in
`c.inFlight` (`:130-131`), unlocks (`:132`), then runs `decode()` (`:135`) and
`wrapEntries` (`:137`) with **no defer and no recover**; `close(inf.done)` is reached only
on the normal path (`:140`), and waiters block at `<-inf.done` (`:125`) **with no ctx
select**. A recovered decode panic therefore wedges that key permanently. Q14's note that
this form "would also have caught #244 and #299" is why it earns its place here rather
than in `no-unexplained-daemon-exit`, which cross-references it instead of asserting it.

Two consequences for the assertion body:

- (b) must be measured with a **new** connection each probe. A long-lived subscriber that
  is already past the wedged key never touches it.
- (b) is only meaningful if the probe lands in the **cold** path at least sometimes, so it
  needs an anti-vacuity `Sometimes(the liveness probe took the cold-read path)` —
  `jetstream_subscribe_cold_reads_total` advancing across the probe is the cheap proxy.

## What goes wrong if violated

The archive silently stops accumulating the network while every health surface stays
green: public listener 200s, `/readyz` 200 (it means only "listeners bound" — see
`docs/README.md` §7.1), `reconnects_total=0`, zero errors. Two production instances did
this simultaneously for 30 min, then again for 10.5 h. Downstream: the readable-log floor
freezes, which per #299's first comment "pushes every reconnecting subscriber into the
#300 active-region grind" — one stall becomes a serve-path CPU incident too.

## Timing window

- #299's stall was sustained for minutes-to-hours; recovery required either a restart or a
  socket death. There is no self-recovery path in jetstream.
- The pre-wedge phase (verify-queue drops climbing ~500/hr for ~2 hours) is the tell.
- For Antithesis the deadline must be sized against the fault window, not production:
  after `ANTITHESIS_STOP_FAULTS(N)` and a settle period, the watermark should advance
  within a few seconds at simulator traffic rates.

## Faults and topology (post-interview)

- **Q1.** The fault vector this property needs is entirely in the **default set**:
  congestion and partitions on the SUT↔upstream link produce the stall shape; node hang
  and CPU throttle widen it. No node termination and no clock fault is required, so
  nothing here is gated on the two capabilities Q1 restricted.
- **Q1 caveat that does apply.** If the workload ever uses its own `anytime_` kill to
  produce a restart-and-catch-up arm, that is a **workload-implemented** fault, and a
  workload-implemented fault that never fires reports PASS silently just like an absent
  platform fault. Assert on having fired it.
- **Q6.** The `/_oracle` control plane is gone; the simulator's `FaultPlan` is mutated
  **by Go pointer** inside the merged sim+workload container. That removes the
  `cmd/simulator`/`NewHandler` blocker this file previously carried.
- **Q6.** The merged container **holds the world and must never be killed.** Since it is
  also the container that polls `/metrics`, a kill would destroy both ground truth and
  the measurement series at once.
- **Q6.** The merged container shares a fault domain with the upstream link, so the
  quiet-window discipline is mandatory here: measure watermark advance inside
  `ANTITHESIS_STOP_FAULTS(N)` after a settle period, not while the upstream link is being
  faulted.
- **Q2.** The SDK is approved behind an `internal/dst` build-tag wrapper, so the
  SUT-side option is **available now, not day 2**: a `dst.Always` at the watermark commit
  or a per-`goroutineRoot` progress observation is a live design choice rather than a
  deferred one. The workload-side `/metrics` comparison remains sufficient and is still
  the recommended primary, because it is what an operator can also see.

## Open questions

- **What is the right deadline constant, and is it a function of anything?** If the
  deadline must scale with in-flight backlog (post-fault catch-up is a burst — #299's
  recurrence replayed 10.5 h in 24 min), then a fixed `D` gives false positives after a
  long partition and the property must instead assert *monotone advance within D*, not
  *caught-up within D*. If a fixed small D is defensible in a quiet window, the check is a
  simple two-sample comparison. This changes the assertion body materially. Still open;
  Q1's confirmation that partitions and congestion are on makes the burst case *likely*
  rather than hypothetical, which argues for the monotone-advance form.
- **Is `client.Events(ctx)` cancellable out of the wedge, or does the pump need its own
  watchdog?** Still open, and **Q13 sharpened it in both directions**: the consumer's
  blocking read *is* ctx-aware (`coder/websocket.Read(ctx)` force-closes via `AfterFunc`;
  `consumer.go:476-491` documents clean-cancel teardown), yet #299's 2.4 MB/s-arriving-
  but-no-events signature implies a non-ctx-aware block somewhere inside atmos between
  socket and iterator. If the latter, the only recovery is process exit — which the
  workload *can* now produce via Q1's DIY `anytime_` kill.
- **Where does the Q14 "fresh subscriber connects and receives" conjunct get its bound?**
  It cannot be the same `D` as the watermark conjunct: a cold connect that lands in the
  #300 active-region grind is legitimately slow (`cold-read-bounded-work-per-batch`), so
  the bound has to be loose enough to survive that and tight enough to catch a permanent
  latch wedge. Leaning toward a deliberately generous bound (tens of seconds) since the
  failure it targets is *never*, not *slow*.
- **Does the freshness-watchdog fix Q13 recommends belong to this property?** Q13
  recommends jetstream itself reconnect or crash on
  `jetstream_livestream_last_seen_upstream_event_timestamp_seconds` staleness rather than
  waiting for an operator dashboard. If that lands, this property inverts into the
  regression guard on it, and the recovery arm becomes assertable *without* a restart.

### Investigation Log

#### Does the pinned atmos version contain the v0.2.14 lock split, i.e. is this a regression guard or a live-bug reproduction? (Q1 fault-scoping follow-up)

- Examined: `go.mod:9`; the #299 fix note in "What led here" (atmos v0.2.14 +
  jetstream 16f9133).
- Found: `github.com/jcalabro/atmos v0.2.14` — exactly the version carrying
  `VerifierOptions.ResyncTimeout` and the lock split.
- Not found: any `replace` directive or older transitive pin that would override it.
- Conclusion: **this property is a regression guard, not a reproduction.** The previously
  `(not investigated)` open question is closed. A red run here means either a *new*
  unbounded-fetch/lock seam or an atmos downgrade, and both are findings worth having.

#### Can the #299 shape be induced without an HTTP fault control plane? (Q6)

- Examined: Q6's resolution (control plane deleted, sim+workload merged into one
  container, `FaultPlan` mutated directly); the prior note that
  `internal/simulator/http/faults.go`'s per-DID slow `getRepo` fault is reachable only via
  `NewHandlerWithOptions` while `cmd/simulator`'s `NewHandler` passes `nil`.
- Found: the merged binary constructs its own handler with whatever `HandlerOptions` it
  wants, so the application-protocol fault is armed by direct call, not over HTTP. No
  `cmd/simulator` flag is needed and no simulator endpoint is added.
- Found: this is strictly better than the network-congestion approximation, because a
  per-DID slow `getRepo` reproduces #299's *mechanism* (one DID's download holding the
  per-DID lock) rather than merely its *symptom* (slow bytes).
- Conclusion: the open question is closed by the topology decision rather than by code.
  Recorded here because the previous entry named a harness prerequisite that no longer
  exists.

#### Is the #299 report a real system defect or the reporter's environment?

- Examined: `gh api` body + all 3 comments of issue #299; `internal/ingest/live/consumer.go`
  (Run/noteStreamError/processBatch); `internal/ingest/orchestrator/steady.go`;
  `docs/README.md` §7.1.
- Competing explanation named before looking: "the relay stopped sending / upstream
  outage", the ordinary non-defect cause of a frozen ingest counter.
- Found (discriminating): relay socket ESTAB delivering ~2.4 MB/s while
  `events_received_total` was frozen and `reconnects_total=0`; goroutine dumps showing
  `VerifyCommit` workers blocked in `Verifier.lockDID` behind `resync → LoadFromCAR`, same
  goroutine IDs 90 s apart with growing block durations. Bytes arriving that never become
  events, plus local lock-blocked workers, excludes an upstream outage. Also reproduced
  test-first by the fix author ("stall a CAR download mid-body, assert the DID lock is
  acquirable... failed against the old code with exactly this issue's wedge signature").
- Found (independent corroboration): a 5th goroutine stuck in the identical
  `LoadFromCAR → http2 pipe.Read` state on `internal/ingest/backfill/retry.go` — a second,
  unrelated victim of the same unbounded-fetch gap, fixed separately in 16f9133.
- Not found: the goroutine dumps themselves (they live on `cpu2-pop3`, not in the repo), so
  the lock chain is taken from the issue author's transcription of them rather than read
  directly.
- Conclusion: validated as a real system defect with a confirmed mechanism. The *fix* is
  shipped; the *bounded-progress contract* is not, and the issue's own DoD says so.


## CORRECTION (fable sanity check, 2026-08-02) — a cited simulator capability does not exist

An earlier investigation entry in this file claimed the simulator's `FaultPlan` provides a
per-DID **slow** `getRepo` fault, "strictly better than the network-congestion
approximation" for reproducing #299. **That fault does not exist.** Verified: every
getRepo fault in `internal/simulator/http/faults.go` is fail-fast —
`AddGetRepoHTTPFailures` (`:196`, status only), `AddGetRepoResponseFault` (`:210`,
status/error/headers), `AddGetRepoCARTruncations` (`:250`, short body) — and a
case-insensitive search for `sleep|delay|slow` across that file returns **zero** hits.
There is no delay, stall, or drip mechanism anywhere in non-test `internal/simulator/**`.

**Consequence:** the honest inducer for #299's shape remains **platform congestion or an
asymmetric bad-node fault** on the SUT↔simulator link — slow the CAR body without killing
the socket — exactly as `property-catalog.md` states. Do not plan around a simulator slow
fault. If one is wanted later it would be a small addition to the fault plan, but it is
net-new code, not a reuse.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
