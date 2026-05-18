# MusicSyncTui — Phase 1.5: in-browser low-latency web client

Status: **proposed** (not built). Phase 1 (M0–M6) is built; Phase 2
(WebSocket transport + client-side mpv + drift) is deferred. This document
specifies a **small, additive** Phase-1.5 milestone that closes one confirmed
Phase-1 pain — host-control lag in the browser — without touching the
transport-agnostic core or the existing MP3 fan-out. Read
[architecture.md](architecture.md) and [phase2.md](phase2.md) first; this slots
between them.

## 1. Problem & goal

Phase-1 gives a listener two ways to hear a room:

1. **The bare MP3 URL / QR** (`/room/<code>.mp3`). Zero-install, universal
   (any browser, any media player, any phone). **But** the browser media
   element (`<audio src=…>`) keeps its own multi-second decode/jitter buffer
   that is **uncontrollable** from the server *and* from page JS. When the host
   pauses or skips, the server stops *producing* MP3 immediately, but the
   listener's browser keeps draining its buffer and **plays on for ~5 s**.
   This is the **confirmed user pain: HOST-CONTROL LAG**.
2. **The `musicsync audio` companion.** Tight and responsive (a small mpv/
   ffplay buffer, IPC retarget), but it needs a one-time install of the binary
   *and* mpv/ffplay on the listener.

Listener↔listener sync is **already fine** in both paths: there is exactly one
server-side decoder per room (the keystone in architecture.md §"The hard
constraint"), so everyone decodes the same bytes; only roughly-equal network
buffering differs. Host-control lag is *not* a sync problem — it is a
**buffer-depth + buffer-control** problem on the listener.

**Goal of Phase 1.5:** a minimal **in-browser** client that is still
zero-install (open a web page — nothing to download, no mpv) but holds an
**app-controlled, small jitter buffer** so a host pause/skip is *felt* on that
listener within a few hundred ms. Browser convenience **with** responsive host
controls.

> Scope of "app-controlled buffer": this is the *jitter* buffer (the JS ring
> feeding the `AudioWorklet`) — the one knob that causes the Phase-1 pain. It
> is **not** the whole audible-output latency: `AudioContext`'s output/device
> latency (`outputLatency` + `baseLatency`, ~10–40 ms+, browser/OS-owned,
> larger on Safari) sits *after* the ring and is **not app-controlled**. That
> irreducible tail is small but real and is accounted for explicitly in the E1
> metric (§2/§7) — it is not part of the buffer we shrink.

**Explicit non-goals (additive only):**

- It does **not** replace the MP3 fan-out. `/room/<code>.mp3` + the QR/URL
  panel stays exactly as is — the universal, zero-install escape hatch for any
  player and any phone. Phase 1.5 is a *second* in-browser consumer alongside
  it.
- It does **not** change `internal/core`. No new core import, no new core API
  beyond the additive `Option`/hook pattern already in place. The two boundary
  tests (`TestCoreImportBoundary`, `TestCoreOnlyStdlibFirstParty`) must stay
  green.
- It does **not** introduce a new per-room server-side process. It reuses the
  **same** per-room mpv→FIFO→encoder pipeline; it is one more consumer of that
  per-room stream, exactly as `broadcast.Broadcaster` is today.
- It does **not** add NTP / drift correction. Sync stays structurally correct
  (single decoder). That remains a Phase-2 concern (it only matters once audio
  decodes per-client).

## 2. Exit criteria (measurable)

| # | Criterion | Target |
|---|---|---|
| E1 | Host pause/skip → **audible stop** on a browser listener | **≤ 500 ms p95, ≤ 800 ms p99**, measured on a LAN. The metric is **audible** stop, not Worklet-output stop: a Worklet's `process()` runs *ahead* of the speaker by `AudioContext.outputLatency` + the device buffer (browser/OS-owned, 10–40 ms+, not the ring, not app-controlled, **larger on Safari**). The instrument therefore reports `(t_last_nonzero_render + AudioContext.outputLatency) − t0` (or an acoustic capture / `getOutputTimestamp()`); see §7. The assumed output-latency budget (≤ ~80 ms, recorded per-browser in W0) must fit **inside** the ≤ 500 ms p95 / ≤ 800 ms p99 — the gate is not passable while real audible stop exceeds it. |
| E2 | Install footprint on the listener | **zero**: open a URL in a stock browser; no binary, no mpv, no extension |
| E3 | Listener↔listener skew among web clients (and vs MP3 clients) | **no worse than Phase-1 today** (bounded by the same single-decoder property; target ≤ ~1 s, unchanged) |
| E4 | Browser support | Current **Chrome, Firefox, Safari** (desktop) play audio and honour E1; mobile Safari/Chrome at least play (E1 best-effort there) |
| E5 | Server cost | **No new per-room OS process** beyond the existing mpv+ffmpeg; the web path adds only Go goroutines + one extra encode *if and only if* a codec change is required (see §4) |
| E6 | Boundary | `go test ./internal/core/...` green; core import-boundary tests green; `/room/<code>.mp3` still serves byte-identically |

E1 is the headline number. 500 ms is chosen because it is (a) well under the
~5 s Phase-1 pain, (b) below the ~700 ms threshold at which a stop feels
"laggy" rather than "responsive", and (c) realistically achievable with a
~200–300 ms app-managed buffer + LAN RTT + one decode quantum, without chasing
the diminishing returns of sub-100 ms (that is WebRTC territory — §4d — and
out of scope for the cost it carries).

## 3. Options analysis

Four transports can carry per-room audio to a browser with an
**app-controlled** buffer. The decisive question is not "lowest average
latency" but **"does it let the *app* (server or page JS) bound and flush the
buffer so a host pause/skip is felt fast?"** — average latency and
control-responsiveness are different properties, and only some options fix the
*control* one.

| Option | Realistic e2e latency | Fixes HOST-CONTROL lag? | Control mechanism | Server work | Client complexity | Browser support / caveats | Pipeline reuse |
|---|---|---|---|---|---|---|---|
| **(a) WebSocket + WebAudio** | **0.2–0.5 s** | **Yes** | App owns a tiny ring fed into an `AudioWorklet`; server stops sending frames *and* sends an explicit `pause/skip` control msg → page clears the ring → output stops in ~one buffer | New `transport/webaudio`: a broadcaster-style consumer that frames PCM/Opus + a WS control feed off `core.Subscribe`. **One Opus encode per room** (or ship raw PCM, no encode) | Medium: WS client, decode (Opus via WebCodecs or raw PCM), `AudioWorklet` ring, underrun handling | WS + WebAudio: universal. `AudioWorklet` Chrome/FF/Safari ✓. WebCodecs Opus decode Chrome/FF ✓, Safari 17+ ✓; raw-PCM fallback needs no codec at all | High: subscribes to the same per-room stream + the same `core` event feed as `sshtui`; the MP3 mount is untouched |
| **(b) MSE (fMP4/Opus)** | 0.5–1.5 s tuned | **Partially** | `SourceBuffer.remove()` + adjusting `currentTime` + a small `MediaSource` low-latency target (~0.3–0.5 s) *can* drive the element close to the live edge — low-latency audio MSE is **achievable**, but the flush is fiddly (segment-granular `remove()`, `currentTime` nudges) and **unreliable for audio-only on Safari**; not impossible, just not dependable enough to be primary | New fragmented-MP4/CMAF Opus muxer per room (extra ffmpeg `-f mp4 -movflags … +frag`) | Medium: MSE plumbing, segment append, gap handling | Broad; **MSE-in-Workers** newer; Safari MSE historically quirky/unreliable for low-latency audio-only | Medium: parallel mux off the same PCM; new encoder mode |
| **(c) LL-HLS** | 1–3 s (partial segments) even tuned | **No (not enough)** | Playlist reload + segment granularity; control only as fast as the smallest partial segment + player buffer | New HLS packager (segmenter, partial segments, playlist server) per room | Low client (native `<audio>`/hls.js) | Native HLS Safari; hls.js elsewhere. Operationally heavy server-side | Low: a whole new packaging stage; segment files |
| **(d) WebRTC (one-way Opus)** | **0.05–0.2 s** | **Yes (best)** | RTP pacing + tiny jitter buffer; pause = stop sending; the jitter buffer is ~tens of ms | **Heavy operational burden, not heavy CPU**: a server→browser fan-out of the *already single-decoded* room needs **no SFU and no per-listener decode/CPU** (one encoded Opus stream is sent to N PeerConnections). The real cost is the new **dependency + ICE/STUN/TURN + DTLS-SRTP** machinery and its operational surface — a large new subsystem/op-burden, consistent with the plan's Icecast/Liquidsoap rejection | High: signalling, ICE, recovery | Universal but operationally the heaviest; TURN may be needed across NATs | Low–medium: reuses the PCM source but adds a large transport subsystem and a new heavy dependency |

### Honest read on which actually fix HOST-CONTROL lag

- **(a) WebSocket + WebAudio — yes, cleanly.** This is the *only* option where
  **page JS owns the entire *jitter* buffer**. There is no `HTMLMediaElement`
  hiding a multi-second decode-ahead buffer: PCM/Opus frames go into a JS ring
  of a *chosen, tiny* size and an `AudioWorklet` pulls from it. (Caveat: "owns
  the entire buffer" means the *jitter* ring only — the irreducible
  `AudioContext` output/device latency after the ring is browser/OS-owned, not
  app-controlled; it is small but real and is the term the E1 metric accounts
  for explicitly, see B3 / §7.) A host pause/skip is felt two ways at once: (i)
  the server stops emitting frames for that room (the room's PCM stalls just
  like the MP3 path), **and** (ii) an explicit control message on the same WS
  tells the page to **clear the ring now** — so output stops within one buffer
  (~one quantum + ring depth + the output-latency tail), not when some opaque
  media-element buffer happens to drain. The ring depth is a single tunable
  constant and is the dominant, app-controlled term of the E1 number.
- **(d) WebRTC — yes, best latency, wrong cost (the cost is *op-burden*, not
  CPU).** Genuinely lowest latency and it does fix control lag (stop sending +
  tiny jitter buffer). Note the cost is **not** per-listener decode/CPU and it
  does **not** need an SFU: the room is already single-decoded server-side, so
  one encoded Opus stream fans out to N PeerConnections. What it violates is
  the project's load-bearing constraint: single binary, low op-cost, **no new
  heavy dependency/sidecar if avoidable** (architecture.md, the plan's
  rejection of Icecast/Liquidsoap for the same reason). The real burden is the
  new dependency plus the ICE/STUN/TURN and DTLS-SRTP machinery and its
  operational surface — a large new subsystem for a latency win we do not need
  (E1 is 500 ms, not 50 ms).
- **(b) MSE — achievable but fiddly and Safari-unreliable, so not primary.**
  Low-latency audio-only MSE *is* attainable: drive a small (~0.3–0.5 s)
  low-latency buffer target and flush via `SourceBuffer.remove()` plus a
  `currentTime` nudge toward the live edge. The honest objection is **not**
  "the buffer cannot be flushed" — it can — but that the flush is fiddly
  (segment-granular `remove()`, `currentTime` adjustment, gap handling) and
  **unreliable for audio-only on Safari**. It reduces average latency and can
  approach app control, but less dependably and with a new per-room
  fragmented-MP4 mux — fine as a contained Fallback 2, not as the primary.
- **(c) LL-HLS — no.** Segment/partial-segment granularity plus the player's
  own buffer keeps control latency in the 1–3 s range even tuned, and it is
  the most operationally heavy server-side (segmenter + playlist + partial
  segments per room). It reduces *average* latency vs plain HLS but does not
  meet E1 and badly violates E5. Rejected.

## 4. Recommendation

**Primary: (a) WebSocket + WebAudio, shipping raw PCM (s16le) first, with an
optional per-room Opus encode as a bandwidth optimisation later.**

Rationale, tied to the project's constraints:

- **It is the lowest-effort path that *genuinely* fixes host-control lag.**
  It is the only option where the **page owns the whole buffer**, so E1
  (≤ 500 ms) is a directly chosen constant, not a hope. (b)/(c) only reduce
  *average* latency; (d) over-solves at heavy cost.
- **Single-binary / low-op-cost preserved.** The browser already speaks
  WebSocket and WebAudio natively — **zero new server dependency** if we ship
  **raw PCM** (the per-room FIFO already carries exactly s16le/48k/stereo;
  §"Audio Pipeline Detail" in the plan). No segmenter, no fMP4 muxer, no
  ICE/TURN, no sidecar. A pure-Go RFC6455 WS server is small; if a tiny WS
  dependency is preferred it lives **only** in the new transport package, never
  in `core` (the boundary test forbids `gorilla/websocket`, `coder/websocket`,
  `nhooyr.io/websocket` *in core* — they are fine outside it).
- **Reuses the existing per-room pipeline.** The new transport subscribes to
  the **same per-room PCM** the encoder/broadcaster already consume, exactly as
  `broadcast.Broadcaster` does — one more fan-out consumer, drop-on-full,
  capped, torn down with the room. The MP3 mount is byte-for-byte untouched
  (E6).
- **Does not perturb core.** Control signals (pause/skip/seek/now-playing)
  already exist as `core.Event`s delivered by `core.Subscribe` — the WS
  transport adapts to `core.Engine` exactly as `sshtui` does (phase2.md's
  WebSocket-transport intent, brought forward in a *minimal* form: audio + the
  existing event stream, **not** the full Phase-2 control transport).
- **Bandwidth is the only real cost of PCM**, ~1.5 Mbps/listener (s16le/48k/
  stereo) vs 192 kbps for MP3. Acceptable on a LAN/homelab and behind the
  per-room listener cap (E5). The **optional Opus stage** (one extra encode per
  room, decoded in-browser via WebCodecs) is the documented bandwidth
  optimisation if WAN/many-listener use appears — it is *additive* and *not*
  required to meet E1.

### Fallback ladder

1. **Primary:** WS + raw-PCM frames → `AudioWorklet` ring (no new server dep,
   no extra encode).
2. **Fallback 1 (bandwidth):** add a per-room **Opus** encode decoded via
   **WebCodecs** in the page; same WS/Worklet structure, ~6–10× less egress.
   Triggered only if PCM egress is the binding constraint. Be honest about the
   server cost: this is **a second supervised per-room ffmpeg/libopus
   subprocess**, structurally a sibling of `encoder.Encoder` — its own named
   FIFO, its own `exec.CommandContext` + `cmd.Wait()` supervision and
   `OnExit` reporting (mirroring `encoder/encoder.go` `Start`/`supervise`,
   `internal/audio/encoder/encoder.go:257`,`:362`), fed from the **same PCM
   tap** as the WS PCM path (not by re-reading `ps.PCM()` — only one goroutine
   may drain that; see §5/B1). It is therefore **not** "free like the existing
   one": it adds a new per-room OS process (relaxing E5's "no new per-room
   process" *only when this fallback is enabled*) **and an added teardown leg
   in `StopRoom`** — today `StopRoom` joins exactly one `pcmWG` and closes one
   `enc` (`internal/audio/controller.go:486`,`:511`,`:515`); the Opus encoder
   needs its own `Close()` + waitgroup join inserted into that same ordered
   teardown so it cannot leak a process/FIFO. Keep it strictly additive and
   off by default.
2b. **Fallback 1b (codec support):** if a target browser lacks WebCodecs Opus,
    that browser keeps the **raw-PCM** path (no decode needed) — both can be
    offered over the same WS by content-negotiation.
3. **Fallback 2 (last resort, only if E1 unmet in-browser):** MSE with
   smallest viable fMP4/Opus fragments + `SourceBuffer` low-latency tuning.
   Accept ~0.5–1 s control latency (still ≫ better than Phase-1's ~5 s) and the
   new per-room muxer. This is a *contained, reversible* retreat — the core,
   the MP3 mount and the room engine are unaffected.
4. **Never for this milestone:** WebRTC and LL-HLS (cost / op-burden out of
   scope; revisit only if a future "sub-100 ms" or CDN requirement appears).

## 5. Architecture sketch

A new server-side consumer package, **`internal/transport/webaudio`**, plus a
small static page served by the **existing** audio HTTP mux. It sits *beside*
`broadcast`, not instead of it.

```
                  ┌──────────────────── musicsyncd (single Go binary) ────────────────────┐
 ssh host ────────┤  sshserver → transport/sshtui → tui      (control + social, unchanged) │
 (control)        │     │ Submit(Command)            Subscribe()→<-chan Event              │
                  │     ▼                                                                  │
                  │  internal/core  ── per-room actor ──  (transport-agnostic; UNCHANGED)  │
                  │     │  core.AudioController                                            │
                  │     ▼                                                                  │
 Navidrome ──────►│  internal/audio.Controller                                             │
                  │     mpv (per active room) ── PCM ──┐                                   │
                  │                                    │ s16le/48k/stereo                  │
                  │     ┌──────────────────────────────┴──────────────────────────┐       │
                  │     ▼                                                          ▼       │
                  │  internal/audio/encoder (ffmpeg→MP3)            transport/webaudio     │
                  │     ▼                                          per-room PCM fan-out    │
                  │  internal/audio/broadcast  ── HTTP ──┐         (drop-on-full, capped)  │
                  │     /room/<code>.mp3  (UNCHANGED,    │              │   ▲              │
                  │      universal escape hatch)         │              │   │ core.Event   │
                  └──────────────────────────────────────┼──────────────┼───┼──────────────┘
                                                         │ MP3          │ WS │ (audio frames
 any player / phone (QR) ◄───────────────────────────────┘              │   │  + control)
                                                                        ▼   │
                       browser:  GET /web/<code>  → static page  ── WS ─────┘
                                  page: AudioWorklet ring (≈250 ms, app-owned)
                                        + WS control: {pause|skip|seek|nowplaying}
                                        → on pause/skip: CLEAR ring → silence ≤ E1
```

Key placement decisions, each respecting an existing boundary:

- **`internal/transport/webaudio`** — a *transport*, like `sshtui`. It imports
  `internal/core` (for `Subscribe`/`Event`) and reads the **per-room PCM**
  through a small new fan-out tap in `internal/audio` (a sibling of
  `broadcast`), **never** `internal/core`'s internals. Core stays stdlib-only;
  the boundary tests stay green. **`transport/webaudio` is a narrower,
  audio-only sibling — it does NOT consume, replace, or pre-empt the reserved
  Phase-2 `internal/transport/ws` control-transport stub**
  (`internal/transport/ws/doc.go`: "Phase-2 WebSocket transport stub … only
  ever imports internal/core … Implemented in Phase 2"). The Phase-2 `ws`
  package remains untouched and reserved for the full bidirectional control
  transport; `webaudio` carries only audio + the existing read-only event
  projection. A future Phase-2 author should not assume `webaudio` is `ws`
  arriving early — it is a separate, additive, listen-only package.
- **PCM tap in `internal/audio` — must be a non-blocking, decoupled
  drop-on-full sink, NOT a synchronous `io.TeeReader`.** This is the single
  most dangerous place to get wrong, so the mechanism is specified exactly.

  The PCM is **not** a stream we can casually tee. It is `ps.PCM()` (an
  `io.Reader` over mpv's stdout pipe) drained by **exactly one goroutine** via
  `enc.WriteFrom(ctx, ps.PCM())` (`internal/audio/controller.go:334`–`:342`;
  `WriteFrom`/`Write` at `internal/audio/encoder/encoder.go:417`,`:381`). That
  single read loop is the pipeline's real-time clock: each `e.Write` blocks on
  the FIFO, and ffmpeg's `-re` flag (load-bearing — `encoder.go:93`–`:103`)
  backpressures the FIFO so the read loop runs at ~1× real time. **Anything
  that makes that read loop block on a slow web consumer corrupts the MP3
  timeline — the exact Phase-1 corruption class** (`-re`/silence-injector
  notes, `encoder.go:34`–`:42`,`:93`–`:103`; the silence injector
  `encoder.go:442`). A naive `io.TeeReader(ps.PCM(), broadcaster)` whose
  `Write` can block would stall `WriteFrom`, starve/desync ffmpeg, and trigger
  spurious silence injection — i.e. reintroduce the choppiness Phase-1 fixed.

  Therefore the tap is built as follows, mirroring `broadcast.go`'s mechanism
  **exactly**:

  1. **Tee into a bounded buffer with a single non-blocking enqueue.** Inside
     the existing `WriteFrom` read goroutine (or by wrapping the `io.Reader`
     so each chunk it yields is also offered to the tap), after a chunk is
     read, copy it and offer it to the PCM fan-out via **one non-blocking
     send into a bounded ingest channel**: `select { case ingest <- chunk:
     default: /* drop, advance immediately */ }`. The ingest enqueue **never
     blocks** — on a full buffer it drops and the read loop proceeds straight
     to `e.Write` (the ffmpeg-fed path) unaffected. The tap is observation-only
     and never adds latency or backpressure to `WriteFrom`.
  2. **Fan-out runs on its own goroutine.** A dedicated pump goroutine (the
     direct analogue of `Broadcaster.Pump`, `broadcast.go:94`) drains `ingest`
     and fans each chunk out to per-listener channels using the *identical*
     lock-free pattern as `broadcast.fanout` (`broadcast.go:115`–`:145`):
     take a **listener snapshot under the lock, release the lock, then send
     without holding it** via `select { case l.ch <- chunk: default: /* drop
     for this listener only */ }` (`broadcast.go:128`–`:144`). Per-listener
     buffered channels, **drop-on-full** (a slow/stuck WS listener loses only
     its own frames and resyncs — raw PCM is trivially self-synchronizing at
     any sample-frame boundary, `encoder.go:60`–`:69`), per-room listener cap
     reusing `limiter.Cap` (as `serveMount` does, `controller.go:233`),
     registered on connect / deregistered on disconnect and closed by the same
     `StopRoom` path (`controller.go:486`,`:510`). This mirrors
     `broadcast.Broadcaster`'s caps/backpressure/teardown discipline 1:1
     (`broadcast.go:115`,`:169`,`:179`,`:214`).

  The key invariant, stated for the build: **the `WriteFrom` read goroutine
  must do at most one non-blocking channel send for the tap and must never
  wait on the fan-out, any listener, or a full buffer.** The decoupling
  between the ingest enqueue and the fan-out pump is what guarantees a stuck —
  or never-draining — web consumer cannot perturb `enc.WriteFrom`, ffmpeg's
  `-re` pacing, the silence injector, or the MP3 byte stream.
- **Control signals reuse the existing `core.Event` stream — no new core
  surface (verified in code).** The WS connection, after the audio subprotocol
  handshake, calls `core.Engine.Subscribe(roomID string, m MemberID)
  (<-chan Event, func(), error)` (`internal/core/engine.go:219`) with an
  anonymous `MemberID`, and forwards a *projection* of
  `RoomState`/`QueueEmpty`/`PlaybackError` as small JSON control frames.

  **Invisible-subscriber claim, verified against the actual core (S4):** a
  subscriber is structurally separate from membership today.
  `Subscribe` calls `e.getOrCreate(roomID, "", false)` — `create=false`, so it
  **does not create or join** a room (`engine.go:226`–`:229`); it only attaches
  a fan-out sink. The room actor's subscribe handler builds a
  `subscriber{member, ch}` and adds it to `r.subs` **only**
  (`internal/core/room.go:159`–`:178`); `r.members` is appended **exclusively**
  by `handleJoin` (`room.go:350`–`:378`), which `Subscribe` never invokes. The
  `RoomState` snapshot reads `r.members` (`room.go:468`–`:484`), so an
  anon subscriber **does not appear in presence** and does **not** perturb
  `RoomState`/host-lock (`hostOnly` keys off `r.members[0]`, `room.go:335`).
  On subscribe the channel is primed with a `RoomState` snapshot, plus
  `AudioMount` and any latched `PlaybackError` (`room.go:164`–`:176`), and all
  later `broadcast`/`broadcastState` events (pause/skip via `RoomState.Clock`)
  are delivered drop-on-full (`room.go:486`–`:500`). **Conclusion: core
  already supports an invisible, non-joined, anonymous subscriber receiving
  `RoomState`/`PlaybackError`; no core API or import change is required**, so
  the boundary tests (`TestCoreImportBoundary` /
  `TestCoreOnlyStdlibFirstParty`, `internal/core/architecture_test.go`) stay
  green.

  **One real prerequisite to resolve before W3 (not hand-waved):** `Subscribe`
  returns `ErrUnknownRoom` if the room does not yet exist
  (`engine.go:226`–`:229`; `admission_test.go:69`–`:72` asserts subscribing to
  a never-created room errors). It does **not** resurrect a GC'd room. So the
  web client can only attach **after** the room has been created by a real
  `JoinRoom` (i.e. someone is in it) and **must** handle `ErrUnknownRoom` by
  retry/await rather than treating it as fatal — and it must **not** "fix"
  this by having the web path call `JoinRoom` (that would add presence and
  perturb `RoomState`/host-lock, defeating invisibility) nor by adding a core
  API. W3's integration test must assert the anon subscriber never appears in
  `RoomState.Members` and the `ErrUnknownRoom`/retry path is exercised.

  The page already learns pause/skip/seek/now-playing this way; on
  `Clock.Paused==true` or a `Clock.TrackID` change it **clears the
  AudioWorklet ring immediately** — that, plus the server's PCM for that room
  having stalled, is what delivers E1. The `PlaybackClock` need not be
  sample-accurate here: it is only used for the page's progress UI (same role
  as the TUI's `clock.Now()` tick), exactly as designed; sync correctness
  remains structural (single decoder), not clock-driven.
- **Static page served by the existing audio mux.** Register one more handler
  on the **same** `audioMux` the composition root already builds (next to
  `/room/` and `/rooms/<code>/mount`): `GET /web/<code>` returns a single
  self-contained HTML/JS page (the browser-native analogue of
  `cmd/musicsync`); `GET /ws/<code>` upgrades to the audio+control WS. No new
  listener, no new lifecycle — reuses `audioSrv` and its graceful-shutdown
  step. The TUI's QR/URL panel can additionally surface the `/web/<code>` URL
  (still optional; the bare `.mp3` stays the default escape hatch).
- **Teardown / caps / backpressure mirror the broadcaster.** Per-room PCM
  consumer registered on connect, deregistered on `r.Context().Done()` /
  room `StopRoom`; per-room listener cap via `limiter.Cap` (config:
  `MaxWebListenersPerRoom`, 0 = unlimited, additive like every existing cap);
  drop-on-full; the WS-side `core.Subscribe` cancel func
  (`engine.go:246`–`:260`, idempotent) + the PCM-tap deregister both run on
  disconnect (the 3-signal-teardown discipline of `sshtui`, adapted to WS:
  socket closed / room torn down / write error).

## 6. Milestone breakdown (spike first, then increments)

Mirrors the plan's M0–M6 / "spike first" structure. **W0 is a standalone
de-risking spike that must be green before any package polish** — it is the
smallest thing that proves the chosen transport can stop browser audio
sub-second.

| Step | Scope | Exit check |
|---|---|---|
| **W0 Spike** ⚠ (do first) | Throwaway: a tiny Go HTTP+WS server streaming a **synthetic PCM tone** (no mpv, no core) + a one-file HTML page with an `AudioWorklet` ring (~250 ms) that plays it. Add a "stop" button on the server that ceases sending **and** sends a `pause` control frame; page clears the ring. The page records and logs `AudioContext.outputLatency` and `baseLatency` per browser. | In real Chrome **and** Firefox **and** Safari: tone plays continuously; pressing server-stop → **audible silence within ≤ 500 ms p95 / ≤ 800 ms p99**, measured **with the B3-corrected metric** — `(t_last_nonzero_render + AudioContext.outputLatency) − t0`, NOT raw Worklet-output stop (see §2 E1 / §7). The spike must **record `AudioContext.outputLatency` (and `baseLatency`) per browser** (Safari is notably larger) and confirm that tail fits inside the p95/p99 budget, so W0 cannot greenlight on an undercounted metric. If green, the approach holds; if not, jump to Fallback 2 (MSE) before investing further. |
| **W1 PCM tap** | `internal/audio`: add the per-room PCM fan-out (sibling of `broadcast`) as the **non-blocking, decoupled, drop-on-full sink specified in §5** — a single non-blocking ingest enqueue from the `enc.WriteFrom` read goroutine, fan-out on its own pump goroutine mirroring `broadcast.fanout` exactly (`broadcast.go:115`–`:145`); cap via `limiter.Cap`; wired into `StartRoom`/`StopRoom`. **No WS yet.** | Unit tests (fake PCM source, no mpv/ffmpeg): a fake subscriber receives the same PCM bytes the encoder gets; drop-on-full proven; `StopRoom` releases every PCM consumer (goroutine-count back to baseline). **Backpressure-isolation assertion (the load-bearing test):** with (a) a web PCM consumer that is *deliberately stuck* (never reads its channel) **and** (b) a second consumer that *never drains at all*, the bytes delivered to the existing `/room/<code>.mp3` broadcaster source are **byte-identical** to a control run with no web consumer, and PCM keeps flowing to `enc.WriteFrom` unchanged (no added latency, no stall, no spurious silence injection — assert via the encoder's `injected` counter / `lastPCM` not advancing differently). Existing broadcaster/encoder tests still green. |
| **W2 webaudio transport (audio only)** | `internal/transport/webaudio`: WS endpoint that, per connection, registers a PCM consumer and streams framed PCM. No control feed yet. Static page handler `/web/<code>` + `/ws/<code>` on the existing mux. | A headless WS test client receives a continuous PCM frame stream for an active room; disconnect deregisters the consumer (no goroutine/FD leak — goroutine-count assertion, the project's leak-free discipline). |
| **W3 control feed** | Same WS multiplexes a JSON control channel sourced from `core.Engine.Subscribe(roomID, anonMember)`: projected pause/skip/seek/now-playing. Page clears the `AudioWorklet` ring on pause / track change. **Prerequisite (resolve here, per §5/S4):** `Subscribe` returns `ErrUnknownRoom` for a not-yet-created room (`engine.go:226`; `admission_test.go:69`) — the client must retry/await, **never** call `JoinRoom` and **never** add a core API to work around it. | Integration test with the **real core** + fake AudioController: a host `Pause`/`Skip` Command produces the control frame on the WS within one event hop; **assert the anon subscriber never appears in `RoomState.Members`** (invisibility, `room.go:159`/`:468`) and the `ErrUnknownRoom`→retry path is exercised; the existing core boundary tests still green (no new core import). |
| **W4 end-to-end latency gate** | Wire into the composition root behind config (`MaxWebListenersPerRoom`, off by default if desired); the page attaches as an anon **subscriber** (not a member — §5/S4); full path mpv→PCM→WS→Worklet (exercised in the mpv-bearing image) + control. | In the mpv-bearing Docker image, with a real browser: host pause/skip → **audible** stop **≤ 500 ms p95 / ≤ 800 ms p99** (E1) on Chrome/FF/Safari, measured with the **B3-corrected metric** (`t_last_nonzero_render + AudioContext.outputLatency`, §7); listener↔listener and vs-MP3 skew unchanged (E3); `/room/<code>.mp3` still byte-identical with web consumers attached, including a stuck one (E6 / §5 invariant). |
| **W5 harden** | Per-room web-listener cap + 503 (reusing the listener-cap pattern), graceful-shutdown participation (PCM consumers + WS subscriptions released in the existing ordered teardown), structured logging via the injected `slog` (core stays logger-free), docs (`self-hosting.md` ports/caps table, `architecture.md` component map). | `docker compose up` → open `/web/<code>` → synced audio + responsive host controls; shutdown drains web listeners cleanly (goroutine/FD count returns to baseline); all caps honour `0 = disabled` like every existing limit. |

W0 strictly before W1. W1 before W2 (the tap is the dependency). W3 can be
built against the real core in parallel with W2 and integrated after. **Defer
to Phase 2:** the full WS *control* transport (commands from the browser, not
just events), browser-side host controls, drift correction, account identity —
none are needed for E1 and all would perturb scope/boundary.

### Biggest risk + decision gate

**Risk:** an `AudioWorklet`-fed tiny ring underruns audibly (gaps/clicks) when
the buffer is small enough to also meet E1, i.e. the latency↔glitch tradeoff is
unfavourable in a real browser. Everything else is conventional Go fan-out +
the project's existing patterns. **Gate:** if W0 cannot get *both* glitch-free
playback *and* ≤ 500 ms control-stop in all three browsers within ~3 days, drop
to **Fallback 2 (MSE)** for this milestone and re-scope E1 to ≤ ~1 s (still a
~5× improvement over Phase-1) rather than chase WebRTC.

## 7. Testing strategy

Consistent with the project's "tests at every layer, bounded, non-vacuous, no
sleep-as-sync" discipline (see the existing encoder/broadcast/core tests).

**Server-side, unit-testable with no browser:**

- **PCM tap (W1):** a *fake* PCM source feeds the tap; assert a fake subscriber
  receives the exact bytes; assert **drop-on-full** (a stuck subscriber loses
  only its own frames, the pump and peers are unaffected — the existing
  `broadcast_test.go` pattern, reused); assert `StopRoom` deregisters every
  consumer and is idempotent/leak-free (goroutine-count assertion).
- **webaudio transport (W2):** `httptest` server + an in-test WS client (no
  real browser): assert frames flow for an active room, 404/!active for an
  unknown room (mirroring the `/rooms/<code>/mount` contract), and that
  disconnect / `StopRoom` releases the consumer and the goroutine
  (`runtime.NumGoroutine` back to baseline — the leak-free pattern used in
  `sshtui`/controller tests).
- **control feed (W3):** drive the **real `core.Engine`** with a fake
  `AudioController` (the existing `core/coretest` fake): submit host
  `Pause`/`Skip`, assert the projected JSON control frame appears on the
  in-test WS within one event hop; assert a non-host command is *not* reflected
  as a state change (host-lock is already core-tested — here we only assert the
  projection faithfully mirrors `RoomState`).
- **Boundary:** `TestCoreImportBoundary` / `TestCoreOnlyStdlibFirstParty` must
  stay green — a CI assertion that the new transport imports `core` but `core`
  gains no import (the existing `go list -deps` test already enforces this for
  the whole closure; the WS dep, if any, must appear only under
  `internal/transport/webaudio`).

**Needs a browser / integration harness:**

- **W0 spike & W4 gate** require a real browser (Chrome, Firefox, Safari). Use
  a headless-browser harness (e.g. Playwright/WebDriver) driving the page; the
  page exposes a tiny test hook that timestamps (a) the moment the WS `pause`
  control frame is received and (b) the moment the `AudioWorklet` emits its
  last non-zero sample. **(b) is NOT audible stop:** the Worklet's `process()`
  runs *ahead* of the speaker by `AudioContext.outputLatency` + the device
  buffer — browser/OS-owned, ~10–40 ms+ (notably larger on Safari), not the
  ring, not app-controlled. The metric must be **audible** stop:
  `t_audible = t_last_nonzero_render + AudioContext.outputLatency` (read
  `outputLatency` live; `getOutputTimestamp()` or an acoustic capture are
  acceptable equivalents; also record `baseLatency`). E1 = `t_audible −
  t0(host action)`, reported as a distribution; the gate asserts p95/p99 over
  ≥ N trials. This is a **measurement**, not a sleep — deterministic
  pass/fail on the percentile. **The gate must not be passable while real
  audible stop exceeds E1**, hence the explicit `outputLatency` term.
- Listener↔listener / vs-MP3 skew (E3): two browser clients + one MP3 client on
  the same room; cross-correlate a click track injected as a Navidrome test
  asset; assert skew ≤ the Phase-1 baseline (no regression).

**Latency measurement method (E1), precisely:** host issues `Pause` at
server-monotonic `t0` (logged). The page records `t_recv` (WS pause frame in)
and `t_render_silence` (AudioWorklet last non-zero render). The reported metric
is **audible** stop: `t_audible = t_render_silence + AudioContext.outputLatency`
(`outputLatency` read live; `getOutputTimestamp()` / acoustic capture are
acceptable equivalents). Report `t_audible − t0` across runs; the harness fails
the build if p95 > 500 ms or p99 > 800 ms. **`AudioContext.outputLatency` and
`baseLatency` are recorded per browser** (Safari notably larger) and the
assumed output-latency budget (≤ ~80 ms) must fit *inside* the p95/p99 —
without the `outputLatency` term the metric systematically undercounts and a
truly-too-slow audible stop could pass. The ~250 ms ring depth is an explicit
knob: the test also records ring depth so a regression in either direction
(glitchy ↔ laggy) is attributable.

## 8. Risks & open questions

**Risks**

- **Latency↔glitch tradeoff (primary).** A ring small enough for E1 may
  underrun on jittery networks/loaded machines. Mitigation: W0 measures both
  before any investment; the ring depth is one tunable constant; the decision
  gate (§6) drops to MSE rather than ship a glitchy player.
- **PCM egress.** s16le ≈ 1.5 Mbps/listener vs MP3's 192 kbps. Mitigation: the
  per-room web-listener cap (additive, `0=disabled` like every cap); the Opus
  fallback (one extra encode, WebCodecs decode) is documented and ready if WAN/
  scale use appears. The MP3 path remains the recommended default for casual/
  many listeners.
- **AudioWorklet / WebCodecs maturity across browsers.** `AudioWorklet` is
  broadly supported; WebCodecs Opus decode is *not* needed for the primary
  (raw-PCM) path, so a browser lacking it still works. Safari autoplay policy
  may require a user gesture to start audio — acceptable (the user opened the
  page; one "Listen" click is fine and is a normal web pattern).
- **Tap perturbing the existing pipeline — resolved by an explicit
  mechanism, not a hope.** The danger is concrete: `ps.PCM()` is read by ONE
  goroutine via `enc.WriteFrom` (`controller.go:334`, `encoder.go:417`) and
  that loop is the pipeline's only real-time clock — ffmpeg's `-re`
  backpressures the FIFO so it runs at ~1× (`encoder.go:93`–`:103`); any block
  there desyncs ffmpeg and triggers spurious silence injection
  (`encoder.go:442`) — the exact Phase-1 corruption class. **A synchronous
  `io.TeeReader(ps.PCM(), broadcaster)` is therefore forbidden.** The
  mechanism (specified fully in §5) is: the `WriteFrom` read goroutine does
  **at most one non-blocking enqueue** into a bounded ingest buffer
  (`select { case ingest<-chunk: default: drop }`) and never waits on the
  fan-out; a separate pump goroutine fans out drop-on-full, mirroring
  `broadcast.fanout` (`broadcast.go:115`–`:145`) exactly. W1's load-bearing
  test asserts `/room/<code>.mp3` bytes are **byte-identical** to a no-web
  control run while one web consumer is *stuck* and another *never drains*,
  and that PCM keeps flowing to `enc.WriteFrom` unchanged.
- **Scope creep into Phase 2.** It is tempting to also send *commands* from the
  browser. Out of scope: this milestone is listen-only with responsive host
  controls (controls come from the SSH TUI, as today). The full browser
  control transport remains a Phase-2 item.

**Open questions**

- Does the PCM tap belong in `internal/audio` (as a `broadcast` sibling, the
  recommendation) or in `transport/webaudio`? Recommendation: in
  `internal/audio` so the controller owns the single PCM source of truth and
  the transport stays a pure consumer (symmetry with `broadcast`). **Reviewer
  should scrutinise this**: it must not create an `audio`↔`transport` import
  cycle — `transport/webaudio` imports `audio` (a consumer importing the
  source), never the reverse, exactly as `sshtui` imports `tui`/`core`.
- Pure-Go RFC6455 vs a tiny vetted WS library? Either is acceptable **provided
  it never enters `core`** (the boundary test denies the common WS libs in
  core's closure specifically). A pure-Go handshake keeps the zero-new-dep
  property; a small lib is fine confined to the transport package.
- Should the anon web listener appear in the room's member/presence list (a
  "👂 N listening" indicator) or be invisible? **Resolved: invisible, and this
  is free in core today** — a `core.Subscribe` subscriber is structurally
  separate from `r.members` (verified: `room.go:159`/`:350`/`:468`,
  `engine.go:219`; see §5/S4), so it does not touch `RoomState` semantics or
  host-lock and needs no core change. A "👂 N listening" indicator *would*
  require surfacing subscriber counts into `RoomState` — that is a
  core-adjacent change and is **deferred to Phase 2**, explicitly out of scope
  here so the boundary tests stay green.
- One WS (audio + control multiplexed) vs two connections? Leaning one
  (simpler teardown, single 3-signal unwind). Reviewer input welcome.

---

### Reviewer focus: where the core boundary makes an option harder

The single place to scrutinise is the **control feed** (W3) and the **PCM tap
ownership**. The browser needs pause/skip/now-playing — but `internal/core`
must gain **no new import and no new API**. The design deliberately reuses the
*existing* `core.Subscribe`/`core.Event` stream (the same one `sshtui`
consumes) and projects it to JSON in the transport layer, and puts the PCM tap
in `internal/audio` as a passive `broadcast` sibling. If a reviewer finds any
proposed path where the browser's needs push state or imports *into* `core`
(e.g. a "listener count" in `RoomState`, or a WS dep reachable from core's
`go list -deps` closure), that path must be rejected and folded back into the
transport/audio layers — the keystone (transport-agnostic, stdlib-only core)
is non-negotiable and is enforced by `TestCoreImportBoundary` /
`TestCoreOnlyStdlibFirstParty`.
