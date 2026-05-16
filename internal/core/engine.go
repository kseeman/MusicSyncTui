package core

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Sentinel errors. Errors.Is-comparable so transports can branch on them.
var (
	// ErrWrongPassword is delivered on a JoinResult when the supplied room
	// password does not match; no membership is created.
	ErrWrongPassword = errors.New("core: wrong room password")
	// ErrEmptyRoomID is returned by Submit/Subscribe for a blank room ID.
	ErrEmptyRoomID = errors.New("core: empty room ID")
	// ErrJoinReplyUnbuffered is returned by Submit when a JoinRoom carries a
	// nil or unbuffered Reply channel (which could deadlock the actor).
	ErrJoinReplyUnbuffered = errors.New("core: JoinRoom.Reply must be a buffered channel")
	// ErrUnknownRoom is returned when a non-creating command targets a room
	// that does not exist (or was already GC'd).
	ErrUnknownRoom = errors.New("core: unknown room")
	// ErrEngineClosed is returned once the engine has been shut down.
	ErrEngineClosed = errors.New("core: engine closed")
	// ErrRoomAdmissionDenied is returned by Submit when a new-room creation is
	// refused by an injected admission hook (resource cap / rate limit). It is
	// returned ONLY for commands that would create a room (JoinRoom of an
	// unknown room); joining an existing room is never gated. The core stays
	// transport-agnostic: the hook is a plain func injected by the composition
	// root, so no config/limiter import enters this package.
	ErrRoomAdmissionDenied = errors.New("core: room admission denied (server at capacity or rate limited)")
)

// Engine is the transport-agnostic command sink / event source. A transport
// submits Commands and subscribes to a room's Event stream; it never touches
// room internals. The zero value is not usable — construct via New.
type Engine interface {
	// Submit routes c to its target room's actor. JoinRoom creates the room
	// if absent; other commands require an existing room. Submit returns once
	// the command is accepted by the actor (or ctx is done / the engine is
	// closed); it does not wait for the command to be applied. Host-lock is
	// enforced by the actor, surfaced as a PlaybackError event, not as a
	// Submit error.
	Submit(ctx context.Context, c Command) error

	// Subscribe registers m as a subscriber of roomID and returns a buffered
	// receive-only event channel plus an idempotent cancel func. The channel
	// is primed with a RoomState snapshot (and AudioMount if known). The
	// channel is closed by cancel or when the room is GC'd. Fan-out is
	// drop-on-full: a consumer that stops draining only loses its own events.
	Subscribe(roomID string, m MemberID) (<-chan Event, func(), error)

	// Close stops every room actor and releases resources. Idempotent.
	Close() error
}

// Option configures an engine at construction.
type Option func(*engine)

// WithAudioController injects the AudioController the room actors drive. If
// unset, a no-op controller is used (rooms run with no audio backend).
func WithAudioController(a AudioController) Option {
	return func(e *engine) { e.audio = a }
}

// WithGracePeriod sets how long an empty room lingers before GC. A
// reconnecting host within this window keeps the room (and its playback).
// Defaults to 30s; tests inject a tiny value for determinism.
func WithGracePeriod(d time.Duration) Option {
	return func(e *engine) { e.grace = d }
}

// WithRoomAdmission injects a hook consulted exactly once whenever a brand-new
// room is about to be created (a JoinRoom for a room that does not yet exist).
// Returning a non-nil error refuses creation and Submit returns
// ErrRoomAdmissionDenied; joining an EXISTING room never calls the hook. The
// hook runs while the registry lock is held, so it must be cheap and
// non-blocking (a cap check / token-bucket Allow — exactly what the
// composition root injects). It receives the room ID. A nil hook (default)
// admits every room.
//
// This keeps internal/core transport-agnostic and stdlib-only: the hook is a
// plain func value, so the resource-cap / rate-limit machinery and its config
// live entirely outside this package.
func WithRoomAdmission(f func(roomID string) error) Option {
	return func(e *engine) { e.admit = f }
}

// WithClock injects the time source used for the PlaybackClock anchor and
// chat timestamps. Defaults to time.Now (monotonic). Tests inject a
// controllable clock for deterministic anchor/timestamp assertions.
//
// NOTE: this only controls when an Anchor is stamped, not how
// PlaybackClock.Now() elapses. Now() uses the real monotonic clock
// (time.Since) by design and is NOT simulatable via this option — see the
// PlaybackClock.Now doc. Do not write a simulated-time test that expects this
// clock to advance Now()'s position.
func WithClock(now func() time.Time) Option {
	return func(e *engine) { e.now = now }
}

// DefaultGracePeriod is the empty-room GC grace used when none is configured.
const DefaultGracePeriod = 30 * time.Second

type engine struct {
	audio AudioController
	now   func() time.Time
	grace time.Duration
	admit func(roomID string) error // nil = admit all (see WithRoomAdmission)
	onGC  func(roomID string)       // nil = no-op; called when a room is torn down

	mu     sync.Mutex // guards rooms + closed ONLY (never room business state)
	rooms  map[string]*room
	closed bool
}

// WithRoomClosed injects a hook invoked (once) when a room is fully torn down
// — by empty-room GC or by Engine.Close. The composition root uses it to
// release the room-count cap slot acquired in the WithRoomAdmission hook, so
// caps and the empty-room GC interact correctly (a GC'd room frees its slot).
// It receives the room ID. A nil hook (default) is a no-op.
func WithRoomClosed(f func(roomID string)) Option {
	return func(e *engine) { e.onGC = f }
}

// New constructs an Engine.
func New(opts ...Option) Engine {
	e := &engine{
		audio: nopAudioController{},
		now:   time.Now,
		grace: DefaultGracePeriod,
		rooms: make(map[string]*room),
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// getOrCreate returns the actor for roomID. When create is true a missing
// room is constructed and started; otherwise a missing room yields
// ErrUnknownRoom. password seeds a freshly created room.
func (e *engine) getOrCreate(roomID, password string, create bool) (*room, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, ErrEngineClosed
	}
	if r, ok := e.rooms[roomID]; ok {
		return r, nil
	}
	if !create {
		return nil, ErrUnknownRoom
	}
	// Admission control for a BRAND-NEW room only (existing rooms returned
	// above never reach here). The hook is the composition root's resource
	// cap + rate limiter; a refusal maps to ErrRoomAdmissionDenied.
	if e.admit != nil {
		if err := e.admit(roomID); err != nil {
			return nil, ErrRoomAdmissionDenied
		}
	}
	r := newRoom(roomID, password, e.audio, e.now, e.grace)
	r.onGC = func() {
		// Runs on the actor goroutine just before it exits.
		e.mu.Lock()
		// Only drop if this is still the registered instance (a new room
		// with the same ID may have been created after GC armed).
		if cur, ok := e.rooms[roomID]; ok && cur == r {
			delete(e.rooms, roomID)
		}
		e.mu.Unlock()
		// Release the admission slot AFTER unregistering so a fresh room with
		// the same ID created later re-acquires cleanly. Runs exactly once
		// (the actor calls onGC once, on either the GC or stop path).
		if e.onGC != nil {
			e.onGC(roomID)
		}
	}
	e.rooms[roomID] = r
	r.start()
	return r, nil
}

func (e *engine) Submit(ctx context.Context, c Command) error {
	if c == nil {
		return errors.New("core: nil command")
	}
	rid := c.roomID()
	if rid == "" {
		return ErrEmptyRoomID
	}

	create := false
	var password string
	if j, ok := c.(JoinRoom); ok {
		if j.Reply == nil || cap(j.Reply) < 1 {
			return ErrJoinReplyUnbuffered
		}
		create = true
		password = j.Password
	}

	r, err := e.getOrCreate(rid, password, create)
	if err != nil {
		return err
	}

	select {
	case r.cmds <- c:
		return nil
	case <-r.closed:
		return ErrUnknownRoom
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *engine) Subscribe(roomID string, m MemberID) (<-chan Event, func(), error) {
	if roomID == "" {
		return nil, nil, ErrEmptyRoomID
	}
	// Subscribing does not create a room: you subscribe to a room you (or
	// someone) has joined. This keeps subscription lifecycle tied to real
	// rooms and avoids resurrecting GC'd rooms.
	r, err := e.getOrCreate(roomID, "", false)
	if err != nil {
		return nil, nil, err
	}

	resp := make(chan *subscriber, 1)
	select {
	case r.subCh <- subReq{member: m, resp: resp}:
	case <-r.closed:
		return nil, nil, ErrUnknownRoom
	}

	var s *subscriber
	select {
	case s = <-resp:
	case <-r.closed:
		return nil, nil, ErrUnknownRoom
	}

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			done := make(chan struct{})
			select {
			case r.unsub <- unsubReq{sub: s, done: done}:
				<-done
			case <-r.closed:
				// Actor gone; channel already closed by run's teardown path
				// is not guaranteed, but a GC'd room's subscribers are
				// abandoned by design (the consumer's range simply ends when
				// it observes the engine closed). Nothing to do.
			}
		})
	}
	return s.ch, cancel, nil
}

func (e *engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	rooms := make([]*room, 0, len(e.rooms))
	for _, r := range e.rooms {
		rooms = append(rooms, r)
	}
	e.rooms = make(map[string]*room)
	e.mu.Unlock()

	for _, r := range rooms {
		r.shutdown()
		<-r.closed
	}
	return nil
}
