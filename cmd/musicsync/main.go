// Command musicsync is the local-audio companion for musicsyncd.
//
// The recommended listening flow is DECOUPLED into two terminals:
//
//	terminal 1:  ssh -p 23234 <host>              # the pristine full-screen TUI
//	terminal 2:  musicsync audio --room <code> <host>   # headless local audio
//
// This binary deliberately does NOT wrap ssh. The TUI is just plain `ssh`
// (nothing else writes that terminal, so the Bubble Tea alt-screen stays
// pristine). `musicsync audio` is a headless companion: it auto-discovers the
// room's stream and plays it via mpv (preferred) or ffplay, writing essentially
// nothing to the terminal — exactly ONE startup line and ONE exit line to
// stderr; ALL other diagnostics (engine, mount discovery, retargets, errors)
// go to a LOGFILE so failures are visible and debuggable.
//
// Usage:
//
//	musicsync audio --room <code> [flags] <host>
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/client"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "musicsync: %v\n", err)
		os.Exit(1)
	}
}

// usage prints the top-level help, making the decoupled flow explicit: the TUI
// is plain ssh; audio is this companion in another terminal.
func usage(w io.Writer) {
	fmt.Fprint(w, `musicsync — local-audio companion for musicsyncd

The TUI and local audio are DECOUPLED, run them in two terminals:

  terminal 1:  ssh -p 23234 <host>
               the pristine full-screen TUI (this binary does NOT wrap ssh)

  terminal 2:  musicsync audio --room <code> <host>
               headless local audio; logs to a file, not your terminal

Subcommands:
  audio   play a room's audio stream locally (see: musicsync audio -h)
`)
}

// run dispatches subcommands. errOut is the single terminal stream this binary
// is allowed to touch (the audio engine's diagnostics go to a logfile, never
// here). It is a parameter purely for testability.
func run(argv []string, errOut io.Writer) error {
	if len(argv) == 0 {
		usage(errOut)
		return fmt.Errorf("a subcommand is required (try: musicsync audio --room <code> <host>)")
	}
	switch argv[0] {
	case "audio":
		return runAudio(argv[1:], errOut)
	case "-h", "--help", "help":
		usage(errOut)
		return nil
	default:
		usage(errOut)
		return fmt.Errorf("unknown subcommand %q (try: musicsync audio --room <code> <host>)", argv[0])
	}
}

// runAudio parses the `audio` subcommand and runs the headless companion. It
// opens/creates the logfile, prints exactly ONE stderr startup line and ONE
// stderr exit line, and routes ALL engine diagnostics to the logfile.
func runAudio(argv []string, errOut io.Writer) error {
	fs := flag.NewFlagSet("musicsync audio", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var (
		sshPort  = fs.Int("p", 23234, "SSH port of the musicsyncd server (used only to derive the default audio URL)")
		room     = fs.String("room", "", "room code to follow for local audio (REQUIRED)")
		audioURL = fs.String("audio-url", "", "server audio base URL for mount discovery (default: http://<host>:8000)")
		logPath  = fs.String("log", "", "diagnostics log file (default: <user-cache>/musicsync/audio.log)")
		poll     = fs.Duration("poll", 2*time.Second, "mount discovery poll interval")
	)
	_ = sshPort // accepted for symmetry with the TUI; the audio URL defaults off the bare host
	fs.Usage = func() {
		fmt.Fprint(errOut, `Usage: musicsync audio --room <code> [flags] <host>

Plays a room's audio stream locally (mpv preferred, else ffplay). Writes only
this one startup line and one exit line to the terminal; all other diagnostics
go to the log file. The TUI is separate — run `+"`ssh -p 23234 <host>`"+` in another
terminal.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return fmt.Errorf("exactly one <host> argument is required")
	}
	host := fs.Arg(0)
	if *room == "" {
		fs.Usage()
		return fmt.Errorf("--room <code> is required for the audio companion")
	}

	audioBase := *audioURL
	if audioBase == "" {
		audioBase = "http://" + bareHost(host) + ":8000"
	}

	resolvedLog := *logPath
	if resolvedLog == "" {
		p, err := defaultLogPath()
		if err != nil {
			return fmt.Errorf("resolve default log path: %w", err)
		}
		resolvedLog = p
	}
	// Create the parent dir (0700 — it may contain diagnostics) and truncate
	// the log on start so each run is self-contained and bounded.
	if err := os.MkdirAll(filepath.Dir(resolvedLog), 0o700); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	logf, err := os.OpenFile(resolvedLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", resolvedLog, err)
	}
	defer logf.Close()

	// The ONLY startup line on the terminal. Everything else -> logfile.
	fmt.Fprintf(errOut, "musicsync: audio companion -> logging to %s (room %s, %s); Ctrl-C to stop\n",
		resolvedLog, *room, host)

	runErr := runAudioCompanion(client.AudioOptions{
		AudioBaseURL: audioBase,
		RoomCode:     *room,
		PollInterval: *poll,
		Log:          logf,
	})

	// The ONLY exit line on the terminal.
	fmt.Fprintln(errOut, "musicsync: audio companion stopped")
	return runErr
}

// runAudioCompanion wires SIGINT/SIGTERM to a cancellable context and runs the
// headless companion. It is a package var purely as a test seam: tests replace
// it to drive the full runAudio happy path (logfile creation, the single
// startup/exit lines, option wiring) deterministically WITHOUT depending on a
// host mpv/ffplay or delivering real OS signals. Production is unchanged.
var runAudioCompanion = func(opts client.AudioOptions) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return client.RunAudio(ctx, opts)
}

// defaultLogPath returns <user-cache>/musicsync/audio.log.
func defaultLogPath() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "musicsync", "audio.log"), nil
}

// bareHost strips a leading "user@" and a trailing ":port" from a destination
// so the default audio URL targets the right host.
func bareHost(dest string) string {
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		dest = dest[i+1:]
	}
	if i := strings.LastIndex(dest, ":"); i >= 0 && !strings.Contains(dest[i+1:], "]") {
		dest = dest[:i]
	}
	return strings.Trim(dest, "[]")
}
