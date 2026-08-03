# firehose-ground-truth-coverage

Evidence for the catalog property of the same slug.

## What led here

Every one of the catalog's 25 existing properties is **relative**: differential
(reference subscriber vs. test subscriber, v1 vs. v2, replay vs. live),
internally consistent (re-fold the archive against itself), structural, or a
metric threshold. The only use of ground truth anywhere is one repo's fold above
one tombstone in `resync-tombstone-never-outlives-its-replacement-set`.

That inverts the harness's own methodological rule. Issue #35's body (verified
verbatim, line 72 of the issue body):

> The oracle observation tiers must keep **expectations independent** of the
> system under test: ground truth is derived from simulator world state +
> firehose history, never from the client or server. The client (#77) and
> `atmos` are shared-code blind spots.

A differential between two jetstream subscribers passes for *any* uniform
transformation defect — a wrong zstd dictionary, a payload re-encode, a segment
column decode off-by-one, a `DisplayTimeUS` regression — because both sides sit
downstream of it. This property is the absolute check that closes that.

## Mechanism

> **Rewritten for Q6 (2026-08-02).** The simulator and the oracle workload are
> **one process**. There is no `/_oracle` control plane, no
> `GET /_oracle/expected-eventlog`, and no transport at all on the *expected*
> side — the workload holds the `*world.World` as a Go pointer. Everything below
> that used to be phrased as an endpoint is now a direct call. The **observed**
> side still crosses the wire, because jetstream is a separate container.

`oracle.ExpectedEventLogFromFirehose(w, cursor, limit)`
(`internal/oracle/expected_eventlog.go:21`) decodes the simulator world's own
firehose frames and expands them into `[]EventLogRow`, including the per-record
`create_resync` rows a `#sync` frame implies (`expectedSyncReplacementRows`) and
excluding rows the `AdversarialLedger` marks as contractual gate drops. It is
backed by `w.FirehoseRange` (exported, `world/world.go:100`). Both are **direct
in-process calls** from the merged binary — the world pointer it constructed is
the same one it reads.

The observed side is `oracle.NormalizeEventLog(events []ObservedEvent)`
(`internal/oracle/eventlog.go:~160`), which reduces payloads to a length plus a
SHA-256 prefix, over `[]ObservedEvent` (`internal/oracle/model.go:36-46`) the
workload builds by folding `listSegments`→`getSegment`/`getBlock` and decoding
with the public `segment` reader. `ObservedEvent`'s fields are all exported
public `segment` types, so no new SUT surface is needed for this side either.

**What the merge deletes from this property's design, specifically:**

- the digest-then-drill-down protocol invented to avoid shipping the expected log
  over HTTP;
- the ~20 MB-per-fetch JSON payload analysis (`EventLogRow`'s JSON tags are now
  decoration for this purpose, not a transport contract);
- HTTP pagination against the firehose ring, and with it the *transport-induced*
  form of the ring-coverage trap — see the reduced form of that open question
  below;
- the false-positive source where a workload↔simulator partition would break
  ground-truth reads for reasons unrelated to jetstream. The world can no longer
  be partitioned away from its reader.

**What the merge does *not* change:** the seq-space problem below. It is a
property of `internal/oracle`'s API surface and of `segment.Event`, not of the
process boundary, and it survives intact.

## Relationship to `Compare` after Q18

Q18 dropped `archive-root-matches-authoritative-commit` on the warrant that
`Compare` against `GroundTruthFromWorld` is sufficient. That is precise about
*record content* and leaves this property carrying the rest. Verified:
`Compare` (`internal/oracle/compare.go:13`) is a **final-state record-set**
comparator — per DID, per `(collection, rkey)`, payload equality plus
extra/missing — and its own comment says `Rev` is deliberately excluded because
"per-event rev correctness is therefore owned by the EVENT-LOG tier." So
`Compare` cannot see a missing `#account` delete, a missing `#identity` row, or a
missing `sync` tombstone at all: those are not records. **The two are
complementary, and after Q18 they are the only two absolute checks left.** Run
both from the merged container over the same archive fold — `Reconstruct(events)`
and `NormalizeEventLog(events)` take the same `[]ObservedEvent` slice, so the
second comparison is nearly free once the first has paid for the download.

## The seq-space problem — verified, and it survives the merge

`ExpectedEventLogFromFirehose` stamps the **simulator's firehose seq**:

```go
for i := range segEvents {
    segEvents[i].Seq = uint64(evt.Seq)      // expected_eventlog.go:49
}
```

The observed side carries **jetstream's local seq**. The only bridge in the
codebase is:

```go
func (r *eventLogRecorder) RowsByUpstreamCursor(after, through int64) []EventLogRow {
    ...
    ev.Seq = uint64(ev.UpstreamRelayCursor)   // eventlog.go:~138
```

`eventLogRecorder` is an **unexported type** and `RowsByUpstreamCursor` an
**unexported method**. Every call site is in a `_test.go` file
(`frame_fault_test.go:130,289,353,359`, `harness_test.go:748`,
`replay_fault_test.go:97`, `eventlog_test.go:320,334`), and the only feed is an
in-process Go hook: `live.Config.OnEvent` (`internal/ingest/live/config.go:157`)
wired in the harness as `OnBootstrapLiveEvent` / `OnSteadyStateEvent`
(`harness_test.go:294-305`).

The field it depends on is deliberately non-exportable
(`segment/event.go:70-74`):

> `UpstreamRelayCursor` is the relay subscribeRepos cursor that produced this
> event. It is carried in memory for internal consumers … **it is not on any
> subscriber wire and the current segment block format does not persist it.**

**Two independent blockers, and Q6's merge removes neither.** (1) The method and
its receiver type are **unexported in package `oracle`**, so a `cmd/` binary that
imports `internal/oracle` cannot call them however co-located it is. (2) The only
feed is `live.Config.OnEvent`, an **in-process jetstream hook** — and jetstream is
still its own container, on the other side of the one boundary the merge did not
remove. Merging the simulator into the workload moved the *world* into reach; it
did nothing for a hook that lives inside the SUT.

Consequences for the merged workload, each read off the function's own doc
or body:

| Checker | Usable from the merged workload? | Why |
|---|---|---|
| `CompareEventLogCoverage` | **Yes** | Its doc: "Coverage matches on the full row key (kind+did+collection+rkey+rev+payload-hash, but NOT seq), so it is seq-space-agnostic: callers should zero the Seq field on both sides (the on-disk jetstream-seq is not comparable to a model-derived expectation)." |
| `CompareEventLogs` | No | Compares `want[i] == got[i]` on the whole struct, `Seq` included. |
| `CompareEventLogMultiset` | No | Sorts with `compareEventLogRows`, whose first key is `Seq`, then delegates to `CompareEventLogs`. |
| `CompareEventLogsCompacted` / `…CompactedMultiset` | No | `filterCompactedExpectedRows` keys every decision on `row.Seq <= watermark` in **jetstream's** seq space. Firehose-derived rows do not carry that seq, so the filter cannot be driven from them at all. |

So the campaign form of this property is **loss-sensitive and
duplication-blind**, and asserts nothing about order. That is a real reduction
in power versus the in-repo oracle tier, and it is why the catalog entry says
"is present" rather than "is present exactly once, in order". Note that
duplication-blindness costs less than it looks: Q11 established that duplicate
rows are **spec-licensed** (`docs/README.md:64-66`, `specs/invariants.md:15`), so
a duplication-sensitive comparator here would be asserting past the contract
anyway. Order remains a genuine loss.

## The two window bounds, and why both are needed

**Upper bound — durability.** The expected log must be trimmed to events
jetstream has actually had a chance to persist, or ingest lag reads as loss.
`jetstream_livestream_upstream_cursor` (`internal/ingest/live/metrics.go:131-135`,
"Last persisted upstream relay cursor") is set in the **post-commit** callback of
`onDurableBatch` (`internal/ingest/live/consumer.go:392`), i.e. after the pebble
batch that carries `relay/cursor` has committed. That makes it exactly the right
bound: every expected row at firehose seq ≤ C is durable-or-lost, never
in-flight.

**Lower bound — the merge filter.** During bootstrap the live consumer writes to
`backfill/live_segments`, and the merge phase filters those rows through
`shouldKeep` (`internal/ingest/orchestrator/merge_filter.go:44-57`), which drops
a row when the DID's `repo/<did>.Backfill.Status == complete` and
`ev.Rev <= st.Backfill.Rev`. `isBackfillRevFilteredKind` covers commit kinds
**plus `KindSync`**, and `segment.KindDelete.IsCommit()` is true — so
bootstrap-era `delete` and `sync` rows are *legitimately* absent from the final
archive. The assertion therefore has to start above the cutover.
`jetstream_orchestrator_phase` (`internal/ingest/orchestrator/metrics.go:83-85`,
"3=steady_state") plus a concurrent read of `upstream_cursor` gives a
conservative C0. Conservative in the safe direction: C0 sampled slightly late
shrinks the window rather than admitting rows the filter was entitled to drop.

**Kind restriction — compaction.** Because `CompareEventLogsCompacted*` cannot
be driven here, `create` / `update` / `create_resync` rows must be excluded:
compaction legitimately erases superseded materializations. `delete`, `account`,
`identity`, `sync` are retained forever — confirmed by
`filterCompactedExpectedRows`, which only ever drops rows whose `Kind` is one of
`create`, `update`, `create_resync`.

## Fault-domain consequence of the merge (Q6)

The merged container is **both** the upstream relay and this property's reader.
Faults are container-level, so a partition or throttle on the
sim+workload ↔ jetstream link disrupts the upstream feed and the archive read
**simultaneously and inseparably**. Three things follow:

1. **The comparison belongs in a quiet window.** Scope it to
   `ANTITHESIS_STOP_FAULTS`, which is where it was already headed — the durability
   bound `C` is only meaningful if jetstream is actually receiving, and a partition
   freezes `C` while the archive read fails for the same reason.
2. **The catalog's "a partition on the workload↔jetstream link during the archive
   read pushes the observed side through the loss path
   `backfill-loss-is-never-silent` covers, so the two cross-check" angle is now
   wrong as written.** That cross-check needed two independently faultable
   readers. After Q6, `backfill-loss-is-never-silent` lives in the **thin client
   driver**, whose link to jetstream is a *different* container pair. The
   cross-check still exists, but it is now across containers rather than across
   two reads by the same one — and the thin client cannot see world ground truth,
   so it contributes only its own relative check. Re-derive the angle accordingly:
   this property's Antithesis value is the **absoluteness plus the crash-kill
   durability bound**, not fault-steered read paths.
3. **The privileged container must never be killed** (Q6). Any accumulation this
   property does — the running expected-log fold, the ring-coverage watermark — is
   held in a process that has no restart story, by design. If that ever changes,
   the accumulation needs a checkpoint, the same problem
   `subscriber-seq-content-stable-across-restart` has for its `seq → payload-hash`
   map in the thin client.

## What goes wrong if it is violated

A missing `account`-delete row means a consumer never learns the account was
deleted and serves its records forever — a deletion-compliance failure, not
staleness. A missing `sync` row means the DID's resync tombstone never lands, so
stale materializations are never superseded. And because the check is absolute,
a violation localises differently from every existing property: it says
"jetstream's archive disagrees with what upstream published", not "two
jetstream readers disagree".

## Open questions, with what turns on the answer

- **Can order ever be checked?** Only if `UpstreamRelayCursor` becomes
  observable *and* `RowsByUpstreamCursor` is exported. Two shapes for the first:
  persist it in the block format (a format change, `docs/README.md` §3.2
  territory, expensive), or emit it on a debug-only surface. **Q6 did not help
  here** — the blocker was never the process boundary, it was an unexported method
  fed by an in-SUT hook. Until both move, the catalog must not claim ordering.
  (Duplication is deliberately *not* listed as a loss any more: Q11 licensed
  duplicates, so a duplication-sensitive comparator would over-assert.)
- **Can `create`/`update` be brought in?** Only by getting jetstream's
  compaction watermark into the *expected* seq space, which requires the same
  cursor↔seq mapping. A cheaper partial: the world's targeted generators know
  which keys are never re-touched (`AdversarialLedger.ContainsKey` exists
  precisely so honest traffic never mutates a pinned key), so a set of pinned
  `create` rows could be asserted present unconditionally. That covers a
  handful of rows, not the population.
- **Firehose history ring — reduced, not eliminated, by Q6.** The cap is real and
  unchanged: `FirehoseHistory` defaults to **10,000**
  (`internal/simulator/world/config.go:69`, flag `--firehose-history` /
  `JETSTREAM_SIM_FIREHOSE_HISTORY`, `cmd/simulator/main.go:70`), and expected rows
  outside the ring are simply gone. What the merge removed is the *transport*
  cause of falling behind — an in-process `w.FirehoseRange` call costs a slice
  copy, not an HTTP round trip and a JSON decode, so the workload can drain
  continuously and cheaply. Still required: an accumulate-as-you-go discipline
  (which matches `CompareEventLogCoverage`'s at-least-once semantics anyway) plus
  an explicit **ring-coverage guard** — track the lowest cursor the ring still
  holds and fail loudly if it ever passes the workload's accumulation watermark,
  because the silent-narrowing failure mode is unchanged. Raising the ring
  (topology recommends ≥200,000) is now cheap since nothing serialises it.
- **New (Q6): is one merged goroutine draining the ring fast enough under CPU
  throttle?** The trap moved rather than vanishing. The workload now competes for
  CPU with the simulator's own traffic generator *inside the same container*, and
  node-CPU-throttle is an always-on default fault (Q1). A throttled merged
  container can starve the drain loop while the generator keeps publishing. The
  ring-coverage guard above is what detects it; worth a `Sometimes` on "the drain
  watermark came within X% of the ring floor" so the margin is measured rather
  than assumed.

### Investigation Log

#### Does the seq-space mismatch actually block `CompareEventLogs` / `Multiset` / `Compacted*`, and does `CompareEventLogCoverage` really survive?

- Examined: `internal/oracle/expected_eventlog.go` (full), `internal/oracle/eventlog.go` (full),
  `internal/oracle/model.go:36-45`, `internal/oracle/segments.go:231-242`,
  `segment/event.go:1-105`, every call site of `RowsByUpstreamCursor`
  (`grep -rn` across the repo), `internal/oracle/harness_test.go:285-305`,
  `internal/ingest/live/config.go:141-157`.
- Found: expected rows are stamped `Seq = evt.Seq` (simulator firehose seq) at
  `expected_eventlog.go:49`; `RowsByUpstreamCursor` re-stamps observed rows with
  `UpstreamRelayCursor`, putting both sides in the firehose seq space — but the
  type and the method are unexported and all 8 call sites are in `_test.go`
  files. `CompareEventLogCoverage`'s doc comment explicitly instructs callers to
  zero `Seq` on both sides and states it is seq-space-agnostic and
  loss-sensitive/duplication-blind. `compareEventLogRows` sorts on `Seq` first,
  so `CompareEventLogMultiset` is not seq-agnostic. `filterCompactedExpectedRows`
  compares `row.Seq <= watermark` throughout.
- Not found: any exported accessor for `UpstreamRelayCursor` outside the
  in-process hook; any HTTP surface carrying it; any persistence of it in the
  block format (the field's own doc comment denies both).
- Conclusion: the gap brief's prediction is correct in all four particulars. The
  property is scoped to `CompareEventLogCoverage` with `Seq` zeroed, and the
  ordering/duplication limitation is recorded rather than papered over.

#### What bounds the comparison window so ingest lag does not read as loss, and can it be read from outside the container?

- Examined: `internal/ingest/live/metrics.go:125-150,231`,
  `internal/ingest/live/consumer.go:340-395`,
  `internal/ingest/orchestrator/metrics.go:80-130`,
  `internal/ingest/orchestrator/merge_filter.go` (full),
  `internal/ingest/live/config.go:36,65`.
- Found: `jetstream_livestream_upstream_cursor` is a registered gauge set from
  `onDurableBatch`'s post-commit callback, so it reports a cursor whose events
  are durable, not merely received. `jetstream_orchestrator_phase` exposes
  `3=steady_state`. `shouldKeep` drops bootstrap-live rows for commit kinds and
  `KindSync` once the DID's backfill is complete at a `>=` rev, and
  `KindDelete.IsCommit()` is true, so `delete` and `sync` rows are inside the
  filter.
- Not found: any metric or endpoint exposing the merge cutover cursor directly —
  hence the "sample `upstream_cursor` at the first observation of phase 3"
  approximation.
- Conclusion: both bounds are container-observable via `/metrics` on the debug
  listener (`JETSTREAM_DEBUG_ADDR` is a hard prerequisite, as for half the
  catalog). The lower bound is an approximation biased in the safe direction.

#### Is the `/_oracle/expected-eventlog` endpoint actually buildable, and is the existing precedent reachable today?

> **SUPERSEDED by Q6 (2026-08-02).** The endpoint is not being built; the control
> plane is deleted. The empirical findings are kept because they are the
> discriminating evidence that `cmd/simulator`'s `NewHandler` call was the only
> reason the existing hooks were unreachable — which is precisely why the merged
> binary, constructing its own handler with its own `HandlerOptions`, has no
> blocker at all.

- Examined: `internal/simulator/http/handler.go:60-80`, `cmd/simulator/main.go`
  flag surface (`./simulator serve --help`), and an empirical probe of a running
  simulator.
- Found: the mux registers exactly three XRPC methods plus the PLC
  prefix-router. `EnableFirehoseTip` is a `HandlerOptions` field with no flag to
  set it; `simulator serve --help` exposes no `--oracle-control` flag. Empirical:
  `GET /_oracle/firehose-tip` on a live standalone simulator returns
  `404 page not found`, while `GET /xrpc/com.atproto.sync.listRepos` returns 200.
  `w.FirehoseRange` and `w.AdversarialLedger` are exported non-test methods, so
  the handler body is trivial.
- Conclusion: confirms the topology's claim that
  `cmd/simulator/main.go`'s `simhttp.NewHandler` call is the single reason the
  existing hooks are unreachable. The endpoint is ~20 LOC plus the flag.

#### Q6: does merging sim+workload unlock any of the four blocked comparators, and what actually survives?

- Examined: `internal/oracle/expected_eventlog.go` (re-read),
  `internal/oracle/eventlog.go` (`RowsByUpstreamCursor` receiver and export
  status), `internal/oracle/model.go:28-46`, `internal/oracle/compare.go:1-60`,
  `internal/oracle/reconstruct.go:8`, `internal/oracle/groundtruth.go:18`,
  `internal/oracle/segments.go:231-243`,
  `internal/simulator/world/world.go:100` (`FirehoseRange`),
  `internal/simulator/world/config.go:27,69`, `cmd/simulator/main.go:70,94`.
- Found: the merge removes the *transport*, not the *API surface*. `RowsByUpstreamCursor`
  is still an unexported method on an unexported type in package `oracle`, so a
  `cmd/` binary importing `internal/oracle` cannot reach it; and its only feed is
  `live.Config.OnEvent`, which runs **inside the jetstream process** — the one
  boundary that still exists. So all four table rows are unchanged.
  `ExpectedEventLogFromFirehose` and `FirehoseRange` are both exported and become
  direct calls. `Reconstruct`/`NormalizeEventLog` both consume the same exported
  `[]ObservedEvent`, so one archive fold feeds both `Compare` and this property.
  `FirehoseHistory` is confirmed to default to 10,000 with a flag and env var.
- Not found: any exported accessor for `UpstreamRelayCursor`, any change to
  `segment/event.go:70-74`'s "not on any subscriber wire and … not persisted"
  statement, and any in-`oracle` helper that builds `[]ObservedEvent` from HTTP
  (the only builder, `observedEventFromSegment` at `segments.go:231`, is an
  8-field copy the workload must reproduce — trivial, but it is a copy, not reuse).
- Conclusion: Q6's summary is exactly right in both directions. The control-plane
  design work is deleted; the seq-space reduction stands and must keep being
  stated. The one genuinely new thing is that `Compare` and this property now
  share an archive fold, which makes running both the default rather than a
  budget choice — and after Q18 they are the only two absolute checks in the
  campaign.
