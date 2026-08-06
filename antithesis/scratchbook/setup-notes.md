---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-03
---

# Setup notes

Written by the `antithesis-setup` pass on 2026-08-03. Records what the
scaffolding actually does and where it deviates from
`deployment-topology.md`.

## Instrumentation inventory

| Service | Language | Decision | Symbols | SDK |
|---|---|---|---|---|
| `jetstream-server` | Go | Fully instrumented (coverage + cataloging) via `antithesis-go-instrumentor` 0.7.2, built `CGO_ENABLED=1 -tags antithesis` | `/symbols/go-<hash>.sym.tsv` | via `internal/dst` |
| `jetstream-simulator` | Go | Same image and instrumented tree as the server; the binary carries coverage callbacks but defines no assertions yet | same image, same file | linked, unused |
| `jetstream-workload` | bash (for now) | Uninstrumented. It only polls `/readyz` and emits `setup_complete`. The real Go thin client arrives with `antithesis-workload` and must then be built through the instrumentor like the SUT | none yet | none yet |

## The `internal/dst` seam

`internal/dst` implements the topology's Q2 wrapper: `dst_enabled.go`
(`//go:build antithesis`) versus `dst_stub.go` (`//go:build !antithesis`).
The default build links zero SDK packages (verified with
`go list -deps ./cmd/jetstream`).

**One refinement over the topology sketch:** the topology proposed generic
pass-through wrappers (`dst.Always(msg, ...)`). That breaks assertion
cataloging — the cataloger extracts the message from the SDK call site,
which must be an inline constant string literal, never a parameter. So
`internal/dst` instead exports **one named function per assertion**, each
containing a direct SDK call with a constant message
(`ServeStarted()` → `assert.Reachable("jetstream serve started", nil)`).
Follow this pattern for every future assertion.

**Cataloging needs the build tag exposed to the cataloger.** The
instrumentor resolves build constraints with the default tag set and would
see only the stub ("0 catalogs written"). `antithesis/Dockerfile` runs it
as `GOFLAGS=-tags=antithesis antithesis-go-instrumentor ...`, which
produced `cmd/jetstream/antithesis_catalog.go` ("1 catalog written").
Keep the GOFLAGS on every instrumentor invocation.

**Shared-module display is expected — do not "fix" it (settled
2026-08-06).** All three binaries build from ONE instrumentor run, so
they share one module identity, and the report's "Software was
instrumented" deduplicates per module: it lists a single entry named
after whichever process registered first (the simulator — it boots
before jetstream). This is display-level. Proof that every binary
registers coverage at runtime: the `init_coverage_module() invoked`
events carry per-process details — the gate run shows
`/usr/local/bin/jetstream`, `/usr/local/bin/simulator`, and
`helper_workload` (in both containers) each invoking it with the shared
symbol table. A per-binary instrumentation split (three -prefix +
-exclude runs) was implemented, verified, and then reverted on the
user's direction: the platform handles the shared module fine, and the
single-run build is simpler and ~3x faster to instrument. If per-binary
attribution is ever wanted, the reverted commit (1a22380) is the
recipe.

## Bootstrap property

`dst.ServeStarted()` fires in `cmd/jetstream/main.go` `runServe`, after
options parse and `jetstreamd.Build` succeed — a guaranteed startup path.
Expect the property **"jetstream serve started"** in the first triage
report, plus "Software was instrumented" under Setup.

## go.mod change

`github.com/antithesishq/antithesis-sdk-go v0.7.2` is now a module
dependency, and the instrumentor is a `tool` directive. This satisfies
"not linked into the shipped artifact" (build tag) but not "absent from
the module graph" — the open question flagged in `deployment-topology.md`
(AGENTS.md dependency whitelist). If the maintainer wants the module graph
clean, move `internal/dst` to a separate module or vendor the shim.

## Images

One Dockerfile at `antithesis/Dockerfile`, three stages:

- `build` — instruments the module, compiles `jetstream` and `simulator`
  from `/instrumented/customer` with cgo on.
- `runtime` (`jetstream-antithesis:latest`) — `debian:stable-slim` + curl,
  both binaries, `/symbols/`. Shared by the server and simulator services;
  compose picks the binary via `command:`. Deviation from the topology's
  "distroless is fine": glibc + shell is required for instrumentation
  anyway, and a shell enables compose healthchecks and MVD inspection.
- `workload` (`jetstream-workload:latest`) — waits for `/readyz`, emits
  `setup_complete` (sole emitter, per topology), idles. Hosts
  `/opt/antithesis/test/v1/main` for future templates.

## Config profile in the compose file

Profile A (shipped 36h lookback) with the day-1 blockers fixed:
`JETSTREAM_DEBUG_ADDR=:6060`, `JETSTREAM_COMPACTION_INTERVAL=20s`,
`JETSTREAM_COMPACTION_TOMBSTONE_CAP=1`, small readable-log and block-cache
budgets, and simulator sizing per the scratchbook table
(200 accounts × 1025 records, 50 commits/s, 200k history ring).
Profile B (45s lookback) and the #289-regime profile are launch-time
variants for later runs.

## First run result

Run `70373b88dd07451cbf6bc3e7bad01358-58-10` (15 min, 2026-08-03,
branch `antithesis-dst`, commit 766e70a) completed with **29/29
properties passing, zero counterexamples**. The setup checklist is
confirmed against the report: "Software was instrumented", "Symbols were
uploaded", "Thread pausing was enabled", "No Antithesis session errors",
SDK cataloged as Go 0.7.2, and the bootstrap property
**"jetstream serve started"** was reached. No container exits or crashes.
The harness is ready for `antithesis-workload`.

## Deferred to `antithesis-workload`

- The merged sim+oracle workload binary (`cmd/` target linking
  `internal/simulator/world` + `internal/oracle`).
- The dictionary-B byte-patched binary and flip command (Q19).
- All test templates (`first_`, `parallel_driver_`, `anytime_`,
  `eventually_` commands).
- Raising `JETSTREAM_SIM_COMMITS_PER_SEC` toward the ~415/s production
  regime for throughput properties.
