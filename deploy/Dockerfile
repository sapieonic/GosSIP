# syntax=docker/dockerfile:1
#
# GosSIP image: a static Go binary on distroless, running as the nonroot user.
#
# Build from the repository root:
#   docker build -f deploy/Dockerfile --build-arg VERSION=$(git describe --tags --always) -t gossip:dev .
# or `make docker`.
#
# The container must run with host networking (see deploy/docker-compose.yml and
# docs/operations.md): SIP carries addresses inside its messages and the RTP range is
# thousands of UDP ports, so Docker's bridge NAT and port publishing are not used.

ARG GO_IMAGE=golang:1.27.4-bookworm
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot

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

# VERSION is stamped into the binary (reported by GET /v1/health once cmd/gossip reads it).
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/gossip ./cmd/gossip

# Empty spool directory owned by the distroless nonroot user (uid/gid 65532). A named
# volume mounted here starts with this ownership.
RUN install -d -m 0750 -o 65532 -g 65532 /out/spool

# ---- runtime -------------------------------------------------------------
FROM ${RUNTIME_IMAGE}

ARG VERSION=dev
LABEL org.opencontainers.image.title="gossip" \
      org.opencontainers.image.description="GosSIP SIP/RTP edge" \
      org.opencontainers.image.source="https://github.com/sapieonic/gossip" \
      org.opencontainers.image.version="${VERSION}"

COPY --from=build /out/gossip /usr/local/bin/gossip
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
