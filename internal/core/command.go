package core

import "time"

// Command is the sealed family of inbound messages a transport submits to the
// engine via Engine.Submit. The unexported isCommand marker keeps the set
// closed to this package so the room actor can exhaustively type-switch.
type Command interface {
	isCommand()
	// roomID returns the room a command targets, used by the engine to route
	// to the correct actor without a type switch.
	roomID() string
}

// JoinRoom requests membership in RoomID under the display name Nick. If the
// room has a password it must match Password. The room is created on the
// first successful join; the first member becomes host. The result (success
// with a freshly assigned MemberID, or an error) is delivered on Reply.
//
// Reply must be a buffered channel (cap >= 1) so the actor never blocks
// delivering the result; the engine validates this.
type JoinRoom struct {
	RoomID   string
	Nick     string
	Password string
	Reply    chan JoinResult
}

// LeaveRoom removes MemberID from RoomID. If the leaver was the host, the host
// is reassigned to the next member; if the room becomes empty it is scheduled
// for GC after the grace period.
type LeaveRoom struct {
	RoomID   string
	MemberID MemberID
}

// EnqueueTrack appends Track to the room queue. Host-only.
type EnqueueTrack struct {
	RoomID string
	By     MemberID
	Track  Track
}

// Play resumes (or starts) playback. Host-only.
type Play struct {
	RoomID string
	By     MemberID
}

// Pause freezes playback at the current clock position. Host-only.
type Pause struct {
	RoomID string
	By     MemberID
}

// Skip advances to the next queued track (or stops if the queue empties).
// Host-only.
type Skip struct {
	RoomID string
	By     MemberID
}

// Seek jumps the current track to Pos. Host-only.
type Seek struct {
	RoomID string
	By     MemberID
	Pos    time.Duration
}

// Reorder moves the queued track at index From to index To. Host-only.
// Indices are into the pending queue (the now-playing track is not part of
// the queue and cannot be reordered).
type Reorder struct {
	RoomID string
	By     MemberID
	From   int
	To     int
}

// SendChat posts Text to the room chat. Any member may send chat (not
// host-locked).
type SendChat struct {
	RoomID string
	By     MemberID
	Text   string
}

func (JoinRoom) isCommand()     {}
func (LeaveRoom) isCommand()    {}
func (EnqueueTrack) isCommand() {}
func (Play) isCommand()         {}
func (Pause) isCommand()        {}
func (Skip) isCommand()         {}
func (Seek) isCommand()         {}
func (Reorder) isCommand()      {}
func (SendChat) isCommand()     {}

func (c JoinRoom) roomID() string     { return c.RoomID }
func (c LeaveRoom) roomID() string    { return c.RoomID }
func (c EnqueueTrack) roomID() string { return c.RoomID }
func (c Play) roomID() string         { return c.RoomID }
func (c Pause) roomID() string        { return c.RoomID }
func (c Skip) roomID() string         { return c.RoomID }
func (c Seek) roomID() string         { return c.RoomID }
func (c Reorder) roomID() string      { return c.RoomID }
func (c SendChat) roomID() string     { return c.RoomID }
