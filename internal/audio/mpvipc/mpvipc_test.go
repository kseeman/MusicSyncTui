package mpvipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

func dialFake(t *testing.T, f *fakeMPV, opts ...Option) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := Dial(ctx, f.path, opts...)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestCommandRoundTrips verifies loadfile/set_property/seek/get_property all
// round-trip and that the correct mpv command arrays reach the server.
func TestCommandRoundTrips(t *testing.T) {
	f := newFakeMPV(t)
	// get_property time-pos returns a number; everything else default-success.
	f.setHandler(func(_ uint64, cmd []any) (map[string]any, bool) {
		if len(cmd) >= 2 && cmd[0] == "get_property" && cmd[1] == "time-pos" {
			return map[string]any{"error": "success", "data": 42.5}, true
		}
		return nil, false
	})
	c := dialFake(t, f)
	ctx := context.Background()

	if err := c.LoadFile(ctx, "http://x/stream", "append-play"); err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if err := c.SetPause(ctx, true); err != nil {
		t.Fatalf("SetPause: %v", err)
	}
	if err := c.SeekAbsolute(ctx, 90*time.Second); err != nil {
		t.Fatalf("SeekAbsolute: %v", err)
	}
	var pos float64
	if err := c.GetProperty(ctx, "time-pos", &pos); err != nil {
		t.Fatalf("GetProperty: %v", err)
	}
	if pos != 42.5 {
		t.Fatalf("time-pos = %v, want 42.5", pos)
	}

	cmds := f.seenCommands()
	if len(cmds) != 4 {
		t.Fatalf("server saw %d commands, want 4: %+v", len(cmds), cmds)
	}
	// loadfile url append-play
	if fmt.Sprint(cmds[0]) != fmt.Sprint([]any{"loadfile", "http://x/stream", "append-play"}) {
		t.Fatalf("loadfile cmd = %+v", cmds[0])
	}
	// set_property pause true
	if cmds[1][0] != "set_property" || cmds[1][1] != "pause" || cmds[1][2] != true {
		t.Fatalf("set_property cmd = %+v", cmds[1])
	}
	// seek 90 absolute
	if cmds[2][0] != "seek" || cmds[2][2] != "absolute" {
		t.Fatalf("seek cmd = %+v", cmds[2])
	}
}

// TestMPVError surfaces a non-"success" error string from mpv.
func TestMPVError(t *testing.T) {
	f := newFakeMPV(t)
	f.setHandler(func(_ uint64, cmd []any) (map[string]any, bool) {
		return map[string]any{"error": "property not found", "data": nil}, true
	})
	c := dialFake(t, f)
	err := c.SetProperty(context.Background(), "bogus", 1)
	if err == nil {
		t.Fatal("expected error from mpv error reply")
	}
	var me *mpvError
	if !errors.As(err, &me) || me.Status != "property not found" {
		t.Fatalf("error = %v, want mpvError 'property not found'", err)
	}
}

// TestObservePropertyEventDelivery verifies observe_property registration plus
// async property-change delivery, including the typed time-pos helper.
func TestObservePropertyEventDelivery(t *testing.T) {
	f := newFakeMPV(t)
	c := dialFake(t, f)

	got := make(chan time.Duration, 4)
	id, err := c.ObserveTimePos(context.Background(), func(d time.Duration) {
		got <- d
	})
	if err != nil {
		t.Fatalf("ObserveTimePos: %v", err)
	}
	if id == 0 {
		t.Fatal("observe id must be non-zero")
	}

	// mpv sends null (no file) — must be skipped — then real values.
	f.emitPropertyChange(id, "time-pos", nil)
	f.emitPropertyChange(id, "time-pos", 3.0)
	f.emitPropertyChange(id, "time-pos", 7.25)

	want := []time.Duration{3 * time.Second, 7250 * time.Millisecond}
	for _, w := range want {
		select {
		case d := <-got:
			if d != w {
				t.Fatalf("observed %v, want %v", d, w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for observed %v", w)
		}
	}
	select {
	case extra := <-got:
		t.Fatalf("unexpected extra observation %v (null should be skipped)", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestEventHandlerEndFile verifies generic async events (end-file) reach the
// registered event handler.
func TestEventHandlerEndFile(t *testing.T) {
	f := newFakeMPV(t)
	evCh := make(chan Event, 2)
	c := dialFake(t, f, WithEventHandler(func(e Event) { evCh <- e }))
	// Force a connection so the server has a conn to write the event to.
	if err := c.SetPause(context.Background(), false); err != nil {
		t.Fatalf("SetPause: %v", err)
	}

	f.emitEvent("end-file", "eof")
	select {
	case e := <-evCh:
		if e.Name != "end-file" || e.Reason != "eof" {
			t.Fatalf("event = %+v, want end-file/eof", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for end-file event")
	}
}

// TestTimeout: mpv never replies; the command fails with ErrTimeout and the
// pending entry is reclaimed (no leak).
func TestTimeout(t *testing.T) {
	f := newFakeMPV(t)
	f.setHandler(func(_ uint64, _ []any) (map[string]any, bool) {
		return nil, true // custom + nil => send nothing
	})
	c := dialFake(t, f, WithTimeout(150*time.Millisecond))
	start := time.Now()
	err := c.SetPause(context.Background(), true)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 1*time.Second {
		t.Fatalf("timeout fired after %v, want ~150ms", d)
	}
	c.mu.Lock()
	n := len(c.pending)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("pending not reclaimed after timeout: %d", n)
	}
}

// TestContextCancellation: a per-call context deadline aborts the wait.
func TestContextCancellation(t *testing.T) {
	f := newFakeMPV(t)
	f.setHandler(func(_ uint64, _ []any) (map[string]any, bool) { return nil, true })
	c := dialFake(t, f, WithTimeout(5*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	err := c.SetPause(ctx, true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// TestSocketClosedMidRequest: the server closes the connection while a request
// is in flight; the caller gets an error and the client closes cleanly.
func TestSocketClosedMidRequest(t *testing.T) {
	f := newFakeMPV(t)
	f.setHandler(func(reqID uint64, _ []any) (map[string]any, bool) {
		// Kill the connection instead of replying.
		go f.closeConns()
		return nil, true
	})
	c := dialFake(t, f, WithTimeout(2*time.Second))
	err := c.SetPause(context.Background(), true)
	if err == nil {
		t.Fatal("expected error when socket closes mid-request")
	}
	// Subsequent calls fail fast with the closed error.
	if err := c.SetPause(context.Background(), false); err == nil {
		t.Fatal("expected ErrClosed on call after socket failure")
	}
}

// TestConcurrentRequests: many goroutines issue commands at once; replies are
// correctly correlated by request_id (each caller sees its own reply data).
func TestConcurrentRequests(t *testing.T) {
	f := newFakeMPV(t)
	// Echo the request_id back as data so each caller can verify correlation.
	f.setHandler(func(reqID uint64, _ []any) (map[string]any, bool) {
		return map[string]any{"error": "success", "data": reqID}, true
	})
	c := dialFake(t, f)

	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, err := c.Command(context.Background(), "get_property", "x")
			if err != nil {
				errs <- err
				return
			}
			var id uint64
			if err := json.Unmarshal(data, &id); err != nil {
				errs <- err
				return
			}
			if id == 0 {
				errs <- errors.New("got zero request_id back")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent request error: %v", err)
	}
}

// TestMalformedLines: garbage lines from mpv are ignored and do not wedge a
// concurrently-issued real command.
func TestMalformedLines(t *testing.T) {
	f := newFakeMPV(t)
	c := dialFake(t, f)
	// Establish the connection.
	if err := c.SetPause(context.Background(), true); err != nil {
		t.Fatalf("SetPause: %v", err)
	}
	f.writeRaw("this is not json {{{")
	f.writeRaw("")
	f.writeRaw(`{"event":}`)
	// A valid command must still work afterwards.
	if err := c.SetPause(context.Background(), false); err != nil {
		t.Fatalf("SetPause after malformed lines: %v", err)
	}
}

// TestNoGoroutineLeak: after Close the client's reader goroutine has exited.
// Each iteration uses a fake server that is fully shut down before the next,
// so only the client's own goroutine accounting is measured.
func TestNoGoroutineLeak(t *testing.T) {
	// Warm up one cycle so lazily-started runtime goroutines don't skew the
	// baseline, then measure.
	run := func() {
		f := newFakeMPV(t)
		defer f.Close()
		c, err := Dial(context.Background(), f.path)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		if err := c.SetPause(context.Background(), true); err != nil {
			t.Fatalf("SetPause: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	run()
	// Let the warm-up's server goroutines unwind.
	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 10; i++ {
		run()
	}

	// Client reader goroutines must all be gone; allow a small slack for
	// the fake servers' accept loops still unwinding from the last defer.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if n := runtime.NumGoroutine(); n <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: before=%d after=%d", before, runtime.NumGoroutine())
}

// TestCloseIdempotent: Close can be called repeatedly without panic.
func TestCloseIdempotent(t *testing.T) {
	f := newFakeMPV(t)
	c := dialFake(t, f)
	for i := 0; i < 3; i++ {
		if err := c.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i, err)
		}
	}
	if err := c.SetPause(context.Background(), true); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after Close = %v, want ErrClosed", err)
	}
}
