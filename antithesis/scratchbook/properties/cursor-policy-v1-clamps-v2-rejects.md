# cursor-policy-v1-clamps-v2-rejects

## What led here

`?cursor=` is the only resume coordinate the whole system has, and its semantics
are deliberately **different on the two endpoints** — the one place jetstream v2
knowingly ships two contradictory behaviors behind one query parameter. Every
boundary in the resolver is a documented decision with a stated reason, which
makes each one a testable claim.

The authoritative statements:

- `docs/README.md` §5.1 — "`/subscribe` (v1) clamps a below-floor cursor
  **silently** and starts at the oldest event in the window, preserving wire parity
  with jetstream-legacy (real legacy consumers depend on this; a v1 `/subscribe`
  never rejects an old cursor). … `/subscribe-v2` **rejects** a below-floor seq
  cursor with a pre-upgrade HTTP 400 whose body carries the floor seq … The v2
  timestamp-cursor path still clamps (legacy timestamp translation). … Cursors in
  the future drop into live-tip mode (no replay) on both endpoints."
- `specs/invariants.md` — "`?cursor=N` replays starting at the event with seq N
  (we deliver events with seq >= N). Sequence numbers start at 1; seq 0 is a
  reserved 'before the beginning' sentinel, so `?cursor=0` replays everything."
- `internal/subscribe/cursor.go:15-31` — the namespace split at
  `CursorSeqMaxThreshold = 1_000_000_000_000_000` (1e15), with the
  non-overlap argument written out: any legitimate v1 timestamp inside the 36h
  window is `>= ~1.74e15`; v2 seq needs >300 years at 100k events/s to reach 1e15.
- `internal/subscribe/cursor.go:114` — `CursorTooOldMarker = "cursor too old"`,
  described as "the WIRE CONTRACT the Go client keys on," duplicated in
  `internal/client/live.go:424` because the client cannot import the server
  package, pinned equal by a cross-package contract test.

This is the boundary-conditions property for the cluster: six distinct
discontinuities in one 100-line function, in a package with exactly **one**
mutation-campaign mutant (which happens to be in `cursor.go` — so the resolver has
the *only* mutation coverage in `internal/subscribe`, and everything around it has
none).

## The exact invariant — a table of boundary cases

For each case, connect to both endpoints with the same parameter and assert the
observable. `F` = the current lookback floor seq, `N` = writer next-seq.

| # | `?cursor=` | `/subscribe` (v1) | `/subscribe-v2` |
|---|---|---|---|
| 1 | omitted | 101; first event seq is at/after the tip at connect time | same |
| 2 | `0` | 101; first delivered seq is the smallest retained seq `>= max(1, F)` | same |
| 3 | `K` with `F <= K < N` | 101; first delivered seq is the smallest retained seq `>= K` | same |
| 4 | `K` with `0 < K < F` | **101**; first delivered seq `>= F`; never a 400 | **HTTP 400**, body contains `cursor too old` **and** the floor seq |
| 5 | `K >= N` (future seq) | 101; behaves as case 1 (live tip, no replay) | same |
| 6 | `T >= 1e15` and `T` older than every sealed segment | 101; clamps to the oldest retained event | **101; clamps** — v2 does *not* reject a timestamp cursor (Q20: **keep**; see below) |
| 7 | `T >= 1e15` and `T > now()` | 101; live tip | same |
| 8 | `1e15 - 1` | treated as a **seq** (case 3/4/5 as applicable) | same |
| 9 | `1e15` | treated as a **timestamp** (case 6/7) | same |
| 10 | negative, or non-numeric | HTTP 400 (`ErrInvalidCursor`) | HTTP 400 |

**Always** clauses worth separate assertion messages:
- `Always("a below-floor seq cursor on /subscribe-v2 is refused with a cursor-too-old 400")` — case 4, v2 half.
- `Always("a below-floor seq cursor on /subscribe never refuses and never starts below the floor")` — case 4, v1 half. Both halves matter: a v1 400 breaks legacy consumers; a v1 start *below* the floor means the clamp did not happen.
- `Always("a timestamp cursor is never refused as too old on either endpoint")` — case 6. This is the asymmetry most likely to be "fixed" by mistake.
- `Always("a cursor at or above the writer next-seq yields live-tip behavior, not replay")` — case 5.
- `Always("the seq/timestamp namespace boundary is exactly 1e15")` — cases 8/9.
- `Always("a malformed or negative cursor is a 400, never a silent live-tip start")` — case 10.

### Case 6 is a live contract, not vestigial (Q20)

My earlier framing of this row was **wrong** and is corrected here rather than
deleted. I had reasoned that "transparently replace v1 instances at the same
URLs" (`docs/README.md:9`) means v1 consumers arrive at the swap holding
timestamp cursors, so case 6 is about them. It is not: the same-URL swap means
existing v1 clients keep hitting **`/subscribe`** and **never see
`/subscribe-v2`** at all. Their timestamp cursors land on v1's silent-clamp path
(`docs/README.md:599`), which is case 6's *v1* half and is uncontroversial. So
the swap does not bear on the timestamp-cursor-on-v2 question at all.

What the v2 half actually serves is a narrower population: a consumer that
**voluntarily switches endpoints** (a v1 client upgrading to the v2 payload)
while holding a saved timestamp cursor. The repo treats that as a deliberate
per-endpoint contract and specifies it **three times with rationale** —
`docs/README.md:600`, `internal/subscribe/doc.go:128-130`, and
`cursor.go:219-227` citing the design note. `cmd/compare` is not evidence either
way: it compares the v2 server's `/subscribe` against legacy v1, i.e. it
validates the same-URL swap, not endpoint migration.

**Decision: keep the clause.** A documented public contract earns a property
whether or not its current user population is empty, and the cost is one extra
connect with a `>=1e15` value checking `Clamped` behaviour instead of a 400.

**Sometimes**, mandatory (case 4 is unreachable without Profile B's squeezed
lookback *and* sealed segments — see "Timing windows" for why both):
- `Sometimes("v2 refused a connect with cursor too old")`
- `Sometimes("v1 silently clamped a below-floor cursor")`
- `Sometimes("a timestamp cursor was translated to a seq inside a sealed segment")` — exercises `translateTimeUSToSeq`, the only path that opens a segment file during cursor resolution.

## Where it can break, in code

`internal/subscribe/cursor.go:142-247` (`ResolveCursor`) is the whole surface:

- `:157` — `if uint64(n) < CursorSeqMaxThreshold` is the namespace split. Off-by-one
  here silently reinterprets a cursor as the wrong kind: a seq of exactly 1e15
  becomes a timestamp in 1970 → clamps to the oldest retained event → a client
  replays the entire window instead of resuming. Cases 8/9 pin it.
- `:165-167` — the future-seq check `if env.NextSeq == 0 || uint64(n) >= env.NextSeq`
  drops to `ModeLive` with `Clamped: true`. **Note the ordering:** this runs
  *before* the `RejectBelowFloor` check, so a cursor that is both below the floor
  and above `NextSeq` (impossible in practice) and, more importantly, **any cursor
  at all when `NextSeq == 0`** silently becomes live. `NextSeq == 0` means "writer
  not yet started" — but the handler's `deps.writer() == nil` guard
  (`handler.go:177-201`) returns 503 before this, so the `NextSeq == 0` arm should
  be unreachable from the handler. Worth an `Unreachable` to confirm.
- `:177-180` — `startSeq == 0 → 1`. The comment explains the trap: without it,
  cursor 0 "falls through here as a replay" and the cold reader would return a
  non-advancing `next == 0` that disconnects the subscriber
  (`handler.go:483-487`). Case 2 pins it.
- `:184-198` — the floor branch. `RejectBelowFloor` (set only from `deps.V2`,
  `handler.go:216`) returns `ErrCursorTooOld` wrapped with **both** the requested
  seq and the floor; otherwise `startSeq = floorSeq` with `Clamped: true`.
- `:204-206` — future timestamp → live tip.
- `:207-214` — `translateTimeUSToSeq` failures are wrapped as
  `ErrCursorResolveFailed`, which the handler maps to **503**, not 400
  (`handler.go:221-231`), specifically so a disk/decode fault is retryable and the
  internal segment path is not echoed to the client. A response-code regression
  here (400 instead of 503) makes the client treat a transient server fault as
  permanent; on the pure-live path that is `ErrFatal`.
- `:229-245` — the timestamp path applies the floor clamp **unconditionally**,
  with a comment naming this as "finding #14" and "bounded, deliberately-retained
  legacy debt, kept observable via the metric label." Case 6.
- `:242-245` — a second `StartSeq == 0 → 1` floor for the timestamp path on an
  empty archive.

Adjacent surfaces that change the answers:

- `internal/subscribe/handler.go:170-176` — with `--cursor-lookback=0`, **every**
  case above collapses to `ModeLive` on both endpoints, so cases 2/3/4/6 would
  all fail. **Q17 pins the topology choice: this never happens.** Both campaign
  profiles run `lookback > 0` (A = 36h shipped default, B = 45s), and
  `lookback=0` is a *documented operator opt-out* — the server ignores the cursor
  and serves live tip on purpose (`cmd/jetstream/main.go:291`,
  `internal/subscribe/doc.go:132-134`), so it is not a case this property
  arbitrates. **Scope every clause to `lookback > 0` and assert nothing at 0.**
  Harness rule: never point the client driver at a `lookback=0` server — Q17
  records that on v2 it also silently defeats the thick client's
  backfill-handoff gap detection, unguarded by any startup validation.
- `internal/subscribe/handler.go:244-258` — the metric labeling. `mode` is
  overwritten by `"clamped"` whenever `cursorPlan.Clamped` is set, so
  `cursor_requests_total{mode="clamped"}` conflates a below-floor clamp, a
  seq-0 floor, a future cursor, and a timestamp translation clamp. A workload that
  uses this metric as its `Sometimes` evidence for "v1 clamped" would be fooled by
  a future-cursor connect. Use the wire observable (first delivered seq) instead,
  or `mode="too_old"` (`:236`) which is unambiguous.
- `internal/manifest/manifest.go:648-668` — the floor is wall-clock-derived; see
  `cutover-seam-monotonic-and-gapless.md` for the clock-jitter consequences. For
  *this* property the practical effect is that `F` moves between the two connects
  in cases 4/6, so the workload must sample the floor from the v2 rejection body
  (which carries it) rather than assuming it.

## What goes wrong if violated

- v1 half of case 4 regressing to a 400 breaks every legacy jetstream consumer on
  reconnect — the explicit "must not change" in `docs/README.md:547`.
- v2 half regressing to a clamp is the silent-gap failure the whole `#14` design
  exists to prevent: the client believes it resumed at its cursor, the server
  started at the floor, and `(cursor, floor]` is lost with no signal. The client's
  seq dedup guarantees it will never notice.
- Case 6 regressing to a rejection breaks any client still sending v1 timestamps
  to `/subscribe-v2`.
- Cases 8/9 regressing turns a resume into a full-window replay (or vice versa) —
  a thundering-herd cold-read storm at fleet scale, which is precisely the load
  the pull-based fan-out was rebuilt to survive.

## Timing windows and subtle interactions

- Cases 4 and 6 require **sealed segments** and a **small lookback**. With
  `len(m.segments) == 0` the floor is 0 and neither case exists. **Q17 sharpens
  this into a joint condition:** `Manifest.LookbackFloor`
  (`manifest.go:648-668`) resolves at **sealed-segment granularity** — a
  `sort.Search` over `MaxWitnessedAt` returning that segment's `MinSeq` — so the
  floor only advances **when segments seal**, and in the harness sealing happens
  only via the compaction pass's force-rotate of the steady writer
  (`internal/ingest/orchestrator/compact_deletes.go:56-60`), never by size (256
  MiB is unreachable). Tuning lookback alone does nothing. Hence the two
  profiles:
  - **Profile A — shipped defaults**, `JETSTREAM_CURSOR_LOOKBACK=36h`. The floor
    never advances. Cases 1, 2, 3, 5, 7, 8, 9, 10 run; case 4 is inert; case 6
    still exercises `translateTimeUSToSeq`'s **own** clamp
    (`cursor.go:207/216`), which needs no floor movement — so the timestamp
    asymmetry is partially covered even here. Worth running because
    `specs/gotchas.md` records that nothing currently runs production config.
  - **Profile B — floor-active**, `JETSTREAM_CURSOR_LOOKBACK=45s` with
    `JETSTREAM_COMPACTION_INTERVAL≈20s`. Cases 4 and 6's floor-clamp arm
    (`cursor.go:229-234`) become reachable. Do not go below ~30s or honest
    reconnects start tripping the floor.
- Case 6's `translateTimeUSToSeq` is the only cursor path that does **file I/O**
  during resolution: `segment.Open` + `DecodeBlock`
  (`cursor.go:303-317`). Under node throttling or a slow disk this is where
  `cursor_resolve_seconds` (`internal/subscribe/metrics.go:122`) blows up and
  where an I/O fault produces the 503 path. Combine "many clients reconnecting with
  timestamp cursors" with "throttled jetstream container" and this is a plausible
  self-inflicted DoS: resolution happens **before** the websocket upgrade and holds
  an HTTP handler goroutine.
- The v1/v2 comparison must be made against the **same** floor. Issue both
  connects back to back and treat a floor advance between them as a retry, not a
  violation.
- `#318` (OPEN) proposes moving v2 to XRPC JSON subscription framing, which would
  convert the pre-upgrade 400s into post-upgrade `error` frames. The issue notes
  both `CursorTooOldMarker` and `ZstdDictRejectedMarker` are substring-matched by a
  client that cannot import the server package, so this is a coordinated two-sided
  change and "a half-migration silently breaks the client's recovery." This
  property is the regression net for that migration.

## Where it runs (topology)

Per Q6: the **thin client-driver** container. Every case is a connect against a
public endpoint judged by the HTTP status, the response body, and the first
delivered seq — pure server-advertised state, no world ground truth — so it
belongs in the unprivileged, freely-faultable container. There is no `/_oracle`
control plane; sim and oracle workload are merged into one separate process that
this property does not touch.

## Instrumentation notes

**The two SUT-side additions below are day-1 (Q2)**, behind a paradedb-style
`internal/dst` build-tag wrapper (`dst_enabled.go` / `dst_stub.go`), so the SDK
compiles out of the default build entirely.

Otherwise entirely workload-implementable with a raw websocket client — `cmd/client
loadtest` already accepts `--url`, `--cursor`, `--require-hello`,
`--wanted-collection`, `--wanted-did`, `--max-message-size`, `--read-limit`
(`cmd/client/loadtest.go:35-101`), which covers cases 1-10 if the driver can read
the pre-upgrade status and body. `loadtest` reports load stats, not per-connect
status codes, so a small purpose-built driver (or a `--assert-connect` mode) is
likely cheaper than bending `loadtest`.

Two SUT-side additions are worth it:
- `Unreachable("cursor resolved with NextSeq == 0 (writer not started)")` at
  `cursor.go:165` — confirms the handler's 503 guard really does dominate.
- `Sometimes("cursor resolution opened a segment file to translate a timestamp")`
  at `cursor.go:303` — the only anti-vacuity proof that case 6's interesting path
  ran rather than short-circuiting at `:281-283`.

## Open Questions

- ~~Will the Antithesis topology run `--cursor-lookback` small enough (seconds)
  for cases 4 and 6 to be reachable, and does that distort other properties?~~
  **Answered by Q17: two profiles**, and the answer is more specific than the
  guess recorded here. Profile A = shipped 36h default, Profile B = 45s lookback
  **with** ~20s compaction interval, because reachability is a joint function of
  the two. The single ~90–120s compromise profile was considered and rejected —
  it loses shipped-default fidelity, which is the more valuable of the two. See
  "Timing windows" for the per-case split.
- Is `NextSeq` read at `handler.go:214` guaranteed `> 0` in steady state? The
  writer "floors NextSeq to 1" per the comment at `cursor.go:171-176`, and the
  handler 503s when `writer() == nil`, but a published-but-not-yet-initialized
  writer would make case 3/4 silently become case 5 (live tip) — a silent gap.
  `(partial: comment asserts the writer floors NextSeq to 1; the floor-setting
  code in internal/ingest was not traced)`
- ~~Does any real v1 consumer still send timestamp cursors to `/subscribe-v2`?~~
  **Answered by Q20 — and the question was built on a wrong premise.** v1
  consumers keep hitting `/subscribe` after the same-URL swap and never see v2,
  so the swap is not the population in question; the clause serves consumers who
  *voluntarily* switch endpoints holding a saved cursor. It is documented three
  times with rationale, so the clause **stays**. If anyone wants the human answer
  anyway, the precise question for bluesky ops is: *"When consumers migrate from
  `/subscribe` to `/subscribe-v2`, is 'carry your saved v1 timestamp cursor
  across the endpoint switch' a supported path, or must migrating consumers
  re-anchor?"* Not blocking.
- **New (from Q17).** Case 6 splits across profiles in a way the table above does
  not show: under Profile A only `translateTimeUSToSeq`'s internal clamp runs,
  under Profile B the lookback-floor clamp at `cursor.go:229-234` runs too. The
  two arms set `Clamped` identically and are indistinguishable on the wire, so
  the `Sometimes("a timestamp cursor was translated to a seq inside a sealed
  segment")` clause cannot tell them apart from outside. Either accept that or
  give the `cursor.go:303` SUT-side `Sometimes` a second sibling at the
  floor-clamp branch. Cheap; decide at implementation time.

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q17, Q20, Q6, Q2)

- Examined: `open-questions.md` Q17 (lookback profiles), Q20 (v1 timestamp
  cursors on v2), Q6 (topology), Q2 (SDK); verified in code
  `internal/subscribe/cursor.go:155-200` (the seq path, namespace split at
  `:157`, future-seq arm at `:165`, floor branch at `:184-198`) and `:203-245`
  (the timestamp path, future-timestamp arm at `:204`, the always-clamp block at
  `:229-234` with its "finding #14" rationale at `:219-227`),
  `internal/manifest/manifest.go:648-668`,
  `internal/ingest/orchestrator/compact_deletes.go:56-60`,
  `cmd/jetstream/main.go:290-291`, `internal/subscribe/doc.go:132-134`.
- Found (Q17): two profiles rather than one squeezed lookback, and the
  reachability condition is joint on lookback **and** compaction interval,
  because `LookbackFloor` resolves at sealed-segment granularity and harness
  segments seal only via the compaction force-rotate. Also: `lookback=0` is a
  documented operator opt-out, not a hole — the previously-recorded framing that
  it makes "cases 2/3/4/6 all fail" is true mechanically but is not a finding,
  and every clause is now scoped to `lookback > 0`.
- Found (Q20): the "transparently replace v1 at the same URLs" premise this
  file's case-6 open question rested on was **wrong** — v1 clients keep hitting
  `/subscribe` and never reach v2. Case 6's v2 half serves voluntary endpoint
  migrators and is specified three times. Clause kept; open question retired.
- Found (Q6, Q2): the property runs in the thin client driver against
  server-advertised state only; the `/_oracle` control plane is deleted; SDK
  assertions are day-1 behind `internal/dst`.
- Not found: any tracker history on the endpoint-migration question, and no
  wire-observable distinction between the two timestamp clamp arms — recorded
  as a new open question.
- Conclusion: no `Always` clause changed. Case 6 gained a rationale block and
  survived; two open questions retired, two added; the `lookback=0` bullet
  rewritten from "must be pinned" to "pinned, and here is the rule."


## CORRECTION (fable sanity check, 2026-08-02) — boundary case 2 is wrong for v2

The boundary table describes `?cursor=0` on `/subscribe-v2` as behaving like v1 (replay
everything). Verified wrong at `internal/subscribe/cursor.go:177-198`: seq 0 is first
floored to 1 with `Clamped = true`, and **the lookback-floor check then applies to that
floored value**. Under `RejectBelowFloor` (v2), any floor > 1 therefore yields the
**too-old 400**, not a 101 upgrade.

This contradicts the file's own v2-refusal `Always` clause for the same input, and it
matters operationally: under **Profile B** the floor exceeds 1 almost immediately, so a
workload implementing case 2 as written would file false violations continuously. Correct
the case to: *v1 clamps to the floor and replays; v2 returns the too-old 400 whenever the
floor exceeds 1, and only replays everything while the floor is still 1.*


> **C3 (tombstone cap) — required for the profiles to mean anything.** Shipped defaults
> are a 4h compaction interval **and** a cap of 32,000,000, so a "Profile A = shipped
> defaults" that omits the cap leaves compaction **off entirely**. Set
> `JETSTREAM_COMPACTION_TOMBSTONE_CAP=1` and `JETSTREAM_COMPACTION_INTERVAL=20s` in
> **both** profiles, so the lookback floor is the only variable that differs. Note the
> **cap is the binding knob, not the interval**: `runSteadyCompactor`
> (`compact_deletes.go:480-521`) selects on both, and the cap-triggered arm resets the
> timer, bounded only by `minCompactionTriggerSpacing = 30s` (`:43`).

> **Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code. The package does not exist in the repo and the SDK is absent
> from `go.mod`.
