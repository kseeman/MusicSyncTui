# MusicSyncTui — Architecture

A terminal-native shared-listening platform: connect over SSH into a TUI, join
a room by code, and listen to music **in sync** with friends — shared queue,
chat, host controls. This document describes **what is actually built**
(Phase 1, server-side synced audio) and the boundaries that keep it
maintainable. Forward-looking work is in [phase2.md](phase2.md).

## The hard constraint

SSH/PTYs carry **visuals, not audio**. A server-side SSH process cannot push
sound to a client's speakers through a terminal. So the design separates two
planes:

- **Control / social plane** — SSH (Wish) + a per-session Bubble Tea TUI.
- **Audio plane** — a server-side per-room decode/encode pipeline fanned out
  over plain HTTP MP3; each listener plays that stream locally via the
  decoupled `musicsync audio` companion (a separate process/terminal — it
  does NOT wrap ssh), or any media player / the QR-code escape hatch.

Phase-1 sync is **structurally correct**: there is exactly **one decoder per
room**, so every listener decodes the same byte stream. Only network buffering
differs (bounded by a small listener-side cache). **No NTP / drift code in
Phase 1.**

## Component map

```
                     ┌──────────────── musicsyncd (single Go binary) ─────────────────┐
 ssh music.host ─────┤  internal/sshserver  Wish SSH server, host key, anon auth      │
 (control + social)  │     │  + hardeningMiddleware (per-IP rate limit, session cap)  │
                     │     ▼                                                          │
                     │  internal/transport/sshtui  per-session Bubble Tea bridge      │
                     │     │   (program.Send pump, 3-signal teardown)                 │
                     │     ▼                                                          │
                     │  internal/tui  Bubble Tea models/views, QR/URL panel           │
                     │     │  Submit(Command)              Subscribe()→<-chan Event   │
                     │     ▼                                                          │
                     │  internal/core  ── per-room actor goroutine ──────────────     │
                     │  (transport-agnostic; stdlib-only; host-lock enforced here)    │
                     │     │  core.AudioController interface (never imports audio)     │
                     │     ▼                                                          │
 Navidrome ──Subsonic┼─► internal/audio.Controller                                    │
 /rest/stream.view   │     mpv (per active room, JSON IPC, PCM→FIFO)                   │
                     │     → internal/audio/encoder (ffmpeg s16le→MP3 + silence)       │
                     │     → internal/audio/broadcast (HTTP fan-out)  /room/<code>.mp3 │
                     └──────────────────────────────────────────────────────────┬─────┘
                                                                                 │ MP3
 listener's machine: `mpv http://music.host:8000/room/<code>.mp3`  ◄─────────────┘
 (played by the decoupled `musicsync audio` companion, or shown as URL + ASCII QR in the TUI)
```

Supporting packages (M6):

- `internal/config` — env/flag/file config: addresses, Navidrome creds,
  **log level/format, resource caps, rate limits**.
- `internal/logging` — stdlib `log/slog` setup (text/JSON, level). **Zero new
  dependencies.** Injected into the server-side layers; `core` stays
  logger-free.
- `internal/limiter` — deterministic token bucket + counting cap (injected
  clock). Powers the SSH per-IP rate limit, the SSH session cap, the audio
  per-room listener cap and the server-wide new-room cap/rate.

## The keystone: transport-agnostic core

`internal/core` imports **only the Go standard library**. It deliberately
imports nothing from `tui`, `sshserver`, `transport`, `audio`, `source`,
`config`, `logging`, `limiter`, Wish, Bubble Tea, Lipgloss or WebSocket.
Dependencies point **inward** only: transports adapt to the core, never the
reverse. Two tests enforce this against the package's *transitive* import
graph:

- `TestCoreImportBoundary` — no forbidden package (UI/transport/audio/etc.)
  appears anywhere in core's dependency closure.
- `TestCoreOnlyStdlibFirstParty` — every non-stdlib dependency must live under
  this module (core has *no* third-party dependency at all).

Hardening was added **without breaking this boundary**: the resource-cap /
rate-limit machinery and structured logging live entirely outside `core`. The
core exposes two plain function-injection hooks (no new imports):

- `core.WithRoomAdmission(func(roomID string) error)` — consulted once when a
  **brand-new** room is about to be created (a `JoinRoom` for a room that does
  not yet exist). Joining an existing room never calls it. A refusal makes
  `Submit` return `core.ErrRoomAdmissionDenied`. The composition root injects a
  closure that checks the new-room token bucket and the room-count cap.
- `core.WithRoomClosed(func(roomID string))` — fires once when a room is fully
  torn down (empty-room GC **or** `Engine.Close`). The composition root uses it
  to release the room-count cap slot, so caps and the empty-room GC interact
  correctly (a GC'd room frees its slot; a fresh room with the same ID
  re-acquires cleanly).

### Concurrency model

Each room is owned by a **single actor goroutine**. All mutable room state
lives on that goroutine and is never mutex-guarded — single-goroutine ownership
*is* the synchronization. Commands arrive over a channel (`Engine.Submit`);
events fan out to per-subscriber buffered channels that are **drop-on-full** so
a slow/stuck SSH session can never block the actor or other subscribers. The
only shared mutable state is the registry map, guarded by one mutex used purely
for room lookup/creation/teardown.

### Strict host-lock

Only the current room host may mutate playback or the queue
(Enqueue/Play/Pause/Seek/Skip/Reorder). The lock is enforced inside the room
actor (the single authority on who the host is); a rejected attempt surfaces a
member-scoped `PlaybackError` without mutating state.

## Phase-1 audio pipeline (the load-bearing part)

Decoded path: **mpv → named FIFO → ffmpeg → Go fan-out broadcaster → many
listeners.**

1. **mpv** (per active room) fetches the authenticated Subsonic URL itself via
   `loadfile <url> append-play` (the gapless **internal-playlist** path — *not*
   load-on-EOF), `--idle --no-video --no-terminal
   --input-ipc-server=<sock>`, output raw PCM to a **FIFO**
   (`--ao=pcm --ao-pcm-file=<fifo>`, s16le/48k/stereo). The FIFO provides
   backpressure.
2. **ffmpeg** reads the FIFO (`-f s16le -ar 48000 -ac 2 -i <fifo> -c:a
   libmp3lame -b:a 192k -f mp3 -`). A Go **silence injector** writes zero
   frames if PCM stalls >threshold so the encoder timeline never breaks and
   listeners never see EOF at a track boundary.
3. **broadcaster**: one reader goroutine; per-listener buffered channels,
   **drop-on-full** (MP3 frames self-synchronize, so a listener that lost bytes
   resyncs at the next frame header). The HTTP handler streams `audio/mpeg`,
   no Content-Length, flush per write, deregisters on request-context done.

**Process supervision:** the encoder waits on ffmpeg (`cmd.Wait`); an
unexpected exit invokes an `OnExit` hook the controller wires to an **ERROR**
log. The realMPVHandle kills+reaps mpv on `StopRoom`. `StopRoom` is idempotent
and leak-free (IPC close → mpv stop → broadcaster close → encoder close (kills
ffmpeg, removes FIFO) → context cancel).

### mpv-absent behavior (important)

mpv is **absent on the dev/CI host** and is bundled **only in the Docker
image**. When mpv is unavailable, `Controller.StartRoom` returns
`ErrMPVNotFound` and logs a **WARN** (`room`, error). The room actor surfaces
it as a member-visible `PlaybackError`; **the server still boots and the social
loop (join, presence, chat, queue view) works** — audio simply never starts.
The real mpv→ffmpeg→HTTP path is therefore exercised end-to-end **only inside
the mpv-bearing container**; everything else (encoder, broadcaster, IPC wire
protocol, controller wiring, core) is proven by unit/integration tests using a
PCM-tone substitute launcher and an in-test fake mpv IPC server.

## Hardening (M6)

| Concern | Mechanism | Where |
|---|---|---|
| Max concurrent rooms | counting cap via `core.WithRoomAdmission`/`WithRoomClosed` | composition root + core hooks |
| New-room flood | server-wide token bucket in the admission hook | composition root |
| Max listeners / room | `limiter.Cap`, 503 + WARN on reject, freed on disconnect | `internal/audio` mount dispatcher |
| Max SSH sessions | `limiter.Cap` in a Wish middleware, clear message + exit | `internal/sshserver` |
| Per-IP SSH conn rate | `limiter.KeyedLimiter` token bucket (idle-reaped) | `internal/sshserver` |
| Structured logging | stdlib `log/slog`, level+format from config | `internal/logging`, all server layers |
| Graceful shutdown | ordered: SSH stop → Engine.Close (tears down rooms+audio) → audio HTTP stop | `cmd/musicsyncd` |

Every limit is **off when its config value is 0**, so the feature set is
additive and a misconfiguration never locks users out. All limiter primitives
take an injected clock and are unit-tested deterministically (burst, throttle,
refill, at-cap reject, slot-free-on-disconnect) with **no sleep-as-sync**.

## Graceful shutdown sequence

`SIGINT`/`SIGTERM` → ordered teardown (single source of truth:
`gracefulShutdown` in `cmd/musicsyncd`, unit-tested with fakes):

1. **`ssh.Server.Shutdown(ctx)`** — stop accepting SSH; active sessions drain
   up to a 10s timeout (the sshtui bridge's 3-signal teardown unwinds each
   session, submitting `LeaveRoom` so peers see `MemberLeft`).
2. **`Engine.Close()`** — stop every room actor; each calls
   `AudioController.StopRoom` (mpv/ffmpeg/FIFO/IPC socket torn down), closes
   subscriber channels, and frees its room-cap slot via `WithRoomClosed`.
3. **`audioSrv.Shutdown(ctx)`** — stop the audio HTTP fan-out, releasing any
   remaining listeners.

Step 2 between 1 and 3 guarantees every per-room pipeline is gone before the
HTTP server is torn down. A deferred `os.RemoveAll(runtimeDir)` then clears the
FIFO/socket directory. A failure in one step does not abort the rest (each
error is logged; teardown always completes).
