# syntax=docker/dockerfile:1.7
# ---------- 1. build the web UI ----------
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json* ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

# ---------- 2. build the Go binary ----------
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/pocket-core ./third_party/pocket-core
RUN cd third_party/pocket-core && sha256sum -c SHA256SUMS
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/pocket-watch ./cmd/pocket-watch

# ---------- 3. runtime ----------
# Debian Bookworm + jellyfin-ffmpeg7 (amd64/arm64) for full codec, HDR/Dolby Vision tone-mapping,
# and Intel VAAPI / QSV hardware transcoding parity with Jellyfin (stock ffmpeg fallback on armv7).
FROM debian:bookworm-slim
ARG TARGETARCH
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates tzdata curl gnupg; \
    if [ "$TARGETARCH" = "amd64" ] || [ "$TARGETARCH" = "arm64" ]; then \
      mkdir -p /etc/apt/keyrings; \
      curl -fsSL https://repo.jellyfin.org/jellyfin_team.gpg.key | gpg --dearmor -o /etc/apt/keyrings/jellyfin.gpg; \
      printf 'Types: deb\nURIs: https://repo.jellyfin.org/debian\nSuites: bookworm\nComponents: main\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/jellyfin.gpg\n' "$TARGETARCH" > /etc/apt/sources.list.d/jellyfin.sources; \
      if [ "$TARGETARCH" = "amd64" ]; then \
        sed -i 's/Components: main/Components: main contrib non-free non-free-firmware/' /etc/apt/sources.list.d/debian.sources; \
      fi; \
      apt-get update; \
      apt-get install -y --no-install-recommends jellyfin-ffmpeg7 mesa-va-drivers; \
      if [ "$TARGETARCH" = "amd64" ]; then \
        apt-get install -y --no-install-recommends intel-media-va-driver-non-free intel-opencl-icd; \
      fi; \
      ln -sf /usr/lib/jellyfin-ffmpeg/ffmpeg /usr/local/bin/ffmpeg; \
      ln -sf /usr/lib/jellyfin-ffmpeg/ffprobe /usr/local/bin/ffprobe; \
    else \
      apt-get install -y --no-install-recommends ffmpeg; \
    fi; \
    apt-get purge -y --auto-remove gnupg; \
    rm -rf /var/lib/apt/lists/*; \
    groupadd -g 1000 app && useradd -u 1000 -g app -d /data -m -s /usr/sbin/nologin app
COPY --from=build /out/pocket-watch /usr/local/bin/pocket-watch
ENV DATA_DIR=/data PORT=8080 HOST=0.0.0.0
VOLUME ["/data"]
EXPOSE 8080
USER app
WORKDIR /data
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD curl -fsS http://localhost:8080/healthz || exit 1
LABEL org.opencontainers.image.title="Pocket Watch" \
      org.opencontainers.image.description="Films and shows for the household — with a built-in Go + SQLite + FFmpeg media engine (or switchable Jellyfin backend), hardware transcoding, a fast player, watch history with stats, watchlist, requests, upcoming episodes and clean-up rules." \
      org.opencontainers.image.source="https://github.com/abjelosevic88/pocket-homelab-watch" \
      org.opencontainers.image.licenses="MIT"
ENTRYPOINT ["pocket-watch"]
