// Command musicsync is the recommended-UX local client wrapper (milestone M5).
//
// It (1) launches the interactive SSH TUI to musicsyncd and (2) drives a LOCAL
// mpv pointed at the room's audio mount, retargeting whenever the room/track
// changes, degrading gracefully when mpv is absent.
//
// Usage:
//
//	musicsync [flags] <host>
//
// Auto local audio requires `--room <code>` (see internal/client/doc.go for
// why cross-process room detection is intentionally not attempted): with it,
// the wrapper polls the server's read-only mount endpoint and points local mpv
// at the stream as soon as the host starts a track. Without it, the SSH TUI
// still launches and shows the stream URL + ASCII QR to play manually.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/client"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "musicsync: %v\n", err)
		os.Exit(1)
	}
}

func run(argv []string) error {
	fs := flag.NewFlagSet("musicsync", flag.ContinueOnError)
	var (
		sshPort  = fs.Int("p", 23234, "SSH port of the musicsyncd server")
		sshUser  = fs.String("user", "", "SSH login user (default: ssh's own default)")
		identity = fs.String("i", "", "SSH identity file")
		room     = fs.String("room", "", "room code to auto-follow for local audio (required for auto-audio)")
		audioURL = fs.String("audio-url", "", "server audio base URL for mount discovery, e.g. http://host:8000 (default: http://<host>:8000)")
		noAudio  = fs.Bool("no-audio", false, "never start local mpv (TUI only; rely on the TUI's URL/QR)")
	)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: musicsync [flags] <host>\n\nFlags:\n")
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

	audioBase := resolveAudioBase(*audioURL, host, *room, *noAudio)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return client.Run(ctx, client.Options{
		SSH:          client.NewSSHCommand(host, *sshPort, *sshUser, *identity),
		AudioBaseURL: audioBase,
		RoomCode:     *room,
		PollInterval: 2 * time.Second,
	})
}

// resolveAudioBase derives the audio mount-discovery base URL. It is empty
// (local audio disabled) when --no-audio is set, no --room was given, or no
// explicit URL is configured and there is nothing to default from. An explicit
// --audio-url always wins; otherwise it defaults to the SSH host on the
// conventional audio port (8000).
func resolveAudioBase(explicit, host, room string, noAudio bool) string {
	if noAudio {
		return ""
	}
	if explicit != "" {
		return explicit
	}
	if room == "" {
		return ""
	}
	return "http://" + bareHost(host) + ":8000"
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
