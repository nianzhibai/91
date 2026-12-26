# Fixed upstream ARM64 binaries include MPP/RGA and libx264. Download on the
# builder architecture; only the rockchip target depends on this stage.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS rockchip-media
ARG TARGETARCH
RUN test "$TARGETARCH" = arm64 \
    && apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /media
RUN curl -fL --retry 3 https://github.com/MarcA711/Rockchip-FFmpeg-Builds/releases/download/6.1-11/ffmpeg -o ffmpeg \
    && curl -fL --retry 3 https://github.com/MarcA711/Rockchip-FFmpeg-Builds/releases/download/6.1-11/ffprobe -o ffprobe \
    && printf '%s\n' \
      '2849e8800ed8e7cd2a9ee9c5cff6b9abc325d2400f3fe755d6bd6d0ad4c87a91  ffmpeg' \
      '402b142b0ac1c8e7eeb0f9cbafc18b85fbcb286e4ed0b0be1da50454920ff8b1  ffprobe' \
      | sha256sum -c - \
    && chmod 755 ffmpeg ffprobe

# Standalone yt-dlp (bundles yt-dlp-ejs + curl_cffi) and Deno JS runtime for
# external video link resolution (YouTube EJS, X, Pornhub, etc.).
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS ytdlp-tools
ARG TARGETARCH
ARG YTDLP_VERSION=latest
ARG DENO_VERSION=latest
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl unzip \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /tools
RUN set -eux; \
    case "$TARGETARCH" in \
      amd64) ytdlp_asset="yt-dlp_linux"; deno_asset="deno-x86_64-unknown-linux-gnu.zip" ;; \
      arm64) ytdlp_asset="yt-dlp_linux_aarch64"; deno_asset="deno-aarch64-unknown-linux-gnu.zip" ;; \
      *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    if [ "$YTDLP_VERSION" = "latest" ]; then \
      ytdlp_base="https://github.com/yt-dlp/yt-dlp/releases/latest/download"; \
    else \
      ytdlp_base="https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}"; \
    fi; \
    curl -fL --retry 3 "${ytdlp_base}/${ytdlp_asset}" -o "${ytdlp_asset}"; \
    curl -fL --retry 3 "${ytdlp_base}/SHA2-256SUMS" -o yt-dlp.sha256; \
    grep -E "  ${ytdlp_asset}\$" yt-dlp.sha256 | sha256sum -c -; \
    mv "${ytdlp_asset}" /tools/yt-dlp; \
    chmod 755 /tools/yt-dlp; \
    rm -f yt-dlp.sha256; \
    if [ "$DENO_VERSION" = "latest" ]; then \
      deno_base="https://github.com/denoland/deno/releases/latest/download"; \
    else \
      deno_base="https://github.com/denoland/deno/releases/download/${DENO_VERSION}"; \
    fi; \
    curl -fL --retry 3 "${deno_base}/${deno_asset}" -o "${deno_asset}"; \
    curl -fL --retry 3 "${deno_base}/${deno_asset}.sha256sum" -o "${deno_asset}.sha256sum"; \
    sha256sum -c "${deno_asset}.sha256sum"; \
    unzip -q -o "${deno_asset}" deno -d /tools; \
    chmod 755 /tools/deno; \
    rm -f "${deno_asset}" "${deno_asset}.sha256sum"

# ---- Build backend ----
FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS backend
ARG TARGETOS
ARG TARGETARCH

WORKDIR /app/backend

COPY backend/go.mod backend/go.sum ./
COPY backend/vendor/ vendor/

# Pre-compile vendored dependencies into the builder layer's GOCACHE so remote
# BuildKit caches preserve them across CI runs (cache mounts are local-only).
ENV GOCACHE=/root/.cache/go-build
RUN set -eux; \
    pkgs="$(CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go list -e -f '{{if not .Error}}{{.ImportPath}}{{end}}' \
      github.com/gotd/td/tg \
      github.com/gotd/td/telegram \
      github.com/gotd/td/telegram/auth \
      github.com/gotd/td/telegram/downloader \
      github.com/gotd/td/telegram/message/html \
      github.com/gotd/td/telegram/updates \
      modernc.org/sqlite \
      github.com/OpenListTeam/wopan-sdk-go \
      github.com/SheltonZhu/115driver/pkg/driver \
      github.com/aliyun/aliyun-oss-go-sdk/oss \
      github.com/andybalholm/brotli \
      github.com/go-chi/chi/v5 \
      github.com/go-chi/chi/v5/middleware \
      github.com/go-resty/resty/v2 \
      github.com/google/uuid \
      github.com/skip2/go-qrcode \
      golang.org/x/crypto/bcrypt \
      golang.org/x/image/webp \
      golang.org/x/mod/semver \
      golang.org/x/net/html \
      golang.org/x/net/proxy \
      golang.org/x/text/encoding/simplifiedchinese \
      gopkg.in/yaml.v3)"; \
    if [ -n "$pkgs" ]; then \
      CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath $pkgs; \
    fi

COPY backend/cmd/ cmd/
COPY backend/internal/ internal/
COPY backend/config_template.go backend/config.example.yaml ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server \
    && chmod 755 /out/server

# ---- Fetch and verify the pinned frontend releases (or offline artifacts) ----
FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS frontend

WORKDIR /app/backend

COPY backend/go.mod backend/go.sum ./
COPY backend/vendor/modules.txt vendor/modules.txt
COPY backend/vendor/golang.org/ vendor/golang.org/
COPY backend/internal/atomicfile/ internal/atomicfile/
COPY backend/internal/filelock/ internal/filelock/
COPY backend/internal/githubrepo/ internal/githubrepo/
COPY backend/internal/frontend/ internal/frontend/
COPY backend/internal/httpapi/ internal/httpapi/
COPY backend/cmd/frontend-package/ cmd/frontend-package/
RUN CGO_ENABLED=0 go build -o /out/frontend-package ./cmd/frontend-package

COPY frontend.lock.json /app/frontend.lock.json
COPY frontend-bundle/ /bundle/
RUN if ls /bundle/*.tar.gz >/dev/null 2>&1; then \
      /out/frontend-package --lock /app/frontend.lock.json --archives /bundle --output /out/frontend; \
    else \
      /out/frontend-package --lock /app/frontend.lock.json --output /out/frontend; \
    fi

# ---- Shared application runtime ----
FROM debian:bookworm-slim AS application

ENV DEBIAN_FRONTEND=noninteractive

RUN if [ "$(dpkg --print-architecture)" = "amd64" ]; then \
      printf '%s\n' 'deb [signed-by=/usr/share/keyrings/debian-archive-keyring.gpg] http://deb.debian.org/debian bookworm non-free' \
        > /etc/apt/sources.list.d/gpu-drivers.list; \
    fi \
    && apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    ffmpeg \
    mesa-va-drivers \
    python3 \
    python3-bs4 \
    python3-lxml \
    python3-requests \
    python3-socks \
    python3-yaml \
    tar \
    tzdata \
    && if [ "$(dpkg --print-architecture)" = "amd64" ]; then \
      apt-get install -y --no-install-recommends intel-media-va-driver-non-free i965-va-driver; \
    fi \
    && rm -rf /var/lib/apt/lists/*

RUN python3 -c "import requests, bs4, lxml, socks"

WORKDIR /opt/91

COPY --from=backend /out/server ./server
COPY --from=frontend /out/frontend ./dist
COPY --from=ytdlp-tools /tools/yt-dlp /tools/deno /usr/local/bin/
COPY backend/config.example.yaml ./config.example.yaml
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
COPY docker-compose.yml docker-compose.gpu-nvidia.yml docker-compose.gpu-vaapi.yml docker-compose.gpu-rockchip.yml /usr/local/share/91/deploy/
COPY scripts/migrate-compose.py /usr/local/share/91/migrate-compose.py

RUN chmod +x /usr/local/bin/docker-entrypoint.sh

ARG VERSION=dev

LABEL io.91.database-filename="91.db"

ENV VIDEO_FRONTEND_DIR=/opt/91/dist \
    VIDEO_GITHUB_REPO=nianzhibai/91 \
    VIDEO_IMAGE_VERSION=${VERSION} \
    VIDEO_LISTEN_PORT=9191

VOLUME ["/opt/91/data"]
EXPOSE 9191

ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["./server"]

# ---- Rockchip runtime (linux/arm64 only) ----
FROM application AS rockchip
LABEL io.91.media-variant="rockchip"
COPY --from=rockchip-media /media/ffmpeg /media/ffprobe /usr/local/bin/
# Verify the bundled tools without requiring media hardware during the build.
RUN python3 - <<'PY'
import subprocess
for flag, names in [('-hwaccels', ['rkmpp']), ('-encoders', ['h264_rkmpp', 'libx264']), ('-filters', ['scale_rkrga'])]:
    output = subprocess.check_output(['ffmpeg', '-hide_banner', flag], text=True)
    for name in names:
        assert name in output, f'Missing FFmpeg capability: {name}'
subprocess.run(['ffprobe', '-version'], check=True)
PY

# Keep ordinary builds on the standard runtime, including generic ARM64 hosts.
FROM application AS runtime
LABEL io.91.media-variant="standard"
