package core_test

import (
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

func ids(ts []core.Track) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.ID
	}
	return out
}

func eqIDs(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestEnqueueAutoStartsAndQueues: first enqueue auto-plays; subsequent ones
// queue behind the now-playing track.
func TestEnqueueAutoStartsAndQueues(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "q1"
	host := join(t, e, rid, "h", "").Member
	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})
	st := drainUntil(t, ch, "a now playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a"
	}).(core.RoomState)
	if len(st.Queue) != 0 {
		t.Fatalf("queue should be empty (a is now-playing), got %v", ids(st.Queue))
	}

	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("b")})
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("c")})
	st = drainUntil(t, ch, "queue [b c]", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && eqIDs(ids(rs.Queue), "b", "c")
	}).(core.RoomState)
	if st.NowPlaying.ID != "a" {
		t.Fatalf("now-playing changed unexpectedly: %q", st.NowPlaying.ID)
	}
	// AddedBy attribution recorded.
	if st.Queue[0].AddedBy != host.ID {
		t.Fatalf("AddedBy = %q, want host %q", st.Queue[0].AddedBy, host.ID)
	}
}

// TestSkipTransitionsAndQueueEmpty: skipping advances NowPlaying through the
// queue and emits QueueEmpty once exhausted.
func TestSkipTransitionsAndQueueEmpty(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "q2"
	host := join(t, e, rid, "h", "").Member
	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	for _, id := range []string{"a", "b"} {
		mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track(id)})
	}
	drainUntil(t, ch, "a playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a"
	})

	// Skip a -> b.
	mustSubmit(t, e, core.Skip{RoomID: rid, By: host.ID})
	drainUntil(t, ch, "b playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "b"
	})

	// Skip b -> nothing: QueueEmpty + NowPlaying nil.
	mustSubmit(t, e, core.Skip{RoomID: rid, By: host.ID})
	drainUntil(t, ch, "QueueEmpty", func(ev core.Event) bool {
		_, ok := ev.(core.QueueEmpty)
		return ok
	})
	st := drainUntil(t, ch, "now-playing cleared", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying == nil
	}).(core.RoomState)
	if st.Clock.TrackID != "" {
		t.Fatalf("clock not reset after exhaustion: %+v", st.Clock)
	}
}

// TestReorderQueue table-drives reorder correctness against the pending queue
// (now-playing is not reorderable).
func TestReorderQueue(t *testing.T) {
	tests := []struct {
		name     string
		from, to int
		want     []string // expected queue order after reorder (queue only)
	}{
		{"move first to last", 0, 2, []string{"c", "d", "b"}},
		{"move last to first", 2, 0, []string{"d", "b", "c"}},
		{"adjacent swap", 0, 1, []string{"c", "b", "d"}},
		{"no-op same index", 1, 1, []string{"b", "c", "d"}},
		{"out of range from", 9, 0, []string{"b", "c", "d"}},
		{"out of range to", 0, 9, []string{"b", "c", "d"}},
		{"negative index", -1, 0, []string{"b", "c", "d"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, _, _ := newEngine(t, time.Minute)
			const rid = "q3"
			host := join(t, e, rid, "h", "").Member
			ch, cancel, _ := e.Subscribe(rid, host.ID)
			defer cancel()

			// a auto-plays; b,c,d form the pending queue.
			for _, id := range []string{"a", "b", "c", "d"} {
				mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track(id)})
			}
			drainUntil(t, ch, "queue [b c d]", func(ev core.Event) bool {
				rs, ok := ev.(core.RoomState)
				return ok && eqIDs(ids(rs.Queue), "b", "c", "d")
			})

			mustSubmit(t, e, core.Reorder{RoomID: rid, By: host.ID, From: tc.from, To: tc.to})

			// The actor processes commands strictly in order. Submit a
			// trailing chat and wait for it: once observed, the reorder
			// (valid OR rejected no-op) has definitely been applied. Then
			// read authoritative state from a fresh subscription snapshot
			// (invalid reorders emit no RoomState by design).
			mustSubmit(t, e, core.SendChat{RoomID: rid, By: host.ID, Text: "barrier"})
			drainUntil(t, ch, "reorder barrier", func(ev core.Event) bool {
				cp, ok := ev.(core.ChatPosted)
				return ok && cp.Text == "barrier"
			})
			schk, ccancel, _ := e.Subscribe(rid, host.ID)
			defer ccancel()
			st := recvTimeout(t, schk, "post-reorder snapshot").(core.RoomState)
			if !eqIDs(ids(st.Queue), tc.want...) {
				t.Fatalf("queue = %v, want %v", ids(st.Queue), tc.want)
			}
			// now-playing must remain 'a' regardless.
			if st.NowPlaying == nil || st.NowPlaying.ID != "a" {
				t.Fatalf("now-playing disturbed by reorder: %+v", st.NowPlaying)
			}
		})
	}
}

// TestPlayPauseSemantics: Play on an idle room with a queue starts playback;
// Pause then Play toggles the clock paused flag without changing the track.
func TestPlayPauseSemantics(t *testing.T) {
	e, fa, _ := newEngine(t, time.Minute)
	const rid = "q4"
	host := join(t, e, rid, "h", "").Member
	ch, cancel, _ := e.Subscribe(rid, host.ID)
	defer cancel()

	// Enqueue auto-starts 'a'. Pause it.
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})
	drainUntil(t, ch, "a playing", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a"
	})
	mustSubmit(t, e, core.Pause{RoomID: rid, By: host.ID})
	drainUntil(t, ch, "paused", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.Paused
	})
	// Play resumes (clock.Paused=false), same track.
	mustSubmit(t, e, core.Play{RoomID: rid, By: host.ID})
	st := drainUntil(t, ch, "resumed", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && !rs.Clock.Paused && rs.NowPlaying != nil
	}).(core.RoomState)
	if st.NowPlaying.ID != "a" {
		t.Fatalf("track changed across pause/play: %q", st.NowPlaying.ID)
	}

	// Controller saw SetPaused(true) then SetPaused(false).
	var seq []bool
	for _, c := range fa.CallsFor("SetPaused") {
		seq = append(seq, c.Paused)
	}
	// Last two SetPaused calls should be true,false (initial auto-start may
	// also call SetPaused(false)).
	if len(seq) < 2 || seq[len(seq)-2] != true || seq[len(seq)-1] != false {
		t.Fatalf("SetPaused sequence = %v, want ...true,false", seq)
	}
}
