package core

import "time"

// MemberID uniquely identifies a member within the process for the lifetime
// of their session. It is assigned by the engine on a successful JoinRoom and
// is opaque to transports.
type MemberID string

// Member is a participant in a room. Identity is the server-assigned ID; Nick
// is the user-chosen display name and need not be unique.
type Member struct {
	ID   MemberID
	Nick string
}

// Track is the core's own minimal view of a playable item. It is deliberately
// decoupled from internal/source/subsonic: the composition root maps Subsonic
// search results onto this type so the core never imports a source package.
//
// StreamURL is an opaque, already-authenticated URL the AudioController hands
// to mpv's loadfile; the core never fetches it.
type Track struct {
	ID       string
	Title    string
	Artist   string
	Album    string
	Duration time.Duration
	// StreamURL is the authenticated source URL handed to the AudioController.
	StreamURL string
	// AddedBy records which member enqueued the track (for UI attribution).
	AddedBy MemberID
}

// JoinResult is returned to a JoinRoom submitter over its Reply channel. On
// success Err is nil and Member/HostID/RoomID are populated; on failure (e.g.
// wrong password) Err is non-nil and no membership was created.
type JoinResult struct {
	RoomID string
	Member Member
	// HostID is the host at the moment of joining (may be the joiner itself
	// if they are the first member).
	HostID MemberID
	Err    error
}

// PlaybackClock is the minimal authoritative playback state, owned by the
// room actor and embedded in every RoomState. It lets a transport animate a
// progress bar locally with no per-tick round-trip: a freshly received Anchor
// is interpreted via the consumer's own time.Since, so absolute clock offset
// between server and client is irrelevant.
//
// The struct is Phase-2-forward-compatible: a future estimated network offset
// can be added inside Now without changing the wire shape consumers depend on.
type PlaybackClock struct {
	// TrackID is the ID of the track this clock refers to; empty when nothing
	// is playing.
	TrackID string
	// Paused freezes the clock at PosAtAnchor.
	Paused bool
	// PosAtAnchor is the playback position captured at the Anchor instant.
	PosAtAnchor time.Duration
	// Anchor is the server monotonic timestamp at which PosAtAnchor was
	// captured (always taken from time.Now, which carries a monotonic
	// reading, so Now is immune to wall-clock adjustments).
	Anchor time.Time
}

// Now returns the current playback position. When paused it is frozen at
// PosAtAnchor; otherwise it advances by the monotonic time elapsed since the
// anchor instant.
//
// By design Now uses the real monotonic clock (time.Since) and is therefore
// NOT simulatable: engine.WithClock only redirects the actor's anchor source
// (the time the Anchor field is stamped with), it does not and cannot redirect
// the time.Since here. A Phase-2 simulated-time test must not expect an
// injected clock to drive Now's elapsed term — it would silently assert
// garbage. Drive Now deterministically by constructing a PlaybackClock with an
// Anchor relative to a real time.Now() instead (see clock_test.go).
func (c PlaybackClock) Now() time.Duration {
	if c.Paused {
		return c.PosAtAnchor
	}
	return c.PosAtAnchor + time.Since(c.Anchor)
}

// Room is an immutable snapshot of a room's state, as carried by a RoomState
// event. The live, mutable state lives only on the room actor goroutine; this
// is a defensive copy safe to read from any goroutine.
type Room struct {
	ID         string
	Members    []Member
	Queue      []Track
	NowPlaying *Track
	Clock      PlaybackClock
	HostID     MemberID
}
