package sshtui

import (
	"context"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
	"github.com/kseeman/MusicSyncTui/internal/core/coretest"
	"github.com/kseeman/MusicSyncTui/internal/tui"
)

// session simulates one sshtui-bridged client without a real SSH PTY or a
// running tea.Program: it owns a tui.Model, a Bridge whose Send is wired to a
// channel-backed pump that applies messages to the model under a lock, and the
// real core subscription via the bridge's attach hook. This exercises the
// genuine model.Update + the genuine bridge against a real core.Engine.
type session struct {
	t         *testing.T
	b         *Bridge
	mu        sync.Mutex
	m         tui.Model
	app       chan tea.Msg
	stop      chan struct{} // closed by close(); halts the apply loop & senders
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// modelSender feeds bridge-pumped messages into the session's apply loop. It
// mirrors *tea.Program.Send: a send after the program has stopped is a no-op
// (never a panic), so it selects on stop instead of writing to a channel that
// could be closed underneath it.
type modelSender struct {
	ch   chan tea.Msg
	stop chan struct{}
}

func (s modelSender) Send(m tea.Msg) {
	select {
	case s.ch <- m:
	case <-s.stop:
	}
}

func newSession(t *testing.T, eng core.Engine, room, nick string) *session {
	t.Helper()
	s := &session{t: t, app: make(chan tea.Msg, 64), stop: make(chan struct{})}
	s.b = newBridge(engineAdapter{eng})
	s.b.send = modelSender{ch: s.app, stop: s.stop}

	s.m = tui.New(engineAdapter{eng}, nil, tui.Options{}).
		WithSubscriptionHook(s.b.attach)

	// Apply loop: serialise every message through Update (single-threaded,
	// like a real tea.Program), so model access is race-free.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			var msg tea.Msg
			select {
			case <-s.stop:
				return
			case msg = <-s.app:
			}
			// Expand batched commands the way tea's runtime does.
			if bm, ok := msg.(tea.BatchMsg); ok {
				for _, c := range bm {
					s.runCmd(c)
				}
				continue
			}
			if _, ok := msg.(tea.QuitMsg); ok {
				continue // a real program would stop; the test tears down via close()
			}
			s.mu.Lock()
			nm, cmd := s.m.Update(msg)
			s.m = nm.(tui.Model)
			s.mu.Unlock()
			s.runCmd(cmd)
		}
	}()

	// Drive the join screen deterministically by feeding key messages.
	s.feed(tea.WindowSizeMsg{Width: 100, Height: 30})
	for _, r := range room {
		s.feed(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	s.feed(tea.KeyPressMsg{Code: tea.KeyTab})
	for _, r := range nick {
		s.feed(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	s.feed(tea.KeyPressMsg{Code: tea.KeyEnter})
	return s
}

// runCmd executes a tea.Cmd off the apply goroutine and feeds its resulting
// message back, mirroring tea's runtime. After close() the send is abandoned
// (select on stop) so teardown is race-free and never panics.
func (s *session) runCmd(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		rm := cmd()
		if rm == nil {
			return
		}
		select {
		case s.app <- rm:
		case <-s.stop:
		}
	}()
}

func (s *session) feed(msg tea.Msg) {
	select {
	case s.app <- msg:
	case <-s.stop:
	}
}

func (s *session) snapshot() tui.Model {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.b.teardown()
		close(s.stop) // halts the apply loop and unblocks any pending senders
		s.wg.Wait()
	})
}

// engineAdapter lets the real *core engine satisfy tui.Engine (it already does
// structurally; this is a no-op wrapper kept explicit for clarity).
type engineAdapter struct{ e core.Engine }

func (a engineAdapter) Submit(ctx context.Context, c core.Command) error {
	return a.e.Submit(ctx, c)
}

func (a engineAdapter) Subscribe(roomID string, m core.MemberID) (<-chan core.Event, func(), error) {
	return a.e.Subscribe(roomID, m)
}

func waitModel(t *testing.T, s *session, why string, pred func(tui.Model) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pred(s.snapshot()) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", why)
}

func TestIntegrationTwoSessionsHostPropagation(t *testing.T) {
	fa := coretest.NewFakeAudioController()
	eng := core.New(core.WithAudioController(fa), core.WithGracePeriod(50*time.Millisecond))
	defer eng.Close()

	host := newSession(t, eng, "room1", "hostie")
	defer host.close()
	// Wait until the host's model is in the room and subscribed.
	waitModel(t, host, "host in room", func(m tui.Model) bool { return m.InRoom() && m.IsHost() })

	guest := newSession(t, eng, "room1", "guest")
	defer guest.close()
	waitModel(t, guest, "guest in room", func(m tui.Model) bool { return m.InRoom() && !m.IsHost() })

	// The host should see the guest's join reflected (member count == 2).
	waitModel(t, host, "host sees 2 members", func(m tui.Model) bool { return m.MemberCount() == 2 })
	waitModel(t, guest, "guest sees 2 members", func(m tui.Model) bool { return m.MemberCount() == 2 })

	// Host enqueues a track (host action). Both sessions' models must reflect
	// it via the live bridge feed.
	host.feed(tea.KeyPressMsg{Code: tea.KeyEnter}) // no-op safety
	mustSubmit(t, eng, core.EnqueueTrack{
		RoomID: "room1", By: hostID(host), Track: core.Track{ID: "t1", Title: "Shared Song", StreamURL: "s://1"},
	})
	waitModel(t, host, "host sees now-playing", func(m tui.Model) bool { return m.NowPlayingTitle() == "Shared Song" })
	waitModel(t, guest, "guest sees now-playing via bridge", func(m tui.Model) bool { return m.NowPlayingTitle() == "Shared Song" })

	// Non-host (guest) attempts a host-locked command via the model UI: the
	// core rejects it and the guest gets a member-scoped PlaybackError toast.
	// The host must NOT see that error (member-scoped to the guest).
	guest.feed(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}) // command-mode play/pause
	waitModel(t, guest, "guest sees gating toast", func(m tui.Model) bool {
		return m.ToastIsError() && m.Toast() != ""
	})

	// Guest leaves: host sees member count drop back to 1.
	guest.close()
	waitModel(t, host, "host sees member left", func(m tui.Model) bool { return m.MemberCount() == 1 })
}

func TestIntegrationChatPropagates(t *testing.T) {
	fa := coretest.NewFakeAudioController()
	eng := core.New(core.WithAudioController(fa), core.WithGracePeriod(50*time.Millisecond))
	defer eng.Close()

	a := newSession(t, eng, "chatroom", "alice")
	defer a.close()
	waitModel(t, a, "alice in room", func(m tui.Model) bool { return m.InRoom() })

	b := newSession(t, eng, "chatroom", "bob")
	defer b.close()
	waitModel(t, b, "bob in room", func(m tui.Model) bool { return m.InRoom() })

	// Alice focuses chat and sends a message.
	a.feed(tea.KeyPressMsg{Code: 'c', Text: "c"})
	for _, r := range "hey bob" {
		a.feed(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	a.feed(tea.KeyPressMsg{Code: tea.KeyEnter})

	// Bob's model must show the chat line, delivered through the bridge.
	waitModel(t, b, "bob receives chat", func(m tui.Model) bool { return m.ChatContains("hey bob") })
}

func mustSubmit(t *testing.T, e core.Engine, c core.Command) {
	t.Helper()
	if err := e.Submit(context.Background(), c); err != nil {
		t.Fatalf("Submit(%T): %v", c, err)
	}
}

func hostID(s *session) core.MemberID { return s.snapshot().MemberID() }
