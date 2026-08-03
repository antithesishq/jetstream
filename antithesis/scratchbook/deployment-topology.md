---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: User opted in to the issue tracker. Checked for documented deployment/topology guidance and for the sizing and config pathologies that drive the configuration section (#289 readable-log retention, #300 active-region cost, #302/#303 bloom heap, #278–#281 shutdown/debug-listener changes).
  - path: https://github.com/paradedb/paradedb/tree/main/dst
    why: The pattern chosen for the SDK wrapper (Q2) — a crate whose whole surface compiles to nothing when its feature is off. Inspected directly to derive the Go build-tag translation.
---

# Deployment topology

**Rewritten 2026-08-02 after the maintainer interview** (`open-questions.md` Q1–Q21).
The plan is now materially simpler than the pre-interview draft: the HTTP control
plane is gone, the simulator needs no new endpoints at all, and the second Docker
image was replaced by a four-byte edit.

Designed to the user's original steer: **reuse the existing harness and images rather
than building from scratch.** That steer holds up. Two findings make reuse cheap:

1. **The oracle's checker library is already a plain Go library.** No non-test file in
   `internal/oracle` imports `testing` (verified two ways). Its 18 non-test files
   export the full checker API, so an in-module `cmd/` binary imports them directly —
   no `go test -c`, no `testing.T` shims, no output parsing. **13 of 16 checker groups
   reuse verbatim.**
2. **Merging the simulator with the workload removes the hardest seam entirely** (Q6).
   Ground truth becomes a Go pointer instead of a serialization protocol.

## Topology

```
+---------------------------+   +------------------------------+   +---------------------------+
| jetstream                 |   | sim + oracle workload        |   | thin client driver        |
| role: service (SUT)       |   | role: dependency + privileged|   | role: unprivileged client |
|                           |   |       client                 |   |                           |
| image: EXISTING Dockerfile|   | image: same Dockerfile, +2    |   | image: NEW                |
|   (+ a 2nd binary, Q19)   |   |   lines to add the binary     |   |                           |
|                           |   |                              |   |                           |
| jetstream serve           |   | one process holding BOTH the |   | real Go client + raw HTTP |
|  :8080 public XRPC +      |   | world and the checkers:      |   | /opt/antithesis/test/v1/  |
|        /subscribe /status |   |  - :7777 PLC + PDS + relay   |   | checks only against       |
|  :6060 debug /metrics     |   |  - GroundTruthFromWorld(w)   |   | server-advertised state   |
|        (MUST be enabled)  |   |    by Go pointer             |   |                           |
|                           |   |  - drives world + FaultPlan  |   | freely faultable          |
| MUST NOT hold assertions  |   |  - polls /metrics            |   |                           |
|                           |   | NEVER KILLED (holds world)   |   |                           |
+------------+--------------+   +--------------+---------------+   +-------------+-------------+
             |                                 |                                 |
             |<-- getRepo / listRepos / PLC ---|                                 |
             |<-- ws subscribeRepos -----------|                                 |
             |<-- ws /subscribe (fidelity) ----|                                 |
             |<-- GET :6060/metrics -----------|                                 |
             |                                                                   |
             |<-- planBackfill / getSegment / getBlock / listSegments -----------|
             |<-- ws /subscribe, /subscribe-v2 ----------------------------------|
```

Three containers, one replica each.

### Why this split

Antithesis faults are **container-level**: everything in a container shares one fate,
so no fault can fall *between* two services in the same container. That single
constraint, plus the ground-truth boundary, determines the shape.

- **`jetstream`** — the SUT. Non-negotiable.
- **`sim + oracle workload`** — merged (Q6). The control plane existed *only* to cross
  a process boundary; deleting the boundary deletes the control plane. This container
  is both the **upstream** (it *is* the relay/PDS/PLC jetstream ingests from) and a
  **privileged client** that knows what it published and can therefore assert absolute
  fidelity. It must stay separate from `jetstream`, or every upstream fault becomes
  unreachable and the live-consumer reconnect/resume surface disappears.
- **`thin client driver`** — an **unprivileged** client with no special knowledge. It
  exists so the **client↔jetstream** fault direction stays independently faultable.
  That direction matters specifically because the in-repo oracle admits it does not
  cover it (`client_observer_test.go:150-156`: "the swarm faults target the upstream
  relay→jetstream path, not the client→jetstream path"). Merging it into the
  privileged container would make client-path faults indistinguishable from
  upstream-path faults and re-inherit that gap.

**Two client populations, differing in vantage point** — which is what determines both
what each may assert and what may safely be done to it:

| | sim + oracle workload | thin client driver |
|---|---|---|
| Role | upstream **and** reader | reader only |
| Knows | ground truth (it published the events) | only what the server advertised |
| Asserts | absolute fidelity | relative / self-consistency |
| Also does | drives the world, arms `FaultPlan`, submits the import, polls `/metrics`, issues the DIY kill/SIGTERM | drives downloads and subscriptions, incl. the pathological peer |
| Fault posture | **must never be killed** — holds the world | freely partitioned, throttled, disconnected |

Property split, approximately: fidelity, liveness, import, and marker-generation
properties in the privileged container; serve-path, cursor, egress, cutover, and
isolation properties in the thin client.

### Why not more containers

- **No fourth container for consumer isolation.** `consumer-isolation-under-pathological-peer`
  needs one pathological consumer alongside N honest ones, which *looks* like a split
  but is not: the pathology is a **query parameter** (`?cursor=N` into the
  active-flushed region), not a fault, so nothing needs injecting between them. A
  container would let Antithesis *fault the adversary*, making it weaker and
  inconsistent — the adversary must be a controlled variable, and a container is by
  definition a fault domain. The confound is removed instead by measuring paired
  windows inside one `ANTITHESIS_STOP_FAULTS` period and holding connection count
  constant by **mode-switching one client**, which co-location makes easier. Two
  riders: the pathological client must drain frames **without JSON-decoding** them, so
  it consumes strictly less workload CPU than the honest client it replaced; and the
  workload must discard any window containing an unexplained wall-clock gap in its own
  scheduler.
- **Replica count is 1 jetstream.** No consensus, no replication, no leader election;
  `docs/README.md` §6 records the replication design as DROPPED. A second replica adds
  state space for zero coverage.
- **A known ceiling, not a day-1 change:** PLC, PDS, and relay are *one* mux in *one*
  process (`internal/simulator/http/handler.go:60-80`), so jetstream can never be
  partitioned from PLC while the relay stays reachable — every identity-resolution
  fault arrives with a relay fault. Splitting the simulator is not currently possible
  because `world.New` holds an exclusive pebble lock on one data dir.

## Faults available (Q1)

The tenant has the **default fault set**: network faults, congestion, partitions,
asymmetric bad-node, node hang, and CPU throttling. Beyond that:

- **Node termination is DIY**, triggered by the workload from an `anytime_` test
  command. This is **better than a platform fault** for two properties: a
  workload-timed kill can be *aimed* at the fsync→pebble-commit window (fire it right
  after a block-flush metric ticks) where a random platform kill cannot. It also makes
  `bounded-shutdown-with-wedged-subsystem` non-vacuous, because the workload knows
  which signal it sent.
- **Clock faults are punted.** Consequences: the wire clause of the `witnessed_at`
  property is out of scope (its SUT-side manifest clause is unaffected and, per Q10,
  the property is really about *concurrency* anyway); `cutover-seam-monotonic-and-gapless`
  loses its headline clock path and falls back to its documented approximation — an
  `anytime_` fault restarting jetstream with a smaller `--cursor-lookback`, which moves
  the lookback floor without moving the clock; and `shed-subscriber-resumes-without-loss`
  loses its clock arm, which evaluation had already found to be unit-test territory.
- **Disk faults are descoped (Q7)** — Antithesis has no good ENOSPC. This is a division
  of labour, not a gap: `segment.IOFaultInjector` already injects a chosen errno at a
  chosen (op, ordinal) and the existing segment-fault tier drives ENOSPC end-to-end.
  Compaction-failure properties induce failure by ctx-cancellation and crash instead.
- **Thread pausing** requires coverage instrumentation, which the SDK decision (Q2)
  now makes available.

**A distinction the vacuity analysis depends on:** a *platform* fault that is absent
from the tenant reports a silent PASS, whereas a *workload-implemented* fault that
never fires is detectable by the workload itself — and should be asserted on.

## Images

### The platform constraint

Per the Antithesis Go SDK and instrumentor docs, a binary built with `CGO_ENABLED=0`
cannot report to Antithesis, and instrumented code gains a dynamic dependency on
`libvoidstar.so` injected via `/etc/ld.so.preload`. The existing `Dockerfile` is
`CGO_ENABLED=0` + `-extldflags=-static` + `gcr.io/distroless/static-debian12:nonroot`.
(The inference that a fully static binary has no loader to honour `ld.so.preload` is
ours, not a documented statement.)

| Container | Image | Change needed |
|---|---|---|
| `jetstream` | **Existing Dockerfile** | Add an instrumented build variant (below) and, for Q19, a second binary built from a byte-patched dictionary. Distroless/no-shell is fine — it hosts no test template and Antithesis never requires a shell. |
| `sim + oracle workload` | **Same Dockerfile, +2 lines** | Build a new `cmd/` target that links `internal/simulator/world` **and** `internal/oracle` in one main package (both in-module, so this is a `cmd/` target, not a new module). Verified: `CGO_ENABLED=0 go build ./cmd/simulator` already produces a 30 MB statically-linked ELF, and `.dockerignore` does not exclude `internal/simulator`. This container needs the SDK, so build it instrumented. |
| `thin client driver` | **New Dockerfile, `CGO_ENABLED=1`** | `golang:1.26.5-bookworm` build stage → `antithesis-go-instrumentor` (cataloging is required for the assertion types to work) → `CGO_ENABLED=1 go build` → runtime on a **glibc** base (`distroless/base-debian12:nonroot`, not `static`). Copy `*.sym.tsv` to `/symbols/`. Test commands are the compiled binary or thin symlinks; no shell needed. |
| config image | New, trivial | `FROM scratch` + the compose file and `.env`. |

### The `internal/dst` wrapper (Q2)

The SDK is approved on the condition that it **compiles cleanly out of the default
build**, following paradedb's `dst` crate — whose `Cargo.toml` states the contract
exactly: *"Off by default the crate compiles to nothing; `enabled` links the SDK +
coverage shim."* Its mechanism is a paired-definition discipline: every public item
written twice, once real under the feature and once empty under its negation.

**Go translation:** an `internal/dst` package with `dst_enabled.go`
(`//go:build antithesis`) and `dst_stub.go` (`//go:build !antithesis`), both exporting
the same API, with the SDK import appearing only in the enabled file. Production code
calls `dst.Always(...)` / `dst.Sometimes(...)` / `dst.Reachable(...)` /
`dst.Unreachable(...)` and never imports the SDK directly — which also keeps assertion
sites reviewable as ordinary jetstream code.

Two things worth stealing beyond the compile-out mechanism:

- **`GhostState`** — state that exists only when DST is enabled. Directly useful here:
  the `seq → payload-hash` map, the adversarial-ledger mirror, and the
  per-`goroutineRoot` exit-latency timers all allocate nothing in the stub build.
- **The paired-definition discipline itself**, which is what makes "assertions are safe
  in production code" auditable — a reviewer sees the no-op arm beside the real one.

**One caveat that does not exist in Rust:** a Go build tag removes the SDK from the
*compiled binary* but **not from `go.mod`/`go.sum`** — `go mod tidy` resolves across
build-tag configurations. So this satisfies "not linked into the shipped artifact" but
not "absent from the module graph." If `AGENTS.md`'s whitelist means the latter, the
routes are a separate module under `antithesis/` with its own `go.mod`, or vendoring
the shim. Logged as a follow-up, not a blocker.

**Build variants:** same `Dockerfile`, one extra build arg flipping `-tags antithesis`
+ `CGO_ENABLED=1` + a glibc base. The default build path stays byte-for-byte what ships
today.

**A free win:** `go list -deps ./cmd/jetstream` confirms the production binary does
**not** depend on `internal/client`, so client-side SDK assertions cost nothing in the
SUT image regardless.

### Dictionary rotation without a second image (Q19)

`/subscribe-v2`'s dictionary is `//go:embed`-ed with `DictionaryV2ID` parsed at init
(`internal/subscribe/compress.go:75-104`); there is no flag, env var, or file override.
Rather than build a second image, exploit the wire format: `zstddict.ParseID`
(`internal/zstddict/zstddict.go:15-30`) reads only the RFC 8878 header — magic in bytes
0–4, then `binary.LittleEndian.Uint32(dict[4:8])` as the ID.

So copy the embedded blob, **overwrite bytes 4–8** with a different nonzero uint32, and
rebuild as a second binary. Identical compression content, different ID — all rotation
semantics require. One image containing `jetstream-dictA` and `jetstream-dictB`,
entrypoint selecting by a marker file, and an `anytime_` command that flips the marker
and restarts. ~4 lines of Dockerfile between two `go build`s.

That reaches **both** `refreshDict` arms: refetch-and-reconnect-compressed fires on the
first reconnect after a flip; shed-compression-permanently fires on a network fault in
the 400→refetch window or a fast A→B→A flip. `testing/dicttrain` cannot help — it needs
100k+ frames from a live `/subscribe-v2` and shells out to the `zstd` CLI.

### `setup_complete` on a shell-less container

Append one JSONL line to `$ANTITHESIS_OUTPUT_DIR/sdk.jsonl`:
`{"antithesis_setup": {"status": "complete", "details": {}}}`. A pure-Go
`os.WriteFile` — works with CGO off, no shell, no SDK. Emit it from the **thin client
driver only**; the first message from any container wins, and multiple emitters cause
faults to start during initialisation.

## Ground truth, in-process

`oracle.GroundTruthFromWorld(w *world.World)` needs the world in-process, and
`world.New` opens pebble with an exclusive lock. The merge satisfies that directly, so
`Compare` runs on **full payloads** with no digest protocol.

**One finding survives the merge and constrains which comparators work.**
`ExpectedEventLogFromFirehose` stamps the **simulator's** firehose seq while
`NormalizeEventLog` carries **jetstream's** local seq. The only bridge is
`RowsByUpstreamCursor` — an unexported method on an unexported type, fed by an
*in-process jetstream* hook, which the merge does not provide — and
`segment/event.go:70-74` states `UpstreamRelayCursor` "is not on any subscriber wire and
the current segment block format does not persist it." Therefore:

- `CompareEventLogCoverage` **works** — its own doc mandates zeroing `Seq`; it is
  loss-sensitive, duplication-blind, order-blind.
- `CompareEventLogs` / `CompareEventLogMultiset` **do not** — they compare `Seq`.
- `CompareEventLogsCompacted*` **cannot** be driven from firehose-derived rows at all,
  because their filter keys on a jetstream-space watermark. **This retires the earlier
  "free win" claim** about closing the compaction over-drop gap that way.

Two container-observable bounds make the surviving comparison defensible:
`jetstream_livestream_upstream_cursor` (durable, set post-commit) and
`jetstream_orchestrator_phase`.

## Checker reuse

**13 of 16 checker groups reuse verbatim:** `Compare`, `Reconstruct`,
`CheckStructuralInvariants`, `CheckCompacted`, `NormalizeEventLog`,
`CheckFoldConvergence`, `NewTrace`/`Trace.Record`, `ConfigFromEnv`,
`ExpectedDropFloors`, and `CompareEventLogCoverage` (see the seq-space caveat above for
the rest of the `CompareEventLog*` family).

- **Already container-native:** `ScrapeDropCounters` takes an `*http.Client` and a base
  URL and parses `/metrics`.
- **Needs adaptation:** `ClassifyCompactedFailure` — its DURABLE-vs-SERVING verdict
  re-runs the check on disk; the pattern survives but the disk arm becomes a second
  HTTP surface. `ObserveSegments*` needs the data dir — replace with the thick client's
  full backfill stream plus `listSegments`, and keep `checkSegmentStructure` /
  `segment.VerifySealedMetadata` for validating a *downloaded* segment file.
- **Now trivial (was the control plane's job):** `GroundTruthFromWorld`,
  `BuildSwarmFaultPlan`.
- **Point `Trace` at `$ANTITHESIS_OUTPUT_DIR/oracle-trace.jsonl`** — `.jsonl` files
  there are ingested as structured events, preserving the repo's diagnostic story and
  incidentally fixing the complaint that traces are destroyed on exit.

## Fault seams: what Antithesis replaces, what stays

| Existing seam | Verdict |
|---|---|
| SIGKILL restart tier (7 named crashpoints) | **Largely redundant**, and the DIY kill is broader — it can fire anywhere, and can be *aimed* at a durability window. Keep the tier in CI as the deterministic regression net. |
| strict-mem power-loss VFS | **Stays uniquely valuable.** SIGKILL and a container kill both preserve the OS page cache; strict-FS reset proves the written-vs-synced boundary, which is the fsync-before-pebble invariant itself. **Do not retire.** |
| `store.FaultInjector` / `segment.IOFaultInjector` | **Stays uniquely valuable**, and Q7 makes it load-bearing: it is now the *only* ENOSPC coverage, since Antithesis cannot inject disk faults. |
| `FaultPlan` → `SetSubscribeReposDisconnectSchedule` | **Redundant** — fires at a deterministic per-connection frame count, so never at the deciding moment. Retire from the container harness. |
| `FaultPlan` → `AddGetRepoCARTruncations` | **Stays uniquely valuable** — a 200 with a short CAR body is #53/#168, and a truncation on a block boundary yields a clean `io.EOF` unreachable by packet-level faults. |
| `FaultPlan` → `AddGetRepoHTTPFailures`, `AddGetRepoResponseFault`, `AddListReposFault`, `AddPLCFault`, `SetSubscribeReposReplaySchedule`, `SetSubscribeReposInjectSchedule` | **All stay uniquely valuable** — application-protocol faults. Antithesis drops and delays packets; it never synthesises a valid-but-wrong response. Now **direct Go calls** rather than an HTTP endpoint. |
| `SwarmFaultPlan.CheckWithinRetryBudget()` / `Unfired*` | **Keep the idea, retire the bound.** Antithesis does not respect atmos's retry budget, so the untested budget-exceeding regime becomes the default. `Compare`-based assertions must therefore be gated on a quiet period. |

## Do not port

1. **The `testing/synctest` bubble.** The default oracle tier runs the whole runtime in
   one bubble with a fake clock and `net.Pipe` — no sockets — and network I/O is
   explicitly not durably blocking. Only one bubble per process is allowed, and the
   package-global zstd encoders must be warmed outside it. **Mutually exclusive with a
   container topology; keep both, in different lanes.**
2. **Phase barriers as synchronisation.** `BarrierBeforeCutover` exists to fix harness
   flakiness by adding a gate production does not have. Porting it would make cutover
   *less* adversarial in the one environment built to be adversarial.
3. **The mutation campaign.** Its driver needs git, a clean tree, and `git apply -R`
   between mutants. Keep it as a CI gate.
4. **`CheckInvariants` (the strong variant) on any post-restart stream.** Its own doc
   says per-DID rev-monotonicity does not hold across a crash boundary, and under
   Antithesis restarts are routine. Use `CheckStructuralInvariants`.
5. **The committed `.env`** — see below.
6. **`cmd/compare`** — needs a real jetstream **v1** to diff against.

## Configuration

**Three day-1 blockers.** (A fourth, the timestamp-import gating, is now folded into
the import test template rather than the global config — see below.)

**1. `cmd/jetstream` hard-fails on unknown `JETSTREAM_*` env vars.** A `Before` hook
calls `rejectUnknownJetstreamEnvVars`, and the foreign-prefix allowlist is only
`JETSTREAM_APP_` and `JETSTREAM_SIM_`. Empirically confirmed:

```
$ JETSTREAM_ORACLE_MODE=fast ./jetstream version
jetstream: unrecognized JETSTREAM_ environment variable JETSTREAM_ORACLE_MODE   # exit 1
```

The natural compose pattern — one shared `.env` interpolated into every service — makes
the jetstream container **exit 1 before emitting anything**, and no container may exit
non-zero before the ready signal. Fix: add `"JETSTREAM_ORACLE_"` to
`knownForeignJetstreamEnvPrefixes` (one line), or scope those vars per-service.

**2. `/metrics` is off by default and on the debug port.** `JETSTREAM_DEBUG_ADDR`
defaults to empty = listener disabled. `/status` is public but **HTML only**, so it is
not a machine-readable fallback. Fix (zero code): `JETSTREAM_DEBUG_ADDR=:6060`. Without
it, roughly half the catalog is unimplementable.

**3. With default config, compaction never runs.** Interval defaults to **4h** and the
tombstone cap to **32,000,000**. Fix (zero code): set both in **both** profiles — the
oracle harness already uses a cap of 1 for exactly this reason.

**Correction caught in reconciliation:** an earlier draft defined Profile A as "shipped
defaults", which would have left compaction **off entirely** and silently killed
`cold-replay-spans-compaction-rewrite` plus the compaction arms of two other properties.
Profile A keeps the shipped *lookback* but must still force compaction. Note also that
the **cap is the binding knob, not the interval**: `runSteadyCompactor`
(`compact_deletes.go:480-521`) selects on both, and the cap-triggered arm resets the
timer, bounded only by `minCompactionTriggerSpacing = 30s`.

### The two config profiles (Q17)

Reachability of the cursor-floor cases is a **joint function of lookback and compaction
interval**, because `LookbackFloor` (`manifest.go:648-668`) resolves at sealed-segment
granularity and the floor only advances **when segments seal** — which in this harness
happens via the compaction force-rotate (`compact_deletes.go:56-60`), never by size,
since 256 MiB is unreachable. Tuning lookback alone does nothing.

| | Profile A — shipped defaults | Profile B — floor-active |
|---|---|---|
| `JETSTREAM_CURSOR_LOOKBACK` | `36h` (flag default) | `45s` (30–60s; **not below ~30s** or honest reconnects trip the slow detector and live-tail properties starve) |
| `JETSTREAM_COMPACTION_INTERVAL` | `20s` | `20s` |
| `JETSTREAM_COMPACTION_TOMBSTONE_CAP` | **`1`** | **`1`** |

*(Both compaction settings are deliberately identical — with cap=1 the interval is
nearly irrelevant anyway, since the cap-trigger arm resets the timer and is bounded only
by `minCompactionTriggerSpacing = 30s`.)*
| Covers | backfill, handoff, live tail, and the *non-floor* timestamp clamp (`cursor.go:207/216` clamps without floor movement) | `RejectBelowFloor` 400, the lookback-floor clamp (`cursor.go:229-231`), the client re-backfill loop, `hello-gated-cursor-never-resumes-below-floor` |
| Why keep it | `specs/gotchas.md` records that nothing currently runs production *lookback* config | the floor advances every pass |

**Only the lookback differs between the profiles.** Everything else — including the
compaction settings — is held constant, so a difference in outcome is attributable.

A single ~90–120s compromise exists but was rejected: it loses shipped-default fidelity,
which is the more valuable of the two.

**Never run `JETSTREAM_CURSOR_LOOKBACK=0`.** It is a documented operator opt-out (the
server ignores the cursor and serves live tip, `main.go:291` and
`internal/subscribe/doc.go:132-134`), so it disables the very property surface the
campaign exists to test. Related finding to report upstream: `lookback=0` on v2 silently
defeats the thick client's backfill-handoff gap detection, and nothing guards the
combination.

### Sizing for a 10 GB machine

| Var | Default | Recommend | Why |
|---|---|---|---|
| `JETSTREAM_SUBSCRIBE_READ_LOG_RETENTION_BYTES` | 256 MiB | 8–16 MiB, **plus a third profile at the default** | Small forces cold reads, which several reachability properties need. But #289's regime is ~500k resident entries *at the 256 MiB default*, so 8–16 MiB reaches only 3–6% of it and `ingest-keeps-pace-with-firehose`'s precondition guard passes trivially. |
| `JETSTREAM_SUBSCRIBE_BLOCK_CACHE_BYTES` | 64 MiB | 8–16 MiB | Fits budget; a small cache means more decodes and more invalidation races. |
| `JETSTREAM_SIM_ACCOUNTS` | 10,000 | 200 | Per-block DID blooms are 8,409 B fixed and are 90%+ of production heap (#302/#303). |
| `JETSTREAM_SIM_COMMITS_PER_SEC` | 10 | ≫10 | Production ran ~415/s. Every throughput and resource property needs this raised. |
| `JETSTREAM_SIM_INITIAL_RECORDS` | — | ≥1025 | Below the 1024 batch size the multi-batch resync window is unreachable. (Note `cmd/simulator` never calls `DefaultConfig()`, so this is the working lever; there is no `--initial-records-max` flag.) |
| `JETSTREAM_SIM_FIREHOSE_HISTORY` | 10,000 | ≥200,000 | Ground-truth event log is only servable within the ring. |
| `JETSTREAM_SIM_PUBLIC_URL` | derived | **`http://simulator:7777`** | See footgun below. |
| `JETSTREAM_BACKFILL_ASYNC_FLUSH_WORKERS` | 4 | **keep at 4** | Zero would silently test the sync writer; the async pipeline is the production default that no existing test covers. |
| `MaxSegmentBytes` | 256 MiB | **no knob exists** | Verified: no flag, no env var. The steady writer gets none; `BootstrapLiveMaxSegmentBytes` has no flag; `--max-events-per-block` does not exist. So `async-backfill-flush-pipeline-crash-safety`'s rotation bound is vacuous at 200 accounts, and `segments_rotated_total` climbs anyway because force-rotate and size-rotate share the counter. Recommended one-line SUT change: wire the existing `BootstrapLiveMaxSegmentBytes` option to a flag. |

**The `--public-url` footgun.** If empty and `--addr` is `:7777`, the advertised base URL
becomes `http://localhost:7777`. That goes into DID documents as the PDS endpoint, and
the verifier rounds back to it for `getRepo`. Inside the *jetstream* container,
`localhost:7777` is jetstream itself — every `getRepo` gets connection-refused, every
repo lands `StatusFailed`, and it looks like a jetstream backfill bug. Always set it
explicitly, and use no underscores in container hostnames.

**Do not reuse the committed `.env`.** It sets `JETSTREAM_SKIP_MERGE_DISCOVERY=true`,
which turns off the only producer of pending rows for bootstrap crash recovery — the
#262 path. The oracle harness never sets it. **Match the oracle, not `.env`.**
(The `JETSTREAM_DISABLE_REPO_ACTION_RATE_LIMITS` exception noted in the pre-interview
draft is retired — it existed for `repoexport.Verify`, which Q18 dropped.)

### Timestamp import (Q4)

Needed only by the import test template, not globally:

| Var | Value |
|---|---|
| `JETSTREAM_TIMESTAMP_IMPORT_TOKEN` | any non-empty string (empty ⇒ both endpoints 401) |
| `JETSTREAM_TIMESTAMP_IMPORT_DIR` | `/data/imports`, or omit for the `<data-dir>/imports` default |

**No image change and no CSV generator** — the crash-loop shape lets the workload read
back which records exist and write the CSV at runtime. **But note the staging
mechanism** (correction C4): `importTimestamps` takes a *server-local path* and there is
**no upload endpoint**, so a workload in another container cannot write into the
confinement dir. Use a narrow bind-mount of the import dir; it defaults to
`<data-dir>/imports`, which the crash-loop already requires to be durable, so it adds no
new fault-model assumption. Both
endpoints are on the **public** listener, so the workload drives the whole subsystem
over `:8080` with a `Bearer` header. Gate the submit on steady state: a submit before
then returns `503 ImportNotReady` and creates **no** job record.

### Compose-level gotchas

- **Do not set `restart:`.** A restart policy makes docker-compose restart the container
  immediately, nullifying the Antithesis fault event and silently destroying all
  node-kill testing.
- **Set `init: true`** on all three. The jetstream Dockerfile deliberately has no init;
  Antithesis wants a non-PID-1 entrypoint because a core dump cannot be taken for PID 1.
- **`container_name` == `hostname`, no underscores.**
- **Keep both `image:` and `build:`.**
- **Avoid a shared volume between jetstream and the workload** — it couples containers
  the fault model treats as independent.

## Test template

`/opt/antithesis/test/v1/main/` in the thin-client image; the privileged container runs
its own drivers. Files prefixed `helper_` are ignored by Antithesis.

- `first_seed_world` — generate markers and adversarial records via direct
  `world.Generate*ForTest` calls; record the ledger.
- `parallel_driver_subscribe` — the reference unfiltered subscriber plus filtered test
  subscribers.
- `parallel_driver_backfill` — the real thick client through
  planBackfill → getSegment/getBlock → cutover.
- `parallel_driver_egress` — ranged `getSegment` with `If-Range` around a forced
  compaction (the Q21 server-side range contract), plus the
  `listSegments`→`getSegment` metamorphic probe.
- `parallel_driver_import` — the Q4 crash-loop: submit the import, then loop random
  kills until `getImportStatus` reports complete, then assert convergence.
- `anytime_kill` — the DIY node fault. Aim it at the fsync→commit window for the
  durability properties; use SIGTERM for `bounded-shutdown-with-wedged-subsystem`, and
  record which signal was sent. **It must suppress itself during any
  `ANTITHESIS_STOP_FAULTS` window** (correction C5): the platform pauses *its own* faults
  but not the workload's, so `no-unexplained-daemon-exit`'s quiet-window argument — "a
  restart in the window is necessarily self-inflicted" — only holds if the workload
  enforces it.
- `anytime_flip_dictionary` — flip the marker file and restart, for Q19.
- `anytime_generate_traffic` — marker and adversarial op generation, plus `FaultPlan`
  arming for the application-protocol faults.
- `anytime_quiet_check` — `ANTITHESIS_STOP_FAULTS(N)`, settle, then the bounded-progress
  liveness assertions. Mid-run rather than terminal, because the #299 wedge is reachable
  repeatedly within one run.
- `eventually_converge` — final fold-convergence and event-log coverage against ground
  truth, with faults paused.

## Assumptions

- Antithesis platform facts (fault menu, CGO/SDK requirements, compose handling,
  `setup_complete` semantics, output-dir JSONL ingestion) come from the official docs.
- No compose stack was run end to end. The topology is designed from code reading plus
  empirical checks: the oracle package has no `testing` dependency; the unknown-env-var
  rejection; the static simulator build; the dictionary-ID byte offsets; and the
  metric-name inventory.

## Open Questions

Everything that blocked this document has been answered — see `open-questions.md`. What
remains is implementation-level:

- Whether `AGENTS.md`'s dependency whitelist means "not in the shipped binary" (which
  the `dst` wrapper satisfies) or "not in the module graph" (which needs a separate
  module or vendoring).
- Whether the run budget supports three config profiles (A, B, and a
  #289-regime readable-log profile) or only two.
- Whether to take the optional one-line SUT change wiring
  `BootstrapLiveMaxSegmentBytes` to a flag, which would un-vacuum the rotation bound.
