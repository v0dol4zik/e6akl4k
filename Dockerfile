FROM golang:1.26.5-bookworm AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY src/ ./src/
COPY build-bot.sh ./
ARG BUILD_COMMIT
ARG BUILD_DATE
RUN bash build-bot.sh /out/musicbot

# Optional: native amd64 image builds can include a private fast encoder.
# Neither Clang nor a system-wide library override belongs in the runtime.
FROM debian:bookworm-slim AS encoder
ARG BUILD_FAST_LAME=0
COPY tools/build-lame.sh /build-lame.sh
RUN mkdir /opt/musicbot-lame && case "$BUILD_FAST_LAME" in 0|1) ;; *) exit 1 ;; esac \
    && if [ "$BUILD_FAST_LAME" = 1 ] && [ "$(dpkg --print-architecture)" = amd64 ]; then \
        apt-get update && apt-get install -y --no-install-recommends ca-certificates curl clang-14 gcc libc6-dev make \
        && curl -fsSL --retry 4 --max-time 120 https://deb.debian.org/debian/pool/main/l/lame/lame_3.100.orig.tar.gz -o /tmp/lame_3.100.orig.tar.gz \
        && CC=clang-14 bash /build-lame.sh /tmp/lame_3.100.orig.tar.gz /opt/musicbot-lame; \
    fi

FROM debian:bookworm-slim
LABEL io.github.e6akl4k.delivery-receipts="1"

ARG TARGETARCH
ARG YTDLP_VERSION=2026.11.23
ARG DENO_VERSION=2.9.5
# The yt-dlp plugin for the bgutil PO token server; its version must match the bgutil-pot image
# in docker-compose.yml. It sits outside yt-dlp's default plugin folders and loads only with
# YTDLP_POT_PROVIDER_URL set.
ARG BGUTIL_PLUGIN_VERSION=2.0.0
ARG BGUTIL_PLUGIN_SHA256=bce874dfa25896c2798e0f4f8147b7b22e785479eb1e459ab232bf2506c95016
COPY requirements-shazam.txt /tmp/requirements-shazam.txt
# apt keeps one mirror address per run, and a stalled CDN node can hang it past its own timeouts,
# so apt-get update gets a hard limit and a fresh run on retry. Installation has a separate
# limit to allow dpkg to finish configuring packages on a busy server; all downloads keep
# connect, stall and retry limits.
# Unpack the verified yt-dlp zipapp (including EJS) and compile its modules
# once. Zip imports otherwise recompile Python on every search and download.
RUN fetch() { \
        curl -fsSL --connect-timeout 20 --speed-limit 1024 --speed-time 30 \
            --retry 5 --retry-delay 2 --retry-all-errors "$@"; \
    } \
    && apt_get() { \
        apt_limit=180; \
        [ "$1" != install ] || apt_limit=900; \
        for attempt in 1 2 3 4 5; do \
            DEBIAN_FRONTEND=noninteractive timeout -k 10 "$apt_limit" apt-get -o Acquire::Retries=5 \
                -o Acquire::http::Timeout=30 \
                -o Acquire::https::Timeout=30 "$@" && return 0; \
            if [ "$1" = install ]; then \
                DEBIAN_FRONTEND=noninteractive timeout -k 10 "$apt_limit" dpkg --configure -a || return 1; \
            fi; \
            echo "apt-get $1: attempt $attempt failed" >&2; \
            sleep 5; \
        done; \
        return 1; \
    } \
    && apt_get update \
    && apt_get install -y --no-install-recommends ca-certificates curl \
    && apt-get --print-uris --yes --no-install-recommends install ffmpeg passwd python3 python3-mutagen python3-venv unzip \
       | sed -n "s/^'\\([^']*\\)' \\([^ ]*\\).*/\\1 \\2/p" \
       | xargs -r -n 2 -P 8 sh -c 'curl -fsSL --connect-timeout 20 --speed-limit 1024 --speed-time 30 --retry 5 --retry-delay 2 --retry-all-errors "$1" -o "/var/cache/apt/archives/$2"' sh \
    && apt_get install -y --no-install-recommends ffmpeg passwd python3 python3-mutagen python3-venv unzip \
    && python3 -m venv /opt/shazam \
    && /opt/shazam/bin/python -m pip install --no-cache-dir --timeout 30 --retries 5 -r /tmp/requirements-shazam.txt \
    && /opt/shazam/bin/python -c "from shazamio import Shazam, HTTPClient" \
    && ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && case "$ARCH" in \
         amd64) DENO_ASSET=deno-x86_64-unknown-linux-gnu.zip ;; \
         arm64) DENO_ASSET=deno-aarch64-unknown-linux-gnu.zip ;; \
         *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;; \
       esac \
    && fetch "https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp" -o /tmp/yt-dlp \
    && fetch "https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/SHA2-256SUMS" -o /tmp/yt-dlp.sha256 \
    && (cd /tmp && grep ' yt-dlp$' yt-dlp.sha256 | sha256sum -c -) \
    && python3 -m zipfile -e /tmp/yt-dlp /opt/yt-dlp \
    && python3 -m compileall -q /opt/yt-dlp \
    && printf '%s\n' '#!/bin/sh' 'exec /usr/bin/python3 -I /opt/yt-dlp "$@"' > /usr/local/bin/yt-dlp \
    && fetch "https://github.com/denoland/deno/releases/download/v${DENO_VERSION}/${DENO_ASSET}" -o "/tmp/${DENO_ASSET}" \
    && fetch "https://github.com/denoland/deno/releases/download/v${DENO_VERSION}/${DENO_ASSET}.sha256sum" -o "/tmp/${DENO_ASSET}.sha256sum" \
    && (cd /tmp && sha256sum -c "${DENO_ASSET}.sha256sum") \
    && mv "/tmp/${DENO_ASSET}" /tmp/deno.zip \
    && unzip -q /tmp/deno.zip -d /usr/local/bin \
    && chmod 0755 /usr/local/bin/yt-dlp /usr/local/bin/deno \
    && fetch "https://github.com/Brainicism/bgutil-ytdlp-pot-provider/releases/download/${BGUTIL_PLUGIN_VERSION}/bgutil-ytdlp-pot-provider.zip" -o /tmp/bgutil-ytdlp-pot-provider.zip \
    && echo "${BGUTIL_PLUGIN_SHA256}  /tmp/bgutil-ytdlp-pot-provider.zip" | sha256sum -c - \
    && unzip -tq /tmp/bgutil-ytdlp-pot-provider.zip \
    && install -D -m 0644 /tmp/bgutil-ytdlp-pot-provider.zip /opt/yt-dlp-plugins/bgutil-ytdlp-pot-provider.zip \
    && test "$(yt-dlp --version)" = "$YTDLP_VERSION" \
    && python3 -c "import mutagen" \
    && deno --version \
    && rm -f /tmp/deno.zip /tmp/yt-dlp /tmp/yt-dlp.sha256 "/tmp/${DENO_ASSET}.sha256sum" /tmp/bgutil-ytdlp-pot-provider.zip /tmp/requirements-shazam.txt \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*.deb \
    && useradd --uid 10001 --create-home --shell /usr/sbin/nologin musicbot \
    && mkdir -p /app/downloads /app/cache \
    && chown -R musicbot:musicbot /app

WORKDIR /app
ENV HOME=/home/musicbot \
    XDG_CACHE_HOME=/app/cache \
    XDG_DATA_HOME=/app/cache \
    HTTP_ADDR=0.0.0.0:8080 \
    TELEGRAM_FILE_DIR=/var/lib/telegram-bot-api \
    SHAZAM_PYTHON=/opt/shazam/bin/python \
    LOG_FORMAT=json
COPY --from=encoder /opt/musicbot-lame/ /opt/musicbot-lame/
COPY --from=build /out/musicbot /usr/local/bin/musicbot
USER 10001:10001

# Allow 15s local setup + 30s cloud logout + 90s local getMe + 30s webhook
# deletion + 75s first poll. A successful check ends the start period early.
HEALTHCHECK --interval=30s --timeout=3s --start-period=240s --retries=3 \
    CMD ["curl", "--fail", "--silent", "http://127.0.0.1:8080/readyz"]

CMD ["musicbot"]
