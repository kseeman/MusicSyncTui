# MusicSyncTui — Phase 2 plan (forward-looking)

Phase 1 (M0–M6, **built**) is a self-hostable single binary: SSH TUI control
plane + server-side per-room synced HTTP audio fan-out, mpv+ffmpeg bundled in
the Docker image, in-memory rooms, hardening (caps/rate-limits/structured
logging) and graceful shutdown. Sync is **structurally correct** because there
is one server-side decoder per room.

Phase 2 is **not built**. This document records the deferred items and the
intended approach so the boundary stays clean.

## Why the core is already Phase-2 ready

`internal/core` is transport-agnostic and stdlib-only (enforced by
`TestCoreImportBoundary` / `TestCoreOnlyStdlibFirstParty`). Phase 2 adds a
*new transport* and a *client-side* audio path; it does **not** rewrite the
room/sync engine. The `PlaybackClock` struct was deliberately designed so
`Now()` can later add an estimated offset without changing its shape.

## Deferred to Phase 2

### 1. WebSocket transport (`internal/transport/ws`)

Currently a doc-only stub that proves the boundary via `go build ./...`. Phase
2 fleshes it out as a second adapter onto the **same** `core.Engine`
(`Submit` / `Subscribe`) — exactly as `transport/sshtui` adapts SSH today. No
core change: a transport adapts to the core, never the reverse.

### 2. Local-client primary audio path

Today `cmd/musicsync` is a wrapper that launches the SSH TUI and points a local
`mpv` at the server's HTTP mount (the audio still decodes server-side). Phase 2
promotes the local client to the **primary** path: the client runs its **own**
`mpv` driven by the **shared `internal/audio/mpvipc`** layer (the IPC client
was built once precisely so it can be reused client-side). The server then
streams *control*, not audio, to those clients.

### 3. NTP-style drift correction

Only relevant once audio decodes on each client (item 2) — Phase 1 needs none
(single decoder). Planned approach:

- Offset estimate `offset = ((T2−T1)+(T3−T4))/2`, 3–5 probes, take the
  min-RTT sample, discard outliers.
- Jellyfin-SyncPlay-style correction: **speed-nudge** (`rate = 1 ± drift/k`,
  capped at ±5%) for drift beyond ~50 ms; **seek** only past a larger
  threshold (mpv seeks are not ms-accurate, so prefer the nudge). Resync every
  2–5 s.
- `PlaybackClock.Now()` gains an injected estimated offset term — additive,
  the struct already anticipates it.

### 4. Other deferred items

- **Soft / per-user sync** option (opt out of strict host-lock).
- **SQLite** for room persistence/history (rooms are in-memory in Phase 1 and
  do not survive a restart — intentional low-op-cost choice).
- **Identity**: SSH-key or account-based identity, persistent host roles,
  per-key bans (Phase-1 auth is anonymous; identity = nickname).
- Room persistence across restarts.
- Per-listener volume / EQ.

## Explicitly excluded (not just deferred)

- **YouTube (yt-dlp) / Spotify (librespot)** as sources — these add a
  ToS-circumvention / DMCA-anticircumvention layer *on top of* the
  content-rights responsibility that already applies to **any** source, so
  they are excluded. A self-supplied Navidrome/Subsonic library remains the
  only sanctioned source, with the operator responsible for content rights
  (see [self-hosting.md](self-hosting.md#content--licensing) — owning a copy
  is not by itself a right to transmit it to others). A clearly-flagged
  *personal* yt-dlp plugin is a far-future "later" item, not Phase 2.

## Later / roadmap (post-Phase-2)

Multi-source plugins (Jellyfin, local files), reactions/emotes, song
voting/DJ rotation, scrobbling (ListenBrainz/Last.fm), themes, lyrics panel,
horizontal scale (Redis/NATS pub/sub + sticky room→node routing), Opus/lossless
streams, a mobile/web read-only companion.

## Phase-1 ↔ Phase-2 boundary checklist

When implementing Phase 2, these invariants must hold (they are what keeps the
design coherent):

- [ ] `internal/core` still imports only the standard library
      (`TestCoreImportBoundary` / `TestCoreOnlyStdlibFirstParty` green).
- [ ] The WebSocket transport adapts to `core.Engine` like `sshtui` does — no
      core API change beyond additive options.
- [ ] The client-side mpv path reuses `internal/audio/mpvipc` unchanged.
- [ ] Drift correction is confined to the client + the additive
      `PlaybackClock` offset; the server stays the single source of truth for
      the authoritative clock.
