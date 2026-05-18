# MusicSyncTui

**Listen to music together, in a terminal.** `ssh` into a beautiful TUI, join
a room by code, and hear the same track in sync with friends — shared queue,
live chat, presence, and host controls. Self-hosted, single Go binary, your
own music library. terminal.shop's SSH magic + SyncTube's synced rooms.

```
# terminal 1 — the pristine full-screen TUI (control + social)
ssh -p 23234 music.example.com

# terminal 2 — headless local audio for the room you joined
musicsync audio --room CODE music.example.com
```

## How it works (Phase 1)

SSH carries **visuals, not audio**, so MusicSyncTui splits the problem:

- **Control / social plane** — an SSH server (Wish) running a per-session
  Bubble Tea TUI: join/chat/queue/host-controls, pushed live.
- **Audio plane** — a server-side per-room pipeline
  (`mpv → ffmpeg → HTTP MP3 fan-out`) that every listener plays locally. One
  decoder per room means sync is **structurally correct** — no clock-sync
  needed in Phase 1.

MusicSyncTui ships with **no music**. It plays only from a library you supply
(your own Navidrome/Subsonic server) — like pointing Jellyfin or Plex at your
own media. **You are responsible for the content you stream and who you share
it with** — see *[Content & licensing](#content--licensing)*. Rooms are
in-memory; empty rooms are GC'd after a grace period.

## Quick start

```sh
# from the repo root — put your music under ./music first
docker compose -f deploy/docker-compose.yml up -d --build
# create the Navidrome admin at http://localhost:4533, then wire its creds
# into deploy/docker-compose.yml and re-run `up -d`
ssh -p 23234 localhost                       # terminal 1: the TUI
musicsync audio --room CODE localhost        # terminal 2: local audio
```

Listening is **decoupled into two terminals** so the full-screen TUI stays
pristine:

- **Terminal 1 — the TUI:** plain `ssh -p 23234 <host>`. Nothing else writes
  this terminal, so the Bubble Tea alt-screen never gets corrupted. The
  Now-Playing panel also shows the stream URL + an ASCII **QR code** — point
  any player at it (the universal, zero-install escape hatch).
- **Terminal 2 — local audio:** `musicsync audio --room CODE <host>`. A
  headless companion that auto-discovers the room's stream and plays it via
  `mpv` (preferred) or `ffplay`. It writes essentially nothing to the
  terminal (one startup line, one exit line); all diagnostics go to a log
  file. It does **not** launch ssh.

The server image **bundles mpv + ffmpeg** — you don't install them on the
host. The `musicsync audio` companion needs a local `mpv` or `ffmpeg`/`ffplay`
on the **listener's** machine.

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
sync core, server-side synced audio, the decoupled `musicsync audio`
companion, deploy artifacts,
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

## Content & licensing

MusicSyncTui is a **neutral self-hosting tool** — like Jellyfin or Plex, it
ships with no media and is designed for a host to listen along with **family
and close friends** from a library they own. It is **not** a public streaming
service and must not be operated as one.

Owning a copy of a track is a *personal-use* right; transmitting it to other
listeners can additionally implicate the rights holder's reproduction and
public-performance / communication-to-the-public rights — that is what makes
it different from simply playing a CD at a house party. **The operator is
solely responsible** for having the rights to the content they stream and for
keeping sessions private and appropriately scoped. When in doubt, use
license-clear content (public domain, Creative Commons, royalty-free). This is
not legal advice — see
**[docs/self-hosting.md](docs/self-hosting.md#content--licensing)** for the
full discussion.

## License

[GNU AGPL-3.0](LICENSE). Free, open-source software: anyone may self-host it,
and anyone who runs a **modified** version as a network service must make their
modified source available under the same license.
