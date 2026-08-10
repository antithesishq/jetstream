---
sut_path: /home/exedev/jetstream
commit: written at stage 1 close (2026-08-06); see git log
updated: 2026-08-06
---

# Process topology inside the Antithesis environment

What actually runs in each container, how the processes connect to one
another, and the fault-model facts that govern what can happen to those
connections. Companion to `deployment-topology.md` (the design); this
file records the as-built runtime.

## The fault model that governs everything below

- **Network faults never terminate connections.** The worst the
  platform can do is drop packets on a link for a period of time. A
  TCP connection therefore never sees RST/FIN from a platform fault —
  it just goes silent.
- **The only way a connection terminates is process death** (our DIY
  kill, or a platform node fault). Peer processes observe that as a
  normal close/reset.
- Consequence for reachability reasoning: any "reconnected" or
  "redialed" code path needs either (a) sustained packet loss long
  enough to trip an APPLICATION-level read/keepalive timeout — the
  client then closes its own socket and redials — or (b) the peer
  process dying. This is why the live-reconnect probe is rare: the
  jetstream→relay websocket only "breaks" when a packet-drop window
  outlasts the atmos client's own timeout, and we never kill the
  simulator.
- Platform faults also include CPU throttling, thread pausing, and
  node hangs; clock faults are out of the tenant's menu (Q1); there is
  no disk-fault injection (Q7).
- `ANTITHESIS_STOP_FAULTS <seconds>` (a binary injected into every
  container, path in the env var of the same name) pauses ALL platform
  faults for the duration; overlapping requests merge. It does NOT
  pause workload-implemented faults — which is why the kill command
  honors the quiet marker itself (C5).

## Containers and their process trees

Three containers, one replica each, all on one Docker network
(`jetstream_default`), all on the same physical host.

### jetstream-server (image `jetstream-server:latest`)

```
pid 1  docker-init                        (compose init: true)
 └─ /usr/local/bin/jetstream serve       (the SUT, main process;
                                          compose restart: always)
    [transient] /opt/antithesis/test/v1/main/anytime_kill_jetstream
    [transient] /opt/antithesis/test/v1/main/anytime_quiet_durability_check
```

- Exit-code contract (the reason `restart: always` is safe): Antithesis
  ignores container exits with code 0 (clean SIGTERM shutdown) and 137
  (SIGKILL). ANY other exit code — e.g. a Go panic's exit 2 — is
  flagged by the built-in "No unexpected container exits". The DIY
  kill only ever produces 0 or 137, so it stays invisible while real
  crashes surface natively. The container restarts with /data intact,
  so crash recovery is exercised on every kill.
- The two `anytime_` commands are symlinks to the instrumented
  workload binary (`helper_workload`), executed IN this container by
  the Antithesis composer. They live here deliberately: the kill must
  signal a local process, and kill-suppression coordinates through
  local files, avoiding a cross-container shared volume that would
  couple fault domains.
- Local harness state (container fs, survives process restarts, not
  container replacement): `/var/antithesis-harness/quiet-until`
  (kill-suppression marker) and `/var/antithesis-harness/kill-ledger.jsonl`
  (attempted-signal ledger).
- Listeners: `:8080` public (websocket `/subscribe`, `/subscribe-v2`;
  XRPC `planBackfill`, `getSegment`, `getBlock`, `listSegments`,
  `getZstdDictionary`), `:6060` debug (`/readyz`, `/metrics`, pprof).
- Data: `/data` (pebble store + segments), container-fs persistent
  across process restarts — which is what makes the crash-recovery
  arms (resume from merging / steady phase) reachable.

### jetstream-simulator (image `jetstream-simoracle:latest`, stage 4)

```
pid 1  docker-init
 └─ /usr/local/bin/simoracle serve       (merged sim+oracle: PLC + PDS +
                                          relay mux AND the privileged
                                          workload, one process)
    [transient] /opt/antithesis/test/v1/main/anytime_ground_truth_check
    [transient] /opt/antithesis/test/v1/main/first_seed_markers
```

- The serve process holds the `*world.World` (ground truth) plus five
  workload goroutines: firehose expected-side drain, settling sampler,
  fault-plan armory, marker pump, and the runtime-account discovery
  trigger. It must NEVER be killed — the accumulated expected event
  log and the settling watermarks have no restart story, by design.
  The compose service keeps NO restart policy for the same reason.
- Two listeners: `:7777` (single public mux: `com.atproto.sync.getRepo`,
  `listRepos`, `subscribeRepos` websocket, PLC resolution — binds only
  AFTER world seeding, which the healthcheck and the SUT's depends_on
  rely on) and `127.0.0.1:7778` (loopback-ONLY control plane the two
  test commands call: run-ground-truth-check, seed-markers, status,
  healthz — never exposed on the docker network; it can mutate the
  world).
- The two test commands are symlinks to the same simoracle binary
  (argv[0] dispatch); they run IN this container, request platform
  quiet windows via `ANTITHESIS_STOP_FAULTS`, call the loopback
  control plane, log the JSON result, and always exit 0. Assertions
  for the coverage check fire in the SERVE process (it holds the world
  and the accumulated expectations).
- Cross-container quiet-window gap (accepted): the DIY kill's
  suppression marker lives in the jetstream container's filesystem, so
  a workload kill CAN land inside this container's quiet window; the
  coverage check's void discipline (pre/post scrapes of process start
  time, phase, cursor) converts that into a voided attempt.
- New outbound connections (stage 4): scrapes of
  `jetstream-server:6060/metrics` (guards + settling), and archive
  reads via `jetstream-server:8080` (`listSegments` + whole-file
  `getSegment`) during quiet-window checks.
- One process still means jetstream can never be partitioned from PLC
  while the relay stays reachable (known ceiling,
  deployment-topology.md).
- Data: `/data/simulator` (pebble; the seeded world). Trace:
  `$ANTITHESIS_OUTPUT_DIR/oracle-trace.jsonl` (fault armings + fired
  deltas, marker/adversarial ledger, C0/settledU/ring stats, check
  outcomes; absent outside Antithesis).

### jetstream-workload (image `jetstream-workload:latest`)

```
pid 1  docker-init
 └─ bash /usr/local/bin/workload-entrypoint.sh
     └─ sleep infinity                    (after emitting setup_complete)
    [transient] /opt/antithesis/test/v1/main/parallel_driver_subscribe
    [transient] /opt/antithesis/test/v1/main/parallel_driver_backfill
    [transient] /opt/antithesis/test/v1/main/parallel_driver_egress
```

- The entrypoint polls `jetstream-server:6060/readyz`, then emits
  `setup_complete` (sole emitter in the deployment) and idles.
  `/readyz` passes during bootstrap — earlier than archive readiness —
  so driver commands run against a bootstrapping server in early
  timeline branches (this is what makes the not-ready-503 probe
  reachable).
- The three drivers are symlinks to the same instrumented workload
  binary; the composer schedules them concurrently and repeatedly.
- Freely faultable: partitions/throttles between this container and
  jetstream-server are the client-path fault surface.

## Connection map

```
                              :7777 HTTP  getRepo / listRepos / PLC
      ┌──────────────────────◄──────────────────────┐
      │                       :7777 WS   subscribeRepos (live tail)
      │                      ◄──────────────────────┤
┌─────┴──────────┐                          ┌────────┴────────┐
│ jetstream-     │                          │ jetstream-      │
│ simulator      │                          │ server (SUT)    │
│ (upstream)     │                          │  :8080 public   │
└────────────────┘                          │  :6060 debug    │
   no template,                             └───▲────────▲────┘
   never killed                                 │        │
                        :8080 WS /subscribe,    │        │ :6060 HTTP
                        /subscribe-v2           │        │ /readyz poll
                        :8080 HTTP XRPC         │        │ (entrypoint,
                        (plan/segment/block/    │        │  once at boot)
                        list/dictionary)        │        │
                                     ┌──────────┴────────┴──┐
                                     │ jetstream-workload   │
                                     │ (thin client driver) │
                                     └──────────────────────┘

   In-container only (jetstream-server): anytime_kill_jetstream
   signals the local jetstream process; anytime_quiet_durability_check
   verifies via localhost:8080 + localhost:6060 and coordinates with
   the kill through /var/antithesis-harness files.
```

Direction of every arrow above is client→server at dial time. There
are NO connections between the workload and the simulator, and none of
the containers reaches anything outside the environment (hermetic).

## Who kills whom, who reconnects how

| Connection | Broken by | Recovery path |
|---|---|---|
| jetstream → sim `subscribeRepos` WS | jetstream process death (DIY kill); or packet drops outlasting the atmos client timeout | fresh connect on restart; or in-process atmos reconnect (`OnReconnect` → the rare live-reconnect probe) |
| jetstream → sim HTTP (getRepo etc.) | per-request failures under packet drops | atmos retries; failures recorded to the backfill store, retried by the 45s retry runner |
| workload → jetstream WS/HTTP | jetstream process death; packet drops → client timeouts | drivers treat as transient and exit 0; next invocation redials |
| in-container signals | n/a | container exits (0 or 137) and `restart: always` brings it back; any other exit code is flagged by the platform |
