package core_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/core/coretest"
)

// fakeClock is a deterministic, monotonic-ish time source. It returns a base
// instant plus an accumulated, test-controlled offset, so the actor's clock
// anchoring is fully reproducible (no time.Sleep, no wall-clock flakiness).
type fakeClock struct {
	mu   sync.Mutex
	base time.Time
	adv  time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{base: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base.Add(c.adv)
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.adv += d
	c.mu.Unlock()
}

// recvTimeout receives one event from ch or fails the test after a generous
// timeout (keeps tests deterministic without ever hanging CI).
func recvTimeout(t *testing.T, ch <-chan core.Event, why string) core.Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatalf("event channel closed while waiting for %s", why)
		}
		return e
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", why)
		return nil
	}
}

// drain reads and discards events until the predicate matches one, returning
// it. Fails on timeout. Used to skip intermediate RoomState churn and assert
// on a specific awaited event/state.
func drainUntil(t *testing.T, ch <-chan core.Event, why string, pred func(core.Event) bool) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("channel closed while waiting for %s", why)
			}
			if pred(e) {
				return e
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", why)
			return nil
		}
	}
}

// join submits a JoinRoom and returns the result, failing on error/timeout.
func join(t *testing.T, e core.Engine, roomID, nick, pw string) core.JoinResult {
	t.Helper()
	reply := make(chan core.JoinResult, 1)
	if err := e.Submit(context.Background(), core.JoinRoom{
		RoomID: roomID, Nick: nick, Password: pw, Reply: reply,
	}); err != nil {
		t.Fatalf("Submit(JoinRoom): %v", err)
	}
	select {
	case r := <-reply:
		return r
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for JoinResult")
		return core.JoinResult{}
	}
}

// mustSubmit submits c and fails on error.
func mustSubmit(t *testing.T, e core.Engine, c core.Command) {
	t.Helper()
	if err := e.Submit(context.Background(), c); err != nil {
		t.Fatalf("Submit(%T): %v", c, err)
	}
}

// latestState drains ch (without blocking) and returns the most recent
// RoomState seen plus whether one was seen. It first does one blocking
// receive (so there is always something), then opportunistically drains.
func latestState(t *testing.T, ch <-chan core.Event) core.RoomState {
	t.Helper()
	var last core.RoomState
	got := false
	// Block for at least one event.
	e := recvTimeout(t, ch, "an event")
	if rs, ok := e.(core.RoomState); ok {
		last, got = rs, true
	}
	// Opportunistically drain anything already queued.
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				if !got {
					t.Fatalf("channel closed before any RoomState")
				}
				return last
			}
			if rs, ok := e.(core.RoomState); ok {
				last, got = rs, true
			}
		case <-time.After(150 * time.Millisecond):
			if !got {
				t.Fatalf("no RoomState observed")
			}
			return last
		}
	}
}

// track is a tiny Track constructor for tests.
func track(id string) core.Track {
	return core.Track{ID: id, Title: "t-" + id, StreamURL: "stream://" + id}
}

// newFakeControllerWithStartErr returns a fake whose StartRoom fails, to
// exercise the start-error -> PlaybackError path.
func newFakeControllerWithStartErr() *coretest.FakeAudioController {
	fa := coretest.NewFakeAudioController()
	fa.StartErr = errStartBoom
	return fa
}

var errStartBoom = errStart("boom")

type errStart string

func (e errStart) Error() string { return string(e) }

// newEngine builds an engine wired to a fresh fake controller + clock with a
// short grace, returning all three plus a cleanup that Closes the engine.
func newEngine(t *testing.T, grace time.Duration) (core.Engine, *coretest.FakeAudioController, *fakeClock) {
	t.Helper()
	fc := newFakeClock()
	fa := coretest.NewFakeAudioController()
	e := core.New(
		core.WithAudioController(fa),
		core.WithClock(fc.now),
		core.WithGracePeriod(grace),
	)
	t.Cleanup(func() { _ = e.Close() })
	return e, fa, fc
}
