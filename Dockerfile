# syntax=docker/dockerfile:1

# Build stage: pinned Go toolchain, pure-Go SQLite (CGO disabled),
# trimmed reproducible binary with the same version embedding as
# the bare release artifacts. Base images are pinned by digest
# (updates arrive via Dependabot docker PRs); the tags record the
# human-readable release the digest resolves to.
FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
ARG COMMIT=unknown
ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$VERSION -X main.commit=$COMMIT" \
    -o /out/portemon-server ./cmd/portemon-server

# Runtime stage: static binary on a minimal non-root base. The
# image contains no shell, package manager, or provider tooling;
# all host/network/proxy ownership stays with the infrastructure
# that runs this image (see docs/deployment.md).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
LABEL org.opencontainers.image.title="portemon-server" \
    org.opencontainers.image.description="Portemon coordination service" \
    org.opencontainers.image.source="https://github.com/portemon-nitro/portemon-server" \
    org.opencontainers.image.licenses="AGPL-3.0-or-later"
COPY --from=build /out/portemon-server /portemon-server
COPY LICENSE /usr/share/doc/portemon-server/LICENSE
# Single numeric application identity for the image, the
# persistent data mount, and every one-off lifecycle command:
# distroless `nonroot` is uid/gid 65532 (not 65534). Provisioning
# must use these numbers explicitly (see docs/deployment.md).
USER 65532:65532
ENV PORTEMON_DATA_DIR=/data \
    PORTEMON_LISTEN=0.0.0.0:8080
EXPOSE 8080
# The operator supplies PORTEMON_MODE (production) and mounts the
# persistent data directory at /data. The default command serves;
# init/migrate/db-check/snapshot/restore/version are explicit
# one-off invocations of the same image (never auto-run).
ENTRYPOINT ["/portemon-server"]
CMD ["serve"]
