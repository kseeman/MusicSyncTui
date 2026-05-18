// Package sshtui bridges a Wish SSH session to a per-session Bubble Tea
// program: it builds the TUI model with the injected engine/searcher, pumps
// core events into the running program via program.Send, and tears the
// subscription down cleanly on whichever of three signals fires first.
//
// It imports internal/tui and internal/core (transports adapt the core; the
// dependency points inward). It never imports internal/audio or
// internal/source — the engine and searcher arrive as the tui.Engine /
// tui.Searcher ports, so this package (and the TUI) stay unit-testable with
// fakes and the core's transport-agnostic boundary is preserved.
package sshtui

import (
	"context"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/wish/v2/bubbletea"
	"github.com/charmbracelet/ssh"

	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/tui"
)

// defaultLeaveTimeout bounds the best-effort LeaveRoom submitted on teardown.
// Teardown must never block on a slow/closed engine.
const defaultLeaveTimeout = 2 * time.Second

// Handler builds the wish/bubbletea ProgramHandler. engine and searcher are
// the narrow consumer ports the TUI needs; the composition root passes the
// real core.Engine and a subsonic-backed Searcher (both satisfy the ports
// structurally). A nil searcher disables library search but the room still
// works (chat/presence/queue/playback view).
//
// The wish/bubbletea middleware owns calling program.Run and closes the
// session when Run returns; that cancels sess.Context(), which is one of the
// three teardown signals. The middleware also recovers panics, but we add our
// own defer backstop inside the bridge goroutines so a panicking session can
// never leak the core subscription.
func Handler(engine tui.Engine, searcher tui.Searcher) bubbletea.ProgramHandler {
	return func(sess ssh.Session) *tea.Program {
		return NewBridge(sess, engine, searcher).Program()
	}
}

// Bridge owns one session's teardown coordination. The subscription is
// established lazily (inside the model, after the user joins); the model's
// subscription hook calls attach, which starts the pump goroutine and arms the
// channel-closed teardown signal.
type Bridge struct {
	engine  tui.Engine
	program *tea.Program
	send    sender // == program in production; a fake in unit tests

	once sync.Once // guards teardown: it runs exactly once

	mu       sync.Mutex
	cancel   func()        // core subscription cancel (also sync.Once in core)
	roomID   string        // captured at attach for the teardown LeaveRoom
	memberID core.MemberID // captured at attach for the teardown LeaveRoom
	done     chan struct{} // closed by teardown; stops the pump goroutine
	attached bool          // a subscription pump is running
}

// sender is the slice of *tea.Program the bridge needs (just Send). Narrowing
// to this interface lets bridge mechanics be tested without standing up a real
// renderer/program.
type sender interface{ Send(tea.Msg) }

// NewBridge constructs the per-session bridge: the model (with the
// subscription hook installed), the tea.Program bound to the SSH session, and
// the two eager teardown signals (SSH context done, program exit). The third
// signal (event feed closed) is armed when the model subscribes.
func NewBridge(sess ssh.Session, engine tui.Engine, searcher tui.Searcher) *Bridge {
	b := newBridge(engine)

	model := tui.New(engine, searcher, tui.Options{
		InitialNick: sess.User(),
	}).WithSubscriptionHook(b.attach)

	// Bind the program to the SSH session I/O and context so a dropped
	// connection (ctx cancel) makes program.Run return.
	opts := append(bubbletea.MakeOptions(sess), tea.WithContext(sess.Context()))
	b.program = tea.NewProgram(model, opts...)
	b.send = b.program

	// Signal 1: SSH session context done (client disconnect / IO failure).
	b.watchContext(sess.Context())

	// Signal 2: Bubble Tea program exit (q / ctrl+c / tea.Quit / ctx kill).
	// We cannot replace Run (the middleware owns it), so we observe completion
	// with Wait. This goroutine always returns once the program ends.
	go func() {
		b.program.Wait()
		b.teardown()
	}()

	return b
}

// newBridge builds the bridge mechanics (no session/program yet). Split out so
// the teardown coordination, pump and the three signals are deterministically
// unit-testable with a fake engine + fake sender + a controllable context.
func newBridge(engine tui.Engine) *Bridge {
	return &Bridge{
		engine: engine,
		done:   make(chan struct{}),
	}
}

// watchContext wires Signal 1: when ctx is done (client disconnect / IO
// failure) teardown runs. The goroutine also exits if teardown closed b.done
// first, so it can never leak.
func (b *Bridge) watchContext(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			b.teardown()
		case <-b.done:
		}
	}()
}

// Program returns the bound *tea.Program for the wish/bubbletea middleware.
func (b *Bridge) Program() *tea.Program { return b.program }

// attach is the tui subscription hook, invoked on the model's goroutine the
// instant the model subscribes (after a successful join). It records the
// cancel + identity for teardown and starts the pump goroutine. If teardown
// already happened (rare: instant disconnect), it cancels immediately and does
// not start a leaking goroutine.
func (b *Bridge) attach(sub tui.Subscription) {
	b.mu.Lock()
	select {
	case <-b.done:
		// Already torn down: do not start a pump; just release the sub.
		b.mu.Unlock()
		if sub.Cancel != nil {
			sub.Cancel()
		}
		return
	default:
	}
	b.cancel = sub.Cancel
	b.roomID = sub.RoomID
	b.memberID = sub.MemberID
	b.attached = true
	b.mu.Unlock()

	go b.pump(sub.Events)
}

// pump forwards core events into the running program until the channel closes
// or teardown fires. A closed channel (room GC / cancel) is Signal 3: it sends
// a closed notice into the model and then tears down. The select on b.done
// guarantees the goroutine cannot leak if teardown happened first.
func (b *Bridge) pump(events <-chan core.Event) {
	// Backstop: a panic in event handling (should not happen) still tears the
	// subscription down rather than leaking it.
	defer func() {
		if r := recover(); r != nil {
			b.teardown()
		}
	}()

	for {
		select {
		case <-b.done:
			return
		case ev, ok := <-events:
			if !ok {
				// Signal 3: feed closed (room GC / cancel). Notify the model,
				// then run the single teardown.
				b.safeSend(tui.CoreClosedMsg())
				b.teardown()
				return
			}
			b.safeSend(tui.CoreEventMsg(ev))
		}
	}
}

// safeSend forwards a message to the program unless teardown already ran. A
// recover guards the benign race where the program has just finished — a
// bridge goroutine must never panic the process.
func (b *Bridge) safeSend(msg tea.Msg) {
	select {
	case <-b.done:
		return
	default:
	}
	defer func() { _ = recover() }()
	if b.send != nil {
		b.send.Send(msg)
	}
}

// teardown is the single, idempotent teardown path. Whichever of the three
// signals fires first wins; the sync.Once makes the rest no-ops, so the core
// subscription cancel is never double-invoked (and core's own sync.Once would
// absorb it even if it were). It: stops the pump goroutine, cancels the
// subscription, and submits LeaveRoom so peers receive MemberLeft.
func (b *Bridge) teardown() {
	b.once.Do(func() {
		close(b.done) // stop the pump + the ctx-watcher goroutine

		b.mu.Lock()
		cancel := b.cancel
		roomID := b.roomID
		memberID := b.memberID
		b.mu.Unlock()

		if cancel != nil {
			cancel() // idempotent; closes the feed channel in core
		}

		// Tell the room this member left so peers get MemberLeft. Best-effort
		// and bounded: teardown must never block on a slow engine.
		if roomID != "" && memberID != "" && b.engine != nil {
			ctx, cancelCtx := context.WithTimeout(context.Background(), defaultLeaveTimeout)
			_ = b.engine.Submit(ctx, core.LeaveRoom{RoomID: roomID, MemberID: memberID})
			cancelCtx()
		}
	})
}

// Teardown exposes the idempotent teardown for a defer backstop in a Wish
// middleware wrapper: even a panicking session cannot leak the subscription
// because the wrapper defers this.
func (b *Bridge) Teardown() { b.teardown() }
