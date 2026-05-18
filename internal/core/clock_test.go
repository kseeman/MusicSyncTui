package core_test

import (
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestPlaybackClockNow exercises the pure clock math directly (no actor) so
// it is fully deterministic: Anchor is set relative to time.Now() and the
// tolerance absorbs the sub-millisecond elapsed during the call.
func TestPlaybackClockNow(t *testing.T) {
	const tol = 50 * time.Millisecond

	tests := []struct {
		name  string
		clock core.PlaybackClock
		want  time.Duration
		exact bool // true => paused, result must equal want exactly
	}{
		{
			name:  "paused returns PosAtAnchor exactly, ignoring elapsed",
			clock: core.PlaybackClock{Paused: true, PosAtAnchor: 90 * time.Second, Anchor: time.Now().Add(-time.Hour)},
			want:  90 * time.Second,
			exact: true,
		},
		{
			name:  "paused at zero",
			clock: core.PlaybackClock{Paused: true, PosAtAnchor: 0, Anchor: time.Now().Add(-time.Hour)},
			want:  0,
			exact: true,
		},
		{
			name:  "playing from start, anchor=now -> ~0",
			clock: core.PlaybackClock{Paused: false, PosAtAnchor: 0, Anchor: time.Now()},
			want:  0,
		},
		{
			name:  "playing, 10s elapsed since anchor",
			clock: core.PlaybackClock{Paused: false, PosAtAnchor: 0, Anchor: time.Now().Add(-10 * time.Second)},
			want:  10 * time.Second,
		},
		{
			name:  "playing after a seek: PosAtAnchor=120s, 3s elapsed -> 123s",
			clock: core.PlaybackClock{Paused: false, PosAtAnchor: 120 * time.Second, Anchor: time.Now().Add(-3 * time.Second)},
			want:  123 * time.Second,
		},
		{
			name:  "track change resets to ~0 (fresh anchor, zero pos)",
			clock: core.PlaybackClock{TrackID: "t2", Paused: false, PosAtAnchor: 0, Anchor: time.Now()},
			want:  0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.clock.Now()
			if tc.exact {
				if got != tc.want {
					t.Fatalf("Now() = %v, want exactly %v", got, tc.want)
				}
				return
			}
			diff := got - tc.want
			if diff < 0 {
				diff = -diff
			}
			if diff > tol {
				t.Fatalf("Now() = %v, want %v (±%v)", got, tc.want, tol)
			}
		})
	}
}

// TestPlaybackClockMonotonicAdvance asserts the clock strictly advances while
// playing and freezes the instant it is paused.
func TestPlaybackClockMonotonicAdvance(t *testing.T) {
	c := core.PlaybackClock{Anchor: time.Now()}
	a := c.Now()
	time.Sleep(5 * time.Millisecond)
	b := c.Now()
	if !(b >= a) {
		t.Fatalf("playing clock went backwards: %v then %v", a, b)
	}

	// Pause: capture position, freeze.
	c.PosAtAnchor = c.Now()
	c.Paused = true
	c.Anchor = time.Now()
	p1 := c.Now()
	time.Sleep(5 * time.Millisecond)
	p2 := c.Now()
	if p1 != p2 {
		t.Fatalf("paused clock advanced: %v then %v", p1, p2)
	}
}
