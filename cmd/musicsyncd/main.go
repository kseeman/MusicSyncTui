// Command musicsyncd is the MusicSyncTui server and the composition root: it
// loads configuration, builds the Subsonic client, the room engine (wired to
// the real server-side audio controller and its HTTP fan-out mount server),
// and the Wish SSH server serving the per-session TUI through the sshtui
// bridge. It shuts down gracefully on SIGINT/SIGTERM.
//
// mpv absence does NOT prevent the server booting or a user joining a room and
// chatting: the audio controller's StartRoom fails gracefully and the core
// surfaces it as a (member-visible) PlaybackError; everything social still
// works. Real mpv->audio is exercised only in the M6 mpv-bearing Docker image.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/ssh"

	"github.com/kseeman/MusicSyncTui/internal/audio"
	"github.com/kseeman/MusicSyncTui/internal/config"
	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/limiter"
	"github.com/kseeman/MusicSyncTui/internal/logging"
	"github.com/kseeman/MusicSyncTui/internal/source/subsonic"
	"github.com/kseeman/MusicSyncTui/internal/sshserver"
	"github.com/kseeman/MusicSyncTui/internal/transport/sshtui"
	"github.com/kseeman/MusicSyncTui/internal/tui"
)

func main() {
	if err := run(); err != nil {
		// run() builds the structured logger; this fallback covers a failure
		// before/at logger construction (e.g. bad config).
		slog.Error("musicsyncd fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		return err
	}

	// --- Structured logging (stdlib log/slog, ZERO new deps) -----------
	logger := logging.New(os.Stderr, logging.Options{
		Level:  cfg.LogLevel,
		Format: logging.Format(cfg.LogFormat),
	})
	slog.SetDefault(logger) // any stray stdlib slog call is captured too
	log := logger.With("component", "musicsyncd")
	log.Info("starting musicsyncd",
		"ssh_addr", cfg.SSHListenAddr, "http_addr", cfg.HTTPListenAddr,
		"public_host", cfg.PublicHostname, "log_level", cfg.LogLevel,
		"log_format", cfg.LogFormat,
		"max_rooms", cfg.MaxRooms, "max_listeners_per_room", cfg.MaxListenersPerRoom,
		"max_ssh_sessions", cfg.MaxSSHSessions)

	// --- Subsonic (library search) -------------------------------------
	// Optional: with no Navidrome creds the server still runs (search is
	// simply unavailable in the TUI — the panel shows a hint). This keeps the
	// social loop usable without a configured library.
	var searcher tui.Searcher
	if cfg.NavidromeURL != "" && cfg.NavidromeUser != "" && cfg.NavidromePass != "" {
		sc, scErr := subsonic.NewClient(subsonic.Config{
			BaseURL:  cfg.NavidromeURL,
			Username: cfg.NavidromeUser,
			Password: cfg.NavidromePass,
		})
		if scErr != nil {
			return scErr
		}
		searcher = subsonicSearcher{c: sc}
		log.Info("Subsonic library configured", "url", cfg.NavidromeURL)
	} else {
		log.Warn("no Navidrome credentials — library search disabled")
	}

	// --- Audio fan-out HTTP server + controller ------------------------
	publicBase := publicHTTPBase(cfg)
	audioMux := http.NewServeMux()
	runtimeDir, err := os.MkdirTemp("", "musicsync-runtime-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runtimeDir)

	audioCtl, err := audio.New(audio.Config{
		Mux:                 audioMux,
		RuntimeDir:          runtimeDir,
		PublicHostBase:      publicBase,
		Logger:              logger,
		MaxListenersPerRoom: cfg.MaxListenersPerRoom,
	})
	if err != nil {
		return err
	}

	// Read-only, unauthenticated mount-discovery endpoint
	// (GET /rooms/<code>/mount) so the local `musicsync` client wrapper can
	// follow a room's stream URL without scraping the TUI. It is a thin
	// projection of mount state the audio.Controller already owns; it adds no
	// room/business logic and lives entirely outside internal/core (core stays
	// transport-agnostic — see internal/client/doc.go and the core boundary
	// test).
	audioMux.Handle(audio.MountAPIPattern, audioCtl.MountHandler())

	audioLn, err := net.Listen("tcp", cfg.HTTPListenAddr)
	if err != nil {
		return err
	}
	audioSrv := &http.Server{Handler: audioMux}
	go func() {
		log.Info("audio HTTP fan-out listening",
			"addr", cfg.HTTPListenAddr, "public_base", publicBase)
		if serveErr := audioSrv.Serve(audioLn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Error("audio HTTP server error", "err", serveErr)
		}
	}()

	// --- Room caps + new-room rate limit -------------------------------
	// The room-count cap and a server-wide new-room token bucket are injected
	// into the core as a plain admission func (core stays transport-agnostic
	// and stdlib-only — see core.WithRoomAdmission). A GC'd/closed room frees
	// its cap slot via WithRoomClosed so caps and the empty-room GC interact
	// correctly.
	roomCap := limiter.NewCap(cfg.MaxRooms)
	roomCreateRL := limiter.NewTokenBucket(
		float64(cfg.RoomCreateBurst),
		float64(cfg.RoomCreatePerMinute)/60.0,
		time.Now,
	)
	engine := core.New(
		core.WithAudioController(audioCtl),
		core.WithRoomAdmission(func(roomID string) error {
			if !roomCreateRL.Allow() {
				log.Warn("room creation rejected: rate limited",
					"room", roomID, "burst", cfg.RoomCreateBurst,
					"per_min", cfg.RoomCreatePerMinute)
				return errors.New("room creation rate limited")
			}
			if !roomCap.Acquire() {
				log.Warn("room creation rejected: at max-rooms cap",
					"room", roomID, "cap", roomCap.Max(), "in_use", roomCap.InUse())
				return errors.New("max rooms reached")
			}
			log.Info("room admitted", "room", roomID, "rooms_in_use", roomCap.InUse())
			return nil
		}),
		core.WithRoomClosed(func(roomID string) {
			roomCap.Release()
			log.Debug("room closed, cap slot released",
				"room", roomID, "rooms_in_use", roomCap.InUse())
		}),
	)

	// --- SSH server + per-session sshtui bridge ------------------------
	handler := sshtui.Handler(engine, searcher)
	srv, err := sshserver.New(cfg.SSHHostKeyPath, handler, sshserver.Hardening{
		MaxSessions:   cfg.MaxSSHSessions,
		ConnBurst:     cfg.SSHConnBurst,
		ConnPerMinute: cfg.SSHConnPerMinute,
		Logger:        logger,
	})
	if err != nil {
		return err
	}

	sshLn, err := net.Listen("tcp", cfg.SSHListenAddr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		log.Info("SSH listening", "addr", cfg.SSHListenAddr, "host_key", cfg.SSHHostKeyPath)
		serveErr <- srv.Serve(sshLn)
	}()

	// --- Graceful shutdown ---------------------------------------------
	shutdown := func() {
		gracefulShutdown(log, 10*time.Second, srv, engine, audioSrv)
	}

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received, draining")
		shutdown()
		return nil
	case err := <-serveErr:
		// SSH server stopped on its own: still tear the rest down cleanly.
		log.Warn("SSH server stopped unexpectedly, tearing down", "err", err)
		shutdown()
		if err != nil && !errors.Is(err, ssh.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// shutdownableServer is the slice of *ssh.Server / *http.Server the ordered
// teardown needs (both have a context-bounded Shutdown). Narrowing to an
// interface makes gracefulShutdown unit-testable with fakes (no real ports).
type shutdownableServer interface {
	Shutdown(context.Context) error
}

// closableEngine is the slice of core.Engine the teardown needs.
type closableEngine interface {
	Close() error
}

// gracefulShutdown performs the ordered, bounded teardown and is the single
// source of truth for shutdown ORDER (asserted by a fakes-based unit test):
//
//  1. ssh.Server.Shutdown — stop accepting new SSH connections and let active
//     sessions drain up to the timeout (the wish bubbletea middleware unwinds
//     each session, which fires the sshtui bridge teardown);
//  2. Engine.Close — stop every room actor; each actor calls
//     AudioController.StopRoom, tearing down that room's mpv/ffmpeg/FIFO/IPC
//     socket and closing subscriber channels (no orphan processes/goroutines/
//     FDs) and frees its room-cap slot via WithRoomClosed;
//  3. audioSrv.Shutdown — stop the audio HTTP fan-out, releasing any remaining
//     listener connections.
//
// Order matters: step 2 between 1 and 3 guarantees every per-room pipeline is
// gone before the HTTP server (which served their mounts) is torn down. The
// caller's deferred os.RemoveAll(runtimeDir) then clears the FIFO/socket dir.
//
// Per-step budgets: a single shared timeout context would let a slow SSH drain
// consume the audio server's entire grace window (it would then return
// context.DeadlineExceeded silently with zero drain). Instead each
// context-bounded step gets its OWN context whose deadline is the remaining
// total budget but no more than an even split of the total across the
// context-bounded steps, so a slow earlier step cannot zero out a later step's
// window — the audio server always gets a fair, non-zero drain budget.
func gracefulShutdown(log *slog.Logger, timeout time.Duration, ssh shutdownableServer, engine closableEngine, audioSrv shutdownableServer) {
	deadline := time.Now().Add(timeout)
	// remaining returns the time left until the overall deadline, floored at a
	// small minimum so a step whose predecessors overran still gets a real
	// (non-zero) bounded context rather than an already-expired one.
	const minStepBudget = 250 * time.Millisecond
	remaining := func() time.Duration {
		if d := time.Until(deadline); d > minStepBudget {
			return d
		}
		return minStepBudget
	}
	// There are two context-bounded steps (SSH, audio). Cap each step at an
	// even share of the TOTAL budget so the first step cannot spend the whole
	// thing; the per-step context still also honors the overall deadline via
	// remaining(), whichever is sooner.
	const ctxBoundedSteps = 2
	stepBudget := func() time.Duration {
		rem := remaining()
		if share := timeout / ctxBoundedSteps; share > 0 && share < rem {
			return share
		}
		return rem
	}

	log.Info("draining: stopping SSH accept + active sessions")
	sshCtx, sshCancel := context.WithTimeout(context.Background(), stepBudget())
	if sErr := ssh.Shutdown(sshCtx); sErr != nil && !errors.Is(sErr, context.DeadlineExceeded) {
		log.Error("SSH shutdown error", "err", sErr)
	}
	sshCancel()

	log.Info("stopping room actors + per-room audio pipelines")
	if cErr := engine.Close(); cErr != nil {
		log.Error("engine close error", "err", cErr)
	}

	log.Info("stopping audio HTTP server")
	audioCtx, audioCancel := context.WithTimeout(context.Background(), stepBudget())
	if aErr := audioSrv.Shutdown(audioCtx); aErr != nil && !errors.Is(aErr, context.DeadlineExceeded) {
		log.Error("audio HTTP shutdown error", "err", aErr)
	}
	audioCancel()

	log.Info("shutdown complete")
}

// publicHTTPBase builds the scheme+host(+port) prefix listeners use to reach
// the audio mount, from the configured public hostname and the HTTP listen
// port. Defaults sensibly when the address is just ":PORT".
func publicHTTPBase(cfg *config.Config) string {
	host := cfg.PublicHostname
	if host == "" {
		host = "localhost"
	}
	port := strings.TrimPrefix(cfg.HTTPListenAddr, ":")
	if i := strings.LastIndex(cfg.HTTPListenAddr, ":"); i >= 0 {
		port = cfg.HTTPListenAddr[i+1:]
	}
	if port == "" {
		return "http://" + host
	}
	return "http://" + host + ":" + port
}

// subsonicSearcher adapts *subsonic.Client to the tui.Searcher port: it maps a
// search3 query onto tui.SearchResult and resolves a ready-to-stream URL for
// each song so the TUI never imports internal/source/subsonic.
type subsonicSearcher struct{ c *subsonic.Client }

func (s subsonicSearcher) Search(ctx context.Context, query string) ([]tui.SearchResult, error) {
	res, err := s.c.Search(ctx, query, subsonic.SearchLimits{SongCount: 25})
	if err != nil {
		return nil, err
	}
	out := make([]tui.SearchResult, 0, len(res.Songs))
	for _, song := range res.Songs {
		url, uErr := s.c.StreamURL(song.ID, subsonic.StreamOptions{Format: subsonic.StreamMP3})
		if uErr != nil {
			// Skip a song we cannot build a stream URL for rather than failing
			// the whole search.
			continue
		}
		out = append(out, tui.SearchResult{
			TrackID:   song.ID,
			Title:     song.Title,
			Artist:    song.Artist,
			Album:     song.Album,
			Duration:  song.Duration,
			StreamURL: url,
		})
	}
	return out, nil
}
