# ingest-keeps-pace-with-firehose

## What led here

Issue **#289** (closed) — the single best-documented liveness failure in the repo, and a
*throughput collapse* rather than a stall, which is why every existing signal missed it.

Validated. Competing explanation named first: "per-DID drop / relay problem / the
operator's own account". Ruled out by discriminating evidence in the issue body:

- The operator's commits *were* present on the firehose and served by the public instance;
  atmos's streaming layer was instrumented keyed to the DID and confirmed "jetstream simply
  had not *reached* the account's recent commits yet". Not a drop.
- Decoding the rev/`createdAt` TIDs of events actively streaming out of `/subscribe` showed
  jetstream emitting events from **~4 hours in the past** while the wall clock advanced.
  The lag was global, not per-DID.
- Goroutine dumps showed the single-threaded live consumer `[runnable]` inside
  `ReadableLog.publishMetricsLocked`; a 5 s CPU profile attributed **99.80% of all CPU** to
  that one function.
- Mechanism, quantified: `publishMetricsLocked` recomputed the pinned-bytes gauge by
  linearly scanning the whole resident entry slice on **every append**. At the retention cap
  (`DefaultReadLogRetentionBytes = 256 MiB` ≈ 545,000 small entries) each append did a
  ~545k-element scan → **O(n²)** ingest.
- Before/after on the affected box: ~400 events/s (periodically stalling) → ~6,700
  events/s; drained the ~4 h backlog in ~35 min and settled at ~415/s (1:1 with the live
  firehose). The account's repo-verification flipped Match-failure → Match.

The fixed accumulator is visible today at `internal/ingest/readlog.go:74-82` (the
`pinnedBytes` field, whose comment records the incident) with maintenance in
`append` (:120) and `advanceDurable` (:150-158).

The issue's own follow-up notes are the reason this stays a live risk:

> **Observability gap:** there is no metric/alert for "live-consumer lag behind the
> firehose tip" (wall-clock vs. newest witnessed event).

That gap is structural, not incidental: the one freshness gauge that exists,
`jetstream_livestream_last_seen_upstream_event_timestamp_seconds`, records the **local
wall-clock time we last processed an event** (`internal/ingest/live/consumer.go:677` →
`live/metrics.go:239`). During #289 events were flowing continuously, so that gauge stayed
perfectly fresh for the entire 4-hour lag. The documented alert in `docs/README.md` §7.1
(`current_timestamp - last_seen > 30`) would not have fired once.

## What the property is

Ingest throughput keeps pace with upstream: the newest event jetstream serves is not more
than a bounded interval behind the newest event the upstream relay has produced, under
sustained traffic and under CPU pressure.

## Code involved

- `internal/ingest/readlog.go:104-126` `append` — per-append work must stay O(1). Anything
  added here (a metric, a secondary index, a hook) reintroduces #289's shape.
- `internal/ingest/readlog.go:258-268` `publishMetricsLocked` — the former O(n) scan, now
  reading the accumulator.
- `internal/ingest/readlog.go:239-256` `PendingForDID` — **still O(n)** over the same
  ~545k-entry buffer under `RLock`, per #289's explicit follow-up note. On the operator
  request path (status-page repo-verify / repoexport), not the per-event path, and gated by
  a 4-per-minute-per-IP fixed-window limiter
  (`internal/web/repo_action_limiter.go:10-13`, wired at `internal/jetstreamd/runtime.go:466`
  via `pendingEventsForDID`). Contends with `append`'s write lock.
- `internal/ingest/writer.go:407-448` `appendLocked` — the whole per-event critical section
  under `w.mu`: `active.Append`, `readLog.append`, `OnAppend` (tombstone `Observe` +
  syncstate ratchets), and a synchronous `flushAndRotateLocked` when the block fills.
  `tombstone.Set.Observe` takes its own lock and grows a map under the writer lock.

## Reproducing the #289 shape in Antithesis

The cost was proportional to **resident readable-log entries**, so a small retention budget
*hides* the bug. To make the class reachable in a short run you need the resident set to
approach its cap:

- Raise simulator traffic: `JETSTREAM_SIM_COMMITS_PER_SEC` / `--traffic-rate-multiplier`
  (`cmd/simulator/main.go`, default 10/s — far too low; #289's box ran ~415/s real).
- Or lower `--subscribe-read-log-retention-bytes` so the cap is reached quickly at modest
  rates — but note this *reduces* the per-append scan length for #289 specifically. The two
  knobs pull in opposite directions; the honest reproduction is high traffic + default
  256 MiB retention, which needs a run long enough to ingest ~500k events.
- Antithesis **CPU throttling** is the cheap substitute: it directly tests "does throughput
  degrade gracefully or collapse", which is the property, without needing to recreate the
  exact 545k-entry precondition. **Q1 confirms CPU throttle is in the default fault set**,
  so this arm needs no tenant change.

## Ground truth (resolved by Q6)

This property's central unknown — "what does the workload compare against?" — is **closed
by the topology merge.** The simulator and the oracle workload are now **one process**, so
the world's firehose tip is reachable **by Go pointer**, not over HTTP. Consequences:

- The comparison is exact and in the **same seq space** as
  `jetstream_livestream_upstream_cursor`, so there is **no clock term at all**. The
  fallback the catalog carried (decode `rev`/`time_us` TIDs out of `/subscribe-v2` frames
  and compare against local wall clock) is retired; it conflated lag with clock skew and
  is no longer needed for any purpose.
- **Supersedes the previously planned `GET /_oracle/firehose-tip` read.** That endpoint
  exists in `internal/simulator/http`, but Q6 deletes the control plane, and reading it
  over HTTP would have re-introduced a fault-domain dependency (an Antithesis partition
  between workload and simulator would break ground truth for reasons unrelated to
  jetstream). In-process removes that false-positive source entirely.
- No simulator change is required. This property previously read as "may need a simulator
  endpoint"; it does not.
- **The merged container must never be killed** (Q6): it holds the world, so a kill
  destroys the very tip this property compares against, producing a false positive rather
  than a finding.
- Because the merged container shares a fault domain with the upstream link, the lag
  comparison belongs in an `ANTITHESIS_STOP_FAULTS(N)` quiet window after a settle
  period — which it already was, for the unrelated reason that lag is meaningless while
  the link is being partitioned.

## What goes wrong if violated

Silent, gradual archival lag. #289 accreted over *days* on a box that was never down, and
was discovered only because a user noticed their own account's rev frozen on the status
page. Everything downstream inherits it: `/subscribe` serves stale events, repo
verification reports spurious Match failures, and (per the #299 cross-link) a frozen
readable-log floor pushes reconnecting subscribers onto the #300 cold-read grind.

## Instrumentation posture (Q2)

The SDK is approved behind a paradedb-style `internal/dst` build-tag wrapper, so
**SUT-side assertions are available now rather than deferred to a hypothetical day 2.**
For this property that changes one thing concretely: the
`jetstream_livestream_tip_lag_seconds` gauge #289 explicitly asks for is no longer a
"nice to have someday" — it can ship alongside a `dst.Always` on the bound, and the
workload-side comparison becomes the corroborating cross-check rather than the only
option.

Worth stating the counter-argument so the choice is deliberate: the workload-side
comparison is the one an **operator** can also perform, and #289's whole lesson is that
the metric surface lied. A SUT-side gauge computed from the same code that ingests events
inherits any bug in that code. **Recommendation: keep the in-process ground-truth
comparison as the primary assertion and treat a `tip_lag_seconds` gauge as a product
improvement worth recommending, not as this property's mechanism.**

## Open questions

- **What bound is defensible?** Production's answer was "1x real time is not enough
  margin" — the box ran at ~1x and therefore never recovered its backlog. A property that
  asserts "lag ≤ D" needs D large enough to survive Antithesis's baseline latency and
  congestion, small enough to catch a 2x slowdown. Unresolved. Q6 helps at the margin: an
  exact seq-space comparison removes the clock term, so D no longer needs slack for clock
  skew — only for genuine throughput variation.
- **Should `PendingForDID` get its own property?** #289 says making it sublinear "needs a
  per-DID secondary index rather than a one-line accumulator. Splitting to its own issue" —
  but no such issue appears in the open list (8 open issues; none matches). With the
  4/min/IP limiter the amplification a workload can drive is small, so the *throughput*
  impact is likely negligible and the honest target is *request latency* on `/status`, not
  ingest rate. **Superseded in one detail by Q18:** the bypass route this question
  contemplated (`JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS=true`, needed only for the now
  **dropped** `archive-root-matches-authoritative-commit`) is no longer part of the
  harness config, so the limiter stands at 4/min/IP for every container. The remaining
  amplification lever is multiple source IPs across the two client containers, which
  bounds a workload at ~8/min. **Conclusion: not worth its own property.** Record it as a
  latency observation if anything. `(partial: limiter found at 4/min/IP fixed window,
  amplification now bounded at ~8/min across the two-client topology; follow-up issue not
  found in the tracker)`
- **Does any per-append hook other than the readable log carry a superlinear cost?**
  `tombstone.Set.Observe` is O(1) per event but its map grows unboundedly between
  compaction passes (see `compaction-progress-and-tombstone-bound`). Go map growth is
  amortized, but a 32M-entry map's rehash pauses land inside the writer lock. Not measured.
  **Weakened by Q7:** with disk faults descoped, sustained compaction-pass failure is no
  longer reliably reachable, so the large-map regime this question depends on is now
  weakly reachable too. The honest form is now "raise the tombstone cap and traffic rate
  and see whether the map grows enough to matter", not "wait for compaction to fail".

### Investigation Log

#### Would the existing freshness gauge have caught #289?

- Examined: `internal/ingest/live/consumer.go:671-679` (the `OnUpstreamEventSeen` call
  site), `internal/ingest/live/metrics.go:136-146,237-252`,
  `internal/ingest/orchestrator/steady.go:77`, `docs/README.md` §7.1 (the documented alert
  expression), `internal/status/collect.go:88-90`.
- Found: the gauge is set from `witnessed := c.cfg.now()` — the *local* time the consumer
  processed the event — not from the event's own upstream timestamp. It advances on every
  normal event regardless of how old that event is. `docs/README.md` §7.1 confirms the
  intent: "the last **local** time the steady-state live consumer observed a normal
  upstream `subscribeRepos` event."
- Found: the call is additionally gated on `evt.Resync == streaming.ResyncNone &&
  len(segEvts) > 0`, and §7.1 lists the exclusions (bootstrap, backfill, merge replay,
  failed-repo retry, resyncs, import/compaction).
- Not found: any metric or gauge anywhere in `internal/` that compares a processed event's
  own timestamp/rev against wall clock. Grepped `current_timestamp_seconds`,
  `last_seen_upstream`, and the full live metrics struct.
- Conclusion: confirmed. The gauge detects a *stall* (#299) and cannot detect *lag
  accretion* (#289). Two distinct failure modes; only one is observable today. This is why
  the property must be asserted from a workload-side ground-truth comparison rather than
  from an existing SUT metric.

#### Does the topology merge actually close the ground-truth question, or just move it? (Q6)

- Examined: Q6's resolution in `open-questions.md` (control plane deleted; sim + oracle
  workload merged into one container; ground truth by Go pointer; `GroundTruthFromWorld(w)`
  and `Compare` operate on full payloads in-process); the three carried consequences
  (quiet-window comparisons, resumable thin client, never kill the privileged container);
  this file's prior open question naming an HTTP tip endpoint or `subscribeRepos` as the
  two candidate transports.
- Competing reading named before looking: "merging only relocates the transport — the
  workload still has to derive a tip from somewhere, so the question survives in a new
  form." That would be true if the tip were a *derived* quantity.
- Found (discriminating): it is not derived. The merged process **is** the publisher, so
  the tip is state it already owns; there is no fetch, no serialisation, no pagination,
  and no ring-buffer cap to trip over. Q6 records that the firehose ring's default
  10,000-entry cap was a live trap for the HTTP design and is simply absent here.
- Found: the merge also removes a false-positive class this file had not considered — with
  the simulator as its own fault domain, an Antithesis partition between workload and
  simulator would have broken the tip read while jetstream was perfectly healthy.
- Not found: any residual need for a simulator code change on this property's account. The
  ~50–60 LOC of simulator XRPC additions that survived Q6 were retired by Q18 along with
  `archive-root-matches-authoritative-commit`, so the simulator now needs no new endpoints
  at all.
- Conclusion: the question is genuinely closed, not relocated. The clock-skew fallback is
  retired and this property's remaining unknown is the bound `D` alone.

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
