# syntax=docker/dockerfile:1
#
# GosSIP image: a static Go binary on distroless, running as the nonroot user.
#
# Build from the repository root:
#   docker build -f deploy/Dockerfile --build-arg VERSION=$(make -s print-version) -t gossip:dev .
# or `make docker`. The default target is the last stage, `edge`.
#
# The test portal (ADR 0031, docs/test-portal.md) has its own target, never the default:
#   docker build -f deploy/Dockerfile --target testportal --build-arg VERSION=... -t gossip-testportal:dev .
# BuildKit builds only the stages a target needs, so the edge image neither contains nor
# compiles the portal.
#
# The container must run with host networking (see deploy/docker-compose.yml and
# docs/operations.md): SIP carries addresses inside its messages and the RTP range is
# thousands of UDP ports, so Docker's bridge NAT and port publishing are not used.

# The runtime image is pinned by digest (the manifest list of the :nonroot tag, resolved
# on 2026-12-08) so a rebuild of the same commit gets the same base. Refresh it with
#   crane digest gcr.io/distroless/static-debian12:nonroot
# The build image is pinned by tag only: it does not ship in the final image, and its
# digest could not be resolved when this was written (Docker Hub rate limit).
ARG GO_IMAGE=golang:1.27.5-bookworm
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

# ---- build ---------------------------------------------------------------
FROM ${GO_IMAGE} AS build

WORKDIR /src
# Use the toolchain in the image; never download another one during the build.
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# VERSION is stamped into the binary: GET /v1/health, every log line, gossip_build_info and the
# OTel resource (service.version) report it.
# `make docker` and CI pass it; a plain `docker build` gets "dev".
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/gossip ./cmd/gossip && \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/gossip-smoke ./cmd/gossip-smoke

# Empty spool directory owned by the distroless nonroot user (uid/gid 65532). A named
# volume mounted here starts with this ownership.
RUN install -d -m 0750 -o 65532 -g 65532 /out/spool

# ---- test portal (build) -------------------------------------------------
# Test-only consumer; built only for --target testportal.
FROM ${GO_IMAGE} AS build-testportal

WORKDIR /src
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/gossip-testportal ./cmd/gossip-testportal

# Empty data directory (GOSSIP_TESTPORTAL_DATA_DIR) owned by the nonroot user, so a named
# volume mounted here starts with this ownership. Likewise the socket directory
# (GOSSIP_TESTPORTAL_LISTEN_ADDR=unix:/run/gossip-testportal/portal.sock): 0755 so Caddy,
# root without CAP_DAC_OVERRIDE, can reach the socket in it.
RUN install -d -m 0700 -o 65532 -g 65532 /out/data && \
    install -d -m 0755 -o 65532 -g 65532 /out/run

# ---- test portal (runtime) -----------------------------------------------
# Not for production: refuses to start without GOSSIP_TESTPORTAL_ENABLED=true. Runs behind
# Caddy (deploy/Caddyfile.testportal), compose profile "testing".
FROM ${RUNTIME_IMAGE} AS testportal

ARG VERSION=dev
LABEL org.opencontainers.image.title="gossip-testportal" \
      org.opencontainers.image.description="GosSIP test portal (test-only consumer, not for production)" \
      org.opencontainers.image.source="https://github.com/sapieonic/gossip" \
      org.opencontainers.image.version="${VERSION}"

COPY --from=build-testportal /out/gossip-testportal /usr/local/bin/gossip-testportal
COPY --from=build-testportal --chown=65532:65532 /out/data /var/lib/gossip-testportal
COPY --from=build-testportal --chown=65532:65532 /out/run /run/gossip-testportal

# Informational only: in compose the portal listens on a unix socket behind Caddy; 8088 is
# the TCP default for development.
EXPOSE 8088/tcp

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/gossip-testportal"]

# ---- runtime (edge, default target) --------------------------------------
# Must stay the last stage: it is what `docker build` without --target produces.
FROM ${RUNTIME_IMAGE} AS edge

ARG VERSION=dev
LABEL org.opencontainers.image.title="gossip" \
      org.opencontainers.image.description="GosSIP SIP/RTP edge" \
      org.opencontainers.image.source="https://github.com/sapieonic/gossip" \
      org.opencontainers.image.version="${VERSION}"

COPY --from=build /out/gossip /usr/local/bin/gossip
# Post-deploy smoke check (docs/operations.md): docker exec gossip gossip-smoke ...
COPY --from=build /out/gossip-smoke /usr/local/bin/gossip-smoke
COPY --from=build --chown=65532:65532 /out/spool /var/spool/gossip

# Recordings wait here until they are uploaded (GOSSIP_SPOOL_DIR). Keep it on a volume so
# a restart or a new image does not lose recordings that are not uploaded yet.
VOLUME ["/var/spool/gossip"]

# Informational only: the container runs with host networking, so nothing is published.
# SIP (UDP and TCP), control API, ops (metrics). The RTP range (default 10000-19999/udp)
# is not listed because EXPOSE of ten thousand ports only slows Docker down.
EXPOSE 5060/udp 5060/tcp 8080/tcp 9090/tcp

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/gossip"]
