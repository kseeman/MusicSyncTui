package core_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestFirstMemberIsHost: the first joiner is host; a later joiner is not.
func TestFirstMemberIsHost(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "r1"

	first := join(t, e, rid, "alice", "")
	if first.HostID != first.Member.ID {
		t.Fatalf("first member should be host: host=%q member=%q", first.HostID, first.Member.ID)
	}

	second := join(t, e, rid, "bob", "")
	if second.HostID != first.Member.ID {
		t.Fatalf("host should still be alice: host=%q alice=%q", second.HostID, first.Member.ID)
	}
	if second.HostID == second.Member.ID {
		t.Fatal("second member must not be host")
	}
}

// TestHostReassignmentOnHostLeave: when the host leaves, the next member
// becomes host (visible in the RoomState HostID).
func TestHostReassignmentOnHostLeave(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "r2"

	host := join(t, e, rid, "host", "").Member
	guest := join(t, e, rid, "guest", "").Member

	ch, cancel, err := e.Subscribe(rid, guest.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	// Drain initial snapshot; confirm host is host.
	st := latestState(t, ch)
	if st.HostID != host.ID {
		t.Fatalf("HostID = %q, want host %q", st.HostID, host.ID)
	}

	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: host.ID})

	st = drainUntil(t, ch, "host reassigned to guest", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.HostID == guest.ID
	}).(core.RoomState)
	if st.HostID != guest.ID {
		t.Fatalf("after host leave HostID = %q, want guest %q", st.HostID, guest.ID)
	}
	// The new host can now drive playback.
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: guest.ID, Track: track("z")})
	drainUntil(t, ch, "guest-as-host enqueue takes effect", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "z"
	})
}

// TestEmptyRoomGCAfterGrace: last member leaving GCs the room only AFTER the
// grace period — submitting before the grace expires still works; after it,
// the room is gone (ErrUnknownRoom for a non-creating command).
func TestEmptyRoomGCAfterGrace(t *testing.T) {
	const grace = 250 * time.Millisecond
	e, fa, _ := newEngine(t, grace)
	const rid = "gc1"

	m := join(t, e, rid, "solo", "").Member
	ch, cancel0, _ := e.Subscribe(rid, m.ID)

	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: m.ID})
	// Synchronize on the MemberLeft event: once observed, the actor has
	// processed the leave and (room now empty) armed the GC timer. The full
	// grace window remains, so the existence check below cannot race it.
	drainUntil(t, ch, "MemberLeft (GC armed)", func(ev core.Event) bool {
		ml, ok := ev.(core.MemberLeft)
		return ok && ml.MemberID == m.ID
	})
	cancel0()

	// Within grace the room must still exist: a non-creating Subscribe works.
	if _, cancel, err := e.Subscribe(rid, m.ID); err != nil {
		t.Fatalf("room GC'd before grace elapsed: %v", err)
	} else {
		cancel()
	}

	// After the grace period the actor stops and the room is removed.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, err := e.Subscribe(rid, m.ID)
		if errors.Is(err, core.ErrUnknownRoom) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("room not GC'd after grace period")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// StopRoom must have been invoked on teardown.
	if len(fa.CallsFor("StopRoom")) == 0 {
		t.Fatal("StopRoom not called on GC")
	}
}

// TestGCClosesOpenSubscriberChannels: when a room is GC'd after the grace
// period with a subscription still open, that subscriber's event channel must
// be closed (honoring Engine.Subscribe's documented contract), and calling the
// subscription's cancel() afterwards must remain safe (idempotent, no panic,
// no double-close of the already-closed channel).
func TestGCClosesOpenSubscriberChannels(t *testing.T) {
	const grace = 200 * time.Millisecond
	e, fa, _ := newEngine(t, grace)
	const rid = "gcclose"

	m := join(t, e, rid, "solo", "").Member
	ch, cancel, err := e.Subscribe(rid, m.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Empty the room so GC arms; synchronize on MemberLeft so the actor has
	// processed the leave and started the grace timer before we wait it out.
	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: m.ID})
	drainUntil(t, ch, "MemberLeft (GC armed)", func(ev core.Event) bool {
		ml, ok := ev.(core.MemberLeft)
		return ok && ml.MemberID == m.ID
	})

	// The subscription is deliberately left open across GC. Drain whatever
	// is buffered until the channel is observed CLOSED (ok == false). The
	// GC-teardown path must close it; if it did not, this would time out.
	closed := false
	deadline := time.After(3 * time.Second)
	for !closed {
		select {
		case _, ok := <-ch:
			if !ok {
				closed = true
			}
		case <-deadline:
			t.Fatal("subscriber channel not closed after room GC")
		}
	}

	// Confirm the room actually GC'd (StopRoom ran on teardown), not merely
	// that the channel closed for some other reason.
	if len(fa.CallsFor("StopRoom")) == 0 {
		t.Fatal("StopRoom not called: room did not GC")
	}

	// cancel() after GC (channel already closed, room gone) must be safe:
	// no panic, no double-close. Call it more than once for good measure.
	cancel()
	cancel()

	// And the channel is still observably closed (a closed channel keeps
	// yielding ok == false; this also fails loudly if it were re-closed).
	if _, ok := <-ch; ok {
		t.Fatal("event channel not closed after GC + cancel")
	}
}

// TestReconnectWithinGraceKeepsRoom: a member rejoining before the grace
// elapses cancels GC; playback/clock survive (the reconnecting-host case the
// grace period exists for).
func TestReconnectWithinGraceKeepsRoom(t *testing.T) {
	const grace = 300 * time.Millisecond
	e, _, fc := newEngine(t, grace)
	const rid = "reconn"

	host := join(t, e, rid, "host", "").Member
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("keepme")})

	// Subscribe and confirm it's playing.
	ch, cancel, err := e.Subscribe(rid, host.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	st := drainUntil(t, ch, "playing keepme", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "keepme"
	}).(core.RoomState)
	cancel()
	_ = st

	// Host disconnects (room becomes empty, GC armed).
	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: host.ID})
	// Reconnect quickly (within grace).
	time.Sleep(grace / 3)
	rejoin := join(t, e, rid, "host-again", "")
	if rejoin.Err != nil {
		t.Fatalf("reconnect failed: %v", rejoin.Err)
	}

	// Wait longer than the grace; the room must NOT have been GC'd because
	// the rejoin disarmed it. Same track must still be playing.
	time.Sleep(grace)
	fc.advance(time.Second)
	ch2, cancel2, err := e.Subscribe(rid, rejoin.Member.ID)
	if err != nil {
		t.Fatalf("room was GC'd despite reconnect within grace: %v", err)
	}
	defer cancel2()
	st2 := latestState(t, ch2)
	if st2.NowPlaying == nil || st2.NowPlaying.ID != "keepme" {
		t.Fatalf("playback not preserved across reconnect: %+v", st2.NowPlaying)
	}
}

// TestGraceArmsOnlyWhenEmpty: leaving while others remain must NOT arm GC.
func TestGraceArmsOnlyWhenEmpty(t *testing.T) {
	const grace = 80 * time.Millisecond
	e, _, _ := newEngine(t, grace)
	const rid = "notempty"

	a := join(t, e, rid, "a", "").Member
	b := join(t, e, rid, "b", "").Member
	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: a.ID})

	time.Sleep(grace * 3) // well past grace

	// b is still here, so the room must be alive.
	if _, cancel, err := e.Subscribe(rid, b.ID); err != nil {
		t.Fatalf("non-empty room was GC'd: %v", err)
	} else {
		cancel()
	}
}

// TestSubmitUnknownRoom: a non-creating command to a never-created room is
// rejected with ErrUnknownRoom and does not resurrect/create a room.
func TestSubmitUnknownRoom(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	err := e.Submit(context.Background(), core.Play{RoomID: "ghost", By: "nobody"})
	if !errors.Is(err, core.ErrUnknownRoom) {
		t.Fatalf("Submit(Play) to unknown room err = %v, want ErrUnknownRoom", err)
	}
}
