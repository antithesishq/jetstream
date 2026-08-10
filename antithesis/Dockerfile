# syntax=docker/dockerfile:1.7
#
# Antithesis-only images. The production Dockerfile stays untouched: it
# ships a CGO_ENABLED=0 static binary on distroless, which cannot report
# to Antithesis (the SDK requires cgo, and coverage instrumentation
# injects a dynamic dependency on libvoidstar.so). This build flips that:
# it runs the Antithesis Go instrumentor over the module, compiles the
# instrumented tree with CGO_ENABLED=1 and `-tags antithesis` (which
# activates internal/dst), and lands on a glibc base with a shell so
# healthchecks and the multiverse debugger work.
#
# Stages:
#   build     — instrument + compile jetstream, simulator, simoracle,
#               and the thin workload driver
#   runtime   — template-free base shared by the service stages
#   server    — jetstream service: runtime + dictB + in-container commands
#   simoracle — simulator service: runtime + merged sim+oracle workload
#   workload  — thin client container; emits setup_complete and hosts
#               /opt/antithesis/test/v1 driver commands

# ──────────────────────────────────────────────────────────────────────
FROM golang:1.26.5-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

COPY . .

# Coverage instrumentation + assertion cataloging (default instrumentor
# mode). GOFLAGS exposes the `antithesis` build tag so assertions inside
# tag-gated files (internal/dst/dst_enabled.go) are cataloged; without it
# the cataloger resolves the stub and writes no catalog.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /instrumented && \
    GOFLAGS=-tags=antithesis go tool antithesis-go-instrumentor \
      -skip_test_files=true /src /instrumented

# Compile the instrumented tree, not /src. cgo must stay ON.
WORKDIR /instrumented/customer
ENV CGO_ENABLED=1
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/jetstream ./cmd/jetstream && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/simulator ./cmd/simulator && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/simoracle ./cmd/simoracle && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/jetstream-workload ./antithesis/workload/cmd/workload

# Stage-2 dictionary rotation (Q19): a second jetstream binary whose
# embedded /subscribe-v2 dictionary differs ONLY in its dictionary ID.
# internal/zstddict.ParseID reads bytes 4-8 as a little-endian uint32
# (RFC 8878 §5), so overwriting them with a different nonzero constant
# (0x20260808, LE bytes 08 08 26 20) yields identical compression
# content under a new ID — all rotation semantics require. The cmp
# check fails the build unless the patched blob differs from the
# original in at least one byte and every differing offset lies in
# bytes 5-8 (cmp -l is 1-based): magic intact, IDs different, content
# identical — which is exactly what makes ParseID yield two distinct
# nonzero IDs. The original blob is restored afterwards.
# Adjacency invariant: the patched constant must never be idA±1 nor
# 999999999 — those are the workload's bogus-dictionary menu values,
# and a collision would turn a bogus draw into a real ID.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cp internal/subscribe/zstd_dictionary_v2 /tmp/dict-a && \
    printf '\010\010\046\040' | dd of=internal/subscribe/zstd_dictionary_v2 \
      bs=1 seek=4 count=4 conv=notrunc && \
    test "$(od -A n -t x1 -j 4 -N 4 internal/subscribe/zstd_dictionary_v2 | tr -d ' ')" = "08082620" && \
    diffs=$(cmp -l /tmp/dict-a internal/subscribe/zstd_dictionary_v2 | awk '{print $1}') && \
    test -n "$diffs" && \
    for off in $diffs; do \
      test "$off" -ge 5 && test "$off" -le 8 || exit 1; \
    done && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/jetstream-dictb ./cmd/jetstream && \
    cp /tmp/dict-a internal/subscribe/zstd_dictionary_v2

# ──────────────────────────────────────────────────────────────────────
FROM debian:stable-slim AS runtime

ENV NO_COLOR=1
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/jetstream /out/simulator /usr/local/bin/
# Symbol table for coverage symbolization. The filename must stay exactly
# as the instrumentor emitted it.
COPY --from=build /instrumented/symbols/*.sym.tsv /symbols/

RUN mkdir -p /data

EXPOSE 8080 6060 7777

# No ENTRYPOINT: docker-compose.yaml supplies the command per service
# (`jetstream serve` or `simulator serve`).

# ──────────────────────────────────────────────────────────────────────
# The jetstream service image: runtime plus the in-container anytime_
# commands. The kill and quiet-durability commands run IN this
# container (test commands execute in their source container): that
# keeps their coordination — the quiet-until marker that suppresses
# kills and the kill ledger — on the same-container filesystem under
# /var/antithesis-harness, avoiding a shared volume that would couple
# fault domains. jetstream runs as the container's main process; the
# compose `restart: always` policy restarts the container after a kill
# (exit 0/137 are ignored by Antithesis, anything else is flagged).
# The simulator service uses the simoracle stage below.
FROM runtime AS server

# Dictionary rotation (Q19): the second binary (patched dictionary ID)
# and the marker-file entrypoint that selects between the two. The
# anytime_flip_dictionary command toggles /var/antithesis-harness/dict-b
# and kills the process; the restart re-enters jetstream-entry, which
# execs the selected binary (exec preserves the exit-code contract).
COPY --from=build /out/jetstream-dictb /usr/local/bin/jetstream-dictb
COPY antithesis/server/jetstream-entry.sh /usr/local/bin/jetstream-entry
COPY --from=build /out/jetstream-workload /opt/antithesis/test/v1/main/helper_workload
RUN chmod +x /usr/local/bin/jetstream-entry && \
    mkdir -p /var/antithesis-harness && \
    ln -s helper_workload /opt/antithesis/test/v1/main/anytime_kill_jetstream && \
    ln -s helper_workload /opt/antithesis/test/v1/main/anytime_quiet_durability_check && \
    ln -s helper_workload /opt/antithesis/test/v1/main/anytime_flip_dictionary

# ──────────────────────────────────────────────────────────────────────
# The simulator-service image (stage 4): runtime plus the merged
# sim+oracle binary and its in-container test commands. simoracle serve
# replaces `simulator serve` as the container's main process — one
# process holding both the world and the ground-truth checkers. The
# test commands (anytime_ground_truth_check, first_seed_markers) run IN
# this container and call the serve process over its loopback-only
# control listener (127.0.0.1:7778), which is never exposed on the
# docker network. The shared `runtime` stage above stays template-free.
FROM runtime AS simoracle

COPY --from=build /out/simoracle /usr/local/bin/simoracle
COPY --from=build /out/simoracle /opt/antithesis/test/v1/main/helper_simoracle
RUN ln -s helper_simoracle /opt/antithesis/test/v1/main/anytime_ground_truth_check && \
    ln -s helper_simoracle /opt/antithesis/test/v1/main/first_seed_markers

# ──────────────────────────────────────────────────────────────────────
FROM debian:stable-slim AS workload

ENV NO_COLOR=1
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

COPY antithesis/setup-complete.sh /usr/local/bin/setup-complete.sh
COPY antithesis/workload/entrypoint.sh /usr/local/bin/workload-entrypoint.sh
RUN chmod +x /usr/local/bin/setup-complete.sh /usr/local/bin/workload-entrypoint.sh

# The instrumented driver binary, its symbols, and the test template.
# The binary lives inside the template as helper_workload (Antithesis
# ignores helper_-prefixed files as commands); the test commands are
# relative symlinks to it, and the driver dispatches on argv[0].
# Relative links survive snouty's host-side template extraction, which
# an absolute /usr/local/bin target does not.
COPY --from=build /instrumented/symbols/*.sym.tsv /symbols/
COPY antithesis/test/v1/ /opt/antithesis/test/v1/
COPY --from=build /out/jetstream-workload /opt/antithesis/test/v1/main/helper_workload

ENTRYPOINT ["/usr/local/bin/workload-entrypoint.sh"]
