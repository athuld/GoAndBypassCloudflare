# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goandbypasscloudflare ./cmd/goandbypasscloudflare

FROM debian:bookworm-slim AS brave
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates gnupg \
    && curl -fsSLo /usr/share/keyrings/brave-browser-archive-keyring.gpg \
        https://brave-browser-apt-release.s3.brave.com/brave-browser-archive-keyring.gpg \
    && echo "deb [signed-by=/usr/share/keyrings/brave-browser-archive-keyring.gpg] https://brave-browser-apt-release.s3.brave.com/ stable main" \
        > /etc/apt/sources.list.d/brave-browser-release.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends brave-browser fonts-liberation tini
RUN mkdir -p /out/lib && find /opt/brave.com/brave/locales -type f ! -name 'en-US.pak' -delete \
    && for bin in /opt/brave.com/brave/brave /opt/brave.com/brave/chrome_crashpad_handler /opt/brave.com/brave/*.so; do \
         ldd "$bin" 2>/dev/null | awk '/=> \//{print $3}'; done | sort -u > /tmp/libs \
    && (ls /usr/lib/*-linux-gnu/libsoftokn3.so /usr/lib/*-linux-gnu/libfreebl*.so /usr/lib/*-linux-gnu/libnssckbi.so \
          /usr/lib/*-linux-gnu/nss/*.so 2>/dev/null >> /tmp/libs || true) \
    && grep -v -e '/libc\.so' -e '/libm\.so' -e 'ld-linux' -e '/libpthread' -e '/libdl\.' -e '/librt\.' /tmp/libs \
       | xargs -n1 realpath | sort -u | xargs -I{} cp -L --parents {} /out/lib/ \
    && cp -a --parents /etc/fonts /usr/share/fonts/truetype/liberation /usr/share/fontconfig /usr/bin/tini /out/lib/

FROM debian:bookworm-slim
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libsqlite3-0 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 1000 app
COPY --from=brave /out/lib/ /
COPY --from=brave /opt/brave.com/brave /opt/brave.com/brave
RUN ldconfig \
    && ! ldd /opt/brave.com/brave/brave | grep "not found" \
    && /opt/brave.com/brave/brave --version
WORKDIR /app
COPY --from=builder /out/goandbypasscloudflare /usr/local/bin/goandbypasscloudflare
RUN chown -R app:app /app
ENV CF_BROWSER_PATH=/opt/brave.com/brave/brave \
    CF_HEADLESS=true \
    CF_BROWSER_NO_SANDBOX=true \
    CF_BROWSERS=3 \
    PORT=8000
USER app
EXPOSE 8000

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/usr/local/bin/goandbypasscloudflare", "healthcheck"]

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/goandbypasscloudflare"]
