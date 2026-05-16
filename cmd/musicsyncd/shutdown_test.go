package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/logging"
)

// recorder captures the global teardown order across the fakes so the test can
// assert the exact sequence (SSH stop -> engine close -> audio HTTP stop).
type recorder struct {
	mu    sync.Mutex
	order []string
}

func (r *recorder) note(s string) {
	r.mu.Lock()
	r.order = append(r.order, s)
	r.mu.Unlock()
}
func (r *recorder) seq() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

type fakeServer struct {
	name string
	rec  *recorder
	err  error

	// drainUntilDeadline, when true, makes Shutdown block until the supplied
	// context's deadline fires (returning context.DeadlineExceeded). This is a
	// deterministic, context-driven slow drain (NOT a sleep-as-sync): the wait
	// is bounded and ended by the very budget gracefulShutdown handed this
	// step, so the test exercises the "earlier step is slow" path without any
	// wall-clock sleeps or races.
	drainUntilDeadline bool

	// gotBudget records the budget (deadline - now) observed when Shutdown was
	// invoked, so the test can assert each step received its own fair window.
	mu        sync.Mutex
	gotCtx    bool
	hadDDL    bool
	gotBudget time.Duration
}

func (f *fakeServer) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("nil ctx passed to Shutdown")
	}
	ddl, ok := ctx.Deadline()
	f.mu.Lock()
	f.gotCtx = true
	f.hadDDL = ok
	if ok {
		f.gotBudget = time.Until(ddl)
	}
	f.mu.Unlock()
	if !ok {
		// gracefulShutdown must bound teardown with a timeout context.
		return errors.New("Shutdown got a context without a deadline")
	}
	if f.drainUntilDeadline {
		<-ctx.Done()
		f.rec.note(f.name)
		return ctx.Err()
	}
	f.rec.note(f.name)
	return f.err
}

func (f *fakeServer) budget() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotBudget
}

func (f *fakeServer) sawDeadline() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotCtx && f.hadDDL
}

type fakeEngine struct {
	rec *recorder
	err error
}

func (f *fakeEngine) Close() error {
	f.rec.note("engine")
	return f.err
}

// TestGracefulShutdownOrder proves the ordered teardown sequence with fakes:
// SSH server stop, THEN engine close (which in production tears down every
// room's audio pipeline + frees cap slots), THEN audio HTTP stop. No real
// ports/processes; deterministic; no sleeps.
func TestGracefulShutdownOrder(t *testing.T) {
	rec := &recorder{}
	var logBuf bytes.Buffer
	log := logging.New(&logBuf, logging.Options{Level: "info"})

	ssh := &fakeServer{name: "ssh", rec: rec}
	eng := &fakeEngine{rec: rec}
	audio := &fakeServer{name: "audio", rec: rec}

	gracefulShutdown(log, 5*time.Second, ssh, eng, audio)

	got := rec.seq()
	want := []string{"ssh", "engine", "audio"}
	if len(got) != len(want) {
		t.Fatalf("teardown sequence = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("teardown step %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}

	// The phase log lines must be present and ordered (operator-visible).
	out := logBuf.String()
	idxSSH := strings.Index(out, "stopping SSH accept")
	idxEng := strings.Index(out, "stopping room actors")
	idxAudio := strings.Index(out, "stopping audio HTTP server")
	idxDone := strings.Index(out, "shutdown complete")
	if idxSSH < 0 || idxEng < 0 || idxAudio < 0 || idxDone < 0 {
		t.Fatalf("missing a shutdown phase log line:\n%s", out)
	}
	if !(idxSSH < idxEng && idxEng < idxAudio && idxAudio < idxDone) {
		t.Fatalf("shutdown phase logs out of order:\n%s", out)
	}
}

// TestGracefulShutdownContinuesOnError: a component failing mid-teardown must
// NOT abort the rest — every step still runs and the error is logged. This is
// what prevents a single slow/failed component from leaking the others.
func TestGracefulShutdownContinuesOnError(t *testing.T) {
	rec := &recorder{}
	var logBuf bytes.Buffer
	log := logging.New(&logBuf, logging.Options{Level: "info"})

	ssh := &fakeServer{name: "ssh", rec: rec, err: errors.New("ssh boom")}
	eng := &fakeEngine{rec: rec, err: errors.New("engine boom")}
	audio := &fakeServer{name: "audio", rec: rec}

	gracefulShutdown(log, time.Second, ssh, eng, audio)

	if got := rec.seq(); len(got) != 3 {
		t.Fatalf("all 3 teardown steps must run despite errors, got %v", got)
	}
	out := logBuf.String()
	if !strings.Contains(out, "SSH shutdown error") || !strings.Contains(out, "engine close error") {
		t.Fatalf("component errors must be logged, got:\n%s", out)
	}
	if !strings.Contains(out, "shutdown complete") {
		t.Fatalf("teardown must complete despite errors, got:\n%s", out)
	}
}

// TestGracefulShutdownIgnoresDeadlineExceeded: a drain that hits the timeout
// (context.DeadlineExceeded) is expected, not an error to shout about.
func TestGracefulShutdownIgnoresDeadlineExceeded(t *testing.T) {
	rec := &recorder{}
	var logBuf bytes.Buffer
	log := logging.New(&logBuf, logging.Options{Level: "info"})

	ssh := &fakeServer{name: "ssh", rec: rec, err: context.DeadlineExceeded}
	eng := &fakeEngine{rec: rec}
	audio := &fakeServer{name: "audio", rec: rec, err: context.DeadlineExceeded}

	gracefulShutdown(log, time.Second, ssh, eng, audio)

	out := logBuf.String()
	if strings.Contains(out, "SSH shutdown error") || strings.Contains(out, "audio HTTP shutdown error") {
		t.Fatalf("DeadlineExceeded during drain must NOT be logged as an error:\n%s", out)
	}
	if !strings.Contains(out, "shutdown complete") {
		t.Fatalf("teardown must still complete:\n%s", out)
	}
}

// TestGracefulShutdownPerStepBudget proves each context-bounded step receives
// its OWN bounded context with a deadline, and that a slow earlier step (SSH
// drain that runs out its whole budget) does NOT zero out a later step's
// budget: the audio HTTP server still gets a fair, non-trivial drain window.
//
// Determinism: the slow SSH fake blocks on ctx.Done() — i.e. it is released by
// the very per-step budget gracefulShutdown handed it, not by a wall-clock
// sleep. With a 1s total and a 2-way even split, SSH is capped at ~500ms and
// burns it via the context deadline; the audio step must then still observe a
// budget close to its own ~500ms share (definitely well above the 250ms floor
// and not a near-zero leftover), proving per-step budgeting works.
func TestGracefulShutdownPerStepBudget(t *testing.T) {
	rec := &recorder{}
	var logBuf bytes.Buffer
	log := logging.New(&logBuf, logging.Options{Level: "info"})

	const total = 1 * time.Second
	ssh := &fakeServer{name: "ssh", rec: rec, drainUntilDeadline: true}
	eng := &fakeEngine{rec: rec}
	audio := &fakeServer{name: "audio", rec: rec}

	start := time.Now()
	gracefulShutdown(log, total, ssh, eng, audio)
	elapsed := time.Since(start)

	// Order still holds even though SSH ran its budget out.
	got := rec.seq()
	want := []string{"ssh", "engine", "audio"}
	if len(got) != len(want) {
		t.Fatalf("teardown sequence = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("teardown step %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}

	// Both context-bounded steps must have gotten a context WITH a deadline.
	if !ssh.sawDeadline() {
		t.Fatal("SSH step did not receive a context with a deadline")
	}
	if !audio.sawDeadline() {
		t.Fatal("audio step did not receive a context with a deadline")
	}

	// SSH is capped at an even share of the total (~total/2). It must not have
	// been handed the entire budget.
	sshBudget := ssh.budget()
	if sshBudget <= 0 || sshBudget > total*3/4 {
		t.Fatalf("SSH step budget = %v, want a bounded even share (~%v), not the whole %v",
			sshBudget, total/2, total)
	}

	// The crux: even though SSH consumed its ENTIRE budget (it blocked until
	// its context deadline), the audio step must STILL receive a fair,
	// non-trivial budget — not a near-zero leftover. A naive shared-context
	// implementation would hand audio a context already at/near its deadline
	// here (effectively zero drain). We require the audio budget to be
	// comfortably above the 250ms floor and a meaningful fraction of its share.
	audioBudget := audio.budget()
	if audioBudget < 300*time.Millisecond {
		t.Fatalf("slow SSH starved the audio step: audio budget = %v, want a fair window (>=300ms; SSH had ~%v of the %v total)",
			audioBudget, total/2, total)
	}

	// Sanity: the whole teardown is bounded — SSH burned ~total/2 on its
	// deadline, the rest is effectively instant, so total wall time must be
	// well under the full timeout (proves SSH was capped, not given all of it).
	if elapsed >= total {
		t.Fatalf("teardown took %v (>= full %v timeout): SSH was not capped to a share",
			elapsed, total)
	}

	if !strings.Contains(logBuf.String(), "shutdown complete") {
		t.Fatalf("teardown must complete:\n%s", logBuf.String())
	}
}
