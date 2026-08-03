---
sut_path: /home/exedev/jetstream
commit: 4dbe49b33dd804118e6737bf3b422300caf74142
updated: 2026-08-03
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
assertions carry the failure signal.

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

## Deferred

- Merged sim+oracle privileged workload (ground-truth fidelity properties).
- Dictionary rotation machinery and `refreshDict` arms.
- `anytime_` commands (kill, quiet-check, traffic generation).
- The paired same-floor v1-vs-v2 cursor comparison.
- requireHello, options_update, filter (collections/DIDs) coverage.
