package core

import "time"

// Event is the sealed family of outbound messages the engine fans out to a
// room's subscribers. The unexported isEvent marker keeps the set closed to
// this package so consumers can exhaustively type-switch.
type Event interface {
	isEvent()
}

// RoomState is a full, self-contained snapshot of a room. It is sent to every
// new subscriber immediately on Subscribe and re-broadcast whenever room
// state changes, so a transport can render purely from the latest snapshot
// without accumulating deltas.
type RoomState struct {
	RoomID     string
	Members    []Member
	Queue      []Track
	NowPlaying *Track
	Clock      PlaybackClock
	HostID     MemberID
}

// ChatPosted is broadcast when a member sends chat.
type ChatPosted struct {
	RoomID string
	From   MemberID
	Nick   string
	Text   string
	At     time.Time
}

// MemberJoined is broadcast when a member successfully joins.
type MemberJoined struct {
	RoomID string
	Member Member
}

// MemberLeft is broadcast when a member leaves (explicitly or via teardown).
type MemberLeft struct {
	RoomID   string
	MemberID MemberID
	Nick     string
}

// PlaybackError surfaces a problem to subscribers. Member, when non-empty,
// scopes the error to the member who caused it (e.g. a non-host attempting a
// host-locked command); transports may choose to show member-scoped errors
// only to that member.
type PlaybackError struct {
	RoomID  string
	Member  MemberID
	Message string
}

// AudioMount carries the listener-facing mount URL for the room's audio
// stream, emitted once the AudioController has started the room.
type AudioMount struct {
	RoomID   string
	MountURL string
}

// QueueEmpty is broadcast when playback exhausts the queue (the last track
// finished or was skipped and nothing remains).
type QueueEmpty struct {
	RoomID string
}

func (RoomState) isEvent()     {}
func (ChatPosted) isEvent()    {}
func (MemberJoined) isEvent()  {}
func (MemberLeft) isEvent()    {}
func (PlaybackError) isEvent() {}
func (AudioMount) isEvent()    {}
func (QueueEmpty) isEvent()    {}
