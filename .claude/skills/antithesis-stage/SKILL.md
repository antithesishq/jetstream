---
name: antithesis-stage
description: Run one stage of the jetstream Antithesis roadmap with the multi-agent loop - scout the research-vs-workload gap, implement via a reviewed agent loop, gate with one serial Antithesis run, triage, and record the verdict. Invoke as "run stage N" or /antithesis-stage <N>.
---

# antithesis-stage — one roadmap stage, end to end

You are the COORDINATOR. Subagents build, review, and triage; only you
launch Antithesis runs. One stage per invocation; stop after the
verdict is written. All durable state lives in the scratchbook — this
skill is safe to run from a fresh context.

## Standing rules (non-negotiable)

- ONE Antithesis run at a time, ever. Subagents NEVER run `snouty`.
- Gate criteria are BINARY: a probe/property passes when reached or
  evaluated AT LEAST ONCE with no counterexamples (or every
  counterexample triages to a real finding / a pre-registered rule).
  Never set minimum example counts; counts are triage context only.
- Hypotheses and triage rules are written to the scratchbook BEFORE
  the gate run launches. Criteria may be reconciled pre-launch when
  implementation reviews expose a wording that cannot be met as
  written — record the justification.
- Expected-to-fail properties: red-for-the-documented-reason IS the
  pass; the counterexample is the deliverable.
- Snouty credentials: prefix every snouty command with
  `source ~/.localrc && ` (env does not persist between shells).

## Phase 0 — Load state (always, before anything)

Read, in order:
1. `antithesis/scratchbook/roadmap.md` — the stage's Build list, gate
   criteria, prior verdicts, carry-forwards, and the Execution model.
2. `antithesis/scratchbook/reachability-analysis.md` — latest gate
   scorecard (the BASELINE) and pre-registration style.
3. `antithesis/scratchbook/process-topology.md` — fault model
   (network faults only drop packets; connections terminate only on
   process death; restart:always exit contract: 0/137 ignored, any
   other exit code is flagged natively) and the process/connection map.
4. `antithesis/scratchbook/workload-notes.md` — driver inventory and
   conventions (SDK randomness only; /dev/urandom for bash draws;
   unique inline assertion messages; exit-0 discipline).

If the stage touches workload/property code, this work is governed by
the `antithesis-workload` skill: invoke it, and require the
implementation agent to read its reference files
(component-implementation, assertions, test-commands,
interesting-values) plus the property evidence file(s) under
`antithesis/scratchbook/properties/`.

## Phase 1 — Scout (research vs as-built)

Dispatch ONE read-only scout agent: cross-reference the stage's Build
list against the property catalog, the relevant evidence files, the
Q1-Q21 interview (`open-questions.md`), and the CURRENT workload
(`antithesis/workload/cmd/workload/main.go`, `internal/dst/*`,
`antithesis/Dockerfile`, `antithesis/config/docker-compose.yaml`).
It returns, structured: what already exists, exact code sites and
wire/metric names the implementation will need, evidence-file
constraints (FP traps, mandatory Sometimes clauses, vacuity rules),
and anything in the stage spec that the evidence files contradict.
Skip this phase only when the stage Build list is purely config.

## Phase 2 — Implement (one agent, loop-back on review)

One implementation agent, working directly on branch `antithesis-dst`
(uncommitted; the coordinator commits). Its prompt must carry: the
architecture decisions (made by YOU from the scout report), exact
file/site pointers, the conventions above, and the verification
protocol — build both modes (`go build ./...` and
`CGO_ENABLED=1 -tags antithesis`), `go list -deps ./cmd/jetstream`
must link ZERO antithesis packages in the default build, vet/gofmt,
short tests for touched packages, compose build, and a local stack
pass exercising every new path (force-mode env vars like
WORKLOAD_FORCE_* are the local-testing pattern). It returns: files
changed, per-item disposition (deviations argued, not hidden), the
complete new/changed assertion-message list, trimmed verification
output. It must never commit or run snouty.

## Phase 3 — Adversarial review (two agents, parallel, fresh context)

- Reviewer A: SPEC FIDELITY + REAL INVARIANTS + general code review.
  Checks assertions against evidence files and the workload-skill
  checklist; produces catch/miss tables for new Always properties;
  independently re-verifies any strengthening of existing properties.
- Reviewer B: REACHABILITY + FALSE-POSITIVE HUNTING UNDER FAULTS +
  general code review. Must attack every new Always with concrete
  fault timelines (known residue mechanisms: atmos backoff max 30s,
  timeout-less dials on SYN retransmits ~64s, TCP RTO to 120s — none
  cleared by ANTITHESIS_STOP_FAULTS); returns a reachability verdict
  per new assertion (WILL-REACH / LIKELY / UNLIKELY / DEPENDS) and
  which belong in gate criteria vs report-only; ends GO / NO-GO.

Adjudicate both reports yourself into ONE consolidated revision list
(blockers + cheap non-blockers; defer with explicit roadmap notes).
Send it to the SAME implementation agent (SendMessage — context
intact; invite pushback). After a revision that changed anything
FP-sensitive or architectural, send reviewer B a focused DELTA
re-review; mechanical fixes need only your own diff scan.

## Phase 4 — Gate

1. Reconcile the stage's gate criteria in roadmap.md against the
   FINAL assertion-message list (name exact strings; sort into:
   reached-once, evaluated-once-with-0-cx, no-cx-only, report-only,
   Unreachables-stay-silent).
2. Write the hypothesis block into reachability-analysis.md: expected
   reached/evaluated/rare-or-zero, reviewer-supplied pre-registered
   triage rules, expected noise inventory, baseline expectations
   (per-command counts drop as the composer budget splits — thresholds
   are reached-once, not counts).
3. Commit everything (implementation + hypotheses).
4. `docker compose -f antithesis/config/docker-compose.yaml build`
   then `snouty validate antithesis/config` — both must pass.
5. Launch (YOU, never an agent):
   `source ~/.localrc && snouty launch --json --webhook basic_test
   --config antithesis/config --duration 60 --source jetstream
   --test-name "jetstream antithesis-dst" --description "<stage,
   changes, hypothesis pointer>"` — capture the runId.
6. Wait ~95 min (`sleep 5700` in a background shell). If the run goes
   `incomplete` with no failure_moment and a clean build, it is VOID
   (tenant disruption), not a fail — record and relaunch once the
   tenant is confirmed usable.

## Phase 5 — Triage (one agent) and verdict

Dispatch a triage agent with: the runId, the roadmap criteria block,
the hypothesis block, and the baseline scorecard. It evaluates
criterion by criterion; for ANY counterexample it downloads the
moment's log (`snouty runs --json logs RUN_ID INPUT_HASH VTIME`,
exact values) and classifies: real SUT finding / pre-registered
(environmental or known — e.g. the exit-1 bootstrap-listRepos
signature) / harness bug. Known findings are matched by LOG
SIGNATURE, not by count.

Then YOU: write the GATE VERDICT block into roadmap.md under the
stage (PASS / PASS-WITH-FINDINGS / FAIL, criterion results, findings
with moments, carry-forwards), append the scorecard to
reachability-analysis.md, commit, and STOP. New SUT findings go to
the user for adjudication — never silently absorbed. A FAIL loops
back to Phase 2 with the triage findings; a false-positive means fix
the workload, not the property.

## Known open items to check against any stage

- FINDING #1 (open): bootstrap listRepos timeout → daemon exit 1, no
  retry. Pre-registered by signature; maintainer decision pending.
- Live-reconnect probe: fault-timing dependent; crowded out by
  restart-heavy stages; watch, don't gate.
- Out of scope by design: fsync-boundary durability (no disk faults;
  kills preserve the page cache — CI strict-mem VFS owns it);
  adversarial-slow shed via wire (frameWriteTimeout shadows it);
  "Software was instrumented" shows ONE module (shared instrumentation
  run — not a defect; per-binary recipe in the reverted commit
  1a22380 if ever wanted).
