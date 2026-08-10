---
sut_path: /home/exedev/jetstream
commit: 463d7df (branch antithesis-dst, stage-4 changes uncommitted on top)
updated: 2026-08-10
---

# Workload notes

Written by the first `antithesis-workload` pass (2026-08-03). Strategy per
the user's steer: **validate the workload machinery and measure state-space
coverage before implementing the catalog broadly.** The main instrument is
a set of `Reachable` probes across the SUT; a probe that stays unreached in
a run is a coverage gap to fix, not a bug.

## What exists

### Driver binary

`antithesis/workload/cmd/workload` — one Go binary, dispatched on argv[0]
via symlinks in `antithesis/test/v1/main/`:

- `parallel_driver_subscribe` — probes the live tip, then draws endpoint
  (v1/v2), compression (plain / zstd / bogus-dict), and one of 13 cursor
  boundary cases; asserts the wire contracts listed in the two implemented
  catalog entries. Bounded: ≤200 events or 60 s.
- `parallel_driver_backfill` — the real thick client (`jetstream.Subscribe`
  with `WithAfterSeq(0)`), swarmed over `WithBackfillOnly`, batch-size menu
  `{1,16,1023,1024,1025}`, and `WithZstdCompression`; asserts batch cursors
  never decrease and `Reachable`-marks sweep completion and re-backfill
  cycles. Bounded: 20–45 s.

All randomness via `antithesis-sdk-go/random`. Commands always exit 0;
assertions carry the failure signal. (Convention: any randomness in Go
workload code goes through the SDK's random module; if a bash template
script ever needs a draw, read `/dev/urandom` — it is deterministic
inside the Antithesis environment. Never `$RANDOM` or clock-derived
seeds.)

### SUT coverage probes (internal/dst, `-tags antithesis` only)

22 probes: cursor resolver (6: v1 clamp, v2 reject, future-seq,
NextSeq==0 `Unreachable`, timestamp floor clamp, translate-opened-segment),
subscribe fan-out (4: zstd negotiated, dict rejected, slow-shed, cold
read), ingest lifecycle (7: merging, steady-state, segment rotated,
compaction pass, compaction rewrite, live reconnect, backfill repo
failure), egress (4: planBackfill, getSegment full, getSegment ranged,
getBlock), plus the bootstrap `ServeStarted`.

## Coverage hypotheses for the run loop (one run at a time)

Expected **reached** under Profile A + this workload: bootstrap, phases,
segment rotation, compaction pair, cold read (16 MiB read log + cursor=1
replays), zstd negotiated, dict rejected, future-seq live-tip,
translate-opened-segment, timestamp floor clamp (via translate clamp path
— check), planBackfill/getSegment/getBlock (thick client), live reconnect
and backfill repo failure (fault-driven).

Expected **unreached** under Profile A: v1 below-floor clamp and v2
below-floor reject (floor never advances past 1 at 36h lookback — needs
Profile B), slow-shed (needs a deliberately stalled reader),
getSegment **ranged** (thick client only ranges on resume-after-fault —
verify), `NextSeq==0` (must stay unreached — it is an `Unreachable`).

Run-loop plan:

1. Run 1 (Profile A, this commit): validate machinery; compare
   reached/unreached against the table above; fix workload gaps.
2. Run 2 (Profile B: `JETSTREAM_CURSOR_LOOKBACK=45s`): flip the two
   below-floor probes to reached; validates the floor-active reachability
   claim from the catalog.
3. Later: stalled-reader mode in the subscribe driver (slow-shed),
   dictionary rotation (Q19), `anytime_kill` DIY node fault.

## Run 1 results (b59dcf07da81dbe93ba59404b4fbf37e-58-10, Profile A, commit 962199d)

All built-ins pass, zero counterexamples. Workload contracts evaluated
115–375 times each. Probe readout vs the hypothesis table:

- **Reached as predicted:** phases (69/70), rotation (64), compaction
  pass/rewrite (70/60), cold reads (37), zstd negotiated (52) + rejected
  (31), future-seq live-tip (33), planBackfill (50), archive sweep
  completed (158), repo download failures (23).
- **Unreached as predicted:** v1/v2 below-floor probes (Profile A),
  slow-shed (no stalled reader yet), `NextSeq==0` stayed unreached (good —
  it is an `Unreachable`).
- **Surprises → workload fixes (applied for run 2):**
  1. `translate-opened-segment` unreached — every static timestamp menu
     value lands outside the sealed witnessed range. Added the
     `mid-timestamp` case: derive a time_us from a replayed mid-archive
     event (via the floor learned from a v2 rejection body when active).
  2. `getSegment whole` unreached while `ranged` hit 50 — the thick
     client's striped downloads are always ranged (hypothesis was
     backwards). Added `parallel_driver_egress`: listSegments + rangeless
     getSegment (+ range menu).
  3. `getBlock` unreached — unfiltered backfills plan whole segments
     only. Added collection-filter draws to the backfill driver.
  4. Live firehose reconnect: 0 across ~70 timelines — platform faults
     never broke the sim↔jetstream websocket. Watch list; the DIY
     `anytime_kill` command is the likely fix.
- Also converted the never-negotiated-binary-frame check from
  `Always(false, ...)` (reads as failing when never evaluated) to
  `Unreachable`.

## Run 2 results (0977023eba52457968e735e91d9c613b-58-10, Profile B, commit c3977e1)

Zero counterexamples; all built-ins green. Probe flips confirmed:
v1 below-floor clamp (19), v2 below-floor reject (28; floor-carry
contract passed 41×), translate-opened-segment (12), timestamp floor
clamp (22), getSegment whole (38, egress driver), egress ranged (148).
Bonuses: too-old re-backfill cycles fired 10× (Profile B squeezes slow
handoffs naturally) and live-reconnect hit 38× — run 1's zero was
rarity, not unreachability. Still unreached: getBlock (collection
filters are too dense to force block-range plans) and slow-shed.

## The slow-shed probe is shadowed by the frame-write timeout

Investigated with a forced stalled reader (`WORKLOAD_FORCE_STALL=1`)
plus metrics sampling and a pprof goroutine dump. Finding: on a clean
network the shed detector's regime is practically unreachable from the
wire.

- A reader that stops (or nearly stops) draining fills its kernel
  receive buffer; Linux SWS avoidance then withholds window updates
  until a large fraction frees, so the next server write blocks well
  past the 5s `frameWriteTimeout` and the handler exits — a write-
  timeout drop, not a shed (`adversarial_drops_total` stays 0).
- The client cannot tell: it keeps reading the ~1500 frames already in
  socket buffers for minutes after the server closed.
- A reader that drains fast enough to keep the window open scans ≥5
  events/s (each websocket read pulls a ~4 KiB bufio fill ≈ 13 frames),
  so it is never adversarially slow.

Consequence: the detector's live regime is a CPU-starved-but-draining
reader — reachable by Antithesis CPU-throttle/thread-pause faults on
the workload container, not by wire-level stalling. The stall mode
stays in the driver as a fault-amplified lottery ticket (one read per
4s), with `JETSTREAM_SUBSCRIBE_SLOW_WINDOW=15s` and
`JETSTREAM_SUBSCRIBE_READ_BATCH=16` in the compose so the detector
samples often enough inside a run. Expect the shed probe to stay
unreached in fault-free timelines.

**Worth reporting upstream:** for wire-slow readers the adversarial
shed detector is shadowed by `frameWriteTimeout`; if the detector is
meant to catch them, it needs to observe blocked-write time, not only
scan rate.

## Run 3 results (cd2e5575290e8167642b55eb7f668af2-58-10, Profile A + slow-window 15s + read-batch 16, commit d1c2d8f)

Zero counterexamples; built-ins green. Every hypothesis confirmed:

- **getBlock: 32 ✓** — the DID-filter fix works.
- **Slow-shed: 0** — consistent with the frame-write-timeout shadowing
  analysis; no throttle fault landed in the narrow draining regime.
- Below-floor probes, timestamp floor clamp, floor-carry, re-backfill
  cycles: all reverted to unreached under Profile A, exactly the
  documented per-profile split (all were reached in run 2).
- Live-reconnect: 0 this run (38 in run 2) — reachable but
  fault-timing-dependent.

## Coverage verdict after three runs

Every probe except `an adversarially slow subscriber was shed` has been
reached in at least one run, both `Unreachable`s stayed unreached, and
the two per-profile probe sets flip exactly as the catalog's
reachability analysis predicts. The workload machinery is validated;
the shed probe has a documented structural explanation. Run profiles
should keep alternating A/B until the `anytime_` fault commands land.

## Stage 2 (2026-08-08)

Dictionary rotation landed: two binaries in one server image (bytes-4-8
ID patch, build-verified), marker-file entry script,
`anytime_flip_dictionary` (1-in-8 dice, quiet-suppressed, A→B→A
double-flip relayed via the entry script), probes at both `refreshDict`
arms, a stale-real-id rejection probe in the raw driver, and a
rotation-crossing cursor bound in the backfill driver.

## Stage 4 (2026-08-10) — the merged sim+oracle privileged workload

`cmd/simoracle` is the new in-module binary: `simoracle serve` replaces
`simulator serve` as the simulator container's main process (Dockerfile
stage `simoracle`, compose target/image changed; hostname stays
`jetstream-simulator`; :7777 still binds only after world seeding, so
the healthcheck contract holds). One process holds the world pointer,
the checkers, and a loopback-only control listener (127.0.0.1:7778 —
never on the docker network) with `POST /run-ground-truth-check`,
`POST /seed-markers`, `GET /status`, `GET /healthz`.

What runs inside serve mode (errgroup, simulator shutdown discipline):

- **firehose drain** — accumulates `ExpectedEventLogFromFirehose` rows
  restricted to retained kinds; owns the loud ring guard `Always` and
  the backlog `SometimesGreaterThan` pressure gauge. At check time,
  delete/account/identity rows get strict coverage; sync rows get
  absorption semantics (`coverSyncRows` — exact, absorbed by a
  same-DID higher-rev sync row, or deferred to the trace), because a
  fault-failed inline resync legitimately defers or stale-drops a sync
  row while the durable cursor passes it (empirically verified; see
  the evidence file's stage-4 log entry).
- **settling sampler** — C0 at first phase-3, `(C, listing)` samples
  promoted to `settledU` by a strictly-later seal; discards on
  restart/phase-exit/regression; gap-driven C0 re-baseline.
- **fault armory** — application-protocol FaultPlan arming (initial
  pre-listener burst so bootstrap consumes the getRepo-family faults,
  then SDK-random top-ups); Reachables fire from fired-counter deltas,
  never at arming; SwallowNext is never armed (coverage FP).
- **marker pump** — steady-state account-delete / #sync / status /
  identity markers. #sync markers ride dedicated HIDDEN accounts with a
  durable-cursor gate; see the coverage-FP audit at the top of
  `cmd/simoracle/markers.go` — it documents why honest no-op syncs,
  reactivate markers, and traffic-account sync lies are all banned.
- **discovery trigger** — creates ONE roster-visible account
  (`world.AddVisibleAccountForTest`, new) when the final bootstrap
  listRepos page is observed (fallback: 60s after first request), which
  flips the merge-discovery probe. Verified locally: created with
  `getrepo_served=0` and discovered
  (`merge_dids_discovered_post_bootstrap_total 1`).

Test commands (same argv[0]-dispatch convention, symlinked in the
simoracle image's `/opt/antithesis/test/v1/main/`):

- `anytime_ground_truth_check` — 1-in-8 draw, 60s `ANTITHESIS_STOP_FAULTS`
  quiet window (sizing arithmetic in main.go: 25s server-side attempt cap
  × up to 3 attempts under a remaining-budget guard; unset ⇒ proceed;
  refused ⇒ abort), loopback call, retried while the serve process
  reports `voided`. Guards scraped pre/post each attempt include
  `sequence_gaps_total` and `verify_queue_dropped_events_total` — both
  designed-loss counters also drive tip-based C0 re-baselines in the
  sampler (unit-tested in `cmd/simoracle/coverage_test.go`).
- `first_seed_markers` — one-shot live adversarial corpus (op lies,
  hidden-account sync lie, identity/status markers); the serve process
  is idempotent against client retries. Backfill lies are seeded by
  serve mode pre-listener (their generator requires pre-bootstrap).

Conventions added: SIMORACLE_* env vars are safe in the simulator
container (no `cmd/jetstream` env rejection there). Force/local-only
env vars: `SIMORACLE_FORCE_CHECK=1` (bypass the check's dice gate),
`SIMORACLE_FULL_COMPARE=1` (trace-only final-state Compare/Reconstruct
after a completed check; holds full payloads — leave off in runs).
`ANTITHESIS_OUTPUT_DIR` gates `oracle-trace.jsonl` (O_APPEND; no-op
when unset). World changes: roster-visible extra accounts
(`AddVisibleAccountForTest`, lock-free roster snapshot), and the
sync/silent-create generators now accept extra-account indices (hidden
accounts could already author targeted commits).

Known baseline wart (pre-existing, not stage 4): `just lint` fails on
pristine `antithesis-dst` with 11 issues in
`antithesis/workload/cmd/workload/main.go` (errcheck/noctx/staticcheck);
stage-4 packages lint clean.

## Deferred

- ~~Merged sim+oracle privileged workload (ground-truth fidelity properties).~~ (stage 4)
- ~~Dictionary rotation machinery and `refreshDict` arms.~~ (stage 2)
- `anytime_` commands (kill, quiet-check, traffic generation) — kill and
  quiet-durability landed earlier; a general traffic-generation command is
  subsumed by the marker pump.
- The paired same-floor v1-vs-v2 cursor comparison.
- requireHello, options_update, filter (collections/DIDs) coverage.
- `GenerateVerifierRejectedCommitForTest` corpus coverage and the
  survivors-clause `Always` (unrepresentable-data property) — next stage;
  the gate counters and ledger plumbing are in place.
