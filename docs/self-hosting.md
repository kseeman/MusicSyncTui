# Self-hosting MusicSyncTui

A single Go binary (`musicsyncd`) + Navidrome (your owned music library). Runs
comfortably on a homelab box. `docker compose up` → working instance.

## Prerequisites

- **Docker** + the Docker Compose plugin (`docker compose version`).
- A folder of **music you supply** (MP3/FLAC/…) for your own Navidrome/Subsonic
  library — MusicSyncTui ships with no media. You are responsible for the
  rights to what you stream; see **[Content & licensing](#content--licensing)**.
- Open inbound ports on the host: **23234** (SSH TUI) and **8000** (audio
  HTTP). Optionally **4533** for the Navidrome web UI.
- Listeners hear audio in one of **two tiers** (see *Connecting* below):
  **radio** (the URL/QR the TUI shows — any browser/player, zero install,
  runs ~a few seconds behind the host's pause/skip) or **synced** (the
  `musicsync audio` companion — installed once, tight and responsive to host
  controls; needs `mpv` (preferred) or `ffmpeg`/`ffplay` on the listener's
  machine). The TUI's Listen panel shows **both** inline — the radio URL/QR
  and the ready-to-copy `musicsync audio` command — each clearly labelled. The
  server bundles its own mpv inside the image — you do **not** install mpv on
  the host.

## Content & licensing

MusicSyncTui is a **neutral self-hosting tool**, in the same spirit as Jellyfin
or Plex: it ships with no media and is designed for a host to listen along with
**family and close friends** from a library they own. It is **not** a public
streaming service and must not be operated as one.

This is not legal advice, but the shape of the issue is well established:

- **Owning a copy is a personal-use right.** It does not by itself grant the
  right to transmit that music to other people.
- **Streaming to a room can implicate more than one exclusive right.** The
  pipeline re-encodes audio (a reproduction) and transmits a performance to
  listeners. Transmitting to people beyond a normal circle of family and close
  social acquaintances can be a *public* performance / "communication to the
  public" even though each listener is in a private place — this is the key
  way it differs from simply playing a CD at a house party (no transmission).
- **Risk scales with how it's run.** A small, private, access-controlled,
  ephemeral session for real-life friends is far lower practical risk than an
  open, advertised, always-on instance that strangers can join — which starts
  to look like an unlicensed streaming service.

**You, the operator, are solely responsible** for having the rights to the
content you stream and for keeping sessions private and appropriately scoped.
To stay unambiguously clear, use **license-clear content**: public-domain
recordings, Creative Commons, or royalty-free libraries (e.g. Free Music
Archive, Jamendo where the license permits, ccMixter). With license-clear
content, shared listening is fully legitimate.

The **software** is a general-purpose tool with substantial non-infringing
uses; responsibility for content and operation rests with the operator — the
same posture as every comparable self-hosted media project.

## Quick start

From the repository root:

```sh
# 1. Put your music where Navidrome can scan it (path is relative to deploy/):
mkdir -p music
cp -r /path/to/your/library/* music/

# 2. Build + start both services:
docker compose -f deploy/docker-compose.yml up -d --build

# 3. First-run Navidrome admin setup (REQUIRED):
#    Navidrome ships with NO user and its Subsonic API rejects ALL auth until
#    you create the first admin. Open http://localhost:4533 → create the admin
#    user → let the library scan finish.

# 4. Wire those Navidrome credentials into musicsyncd via the .env file
#    (compose auto-loads deploy/.env; it is gitignored so the password
#    never lands in a tracked file):
cp deploy/.env.example deploy/.env
# edit deploy/.env → set MUSICSYNC_NAVIDROME_USER / _PASS to the admin
# account you just created in step 3, then recreate musicsyncd:
docker compose -f deploy/docker-compose.yml up -d   # re-applies env

# 5. Connect. Radio tier: just ssh and open the URL/QR the TUI shows.
#    Synced tier: install the companion once, then run it (2nd terminal):
ssh -p 23234 localhost                       # terminal 1: the TUI (radio tier)
make install                                 # one-line companion install
musicsync audio --room CODE localhost        # terminal 2: synced tier
```

> Without Navidrome credentials `musicsyncd` still boots — library **search**
> is just disabled (the TUI shows a hint); rooms, presence, chat and the queue
> view still work.
>
> **Search by title.** Subsonic `search3` matches title/artist/album tags. A
> file with no ID3 tags (e.g. a bare `sample.mp3`) is indexed by Navidrome
> under its **filename** as the title and `[Unknown Artist]/[Unknown Album]`,
> so search for the filename text, not an artist/album that isn't tagged.

### Building the image directly (no compose)

```sh
docker build -f deploy/Dockerfile -t musicsyncd:latest .
docker run --rm -p 23234:23234 -p 8000:8000 \
  -e MUSICSYNC_PUBLIC_HOST=music.example.com \
  -v musicsync_hostkey:/data musicsyncd:latest
```

The final image **bundles mpv + ffmpeg + ca-certificates**, runs as a non-root
user (`uid 10001`), persists the SSH host key under the `/data` volume, and
keeps per-room FIFOs/sockets on a tmpfs at `/run/musicsync`.

## Connecting

The TUI and local audio are **deliberately decoupled** into two terminals.
`musicsync` does **not** wrap ssh: wrapping it polluted the full-screen TUI
(advisory lines before ssh, and a background mount-poller writing to the same
terminal mid-TUI, corrupting the alt-screen). Plain `ssh` is pristine because
nothing else writes that terminal.

Listeners hear the audio in one of **two tiers**. The TUI's Listen panel
shows **both inline, clearly labelled** (so does the in-app help screen, `?`):

- **Radio (zero install)** — the **URL + ASCII QR** in the TUI's Listen
  panel. Open it in any browser or media player; works everywhere with no
  install. It runs **~a few seconds behind the host's pause/skip**: that lag
  lives inside the browser's media-element buffer (the server stream is
  already real-time-paced), so it is a known tradeoff, not a bug.
- **Synced (install once)** — the `musicsync audio` companion. The Listen
  panel prints the exact command (room code + host already filled in) ready
  to copy. It plays through a low-cache local engine we control, so it stays
  tight and responsive to host controls. Install it once (below).

### Terminal 1 — the TUI (plain `ssh`, zero install on the listener)

```sh
ssh -p 23234 music.example.com
```

Any key / nickname — no account needed. Join a room by code (+ optional
password). The **Listen panel shows both tiers inline**: the stream URL +
ASCII QR (the **radio tier** — point any media player or phone at it; the
universal, zero-install escape hatch, a few seconds behind host controls) and,
right below it, the exact **synced-tier** `musicsync audio` command for this
room — copy whichever you want.

### Terminal 2 — local audio, the synced tier (`musicsync audio`)

Install the companion once (one line, from the repo root). `make install`
builds `cmd/musicsync` and drops it on your PATH (resolving the target dir as
`GOBIN` → `go env GOBIN` → `~/.local/bin`; it prints exactly where it landed):

```sh
make install     # -> e.g. ~/.local/bin/musicsync; then it is on your PATH
```

In a *second* terminal (or backgrounded), run the headless companion for the
room you joined in the TUI:

```sh
musicsync audio --room CODE host    # e.g. musicsync audio --room jazz music.example.com
```

It auto-discovers the room's stream and plays it locally via `mpv` (preferred:
gapless, IPC retarget on room/track change) or `ffplay` (fallback). It writes
**essentially nothing to the terminal** — exactly one startup line and one exit
line:

```
musicsync: audio companion -> logging to <path> (room CODE, host); Ctrl-C to stop
...
musicsync: audio companion stopped
```

All other diagnostics (engine selected, mount-discovery retries while the room
is inactive, retargets, errors, shutdown) go to the **log file** so failures
are visible and debuggable. Default log path:
`<user-cache>/musicsync/audio.log` (e.g. `~/.cache/musicsync/audio.log` on
Linux); override with `--log <path>`. The file is truncated on each start.

Flags: `--room <code>` (REQUIRED), `--audio-url <url>` (override the default
`http://<host>:8000` mount-discovery base), `--log <path>`, `--poll <dur>`.
Stop it with Ctrl-C (SIGINT) or SIGTERM. If neither `mpv` nor
`ffmpeg`/`ffplay` is on the listener's PATH the companion logs a clear message
and exits non-zero (audio is the whole point of this command) — fall back to
plain `ssh` + the QR/URL panel and any player.

## The mpv requirement (read this)

- **Server side:** mpv is bundled **in the Docker image**. You never install it
  on the host. (If you run `musicsyncd` *outside* the container on a host with
  no mpv, the server still boots and the social loop works, but audio never
  starts and you'll see a `WARN ... mpv unavailable` log per room — install mpv
  or use the container.)
- **Listener side:** only the **synced tier** needs a local engine — the
  `musicsync audio` companion uses `mpv` (preferred) or `ffmpeg`/`ffplay`.
  The **radio tier** (plain `ssh` + the URL/QR in any player) needs nothing.
  The companion never launches ssh; install it once with `make install`.

## Ports, caps & environment reference

All settings are env vars (compose) or flags. **Caps/limits = 0 disables that
limit.** Flags override env; env overrides built-in defaults.

| Env var | Flag | Default | Meaning |
|---|---|---|---|
| `MUSICSYNC_SSH_ADDR` | `-ssh-addr` | `:23234` | SSH listen address |
| `MUSICSYNC_HTTP_ADDR` | `-http-addr` | `:8000` | Audio HTTP fan-out address |
| `MUSICSYNC_PUBLIC_HOST` | `-public-host` | `localhost` | Hostname baked into the listener stream URL — **set to a name/IP listeners can reach** |
| `MUSICSYNC_SSH_HOST_KEY` | `-ssh-host-key` | `./.ssh/...` (image: `/data/ssh/...`) | ed25519 host key (generated if absent) |
| `MUSICSYNC_NAVIDROME_URL` | `-navidrome-url` | _(empty)_ | Subsonic base URL |
| `MUSICSYNC_NAVIDROME_USER` | `-navidrome-user` | _(empty)_ | Subsonic user |
| `MUSICSYNC_NAVIDROME_PASS` | `-navidrome-pass` | _(empty)_ | Subsonic password |
| `MUSICSYNC_LOG_LEVEL` | `-log-level` | `info` | `debug`\|`info`\|`warn`\|`error` |
| `MUSICSYNC_LOG_FORMAT` | `-log-format` | `text` (image: `json`) | `text`\|`json` |
| `MUSICSYNC_MAX_ROOMS` | `-max-rooms` | `50` | Max concurrent rooms |
| `MUSICSYNC_MAX_LISTENERS_PER_ROOM` | `-max-listeners-per-room` | `100` | Max audio listeners per room |
| `MUSICSYNC_MAX_SSH_SESSIONS` | `-max-ssh-sessions` | `200` | Max concurrent SSH sessions |
| `MUSICSYNC_SSH_CONN_BURST` | `-ssh-conn-burst` | `5` | Per-IP SSH connection burst |
| `MUSICSYNC_SSH_CONN_PER_MIN` | `-ssh-conn-per-min` | `30` | Per-IP sustained SSH conns/min |
| `MUSICSYNC_ROOM_CREATE_BURST` | `-room-create-burst` | `10` | Server-wide new-room burst |
| `MUSICSYNC_ROOM_CREATE_PER_MIN` | `-room-create-per-min` | `20` | Server-wide new rooms/min |

Sizing note: one **mpv+ffmpeg per *active* room** is the real CPU cost; each
listener is ~192 kbps egress. Tune `MAX_ROOMS` / `MAX_LISTENERS_PER_ROOM` for
your box and uplink.

## Volumes & data

- `musicsync_hostkey` → `/data` — persists the SSH **host key** so clients'
  `known_hosts` stays stable across restarts/rebuilds.
- `/run/musicsync` — **tmpfs**, ephemeral by design: per-room FIFOs + mpv IPC
  sockets, cleared on restart.
- `navidrome_data` → `/data` (Navidrome) — Navidrome's own DB/cache.
- `../music` → `/music:ro` (Navidrome) — your library, read-only.

Rooms are **in-memory** (MVP): they do not survive a restart. This is
intentional (low-op-cost, no DB); room persistence is a Phase-2 item.

## Graceful shutdown

`docker compose down` / `SIGTERM` triggers an ordered drain: stop accepting
SSH → close room actors (tears down every room's mpv/ffmpeg/FIFO/socket, frees
cap slots) → stop the audio HTTP server → remove the runtime FIFO dir. No
orphan processes, goroutines or FDs.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| Joined a room but **no audio** + log `WARN ... mpv unavailable` | You're running `musicsyncd` outside the bundled image on an mpv-less host. Use the Docker image (mpv is bundled) or install mpv. |
| `musicsync audio` exits immediately, non-zero | Neither `mpv` nor `ffmpeg`/`ffplay` on the **listener's** PATH (the companion logs `no local audio engine`). Install one, or use plain `ssh` + the URL/QR with any player. |
| `musicsync audio` runs but **silent**; log shows repeated `mount discovery error`/inactive | The room isn't streaming yet (host hasn't started a track) or `--audio-url`/host is wrong/unreachable. The companion keeps retrying; check the log file it named on startup. |
| Log `WARN ... mpv IPC dial failed; room up without control channel` | mpv started but its IPC socket wasn't reachable — audio (silence) streams but host controls won't reach mpv until the next room start. Check `/run/musicsync` perms and that mpv is the bundled one. |
| Listener gets **HTTP 503 "listener capacity"** | The room hit `MAX_LISTENERS_PER_ROOM`. Raise the cap or wait for a slot (a disconnect frees one). |
| SSH shows *"server is at capacity"* and disconnects | `MAX_SSH_SESSIONS` reached. Raise it or wait. |
| SSH shows *"Too many connections from your address"* | Per-IP rate limit (`SSH_CONN_BURST`/`PER_MIN`). Slow down or raise the limit. |
| `room creation rejected` in logs | `MAX_ROOMS` or the new-room rate limit. Raise `MAX_ROOMS` / `ROOM_CREATE_*`. |
| Audio plays only from the Docker host, not other machines | `MUSICSYNC_PUBLIC_HOST` is still `localhost`. Set it to the host's LAN IP / DNS name and restart. |
| Library search empty | Navidrome creds unset/wrong, or Navidrome hasn't finished scanning. Check `http://host:4533` and the `MUSICSYNC_NAVIDROME_*` env. |
| Container `health: starting` for a while | Normal: 5s start-period + 30s interval before the first healthcheck verdict. |

Increase `MUSICSYNC_LOG_LEVEL=debug` for verbose room/teardown tracing; set
`MUSICSYNC_LOG_FORMAT=json` for a log pipeline (the image defaults to JSON).
