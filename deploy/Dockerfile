# MusicSyncTui — multi-stage build.
#
# Builder: full Go toolchain, produces a static musicsyncd (+ musicsync wrapper).
# Final:   a SMALL Debian-slim image that BUNDLES mpv + ffmpeg + ca-certificates.
#          Bundling mpv is what finally enables the real
#          mpv -> FIFO -> ffmpeg -> Go HTTP fan-out audio path that was
#          deferred through M3/M5 because mpv is absent on the dev/CI host.
#
# Build (from the repo root):
#   docker build -f deploy/Dockerfile -t musicsyncd:latest .
#
# Run standalone (compose is the recommended path — see docker-compose.yml):
#   docker run --rm -p 23234:23234 -p 8000:8000 \
#     -e MUSICSYNC_PUBLIC_HOST=music.example.com \
#     -v musicsync_hostkey:/data/ssh musicsyncd:latest

# ---------------------------------------------------------------------------
# Stage 1 — builder
# ---------------------------------------------------------------------------
FROM golang:1.26 AS builder

WORKDIR /src

# Cache module downloads: copy manifests first so `go mod download` only
# re-runs when go.mod/go.sum change.
COPY go.mod go.sum ./
RUN go mod download

# Now the sources.
COPY . .

# Static, stripped binaries. CGO disabled => no libc dependency in the final
# image (the binaries are self-contained; mpv/ffmpeg are separate executables
# invoked via PATH at runtime).
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags="-s -w" -o /out/musicsyncd ./cmd/musicsyncd && \
    go build -trimpath -ldflags="-s -w" -o /out/musicsync  ./cmd/musicsync

# ---------------------------------------------------------------------------
# Stage 2 — final runtime image (bundles mpv + ffmpeg + ca-certs)
# ---------------------------------------------------------------------------
FROM debian:bookworm-slim

# mpv: the per-room decoder (Phase-1 server-side pipeline).
# ffmpeg: s16le PCM -> MP3 CBR encoder feeding the Go HTTP fan-out.
# ca-certificates: TLS to a Navidrome reached over https.
# --no-install-recommends keeps the image lean (no GUI/codec extras pulled in).
RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        mpv \
        ffmpeg \
        ca-certificates && \
    rm -rf /var/lib/apt/lists/*

# Non-root runtime user. /data holds the persisted SSH host key (+ optional
# future data); /run/musicsync holds per-room FIFOs and mpv IPC sockets and is
# recreated each run (ephemeral by design).
RUN useradd --create-home --uid 10001 musicsync && \
    mkdir -p /data/ssh /run/musicsync && \
    chown -R musicsync:musicsync /data /run/musicsync

COPY --from=builder /out/musicsyncd /usr/local/bin/musicsyncd
COPY --from=builder /out/musicsync  /usr/local/bin/musicsync

USER musicsync
WORKDIR /data

# Default config (override via env / compose). The host key is persisted under
# the /data volume so client known_hosts stays stable across restarts.
ENV MUSICSYNC_SSH_ADDR=:23234 \
    MUSICSYNC_HTTP_ADDR=:8000 \
    MUSICSYNC_SSH_HOST_KEY=/data/ssh/musicsync_ed25519 \
    MUSICSYNC_PUBLIC_HOST=localhost \
    MUSICSYNC_LOG_LEVEL=info \
    MUSICSYNC_LOG_FORMAT=json

# 23234: SSH control/social TUI.  8000: HTTP MP3 audio fan-out.
EXPOSE 23234 8000

# Persist the host key (stable SSH identity) and expose the ephemeral runtime
# dir as a volume so per-room FIFOs/sockets never bloat the container layer.
VOLUME ["/data", "/run/musicsync"]

# Cheap healthcheck: the audio HTTP server returns 404 (a live HTTP listener)
# for an unknown room mount. A TCP/HTTP response on :8000 means the process is
# up and serving. (`mpv`-absent never applies here — mpv is bundled.)
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/bin/sh", "-c", "exec 3<>/dev/tcp/127.0.0.1/8000 && printf 'GET /healthz HTTP/1.0\\r\\n\\r\\n' >&3 && head -n1 <&3 | grep -q HTTP"]

ENTRYPOINT ["/usr/local/bin/musicsyncd"]
