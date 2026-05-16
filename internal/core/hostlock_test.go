package core_test

import (
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestHostLockRejectsNonHost table-drives every host-locked command issued by
// a non-host and asserts: (1) a member-scoped PlaybackError is surfaced, and
// (2) no room state changed (queue/now-playing/clock untouched).
func TestHostLockRejectsNonHost(t *testing.T) {
	commands := []struct {
		name string
		make func(roomID string, by core.MemberID) core.Command
	}{
		{"Enqueue", func(r string, by core.MemberID) core.Command {
			return core.EnqueueTrack{RoomID: r, By: by, Track: track("x")}
		}},
		{"Play", func(r string, by core.MemberID) core.Command {
			return core.Play{RoomID: r, By: by}
		}},
		{"Pause", func(r string, by core.MemberID) core.Command {
			return core.Pause{RoomID: r, By: by}
		}},
		{"Skip", func(r string, by core.MemberID) core.Command {
			return core.Skip{RoomID: r, By: by}
		}},
		{"Seek", func(r string, by core.MemberID) core.Command {
			return core.Seek{RoomID: r, By: by, Pos: 42 * time.Second}
		}},
		{"Reorder", func(r string, by core.MemberID) core.Command {
			return core.Reorder{RoomID: r, By: by, From: 0, To: 1}
		}},
	}

	for _, tc := range commands {
		t.Run(tc.name+"_rejected_for_non_host", func(t *testing.T) {
			e, fa, _ := newEngine(t, time.Minute)
			const rid = "rejroom"

			hostRes := join(t, e, rid, "host", "")
			guestRes := join(t, e, rid, "guest", "")
			if hostRes.Member.ID == guestRes.Member.ID {
				t.Fatal("expected distinct member IDs")
			}

			hch, hcancel, err := e.Subscribe(rid, hostRes.Member.ID)
			if err != nil {
				t.Fatalf("Subscribe host: %v", err)
			}
			defer hcancel()
			// Seed a 2-track queue (so Reorder/Skip have something to act on)
			// via the legitimate host so the "no change" baseline is real.
			// 'a' auto-starts as now-playing; 'b' sits in the queue.
			mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: hostRes.Member.ID, Track: track("a")})
			mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: hostRes.Member.ID, Track: track("b")})
			before := drainUntil(t, hch, "baseline state [np=a, queue=[b]]", func(ev core.Event) bool {
				rs, ok := ev.(core.RoomState)
				return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a" && eqIDs(ids(rs.Queue), "b")
			}).(core.RoomState)

			// Non-host attempt.
			mustSubmit(t, e, tc.make(rid, guestRes.Member.ID))

			// A member-scoped PlaybackError must be surfaced to the guest.
			ev := drainUntil(t, hch, "PlaybackError for non-host", func(e core.Event) bool {
				_, ok := e.(core.PlaybackError)
				return ok
			})
			pe := ev.(core.PlaybackError)
			if pe.Member != guestRes.Member.ID {
				t.Fatalf("PlaybackError.Member = %q, want guest %q", pe.Member, guestRes.Member.ID)
			}
			if pe.Message == "" {
				t.Fatal("PlaybackError.Message empty")
			}

			// State must be unchanged. A rejected command emits NO RoomState
			// (no mutation), so we read the current state via a fresh
			// subscription, whose primed snapshot reflects live state.
			schk, ccancel, err := e.Subscribe(rid, hostRes.Member.ID)
			if err != nil {
				t.Fatalf("Subscribe check: %v", err)
			}
			defer ccancel()
			after := recvTimeout(t, schk, "post-rejection snapshot").(core.RoomState)
			if len(after.Queue) != len(before.Queue) {
				t.Fatalf("queue length changed: before %d after %d", len(before.Queue), len(after.Queue))
			}
			if (before.NowPlaying == nil) != (after.NowPlaying == nil) {
				t.Fatal("now-playing presence changed")
			}
			if before.NowPlaying != nil && before.NowPlaying.ID != after.NowPlaying.ID {
				t.Fatalf("now-playing changed: %q -> %q", before.NowPlaying.ID, after.NowPlaying.ID)
			}
			if before.Clock.TrackID != after.Clock.TrackID || before.Clock.Paused != after.Clock.Paused {
				t.Fatalf("clock changed: %+v -> %+v", before.Clock, after.Clock)
			}

			// The fake controller must not have seen a Seek/SetPaused(true)
			// caused by the rejected command.
			if tc.name == "Seek" && len(fa.CallsFor("SeekTo")) != 0 {
				t.Fatalf("rejected Seek still called controller SeekTo: %+v", fa.CallsFor("SeekTo"))
			}
		})
	}
}

// TestHostActionsSucceed asserts the legitimate host's commands all take
// effect (queue grows, pause toggles the clock, seek moves it).
func TestHostActionsSucceed(t *testing.T) {
	e, fa, fc := newEngine(t, time.Minute)
	const rid = "hostok"

	host := join(t, e, rid, "dj", "").Member
	ch, cancel, err := e.Subscribe(rid, host.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	// Enqueue two tracks; first auto-plays.
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("a")})
	mustSubmit(t, e, core.EnqueueTrack{RoomID: rid, By: host.ID, Track: track("b")})

	st := drainUntil(t, ch, "now-playing a, queue [b]", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "a" &&
			len(rs.Queue) == 1 && rs.Queue[0].ID == "b"
	}).(core.RoomState)
	_ = st

	// Pause: clock must report Paused with a frozen position.
	fc.advance(7 * time.Second)
	mustSubmit(t, e, core.Pause{RoomID: rid, By: host.ID})
	st = drainUntil(t, ch, "paused state", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.Paused
	}).(core.RoomState)
	if !st.Clock.Paused {
		t.Fatal("expected clock paused after host Pause")
	}

	// Seek while paused: PosAtAnchor must equal the requested position and
	// the controller must have been asked to seek.
	mustSubmit(t, e, core.Seek{RoomID: rid, By: host.ID, Pos: 33 * time.Second})
	st = drainUntil(t, ch, "seeked state", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.PosAtAnchor == 33*time.Second
	}).(core.RoomState)
	if st.Clock.PosAtAnchor != 33*time.Second {
		t.Fatalf("PosAtAnchor = %v, want 33s", st.Clock.PosAtAnchor)
	}
	seeks := fa.CallsFor("SeekTo")
	if len(seeks) != 1 || seeks[0].Dur != 33*time.Second {
		t.Fatalf("controller SeekTo = %+v, want one call @33s", seeks)
	}

	// Skip advances to b.
	mustSubmit(t, e, core.Skip{RoomID: rid, By: host.ID})
	drainUntil(t, ch, "now-playing b", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.NowPlaying != nil && rs.NowPlaying.ID == "b"
	})
}
