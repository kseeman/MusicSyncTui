package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Options configures a Run of the musicsync wrapper.
type Options struct {
	// SSH is the (pure) ssh command description to the musicsyncd TUI.
	SSH SSHCommand
	// AudioBaseURL is the server's audio HTTP base for mount discovery, e.g.
	// "http://music.example.com:8000". Empty disables local audio (the SSH
	// TUI still runs and shows the URL/QR itself).
	AudioBaseURL string
	// RoomCode, when non-empty, starts mount polling + local mpv immediately.
	// Empty means "no auto-audio" (see the room-detection UX note in doc.go):
	// the SSH TUI still shows the stream URL + ASCII QR to play manually.
	RoomCode string
	// PollInterval overrides the mount poll period (default 2s).
	PollInterval time.Duration

	// Runner runs ssh (default ExecRunner; tests inject a fake).
	Runner Runner
	// Launcher launches local mpv (default real mpv; tests inject a fake).
	Launcher MPVLauncher
	// FFplayLauncher launches local ffplay, the fallback local-audio engine
	// auto-selected when mpv is absent (default real ffplay; tests inject a
	// fake). ffplay ships with ffmpeg, so it is present on many hosts that
	// lack mpv.
	FFplayLauncher ffplayLauncher
	// RuntimeDir holds the local mpv IPC socket (default os.MkdirTemp).
	RuntimeDir string

	// Stdout/Stderr for user-facing guidance (default os.Stdout/os.Stderr).
	Stdout io.Writer
	Stderr io.Writer

	// audioClientFactory builds the LocalPlayer; test seam (nil -> default).
	audioClientFactory func(ctx context.Context, l MPVLauncher, runtimeDir string) (audioClient, error)
}

// audioClient is the orchestrator's view of the local player (test seam).
type audioClient interface {
	Retarget(ctx context.Context, url string) error
	Close() error
}

// Run is the wrapper's entry point. It:
//
//  1. (if RoomCode+AudioBaseURL set and mpv present) launches local mpv and a
//     background mount poller that retargets mpv whenever the room's mount URL
//     (re)appears or changes;
//  2. runs the interactive SSH TUI in the foreground;
//  3. on SSH exit / ctx cancel (Ctrl-C), cancels the poller, stops & reaps
//     local mpv, removes the socket, and returns — no orphan process,
//     goroutine or FD.
//
// mpv absence is non-fatal: a clear actionable message is printed and the SSH
// TUI runs WITHOUT local audio. The SSH session lifetime drives everything:
// when ssh exits, the wrapper exits.
func Run(ctx context.Context, opts Options) error {
	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.Stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	launcher := opts.Launcher
	if launcher == nil {
		launcher = realMPVLauncher{}
	}
	ffLauncher := opts.FFplayLauncher
	if ffLauncher == nil {
		ffLauncher = realFFplayLauncher{}
	}

	sshArgs, err := opts.SSH.Args()
	if err != nil {
		return err
	}

	// childCtx ties the audio side to the SSH session: cancelling it on ssh
	// exit unwinds the poller and local mpv deterministically.
	childCtx, cancelChildren := context.WithCancel(ctx)
	defer cancelChildren()

	var wg sync.WaitGroup
	var player audioClient
	// ownedRuntimeDir is the temp dir WE created (via MkdirTemp) and therefore
	// own; a caller-supplied opts.RuntimeDir is never removed. It is removed by
	// cleanup() AFTER player.Close() so the mpv IPC socket dir outlives mpv in
	// every path (normal and panic).
	var ownedRuntimeDir string
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			cancelChildren() // stop the poller
			if player != nil {
				_ = player.Close() // reap mpv, close IPC, remove socket
			}
			wg.Wait() // join the poller goroutine (no leak)
			if ownedRuntimeDir != "" {
				// After mpv is reaped: remove the socket/runtime dir. A
				// missing dir is not an error (RemoveAll returns nil), and the
				// sync.Once guard guarantees this runs at most once (no
				// double-remove) regardless of normal-vs-panic unwind order.
				_ = os.RemoveAll(ownedRuntimeDir)
			}
		})
	}
	defer cleanup()

	// wireAudio attaches lp to the mount poller: it spawns the poller +
	// retarget loop (joined by wg via cleanup) so the local player follows the
	// room's mount URL. engine names the player for diagnostics. Shared by the
	// mpv and ffplay paths so both are fed from the SAME MountPoller.
	wireAudio := func(lp audioClient, engine string) {
		player = lp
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
					rctx, rcancel := context.WithTimeout(childCtx, 5*time.Second)
					if rerr := player.Retarget(rctx, u.URL); rerr != nil {
						fmt.Fprintf(errOut, "musicsync: retarget local %s: %v\n", engine, rerr)
					}
					rcancel()
				case e := <-perrs:
					// Advisory: poller keeps retrying on its own.
					fmt.Fprintf(errOut, "musicsync: mount discovery: %v\n", e)
				}
			}
		}()
		// Single, engine-tagged "armed" line, intentionally identical in shape
		// for every engine (mpv and ffplay) so the message is self-describing
		// and the per-engine output is deterministic: exactly ONE armed line on
		// stdout naming the engine. The ONLY extra advisory is the distinct
		// "mpv not found; using ffplay" note on stderr emitted by the ffplay
		// fallback branch before this; the both-absent path emits no armed line
		// at all (graceful guidance instead). No duplicate/empty lines.
		fmt.Fprintf(out, "musicsync: local audio armed (%s); following room %q at %s\n",
			engine, opts.RoomCode, opts.AudioBaseURL)
	}

	// --- Optional local audio ------------------------------------------
	// Auto-select the local-audio engine: mpv (richer: IPC retarget, gapless)
	// when present; else ffplay (ships with ffmpeg) when present; else degrade
	// to the graceful "play it yourself" guidance. Selection is deterministic
	// and testable via the injected launchers + audioClientFactory seam.
	autoAudio := opts.AudioBaseURL != "" && opts.RoomCode != ""
	switch {
	case !autoAudio:
		if opts.AudioBaseURL == "" || opts.RoomCode == "" {
			fmt.Fprintln(out, "musicsync: local auto-audio disabled (need both server audio URL and --room);")
			fmt.Fprintln(out, "           the SSH TUI still works and shows the stream URL + QR to play manually.")
		}
	case launcher.Available():
		// Preferred path: local mpv (IPC retarget, gapless). Unchanged.
		runtimeDir := opts.RuntimeDir
		if runtimeDir == "" {
			d, mkErr := os.MkdirTemp("", "musicsync-client-")
			if mkErr != nil {
				fmt.Fprintf(errOut, "musicsync: cannot create runtime dir (%v); continuing without local audio.\n", mkErr)
			} else {
				runtimeDir = d
				// We own this dir; cleanup() removes it AFTER player.Close()
				// (mpv reaped), in both the normal and panic-unwind paths.
				ownedRuntimeDir = d
			}
		}
		if runtimeDir != "" {
			factory := opts.audioClientFactory
			if factory == nil {
				factory = func(ctx context.Context, l MPVLauncher, rd string) (audioClient, error) {
					return NewLocalPlayer(ctx, l, rd)
				}
			}
			lp, lerr := factory(childCtx, launcher, runtimeDir)
			if lerr != nil {
				if errors.Is(lerr, ErrMPVNotFound) {
					fmt.Fprintln(errOut, "musicsync: local audio unavailable: install mpv to auto-play the room here.")
				} else {
					fmt.Fprintf(errOut, "musicsync: local audio failed to start (%v); SSH TUI continues without it.\n", lerr)
				}
			} else {
				wireAudio(lp, "mpv")
			}
		}
	case ffLauncher.Available():
		// Fallback path: ffplay (ships with ffmpeg). No IPC socket, so the
		// player respawns on a room switch; one continuous stream per room.
		fmt.Fprintln(errOut, "musicsync: mpv not found; using ffplay for local audio")
		// Reuse the audioClientFactory seam so tests inject a recorder; the
		// default builds an ffplay-backed audioClient. The mpv-shaped factory
		// args (MPVLauncher, runtimeDir) are unused by ffplay, so we pass an
		// explicit nil MPVLauncher (not the live mpv launcher) and an empty
		// runtimeDir to make the no-mpv contract unambiguous at the call site.
		factory := opts.audioClientFactory
		if factory == nil {
			factory = func(ctx context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return newFFplayPlayer(ctx, ffLauncher)
			}
		}
		lp, lerr := factory(childCtx, nil, "")
		if lerr != nil {
			if errors.Is(lerr, ErrFFplayNotFound) {
				fmt.Fprintln(errOut, "musicsync: local audio unavailable: install mpv or ffmpeg to auto-play the room here.")
			} else {
				fmt.Fprintf(errOut, "musicsync: local audio failed to start (%v); SSH TUI continues without it.\n", lerr)
			}
		} else {
			wireAudio(lp, "ffplay")
		}
	default:
		// Neither mpv nor ffplay: actionable message, keep going WITHOUT
		// local audio (the SSH TUI still shows the stream URL/QR).
		fmt.Fprintln(errOut, "musicsync: local audio unavailable: install mpv to auto-play the room here.")
		fmt.Fprintln(errOut, "           The SSH TUI still works and shows the stream URL/QR to play in any player.")
	}

	// --- Foreground: the interactive SSH TUI ----------------------------
	// Its lifetime IS the wrapper's lifetime. When it returns (user quit,
	// disconnect, Ctrl-C propagated, or ctx cancelled) we tear everything
	// down via the deferred cleanup.
	runErr := runner.Run(ctx, Program, sshArgs)

	cleanup()

	// A non-zero ssh exit is normal (e.g. the user quit the TUI); only a
	// genuine spawn failure is worth surfacing as our error.
	if runErr != nil {
		return fmt.Errorf("ssh session ended: %w", runErr)
	}
	return nil
}
