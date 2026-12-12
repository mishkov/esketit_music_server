# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY *.go openapi.yaml privacy-policy-template.md build_server.sh ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/tmp/go-build-cache \
    mkdir -p /out && TARGET_OS="$TARGETOS" TARGET_ARCH="$TARGETARCH" \
    OUTPUT_PATH=/out/esketit_music_server ./build_server.sh

FROM debian:bookworm-slim

ARG TARGETARCH
ARG DENO_VERSION=2.9.8
ARG YTDLP_VERSION=2026.12.06
LABEL org.opencontainers.image.source="https://github.com/mishkov/esketit_music_server"

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       ca-certificates curl ffmpeg python3 sqlite3 tzdata unzip \
    && rm -rf /var/lib/apt/lists/*

RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) deno_arch=x86_64 ;; \
      arm64) deno_arch=aarch64 ;; \
      *) echo "Unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    downloads="$(mktemp -d)"; \
    cd "$downloads"; \
    ytdlp_release="https://github.com/yt-dlp/yt-dlp/releases/download/$YTDLP_VERSION"; \
    curl -fsSLO "$ytdlp_release/yt-dlp"; \
    curl -fsSLO "$ytdlp_release/SHA2-256SUMS"; \
    grep -E '  yt-dlp$' SHA2-256SUMS > yt-dlp.sha256; \
    sha256sum -c yt-dlp.sha256; \
    deno_asset="deno-$deno_arch-unknown-linux-gnu"; \
    deno_release="https://github.com/denoland/deno/releases/download/v$DENO_VERSION"; \
    curl -fsSLO "$deno_release/$deno_asset.zip"; \
    curl -fsSLO "$deno_release/$deno_asset.sha256sum"; \
    unzip -q "$deno_asset.zip" deno; \
    sha256sum -c "$deno_asset.sha256sum"; \
    install -m 0755 deno yt-dlp /usr/local/bin/; \
    cd /; \
    rm -rf "$downloads"; \
    /usr/local/bin/deno --version; \
    /usr/local/bin/yt-dlp --version

RUN groupadd --gid 10001 esketit \
    && useradd --uid 10001 --gid esketit --home-dir /data --shell /usr/sbin/nologin esketit \
    && install -d -o esketit -g esketit -m 0750 /data /data/songs

COPY --from=build /out/esketit_music_server /usr/local/bin/esketit_music_server
COPY --chmod=0755 deploy/docker/database.sh /usr/local/bin/esketit-db

USER esketit
WORKDIR /data
ENV HOME=/data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/esketit_music_server"]
