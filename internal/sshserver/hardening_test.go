package sshserver

import (
	"bytes"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/ssh"

	"github.com/kseeman/MusicSyncTui/internal/logging"
)

// fakeSession embeds ssh.Session so we only have to implement the few methods
// the hardening middleware actually touches (RemoteAddr / Write / Exit). Any
// other method would panic the test if the middleware unexpectedly called it
// — which is exactly the assertion we want (it must not).
type fakeSession struct {
	ssh.Session
	remote net.Addr
	mu     sync.Mutex
	out    bytes.Buffer
	exit   int
	exited bool
}

func (f *fakeSession) RemoteAddr() net.Addr { return f.remote }
func (f *fakeSession) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}
func (f *fakeSession) Exit(code int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exit = code
	f.exited = true
	return nil
}
func (f *fakeSession) message() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}
func (f *fakeSession) wasExited() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exit, f.exited
}

type tcpAddr struct{ s string }

func (tcpAddr) Network() string  { return "tcp" }
func (a tcpAddr) String() string { return a.s }

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}
func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}
func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

// TestHostIP strips host:port to the bare IP so the per-IP limiter keys on the
// host, not the ephemeral port (every new conn has a new port).
func TestHostIP(t *testing.T) {
	if got := hostIP(tcpAddr{"203.0.113.7:54321"}); got != "203.0.113.7" {
		t.Errorf("hostIP host:port = %q, want 203.0.113.7", got)
	}
	if got := hostIP(tcpAddr{"weird-no-port"}); got != "weird-no-port" {
		t.Errorf("hostIP fallback = %q", got)
	}
	if got := hostIP(nil); got != "unknown" {
		t.Errorf("hostIP(nil) = %q, want unknown", got)
	}
}

// TestHardeningDisabledIsPassthrough: the zero Hardening must not gate anything
// — the wrapped handler always runs and nothing is written/exited.
func TestHardeningDisabledIsPassthrough(t *testing.T) {
	mw := hardeningMiddleware(Hardening{})
	var ran atomic.Int32
	h := mw(func(ssh.Session) { ran.Add(1) })
	for i := 0; i < 50; i++ {
		s := &fakeSession{remote: tcpAddr{"10.0.0.1:1000"}}
		h(s)
		if _, ex := s.wasExited(); ex {
			t.Fatal("disabled hardening must never Exit a session")
		}
	}
	if ran.Load() != 50 {
		t.Fatalf("handler ran %d/50 times; disabled hardening must pass through", ran.Load())
	}
}

// TestSessionCapRejectsAndReleases: with MaxSessions=2, two concurrent
// sessions hold their slots; the 3rd is rejected with a clear message + nonzero
// exit and a WARN log; when a holder finishes the freed slot admits a new one.
func TestSessionCapRejectsAndReleases(t *testing.T) {
	var logBuf bytes.Buffer
	mw := hardeningMiddleware(Hardening{
		MaxSessions: 2,
		Logger:      logging.New(&logBuf, logging.Options{Level: "warn"}),
	})

	// Two sessions that block until released so they hold their cap slots.
	release := make(chan struct{})
	var holding atomic.Int32
	blockingHandler := func(ssh.Session) {
		holding.Add(1)
		<-release
		holding.Add(-1)
	}
	h := mw(blockingHandler)

	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			h(&fakeSession{remote: tcpAddr{"10.0.0.1:1"}})
			done <- struct{}{}
		}()
	}
	// Wait (busy, no sleep-as-sync) until both slots are held.
	for holding.Load() != 2 {
		runtime.Gosched()
	}

	// 3rd session: cap full -> rejected synchronously.
	rej := &fakeSession{remote: tcpAddr{"10.0.0.2:2"}}
	h(rej)
	code, exited := rej.wasExited()
	if !exited || code == 0 {
		t.Fatalf("over-cap session: exited=%v code=%d, want exited with nonzero code", exited, code)
	}
	if msg := rej.message(); msg == "" || !bytes.Contains([]byte(msg), []byte("capacity")) {
		t.Fatalf("over-cap message = %q, want a clear capacity message", msg)
	}
	if !bytes.Contains(logBuf.Bytes(), []byte("at max-sessions cap")) {
		t.Fatalf("expected a WARN log for the cap rejection, got:\n%s", logBuf.String())
	}

	// Free one slot; a new session must now be admitted (handler runs).
	close(release)
	for i := 0; i < 2; i++ {
		<-done
	}
	var admitted atomic.Bool
	h2 := mw(func(ssh.Session) { admitted.Store(true) })
	h2(&fakeSession{remote: tcpAddr{"10.0.0.3:3"}})
	if !admitted.Load() {
		t.Fatal("after slots freed, a new session must be admitted")
	}
}

// TestPerIPRateLimitBurstThrottleRefill: deterministic via injected fake clock.
// The configured burst succeeds, the next connection from the SAME IP is
// throttled (clear message + nonzero exit + WARN), a DIFFERENT IP is
// unaffected, and advancing the clock refills the bucket.
func TestPerIPRateLimitBurstThrottleRefill(t *testing.T) {
	clk := newFakeClock()
	var logBuf bytes.Buffer
	mw := hardeningMiddleware(Hardening{
		ConnBurst:     3,
		ConnPerMinute: 60, // => 1 token/sec
		Now:           clk.Now,
		Logger:        logging.New(&logBuf, logging.Options{Level: "warn"}),
	})
	var ran atomic.Int32
	h := mw(func(ssh.Session) { ran.Add(1) })

	const ipA = "198.51.100.5:40000"
	// Burst of 3 from IP A succeeds.
	for i := 0; i < 3; i++ {
		s := &fakeSession{remote: tcpAddr{ipA}}
		h(s)
		if _, ex := s.wasExited(); ex {
			t.Fatalf("burst conn %d from A was rejected; first ConnBurst must pass", i+1)
		}
	}
	if ran.Load() != 3 {
		t.Fatalf("handler ran %d times, want 3 (burst)", ran.Load())
	}

	// 4th from A (no time advance) -> throttled.
	rej := &fakeSession{remote: tcpAddr{ipA}}
	h(rej)
	code, exited := rej.wasExited()
	if !exited || code == 0 {
		t.Fatalf("throttled conn: exited=%v code=%d, want nonzero exit", exited, code)
	}
	if msg := rej.message(); !bytes.Contains([]byte(msg), []byte("Too many connections")) {
		t.Fatalf("throttle message = %q, want a clear rate-limit message", msg)
	}
	if !bytes.Contains(logBuf.Bytes(), []byte("per-IP rate limit")) {
		t.Fatalf("expected WARN log for the rate-limit rejection, got:\n%s", logBuf.String())
	}

	// A DIFFERENT IP has its own independent bucket -> still allowed.
	other := &fakeSession{remote: tcpAddr{"203.0.113.9:1"}}
	h(other)
	if _, ex := other.wasExited(); ex {
		t.Fatal("a different IP must not be throttled by IP A's exhaustion")
	}

	// Advance 1s at 1 token/sec => one token back for IP A.
	clk.Advance(time.Second)
	refilled := &fakeSession{remote: tcpAddr{ipA}}
	h(refilled)
	if _, ex := refilled.wasExited(); ex {
		t.Fatal("after a 1s refill IP A must be allowed one more connection")
	}
}
