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

	// --- Optional local audio ------------------------------------------
	autoAudio := opts.AudioBaseURL != "" && opts.RoomCode != ""
	switch {
	case !autoAudio:
		if opts.AudioBaseURL == "" || opts.RoomCode == "" {
			fmt.Fprintln(out, "musicsync: local auto-audio disabled (need both server audio URL and --room);")
			fmt.Fprintln(out, "           the SSH TUI still works and shows the stream URL + QR to play manually.")
		}
	case !launcher.Available():
		// mpv ABSENT: actionable message, keep going WITHOUT local audio.
		fmt.Fprintln(errOut, "musicsync: local audio unavailable: install mpv to auto-play the room here.")
		fmt.Fprintln(errOut, "           The SSH TUI still works and shows the stream URL/QR to play in any player.")
	default:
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
								fmt.Fprintf(errOut, "musicsync: retarget local mpv: %v\n", rerr)
							}
							rcancel()
						case e := <-perrs:
							// Advisory: poller keeps retrying on its own.
							fmt.Fprintf(errOut, "musicsync: mount discovery: %v\n", e)
						}
					}
				}()
				fmt.Fprintf(out, "musicsync: local audio armed; following room %q at %s\n",
					opts.RoomCode, opts.AudioBaseURL)
			}
		}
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
