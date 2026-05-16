package core

import (
	"fmt"
	"sync"
	"time"
)

// subReq registers a new subscriber on the actor goroutine. The actor sends
// the new buffered channel back on resp along with the current snapshot
// already enqueued on it.
type subReq struct {
	member MemberID
	resp   chan *subscriber
}

// unsubReq removes a subscriber on the actor goroutine. done is closed once
// the removal has been applied so cancel() is observably idempotent.
type unsubReq struct {
	sub  *subscriber
	done chan struct{}
}

// subscriber is one fan-out sink: a buffered channel plus the member it
// belongs to. Owned exclusively by the room actor goroutine.
type subscriber struct {
	member MemberID
	ch     chan Event
}

// posUpdate carries an authoritative decoded position from the
// AudioController back onto the actor goroutine so the clock is only ever
// mutated by the single owner.
type posUpdate struct {
	pos time.Duration
}

// room is the per-room actor. Every field is owned by run's goroutine and is
// never accessed from any other goroutine; that single-ownership IS the
// synchronization (no mutexes on room state).
type room struct {
	id       string
	password string

	// ordered membership: index 0 is the host; succession is deterministic.
	members []Member

	queue      []Track
	nowPlaying *Track
	clock      PlaybackClock

	subs     map[*subscriber]struct{}
	audio    AudioController
	mount    string
	startErr error // latched audio-start failure, replayed to subscribers
	nextID   uint64

	now   func() time.Time
	grace time.Duration

	// channels the actor selects on.
	cmds     chan Command
	subCh    chan subReq
	unsub    chan unsubReq
	posCh    chan posUpdate
	stop     chan struct{} // closed by shutdown to force the actor to exit
	stopOnce sync.Once     // guards close(stop)
	closed   chan struct{} // closed when the actor goroutine has exited

	// onGC is invoked (on the actor goroutine, just before exit) so the
	// engine can drop the room from its registry. Set by the engine.
	onGC func()
}

const (
	// subBuffer is the per-subscriber channel capacity. Drop-on-full beyond
	// this so a slow/stuck consumer never blocks the actor.
	subBuffer = 64
	// cmdBuffer lightly decouples submitters from the actor; Submit still
	// blocks (respecting ctx) once it is full, applying backpressure rather
	// than dropping commands.
	cmdBuffer = 64
)

// newRoom constructs (but does not start) a room actor.
func newRoom(id, password string, audio AudioController, now func() time.Time, grace time.Duration) *room {
	return &room{
		id:       id,
		password: password,
		subs:     make(map[*subscriber]struct{}),
		audio:    audio,
		now:      now,
		grace:    grace,
		cmds:     make(chan Command, cmdBuffer),
		subCh:    make(chan subReq),
		unsub:    make(chan unsubReq),
		posCh:    make(chan posUpdate, 8),
		stop:     make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

// shutdown signals the actor to tear down. Safe to call multiple times and
// from any goroutine; the actor exits on the first signal and a closed stop
// channel makes subsequent receives return immediately.
func (r *room) shutdown() {
	r.stopOnce.Do(func() { close(r.stop) })
}

// start launches the actor goroutine and wires the position callback.
func (r *room) start() {
	mount, err := r.audio.StartRoom(r.id)
	r.mount = mount
	r.startErr = err
	// Register the position callback before the loop so a fast controller
	// cannot drop an early update; posCh is buffered and the send is
	// non-blocking so the controller can never be stalled by the actor.
	r.audio.OnPositionChange(r.id, func(d time.Duration) {
		select {
		case r.posCh <- posUpdate{pos: d}:
		default:
		}
	})
	go r.run()
}

// run is the actor loop. A latched audio-start error (r.startErr) is replayed
// to every subscriber on Subscribe, so even subscribers that attach after the
// failure still learn about it (broadcasting once here would be lost while no
// one is subscribed).
func (r *room) run() {
	defer close(r.closed)

	// gcTimer fires after the grace period once the room is empty; nil while
	// the room is non-empty.
	var gcTimer *time.Timer
	var gcC <-chan time.Time
	armGC := func() {
		gcTimer = time.NewTimer(r.grace)
		gcC = gcTimer.C
	}
	disarmGC := func() {
		if gcTimer != nil {
			gcTimer.Stop()
			gcTimer = nil
			gcC = nil
		}
	}

	for {
		select {
		case c := <-r.cmds:
			r.handle(c)
			// An explicit leave that empties the room arms GC.
			if len(r.members) == 0 && gcTimer == nil {
				armGC()
			}

		case req := <-r.subCh:
			s := &subscriber{member: req.member, ch: make(chan Event, subBuffer)}
			r.subs[s] = struct{}{}
			// Prime the new subscriber with a full snapshot (and the mount,
			// if known) so a transport can render immediately.
			s.ch <- r.snapshot()
			if r.mount != "" {
				select {
				case s.ch <- AudioMount{RoomID: r.id, MountURL: r.mount}:
				default:
				}
			}
			if r.startErr != nil {
				select {
				case s.ch <- PlaybackError{RoomID: r.id, Message: "audio start failed: " + r.startErr.Error()}:
				default:
				}
			}
			req.resp <- s

		case req := <-r.unsub:
			if _, ok := r.subs[req.sub]; ok {
				delete(r.subs, req.sub)
				close(req.sub.ch)
			}
			close(req.done)

		case p := <-r.posCh:
			// Re-anchor the clock to the controller's authoritative position.
			r.clock.PosAtAnchor = p.pos
			r.clock.Anchor = r.now()
			r.broadcastState()

		case <-gcC:
			// Grace elapsed while still empty: tear down and exit.
			if len(r.members) == 0 {
				disarmGC()
				// Honor Engine.Subscribe's contract: a still-open
				// subscriber's channel is closed when the room is GC'd
				// (mirrors the r.stop path). Closing here cannot
				// double-close: this runs on the sole actor goroutine and
				// the actor returns immediately after, so the unsub branch
				// can never fire again; a later cancel()/Close() observes
				// r.closed instead of sending on r.unsub. r.subs = nil is
				// safe because the map is only read on this (now exiting)
				// goroutine.
				for s := range r.subs {
					close(s.ch)
				}
				r.subs = nil
				_ = r.audio.StopRoom(r.id)
				if r.onGC != nil {
					r.onGC()
				}
				return
			}
			disarmGC()

		case <-r.stop:
			// Engine.Close forced teardown. Notify subscribers, stop audio,
			// drop the room and exit.
			disarmGC()
			for s := range r.subs {
				close(s.ch)
			}
			r.subs = nil
			_ = r.audio.StopRoom(r.id)
			if r.onGC != nil {
				r.onGC()
			}
			return
		}
	}
}

// handle dispatches one command. It is the single host-lock enforcement
// point: every playback/queue-mutating command checks hostOnly first.
func (r *room) handle(c Command) {
	switch cmd := c.(type) {
	case JoinRoom:
		r.handleJoin(cmd)

	case LeaveRoom:
		r.handleLeave(cmd.MemberID)

	case SendChat:
		if !r.isMember(cmd.By) {
			return
		}
		r.broadcast(ChatPosted{
			RoomID: r.id,
			From:   cmd.By,
			Nick:   r.nickOf(cmd.By),
			Text:   cmd.Text,
			At:     r.now(),
		})

	case EnqueueTrack:
		if !r.hostOnly(cmd.By, "enqueue") {
			return
		}
		t := cmd.Track
		t.AddedBy = cmd.By
		wasEmpty := r.nowPlaying == nil && len(r.queue) == 0
		r.queue = append(r.queue, t)
		if wasEmpty {
			// First track into an idle room: start it playing.
			r.advance()
		}
		r.broadcastState()

	case Play:
		if !r.hostOnly(cmd.By, "play") {
			return
		}
		if r.nowPlaying == nil {
			if !r.advance() {
				r.broadcast(QueueEmpty{RoomID: r.id})
				r.broadcastState()
				return
			}
			r.broadcastState()
			return
		}
		if r.clock.Paused {
			r.clock.PosAtAnchor = r.clock.Now()
			r.clock.Paused = false
			r.clock.Anchor = r.now()
			_ = r.audio.SetPaused(r.id, false)
			r.broadcastState()
		}

	case Pause:
		if !r.hostOnly(cmd.By, "pause") {
			return
		}
		if r.nowPlaying != nil && !r.clock.Paused {
			r.clock.PosAtAnchor = r.clock.Now()
			r.clock.Paused = true
			r.clock.Anchor = r.now()
			_ = r.audio.SetPaused(r.id, true)
			r.broadcastState()
		}

	case Skip:
		if !r.hostOnly(cmd.By, "skip") {
			return
		}
		if !r.advance() {
			r.broadcast(QueueEmpty{RoomID: r.id})
		}
		r.broadcastState()

	case Seek:
		if !r.hostOnly(cmd.By, "seek") {
			return
		}
		if r.nowPlaying != nil {
			r.clock.PosAtAnchor = cmd.Pos
			r.clock.Anchor = r.now()
			_ = r.audio.SeekTo(r.id, cmd.Pos)
			r.broadcastState()
		}

	case Reorder:
		if !r.hostOnly(cmd.By, "reorder") {
			return
		}
		if r.reorder(cmd.From, cmd.To) {
			r.broadcastState()
		}
	}
}

// hostOnly reports whether by may issue a host-locked command. On rejection
// it surfaces a member-scoped PlaybackError and mutates no state.
func (r *room) hostOnly(by MemberID, action string) bool {
	if len(r.members) == 0 {
		return false
	}
	if r.members[0].ID != by {
		r.broadcast(PlaybackError{
			RoomID:  r.id,
			Member:  by,
			Message: fmt.Sprintf("only the host may %s", action),
		})
		return false
	}
	return true
}

func (r *room) handleJoin(j JoinRoom) {
	reply := func(res JoinResult) {
		if j.Reply != nil {
			// Reply is required (engine-validated) to be buffered, so this
			// never blocks the actor.
			select {
			case j.Reply <- res:
			default:
			}
		}
	}
	if r.password != "" && j.Password != r.password {
		reply(JoinResult{RoomID: r.id, Err: ErrWrongPassword})
		return
	}
	r.nextID++
	m := Member{
		ID:   MemberID(fmt.Sprintf("%s-m%d", r.id, r.nextID)),
		Nick: j.Nick,
	}
	r.members = append(r.members, m)
	reply(JoinResult{
		RoomID: r.id,
		Member: m,
		HostID: r.members[0].ID,
	})
	r.broadcast(MemberJoined{RoomID: r.id, Member: m})
	r.broadcastState()
}

func (r *room) handleLeave(id MemberID) {
	idx := -1
	for i, m := range r.members {
		if m.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		return
	}
	nick := r.members[idx].Nick
	// Removing index 0 (the host) makes the next member the new index 0 and
	// therefore the new host: succession is implicit and deterministic, and
	// no playback change occurs (a reconnecting host must not restart the
	// track — that is exactly what the empty-room grace period protects).
	r.members = append(r.members[:idx:idx], r.members[idx+1:]...)
	r.broadcast(MemberLeft{RoomID: r.id, MemberID: id, Nick: nick})
	r.broadcastState()
	// Empty-room GC is armed by the run loop after handle returns.
}

// advance moves to the next queued track. Returns false if the queue is
// empty (playback stops).
func (r *room) advance() bool {
	if len(r.queue) == 0 {
		r.nowPlaying = nil
		r.clock = PlaybackClock{}
		return false
	}
	next := r.queue[0]
	r.queue = r.queue[1:]
	r.nowPlaying = &next
	r.clock = PlaybackClock{
		TrackID:     next.ID,
		Paused:      false,
		PosAtAnchor: 0,
		Anchor:      r.now(),
	}
	_ = r.audio.Load(r.id, next.StreamURL)
	_ = r.audio.SetPaused(r.id, false)
	return true
}

// reorder moves the queued track at from to index to. Returns false if the
// indices are out of range or a no-op.
func (r *room) reorder(from, to int) bool {
	n := len(r.queue)
	if from < 0 || from >= n || to < 0 || to >= n || from == to {
		return false
	}
	t := r.queue[from]
	r.queue = append(r.queue[:from], r.queue[from+1:]...)
	// Reinsert at to (indices refer to the pre-removal queue, which is the
	// natural drag-and-drop semantic).
	r.queue = append(r.queue, Track{})
	copy(r.queue[to+1:], r.queue[to:])
	r.queue[to] = t
	return true
}

func (r *room) isMember(id MemberID) bool {
	for _, m := range r.members {
		if m.ID == id {
			return true
		}
	}
	return false
}

func (r *room) nickOf(id MemberID) string {
	for _, m := range r.members {
		if m.ID == id {
			return m.Nick
		}
	}
	return ""
}

func (r *room) hostID() MemberID {
	if len(r.members) == 0 {
		return ""
	}
	return r.members[0].ID
}

// snapshot builds an immutable RoomState with defensive copies so the value
// is safe to read from any goroutine after it leaves the actor.
func (r *room) snapshot() RoomState {
	members := append([]Member(nil), r.members...)
	queue := append([]Track(nil), r.queue...)
	var np *Track
	if r.nowPlaying != nil {
		c := *r.nowPlaying
		np = &c
	}
	return RoomState{
		RoomID:     r.id,
		Members:    members,
		Queue:      queue,
		NowPlaying: np,
		Clock:      r.clock,
		HostID:     r.hostID(),
	}
}

func (r *room) broadcastState() {
	r.broadcast(r.snapshot())
}

// broadcast fans an event out to every subscriber, drop-on-full: if a
// subscriber's buffer is full the event is dropped for that subscriber only
// and the actor proceeds — a slow/stuck consumer never blocks the room.
func (r *room) broadcast(e Event) {
	for s := range r.subs {
		select {
		case s.ch <- e:
		default:
		}
	}
}
