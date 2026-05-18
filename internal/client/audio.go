package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"
)

// AudioOptions configures RunAudio, the HEADLESS local-audio companion.
//
// RunAudio is intentionally decoupled from the SSH TUI: the user runs plain
// `ssh` for the pristine full-screen TUI in one terminal, and this companion in
// another (or backgrounded). RunAudio NEVER launches ssh — by construction
// there is no Runner/SSHCommand field here — and it writes NOTHING to
// os.Stdout/os.Stderr. Every diagnostic (engine selected, mount discovery
// retries, retargets, errors, shutdown) goes to the injected Log writer (in
// production: the logfile), so silent failures become visible & debuggable.
type AudioOptions struct {
	// AudioBaseURL is the server's audio HTTP base for mount discovery, e.g.
	// "http://music.example.com:8000". Required.
	AudioBaseURL string
	// RoomCode is the room to follow. Required.
	RoomCode string
	// PollInterval overrides the mount poll period (default 2s, clamped by the
	// poller to >=250ms).
	PollInterval time.Duration

	// Launcher launches local mpv (default real mpv; tests inject a fake).
	Launcher MPVLauncher
	// FFplayLauncher launches local ffplay, the fallback engine auto-selected
	// when mpv is absent (default real ffplay; tests inject a fake).
	FFplayLauncher ffplayLauncher
	// RuntimeDir holds the local mpv IPC socket (default os.MkdirTemp; the
	// owned temp dir is removed on cleanup, a caller-supplied one is not).
	RuntimeDir string

	// Log receives ALL diagnostics. Required (production: the logfile; tests:
	// a bytes.Buffer). RunAudio writes nothing to os.Stdout/os.Stderr.
	Log io.Writer

	// Clock is the time source for log timestamps; nil -> time.Now (the
	// injectable seam keeps log lines deterministic in tests).
	Clock func() time.Time

	// audioClientFactory builds the player; test seam (nil -> default).
	audioClientFactory func(ctx context.Context, l MPVLauncher, runtimeDir string) (audioClient, error)
}

// ErrNoAudioEngine is returned by RunAudio when neither mpv nor ffplay is
// available. Audio is the whole point of this subcommand, so (unlike the old
// combined wrapper which degraded to "play it yourself") this is a hard,
// non-nil error and the process exits non-zero — the message is also logged.
var ErrNoAudioEngine = errors.New("client: no local audio engine (install mpv or ffmpeg/ffplay)")

// RunAudio is the headless local-audio companion entry point. It:
//
//  1. resolves a structured logger over opts.Log (the ONLY output sink);
//  2. auto-selects the engine — mpv (richer: IPC retarget, gapless) when
//     present, else ffplay (ships with ffmpeg) when present, else returns
//     ErrNoAudioEngine after logging it (audio is the whole point here);
//  3. starts the MountPoller + a retarget loop so the local player follows the
//     room's mount URL as soon as the host starts a track and on every change;
//  4. blocks until ctx is done (SIGINT/SIGTERM wired by the caller);
//  5. on shutdown stops+reaps the player and joins the poller goroutines —
//     no orphan process, goroutine or FD (the leak-free pattern from Run).
//
// It NEVER constructs/calls a Runner or ssh (no such field exists) and never
// touches os.Stdout/os.Stderr. The single startup/exit terminal lines are the
// caller's (cmd/musicsync) responsibility, not this library's.
func RunAudio(ctx context.Context, opts AudioOptions) error {
	logw := opts.Log
	if logw == nil {
		// Defensive AND load-bearing: a missing sink would make failures
		// invisible while the run continued unbounded — exactly the regression
		// this fix targets. Refuse here (first statement, before any ctx read /
		// goroutine / engine) rather than fall back to a terminal stream
		// (RunAudio must never write os.Stdout/os.Stderr). This must-be-fast
		// behavior is pinned by TestRunAudioNilLogReturnsImmediately so a future
		// regression fails in <1s instead of hanging to the test timeout.
		return errors.New("client: RunAudio requires a Log writer")
	}
	if opts.AudioBaseURL == "" {
		return errors.New("client: RunAudio requires AudioBaseURL")
	}
	if opts.RoomCode == "" {
		return errors.New("client: RunAudio requires RoomCode")
	}

	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	// Structured-ish, deterministic-for-tests text logger over the injected
	// writer. ReplaceAttr pins the time attr to the injected clock (RFC3339,
	// UTC) so tests with a fixed clock get byte-stable lines; production gets
	// real timestamps. slog is stdlib (no new dep).
	logger := slog.New(slog.NewTextHandler(logw, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{Key: slog.TimeKey, Value: slog.StringValue(clock().UTC().Format(time.RFC3339))}
			}
			return a
		},
	}))

	launcher := opts.Launcher
	if launcher == nil {
		launcher = realMPVLauncher{}
	}
	ffLauncher := opts.FFplayLauncher
	if ffLauncher == nil {
		ffLauncher = realFFplayLauncher{}
	}

	// childCtx unwinds the poller + player deterministically on shutdown.
	childCtx, cancelChildren := context.WithCancel(ctx)
	defer cancelChildren()

	var wg sync.WaitGroup
	var player audioClient
	var ownedRuntimeDir string
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			cancelChildren()
			if player != nil {
				_ = player.Close()
			}
			wg.Wait()
			if ownedRuntimeDir != "" {
				_ = os.RemoveAll(ownedRuntimeDir)
			}
		})
	}
	defer cleanup()

	// --- Engine selection (deterministic; mpv preferred) ----------------
	var engine string
	switch {
	case launcher.Available():
		engine = "mpv"
		runtimeDir := opts.RuntimeDir
		if runtimeDir == "" {
			d, mkErr := os.MkdirTemp("", "musicsync-audio-")
			if mkErr != nil {
				logger.Error("cannot create runtime dir for mpv IPC socket", "err", mkErr)
				return fmt.Errorf("client: create runtime dir: %w", mkErr)
			}
			runtimeDir = d
			ownedRuntimeDir = d
		}
		factory := opts.audioClientFactory
		if factory == nil {
			factory = func(ctx context.Context, l MPVLauncher, rd string) (audioClient, error) {
				return NewLocalPlayer(ctx, l, rd)
			}
		}
		lp, lerr := factory(childCtx, launcher, runtimeDir)
		if lerr != nil {
			logger.Error("mpv selected but failed to start", "err", lerr)
			return fmt.Errorf("client: start mpv player: %w", lerr)
		}
		player = lp
	case ffLauncher.Available():
		engine = "ffplay"
		factory := opts.audioClientFactory
		if factory == nil {
			factory = func(ctx context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return newFFplayPlayer(ctx, ffLauncher)
			}
		}
		lp, lerr := factory(childCtx, nil, "")
		if lerr != nil {
			logger.Error("ffplay selected but failed to start", "err", lerr)
			return fmt.Errorf("client: start ffplay player: %w", lerr)
		}
		player = lp
	default:
		// Audio is the entire purpose of this companion: no engine is a hard
		// error (logged) and a non-zero exit, NOT a silent degrade.
		logger.Error("no local audio engine available; install mpv (preferred) or ffmpeg/ffplay")
		return ErrNoAudioEngine
	}

	logger.Info("audio companion started",
		"room", opts.RoomCode,
		"base", opts.AudioBaseURL,
		"engine", engine,
	)

	// --- Mount poller + retarget loop (no terminal writes) --------------
	updates := make(chan MountUpdate, 1)
	perrs := make(chan error, 1)
	poller := &MountPoller{
		BaseURL:  opts.AudioBaseURL,
		RoomCode: opts.RoomCode,
		Interval: opts.PollInterval,
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = poller.Run(childCtx, updates, perrs)
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-childCtx.Done():
				return
			case u := <-updates:
				logger.Info("mount discovered", "url", u.URL, "engine", engine)
				rctx, rcancel := context.WithTimeout(childCtx, 5*time.Second)
				if rerr := player.Retarget(rctx, u.URL); rerr != nil {
					logger.Error("retarget failed", "engine", engine, "url", u.URL, "err", rerr)
				} else {
					logger.Info("retargeted", "engine", engine, "url", u.URL)
				}
				rcancel()
			case e := <-perrs:
				// Advisory: the poller keeps retrying on its own. Logging this
				// (not the terminal) is exactly what makes a stuck/inactive
				// room visible & debuggable.
				logger.Warn("mount discovery error (retrying)", "err", e)
			}
		}
	}()

	// --- Block until shutdown -------------------------------------------
	<-ctx.Done()
	logger.Info("shutting down", "reason", ctx.Err())
	cleanup()
	logger.Info("audio companion stopped")
	return nil
}
