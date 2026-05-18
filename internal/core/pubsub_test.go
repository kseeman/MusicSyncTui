package core_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestSubscribeReceivesSnapshot: a brand-new subscriber's first event is a
// RoomState reflecting current membership/queue, plus an AudioMount (the fake
// controller returns a mount URL).
func TestSubscribeReceivesSnapshot(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ps1"
	host := join(t, e, rid, "h", "").Member
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})

	ch, cancel, err := e.Subscribe(rid, host.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	first := recvTimeout(t, ch, "initial snapshot")
	rs, ok := first.(core.RoomState)
	if !ok {
		t.Fatalf("first event = %T, want RoomState", first)
	}
	if rs.RoomID != rid {
		t.Fatalf("snapshot RoomID = %q, want %q", rs.RoomID, rid)
	}
	if len(rs.Members) != 1 || rs.Members[0].ID != host.ID {
		t.Fatalf("snapshot members = %+v, want [host]", rs.Members)
	}
	if rs.HostID != host.ID {
		t.Fatalf("snapshot HostID = %q, want %q", rs.HostID, host.ID)
	}
	// The latched mount is replayed to the new subscriber.
	drainUntil(t, ch, "AudioMount", func(ev core.Event) bool {
		am, ok := ev.(core.AudioMount)
		return ok && am.RoomID == rid && am.MountURL != ""
	})
}

// TestBroadcastToAllSubscribers: an event is delivered to every subscriber.
func TestBroadcastToAllSubscribers(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ps2"
	host := join(t, e, rid, "h", "").Member
	guest := join(t, e, rid, "g", "").Member

	chA, cancelA, _ := e.Subscribe(rid, host.ID)
	defer cancelA()
	chB, cancelB, _ := e.Subscribe(rid, guest.ID)
	defer cancelB()

	mustSubmit(t, e, core.SendChat{RoomID: rid, By: guest.ID, Text: "hello room"})

	for name, ch := range map[string]<-chan core.Event{"A": chA, "B": chB} {
		ev := drainUntil(t, ch, "ChatPosted on "+name, func(ev core.Event) bool {
			_, ok := ev.(core.ChatPosted)
			return ok
		})
		cp := ev.(core.ChatPosted)
		if cp.Text != "hello room" || cp.From != guest.ID || cp.Nick != "g" {
			t.Fatalf("subscriber %s ChatPosted = %+v", name, cp)
		}
	}
}

// TestDropOnFullDoesNotBlockActor verifies the per-subscriber drop-on-full
// contract: a subscriber that NEVER drains must not (a) stall the room actor
// nor (b) starve a healthy peer that DOES keep draining.
//
// Determinism note. The earlier version of this test fired a burst of 500
// chats then raced a single terminal SENTINEL against an unsynchronized
// drainer goroutine. That is a flaky assertion, not a bug: the healthy
// subscriber's own 64-slot buffer (subBuffer) legitimately overflows during a
// tight burst because room.broadcast applies `select { case ch<-e: default }`
// to EVERY subscriber (the healthy one included). A specific late event being
// delivered to a busy-but-unsynchronized peer is therefore not guaranteed by
// the contract, so the terminal-SENTINEL assertion could fail (~20%) even
// though the product is correct.
//
// This version removes the race entirely. The healthy subscriber is drained
// by a goroutine that echoes every numbered chat it sees back to the test on a
// channel. The test advances a watermark one event at a time and BLOCKS until
// the drainer has reported reaching that exact watermark before sending the
// next event. Because the healthy subscriber is provably kept caught up at
// every step (its buffer is never allowed to fill: the drainer demonstrably
// consumes watermark i before watermark i+1 is ever broadcast), each watermark
// event is guaranteed to be deliverable to it. No sleep-as-sync, no reliance
// on goroutine scheduling within a deadline — every step is gated on an
// explicit synchronization barrier with a generous (CPU-contention-proof)
// timeout.
//
// It still genuinely catches real defects:
//   - If the never-draining stuck subscriber could wedge the actor, the
//     cmd channel would back up and Submit would block: the per-call deadline
//     and the watermark barrier both fail.
//   - If a stuck peer could starve a healthy peer, the drainer would stop
//     reporting watermarks and the barrier would time out.
func TestDropOnFullDoesNotBlockActor(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ps3"
	host := join(t, e, rid, "h", "").Member

	// Stuck subscriber: subscribe, never read. Its 64-slot buffer fills
	// almost immediately and stays full for the rest of the test, exercising
	// the drop-on-full path for that subscriber on every broadcast.
	stuckCh, stuckCancel, err := e.Subscribe(rid, host.ID)
	if err != nil {
		t.Fatalf("Subscribe stuck: %v", err)
	}
	defer stuckCancel()
	_ = stuckCh // intentionally never drained

	// Healthy subscriber: drained continuously. The drainer reports each
	// numbered chat it observes so the test can synchronize on real progress
	// instead of guessing with sleeps.
	liveCh, liveCancel, _ := e.Subscribe(rid, host.ID)
	defer liveCancel()
	seen := make(chan int, 1024)       // numbered chats the healthy peer received
	stopDrainer := make(chan struct{}) // closed on test exit to stop the drainer
	defer close(stopDrainer)
	go func() {
		for ev := range liveCh {
			cp, ok := ev.(core.ChatPosted)
			if !ok {
				continue // skip RoomState/AudioMount churn
			}
			var idx int
			if _, perr := fmt.Sscanf(cp.Text, "msg-%d", &idx); perr != nil {
				continue
			}
			select {
			case seen <- idx:
			case <-stopDrainer:
				return
			}
		}
	}()

	const n = 500
	// maxSeen is the highest numbered chat the healthy peer has reported.
	// Tracking the max (rather than requiring an exact match) tolerates the
	// drainer reporting a few buffered earlier events first and never blocks
	// the test on an out-of-order report.
	maxSeen := -1
	awaitWatermark := func(w int) {
		t.Helper()
		// Generous deadline: this gates on the actor processing a single
		// SendChat and the healthy peer draining one event. 5s is orders of
		// magnitude above that even under heavy CPU contention / -race; it
		// only trips if the actor is genuinely wedged or the healthy peer is
		// genuinely starved by the stuck peer.
		deadline := time.After(5 * time.Second)
		for maxSeen < w {
			select {
			case idx := <-seen:
				if idx > maxSeen {
					maxSeen = idx
				}
			case <-deadline:
				t.Fatalf("healthy subscriber stalled at watermark %d (max seen %d): "+
					"stuck peer wedged the actor or starved the healthy peer", w, maxSeen)
			}
		}
	}

	for i := 0; i < n; i++ {
		// Every Submit must return promptly. If the never-drained stuck
		// subscriber could block the actor, the cmd channel would back up
		// and this would hang until the context deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := e.Submit(ctx, core.SendChat{
			RoomID: rid, By: host.ID, Text: fmt.Sprintf("msg-%d", i),
		})
		cancel()
		if err != nil {
			t.Fatalf("Submit chat %d blocked/failed (stuck subscriber stalled the actor?): %v", i, err)
		}
		// Synchronize: do not broadcast the next event until the healthy
		// peer has demonstrably observed this one. This keeps its buffer
		// from ever overflowing, so the contract ("a healthy peer that keeps
		// reading is never starved by a stuck peer") is asserted
		// deterministically rather than raced.
		awaitWatermark(i)
	}

	// Final barrier: a fresh event after full synchronization is still
	// delivered to the healthy peer (the actor is alive and fanning out).
	mustSubmit(t, e, core.SendChat{RoomID: rid, By: host.ID, Text: fmt.Sprintf("msg-%d", n)})
	awaitWatermark(n)
}

// TestCancelIdempotentAndRemovesSubscriber: cancel closes the channel, is
// safe to call repeatedly, and removes the subscriber so it stops receiving.
func TestCancelIdempotentAndRemovesSubscriber(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ps4"
	host := join(t, e, rid, "h", "").Member

	keepCh, keepCancel, _ := e.Subscribe(rid, host.ID)
	defer keepCancel()

	ch, cancel, err := e.Subscribe(rid, host.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	// Drain the initial snapshot first.
	recvTimeout(t, ch, "initial snapshot")

	cancel()
	// Idempotent: further calls must not panic or block.
	cancel()
	cancel()

	// Channel must be closed (drains then yields zero-value, ok=false).
	closed := false
	deadline := time.After(2 * time.Second)
	for !closed {
		select {
		case _, ok := <-ch:
			if !ok {
				closed = true
			}
		case <-deadline:
			t.Fatal("cancelled subscriber channel never closed")
		}
	}

	// After cancel, new events go only to the surviving subscriber.
	mustSubmit(t, e, core.SendChat{RoomID: rid, By: host.ID, Text: "after-cancel"})
	drainUntil(t, keepCh, "surviving subscriber still gets events", func(ev core.Event) bool {
		cp, ok := ev.(core.ChatPosted)
		return ok && cp.Text == "after-cancel"
	})
}

// TestMemberJoinLeaveEvents: MemberJoined / MemberLeft are broadcast.
func TestMemberJoinLeaveEvents(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ps5"
	host := join(t, e, rid, "host", "").Member

	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	guest := join(t, e, rid, "guest", "").Member
	ev := drainUntil(t, ch, "MemberJoined", func(ev core.Event) bool {
		mj, ok := ev.(core.MemberJoined)
		return ok && mj.Member.ID == guest.ID
	})
	if ev.(core.MemberJoined).Member.Nick != "guest" {
		t.Fatalf("MemberJoined nick = %q", ev.(core.MemberJoined).Member.Nick)
	}

	mustSubmit(t, e, core.LeaveRoom{RoomID: rid, MemberID: guest.ID})
	ev = drainUntil(t, ch, "MemberLeft", func(ev core.Event) bool {
		ml, ok := ev.(core.MemberLeft)
		return ok && ml.MemberID == guest.ID
	})
	if ev.(core.MemberLeft).Nick != "guest" {
		t.Fatalf("MemberLeft nick = %q, want guest", ev.(core.MemberLeft).Nick)
	}
}
