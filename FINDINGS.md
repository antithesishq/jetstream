# Jetstream — findings from deterministic-simulation testing

These are correctness and robustness issues found while testing jetstream
under a deterministic fault-injecting simulator. Each finding is written to
stand on its own: it names the mechanism, the exact code sites, how we
reproduced it, and options for a fix. You do not need access to the testing
platform to act on any of them.

How the tests work, in one paragraph: jetstream runs against a simulated
atproto network (PLC + PDS + relay) that emits a known stream of events. The
process is killed and restarted constantly, and faults (dropped packets, CPU
throttling, thread pauses) are injected while it runs. Checkers compare
jetstream's durable output against the simulator's ground truth and against
the wire contracts. A "finding" is a place where jetstream's behavior
diverged from what it should be — reproduced deterministically, so each one
comes with a concrete failing scenario.

Severity is our read, not a mandate. Findings are ordered by severity.

---

## Finding 1 — deletes are permanently lost after a live chain break

**Severity: high.** An archive keeps content that upstream deleted.

### What happens

The live consumer verifies that each incoming commit hash-links to the
account's last known rev. When a commit does not link — jetstream missed
something upstream — that is a *chain break*, and there is now a window of
events jetstream may not have seen. The repair for a chain break is a
*resync*: atmos re-fetches the account's repo from its PDS and emits a
synthetic `#sync` event whose tombstone coverage reconciles the archive with
the repo's current state. **This resync is the only repair path for a broken
chain.**

The resync fires once. If that single attempt does not land, nothing
reschedules it, and the broken window is never repaired:

1. **Stale-ordered drop (no fault required).** The synthetic resync travels
   on a *separate channel* from the ordered event stream, so a newer commit
   for the same DID can be archived before the resync arrives. When that
   happens, `dropStaleOrderedAsyncResync`
   (`internal/ingest/live/consumer.go:206-242`) correctly drops the resync —
   archiving it would erase durable tombstones that already sit above its
   rev. The drop protects a real invariant; it is not itself the bug. The
   code comment states the intent explicitly: the dropped resync's coverage
   "waits for the next divergence."
2. **Fetch failure.** The inline resync fetch fails (network fault, upstream
   5xx); atmos defers it to a background worker, which can also fail or land
   stale.

The problem is the composition. After a drop or failure, the chain state has
already advanced past the break, so subsequent commits for that DID link
cleanly and **never trigger the "next divergence"** the comment relies on.
The window stays broken indefinitely. This path is also entirely separate
from the failed-repo retry runner — that runner only retries failed backfill
*downloads*, not broken live chains — so no existing mechanism ever revisits
the account.

### Why deletes specifically

Creates and updates inside a broken window are recoverable — the next
`getRepo` of the account still contains those records. **A delete is not**: a
deleted record is simply absent from the repo, and the delete *event* is the
only thing that writes the tombstone. Lose the event and jetstream's archive
serves the pre-delete record forever. So the failure mode is not merely "lost
data" — it is "the archive permanently retains content the user deleted,"
which is the worse direction for an archive (takedown / retention obligations).

### How we reproduced it

A ground-truth checker knows every event the simulated network emitted and
asserts that every settled delete / account / identity event appears in
jetstream's sealed archive. In one hour of testing: 11 distinct failing
checks covering 13 distinct missing rows, all one signature.

- **Cleanest case — zero faults injected.** Chain break for one account;
  the resync arrived stale-ordered and was dropped (the dropped resync's rev
  matched the missing delete's rev exactly); the delete was then absent from
  the archive across 19 consecutive checks and two failed-repo retry passes
  over ~5 minutes, with no recovery. This proves the bug is a pure ordering
  race in normal operation, not a fault artifact.
- **Fault-assisted case.** An injected upstream 503 killed the inline
  resync; the one background attempt landed stale and was dropped; same
  permanent loss.

### Fix directions

- After a stale-drop or a failed resync, **reschedule it** — retry with
  backoff until the account's tombstone coverage actually lands above the
  break.
- Or fold broken-chain DIDs into the existing failed-repo retry runner so a
  single mechanism owns all repair.
- At minimum, **make it observable.** Today the only trace is a `WARN` log
  line ("dropped stale-ordered async resync",
  `internal/ingest/live/consumer.go:236`); there is no metric that says "this
  DID has an unrepaired window," so the loss is silent in production.

---

## Finding 2 — the lookback-floor check never re-runs after the hello

**Severity: high.** A gated subscriber can replay from below the lookback
floor — the exact thing the floor exists to prevent.

### What happens

For `requireHello` subscriptions, the handler resolves a `cursorPlan`
(including the lookback-floor clamp / reject decision) **at connect
admission**, then blocks waiting for the client's hello
(`internal/subscribe/handler.go:355-362`):

```go
if requireHello {
    select {
    case <-helloCh:
    case <-ctx.Done():
    ...
```

The hello can be held for many seconds. During that hold the lookback floor
can advance. When the hello finally arrives, delivery starts from the
**stale** `cursorPlan.StartSeq` computed before the wait — the floor is never
re-checked at delivery time. The result: the server replays from a cursor
that is now below the current floor, which the floor policy was specifically
designed to refuse (v2) or clamp up (v1).

### How we reproduced it

Under the gated policy, every held hello that survived to delivery violated
the property — 44 counterexamples in one run, rising to 70/hour in a later
run. One log-verified example: the floor advanced from 205147 to 206611
during a ~3.2 s hold; the client's saved cursor was 205163; the server
replayed from 205163 anyway, ~1.4k events below the live floor. The
by-construction check confirms this is the delivery path using the
pre-upgrade plan, not a client error.

### Fix direction

Re-evaluate the floor **after** the hello is received: re-clamp on the v1
path, or close with the too-old signal on the v2 path, using a fresh floor
read at delivery time rather than the admission-time `cursorPlan`.

---

## Finding 3 — no timeout while the server waits for a hello (possible DoS)

**Severity: medium-high.** Cheap resource exhaustion from unauthenticated
connections.

### What happens

The same `requireHello` wait
(`internal/subscribe/handler.go:355-362`) has **no deadline** — it blocks on
`select { case <-helloCh; case <-ctx.Done() }` for as long as the client
chooses to stay silent. The keepalive ping ticker
(`internal/subscribe/handler.go:449`, `pingInterval = 30s`) starts only
*after* the hello, inside the subscriber loop, so nothing closes an idle
pre-hello connection either.

Each pre-hello connection holds a handler goroutine, a reader goroutine, and
a file descriptor for as long as the client wants, at near-zero cost to the
client. A client that opens many `requireHello` connections and sends no
hello can exhaust descriptors or memory. Our tests observed client-side holds
up to ~48 s with no server-side close; the code has no bound at all.

### Fix direction

Bound the hello wait with a server deadline and close slow connections with a
policy signal, and/or run keepalive pings before the hello. A hello deadline
also caps Finding 2's below-floor bypass depth (to lookback + deadline), but
it does not replace the floor re-check.

---

## Finding 4 — a transient listRepos error during bootstrap kills the daemon

**Severity: medium.** A recoverable upstream hiccup takes the whole process
down instead of retrying.

### What happens

During bootstrap backfill, a transient error on the `listRepos` *listing*
pass aborts the daemon with a non-zero exit instead of retrying. The atmos
retry/backoff machinery covers repo *downloads* (`getRepo`), but not the
listing pass, so a single `listRepos` i/o timeout propagates:
`backfill/run.go` engine error → `orchestrator/bootstrap.go` → exit 1.

We saw two variants of the same "fatal listing error" behavior:

- (a) a transient `listRepos` i/o timeout during bootstrap, and
- (b) a `listRepos` cursor-loop detection error during the merge-discovery
  listing pass.

Both exit 1 and restart. In production before this testing, a supervisor
masked the restart; running the process directly under a restart policy made
the exit codes visible, which is how it surfaced.

### How we reproduced it

Across runs, jetstream-server exited 1 with the bootstrap-listRepos signature
repeatedly (7 times in one hour, 12–23 in later restart-heavy runs). The
exit is loud and log-identifiable; no data corruption results — the container
restarts with its data intact and recovers.

### Fix direction — your call

Either retry/backoff the bootstrap `listRepos` listing pass the way `getRepo`
downloads are already retried, or deliberately declare the process crash-only
for this class and let the supervisor/restart policy own recovery. Today it
is neither by design — it is an unretried listing error that happens to exit.

---

## Finding 5 — cold replay wedges below the readable-log floor in a
manifest-blind window

**Severity: low.** One subscriber connection errors out; no corruption.

### What happens

The v1 below-floor clamp
(`internal/subscribe/cursor.go:190-206`) only clamps when the manifest can
report a floor:

```go
if env.Manifest != nil && env.Lookback > 0 {
    floorSeq, _ := env.Manifest.LookbackFloor(env.Lookback)
    if startSeq < floorSeq { ... clamp or reject ... }
}
```

While the manifest floor is unresolved — not yet ready, or an empty window —
`LookbackFloor` returns 0, so `startSeq < floorSeq` is false and a raw
below-floor cursor (e.g. seq 1) passes through **unclamped**. It then reaches
cold replay, which finds nothing servable below the real floor and errors
after two no-progress passes:
`internal/subscribe/replay.go:174` — `"cold replay made no progress at seq N
before readable-log floor F (rotation seam invariant violated)"`.

### How we reproduced it

This was caught by a tripwire assertion that is supposed to never fire; it
fired 3 times in one hour. Log-verified detail: a replay admitted at raw seq
1 with the readable-log floor already at ~205k / ~193k. A restart preceded
the event in only one of the two verified cases, so this is not purely a
post-restart artifact — the common factor is the floor-unresolved window, not
the restart.

### Open question for you

Whether a genuine hole below the floor exists (a compaction / manifest seam)
or the only issue is admitting a below-floor connect during the
floor-unresolved window. Fix direction: hold or reject below-floor connects
while the floor is unresolved, rather than clamping against a floor of 0.

---

## Scope notes (what these tests do and do not cover)

- The end-to-end ground-truth checker (Finding 1) asserts coverage of
  **delete / account / identity / sync** events. Creates and updates are
  excluded because compaction legitimately erases them from the archive.
  Event **ordering** and **duplication** are not asserted (at-least-once
  delivery is spec-licensed).
- **fsync-ordering durability is out of scope here** — the simulator injects
  no disk faults, and process kills preserve the kernel page cache, so
  written-but-unsynced data always survives in this environment. The
  crash-recovery results prove metadata↔bytes consistency across restart, not
  fsync-before-commit ordering. Power-loss ordering stays with the existing
  strict-memory oracle tier in CI.
- One upstream behavior we deliberately do **not** flag as a bug: atmos's
  verify-queue drop-oldest shedding under sustained backpressure. Jetstream's
  own metric help text already documents this as permanent archival loss by
  design, so our checkers treat a shed as expected and re-baseline around it.
