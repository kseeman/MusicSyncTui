package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kseeman/MusicSyncTui/internal/client"
)

// withStubCompanion swaps runAudioCompanion for the duration of a test so the
// full runAudio happy path (logfile open/truncate, the single startup/exit
// lines, option wiring) is exercised deterministically WITHOUT a host
// mpv/ffplay or real OS signals. It restores the production seam on cleanup.
func withStubCompanion(t *testing.T, fn func(client.AudioOptions) error) {
	t.Helper()
	orig := runAudioCompanion
	runAudioCompanion = fn
	t.Cleanup(func() { runAudioCompanion = orig })
}

func TestBareHost(t *testing.T) {
	cases := []struct{ in, want string }{
		{"music.example.com", "music.example.com"},
		{"user@music.example.com", "music.example.com"},
		{"music.example.com:2222", "music.example.com"},
		{"alice@host:2222", "host"},
		{"host", "host"},
	}
	for _, tc := range cases {
		if got := bareHost(tc.in); got != tc.want {
			t.Errorf("bareHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestRunNoSubcommandUsage: no args -> error AND usage that names `ssh` for the
// TUI (the decoupled flow must be discoverable from the error path).
func TestRunNoSubcommandUsage(t *testing.T) {
	var errb bytes.Buffer
	err := run(nil, &errb)
	if err == nil {
		t.Fatal("no subcommand: expected an error")
	}
	out := errb.String()
	if !strings.Contains(out, "ssh -p 23234") {
		t.Fatalf("usage must point at plain ssh for the TUI; got:\n%s", out)
	}
	if !strings.Contains(out, "musicsync audio") {
		t.Fatalf("usage must mention the audio subcommand; got:\n%s", out)
	}
}

// TestRunUnknownSubcommand: an unknown subcommand errors and prints the same
// ssh-mentioning usage.
func TestRunUnknownSubcommand(t *testing.T) {
	var errb bytes.Buffer
	err := run([]string{"bogus"}, &errb)
	if err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("err = %v, want unknown-subcommand error", err)
	}
	if !strings.Contains(errb.String(), "ssh -p 23234") {
		t.Fatalf("unknown-subcommand usage must point at plain ssh; got:\n%s", errb.String())
	}
}

// TestRunHelpSubcommand: `help` prints usage and does NOT error.
func TestRunHelpSubcommand(t *testing.T) {
	var errb bytes.Buffer
	if err := run([]string{"help"}, &errb); err != nil {
		t.Fatalf("help: unexpected error %v", err)
	}
	if !strings.Contains(errb.String(), "musicsync audio") {
		t.Fatalf("help must show the audio subcommand; got:\n%s", errb.String())
	}
}

// TestAudioMissingRoom: `audio` without --room errors (audio is pointless
// without a room) and prints subcommand usage.
func TestAudioMissingRoom(t *testing.T) {
	var errb bytes.Buffer
	err := run([]string{"audio", "music.example.com"}, &errb)
	if err == nil || !strings.Contains(err.Error(), "--room") {
		t.Fatalf("err = %v, want a missing --room error", err)
	}
	if !strings.Contains(errb.String(), "Usage: musicsync audio") {
		t.Fatalf("expected the audio subcommand usage; got:\n%s", errb.String())
	}
}

// TestAudioMissingHost: `audio --room x` with no host errors before doing
// anything (no logfile, no engine).
func TestAudioMissingHost(t *testing.T) {
	var errb bytes.Buffer
	err := run([]string{"audio", "--room", "jazz"}, &errb)
	if err == nil || !strings.Contains(err.Error(), "<host>") {
		t.Fatalf("err = %v, want a missing-host error", err)
	}
}

// TestAudioBadFlag: an unknown flag is a parse error (flag.ContinueOnError),
// surfaced — not a panic, not os.Exit.
func TestAudioBadFlag(t *testing.T) {
	var errb bytes.Buffer
	if err := run([]string{"audio", "-bogusflag", "host"}, &errb); err == nil {
		t.Fatal("bad flag: expected a parse error")
	}
}

// TestDefaultLogPathUnderUserCache: with HOME/XDG sandboxed, the default log
// path is <user-cache>/musicsync/audio.log.
func TestDefaultLogPathUnderUserCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache) // belt-and-braces for non-XDG platforms

	got, err := defaultLogPath()
	if err != nil {
		t.Fatalf("defaultLogPath: %v", err)
	}
	want := filepath.Join(cache, "musicsync", "audio.log")
	if got != want {
		t.Fatalf("defaultLogPath = %q, want %q", got, want)
	}
}

// TestAudioHappyPathExplicitLog drives the FULL runAudio happy path
// deterministically via the runAudioCompanion seam (no host mpv/ffplay, no real
// signals): it must create the nested --log parent dir 0700, create+truncate
// the logfile, hand client.RunAudio the resolved options (audio base defaulted
// off the bare host, room, poll), and print EXACTLY one startup line + one exit
// line to the terminal. The stub also writes a diagnostic to the injected Log
// to prove diagnostics land in the FILE, never the terminal.
func TestAudioHappyPathExplicitLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "nested", "deep", "audio.log")

	var gotOpts client.AudioOptions
	withStubCompanion(t, func(o client.AudioOptions) error {
		gotOpts = o
		// Prove the companion's diagnostics go to the injected Log (the file),
		// not the terminal.
		_, _ = o.Log.Write([]byte("DIAG: engine selected\n"))
		return nil
	})

	var errb bytes.Buffer
	err := run([]string{
		"audio",
		"--room", "jazz",
		"--poll", "750ms",
		"--log", logPath,
		"user@music.example.com:2222",
	}, &errb)
	if err != nil {
		t.Fatalf("runAudio happy path returned error: %v", err)
	}

	// Options wiring: default audio base derived from the BARE host, room +
	// poll honored, Log is non-nil (the open logfile).
	if gotOpts.AudioBaseURL != "http://music.example.com:8000" {
		t.Fatalf("AudioBaseURL = %q, want default off the bare host", gotOpts.AudioBaseURL)
	}
	if gotOpts.RoomCode != "jazz" {
		t.Fatalf("RoomCode = %q, want jazz", gotOpts.RoomCode)
	}
	if gotOpts.PollInterval.String() != "750ms" {
		t.Fatalf("PollInterval = %v, want 750ms", gotOpts.PollInterval)
	}
	if gotOpts.Log == nil {
		t.Fatal("Log not wired (companion would have no diagnostics sink)")
	}

	// Filesystem: nested parent dir created 0700, logfile created + holding the
	// stub's diagnostic.
	di, statErr := os.Stat(filepath.Dir(logPath))
	if statErr != nil {
		t.Fatalf("log parent dir not created: %v", statErr)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Fatalf("log parent dir perm = %o, want 0700", perm)
	}
	body, rdErr := os.ReadFile(logPath)
	if rdErr != nil {
		t.Fatalf("logfile not created/truncated: %v", rdErr)
	}
	if !strings.Contains(string(body), "DIAG: engine selected") {
		t.Fatalf("companion diagnostics must land in the logfile; got:\n%s", body)
	}

	// Terminal: EXACTLY one startup line + one exit line, nothing else, and the
	// diagnostic must NOT have leaked to the terminal.
	term := errb.String()
	if n := strings.Count(term, "audio companion -> logging to "+logPath); n != 1 {
		t.Fatalf("startup line count = %d, want exactly 1; term:\n%s", n, term)
	}
	if !strings.Contains(term, "(room jazz, user@music.example.com:2222)") {
		t.Fatalf("startup line must name room + host; term:\n%s", term)
	}
	if n := strings.Count(term, "audio companion stopped"); n != 1 {
		t.Fatalf("exit line count = %d, want exactly 1; term:\n%s", n, term)
	}
	if strings.Contains(term, "DIAG:") {
		t.Fatalf("diagnostic leaked to the terminal (must be logfile-only); term:\n%s", term)
	}
}

// TestAudioHappyPathDefaultLogPath: with no --log, runAudio resolves the
// sandboxed default <user-cache>/musicsync/audio.log, auto-creating its parent,
// and an explicit --audio-url overrides the host-derived default. Driven via
// the seam so it is engine/signal-independent and deterministic.
func TestAudioHappyPathDefaultLogPath(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache) // belt-and-braces for non-XDG platforms

	var gotOpts client.AudioOptions
	withStubCompanion(t, func(o client.AudioOptions) error {
		gotOpts = o
		return nil
	})

	var errb bytes.Buffer
	if err := run([]string{
		"audio",
		"--room", "r",
		"--audio-url", "http://override:9000",
		"host.example",
	}, &errb); err != nil {
		t.Fatalf("runAudio: %v", err)
	}

	want := filepath.Join(cache, "musicsync", "audio.log")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("default logfile %q not created: %v", want, err)
	}
	if !strings.Contains(errb.String(), "logging to "+want) {
		t.Fatalf("startup line must name the default log path; term:\n%s", errb.String())
	}
	if gotOpts.AudioBaseURL != "http://override:9000" {
		t.Fatalf("explicit --audio-url must win; got %q", gotOpts.AudioBaseURL)
	}
}

// TestAudioCompanionErrorSurfaced: a non-nil error from the companion (e.g.
// ErrNoAudioEngine in production) is returned by runAudio AND the single exit
// line is still printed (clean lifecycle on the error path too).
func TestAudioCompanionErrorSurfaced(t *testing.T) {
	withStubCompanion(t, func(o client.AudioOptions) error {
		return client.ErrNoAudioEngine
	})
	var errb bytes.Buffer
	err := run([]string{"audio", "--room", "r", "--log",
		filepath.Join(t.TempDir(), "a.log"), "h"}, &errb)
	if err == nil {
		t.Fatal("expected the companion error to surface from runAudio")
	}
	if !strings.Contains(errb.String(), "audio companion stopped") {
		t.Fatalf("exit line must print even on the error path; term:\n%s", errb.String())
	}
}
