# v2-zstd-negotiation-never-undecodable

## What led here

`/subscribe-v2`'s compression is an application-layer, dictionary-ID-negotiated
scheme with a hard safety claim attached to it, stated three times:

- `internal/subscribe/doc.go:162-171` — "An unknown or retired ID is a pre-upgrade
  400 carrying the current ID — **the server never sends frames a client can't
  decode.** The legacy v1 opt-ins are 400s on v2, and permessage-deflate is NEVER
  negotiated (a deflate offer silently falls back to uncompressed per RFC 7692)."
- `specs/client.md` §"Compression" step 5 — "**Degradation is never fatal**:
  dictionary fetch failure at startup, parse failure, or rotation-refetch failure
  all degrade to an uncompressed tail with a logged warning. Compression is an
  optimization; the tail must keep flowing."
- `internal/subscribe/compress.go:82-89` — `ZstdDictRejectedMarker = "unknown zstd
  dictionary id"`, "The thick client substring-matches it … to distinguish 'the
  server rotated its dictionary — refetch and reconnect' from an unrelated 400."

So there are two guarantees to test, and they pull in opposite directions: the
server must be *strict* (never emit an undecodable frame) while the client must be
*forgiving* (never let a compression problem end the stream). The interesting
failures live where those meet — a rotation while connections are live.

Bug-history context: **#295** (validated, closed 2026-07-10) was a ~11x cold-path
zstd throughput collapse whose profile showed "24.7% `doubleFastEncoderDict.Reset`
+ 6.5% `fastEncoderDict.Reset` — ~93% of each ~26 µs `EncodeAll` is dictionary-table
re-priming, a fixed tax independent of the ~581 B payload." Payload-independent
cost ⇒ per-message overhead, not compression work. The fix was two-part: an encoder
free list (`internal/subscribe/encoderpool.go`, limit `min(GOMAXPROCS, 32)` at
`compress.go:32`) and shared `*Entry` memoization through the cold block cache
(`blockcache.go:43-51`, `:172-197`). Notably, "**the adversarial-slow detector did
not fire** (progress is steady, just slow)" — the existing safety net was blind to
it. That is a warning for this property too: a compression pathology shows up as
throughput, not as an error.

## The exact invariant

Run one or more clients with `WithZstdCompression()` (or `cmd/client subscribe
--zstd` / `loadtest --zstd`, v2 URLs only) against jetstream, and rotate the
server's dictionary mid-run.

**Always (server strictness):** every websocket message of type BINARY delivered
on a `/subscribe-v2` connection decodes successfully under the dictionary ID that
connection negotiated in `?zstdDictionary=<id>`. A decode failure is the violation.
Assertion message must be distinct from the client-side degradation checks.

**Always (no undecodable-frame fallback):** if the server accepted the handshake
(101), it accepted the exact ID the client sent — `handler.go:139-145` 400s
otherwise. Equivalently: a client must never observe a 101 followed by frames it
cannot decode. This is the same claim as above from the other side, but it is worth
one assertion because a regression could take either form (wrong dictionary chosen
server-side, or the ID check weakened).

**AlwaysOrUnreachable (deflate is never on v2):** the v2 handshake response never
contains a `Sec-WebSocket-Extensions: permessage-deflate` acceptance, even when the
client offers it. `handler.go:277-280` sets `CompressionDisabled` whenever
`wantZstd || deps.V2`; `internal/client/live.go:401-406` deliberately does not even
offer it. A workload must offer it explicitly (raw client) for this to be
reachable — hence `AlwaysOrUnreachable`.

**Always (no loss across renegotiation):** the set of retained events (immortal
marker kinds, per `v2-replay-covers-retained-events`) delivered by a compressed
consumer across a dictionary rotation has no gap. The reconnect resumes at
`lastSeq` (`internal/client/live.go:373-374`), so a rotation must cost zero events.

**Always (degradation is never fatal):** a compression problem never ends the
stream. Concretely: no `ErrFatal` is yielded whose cause is a dictionary fetch,
parse, decode, or rejection. `newLiveConsumer` (`live.go:150-170`) degrades on
parse/decoder-construction failure; `session` (`live.go:266-277`) surfaces a
per-frame decode failure as a recoverable error and `continue`s; `refreshDict`
(`live.go:329-353`) sheds compression rather than failing.

**Sometimes**, all mandatory:
- `Sometimes("server refused a stale dictionary ID with an unknown-zstd-dictionary-id 400")`
- `Sometimes("consumer refetched the rotated dictionary and reconnected compressed")` — the `id != rejected` success arm at `live.go:336-345`
- `Sometimes("consumer shed compression and continued uncompressed for its lifetime")` — the fallthrough at `live.go:348-352`
- `Sometimes("a v2 connection delivered at least one binary zstd frame")` — the anti-vacuity floor; without it the whole property passes on an uncompressed run

## Where it can break, in code

- `internal/subscribe/handler.go:134-145` — the ID check. `strconv.ParseUint(rawDict,
  10, 32)`, reject `id == 0` or a parse error, then `if uint32(id) != DictionaryV2ID`
  → 400 with `ZstdDictRejectedMarker` **and** the current ID. The truncation to
  `uint32` after parsing with bitSize 32 is safe, but note the comparison is
  exact-equality against a single compiled-in ID: the server publishes **exactly
  one** dictionary (`internal/xrpcapi/getzstddictionary.go:16-18`). There is no
  grace window where both the old and new dictionary are accepted, which is what
  makes rotation a hard cutover for every connected client at once.
- `internal/subscribe/handler.go:127-132` — v1 opt-ins (`compress=true`,
  `Socket-Encoding: zstd`) are 400s on v2. Cheap to assert; a regression here would
  serve v1-dictionary frames to a v2 client, i.e. exactly the undecodable-frame
  failure.
- `internal/subscribe/handler.go:148-154` — the v1 endpoint's *both-schemes* 400
  ("choose one compression scheme"). Independent boundary worth its own case: zstd
  + `permessage-deflate` offered together would double-compress.
- `internal/subscribe/entry.go:112-140` — `Compressed()` and `CompressedV2()` are
  separately memoized (`compressedOnce` / `compressedV2Once`) over separately
  memoized bodies, so a shared `*Entry` served concurrently to a v1-zstd and a
  v2-zstd subscriber cannot cross-contaminate. This is the mechanism that makes
  "one Entry, two wires, two dictionaries" safe; a refactor collapsing the four
  `sync.Once`es into fewer would produce frames compressed with the wrong
  dictionary — the exact undecodable-frame failure, and it would only show up under
  *concurrent* v1+v2 subscribers on the same event. **Run both endpoint types
  against the same instance simultaneously**; nothing else reaches this.
- `internal/subscribe/handler.go:532-547` — the write path picks
  `Compressed()`/`CompressedV2()` by `deps.V2` under a per-connection fixed
  `compress` bool (`:431`). `compress` is derived from the metrics `scheme`
  (`:297-304`), which is itself an *echo* of the library's decision rather than an
  observation of it — the comment admits "exotic extension params a client could
  send that make the library refuse deflate would be mislabeled." Mislabeling only
  affects the metric, not the frame type, because `wantZstd` drives both. Confirm
  that stays true.
- `internal/xrpcapi/getzstddictionary.go:44-55` — `?id=` mismatch is a **404**
  (`DictionaryNotFound`) carrying the current ID; no `?id=` returns the current
  dictionary. The client always calls with `0` (`internal/client/engine.go:745`:
  `JetstreamGetZstdDictionary(ctx, e.cfg.XRPC, 0)`), so it always gets the current
  one — which is what makes `refreshDict` able to recover. A regression that made
  `0` mean "id 0" would 404 every refetch and force permanent uncompressed
  operation (degraded, not broken — caught by the `Sometimes` for the recover arm
  going unreached).
- `internal/client/live.go:336` — `if id, perr := zstddict.ParseID(blob); perr == nil
  && id != rejected`. The `id != rejected` guard is the mixed-fleet protection: if a
  load balancer routes the refetch to an *old* server, the refetch returns the very
  ID just rejected and the client sheds compression instead of 400-looping. It is
  the most interesting state in the property. **Reachability, corrected per Q19:**
  not via two containers at different dictionary versions behind one address (the
  two-image plan is dropped), but via a **fast A→B→A marker flip** — the client
  is rejected while the server is on B and refetches after it has flipped back to
  A — or, equivalently, a network fault landing inside the 400→refetch window so
  the refetch fails outright. Both take the same `live.go:348-353` shed arm.
- `internal/client/live.go:316-319` — `WithDecoderMaxMemory(uint64(readLimit))` is
  the decompression-bomb guard; `SetReadLimit` bounds only *compressed* bytes and
  the library default is 64 GiB. A regression removing this turns a hostile or
  corrupt frame into an unbounded allocation in the client. Reachable by faulting
  the frame bytes in transit (congestion-induced corruption is not how Antithesis
  works, but a malicious-server variant can be modeled with a proxy container).
- `internal/subscribe/encoderpool.go:58-69` — `get()` **blocks** when all
  `min(GOMAXPROCS, 32)` encoders are busy. At high compressed fanout this is a
  bounded-parallel ceiling, not a correctness issue, but under CPU throttling it
  converts into per-frame latency that can trip `frameWriteTimeout`
  (`handler.go:33`, 5s) and drop the connection — a compression pathology
  surfacing as churn. `specs/gotchas.md:69` names the residual: "more than pool-cap
  concurrent in-bubble compressions would build a fresh in-bubble encoder; no
  current test approaches that."

## How to actually rotate the dictionary — patch four bytes (Q19)

`DictionaryV2ID` is parsed at init from the **embedded** `zstd_dictionary_v2`
(`internal/subscribe/compress.go:76`, `:94-104`) and panics on a bad blob. There
is no runtime rotation knob — no flag, no env var, no file override.

**Resolved mechanism: no second image. Overwrite bytes 4–8 of a copy of the
embedded blob.** Verified at `internal/zstddict/zstddict.go:12-30`: `ParseID`
reads only the RFC 8878 §5 structured-dictionary header — magic `0xEC30A437` in
bytes 0–4, then `binary.LittleEndian.Uint32(dict[4:8])` as the dictionary ID,
with 0 reserved. So copying the embedded blob and writing a *different nonzero
little-endian uint32* into bytes 4–8 yields a dictionary with **identical
compression content and a different ID**, which is all rotation semantics
require: the server 400s the old ID (`handler.go:139-145`) and the client's
`refreshDict` accepts the new blob because `id != rejected` (`live.go:336`).

**Agreed setup.** One image containing two binaries, `jetstream-dictA` and
`jetstream-dictB`; the entrypoint selects between them by a marker file; an
`anytime_` command flips the marker and restarts the process (Q1 established
that DIY node faults from an `anytime_` command are available). Roughly 4 lines
of Dockerfile between two `go build`s. That reaches **both** recovery arms:

- **refetch-and-reconnect-compressed** (`live.go:334-347`) fires naturally on the
  first reconnect after a flip.
- **shed-compression-permanently** (`live.go:348-353`) fires when the refetch
  fails or returns the just-rejected ID — reachable via a network fault in the
  400→refetch window, or a fast **A→B→A flip**. Both Antithesis-native, and both
  inside the default fault set.

**Keep the cheap probe as well.** A thin-driver connect with a bogus
`?zstdDictionary=<id>` asserts server strictness and the
`ZstdDictRejectedMarker` body for near-zero cost. It never reaches the client
recovery arms — the real client only sends IDs it just fetched from that same
server — so it **complements** the flip rather than replacing it.

**`testing/dicttrain` genuinely cannot help.** It captures 100k+ frames from a
*live* `/subscribe-v2` and shells out to the `zstd` CLI, so it is unusable
headlessly.

### ~~Superseded: the three-option ladder~~

Recorded so the trade is visible if revisited. (1) *Two images* — a second
jetstream image with a retrained dictionary, plus a network fault steering the
client's reconnect. Rejected: the 4-byte ID patch buys the same rotation
semantics for a fraction of the build time, registry space, and compose
complexity. (2) *Custom fault swapping the binary at runtime* — rejected as
awkward against a `distroless/static:nonroot` runtime stage with no shell; the
two-binaries-one-image + marker-file form sidesteps it entirely. (3)
*Client-side bogus ID only* — **retained**, but as a complement rather than the
cheap-start-instead-of, since it cannot reach `refreshDict`.

## What goes wrong if violated

- Server strictness broken: every compressed consumer's tail dies on undecodable
  frames. The client surfaces each as a recoverable error and *continues*
  (`live.go:270-277`), so the stream stays "up" while delivering **nothing** — a
  silent total outage that looks healthy from the outside. This is the worst
  failure mode in the property precisely because the client's forgiveness hides it.
  A workload assertion on "frames delivered per second while a connection is
  compressed" is the only external signal.
- Degradation made fatal: a dictionary hiccup takes down every consumer's stream.
- Loss across rotation: events in the window between the rejected connect and the
  recovered connect vanish, with only a logged warning server-side.

## Where it runs (topology)

Per Q6: the **thin client-driver** container. Every clause is judged from
server-advertised state — the handshake status and body, the frames delivered,
the client's own yielded errors — with no world ground truth, so the container
can be freely partitioned and throttled, which is what the shed arm needs. The
`anytime_` marker flip targets the **jetstream** container and is a workload
action, not a platform fault. There is no `/_oracle` control plane; sim and
oracle workload are merged into a separate process this property does not touch.

## Instrumentation notes

**Both `refreshDict` arms are free to instrument (Q2).** The SDK is approved
behind a paradedb-style `internal/dst` build-tag wrapper, and separately
verified: `go list -deps ./cmd/jetstream` shows the production binary does
**not** depend on `internal/client`, so assertions at
`internal/client/live.go:341` and `:351` never enter the SUT image regardless.
Server-side additions are likewise day-1 behind the same wrapper.

Workload-side covers server strictness (decode every binary frame), the
no-fatal clause, and the loss clause. The two `refreshDict` arms are internal to
the client and need SDK calls at `internal/client/live.go:341` (recover) and `:351`
(shed) — a workload can only infer them from the absence of binary frames after a
reconnect, which is fragile. Server-side, `internal/subscribe/metrics.go` already
labels `subscribers` and `events_sent_total` by scheme
(`compressionSchemeNone/Zstd/Deflate`, `handler.go:297-304`, `:432`), and
`bytes_sent_total` vs `bytes_encoded_total` gives the compression ratio — a
workload scraping `/metrics` on the debug listener can assert
`subscribers{scheme="deflate"} == 0` for the v2 route as an independent check on the
never-negotiate-deflate clause without parsing handshake headers.

## Open Questions

- ~~Is building a second image with a different embedded dictionary acceptable
  in the harness?~~ **Answered by Q19: no second image, and none is needed.** The
  4-byte dictionary-ID patch (bytes 4–8 of a copy of the embedded blob, per RFC
  8878 §5, verified at `internal/zstddict/zstddict.go:12-30`) gives identical
  compression content under a different ID, so one image with two binaries and a
  marker-file entrypoint reaches **both** `refreshDict` arms. The
  "degrades to server-strictness only" branch of this question is dead.
- ~~**New (from Q19).** The A→B→A flip has a timing requirement nobody has sized…~~
  **Answered by the stage-2 implementation (2026-08-08).** The double flip is a
  1-in-4 sub-draw of `anytime_flip_dictionary`, relayed through the container
  entry script (the command dies with its own SIGKILL, so the restarted
  container executes the second phase): serve the flipped dictionary for a
  relay delay drawn from **{2,3,4}s**, then toggle back and kill again. The
  realistic shed path is NOT the one-HTTP-round-trip refetch landing exactly on
  the flipped-back ID — it is (a) a refetch straddling the flip-back kill
  (connection refused mid-restart → blob nil → shed) or (b) a packet-drop
  fault landing in the 400→refetch gap. Both take `live.go:348-353`. The shed
  `Reachable` stays report-only in the stage-2 gate; the refetch-success arm
  fires deterministically on any single flip.
- Can a compressed connection's *first* frame ever arrive before the client's
  decoder is ready? `newLiveConsumer` builds the decoder before the dial
  (`live.go:150-170`, then `session` dials at `:253`), so no — but the decoder is
  swapped mid-run by `refreshDict` (`live.go:337-340`) while `Run`'s deferred
  `Close` (`live.go:192-196`) closes "whatever is current at exit." `refreshDict`
  is called from `Run`'s loop between sessions, so no session is reading during the
  swap. Worth an explicit check that no code path calls `refreshDict` concurrently
  with `session`. `(partial: call-site analysis shows refreshDict runs only between
  sessions on Run's goroutine; no second caller found, but the zstd.Decoder's own
  concurrency contract during Close-while-idle was not verified)`
- ~~Does `handler.go`'s v2 path reject a **deflate offer** or silently ignore
  it?~~ **Answered — an existing test already pins it.**
  `internal/subscribe/handler_v2_compression_test.go:152-155`
  (`TestHandlerV2_NeverNegotiatesDeflate`) is exactly the raw-client check this
  question asked for: it pins deflate removal on v2. The
  `AlwaysOrUnreachable` clause therefore duplicates existing coverage and, per
  the evaluation that lowered this property to P2, should be kept only as a cheap
  wire-level regression net — the property's real remaining value is the
  `encoderPool`/`frameWriteTimeout` throttle arm (how #295 hid) plus the two
  `refreshDict` arms Q19 now makes reachable.

### Investigation Log

#### What the 2026-08-02 maintainer interview settled here (Q19, Q1, Q2, Q6)

- Examined: `open-questions.md` Q19 (dictionary rotation), Q1 (faults), Q2
  (SDK), Q6 (topology); verified in code `internal/zstddict/zstddict.go:12-30`
  (magic constant and `ParseID` reading `dict[4:8]` little-endian, 0 reserved),
  `internal/subscribe/compress.go:76,94-104` (embed + init parse),
  `internal/subscribe/handler.go:134-145` (the exact-equality ID check),
  `internal/client/live.go:334-353` (both recovery arms),
  `internal/subscribe/handler_v2_compression_test.go:152-155`.
- Found (Q19): rotation needs only a **different dictionary ID**, not a
  different dictionary. `ParseID` inspects nothing but the 8-byte structured
  header, so overwriting bytes 4–8 with another nonzero LE uint32 produces a
  blob with identical compression content and a new ID — the server 400s the old
  ID, the client's `id != rejected` guard accepts the new blob. One image, two
  binaries, marker-file entrypoint, `anytime_` flip-and-restart. Both
  `refreshDict` arms reachable; the shed arm via a fast A→B→A flip or a network
  fault in the 400→refetch window.
- Found (Q19): `testing/dicttrain` cannot be used — it needs a live firehose and
  the `zstd` CLI. There is no flag, env var, or file override for the dictionary
  anywhere.
- Found (Q1): the `anytime_` restart capability that the flip depends on is
  available (node faults are DIY from a test command, "with a small amount of
  work"); the network faults the shed arm wants are in the default set. Clock
  faults are punted and are irrelevant here.
- Found (Q2/Q6): SDK approved behind `internal/dst`; `internal/client` is absent
  from `go list -deps ./cmd/jetstream`, so `live.go:341/:351` assertions are
  free. Property runs in the thin client driver.
- Not found: any pre-existing coverage of either `refreshDict` arm (still 25
  lines with none), and no sizing of the A→B→A window — recorded as a new
  `(partial: …)` question.
- Conclusion: the rotation section is rewritten around the 4-byte ID patch and
  the old three-option ladder is retained as explicitly superseded; the
  mixed-fleet bullet's "two containers behind one address" mechanism is replaced
  with the flip/fault pair; the second-image open question is retired and the
  deflate one closed against an existing test; one new sizing question added.

> ~~**Wrapper status:** references to `internal/dst` above describe the **agreed design**
> (Q2), not existing code.~~ **Stale since stage 1:** `internal/dst` exists (enabled +
> stub pairs behind the `antithesis` build tag), the SDK is in `go.mod`, and as of
> stage 2 both `refreshDict` arms carry probes
> (`internal/client/live.go`, `ClientDictRefetched` / `ClientDictShedCompression` —
> still absent from `go list -deps ./cmd/jetstream`).
