---
sut_path: /home/exedev/jetstream
commit: written before the 60m run; see git log for the exact commit
updated: 2026-08-04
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

## Scorecard (fill in after the run)

TBD.
