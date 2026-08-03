---
sut_path: /home/exedev/jetstream
commit: effb81ca91bddeaec01f22cce008ad865082de49
updated: 2026-08-02
external_references:
  - path: https://github.com/bluesky-social/jetstream/issues
    why: User opted in to the issue tracker. Not load-bearing for this scan (the scan is a codebase grep), but checked for any issue proposing SDK adoption — none exists.
---

# Existing Antithesis SDK assertions

## Verdict

**No Antithesis SDK usage exists in this repository.** Zero imports, zero
assertion calls, zero lifecycle or random-source calls, zero `/opt/antithesis`
references, no instrumentation in the `Dockerfile` or any of the five CI
workflows, no compose harness. `go.mod` (module
`github.com/bluesky-social/jetstream`, `go 1.26.5`) lists no antithesis
dependency, `go.sum` is clean, and there is no `vendor/` directory.
`git log --all -i --grep=antithesis` returns 0 commits.

Every property in `property-catalog.md` therefore requires **new**
instrumentation. No evidence file should describe an assertion as already
present or partially present.

## Scan method and results

| Search | Result |
|---|---|
| `grep -rn "antithesishq"` | 0 hits |
| `grep -rnE "assert_always\|assert_sometimes\|assert_reachable\|assert_unreachable"` | 0 hits |
| `grep -rnE "AlwaysOrUnreachable\|AssertAlways\|AssertSometimes\|SetupComplete\|setup_complete"` | 0 hits |
| `grep -rnE "GetRandom\|RandomChoice"` | 0 hits |
| `grep -rnE "\b(Always\|Sometimes\|Reachable\|Unreachable)\("` | 0 hits |
| `grep -rn "/opt/antithesis"` | 0 hits |
| `grep -i antithesis go.mod go.sum` | 0 hits |

Zero hits in `AGENTS.md`, `CLAUDE.md`, `README.md`, `CONTRIBUTING.md`,
`justfile`, `Dockerfile`, `.dockerignore`, `flake.nix`, `dev.sh`, `.env`,
`.golangci.yaml`, `dependabot.yml`, and all five workflows (`ci.yml`,
`ci-scheduled.yml`, `oracle-scheduled.yml`, `mutation-campaign-scheduled.yml`,
`release.yml`).

## Prose mentions of Antithesis as a third-party product (5 lines, 2 files)

These are design-note discussion, not instrumentation. They matter because they
show the team already evaluated the platform and named the gap this research
targets.

| file:line | Content |
|---|---|
| `specs/notes/2026-06-20-oracle-report.md:67` | lists "FoundationDB/TigerBeetle/Jepsen/Antithesis practice" as the external benchmark for the review |
| `specs/notes/2026-06-20-oracle-report.md:210` | section heading "## 8. External practice benchmarking (FoundationDB, TigerBeetle, Antithesis, Jepsen)" |
| `specs/notes/2026-06-20-oracle-report.md:218` | gap #3 — recommends borrowing the *idea* of "Sometimes"/reachability assertions, implemented as home-grown "reachability counters to the trace and `require ≥1` at end-of-run". Explicitly a proposal, explicitly not the SDK. **Never implemented** — the greps above prove it. |
| `specs/notes/2026-06-24-oracle-reproducibility.md:1110` | heading "### Option E (parked) — Antithesis / full DST engine" |
| `specs/notes/2026-06-24-oracle-reproducibility.md:1112` | "Commercial deterministic hypervisor (Antithesis) … Parked, not rejected — revisit if A/B/C prove insufficient" |

Options A/B/C (injected clock, in-process transport, deterministic compaction
cadence) subsequently landed via #34/#27/#28, which is why the team went the
in-house synctest route. The reachability-assertion gap named at line 218 is
still open and is what the catalog's reachability cluster addresses.

## Coincidental matches — not Antithesis

Recorded so a future scan doesn't mistake them for SDK usage:

- **`lifecycle.*`** — ~140 hits, all the repo's own `internal/lifecycle`
  package (phase state machine: `lifecycle.Phase`, `PhaseBootstrap`,
  `PhaseMerging`, `PhaseSteadyState`, `WritePhase`, `ReadPhase`,
  `IsSteadyState`). **This collides by name with the Antithesis Go SDK's
  `lifecycle` package** — any workload file importing both needs an alias.
- **`assert.`** — exactly 6 hits, all `testify`, all in
  `internal/ingest/backfill/selected_backoff_test.go:26,37,38,39,41,42`. The
  dominant idiom repo-wide is `testify/require` (260 files).
- English "reachable"/"reachability" in ~20 Go comments and one flag
  description.
- `internal/oracle/restart_chain_assert_test.go` — plain testify; filename
  collision only.

## Existing internal tripwires worth converting

Not Antithesis assertions, but ready-made assertion sites with messages already
written. Nine hard-failure points encode impossible internal states and are the
cheapest high-yield instrumentation in the codebase (surfaced by cluster A):

- `internal/ingest/readlog.go:113` (append-seq mismatch / seq hole), `:142`
  (durable regression), `:144` (durable beyond tip), `:176` (floor beyond
  durable), `:196` (non-dense resident window) — all panics.
- `segment/writer.go` — prepared-block order violation, double commit, close
  with outstanding blocks.
- `segment/seal.go:62-64`.
- `internal/ingest/backfill/completion_batcher.go:~100-112` — "forced durable
  batch at seq %d excludes appended completion %s".
- `internal/subscribe/replay.go:167` — cold-replay no-progress (an error, not a
  panic).

These map naturally onto `Unreachable`. One caveat that needs a decision:
Antithesis assertions do not terminate the process, whereas these currently
panic, and `specs/invariants.md` explicitly wants crash-loud on internal
corruption. Converting them changes the observed failure shape — flagged as an
open question in `shared-writer-multi-producer-seq-integrity`.

Also note `goroutineRoot` (`internal/jetstreamd/runtime.go:693-717`) recovers,
logs `"panic in runtime goroutine"` with build metadata, then **re-panics** — so
that string in stderr is a high-signal crash-loud marker a workload can watch
for without any SDK.

## Post-interview: how the SDK will be added (Q2)

The dependency was **approved**, on the condition that it compiles cleanly out of the
default build — following the pattern of paradedb's `dst` crate, whose `Cargo.toml`
states the contract exactly: *"Off by default the crate compiles to nothing; `enabled`
links the SDK + coverage shim."* Its mechanism is a paired-definition discipline: every
public item written twice, once real under the feature and once empty under its negation.

**Go translation:** an `internal/dst` package with `dst_enabled.go`
(`//go:build antithesis`) and `dst_stub.go` (`//go:build !antithesis`), both exporting
the same API, with the SDK import appearing only in the enabled file. All production
code calls `dst.Always(...)` / `dst.Sometimes(...)` / `dst.Reachable(...)` /
`dst.Unreachable(...)` and never imports the SDK directly — which also keeps assertion
sites reviewable as ordinary jetstream code.

**Caveat that does not exist in Rust:** a Go build tag removes the SDK from the compiled
*binary* but **not from `go.mod`/`go.sum`**, because `go mod tidy` resolves across
build-tag configurations. So this satisfies "not linked into the shipped artifact" but
not "absent from the module graph" — see the policy note below for why that distinction
may matter.

**Worth stealing beyond the compile-out mechanism:** `GhostState`, i.e. state that
exists only when DST is enabled. Several properties need bookkeeping that should not
exist in production — the `seq → payload-hash` map, the adversarial-ledger mirror, the
per-`goroutineRoot` exit-latency timers — and under the stub build those allocate
nothing.

Also relevant: `go list -deps ./cmd/jetstream` confirms the production binary does
**not** depend on `internal/client`, so client-side assertions cost nothing in the SUT
image regardless of the wrapper.

## Which tripwires get assertions (Q15)

The inventory below listed nine candidates. The interview scoped that to **~6 sites
plus two choke points**, and established the rule: **assert alongside, never replace**
the existing panic or error — a DST build that continues where production dies explores
states production cannot reach.

Three facts that changed the shape:

- **Only two `recover()` sites exist repo-wide** (`runtime.go:696` = `goroutineRoot`,
  `client/downloader.go:610`), so a panic's fate depends on which goroutine it lands in.
  `readlog.go:196` runs on the **serve path** and is swallowed by net/http;
  `:113`/`:142` hit the errgroup **exit-0 race**; the async path (`go p.commit()`) is
  **deterministically loud**.
- **The returned-error guards are *more* reliably loud than the panics**, because they
  set `g.err` and take the path the exit-0 race cannot touch. So do not convert them to
  panics — just name them.
- A **tenth guard** exists at `segment/seal.go:63`, whose precondition is what the whole
  `drainMu` + `asyncJobs.Wait()` protocol maintains.

**Instrument:** `readlog.go:113/:142/:144`, the `segment/writer.go` prepared-block trio
plus `seal.go:63`, the completion-batcher guard, and `replay.go:167` — the last is
**mandatory**, because its error is returned to a single subscriber connection and dies
there with no metric and no process signal, so Antithesis structurally cannot see it
fire otherwise. **Skip:** `readlog.go:176` (arithmetically dead — it can only fire if
another invariant already broke) and the four `segment/patch.go` guards (no teeth: all
fire before the tmp file is created and leave the source byte-identical, so the error
return *is* the corruption-prevention working). `readlog.go:196` earns an assertion
despite being similarly hard to reach, because it is the one whose failure is currently
swallowed.

**Two choke points:** an `Unreachable` inside `goroutineRoot`'s recover block
(`runtime.go:696`, before the re-panic) names every errgroup panic including future
ones; and an `Unreachable` inside `DropMetrics.AddDropped` (`drop_metrics.go:123`) for
`source == backfill && reason == missing_block` (Q16), which catches any future call
site in any package.

## Policy note

`AGENTS.md` maintains an explicit dependency whitelist ("Few dependencies. Only
the whitelist below; question additions") of 10 entries.
`github.com/antithesishq/antithesis-sdk-go` is not on it, so adding it is a
**maintainer policy decision, not an implementation detail**.

Two facts make the ask easier: the SDK ships a `no_antithesis_sdk` build tag
that stubs `assert` and `lifecycle` for production builds, and `setup_complete`
can be emitted with **zero dependency** by writing one JSONL line to
`$ANTITHESIS_OUTPUT_DIR/sdk.jsonl`. Two make it harder: the SDK requires
`CGO_ENABLED=1`, which contradicts the Dockerfile's deliberate static/CGO-off
posture, and cataloging via `antithesis-go-instrumentor` is required for
`Always`/`Sometimes`/`Reachable` to function at all.

**Resolved by Q2** — see "Post-interview: how the SDK will be added" above. The earlier
day-1/day-2 split is retired; the `internal/dst` build-tag wrapper makes SUT-side
assertions available from the start, and the default build stays byte-for-byte what
ships today.

## Open Questions

Both questions this file originally raised are **answered**:

- ~~Should the tripwires stay panics or become non-fatal assertions?~~ **Q15: assert
  alongside, never replace.** Scoped to ~6 sites plus two choke points; `readlog.go:176`
  and the four `patch.go` guards are out.
- ~~Is the SDK dependency acceptable?~~ **Q2: yes, behind the `internal/dst` wrapper.**

What remains is one narrower version of the second:

- Does `AGENTS.md`'s whitelist mean "not in the shipped binary" — which the build-tag
  wrapper satisfies — or "not in the module graph"? A Go build tag does not remove the
  SDK from `go.mod`/`go.sum`, so the latter reading needs a separate module under
  `antithesis/` or vendoring. `(needs human input)`

**Status note:** `internal/dst` does not exist in the repo yet and the SDK is absent from
`go.mod`. Q2 is a decision, not a landed change.
