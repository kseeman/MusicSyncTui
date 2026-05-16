# MusicSyncTui

**Listen to music together, in a terminal.** `ssh` into a beautiful TUI, join
a room by code, and hear the same track in sync with friends — shared queue,
live chat, presence, and host controls. Self-hosted, single Go binary, your
own music library. terminal.shop's SSH magic + SyncTube's synced rooms.

```
ssh -p 23234 music.example.com     # drop into the TUI, join a room, listen in sync
```

## How it works (Phase 1)

SSH carries **visuals, not audio**, so MusicSyncTui splits the problem:

- **Control / social plane** — an SSH server (Wish) running a per-session
  Bubble Tea TUI: join/chat/queue/host-controls, pushed live.
- **Audio plane** — a server-side per-room pipeline
  (`mpv → ffmpeg → HTTP MP3 fan-out`) that every listener plays locally. One
  decoder per room means sync is **structurally correct** — no clock-sync
  needed in Phase 1.

Music comes only from your **own Navidrome/Subsonic library** (zero legal
risk). Rooms are in-memory; empty rooms are GC'd after a grace period.

## Quick start

```sh
# from the repo root — put your music under ./music first
docker compose -f deploy/docker-compose.yml up -d --build
# create the Navidrome admin at http://localhost:4533, then wire its creds
# into deploy/docker-compose.yml and re-run `up -d`
ssh -p 23234 localhost
```

Listeners can use plain `ssh` (the TUI shows the stream URL + an ASCII **QR
code** — point any player at it), or the `musicsync` wrapper for automatic
local playback (needs `mpv` on the listener). The server image **bundles
mpv + ffmpeg** — you don't install them on the host.

Full instructions, the env/port/caps reference and troubleshooting:
**[docs/self-hosting.md](docs/self-hosting.md)**.

## Documentation

- **[docs/architecture.md](docs/architecture.md)** — the transport-agnostic
  core, the component map, the Phase-1 audio pipeline, hardening, and the
  graceful-shutdown sequence.
- **[docs/self-hosting.md](docs/self-hosting.md)** — prerequisites, Docker
  Compose, Navidrome setup, connecting, the mpv requirement, the full
  env/caps reference, troubleshooting (incl. mpv-absent behavior).
- **[docs/phase2.md](docs/phase2.md)** — the forward plan: WebSocket
  transport, local-client primary audio path, NTP drift correction, and other
  deferred items.

## Project status

Phase 1 (M0–M6) is **built**: SSH TUI, Subsonic source, transport-agnostic
sync core, server-side synced audio, the client wrapper, deploy artifacts,
structured logging, resource caps + rate limits and graceful shutdown.
`docker compose up` → a working instance.

> Note: the real `mpv → ffmpeg → HTTP` audio path runs only inside the bundled
> Docker image (mpv is not installed on the dev/CI host). With mpv absent the
> server still boots and the full social loop works; audio just doesn't start
> (and logs a clear WARN). All other layers are covered by unit/integration
> tests with an in-test PCM-tone substitute and a fake mpv IPC server.

Phase 2 (WebSocket transport, local-client primary path, NTP drift) is
planned, not built — see [docs/phase2.md](docs/phase2.md).

## Building & testing

```sh
go build ./...
go test ./... -race
```

Zero third-party dependencies in `internal/core` (stdlib-only, enforced by
tests). Structured logging uses the standard library's `log/slog` — no new
dependencies were added for M6.

## License

See the `LICENSE` file in the repository root (to be added).
