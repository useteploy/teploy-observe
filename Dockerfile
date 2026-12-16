# Single-stage build. The Go module vendors neutron-go, so no external
# fetch is needed. The dashboard SPA is committed under
# cmd/observe/ui/dist/ and embedded by `//go:embed all:ui/dist`.
# 1.25, not 1.24: go.opentelemetry.io/proto/otlp (the OTLP protobuf types
# behind /v1/traces, /v1/metrics and /v1/logs) declares go 1.25.0, as do the
# golang.org/x/* versions it pulls in. On 1.24 the vendored build fails.
#
# Security audit 2026-12 (B-1): the builder is pinned to the exact Go patch
# release go.mod names (toolchain go1.26.12) AND to the image's multi-arch
# index digest. A floating tag makes builds non-reproducible and lets the
# toolchain move without a commit saying so. To bump: change the tag, take
# the new digest from the registry (`docker buildx imagetools inspect
# golang:<tag>` or the registry API), and change both together.
FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder

RUN apk add --no-cache git ca-certificates
WORKDIR /src

COPY . .

# Vendor mode is automatic when vendor/ is present and go.mod's go
# directive is >= 1.14.  -trimpath strips local paths from the binary.
#
# Build metadata (security audit 2026-12, O-1): /healthz reported "dev" /
# "unknown" on every from-source build, so an operator could not tell which
# commit was running. Pass them as build args:
#   docker build --build-arg VERSION=v0.2.6 --build-arg COMMIT=$(git rev-parse HEAD) .
# The commit is in the build context, not in the image labels, which is where
# a deploy tool otherwise records it.
ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=0 GOOS=linux go build \
        -mod=vendor \
        -trimpath \
        -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
        -o /observe \
        ./cmd/observe

# Security audit 2026-12 (B-1): alpine:3.21 left scheduled support on
# 2026-11-01. 3.25 is a supported branch (main and community until
# 2028-11-01), which matters here because tini comes from community - on
# 3.24 community stopped receiving fixes when 3.25 was released. The tag
# names the exact point release (3.25.1) and the digest is that tag's
# multi-arch index, so amd64 and arm64 resolve to the same base and the pair
# says what it is. (The first pin, 69447917..., was the 3.25.0 index, which
# the floating 3.25 tag pointed at then.) Docker Hub republishes the index
# for a point release from time to time with the same platform images; to
# bump, take the digest of the new point-release tag from the registry and
# change Dockerfile.goreleaser in the same commit (dockerfile_pin_test.go). `apk upgrade` then pulls the branch's security fixes for the
# base packages (musl, busybox, zlib) that the pinned digest predates, and
# the runtime packages re-resolve from 3.25's repos on every build.
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Teploy Dash finds candidate instances by this label, then confirms them with
# GET /.well-known/teploy.json before doing anything.
LABEL dev.teploy.product=observe
# tini is PID 1 (see ENTRYPOINT): it reaps orphaned processes, which observe
# itself never does.
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata tini
COPY --from=builder /observe /usr/local/bin/observe

# Audit F50: run as a dedicated unprivileged identity instead of the image's
# default root. Only the data directory (WAL queue, backup temp files) must
# be writable; existing volumes chowned by an earlier root-mode deployment
# need host provisioning, as do fresh Teploy bind mounts. The host path is
# /deployments/observe/volumes/observe-state, not the container mount path.
# See the ownership contract in teploy.yml; the application deliberately does
# not chown host paths itself.
RUN addgroup -S -g 10001 observe \
 && adduser -S -D -H -u 10001 -G observe observe \
 && mkdir -p /var/lib/observe \
 && chown observe:observe /var/lib/observe

EXPOSE 3000
ENV OBSERVE_ADDR=:3000
ENV OBSERVE_NUCLEUS_URL=postgres://nucleus:5432/observe
ENV OBSERVE_DATA_DIR=/var/lib/observe

VOLUME ["/var/lib/observe"]

USER 10001:10001

# /healthz is not a static 200: it runs `SELECT 1` against Nucleus, which is
# the point (a process that cannot reach its database is not healthy). But that
# means a probe arriving when the pool has no live connection pays the full
# connect, and a cold connect to Nucleus was measured at ~7.8s against 0.00s
# for every pooled hit after it. At a 3s timeout the container flapped to
# `unhealthy` on the first probe after start and again whenever the pool had
# gone idle, while the app was serving normally throughout.
#
# The timeout is sized for the cold-connect case rather than the warm one; it
# stays under the interval, and retries=3 still requires three consecutive
# failures before the container is called unhealthy.
#
# wget carries its own -T 10, under Docker's 12s. When Docker's timeout fires
# it kills the probe's shell, not wget; the orphaned wget is re-parented to
# PID 1, and with observe as PID 1 nothing ever reaps it. A live container
# accumulated 1,108 zombie wget processes that way (one per probe that
# outlived the timeout) on its way to PID exhaustion. -T makes wget exit on
# its own first; tini as PID 1 reaps anything that still slips through.
HEALTHCHECK --interval=15s --timeout=12s --start-period=30s --retries=3 \
    CMD wget -q -T 10 --spider http://localhost:3000/healthz || exit 1

ENTRYPOINT ["/sbin/tini", "--", "observe"]
