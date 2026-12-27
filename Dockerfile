# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goandbypasscloudflare ./cmd/goandbypasscloudflare

FROM debian:bookworm-slim AS camoufox
ARG CAMOUFOX_VERSION=159.0-beta.43
ARG CAMOUFOX_URL=
ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates unzip \
    && rm -rf /var/lib/apt/lists/*
RUN set -eux; \
    arch="${TARGETARCH:-amd64}"; \
    case "$arch" in amd64) asset_arch="x86_64" ;; arm64) asset_arch="arm64" ;; *) echo "unsupported architecture: $arch" >&2; exit 1 ;; esac; \
    if [ -n "$CAMOUFOX_URL" ]; then \
        curl -fsSL --retry 3 -o /tmp/camoufox.zip "$CAMOUFOX_URL"; \
    else \
        base="https://github.com/daijro/camoucat/releases/download/v${CAMOUFOX_VERSION}"; \
        if ! curl -fsSL --retry 3 -o /tmp/camoufox.zip "${base}/camoufox-${CAMOUFOX_VERSION}-lin.${asset_arch}.zip"; then \
            curl -fsSL --retry 3 -o /tmp/camoufox.zip "${base}/camoucat-${CAMOUFOX_VERSION}-lin.${asset_arch}.zip"; \
        fi; \
    fi; \
    mkdir -p /opt/camoufox; \
    unzip -q /tmp/camoufox.zip -d /opt/camoufox; \
    rm -f /tmp/camoufox.zip; \
    if [ -z "$(find /opt/camoufox -maxdepth 1 -type f -print -quit)" ]; then \
        first="$(find /opt/camoufox -mindepth 1 -maxdepth 1 -type d | head -n 1)"; \
        if [ -n "$first" ]; then mv "$first"/* /opt/camoufox/; rmdir "$first"; fi; \
    fi; \
    chmod -R a+rX /opt/camoufox; \
    test -x /opt/camoufox/camoucat-bin -o -x /opt/camoufox/camoufox-bin -o -x /opt/camoufox/camoucat -o -x /opt/camoufox/camoufox

# Keep only the font groups Linux reads and drop unused Iosevka faces.
FROM camoufox AS camoufox-slim
RUN rm -rf /opt/camoufox/fonts/M /opt/camoufox/fonts/MW /opt/camoufox/fonts/W \
    && find /opt/camoufox/fonts -type f -iname '*iosevka*' -delete

FROM debian:bookworm-slim
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libsqlite3-0 tini \
        libatk1.0-0 libatk-bridge2.0-0 libatspi2.0-0 \
        libgtk-3-0 libx11-6 libx11-xcb1 libxcb1 libxcb-shm0 libxext6 \
        libxcursor1 libxcomposite1 libxdamage1 libxfixes3 libxi6 \
        libxrandr2 libxrender1 libasound2 libdbus-1-3 libdbus-glib-1-2 \
        libcairo2 libcairo-gobject2 libgdk-pixbuf-2.0-0 libfontconfig1 libglib2.0-0 \
        libnspr4 libnss3 libpango-1.0-0 libpangocairo-1.0-0 \
        libxss1 libxtst6 libgbm1 libdrm2 libxkbcommon0 \
        fonts-liberation \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* \
        /usr/share/doc /usr/share/man /usr/share/locale \
    && useradd --create-home --uid 1000 app \
    && install -d -o app -g app /app /data
COPY --from=camoufox-slim /opt/camoufox /opt/camoufox
COPY --from=builder /out/goandbypasscloudflare /usr/local/bin/goandbypasscloudflare
WORKDIR /app
ENV CF_HEADLESS=true \
    CF_BROWSERS=3 \
    CF_CACHE_ENABLED=true \
    CF_DASHBOARD_HISTORY_FILE=/data/dashboard-history.jsonl \
    PORT=8191
USER app
EXPOSE 8191
VOLUME ["/data"]

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/goandbypasscloudflare"]
