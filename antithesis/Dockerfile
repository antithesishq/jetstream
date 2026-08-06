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
#   build    — instrument + compile jetstream and simulator
#   runtime  — image shared by the jetstream and simulator services
#   workload — thin client container; emits setup_complete and hosts
#              /opt/antithesis/test/v1 for later test templates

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
#
# ONE INSTRUMENTOR RUN PER BINARY, each with its own -prefix AND its
# own exclusion list. A single shared run gives all binaries one module
# identity (the module hash derives from the symbol-table CONTENT, so
# -prefix alone does not split it) and the platform then deduplicates
# "Software was instrumented" to whichever process registers first (the
# simulator, which boots first) — jetstream's coverage identity becomes
# ambiguous. Excluding the mains each binary can never execute makes
# every tree's instrumented content — and therefore its module hash —
# unique, so all three binaries register as distinct modules.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /instr-jetstream /instr-simulator /instr-workload && \
    printf '%s\n' antithesis/workload cmd/simulator cmd/client cmd/compare testing > /tmp/excl-jetstream && \
    printf '%s\n' antithesis/workload cmd/jetstream cmd/client cmd/compare testing > /tmp/excl-simulator && \
    printf '%s\n' cmd/jetstream cmd/simulator cmd/client cmd/compare testing > /tmp/excl-workload && \
    GOFLAGS=-tags=antithesis go tool antithesis-go-instrumentor \
      -skip_test_files=true -prefix jetstream -exclude /tmp/excl-jetstream /src /instr-jetstream && \
    GOFLAGS=-tags=antithesis go tool antithesis-go-instrumentor \
      -skip_test_files=true -prefix simulator -exclude /tmp/excl-simulator /src /instr-simulator && \
    GOFLAGS=-tags=antithesis go tool antithesis-go-instrumentor \
      -skip_test_files=true -prefix workload -exclude /tmp/excl-workload /src /instr-workload

# Compile each binary from ITS OWN instrumented tree. cgo must stay ON.
ENV CGO_ENABLED=1
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd /instr-jetstream/customer && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/jetstream ./cmd/jetstream && \
    cd /instr-simulator/customer && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/simulator ./cmd/simulator && \
    cd /instr-workload/customer && \
    go build -tags antithesis -trimpath -buildvcs=false \
      -o /out/jetstream-workload ./antithesis/workload/cmd/workload

# ──────────────────────────────────────────────────────────────────────
FROM debian:stable-slim AS runtime

ENV NO_COLOR=1
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/jetstream /out/simulator /usr/local/bin/
# Symbol tables for coverage symbolization, one per binary shipped in
# this image. Filenames must stay exactly as the instrumentor emitted
# them (<prefix>-go-<hash>.sym.tsv).
COPY --from=build /instr-jetstream/symbols/*.sym.tsv /instr-simulator/symbols/*.sym.tsv /symbols/

RUN mkdir -p /data

EXPOSE 8080 6060 7777

# No ENTRYPOINT: docker-compose.yaml supplies the command per service
# (`jetstream serve` or `simulator serve`).

# ──────────────────────────────────────────────────────────────────────
# The jetstream service image: runtime plus the supervised entrypoint
# and the in-container anytime_ commands. The kill and quiet-durability
# commands run IN this container (test commands execute in their source
# container): that keeps their coordination — the quiet-until marker
# that suppresses kills and the kill ledger — on the same-container
# filesystem under /var/antithesis-harness, avoiding a shared volume
# that would couple fault domains. The supervisor restarts the killed
# process so the container survives. The simulator keeps the bare
# runtime stage and carries no template.
FROM runtime AS server

COPY antithesis/server/jetstream-supervise.sh /usr/local/bin/jetstream-supervise
COPY --from=build /out/jetstream-workload /opt/antithesis/test/v1/main/helper_workload
# The workload binary also runs in this container (anytime_ commands),
# so its symbol table ships here too.
COPY --from=build /instr-workload/symbols/*.sym.tsv /symbols/
RUN chmod +x /usr/local/bin/jetstream-supervise && \
    mkdir -p /var/antithesis-harness && \
    ln -s helper_workload /opt/antithesis/test/v1/main/anytime_kill_jetstream && \
    ln -s helper_workload /opt/antithesis/test/v1/main/anytime_quiet_durability_check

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
COPY --from=build /instr-workload/symbols/*.sym.tsv /symbols/
COPY antithesis/test/v1/ /opt/antithesis/test/v1/
COPY --from=build /out/jetstream-workload /opt/antithesis/test/v1/main/helper_workload

ENTRYPOINT ["/usr/local/bin/workload-entrypoint.sh"]
