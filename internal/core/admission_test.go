package core_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/core/coretest"
)

// TestRoomAdmissionGatesNewRoomsOnly proves the WithRoomAdmission hook:
//   - it is consulted exactly once per BRAND-NEW room,
//   - joining an EXISTING room never calls it,
//   - a refusal makes Submit return ErrRoomAdmissionDenied and creates no room.
func TestRoomAdmissionGatesNewRoomsOnly(t *testing.T) {
	var (
		mu      sync.Mutex
		seen    []string
		refuse  atomic.Bool
		errBoom = errStartBoom // any non-nil error (defined in helpers_test.go)
	)
	fa := coretest.NewFakeAudioController()
	e := core.New(
		core.WithAudioController(fa),
		core.WithGracePeriod(time.Minute),
		core.WithRoomAdmission(func(roomID string) error {
			mu.Lock()
			seen = append(seen, roomID)
			mu.Unlock()
			if refuse.Load() {
				return errBoom
			}
			return nil
		}),
	)
	t.Cleanup(func() { _ = e.Close() })

	// First join of "alpha" creates the room -> hook called once.
	r1 := join(t, e, "alpha", "host", "")
	if r1.Err != nil {
		t.Fatalf("first join should succeed: %v", r1.Err)
	}
	// A SECOND join of the SAME (now existing) room must NOT call the hook.
	r2 := join(t, e, "alpha", "guest", "")
	if r2.Err != nil {
		t.Fatalf("second join (existing room) should succeed: %v", r2.Err)
	}

	mu.Lock()
	gotSeen := append([]string(nil), seen...)
	mu.Unlock()
	if len(gotSeen) != 1 || gotSeen[0] != "alpha" {
		t.Fatalf("admission hook calls = %v, want exactly one for the new room only", gotSeen)
	}

	// Now refuse: a brand-new room is denied with ErrRoomAdmissionDenied and
	// no room/membership is created.
	refuse.Store(true)
	reply := make(chan core.JoinResult, 1)
	err := e.Submit(context.Background(), core.JoinRoom{
		RoomID: "beta", Nick: "x", Reply: reply,
	})
	if err != core.ErrRoomAdmissionDenied {
		t.Fatalf("Submit for a denied new room = %v, want ErrRoomAdmissionDenied", err)
	}
	// Subscribing to the denied room must fail (it was never created).
	if _, _, sErr := e.Subscribe("beta", "x"); sErr == nil {
		t.Fatal("Subscribe to a denied (never-created) room should error")
	}
}

// TestRoomAdmissionSlotFreedOnGC proves caps interact correctly with the
// empty-room GC: a cap of 1 admits one room; a second new room is denied while
// the first is alive; once the first room empties and is GC'd (grace elapsed)
// the WithRoomClosed hook fires and frees the slot so a new room is admitted.
func TestRoomAdmissionSlotFreedOnGC(t *testing.T) {
	// A tiny counting cap of size 1, modelled inline (mirrors limiter.Cap but
	// keeps the core test dependency-free).
	var capMu sync.Mutex
	used := 0
	const max = 1
	acquire := func() bool {
		capMu.Lock()
		defer capMu.Unlock()
		if used >= max {
			return false
		}
		used++
		return true
	}
	release := func() {
		capMu.Lock()
		if used > 0 {
			used--
		}
		capMu.Unlock()
	}
	closed := make(chan string, 4)

	fa := coretest.NewFakeAudioController()
	const grace = 40 * time.Millisecond
	e := core.New(
		core.WithAudioController(fa),
		core.WithGracePeriod(grace),
		core.WithRoomAdmission(func(string) error {
			if !acquire() {
				return errStartBoom
			}
			return nil
		}),
		core.WithRoomClosed(func(roomID string) {
			release()
			select {
			case closed <- roomID:
			default:
			}
		}),
	)
	t.Cleanup(func() { _ = e.Close() })

	// Room 1 admitted (slot taken).
	r1 := join(t, e, "one", "host", "")
	if r1.Err != nil {
		t.Fatalf("room one join: %v", r1.Err)
	}
	// Room 2 denied: cap is 1 and room one is still alive.
	reply := make(chan core.JoinResult, 1)
	if err := e.Submit(context.Background(), core.JoinRoom{
		RoomID: "two", Nick: "x", Reply: reply,
	}); err != core.ErrRoomAdmissionDenied {
		t.Fatalf("room two while one alive = %v, want ErrRoomAdmissionDenied", err)
	}

	// Empty room one so it arms GC; the host leaving makes it empty.
	mustSubmit(t, e, core.LeaveRoom{RoomID: "one", MemberID: r1.Member.ID})

	// Wait (deterministically, bounded) for the GC-driven WithRoomClosed.
	select {
	case id := <-closed:
		if id != "one" {
			t.Fatalf("closed room = %q, want one", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("room one was not GC'd / WithRoomClosed never fired after grace")
	}

	// Slot freed -> a new room is now admitted.
	r3 := join(t, e, "three", "host", "")
	if r3.Err != nil {
		t.Fatalf("room three after slot freed: %v", r3.Err)
	}
}

// TestRoomAdmissionSlotFreedOnEngineClose proves Engine.Close also drives
// WithRoomClosed for every live room (so the composition root's room-count cap
// is fully released on shutdown — no leaked slots).
func TestRoomAdmissionSlotFreedOnEngineClose(t *testing.T) {
	var released atomic.Int32
	fa := coretest.NewFakeAudioController()
	e := core.New(
		core.WithAudioController(fa),
		core.WithGracePeriod(time.Minute),
		core.WithRoomAdmission(func(string) error { return nil }),
		core.WithRoomClosed(func(string) { released.Add(1) }),
	)

	for _, id := range []string{"r1", "r2", "r3"} {
		if r := join(t, e, id, "h", ""); r.Err != nil {
			t.Fatalf("join %s: %v", id, r.Err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := released.Load(); got != 3 {
		t.Fatalf("WithRoomClosed fired %d times on Close, want 3 (one per live room)", got)
	}
}
