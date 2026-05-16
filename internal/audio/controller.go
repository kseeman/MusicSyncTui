// Package audio wires mpvipc, encoder and broadcast into a concrete
// core.AudioController. Controller owns, per active room:
//
//   - an mpv process (--idle --no-video, JSON IPC, PCM out to the room FIFO),
//   - an encoder.Encoder (ffmpeg s16le->MP3 + FIFO + silence injection),
//   - a broadcast.Broadcaster (HTTP fan-out of the MP3 stream),
//   - an HTTP mount /room/<id>.mp3 on the shared audio HTTP mux.
//
// The dependency direction is one-way: audio imports core only for the
// AudioController interface/types; core never imports audio. (core has no
// internal-package imports, so this introduces no cycle — asserted at compile
// time by `var _ core.AudioController = (*Controller)(nil)` and covered by a
// test.)
//
// # mpv absence
//
// mpv is detected at StartRoom. If it is missing, StartRoom returns a clear
// error (core surfaces it as PlaybackError); nothing panics or hangs. The mpv
// launcher is injectable (MPVLauncher) so the controller is testable without
// mpv: tests inject a launcher that drives the encoder from a generated PCM
// tone instead of a real mpv process. Real mpv->audio end-to-end is deferred
// to the M6 mpv-bearing Docker image; everything else is proven here.
package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/broadcast"
	"github.com/kseeman/MusicSyncTui/internal/audio/encoder"
	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/limiter"
	"github.com/kseeman/MusicSyncTui/internal/logging"
)

// Compile-time proof the Controller satisfies the core port. No import cycle:
// core imports no internal packages, audio imports core for this interface.
var _ core.AudioController = (*Controller)(nil)

// ErrMPVNotFound is returned by StartRoom when the mpv binary cannot be found.
// The room actor surfaces it as a PlaybackError; the room stays usable for
// membership/chat (audio just never starts).
var ErrMPVNotFound = errors.New("audio: mpv not found on PATH (install mpv or run the bundled Docker image)")

// MPVHandle is a started mpv (or test substitute). Stop must terminate it and
// reap any OS process; it is called exactly once on room teardown.
type MPVHandle interface {
	// IPCSocketPath is the unix socket mpv's JSON IPC listens on. May be ""
	// for a substitute that does not expose IPC.
	IPCSocketPath() string
	// Stop terminates the player and releases its resources.
	Stop() error
}

// ipcProvider is an optional MPVHandle extension: a handle may supply its own
// mpvClient directly instead of being dialed over a unix socket. The real mpv
// handle does NOT implement this (it is dialed over its IPC socket); test
// substitutes implement it so the controller's IPC paths
// (Load/SetPaused/SeekTo/observe) can be exercised without a real mpv or even
// a real socket. The mpvipc client itself is separately tested against an
// in-test fake mpv server, so the on-the-wire protocol is still covered.
type ipcProvider interface {
	IPCClient() mpvClient
}

// pcmSource is an optional MPVHandle extension: a handle whose player emits
// decoded PCM on a pipe that the controller must drain through the encoder
// (enc.WriteFrom) rather than the player writing the FIFO itself. The real mpv
// handle implements this (mpv --ao-pcm-file=/dev/stdout): routing PCM through
// WriteFrom is what (a) lets ffmpeg's -re backpressure throttle mpv to ~1x and
// (b) keeps the encoder's silence-injector activity clock (lastPCM) accurate,
// so it only fills genuine stalls instead of perpetually interleaving silence
// with real audio. The tone-launcher fake writes the FIFO inside Launch and
// does not implement this.
type pcmSource interface {
	PCM() io.Reader
}

// MPVLauncher starts the player for a room. It is given the IPC socket path
// and the FIFO path PCM must be written to (mpv's --ao-pcm-file). Production
// uses realMPVLauncher; tests inject a substitute that feeds the encoder a
// generated tone so the whole controller can be exercised without mpv.
type MPVLauncher interface {
	// Available reports whether the player can be launched (mpv on PATH).
	Available() bool
	// Launch starts the player wired to ipcSocket and fifoPath.
	Launch(ctx context.Context, roomID, ipcSocket, fifoPath string) (MPVHandle, error)
}

// Config configures a Controller.
type Config struct {
	// Mux is the HTTP mux the per-room mounts are registered on (the audio
	// fan-out server's mux). Required.
	Mux *http.ServeMux
	// RuntimeDir holds per-room FIFOs and IPC sockets (e.g. /run/musicsync,
	// or t.TempDir in tests). Required.
	RuntimeDir string
	// PublicHostBase is the scheme+host(+port) prefix for listener URLs, e.g.
	// "http://music.example.com:8000". The mount path is appended. Required.
	PublicHostBase string

	// Launcher overrides the mpv launcher (default: real mpv). Tests inject a
	// substitute so the controller runs without mpv.
	Launcher MPVLauncher
	// FFmpegPath overrides the ffmpeg binary (default: ffmpeg on PATH).
	FFmpegPath string
	// SilenceThreshold overrides the encoder silence threshold.
	SilenceThreshold time.Duration
	// MPVDialTimeout bounds how long StartRoom waits for mpv's IPC socket to
	// become connectable (mpv creates it ~150ms after exec). 0 defaults to
	// 5s. Tests use a short value to assert both the success and the
	// give-up-but-non-fatal paths quickly.
	MPVDialTimeout time.Duration

	// Logger, if non-nil, receives structured diagnostics: a swallowed IPC
	// dial failure, encoder (ffmpeg) supervision exits, mpv-absent StartRoom,
	// and at-cap listener rejections. A nil logger is coalesced to a no-op so
	// the controller never needs a nil check (core stays logger-free; audio is
	// a server-side layer and may log).
	Logger *slog.Logger
	// MaxListenersPerRoom caps the audio HTTP fan-out per room. 0 = unlimited.
	// Over-cap listener requests get a 503 and a logged warning; an existing
	// listener disconnecting frees a slot.
	MaxListenersPerRoom int
}

// roomPipeline is everything owned for one active room.
type roomPipeline struct {
	roomID string

	mpv  MPVHandle
	enc  *encoder.Encoder
	bc   *broadcast.Broadcaster
	ipc  mpvClient    // nil if the player exposes no IPC (test substitute)
	lcap *limiter.Cap // per-room listener cap (nil/disabled when 0)
	path string       // mount path, e.g. /room/abc.mp3

	cancel context.CancelFunc // cancels the room's background context
	pcmWG  sync.WaitGroup     // the mpv-PCM -> encoder pump goroutine (if any)

	mu     sync.Mutex
	posFn  func(time.Duration)
	closed bool
	once   sync.Once
}

// Controller implements core.AudioController for many rooms. Safe for
// concurrent use across rooms; per-room methods are only ever called from the
// owning room actor (per the core contract).
//
// HTTP mounting uses a single dispatcher registered once on the mux for the
// "/room/" prefix. It extracts the room ID from the request path and serves
// the live broadcaster, so StopRoom can fully remove a room without ever
// re-registering (and panicking on) a ServeMux pattern, and a restarted room
// reuses the same stable route.
type Controller struct {
	cfg      Config
	launcher MPVLauncher
	log      *slog.Logger

	mu      sync.Mutex
	rooms   map[string]*roomPipeline
	mounted bool // the "/room/" dispatcher is registered
}

// New constructs a Controller. RuntimeDir/Mux/PublicHostBase are required.
func New(cfg Config) (*Controller, error) {
	if cfg.Mux == nil {
		return nil, errors.New("audio: Config.Mux is required")
	}
	if cfg.RuntimeDir == "" {
		return nil, errors.New("audio: Config.RuntimeDir is required")
	}
	if cfg.PublicHostBase == "" {
		return nil, errors.New("audio: Config.PublicHostBase is required")
	}
	l := cfg.Launcher
	if l == nil {
		l = &realMPVLauncher{}
	}
	if cfg.MPVDialTimeout <= 0 {
		cfg.MPVDialTimeout = 5 * time.Second
	}
	return &Controller{
		cfg:      cfg,
		launcher: l,
		log:      logging.Or(cfg.Logger).With("component", "audio"),
		rooms:    make(map[string]*roomPipeline),
	}, nil
}

// mountPath returns the listener mount path for a room.
func mountPath(roomID string) string { return "/room/" + roomID + ".mp3" }

// roomIDFromPath extracts "<id>" from "/room/<id>.mp3" (or "" if it does not
// match that shape).
func roomIDFromPath(p string) string {
	const pre = "/room/"
	const suf = ".mp3"
	if !strings.HasPrefix(p, pre) || !strings.HasSuffix(p, suf) {
		return ""
	}
	return p[len(pre) : len(p)-len(suf)]
}

// serveMount is the single "/room/" dispatcher: it resolves the live room and
// delegates to its broadcaster, or 404s if the room is not active.
func (c *Controller) serveMount(w http.ResponseWriter, r *http.Request) {
	id := roomIDFromPath(r.URL.Path)
	if id == "" {
		http.NotFound(w, r)
		return
	}
	c.mu.Lock()
	rp := c.rooms[id]
	c.mu.Unlock()
	if rp == nil {
		http.Error(w, "room not active", http.StatusNotFound)
		return
	}
	// Enforce the per-room listener cap (audio HTTP fan-out). At cap: 503 +
	// a logged warning. A listener disconnecting (deferred Release) frees a
	// slot so the next request is admitted — exercised by the unit test.
	if !rp.lcap.Acquire() {
		c.log.Warn("listener rejected: room at listener cap",
			"room", id, "cap", rp.lcap.Max(), "in_use", rp.lcap.InUse(),
			"remote", r.RemoteAddr)
		http.Error(w, "room is at its listener capacity, try again later", http.StatusServiceUnavailable)
		return
	}
	defer rp.lcap.Release()
	rp.bc.ServeHTTP(w, r)
}

// ensureMounted registers the single "/room/" dispatcher exactly once.
func (c *Controller) ensureMounted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mounted {
		return
	}
	c.cfg.Mux.HandleFunc("/room/", c.serveMount)
	c.mounted = true
}

// StartRoom provisions the per-room pipeline: encoder (ffmpeg+FIFO+silence) ->
// broadcaster -> HTTP mount, then the player (mpv) wired to the FIFO/IPC. It
// returns the public mount URL. mpv absence yields ErrMPVNotFound (no panic).
func (c *Controller) StartRoom(roomID string) (string, error) {
	c.mu.Lock()
	if _, ok := c.rooms[roomID]; ok {
		c.mu.Unlock()
		return "", fmt.Errorf("audio: room %q already started", roomID)
	}
	c.mu.Unlock()

	if !c.launcher.Available() {
		// mpv-absent is an expected, gracefully-handled state in the
		// dev/CI host (mpv lives only in the M6 Docker image). Surface it
		// at WARN so an operator running outside the bundled image sees
		// exactly why audio never starts while social features still work.
		c.log.Warn("StartRoom: mpv unavailable, room has no audio backend",
			"room", roomID, "err", ErrMPVNotFound)
		return "", ErrMPVNotFound
	}

	ctx, cancel := context.WithCancel(context.Background())

	enc, err := encoder.New(encoder.Config{
		Dir:              c.cfg.RuntimeDir,
		RoomID:           roomID,
		FFmpegPath:       c.cfg.FFmpegPath,
		SilenceThreshold: c.cfg.SilenceThreshold,
		OnExit: func(exitErr error) {
			// ffmpeg died unexpectedly (not via Close). Log at ERROR: the
			// room's stream has stopped until teardown/restart. The encoder
			// guarantees this fires at most once and never on a clean Close.
			c.log.Error("encoder ffmpeg exited unexpectedly",
				"room", roomID, "err", exitErr)
		},
	})
	if err != nil {
		cancel()
		return "", fmt.Errorf("audio: encoder: %w", err)
	}
	if err := enc.Start(ctx); err != nil {
		cancel()
		return "", fmt.Errorf("audio: start encoder: %w", err)
	}

	// Small prebuffer: replayed chunks make a new listener start ~N chunks
	// behind the live edge for the whole session (standing pause latency).
	// 2 still primes the player enough to start without an immediate underrun.
	bc := broadcast.New(broadcast.WithPrebuffer(2))
	go func() { _ = bc.Pump(enc.Stdout()) }()

	ipcSock := c.cfg.RuntimeDir + "/" + roomID + ".sock"
	mpv, err := c.launcher.Launch(ctx, roomID, ipcSock, enc.FIFOPath())
	if err != nil {
		bc.Close()
		_ = enc.Close()
		cancel()
		if errors.Is(err, ErrMPVNotFound) {
			return "", ErrMPVNotFound
		}
		return "", fmt.Errorf("audio: launch player: %w", err)
	}

	rp := &roomPipeline{
		roomID: roomID,
		mpv:    mpv,
		enc:    enc,
		bc:     bc,
		lcap:   limiter.NewCap(c.cfg.MaxListenersPerRoom),
		path:   mountPath(roomID),
		cancel: cancel,
	}

	// If the player streams PCM on a pipe (real mpv -> /dev/stdout), drain it
	// through the encoder's WriteFrom: that path updates the silence-injector
	// activity clock AND lets ffmpeg's -re backpressure throttle mpv to ~1x
	// real time. (The tone-launcher fake feeds the FIFO inside Launch and is
	// not a pcmSource, so it skips this — its existing tests still cover the
	// WriteFrom/silence behaviour this production path now relies on.)
	if ps, ok := mpv.(pcmSource); ok {
		rp.pcmWG.Add(1)
		go func() {
			defer rp.pcmWG.Done()
			if werr := enc.WriteFrom(ctx, ps.PCM()); werr != nil && ctx.Err() == nil {
				c.log.Debug("mpv PCM pump ended", "room", roomID, "err", werr)
			}
		}()
	}

	// Acquire the IPC client. A test substitute may provide one directly
	// (ipcProvider); otherwise dial the player's unix socket. A connection
	// failure is non-fatal: audio (silence) still streams; Load/SetPaused/
	// SeekTo then error until reconnect.
	if p, ok := mpv.(ipcProvider); ok {
		rp.ipc = p.IPCClient()
	} else if sock := mpv.IPCSocketPath(); sock != "" {
		// mpv creates its IPC socket asynchronously after exec (~150ms), so
		// dial with a bounded retry rather than a single immediate attempt
		// (which always lost the race -> ipc:false -> no loadfile -> the
		// listener heard only silence-injector output).
		if cl, cerr := dialMPVWithRetry(ctx, sock, c.cfg.MPVDialTimeout); cerr == nil {
			rp.ipc = cl
		} else {
			// A failed IPC dial is non-fatal — audio (silence) still streams
			// and Load/SetPaused/SeekTo error until a later StartRoom — but
			// emit a WARN with the room ID, socket path and the dial error so
			// an operator sees the room came up without a control channel
			// after the full dial-retry budget was exhausted.
			c.log.Warn("mpv IPC dial failed after retry; room up without control channel",
				"room", roomID, "socket", sock, "timeout", c.cfg.MPVDialTimeout, "err", cerr)
		}
	}

	c.ensureMounted()

	c.mu.Lock()
	c.rooms[roomID] = rp
	c.mu.Unlock()

	c.log.Info("room audio pipeline started",
		"room", roomID, "mount", rp.path, "ipc", rp.ipc != nil,
		"listener_cap", c.cfg.MaxListenersPerRoom)
	return c.cfg.PublicHostBase + rp.path, nil
}

// get returns the room pipeline or an error if the room is not active.
func (c *Controller) get(roomID string) (*roomPipeline, error) {
	c.mu.Lock()
	rp := c.rooms[roomID]
	c.mu.Unlock()
	if rp == nil {
		return nil, fmt.Errorf("audio: room %q not started", roomID)
	}
	return rp, nil
}

// Load hands a source stream URL to the player via mpv loadfile append-play
// (the gapless internal-playlist path; NOT load-on-EOF).
func (c *Controller) Load(roomID, streamURL string) error {
	rp, err := c.get(roomID)
	if err != nil {
		return err
	}
	if rp.ipc == nil {
		return fmt.Errorf("audio: room %q has no IPC channel (player did not expose one)", roomID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return rp.ipc.LoadFile(ctx, streamURL, "append-play")
}

// SetPaused pauses/resumes the player.
func (c *Controller) SetPaused(roomID string, paused bool) error {
	rp, err := c.get(roomID)
	if err != nil {
		return err
	}
	if rp.ipc == nil {
		return fmt.Errorf("audio: room %q has no IPC channel", roomID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return rp.ipc.SetPause(ctx, paused)
}

// SeekTo seeks the player's current track to d (absolute).
func (c *Controller) SeekTo(roomID string, d time.Duration) error {
	rp, err := c.get(roomID)
	if err != nil {
		return err
	}
	if rp.ipc == nil {
		return fmt.Errorf("audio: room %q has no IPC channel", roomID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return rp.ipc.SeekAbsolute(ctx, d)
}

// OnPositionChange registers the callback the controller invokes with the
// decoded playback position (mpv observe_property time-pos). Registered once
// when the room starts. If an IPC channel exists the observer is wired
// immediately; otherwise the callback is stored (no positions will flow
// without a real mpv, which is expected in the mpv-absent environment).
func (c *Controller) OnPositionChange(roomID string, f func(time.Duration)) {
	rp, err := c.get(roomID)
	if err != nil {
		return
	}
	rp.mu.Lock()
	rp.posFn = f
	ipc := rp.ipc
	rp.mu.Unlock()

	if ipc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = ipc.ObserveTimePos(ctx, func(d time.Duration) {
			rp.mu.Lock()
			fn := rp.posFn
			rp.mu.Unlock()
			if fn != nil {
				fn(d)
			}
		})
	}
}

// emitPosition lets a test substitute (or future internal logic) drive the
// position callback for a room, simulating mpv reporting a decoded position.
func (rp *roomPipeline) emitPosition(d time.Duration) {
	rp.mu.Lock()
	fn := rp.posFn
	rp.mu.Unlock()
	if fn != nil {
		fn(d)
	}
}

// EmitPositionForTest drives the position callback for roomID. Exported for
// the controller's own integration tests (and the core wiring test) which run
// without a real mpv.
func (c *Controller) EmitPositionForTest(roomID string, d time.Duration) {
	if rp, err := c.get(roomID); err == nil {
		rp.emitPosition(d)
	}
}

// StopRoom tears the room's pipeline down cleanly: IPC close, player stop,
// broadcaster close, encoder close (kills ffmpeg, removes FIFO), HTTP mount
// neutralised, context cancelled. Idempotent and leak-free.
func (c *Controller) StopRoom(roomID string) error {
	c.mu.Lock()
	rp := c.rooms[roomID]
	delete(c.rooms, roomID)
	c.mu.Unlock()
	if rp == nil {
		return nil // idempotent: already stopped / never started
	}

	rp.once.Do(func() {
		c.log.Debug("tearing down room audio pipeline", "room", roomID)
		rp.mu.Lock()
		rp.closed = true
		rp.posFn = nil
		rp.mu.Unlock()

		if rp.ipc != nil {
			_ = rp.ipc.Close()
		}
		if rp.mpv != nil {
			_ = rp.mpv.Stop()
		}
		// Closing the broadcaster releases every HTTP listener; closing the
		// encoder kills ffmpeg and removes the FIFO.
		rp.bc.Close()
		_ = rp.enc.Close()
		rp.cancel()
		// Join the PCM pump: mpv.Stop EOF'd its stdout and enc.Close closed
		// the FIFO writer, so WriteFrom has unblocked and returns promptly.
		rp.pcmWG.Wait()
		// The mount needs no cleanup: the single "/room/" dispatcher resolves
		// rooms dynamically, so once this room is removed from c.rooms the
		// dispatcher 404s its path. No ServeMux re-registration ever occurs.
	})
	return nil
}

// realMPVLauncher launches an actual mpv process configured for the Phase-1
// server-side pipeline. mpv is ABSENT in the dev/CI environment; this path is
// exercised end-to-end only in the M6 mpv-bearing Docker image. It still
// builds and its absence is handled gracefully (Available()==false ->
// ErrMPVNotFound at StartRoom).
type realMPVLauncher struct{}

func (realMPVLauncher) Available() bool {
	_, err := exec.LookPath("mpv")
	return err == nil
}

func (realMPVLauncher) Launch(ctx context.Context, roomID, ipcSocket, fifoPath string) (MPVHandle, error) {
	path, err := exec.LookPath("mpv")
	if err != nil {
		return nil, ErrMPVNotFound
	}
	// PCM goes to stdout (NOT --ao-pcm-file=<fifo> directly): the controller
	// drains stdout through enc.WriteFrom so ffmpeg's -re backpressure can
	// throttle mpv to ~1x real time and the silence-injector activity clock
	// stays accurate. fifoPath is unused for real mpv (the encoder owns the
	// FIFO); it is still used by the tone-launcher fake.
	_ = fifoPath
	cmd := exec.CommandContext(ctx, path,
		"--idle=yes",
		"--no-video",
		"--no-terminal",
		"--input-ipc-server="+ipcSocket,
		"--ao=pcm",
		"--ao-pcm-file=/dev/stdout",
		"--ao-pcm-waveheader=no",
		"--audio-samplerate=48000",
		"--audio-format=s16",
		"--audio-channels=stereo",
		// Small AO buffer: it adds in full to play/pause latency. (Input
		// network jitter is absorbed by the demuxer --cache-secs below, NOT
		// this output buffer, so shrinking it is safe for choppiness.)
		"--audio-buffer=0.1",
		"--cache=yes",
		"--cache-secs=30",
	)
	// mpv diagnostics go to stderr (inherited -> container logs); stdout is
	// pure PCM (--no-terminal suppresses status output on stdout).
	cmd.Stderr = os.Stderr
	pcm, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("audio: mpv stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("audio: start mpv: %w", err)
	}
	return &realMPVHandle{cmd: cmd, sock: ipcSocket, pcm: pcm}, nil
}

type realMPVHandle struct {
	cmd  *exec.Cmd
	sock string
	pcm  io.ReadCloser
	once sync.Once
}

func (h *realMPVHandle) IPCSocketPath() string { return h.sock }

// PCM is the decoded s16le/48k/stereo stream mpv writes to stdout. The
// controller drains it via enc.WriteFrom. Implements pcmSource.
func (h *realMPVHandle) PCM() io.Reader { return h.pcm }

func (h *realMPVHandle) Stop() error {
	h.once.Do(func() {
		if h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
		// Kill closes mpv's stdout write end -> the WriteFrom reader gets EOF
		// and returns; StopRoom then joins it (rp.pcmWG.Wait) before/after
		// this. Wait reaps the process (no zombie) and closes the read end.
		_ = h.cmd.Wait()
	})
	return nil
}
