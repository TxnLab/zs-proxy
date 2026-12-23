# syntax=docker/dockerfile:1

# Container image for the zs-proxy payer, published multi-arch on every
# release as ghcr.io/txnlab/zs-proxy (.github/workflows/release-docker.yml).
# To build one from a checkout instead:
#
#   docker build -t zs-proxy:local .
#   docker buildx build --platform linux/amd64,linux/arm64 -t zs-proxy:local .
#
# This is the route for running the payer beside an agent that is itself in
# Docker, or on a host you don't want to install onto.
#
# Both bases are pinned by digest, so a tag moved upstream can't change what a
# rebuild of the same commit contains. Dependabot proposes the bumps.

# ---------------------------------------------------------------------------
# build
# ---------------------------------------------------------------------------
# Runs on the builder's native arch and cross-compiles, since linux is pure Go:
# the only keystore backend a container can open is the encrypted file, so
# CGO stays off and GOARCH is the target's.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

# The base's digest freezes its Go patch, so the release workflow passes the
# newest patch of the minor (scripts/release-toolchain.sh, as `make release`
# does) and the go command fetches it, checked against the Go checksum
# database. It has to be an ENV: the base sets GOTOOLCHAIN=local, and an image
# ENV outranks a build ARG of the same name.
ARG GO_TOOLCHAIN=local
ENV GOTOOLCHAIN=${GO_TOOLCHAIN}

# Stamped the way .goreleaser.yaml stamps the release binaries, except for the
# keystore backend: a container has no Secret Service to hold the key, so a
# wallet created here belongs on the encrypted file. The rewrite is build-time
# only — ZEROSIGNAL_KEYRING_BACKEND still overrides it at runtime, and an
# existing wallet keeps opening on the backend its wallet.json records.
ARG VERSION=dev
ARG COMMIT=none

WORKDIR /src

# Modules before the source, so editing a .go file doesn't redownload the graph.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w \
        -X github.com/TxnLab/zs-proxy/internal/build.Version=${VERSION} \
        -X github.com/TxnLab/zs-proxy/internal/build.Commit=${COMMIT} \
        -X github.com/TxnLab/zs-proxy/internal/build.KeyringBackend=file" \
      -o /out/zs-proxy .

# ---------------------------------------------------------------------------
# runtime
# ---------------------------------------------------------------------------
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

# CA roots for the outbound HTTPS the proxy makes (algod/RPC, operators,
# GitHub for the update check). BusyBox already provides the `wget` the
# healthcheck below uses.
RUN apk add --no-cache ca-certificates \
 && adduser -D -u 10001 -h /home/zs zs

COPY --from=build /out/zs-proxy /usr/local/bin/zs-proxy

# One home holds everything the proxy persists: the wallet (encrypted file),
# the spend tally and its locks, the ticket journal, the discovery catalog, the
# TEE collateral cache, logs/, and a config.yaml if you put one there. That set
# is the whole of what a restart needs, so it is the only volume — without one,
# the wallet is re-imported after every `docker run`.
RUN mkdir -p /data && chown zs:zs /data
ENV ZEROSIGNAL_HOME=/data
VOLUME ["/data"]

# A container is reached only through a published port, so the listener has to
# leave loopback. PUBLISH IT TO THE HOST'S LOOPBACK — `-p 127.0.0.1:9376:9376`.
# The HTTP surface has no authentication (any key is accepted) and this process
# signs escrow with its wallet's USDC, so anything able to reach the port can
# spend the payer's balance.
ENV PROXY_SERVER_LISTEN=0.0.0.0:9376

# The image tag names the version, and the upgrade hint (tailored to Homebrew /
# Scoop / the shell installer) has no image equivalent to point at.
ENV PROXY_ZS_CHECK_UPDATES=false

USER zs
WORKDIR /data

# The listener is the container's whole job, and /healthz is served by the SDK
# handler for as long as it is up. Overriding PROXY_SERVER_LISTEN to another
# port means overriding this check too.
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:9376/healthz" || exit 1

EXPOSE 9376

# ENTRYPOINT is the binary, not the start command, so wallet / status / tickets
# run in the same image and against the same volume:
#   docker run --rm -it -v zs-data:/data ghcr.io/txnlab/zs-proxy wallet show
ENTRYPOINT ["zs-proxy"]
# --foreground: the detached daemon form would fork and leave the container
# with nothing in the foreground. As PID 1 the process takes SIGTERM directly,
# so `docker stop` is the graceful drain (no tini needed — it forks nothing).
CMD ["proxy", "start", "--foreground"]

LABEL org.opencontainers.image.source="https://github.com/txnlab/zs-proxy" \
      org.opencontainers.image.description="Drop-in, private, OpenAI-compatible inference proxy for ZeroSignal.ai" \
      org.opencontainers.image.licenses="Apache-2.0"
