package encoder

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// Regression for the post-real-time-pacing choppiness. With ffmpeg -re the
// FIFO fills and a real PCM write blocks (backpressure) — that is NOT a stall
// and the silence injector must stay quiet, otherwise zero-frames get spliced
// into continuous audio (choppy) and can tear a >PIPE_BUF write. Once the
// producer genuinely stops, injection must resume so the stream stays alive.
func TestNoSilenceWhileBackpressuredWrite(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	e, err := New(Config{
		Dir:              dir,
		RoomID:           "bp",
		ArgvFunc:         fifoCopyArgv,
		SilenceThreshold: 200 * time.Millisecond,
		now:              clk.now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer e.Close()

	stats := func() (writing, injected int) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.writing, e.injected
	}

	// Deliberately DO NOT drain e.Stdout() yet: the fifo-copy stub's stdout
	// pipe fills (~64KiB), it stops reading the FIFO, the FIFO fills, and the
	// big write below blocks inside the FIFO write -> writing stays 1.
	writeDone := make(chan error, 1)
	go func() {
		big := make([]byte, 1<<20) // 1 MiB >> FIFO(64K)+stub stdout(64K)
		_, werr := e.Write(big)
		writeDone <- werr
	}()

	// Wait until the write is in flight and blocked (writing == 1).
	deadline := time.Now().Add(2 * time.Second)
	for {
		if w, _ := stats(); w >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("real write never went in-flight (writing stayed 0)")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Idle clock far past the threshold while the write is backpressured.
	// The injector MUST NOT inject (writing>0 is active feeding, not a stall).
	clk.advance(2 * time.Second)
	time.Sleep(500 * time.Millisecond) // ~5 real ticker periods
	if w, inj := stats(); inj != 0 {
		t.Fatalf("silence injected while a real write was backpressured (writing=%d injected=%d) — would splice silence into continuous audio", w, inj)
	}

	// Release backpressure: drain stdout so the stub drains the FIFO and the
	// blocked write completes (writing -> 0).
	var echoed atomic.Int64
	go func() {
		buf := make([]byte, 64*1024)
		r := e.Stdout()
		for {
			n, rerr := r.Read(buf)
			echoed.Add(int64(n))
			if rerr != nil {
				return
			}
		}
	}()
	select {
	case werr := <-writeDone:
		if werr != nil {
			t.Fatalf("backpressured write failed after drain: %v", werr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backpressured write never completed after draining stdout")
	}

	// Producer has now genuinely stopped (no more writes). After the idle
	// threshold elapses the injector MUST resume so listeners keep a live
	// stream during the stall.
	clk.advance(2 * time.Second)
	injDeadline := time.Now().Add(3 * time.Second)
	for {
		if _, inj := stats(); inj > 0 {
			break
		}
		if time.Now().After(injDeadline) {
			t.Fatal("silence did NOT resume after the producer genuinely stalled")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
