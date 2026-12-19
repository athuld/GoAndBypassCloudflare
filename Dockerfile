# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goandbypasscloudflare ./cmd/goandbypasscloudflare

FROM debian:bookworm-slim AS camoufox
ARG CAMOUFOX_VERSION=159.0-beta.48
ARG CAMOUFOX_URL=
ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates unzip \
    && rm -rf /var/lib/apt/lists/*
RUN set -eux; \
    arch="${TARGETARCH:-amd64}"; \
    case "$arch" in amd64) asset_arch="x86_64" ;; arm64) asset_arch="arm64" ;; *) echo "unsupported architecture: $arch" >&2; exit 1 ;; esac; \
    url="${CAMOUFOX_URL:-https://github.com/daijro/camoucat/releases/download/v${CAMOUFOX_VERSION}/camoucat-${CAMOUFOX_VERSION}-lin.${asset_arch}.zip}"; \
    curl -fsSL --retry 3 -o /tmp/camoufox.zip "$url"; \
    mkdir -p /opt/camoufox; \
    unzip -q /tmp/camoufox.zip -d /opt/camoufox; \
    rm -f /tmp/camoufox.zip; \
    if [ -z "$(find /opt/camoufox -maxdepth 1 -type f -print -quit)" ]; then \
        first="$(find /opt/camoufox -mindepth 1 -maxdepth 1 -type d | head -n 1)"; \
        if [ -n "$first" ]; then mv "$first"/* /opt/camoufox/; rmdir "$first"; fi; \
    fi; \
    chmod -R a+rX /opt/camoufox; \
    test -x /opt/camoufox/camoucat-bin -o -x /opt/camoufox/camoufox-bin -o -x /opt/camoufox/camoucat -o -x /opt/camoufox/camoufox

FROM debian:bookworm-slim
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libsqlite3-0 tini \
        libgtk-3-0 libx11-xcb1 libxcursor1 libxcomposite1 libxdamage1 libxfixes3 \
        libxrandr2 libasound2 libdbus-glib-1-2 libcairo-gobject2 libgdk-pixbuf-2.0-0 \
        libpangocairo-1.0-0 libxss1 libxtst6 libgbm1 libdrm2 libxkbcommon0 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 1000 app
COPY --from=camoufox /opt/camoufox /opt/camoufox
COPY --from=builder /out/goandbypasscloudflare /usr/local/bin/goandbypasscloudflare
WORKDIR /app
RUN chown -R app:app /app
ENV CF_HEADLESS=true \
    CF_BROWSERS=3 \
    PORT=8000
USER app
EXPOSE 8000

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/usr/local/bin/goandbypasscloudflare", "healthcheck"]

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/goandbypasscloudflare"]
