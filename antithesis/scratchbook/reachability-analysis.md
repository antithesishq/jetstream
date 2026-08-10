---
sut_path: /home/exedev/jetstream
commit: written before the 60m run; see git log for the exact commit
updated: 2026-08-08
---

# Reachability analysis — workload quality measurement

Method: 47 SUT-side probes (`internal/dst`, 45 `Reachable` + 2
`Unreachable`) across the cursor resolver, subscribe wire options and
filters, fan-out tiers, ingest writer, backfill, orchestrator
lifecycle, live consumer, and every egress handler. Hypotheses below
were written **before** the 60-minute run. Config under test:
Profile A (36h lookback), slow-window 15s, read-batch 16, the three
drivers (subscribe, backfill, egress).

## Hypotheses

### Expected REACHED (core loop + fault-driven)

serve-started; merging; steady-state; segment rotated; compaction pass;
compaction rewrite; hot read; cold read; readable-log evicted; async
backfill flush completed; v2 zstd negotiated; bogus dict rejected;
future-seq live-tip; translate-opened-segment (mid-timestamp case);
planBackfill served; **planBackfill paginated** (archive ~200k+ events
exceeds DefaultPlanMaxEntries=100k, so the thick client must paginate);
getSegment full + ranged; getBlock; listSegments; getZstdDictionary
served; repo download failed (fault-driven); **retry succeeded**
(fault-driven; failures were recorded in every prior run); live
reconnect (fault-timing-dependent — 0/38/0 across 15m runs; a 60m run
should hit it).

### Expected UNREACHED — workload gaps (features no driver uses)

DID-filter drop; collection-filter drop; prefix-collection match;
options_update applied; requireHello gate; oversize
(maxMessageSizeBytes) drop; v1 custom-zstd opt-in; v1 both-schemes 400;
getZstdDictionary wrong-id 404.

### Expected UNREACHED — client library default

v1 permessage-deflate negotiated: coder/websocket's zero-value
CompressionMode is CompressionDisabled, so the raw driver never offers
the extension.

### Expected UNREACHED — fault-model gaps (no process kill in the run)

recovered-into-merging; recovered-into-steady-state; XRPC not-ready 503
(the ready gate only re-closes on restart). These three are the
concrete case for the `anytime_kill` command.

### Expected UNREACHED — simulator-capability gaps

sync-skipped-on-v1-wire; live async-resync observed; stale async-resync
dropped; merge-discovery discovered DID. `world.DefaultTrafficMix` is
create/update/delete/identity only — the sim never emits #sync/resyncs
or creates accounts at runtime outside test hooks. These wait for the
merged sim+oracle privileged workload.

### Expected UNREACHED — profile/structural

v1 below-floor clamp, v2 below-floor reject, timestamp floor clamp
(Profile A: the floor never advances); adversarial-slow shed (shadowed
by frameWriteTimeout, see workload-notes.md).

### Must stay unreached (`Unreachable` assertions)

cursor NextSeq==0; v2 binary frame without negotiation.

### Uncertain

getSegment unknown-name 404 — segment names persist across compaction
rewrites, so only an odd fault-timing window (a plan or listing
referencing a segment the manifest no longer publishes) reaches it.

## Scorecard (run c369b077095e8e43117f15e94895b4ed-58-11, 60 min, ~177 timelines)

Zero counterexamples anywhere. 30 of 47 probes reached, 17 unreached.
Hypotheses: 38 correct, 8 wrong, 1 flaky. Every miss taught something.

### Wrong in the good direction — reached though predicted unreached

| Probe | Count | Why the hypothesis was wrong |
|---|---|---|
| DID filter dropped an event | 74 | The thick client carries its `WithDIDs` filter onto the live wire at cutover. The backfill driver covers the wire-filter surface for free. |
| collection filter dropped a commit | 48 | Same mechanism, `WithCollections`. |
| async-resync #sync on the live path | 54 | The sim DOES produce resyncs — not from TrafficMix but (most plausibly) from the bootstrap-live consumer connecting below the firehose ring floor after a long merge, which forces relay-side resync. |
| stale-ordered async resync dropped | 48 | Follows from the above — and this is the #262-adjacent ordering guard firing routinely. Deep state, reached for free. |
| #sync skipped on the v1 wire | 21 | Archived resyncs replay past v1 subscribers. |
| XRPC refused, archive not ready | 150 | No restart needed: the workload entrypoint gates setup_complete on `/readyz` (listeners bound), which passes DURING bootstrap — the archive-readiness gate is a different, later condition. Early driver invocations hit the 503 window. Accidental but useful coverage. |

### Wrong in the bad direction — unreached though predicted reached

| Probe | Why |
|---|---|
| planBackfill truncated a plan | Hypothesis conflated events with plan ENTRIES (work units: segments/block-ranges). ~10 segments never approach MaxEntries=100k. Reaching truncation needs `JETSTREAM_PLAN_MAX_ENTRIES` lowered (knob exists) — config gap. |
| failed-repo retry succeeded | `DefaultFailedRepoRetryInterval = 4h`: the retry scanner never runs inside a 60-minute timeline, despite 67 recorded failures. Same class as the compaction-interval day-1 blocker. Set `JETSTREAM_FAILED_REPO_RETRY_INTERVAL` small (30–60s) in the harness. |

### Flaky

Live firehose reconnect: 0 in this 60m run, 38 in 15m run 2, 0 in runs
1/3. Purely fault-timing-dependent; the DIY `anytime_kill` command is
the way to make it deterministic.

### Correct and confirming the known gaps

- Workload gaps (unused wire features): options_update, requireHello,
  oversize cap, v1 custom-zstd, v1 both-schemes 400, wrong-id
  dictionary 404, prefix collection patterns — all 0.
- Fault-model gap: both crash-recovery arms 0 (no process kill exists).
- Sim gap: merge discovery 0 (no accounts created at runtime).
- Client-lib default: v1 deflate 0 (coder/websocket zero-value
  CompressionMode disables the offer).
- Profile/structural: below-floor probes and timestamp floor clamp 0
  (Profile A), shed 0 (frame-write-timeout shadowing).
- Both `Unreachable`s stayed unreached; unknown-segment 404 stayed 0.

## Run 5 hypotheses (written before launch)

Changes under test: `anytime_kill_jetstream` (supervised jetstream
entrypoint; SIGKILL 75% / SIGTERM 25%), `JETSTREAM_FAILED_REPO_RETRY_INTERVAL=45s`,
`JETSTREAM_PLAN_MAX_ENTRIES=8`, Profile B (45s lookback), and subscribe
driver draws for requireHello, options_update, wantedCollections
(exact + prefix), wantedDids, maxMessageSizeBytes, v1 custom-zstd,
v1 deflate offer, v1 both-schemes, plus egress 404 draws.

Expected to flip to reached (19): recovered-into-steady (kills land in
steady state), recovered-into-merging (kills can land during the
readyz-to-steady bootstrap window), retry succeeded, plan paginated
(cap 8 < sealed count under B), options_update, hello gate, oversize
drop, prefix match, v1 zstd opt-in, v1 both-schemes 400, v1 deflate,
wrong-id dictionary 404, unknown-segment 404, below-floor v1 clamp,
below-floor v2 reject, timestamp floor clamp, re-backfill cycle,
floor-carry contract, kill-command marker.

Expected still unreached: shed (structural; and Profile B bounds lag
below the 100k threshold anyway), merge discovery (sim cannot create
accounts at runtime), both Unreachables.

Uncertain: live reconnect — a kill produces a FRESH process connect,
not an in-process atmos reconnect, so kills do not directly reach the
OnReconnect callback; it stays dependent on network-fault timing.

Model updates encoded in these hypotheses: process death is now inside
the fault model via the supervisor; commands starting during bootstrap
(the readyz gap) is what makes recovered-into-merging plausible.

## Run 5 scorecard (cdd451f043f53746125e2b10e5058cf0-58-11, 60 min)

**All 19 predicted flips flipped. Zero counterexamples. 22/22
hypotheses correct** (19 flips, 2 stay-unreached, 1 uncertain landed
rare-but-nonzero).

- The kill command fired **4,055** times; the orchestrator resumed
  from the merging phase **1,423** times and from steady state
  **2,219** times — with "No unexpected container exits", "No
  unexpected crashes", and every wire contract green throughout.
  Thousands of SIGKILL crash-recovery cycles, no violation.
- Retry succeeded 204, plan truncated 184, options_update 182, hello
  121, prefix 85, oversize 82, ts-floor clamp 79, v1 zstd 71,
  both-schemes 65, deflate 63, below-floor v1/v2 68/152, floor-carry
  68, re-backfill 17, dict-404 357, unknown-segment-404 344.
- Live reconnect: 5 — as modeled, kills make fresh connects rather
  than in-process reconnects; the probe stays network-fault-timing
  dependent and rare.

**Final reachability state: 43 of 45 `Reachable` probes reached.** The
two unreached have closed explanations: the adversarial-slow shed is
structurally shadowed by the frame-write timeout (workload-notes.md),
and merge discovery needs runtime account creation the simulator does
not expose (merged sim+oracle workload territory). Both `Unreachable`
probes stayed silent through ~3,600 crash-recovery cycles.

## Stage 1 gate hypotheses (written before launch)

Changes under test: anytime_quiet_durability_check (jetstream
container), the shared servability helper in the egress driver, the
kill ledger with attempted semantics, quiet-window kill suppression
(C5). Config unchanged from run 5 (Profile B, retry 45s,
plan-max-entries 8).

Expected REACHED (new): "workload requested a fault-quiet period";
"the kill ledger recorded a signal"; "the durability check verified an
advertised segment".

Expected evaluated with NO counterexamples (new Always): "getSegment
serves every listed segment without server error" (egress fires it on
every download; the quiet check adds in-window evaluations);
"an advertised segment downloads with its advertised size and
checksum".

Expected UNREACHED: "an advertised segment disappeared from the
segment listing" (Unreachable — no retire path exists); the two
pre-existing Unreachables; shed; merge discovery.

Baseline: every probe reached in run 5 stays reached. Kill counts will
drop versus run 5 (quiet windows suppress kills and each
suppression-window is ~2-3 min of the hour) — counts are context, not
criteria.

Known accepted residuals (reviewer B, delta review): marker-boundary
and clock-skip races can only abort-without-assert; worst-case command
duration ~165s is untested against any platform command ceiling — if
truncation noise appears, trim the ready span next iteration.

**Gate attempt 1 (304556a5de1374f7d90df1538f33f789-58-11): VOID, not a
fail.** The run ended `incomplete` with no failure moment and no
report; the environment build finished clean (`ready: true`). Root
cause confirmed by the user: a tenant restart killed it. No data was
produced either way — the hypotheses stood unchanged for the relaunch.

## Stage 1 gate scorecard (attempt 2, 056f073e99584b28bbd4789c4042f9da-60-0)

**PASS-WITH-FINDINGS. Every pre-registered hypothesis landed.** Zero
counterexamples across all 108 properties. New probes: quiet period
1,246; kill ledger 1,028; durability verified 1,241. New Always
properties: servability evaluated 3,143×, size/checksum 1,241×, both
clean. The disappeared-listing Unreachable stayed silent, as did the
two pre-existing ones.

Findings and context:
- **Ledger is exactly consistent**: 1,028 ledger lines = 1,028 signal
  markers, no gaps.
- **C5 suppression works at scale**: 2,066 kill invocations, ~50%
  self-suppressed by quiet markers; total kills fell 4,055 → 1,028 vs
  run 5, and orchestrator resumes fell proportionally (merging
  1,423 → 293, steady 2,219 → 643).
- **One strict baseline miss**: live-reconnect (5 → 0). Fault-timing
  dependent, plausibly crowded out by quiet windows eating fault
  budget. Not a correctness property; re-check on the stage-2 gate.

**Post-gate correction (2026-08-06, from the user — authoritative):**
the Antithesis network fault model NEVER terminates connections; the
worst it does is drop packets for a period. Connections terminate only
when a process dies. So the reconnect probe's only trigger is a
packet-drop window outlasting the atmos client's own read/keepalive
timeout (the client closes and redials itself) — "a network fault
severs the connection" was the wrong mental model. Since the simulator
process is never killed, the probe is rare by construction. Recorded
in process-topology.md. Two stage-1 tweaks follow from this:
the quiet check now runs 1-in-10 draws (preserve fault budget for
long packet-drop windows), and a deterministic reconnect would require
a workload-driven SIMULATOR process kill — parked, because a sim
restart resets its in-memory firehose ring and changes upstream
semantics (a restore-from-backup scenario worth testing deliberately,
not as a side effect).
- No command-duration ceiling noise (durability check: 1,526 runs,
  all completing).

## Stage 1.5 gate hypotheses (written before launch)

Changes under test: commit c2be4ad (13 SUT probes, range contract,
freeze-watermark quiet checks, paired cursor, did-marker clauses,
SIGTERM budget watch, strictly-increasing upgrade) plus the earlier
restart:always switch, 1-in-4 kill dice, 1-in-10 quiet draw, and
surfaced backfill errors. Binary criteria live in roadmap.md Stage 1.5.

Reviewer-supplied pre-registrations:
- A freeze-window counterexample whose moment shows chained network
  faults covering the whole >5-min span triages ENVIRONMENTAL (extend
  frozenBudget), not a SUT bug.
- A v2-accept counterexample requires the rare Q9-regression +
  boundary-jump coincidence; details carry accepted/fresh_floor/k for
  one-glance triage.
- Expected rare-or-zero (fine either way): the freeze violation branch
  (needs a >5-min frozen span in one timeline), generation-changed
  Sometimes (report-only; reached once locally), backfill fatal
  Reachable, "a backfill or live record drop was counted".
- SIGTERM + nonzero container exit = FINDING (shutdown-path error
  leakage); exit 143 in the pre-notify startup window is known-benign;
  TERM-watcher/kill/durability commands dying with the container are
  pass-path noise.
- v1 wire-clamp evaluations may be sparse (two cross-container scrapes
  must bracket the read) — low counts are not a workload bug.
- Kill counts should land near gate-run levels (~1,000/hr average via
  the 1-in-4 dice) with occasional clusters; recovery arms stay
  reached; sweep/session progress at or above the stage-1 gate run.
- Live-reconnect probe: re-check opportunistically (more fault budget
  than the stage-1 gate now that quiet draws are 1-in-10).

## Stage 1.5 gate scorecard (b97297fbdb6c690f6e49e3be4af9735a-60-0)

PASS-WITH-FINDINGS; every pre-registration held. Highlights:
- 15/15 Unreachables silent through 757 kills and 135 bootstrap-resume
  cycles; 7/7 new Always properties clean (136–386 evals); shutdown
  budget clean (8 SIGTERM watches, all in budget).
- **Live-reconnect recovered: 59** (0 at the stage-1 gate; 5 in run 5)
  — the 1-in-10 quiet draw returned the fault budget as predicted.
- Generation-changed Sometimes: 80 (jittered inter-part sleep works).
- Kill dice landed 1-in-4.07 (757 kills/hr, clusters observed —
  explorer fuzzes them); quiet draw 1-in-11.9.
- **FINDING #1**: bootstrap listRepos timeout → daemon exit 1, no
  retry (7×) — first real SUT finding of the campaign, surfaced by the
  restart:always exit-code visibility. Details in roadmap.md.
- Still unreached (fine): drop-counted Reachable (report-only), the
  freeze-violation branch (needs a >5-min single-timeline freeze),
  shed + merge-discovery (closed explanations).
- Watch item: backfill ErrFatal fired ~once per sweep (1,008) —
  classify the fatal error strings in a future driver pass.

## Stage 2 gate hypotheses (written before launch)

Changes under test: commit b74bad2 (dictionary rotation). Binary
criteria in roadmap.md Stage 2 (reconciled post-review).

- Expected reached: flip Reachable (composer cadence × 1-in-8 dice ⇒
  ~100-400 rotations/hour); refetch-arm probe (compressed backfill
  sessions overlap flips dozens of times/hour — reviewer B:
  WILL-REACH); rotation-400 evidence via either path.
- Expected evaluated clean: rotation-crossing Always (labeled subset;
  evaluations on every kill-induced reconnect; check one
  after_dict_rejection example at triage as context).
- Expected rare-or-zero (report-only): shed arm (needs a fault in the
  400→refetch gap or a refetch straddling the flip-back kill);
  rejection-names-current Always (evaluates only on stale 400s);
  stale-id Reachable may be low (fetch→connect gap is ms) — the
  either/or criterion covers it.
- Known-finding pre-registration: exit-1 bootstrap-listRepos signature
  may RISE in count (flips add bootstrap-phase restarts) — same
  finding, not new. Freeze-window environmental rule extends to
  kill+flip clusters.
- Expected noise: relay 137 exits (ledgered as "flip":"relay");
  flip command dying with its own kill; "flip-back suppressed by
  quiet window" leaving the server on B (legitimate); a
  /usr/local/bin/jetstream-dictb row in init_coverage details
  ("Software was instrumented" stays single-module by design).
- Baseline: all stage-1.5 probes stay reached; kill/quiet/durability
  invocation counts drop ~1/3 (three-way composer split in the server
  container) — reached-once thresholds unaffected.

## Stage 3 gate hypotheses (written before launch)

Changes under test: the stage-3 commit (cutover mode in the backfill
driver with streaming strict-increase/non-empty-rev checks; hello-hold
mode in the subscribe driver with tip-headroom + floor-active gates;
four engine dst probes at the §14 loop's decision points; BackfillOnly
bias 1-in-2 → 1-in-4; probeFloorOK). Binary criteria in roadmap.md
Stage 3 (reconciled post-review). Sim rate 50 events/s; steady-state
tip−floor gap ≈ 2,250-3,750 vs the 1,064 headroom threshold (~2×).

- Expected reached: seam-crossed Reachable (sweeps ran 158/hour at
  baseline); cutover re-backfill-cycle Reachable (~5-15/hour — cycles
  concentrate in the 120s cutover sessions; pessimistic 3/hour still
  gives P(zero) ≈ 5%); hello held Reachable and floor-advanced
  Sometimes (every completed delivery arm; ~10-20/hour, holds survive
  inside quiet windows where a floor step lands within the 90s budget
  in nearly every survived hold).
- Expected RED: the hello policy Always, ~5-15 counterexamples/hour,
  all matching the Q12 signature. The pass arm (pre-upgrade 400) needs
  the floor step inside the ~2-5s probe→connect gap — a few/hour.
- Expected evaluated clean: cutover strict-increase (thousands of
  batch evaluations across ~17 cutover sessions/hour) and
  non-empty-rev; hello green pair (10-20 evals/hour).
- Expected evaluated-or-silent: ClientCutoverMonotonic (~5-20
  evals/hour via slow-handoff and >45s-stall reconnects; unevaluated
  is acceptable per AlwaysOrUnreachable).
- Expected UNREACHED (structural, report-only): the max()-branch,
  seam-flush, and stall-budget Sometimes — excluded by monotone-floor
  arithmetic; armed only by a Q9 regression landing in the ms-wide
  rejection→plan window.

Pre-registered triage rules (reviewer B, signature-based):
- Hello policy cx with refused=false, first_seq >= cursor,
  first_seq < floor_hold, floor_hold > cursor, held_ms ≳ 3000 =
  **Q12 — the deliverable**.
- Hello cx with first_seq < cursor AND no restart between the
  driver's tip-probe and the hello draw = NOT Q12 — a
  replay-below-cursor server bug, new P1 finding. The same signature
  WITH a kill-ledger restart in that blind window = the residual
  Q9/ModeLive chain (four-way coincidence) — environmental; close it
  next pass by scraping process-start before probeTip.
- Hello policy cx with floor_hold <= cursor = impossible by
  construction (assert gated on floor_hold > n) — harness bug.
- Floor-carry cx with empty/truncated 400 body and a long dial =
  environmental (packet-drop window truncated the body).
- Cutover strict-increase cx, kind=duplicate with
  rebackfill_cycles > 0 = suspect the straddling-unit matcher floor;
  kind=regression with a reconnect in-session = suspect live dedup or
  downloader ordering. Real bugs either way — no benign arm exists.
- ClientCutoverMonotonic cx = P0 (violates a by-construction
  invariant); details show which max() input regressed.
- Cutover re-backfill Reachable at 0 after 60 min = check
  environmental starvation first (correlate with live-reconnect count
  and packet-drop budget; quiet-heavy runs suppress the >45s stall
  windows) before treating as a workload gap.
- Hello attempts consistently voided by the restart guard or skipped
  on headroom (skip logs cluster after long drop windows) = expected
  gate behavior; investigate only if completed arms ≈ 0 run-wide.

Expected noise (pre-registered): hello holds dying transiently in
kill windows (no assertion — lost evaluations only); the usual
kill/flip/durability command pass-path noise; the KNOWN exit-1
bootstrap-listRepos signature (count may shift with kill clustering).

Baseline: all stage-2 probes stay reached. Pre-registered count
shifts: subscribe-menu probes −30-50% (holds eat throughput);
plain-backfill sweep-completed and too-old-cycle Reachables drop
(1-in-4 diversion to cutover mode + BackfillOnly bias cut); kill/
quiet/durability cadence unchanged from stage 2. Reached-once
thresholds unaffected.

## Stage 3 gate scorecard (1d4d81ecde6b9e03e240740e31b70cb4-60-0)

PASS-WITH-FINDINGS; every pre-registration held; stage 3 closed.
Instrumentation healthy (14,504 init_coverage hits, no session
errors, full parallelism). Highlights:
- Cutover family: strict-increase and non-empty-rev Always 170 evals
  each, 0 cx; cutover-monotonic AlwaysOrUnreachable evaluated 64×
  clean; seam crossed 171 (sealed_tip > 0 confirmed); cutover-mode
  re-backfill cycles 42.
- Hello family: first-delivery bound and tail strict-increase 44
  evals each, 0 cx; held Reachable 41; floor-advanced Sometimes 44.
- **Q12 RED delivered: 44/44 counterexamples on the policy clause
  match the pre-registered signature**; log-verified moments
  -5910895913490288526 @ 99.742 (floor 205152→205160 across a 6.4 s
  hold, replay from held cursor 205154) and 2292703440578976324 @
  116.032. Rate 44/hr vs hypothesized 5-15/hr — the floor-advanced
  Sometimes pairs 1:1 with policy cx: the vector armed on every
  survived hold. Pass arm (pre-upgrade 400) never fired.
- Report-only trio silent as the monotone-floor arithmetic predicts:
  max-branch 0/521 evals, seam-flush 0/67, stall-budget 0 evals.
- Exit codes: only the KNOWN bootstrap-listRepos exit-1 signature
  (12 cx, log-verified; 5→12 within the kill-clustering rule).
- Baseline: nothing silent, 0 cx on green properties; stale-dict-id
  Reachable lit 0→2 and live-reconnect recovered 0→3 (both stage-2
  carry-forwards closed); plain-backfill sweeps −27% as predicted;
  subscribe-menu drops smaller than predicted (benign); plain
  too-old cycles rose 10→17 (benign, cutover mode added 42 more).
- Cadence: kill 1-in-3.94, flip 1-in-8.14, quiet 1-in-12.8; ledger
  exact (745 = 542 + 203); durability 174; SIGTERM budget 5/5.

### Ranked follow-ups

1. `anytime_kill` — unlocks both recovery arms, deterministic
   reconnects, and the durability property family.
2. Harness config: small `JETSTREAM_FAILED_REPO_RETRY_INTERVAL` and a
   low `JETSTREAM_PLAN_MAX_ENTRIES` profile.
3. Subscribe-driver additions: options_update/requireHello draws,
   maxMessageSizeBytes menu, prefix collection patterns, v1
   compression draws (zstd opt-in, deflate offer, both-schemes probe),
   wrong-id dictionary fetch.
4. Sim capability: runtime account creation (merge discovery) stays
   with the merged sim+oracle workload.

## Stage 4 gate hypotheses (written before launch)

Changes under test: the stage-4 commit (cmd/simoracle merged
sim+oracle privileged workload replacing `simulator serve`; world
runtime-visible accounts; forced listRepos pagination at page limit
64; FaultPlan arming for 8 fault families; adversarial/marker corpus;
settling-based coverage check with designed-loss re-baselining;
oracle-trace.jsonl). Binary criteria in roadmap.md Stage 4
(reconciled pre-launch). A 15-min smoke run precedes the gate (new
container binary + template — checking session health, template
wiring, and assertion cataloging, not criteria).

Expected REACHED (new): completed-in-quiet-window check (~40-80
completed checks/hour: 1-in-8 draw on ~750-1500 composer invocations,
most attempts void on the ~4-8s kill cadence); both anti-vacuity
Sometimes and the sync-convergence Sometimes (cumulative window —
they latch on first settle and every later completed check re-carries
them); corpus seeded (first_, 5 retries); runtime account created
(final-listrepos-page trigger or 60s fallback); all 8 fault-family
Reachables (getRepo families pre-listener burst consumed by
bootstrap + marker-pump re-arming; listRepos on the 4-page bootstrap
listing; PLC on marker-account first-resolution windows; subscribe
replay/inject/disconnect on kill-driven reconnects, AfterFrames ≤ 256
≈ ≤5s of traffic); voided-by-restart Reachable (routine noise).

Expected evaluated clean (Always): settled coverage (tens of
evaluations); ring-floor guard (2×/s, backlog capacity ~160× traffic
rate — a violation would be a harness bug, not SUT).

Expected rare-or-zero (report-only): SUT merge-discovery probe (needs
a kill-free window from account creation to bootstrap completion —
single-digit % per timeline; the trigger does not re-arm because a
second account would be absorbed identically); drain-backlog
SometimesGreaterThan(1024) (needs >20s differential drain stall);
drop-counted Reachable may flip via non-decodable injects (bonus).

Pre-registered triage rules:
- Coverage cx with verify_drops unchanged pre/post but a jetstream
  "verify queue overflow dropped event" log within ±60s of the check
  = the coalesced-DropError residual race (consumer paused between
  cursor commit and drain; needs a same-pause completed check plus a
  compactor seal) — environmental, self-heals next sampler tick.
- Late-run voids "archive read failed: context deadline exceeded" =
  the 25s fold cap vs segment growth (~3/min from the 20s
  force-rotate); completed-check rate tapers in the final third;
  Reachables latch early. Expected, not degradation.
- coverage_loss_rebaseline / coverage_counter_reset_rebaseline trace
  records followed by "skipped: no settled window yet" outcomes =
  designed-loss or restart re-baseline recovery. Expected.
- Round-trip outcome "unreached" = loopback never answered (serve
  busy/throttled). Expected noise, not a failure.
- sync_deferred > 0 oscillating across checks = marker-DID fault
  pressure (absorbed by later clean syncs). Monotonic growth with no
  absorption across many checks = follow-up signal (first suspect: a
  cache-poisoned marker DID would indicate the PLC mode restriction
  regressed).
- listRepos cursor_loop fault can error one bootstrap-listing or
  merge-discovery attempt; count-1 arming self-heals on retry.
- Reconnect churn ("sync: resync failed" logs, reconnects metric at
  pump cadence) = armed marker faults + disconnect schedules.
  Expected; live-reconnect probe count should RISE.
- Quiet-window occupancy: sim container requests ~11-24 min/hour
  (11-24 executed checks × 60s) on top of jetstream's durability
  windows. MEASURE at triage: STOP_FAULTS requests × window vs wall
  time, refused-window rate, completed-check count. Saturation
  (completed ≈ 0) = config miss → 1-in-16 draw or smaller window,
  re-gate.
- KNOWN exit-1 bootstrap-listRepos signature: count may shift (armed
  listRepos faults add bootstrap listing errors — but atmos retries
  in-request and count-1 arming heals; only the KNOWN signature is
  known; any new nonzero signature is new).
- Settling is driven ENTIRELY by the 20s compaction force-rotate seal
  cadence (size rotation ≈ never at this scale). All checks skipping
  on "no settled window" with zero seals observed = config
  regression, void the run's coverage criterion and investigate.

Expected noise inventory: high voided/skipped check counts; busy
outcomes on overlapping commands; oracle-trace.jsonl in the output
dir (ring stats every 30s); new init_coverage rows for
/usr/local/bin/simoracle + the two template symlinks; "Software was
instrumented" stays single-module by design; sim container healthcheck
traffic on listRepos (loopback — excluded from the discovery
fallback anchor).

Baseline: all stage-3 probes stay reached; jetstream + workload
container command cadences unchanged (per-container budgets — the
simulator template is new budget, not a split); kill/flip/quiet dice
unchanged; 15 prior Unreachables plus missing_block stay silent.

### Smoke-run adjustments (0f3242d77e9694fef820331c848f38de-60-0, 15 min, pre-gate)

Smoke verdict HEALTHY-WITH-NOTES: zero session errors, all 21 new
messages cataloged, all 8 fault families fired, >=14 completed checks
(~56/hr — inside the 40-80 band, no saturation), merge discovery
fired 45x (hypothesis miss in the good direction — the probe is NOT
rare; the kill-free-window model was too pessimistic). Adjustments
binding on the gate triage:
- "voided by a concurrent restart" Reachable: observed 0 — do NOT
  expect it reached; quiet windows + kill-free composer rollouts
  suppress concurrent restarts. Stays report-only.
- NEW pre-registration: a counterexample on the Unreachable "cold
  replay made no progress inside a resident window" with the smoke
  signature (jetstream restart precedes it; a subscriber replay
  enters cold replay at a raw seq far below the readable-log floor;
  WARN "rotation seam invariant violated") = plausible REAL SUT
  finding, triage deeply (reference moment: smoke input_hash
  -3493345030667481207, vtime 263.622). Not a gate void; not
  harness noise.
- Exit-1 signatures now KNOWN as a two-variant class (same no-retry
  mechanism): (a) bootstrap listRepos i/o timeout (FINDING #1), and
  (b) armed listRepos cursor_loop fault erroring merge discovery
  ("discovery listRepos cursor loop at ..." then exit 1) — the
  armed-fault variant of the same fatal-listing-error behavior.
  Any OTHER nonzero signature is new.
- Q12 hello RED continues at stage-3 rate (14/15 min) — known.

## Stage 4 gate scorecard (960a2a53de9d6359efbeb8e8551bbd2a-60-0)

PASS-WITH-FINDINGS; stage 4 closed. Instrumentation healthy
(init_coverage 15,674; no session errors; full parallelism; 174
properties). Highlights:
- Coverage Always: 45 evals, 11 cx — ONE class, twice log-verified,
  = FINDING #4 (delete loss after chain break; async resync never
  rescheduled after stale-drop/failure; reproduced WITHOUT armed
  faults). Ring-floor Always clean. Designed-loss guards observed
  working (gap re-baseline C0 252→2813; counter-reset re-baseline
  1258→2134); neither pre-registered environmental rule matched —
  the cx class is a genuine third loss channel, SUT-side.
- Anti-vacuity/setup rows 6/6: completed-in-quiet-window 52,
  account-delete 27, sync-row 25, exact-or-absorbed 14, corpus 188,
  runtime account created. Check outcomes: 113 completed / 36 failed
  / 75 skipped / 5 voided / 0 busy — no saturation (~52/hr).
- Fault families 8/8: truncate 193, http 189, response 189,
  listRepos 189, PLC 141, replay 197, inject 103, disconnect 189.
- Report-only: merge-discovery 131 (not rare after all);
  live-reconnect 3→220 (deterministic via disconnect schedules —
  carry-forward closed); drop-counted FLIPPED reached 262;
  drain-backlog unfired (expected); voided-by-restart 5.
- Cold-replay Unreachable fired 3× = FINDING #5 (floor-blind window
  admits raw below-floor cursor; restart precedes in only 1 of 2
  verified moments — the restart model was too narrow). All other
  Unreachables silent, including missing_block.
- Exit codes: only the KNOWN two-variant exit-1 class (23 cx;
  bootstrap i/o timeout 14, armed cursor_loop 15 raw events; both
  signatures log-verified). No panics, no new signatures.
- Baseline: Q12 hello RED at 70/hr (was 44/hr) with the exact
  signature + the pass arm's first 3 firings; ledger exact
  (817 = 542 kills + 275 flips); dice: kill 1-in-3.80, flip
  1-in-8.42, quiet 1-in-14.8; durability checks 174→98 (plausible
  STOP_FAULTS competition; reached-once unaffected). One
  letter-miss: stale-dictionary-id Reachable 2→0 (ms window,
  stage-2 precedent).
- sync_deferred oscillates 0↔1 and re-converges; exact-or-absorbed
  latched 14×; no PLC-restriction regression.
- NEW watch item: built-in "Always: Peak memory usage" red (3 cx /
  12,432 ex; moment 9078911325336701680 @ 496.241) — first run with
  the merged binary; attribute via web report before the next run.

Hypothesis hits: fault families, anti-vacuity, completed-check band,
live-reconnect rise, drop-counted flip, merge-discovery
(smoke-corrected), exit-1 class, guard re-baselining. Misses:
coverage Always not clean (new third loss channel — the finding IS
the deliverable); cold-replay restart model too narrow; peak-memory
newly red; stale-dict-id silent; durability cadence −44%.
