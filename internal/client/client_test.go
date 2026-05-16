package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fakeRunner records the ssh argv and returns a scripted result WITHOUT ever
// spawning ssh. It optionally blocks until released so tests can drive the
// concurrent SSH-TUI + audio lifecycle deterministically.
type fakeRunner struct {
	mu       sync.Mutex
	program  string
	args     []string
	called   bool
	release  chan struct{} // if non-nil, Run blocks until closed or ctx done
	runErr   error
	ctxEnded bool
}

func (f *fakeRunner) Run(ctx context.Context, program string, args []string) error {
	f.mu.Lock()
	f.program = program
	f.args = append([]string(nil), args...)
	f.called = true
	rel := f.release
	f.mu.Unlock()
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			f.mu.Lock()
			f.ctxEnded = true
			f.mu.Unlock()
			return ctx.Err()
		}
	}
	return f.runErr
}

func (f *fakeRunner) snapshot() (string, []string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.program, append([]string(nil), f.args...), f.called
}

// recordingPlayer is an audioClient that records retargets.
type recordingPlayer struct {
	mu      sync.Mutex
	urls    []string
	closed  bool
	closeCh chan struct{}
}

func (p *recordingPlayer) Retarget(_ context.Context, url string) error {
	p.mu.Lock()
	p.urls = append(p.urls, url)
	p.mu.Unlock()
	return nil
}
func (p *recordingPlayer) Close() error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		if p.closeCh != nil {
			close(p.closeCh)
		}
	}
	p.mu.Unlock()
	return nil
}
func (p *recordingPlayer) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.urls...)
}
func (p *recordingPlayer) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// activeMountServer always reports the room active at a fixed URL.
func activeMountServer(t *testing.T, url string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/rooms/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mountResponse{RoomID: "r", Active: true, MountURL: url})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// TestRunSSHOnlyNoRoom: without --room, no audio is started; ssh is launched
// with the right argv and we exit when it returns.
func TestRunSSHOnlyNoRoom(t *testing.T) {
	fr := &fakeRunner{}
	var out, errOut bytes.Buffer
	err := Run(context.Background(), Options{
		SSH:      NewSSHCommand("music.test", 23234, "alice", ""),
		Runner:   fr,
		Launcher: &fakeLauncher{available: true},
		Stdout:   &out,
		Stderr:   &errOut,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	prog, args, called := fr.snapshot()
	if !called {
		t.Fatal("ssh runner was never called")
	}
	if prog != "ssh" {
		t.Fatalf("program = %q, want ssh", prog)
	}
	want := []string{"-p", "23234", "alice@music.test"}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	if !bytes.Contains(out.Bytes(), []byte("auto-audio disabled")) {
		t.Fatalf("expected the no-room guidance on stdout, got %q", out.String())
	}
}

// TestRunMPVAbsentStillLaunchesSSH: mpv absent + --room set => clear guidance,
// NO panic, ssh still launched, clean exit.
func TestRunMPVAbsentStillLaunchesSSH(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	fr := &fakeRunner{}
	var out, errOut bytes.Buffer
	err := Run(context.Background(), Options{
		SSH:          NewSSHCommand("music.test", 22, "", ""),
		AudioBaseURL: ms.URL,
		RoomCode:     "r",
		Runner:       fr,
		Launcher:     &fakeLauncher{available: false}, // mpv ABSENT
		Stdout:       &out,
		Stderr:       &errOut,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, _, called := fr.snapshot(); !called {
		t.Fatal("ssh not launched when mpv absent")
	}
	if !bytes.Contains(errOut.Bytes(), []byte("local audio unavailable")) ||
		!bytes.Contains(errOut.Bytes(), []byte("install mpv")) {
		t.Fatalf("expected actionable mpv-absent guidance, got stderr %q", errOut.String())
	}
}

// TestRunAutoAudioRetargets: with --room + mpv present, the poller drives the
// local player's Retarget to the discovered mount URL while ssh runs; on ssh
// exit everything is torn down (player closed).
func TestRunAutoAudioRetargets(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	rp := &recordingPlayer{closeCh: make(chan struct{})}
	release := make(chan struct{})
	fr := &fakeRunner{release: release}

	var out, errOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Options{
			SSH:          NewSSHCommand("music.test", 0, "", ""),
			AudioBaseURL: ms.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			Runner:       fr,
			Launcher:     &fakeLauncher{available: true},
			Stdout:       &out,
			Stderr:       &errOut,
			audioClientFactory: func(_ context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return rp, nil
			},
		})
	}()

	// The poller should retarget the player to the active mount URL.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := rp.seen(); len(s) >= 1 && s[0] == "http://host/room/r.mp3" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s := rp.seen(); len(s) == 0 || s[0] != "http://host/room/r.mp3" {
		t.Fatalf("player not retargeted to discovered mount; saw %v", rp.seen())
	}

	// End the SSH session -> wrapper must tear down cleanly.
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v on clean ssh exit", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after ssh exit")
	}
	if !rp.isClosed() {
		t.Fatal("local player not closed on ssh exit (leak)")
	}
}

// TestRunCtrlCTearsDownNoLeak: cancelling ctx (Ctrl-C) ends the ssh session
// AND the audio side; Run returns and no goroutine leaks.
func TestRunCtrlCTearsDownNoLeak(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	runtime.GC()
	base := runtime.NumGoroutine()

	rp := &recordingPlayer{closeCh: make(chan struct{})}
	fr := &fakeRunner{release: make(chan struct{})} // blocks until ctx done

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			SSH:          NewSSHCommand("music.test", 2222, "u", ""),
			AudioBaseURL: ms.URL,
			RoomCode:     "r",
			PollInterval: 250 * time.Millisecond,
			Runner:       fr,
			Launcher:     &fakeLauncher{available: true},
			Stdout:       &bytes.Buffer{},
			Stderr:       &bytes.Buffer{},
			audioClientFactory: func(_ context.Context, _ MPVLauncher, _ string) (audioClient, error) {
				return rp, nil
			},
		})
	}()

	// Let the poller spin up at least once.
	time.Sleep(400 * time.Millisecond)
	cancel() // Ctrl-C

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return on ctx cancel")
	}
	if !rp.isClosed() {
		t.Fatal("player not closed on Ctrl-C")
	}

	// Goroutines settle back (poller + retarget loop joined via wg.Wait()).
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

// dirObservingPlayer records, at Close() time, whether the runtime dir it was
// created with still exists. This pins the strict teardown ordering: the
// socket/runtime dir must outlive mpv (player.Close) and only be removed after.
type dirObservingPlayer struct {
	mu              sync.Mutex
	runtimeDir      string
	closed          bool
	dirExistedAtClz bool
}

func (p *dirObservingPlayer) Retarget(context.Context, string) error { return nil }
func (p *dirObservingPlayer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	_, statErr := os.Stat(p.runtimeDir)
	p.dirExistedAtClz = statErr == nil
	return nil
}

// TestRunRuntimeDirRemovedAfterPlayerClose pins the M5 cleanup ordering: the
// owned (MkdirTemp) runtime/socket dir is removed exactly once, strictly AFTER
// player.Close() reaps mpv, and is gone by the time Run returns. Deterministic:
// it keys off the factory→Close→post-Run state machine, no sleeps-as-sync.
func TestRunRuntimeDirRemovedAfterPlayerClose(t *testing.T) {
	ms := activeMountServer(t, "http://host/room/r.mp3")
	dop := &dirObservingPlayer{}

	err := Run(context.Background(), Options{
		SSH:          NewSSHCommand("music.test", 0, "", ""),
		AudioBaseURL: ms.URL,
		RoomCode:     "r",
		PollInterval: 250 * time.Millisecond,
		Runner:       &fakeRunner{}, // returns immediately -> normal teardown path
		Launcher:     &fakeLauncher{available: true},
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
		// RuntimeDir intentionally empty so Run creates (and owns) a temp dir.
		audioClientFactory: func(_ context.Context, _ MPVLauncher, rd string) (audioClient, error) {
			if rd == "" {
				t.Fatal("factory got empty runtime dir; expected an owned MkdirTemp path")
			}
			if _, statErr := os.Stat(rd); statErr != nil {
				t.Fatalf("runtime dir %q should exist when the player is built: %v", rd, statErr)
			}
			dop.runtimeDir = rd
			return dop, nil
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	dop.mu.Lock()
	closed, existedAtClose, rd := dop.closed, dop.dirExistedAtClz, dop.runtimeDir
	dop.mu.Unlock()

	if !closed {
		t.Fatal("player was never closed")
	}
	if !existedAtClose {
		t.Fatal("runtime/socket dir was removed BEFORE player.Close() (mpv not yet reaped) — ordering not strict")
	}
	if _, statErr := os.Stat(rd); !os.IsNotExist(statErr) {
		t.Fatalf("owned runtime dir %q should be gone after Run returns, stat err = %v", rd, statErr)
	}
}

// TestRunSSHSpawnFailureSurfaced: a genuine runner error is returned wrapped.
func TestRunSSHSpawnFailure(t *testing.T) {
	fr := &fakeRunner{runErr: errors.New("exec: ssh not found")}
	err := Run(context.Background(), Options{
		SSH:      NewSSHCommand("h", 0, "", ""),
		Runner:   fr,
		Launcher: &fakeLauncher{available: true},
		Stdout:   &bytes.Buffer{},
		Stderr:   &bytes.Buffer{},
	})
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("ssh session ended")) {
		t.Fatalf("err = %v, want wrapped ssh spawn failure", err)
	}
}

// TestRunInvalidSSHCommand: a missing host fails before anything is spawned.
func TestRunInvalidSSHCommand(t *testing.T) {
	fr := &fakeRunner{}
	err := Run(context.Background(), Options{
		SSH:      NewSSHCommand("", 0, "", ""),
		Runner:   fr,
		Launcher: &fakeLauncher{available: true},
	})
	if !errors.Is(err, ErrNoHost) {
		t.Fatalf("err = %v, want ErrNoHost", err)
	}
	if _, _, called := fr.snapshot(); called {
		t.Fatal("ssh was spawned despite invalid command")
	}
}
