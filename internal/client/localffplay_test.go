package client

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fakeFFplayProc records its launch argv/URL and whether it was stopped. It
// never spawns a real process; Stop is idempotent and notifies via stoppedCh
// so tests can deterministically await a kill+reap without sleeps.
type fakeFFplayProc struct {
	url string

	mu        sync.Mutex
	stopN     int
	stoppedCh chan struct{}
}

func (p *fakeFFplayProc) Stop() error {
	p.mu.Lock()
	p.stopN++
	n := p.stopN
	ch := p.stoppedCh
	p.mu.Unlock()
	if n == 1 && ch != nil {
		close(ch)
	}
	return nil
}

func (p *fakeFFplayProc) stopCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopN
}

// fakeFFplayLauncher stands in for realFFplayLauncher: it records every Launch
// (URL + the ctx it was handed) and hands back a fakeFFplayProc, so tests can
// assert the exact low-latency argv and the respawn/no-op semantics WITHOUT a
// real ffplay or any network. Optional launchErr forces a spawn failure.
type fakeFFplayLauncher struct {
	available bool
	launchErr error

	mu    sync.Mutex
	procs []*fakeFFplayProc
	urls  []string
	ctxs  []context.Context
}

func (l *fakeFFplayLauncher) Available() bool { return l.available }

func (l *fakeFFplayLauncher) Launch(ctx context.Context, streamURL string) (ffplayProc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.launchErr != nil {
		return nil, l.launchErr
	}
	p := &fakeFFplayProc{url: streamURL, stoppedCh: make(chan struct{})}
	l.procs = append(l.procs, p)
	l.urls = append(l.urls, streamURL)
	l.ctxs = append(l.ctxs, ctx)
	return p, nil
}

func (l *fakeFFplayLauncher) launchURLs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.urls...)
}

func (l *fakeFFplayLauncher) procAt(i int) *fakeFFplayProc {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i < 0 || i >= len(l.procs) {
		return nil
	}
	return l.procs[i]
}

func (l *fakeFFplayLauncher) launchCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.procs)
}

// TestFFplayArgvExact pins the EXACT verified low-latency argv prefix. The
// real launcher appends <streamURL> after these flags; this guards the order
// and value of every flag (a single transposed/dropped flag fails the test).
func TestFFplayArgvExact(t *testing.T) {
	want := []string{
		"-hide_banner",
		"-nodisp",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
	}
	if len(ffplayArgs) != len(want) {
		t.Fatalf("ffplayArgs len = %d, want %d (%v)", len(ffplayArgs), len(want), ffplayArgs)
	}
	for i := range want {
		if ffplayArgs[i] != want[i] {
			t.Fatalf("ffplayArgs[%d] = %q, want %q", i, ffplayArgs[i], want[i])
		}
	}
}

// TestFFplayPlayerFirstRetargetSpawns: the first Retarget spawns ffplay on the
// supplied URL (no spawn before any Retarget — mirrors LocalPlayer waiting on
// the poller).
func TestFFplayPlayerFirstRetargetSpawns(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true}
	p, err := newFFplayPlayer(context.Background(), fl)
	if err != nil {
		t.Fatalf("newFFplayPlayer: %v", err)
	}
	if fl.launchCount() != 0 {
		t.Fatalf("ffplay spawned before any Retarget (count=%d)", fl.launchCount())
	}
	if err := p.Retarget(context.Background(), "http://host/room/abc.mp3"); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if got := fl.launchURLs(); len(got) != 1 || got[0] != "http://host/room/abc.mp3" {
		t.Fatalf("launches = %v, want one spawn on the room URL", got)
	}
}

// TestFFplayPlayerRetargetSameURLNoRespawn: ffplay has no control socket and
// the mount URL is per-room stable, so a repeat Retarget to the SAME URL must
// NOT respawn (no audible restart; the running stream is left alone).
func TestFFplayPlayerRetargetSameURLNoRespawn(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true}
	p, _ := newFFplayPlayer(context.Background(), fl)

	const u = "http://host/room/abc.mp3"
	for i := 0; i < 4; i++ {
		if err := p.Retarget(context.Background(), u); err != nil {
			t.Fatalf("Retarget #%d: %v", i, err)
		}
	}
	if n := fl.launchCount(); n != 1 {
		t.Fatalf("ffplay spawned %d times for an unchanged URL, want exactly 1", n)
	}
	first := fl.procAt(0)
	if first == nil || first.stopCount() != 0 {
		t.Fatalf("running ffplay was stopped despite an unchanged URL")
	}
}

// TestFFplayPlayerRetargetNewURLKillsOldSpawnsNew: a NEW URL (room switch)
// kills+reaps the old ffplay and spawns a fresh one on the new URL — never two
// alive at once.
func TestFFplayPlayerRetargetNewURLKillsOldSpawnsNew(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true}
	p, _ := newFFplayPlayer(context.Background(), fl)

	if err := p.Retarget(context.Background(), "http://host/room/a.mp3"); err != nil {
		t.Fatalf("Retarget a: %v", err)
	}
	old := fl.procAt(0)
	if err := p.Retarget(context.Background(), "http://host/room/b.mp3"); err != nil {
		t.Fatalf("Retarget b: %v", err)
	}

	// Old proc must have been stopped (kill+reap) before/at the new spawn.
	select {
	case <-old.stoppedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("old ffplay was not stopped on room switch")
	}
	if got := fl.launchURLs(); len(got) != 2 ||
		got[0] != "http://host/room/a.mp3" || got[1] != "http://host/room/b.mp3" {
		t.Fatalf("launches = %v, want [a,b]", got)
	}
	if new := fl.procAt(1); new == nil || new.stopCount() != 0 {
		t.Fatal("freshly spawned ffplay should be alive after a room switch")
	}
}

// TestFFplayPlayerCloseKillsReapsIdempotent: Close kills+reaps the running
// ffplay exactly once, is idempotent, and a post-Close Retarget errors (no
// panic, no spawn).
func TestFFplayPlayerCloseKillsReapsIdempotent(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true}
	p, _ := newFFplayPlayer(context.Background(), fl)
	if err := p.Retarget(context.Background(), "http://host/room/a.mp3"); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	proc := fl.procAt(0)

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-proc.stoppedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("ffplay not killed/reaped on Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
	if n := proc.stopCount(); n != 1 {
		t.Fatalf("ffplay Stop called %d times across two Closes, want exactly 1 (idempotent)", n)
	}
	if err := p.Retarget(context.Background(), "http://x"); err == nil {
		t.Fatal("Retarget after Close: want error, got nil")
	}
	if fl.launchCount() != 1 {
		t.Fatalf("post-Close Retarget spawned ffplay (count=%d)", fl.launchCount())
	}
}

// TestFFplayPlayerCtxCancelRefusesSpawn: once the player's launch ctx is
// cancelled (wrapper teardown), Retarget refuses to spawn and returns the ctx
// error — and any already-running ffplay (bound to that ctx in production) is
// killed by exec.CommandContext. Here we assert the no-spawn guard.
func TestFFplayPlayerCtxCancelRefusesSpawn(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true}
	ctx, cancel := context.WithCancel(context.Background())
	p, _ := newFFplayPlayer(ctx, fl)
	cancel()

	err := p.Retarget(context.Background(), "http://host/room/a.mp3")
	if err == nil {
		t.Fatal("Retarget after launch-ctx cancel: want error, got nil")
	}
	if fl.launchCount() != 0 {
		t.Fatalf("ffplay spawned despite cancelled launch ctx (count=%d)", fl.launchCount())
	}
}

// TestFFplayPlayerLaunchErrorSurfaced: a spawn failure is wrapped and the
// player stays usable (no crash, no proc retained).
func TestFFplayPlayerLaunchErrorSurfaced(t *testing.T) {
	fl := &fakeFFplayLauncher{available: true, launchErr: errors.New("boom")}
	p, _ := newFFplayPlayer(context.Background(), fl)
	if err := p.Retarget(context.Background(), "http://h/a.mp3"); err == nil {
		t.Fatal("expected wrapped spawn error")
	}
	// A subsequent successful spawn must still work (no stuck state).
	fl.mu.Lock()
	fl.launchErr = nil
	fl.mu.Unlock()
	if err := p.Retarget(context.Background(), "http://h/a.mp3"); err != nil {
		t.Fatalf("Retarget after recovered launcher: %v", err)
	}
	if fl.launchCount() != 1 {
		t.Fatalf("launchCount = %d, want 1 (failed spawn left no proc)", fl.launchCount())
	}
}

// TestFFplayPlayerUnavailable: an unavailable launcher yields ErrFFplayNotFound
// with NO panic — the wrapper degrades on this.
func TestFFplayPlayerUnavailable(t *testing.T) {
	_, err := newFFplayPlayer(context.Background(), &fakeFFplayLauncher{available: false})
	if !errors.Is(err, ErrFFplayNotFound) {
		t.Fatalf("err = %v, want ErrFFplayNotFound", err)
	}
}

// TestFFplayPlayerNoGoroutineLeak: a full spawn→respawn→close cycle leaks no
// goroutine (the player pumps no stdio; stdout/stderr go to io.Discard).
func TestFFplayPlayerNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	base := runtime.NumGoroutine()

	fl := &fakeFFplayLauncher{available: true}
	p, _ := newFFplayPlayer(context.Background(), fl)
	_ = p.Retarget(context.Background(), "http://h/a.mp3")
	_ = p.Retarget(context.Background(), "http://h/b.mp3")
	_ = p.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= base+1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: before=%d after=%d", base, runtime.NumGoroutine())
}

// TestRealFFplayLauncherAvailabilityHere documents the dev environment:
// ffplay IS present (ships with ffmpeg) while mpv is ABSENT. The real launcher
// must therefore report available and resolve the binary.
func TestRealFFplayLauncherAvailabilityHere(t *testing.T) {
	_, lookErr := exec.LookPath("ffplay")
	want := lookErr == nil
	if got := (realFFplayLauncher{}).Available(); got != want {
		t.Fatalf("realFFplayLauncher.Available() = %v, want %v (LookPath err=%v)", got, want, lookErr)
	}
	if !want {
		_, err := realFFplayLauncher{}.Launch(context.Background(), "http://x")
		if !errors.Is(err, ErrFFplayNotFound) {
			t.Fatalf("Launch w/o ffplay: err = %v, want ErrFFplayNotFound", err)
		}
	}
}
