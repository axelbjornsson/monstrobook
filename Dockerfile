# syntax=docker/dockerfile:1
#
# Monstrobook: drop-in Go server implementing the Audiobookshelf v3.0.1
# protocol & SQLite schema, paired with the lightweight static v2.39.0 Vue
# web client (compatible with the v3.0.1 backend; see Dockerfile.v3 for the
# Next.js React UI). Same runtime contract as the stock image: PORT=80,
# /config, /metadata, SOURCE=docker. Existing installs can switch images and
# keep their volumes.

### STAGE 0: Lightweight static Audiobookshelf v2.39.0 Vue web UI (use Dockerfile.v3 for React UI) ###
ARG WEBUI_IMAGE=ghcr.io/advplyr/audiobookshelf:2.39.0
FROM ${WEBUI_IMAGE} AS upstream-webui

### STAGE 1: Cross-compile the Go server on the builder CPU (no QEMU) ###
# Keep the Go version in step with go.mod.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build-server

ARG TARGETARCH
# Release version and git commit shown in the startup log ("Monstrobook v... (build <sha>)").
ARG VERSION=0.1.0
ARG VCS_REF=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
  --mount=type=cache,target=/root/.cache/go-build \
  CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
  go build -trimpath -ldflags "-s -w -X monstrobook/internal/version.Monstrobook=${VERSION} -X main.buildCommit=${VCS_REF}" -o /out/monstrobook ./cmd/monstrobook

### STAGE 2: Minimal runtime image ###
FROM alpine:3.22

LABEL org.opencontainers.image.title="Monstrobook" \
  org.opencontainers.image.description="Drop-in Go server (Audiobookshelf v3.0.1 API & DB compatible) with the lightweight v2.39.0 Vue web UI" \
  org.opencontainers.image.source="https://github.com/ppoloskov/monstrobook" \
  org.opencontainers.image.licenses="GPL-3.0"

# Install only runtime dependencies
RUN apk add --no-cache --update \
  tzdata \
  ffmpeg \
  tini

WORKDIR /app

COPY --from=upstream-webui /app/client/dist /app/client/dist
COPY --from=build-server /out/monstrobook /app/monstrobook

EXPOSE 80

ENV PORT=80
ENV CONFIG_PATH="/config"
ENV METADATA_PATH="/metadata"
ENV SOURCE="docker"
ENV ABS_GO_CLIENT_PATH="/app/client/dist"

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/healthcheck" || exit 1

ENTRYPOINT ["tini", "--"]
CMD ["/app/monstrobook"]
