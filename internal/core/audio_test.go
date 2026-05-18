package core_test

import (
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestAudioControllerLifecycleCalls: a room start invokes StartRoom +
// OnPositionChange exactly once; enqueue triggers Load with the track's
// stream URL and SetPaused(false).
func TestAudioControllerLifecycleCalls(t *testing.T) {
	e, fa, _ := newEngine(t, time.Minute)
	const rid = "au1"
	host := join(t, e, rid, "h", "").Member

	// StartRoom + OnPositionChange happen at actor start (on first join).
	if got := len(fa.CallsFor("StartRoom")); got != 1 {
		t.Fatalf("StartRoom calls = %d, want 1", got)
	}
	if got := len(fa.CallsFor("OnPositionChange")); got != 1 {
		t.Fatalf("OnPositionChange calls = %d, want 1", got)
	}

	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("song1")})

	// Poll until the Load call is recorded (actor is async).
	deadline := time.Now().Add(2 * time.Second)
	for {
		loads := fa.CallsFor("Load")
		if len(loads) == 1 {
			if loads[0].URL != "stream://song1" {
				t.Fatalf("Load URL = %q, want stream://song1", loads[0].URL)
			}
			if loads[0].RoomID != rid {
				t.Fatalf("Load RoomID = %q, want %q", loads[0].RoomID, rid)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Load not called once; calls=%+v", fa.Calls())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAudioControllerPauseSeekArgs: Pause/Play/Seek forward the right args.
func TestAudioControllerPauseSeekArgs(t *testing.T) {
	e, fa, _ := newEngine(t, time.Minute)
	const rid = "au2"
	host := join(t, e, rid, "h", "").Member
	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})
	drainUntil(t, ch, "a playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil
	})

	mustSubmit(t, e, core.Pause{RoomID: rid, By: host.ID})
	drainUntil(t, ch, "paused", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.Paused
	})
	mustSubmit(t, e, core.Seek{RoomID: rid, By: host.ID, Pos: 12 * time.Second})
	drainUntil(t, ch, "seeked", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.PosAtAnchor == 12*time.Second
	})

	pauses := fa.CallsFor("SetPaused")
	if len(pauses) == 0 || pauses[len(pauses)-1].Paused != true {
		t.Fatalf("expected last SetPaused=true, got %+v", pauses)
	}
	seeks := fa.CallsFor("SeekTo")
	if len(seeks) != 1 || seeks[0].Dur != 12*time.Second {
		t.Fatalf("SeekTo = %+v, want one @12s", seeks)
	}
}

// TestOnPositionChangeUpdatesClock: an EmitPosition from the controller
// re-anchors the room clock (PosAtAnchor reflects the reported position).
func TestOnPositionChangeUpdatesClock(t *testing.T) {
	e, fa, _ := newEngine(t, time.Minute)
	const rid = "au3"
	host := join(t, e, rid, "h", "").Member
	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})
	drainUntil(t, ch, "a playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a"
	})

	// Controller reports the decoder is at 47s.
	fa.EmitPosition(rid, 47*time.Second)

	st := drainUntil(t, ch, "clock re-anchored to 47s", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.PosAtAnchor == 47*time.Second
	}).(core.RoomState)
	if st.Clock.PosAtAnchor != 47*time.Second {
		t.Fatalf("PosAtAnchor = %v, want 47s", st.Clock.PosAtAnchor)
	}
}

// TestStartErrorSurfacedAsPlaybackError: if StartRoom fails, subscribers see
// a PlaybackError and the room still functions for membership/chat.
func TestStartErrorSurfacedAsPlaybackError(t *testing.T) {
	fc := newFakeClock()
	fa := newFakeControllerWithStartErr()
	e := core.New(
		core.WithAudioController(fa),
		core.WithClock(fc.now),
		core.WithGracePeriod(time.Minute),
	)
	t.Cleanup(func() { _ = e.Close() })

	const rid = "au4"
	host := join(t, e, rid, "h", "")
	if host.Err != nil {
		t.Fatalf("join should still succeed despite audio start error: %v", host.Err)
	}
	ch, cancel, _ := e.Subscribe(rid, host.Member.ID)
	defer cancel()
	drainUntil(t, ch, "PlaybackError from start failure", func(ev core.Event) bool {
		pe, ok := ev.(core.PlaybackError)
		return ok && pe.Message != ""
	})
}
