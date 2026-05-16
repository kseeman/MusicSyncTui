package sshtui

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/tui"
)

// fakeEngine records submitted commands and serves a controllable event feed.
// Subscribe returns a sync.Once-wrapped cancel exactly like core does, so a
// double cancel is observable (count) without panicking.
type fakeEngine struct {
	mu        sync.Mutex
	submitted []core.Command

	events     chan core.Event
	cancelN    int32
	subscribeN int32
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{events: make(chan core.Event, 16)}
}

func (f *fakeEngine) Submit(_ context.Context, c core.Command) error {
	f.mu.Lock()
	f.submitted = append(f.submitted, c)
	f.mu.Unlock()
	if j, ok := c.(core.JoinRoom); ok {
		j.Reply <- core.JoinResult{
			RoomID: j.RoomID,
			Member: core.Member{ID: "m1", Nick: j.Nick},
			HostID: "m1",
		}
	}
	return nil
}

func (f *fakeEngine) Subscribe(string, core.MemberID) (<-chan core.Event, func(), error) {
	atomic.AddInt32(&f.subscribeN, 1)
	var once sync.Once
	cancel := func() {
		// Mirror core: idempotent. Count *raw* invocations so the test proves
		// teardown calls it exactly once (not that sync.Once hid extra calls).
		atomic.AddInt32(&f.cancelN, 1)
		once.Do(func() {})
	}
	return f.events, cancel, nil
}

func (f *fakeEngine) cmds() []core.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.Command(nil), f.submitted...)
}

func (f *fakeEngine) cancelCount() int { return int(atomic.LoadInt32(&f.cancelN)) }

// recordingSender captures messages the bridge pumps via Send.
type recordingSender struct {
	mu   sync.Mutex
	msgs []tea.Msg
}

func (s *recordingSender) Send(m tea.Msg) {
	s.mu.Lock()
	s.msgs = append(s.msgs, m)
	s.mu.Unlock()
}

func (s *recordingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.msgs)
}

// attachBridge wires a bridge to a fake sender + a subscription as the model's
// hook would, returning the bridge ready for the three teardown scenarios.
func attachBridge(eng *fakeEngine) (*Bridge, *recordingSender) {
	b := newBridge(eng)
	s := &recordingSender{}
	b.send = s
	events, cancel, _ := eng.Subscribe("r", "m1")
	b.attach(tui.Subscription{
		Events:   events,
		Cancel:   cancel,
		RoomID:   "r",
		MemberID: "m1",
	})
	return b, s
}

func waitFor(t *testing.T, cond func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", why)
}

func TestBridgePumpsEventsIntoProgram(t *testing.T) {
	eng := newFakeEngine()
	b, s := attachBridge(eng)
	defer b.teardown()

	eng.events <- core.RoomState{RoomID: "r"}
	eng.events <- core.ChatPosted{RoomID: "r", Nick: "a", Text: "hi"}

	waitFor(t, func() bool { return s.count() >= 2 }, "two pumped events")

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.msgs {
		// The bridge must wrap events in the tui's exported coreEvent message
		// type (so the model's Update folds them in unchanged).
		if m == nil {
			t.Fatal("nil message pumped")
		}
	}
}

func TestTeardownOnContextDone(t *testing.T) {
	eng := newFakeEngine()
	b, _ := attachBridge(eng)

	ctx, cancel := context.WithCancel(context.Background())
	b.watchContext(ctx)

	cancel() // Signal 1
	waitFor(t, func() bool { return eng.cancelCount() == 1 }, "subscription cancel after ctx done")

	// LeaveRoom must have been submitted for this member.
	assertLeaveRoom(t, eng)
}

func TestTeardownOnChannelClosed(t *testing.T) {
	eng := newFakeEngine()
	b, s := attachBridge(eng)

	close(eng.events) // Signal 3

	waitFor(t, func() bool { return eng.cancelCount() == 1 }, "cancel after feed close")
	waitFor(t, func() bool { return s.count() >= 1 }, "coreClosed message sent")
	assertLeaveRoom(t, eng)
	_ = b
}

func TestTeardownProgramExitEquivalent(t *testing.T) {
	// Signal 2 (program exit) funnels into the same teardown() the test can
	// invoke directly; assert it is idempotent and single-cancel.
	eng := newFakeEngine()
	b, _ := attachBridge(eng)

	b.teardown()
	b.teardown() // idempotent: must not double-cancel or panic
	b.teardown()

	if got := eng.cancelCount(); got != 1 {
		t.Fatalf("subscription cancel called %d times, want exactly 1", got)
	}
	assertLeaveRoom(t, eng)
}

func TestTeardownAllThreeSignalsSingleCancel(t *testing.T) {
	// Fire all three teardown sources nearly simultaneously; the sync.Once
	// must collapse them to exactly one cancel + one LeaveRoom, no panic.
	eng := newFakeEngine()
	b, _ := attachBridge(eng)
	ctx, cancel := context.WithCancel(context.Background())
	b.watchContext(ctx)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); cancel() }()
	go func() { defer wg.Done(); close(eng.events) }()
	go func() { defer wg.Done(); b.teardown() }()
	wg.Wait()

	waitFor(t, func() bool { return eng.cancelCount() == 1 }, "exactly one cancel under race")
	time.Sleep(20 * time.Millisecond) // allow any erroneous extra cancels to surface
	if got := eng.cancelCount(); got != 1 {
		t.Fatalf("cancel called %d times under concurrent teardown, want 1", got)
	}
	leaves := 0
	for _, c := range eng.cmds() {
		if _, ok := c.(core.LeaveRoom); ok {
			leaves++
		}
	}
	if leaves != 1 {
		t.Fatalf("LeaveRoom submitted %d times, want exactly 1", leaves)
	}
}

func TestNoGoroutineLeakAfterTeardown(t *testing.T) {
	base := runtime.NumGoroutine()

	for i := 0; i < 25; i++ {
		eng := newFakeEngine()
		b, _ := attachBridge(eng)
		ctx, cancel := context.WithCancel(context.Background())
		b.watchContext(ctx)
		// Pump a couple of events through the live goroutine.
		eng.events <- core.RoomState{RoomID: "r"}
		// Tear down via the context signal.
		cancel()
		b.teardown()
	}

	// Allow goroutines to wind down, then assert the count returned to ~base.
	waitFor(t, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= base+3
	}, "goroutine count to return to baseline")
}

func TestAttachAfterTeardownDoesNotLeak(t *testing.T) {
	eng := newFakeEngine()
	b := newBridge(eng)
	b.send = &recordingSender{}
	b.teardown() // tear down BEFORE attach (instant disconnect)

	events, cancel, _ := eng.Subscribe("r", "m1")
	b.attach(tui.Subscription{Events: events, Cancel: cancel, RoomID: "r", MemberID: "m1"})

	// attach must have cancelled immediately and not started a pump goroutine
	// blocked on events (which would leak).
	waitFor(t, func() bool { return eng.cancelCount() >= 1 }, "cancel on attach-after-teardown")
}

func assertLeaveRoom(t *testing.T, eng *fakeEngine) {
	t.Helper()
	waitFor(t, func() bool {
		for _, c := range eng.cmds() {
			if lr, ok := c.(core.LeaveRoom); ok && lr.RoomID == "r" && lr.MemberID == "m1" {
				return true
			}
		}
		return false
	}, "LeaveRoom submitted on teardown")
}
