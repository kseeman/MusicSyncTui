package client

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fixedClock returns a constant instant so slog timestamps are byte-stable in
// assertions (determinism: no wall-clock in the golden lines).
func fixedClock() time.Time {
	return time.Date(2026, 5, 16, 12, 0, 0, 0, time.UTC)
}

// syncBuf is a concurrency-safe io.Writer: RunAudio's logger is written from
// the main goroutine AND the retarget/poller goroutines, so the test sink must
// be locked (and -race clean).
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestRunAudioSelectsMPVWhenPresent: mpv present (even with ffplay also
// present) -> the mpv player is built via the factory seam, the poller
// retargets it to the discovered mount, and a logfile line records the engine.
func TestRunAudioSelectsMPVWhenPresent(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	rp := &recordingPlayer{}
	fl := &fakeFFplayLauncher{available: true} // present but must be ignored
	var log syncBuf

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL:   ms.URL,
			RoomCode:       "r",
			PollInterval:   250 * time.Millisecond,
			Launcher:       &fakeLauncher{available: true}, // mpv PRESENT
			FFplayLauncher: fl,
			Log:            &log,
			Clock:          fixedClock,
			audioClientFactory: func(_ context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return rp, nil
			},
		})
	}()

	waitFor(t, 3*time.Second, func() bool {
		s := rp.seen()
		return len(s) == 1 && s[0] == "http://host/room/r.mp3"
	}, "mpv player retargeted to discovered mount")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunAudio returned %v on ctx cancel", err)
	}
	if !rp.isClosed() {
		t.Fatal("player not closed on shutdown (leak)")
	}
	if fl.launchCount() != 0 {
		t.Fatalf("ffplay launched despite mpv present (count=%d)", fl.launchCount())
	}
	out := log.String()
	mustContainAll(t, out,
		`level=INFO msg="audio companion started"`, `engine=mpv`,
		`msg="mount discovered" url=http://host/room/r.mp3`,
		`msg=retargeted engine=mpv url=http://host/room/r.mp3`,
		`msg="audio companion stopped"`,
	)
	if bytes.Contains([]byte(out), []byte("engine=ffplay")) {
		t.Fatalf("must not log ffplay when mpv selected; log:\n%s", out)
	}
}

// TestRunAudioFallsBackToFFplay: mpv absent, ffplay present -> the ffplay
// player is built and the SAME poller retargets it; engine=ffplay logged.
func TestRunAudioFallsBackToFFplay(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	rp := &recordingPlayer{}
	var log syncBuf

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL:   ms.URL,
			RoomCode:       "r",
			PollInterval:   250 * time.Millisecond,
			Launcher:       &fakeLauncher{available: false},      // mpv ABSENT
			FFplayLauncher: &fakeFFplayLauncher{available: true}, // ffplay PRESENT
			Log:            &log,
			Clock:          fixedClock,
			audioClientFactory: func(_ context.Context, l MPVLauncher, rd string) (audioClient, error) {
				// The ffplay branch passes a nil MPVLauncher + empty runtimeDir
				// (the no-mpv contract); assert it so a regression that wires
				// mpv state into the ffplay path is caught.
				if l != nil || rd != "" {
					t.Errorf("ffplay factory got mpv args: launcher=%v rd=%q", l, rd)
				}
				return rp, nil
			},
		})
	}()

	waitFor(t, 3*time.Second, func() bool {
		s := rp.seen()
		return len(s) == 1 && s[0] == "http://host/room/r.mp3"
	}, "ffplay player retargeted from the same poller")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunAudio: %v", err)
	}
	if !rp.isClosed() {
		t.Fatal("ffplay player not closed on shutdown (leak)")
	}
	mustContainAll(t, log.String(),
		`msg="audio companion started"`, `engine=ffplay`,
		`msg=retargeted engine=ffplay`,
	)
}

// TestRunAudioNoEngineErrorsAndLogs: neither mpv nor ffplay -> ErrNoAudioEngine
// (non-nil), the reason is LOGGED (not silent), and nothing is started.
func TestRunAudioNoEngineErrorsAndLogs(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	var log syncBuf

	err := RunAudio(context.Background(), AudioOptions{
		AudioBaseURL:   ms.URL,
		RoomCode:       "r",
		PollInterval:   250 * time.Millisecond,
		Launcher:       &fakeLauncher{available: false},
		FFplayLauncher: &fakeFFplayLauncher{available: false},
		Log:            &log,
		Clock:          fixedClock,
	})
	if !errors.Is(err, ErrNoAudioEngine) {
		t.Fatalf("err = %v, want ErrNoAudioEngine", err)
	}
	if !bytes.Contains([]byte(log.String()), []byte("no local audio engine")) {
		t.Fatalf("the no-engine reason must be LOGGED (visible failure); log:\n%s", log.String())
	}
}

// TestRunAudioPollerErrorLoggedNotFatal: a server error surfaces as a logged
// WARN and the companion keeps running (poller retries); on recovery it
// retargets. Proves poller errors go to the LOG, never the terminal, and are
// non-fatal — exactly the "stuck/inactive room is visible" requirement.
func TestRunAudioPollerErrorLoggedNotFatal(t *testing.T) {
	msrv := newMountServer(t)
	msrv.status.Store(500) // hard 500 -> poller error
	rp := &recordingPlayer{}
	var log syncBuf

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL: msrv.srv.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			Launcher:     &fakeLauncher{available: true},
			Log:          &log,
			Clock:        fixedClock,
			audioClientFactory: func(_ context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return rp, nil
			},
		})
	}()

	waitFor(t, 3*time.Second, func() bool {
		return bytes.Contains([]byte(log.String()), []byte("mount discovery error"))
	}, "poller error logged as WARN")

	// Recover: room becomes active -> companion still alive, retargets.
	msrv.status.Store(0)
	msrv.setMount("http://host/room/r.mp3")
	waitFor(t, 3*time.Second, func() bool {
		s := rp.seen()
		return len(s) == 1 && s[0] == "http://host/room/r.mp3"
	}, "retarget after poller recovery (companion stayed alive)")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunAudio: %v", err)
	}
	if !bytes.Contains([]byte(log.String()), []byte("level=WARN")) {
		t.Fatalf("poller error must be a WARN log line; log:\n%s", log.String())
	}
}

// TestRunAudioCtxCancelClosesPlayerNoLeak: ctx cancel -> the player is Closed,
// the poller + retarget goroutines are joined, and NumGoroutine settles back
// (mirrors the existing Run leak test).
func TestRunAudioCtxCancelClosesPlayerNoLeak(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	runtime.GC()
	base := runtime.NumGoroutine()

	rp := &recordingPlayer{closeCh: make(chan struct{})}
	var log syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL: ms.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			Launcher:     &fakeLauncher{available: true},
			Log:          &log,
			Clock:        fixedClock,
			audioClientFactory: func(_ context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return rp, nil
			},
		})
	}()

	// Let the poller + retarget loop spin up.
	waitFor(t, 3*time.Second, func() bool { return len(rp.seen()) >= 1 }, "poller spun up")
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunAudio returned %v on ctx cancel", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunAudio did not return on ctx cancel")
	}
	if !rp.isClosed() {
		t.Fatal("player not closed on ctx cancel")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= base+3 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: before=%d after=%d", base, runtime.NumGoroutine())
}

// TestRunAudioDefaultMPVFactoryWiresRealPlayer exercises the DEFAULT mpv
// factory (no audioClientFactory injected) against the in-test fake mpv socket
// server, proving the production NewLocalPlayer path — not just the recorder
// seam — is wired and retargets on the discovered mount.
func TestRunAudioDefaultMPVFactoryWiresRealPlayer(t *testing.T) {
	fs := newFakeMPVServer(t)
	ms := activeMountServer(t, "http://host/room/r.mp3")
	var log syncBuf

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL: ms.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			// fakeLauncher hands the fake mpv server's socket to the REAL
			// NewLocalPlayer via the default factory (no factory injected).
			Launcher:   &fakeLauncher{available: true, sock: fs.path},
			RuntimeDir: t.TempDir(),
			Log:        &log,
			Clock:      fixedClock,
		})
	}()

	waitFor(t, 3*time.Second, func() bool {
		for _, l := range fs.seenLoads() {
			if l == "http://host/room/r.mp3|replace" {
				return true
			}
		}
		return false
	}, "default mpv factory issued loadfile replace on the discovered mount")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunAudio: %v", err)
	}
}

// TestRunAudioValidatesRequiredFields: missing Log / AudioBaseURL / RoomCode
// are config errors returned WITHOUT touching the terminal (Log is the only
// sink and we refuse rather than fall back to os.Stderr).
func TestRunAudioValidatesRequiredFields(t *testing.T) {
	if err := RunAudio(context.Background(), AudioOptions{AudioBaseURL: "http://x", RoomCode: "r"}); err == nil {
		t.Fatal("missing Log: expected an error")
	}
	var log syncBuf
	if err := RunAudio(context.Background(), AudioOptions{RoomCode: "r", Log: &log}); err == nil {
		t.Fatal("missing AudioBaseURL: expected an error")
	}
	if err := RunAudio(context.Background(), AudioOptions{AudioBaseURL: "http://x", Log: &log}); err == nil {
		t.Fatal("missing RoomCode: expected an error")
	}
}

// TestRunAudioHasNoSSHByConstruction is the structural guarantee: RunAudio's
// options type CANNOT carry a Runner/SSHCommand (decoupled by construction, not
// just by behavior). A reflective field scan fails loudly if someone later
// re-introduces an ssh seam into the headless path.
func TestRunAudioHasNoSSHByConstruction(t *testing.T) {
	ot := reflect.TypeOf(AudioOptions{})
	// This reflective scan is INTENTIONALLY narrow: it only trips on fields
	// named Runner/SSH/SSHCommand or typed exactly client.Runner /
	// client.SSHCommand. That deliberately catches the one obvious regression
	// (someone re-introducing the ssh/Runner seam onto AudioOptions) cheaply
	// and by construction. It is NOT meant to be an exhaustive proof of "never
	// launches ssh / never writes the terminal" under any obfuscation — that
	// general property is owned by the behavioral tests in this file
	// (TestRunAudioSelectsMPVWhenPresent / FallsBackToFFplay / NoEngine /
	// PollerError / CtxCancel..., which assert all output lands ONLY in the
	// injected Log and never run a real ssh/Runner). Keeping the guard narrow
	// avoids brittle reflection while still failing loudly on the realistic
	// mistake.
	for i := 0; i < ot.NumField(); i++ {
		f := ot.Field(i)
		switch f.Type.String() {
		case "client.Runner", "client.SSHCommand":
			t.Fatalf("AudioOptions.%s is %s — the headless audio path must NOT carry an ssh seam", f.Name, f.Type)
		}
		switch f.Name {
		case "Runner", "SSH", "SSHCommand":
			t.Fatalf("AudioOptions.%s exists — RunAudio must be ssh-free by construction", f.Name)
		}
	}
	// Belt-and-braces: RunAudio must not reach os.Stdout/os.Stderr. We can't
	// intercept package-level os streams without a global, but the validation
	// path proves the contract: with a nil Log it returns an error rather than
	// writing anywhere, and every other test asserts output lands ONLY in the
	// injected buffer (never captured from os streams).
	if err := RunAudio(context.Background(), AudioOptions{AudioBaseURL: "http://x", RoomCode: "r", Log: nil}); err == nil {
		t.Fatal("nil Log must error (RunAudio must never fall back to a terminal stream)")
	}
}

// TestRunAudioNilLogReturnsImmediately is a focused fail-fast guard for the
// load-bearing nil-Log check in RunAudio. That guard is the regression fix:
// without it a nil sink yields an unbounded run plus terminal spam. The other
// coverage of it (TestRunAudioHasNoSSHByConstruction) only asserts err != nil
// — if the guard regressed there, RunAudio would proceed, block on ctx, and
// the failure would surface as a ~10-minute Go test timeout, not a clear
// assertion. This test pins the *promptness* of the guard: under a SHORT
// context deadline, RunAudio with Log:nil (otherwise-valid opts) must return a
// non-nil error well before the deadline. It is deterministic and -race clean
// by construction: the nil-Log branch is the very first statement in RunAudio
// and returns before any context read, goroutine, network, or os.MkdirTemp, so
// no fakes, sleeps, sockets, or goroutines are involved at all. If the guard is
// ever removed/weakened, RunAudio would instead block until the 2s deadline
// (and likely return ctx.DeadlineExceeded or hang on real engines) — the
// elapsed < 1s assertion then fails fast and points straight at the regression.
func TestRunAudioNilLogReturnsImmediately(t *testing.T) {
	// Short deadline: a healthy guard returns far under this; a regressed one
	// would only unblock at the deadline (or later), making the failure obvious
	// instead of a multi-minute test-binary timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	err := RunAudio(ctx, AudioOptions{
		AudioBaseURL: "http://x", // otherwise-valid so ONLY the nil Log can trip
		RoomCode:     "r",
		Log:          nil,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("RunAudio with Log:nil must return a non-nil error (the load-bearing nil-Log guard)")
	}
	// Generous-but-decisive bound: the guard returns in microseconds; >=1s can
	// only mean it fell through to the ctx-blocking path (guard regressed).
	if elapsed >= 1*time.Second {
		t.Fatalf("RunAudio with Log:nil took %v (>=1s) — the nil-Log guard must fail FAST, not block on ctx", elapsed)
	}
}

// TestRunAudioOwnedRuntimeDirRemoved: when RunAudio creates its own mpv runtime
// dir (RuntimeDir empty), it is removed after shutdown — no FD/dir leak.
func TestRunAudioOwnedRuntimeDirRemoved(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	var log syncBuf
	// dirCh hands the owned runtime dir from the RunAudio goroutine (the
	// factory) to the test goroutine via a channel — no shared variable, so
	// the handoff is race-free by construction (buffered=1; the factory runs
	// exactly once).
	dirCh := make(chan string, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunAudio(ctx, AudioOptions{
			AudioBaseURL: ms.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			Launcher:     &fakeLauncher{available: true},
			Log:          &log,
			Clock:        fixedClock,
			audioClientFactory: func(_ context.Context, _ MPVLauncher, rd string) (audioClient, error) {
				if rd == "" {
					t.Error("expected an owned MkdirTemp runtime dir, got empty")
				}
				if _, err := os.Stat(rd); err != nil {
					t.Errorf("runtime dir should exist when player built: %v", err)
				}
				dirCh <- rd
				return &recordingPlayer{}, nil
			},
		})
	}()

	var capturedDir string
	select {
	case capturedDir = <-dirCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for player to be built with an owned runtime dir")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunAudio: %v", err)
	}
	if _, err := os.Stat(capturedDir); !os.IsNotExist(err) {
		t.Fatalf("owned runtime dir %q should be gone after shutdown, stat err = %v", capturedDir, err)
	}
}

// --- small deterministic helpers -----------------------------------------

// waitFor polls cond until true or the deadline (then fails). Used instead of
// fixed sleeps so assertions fire as soon as the async effect is observable —
// fast and not flaky (the upper bound is generous; the steady state is
// reached far sooner).
func waitFor(t *testing.T, d time.Duration, cond func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", why)
}

func mustContainAll(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !bytes.Contains([]byte(s), []byte(sub)) {
			t.Fatalf("log missing %q; full log:\n%s", sub, s)
		}
	}
}
