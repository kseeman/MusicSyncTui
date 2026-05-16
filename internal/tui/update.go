package tui

import (
	"context"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// Update implements tea.Model. It is the single message dispatcher; every
// state transition is here so it is exhaustively table-testable. It always
// returns the concrete Model (by value) so callers/tests can assert on it.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.relayout()
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case tickMsg:
		// Advance the marquee and re-tick. No network work: the progress bar
		// reads m.clock.Now() at render time (real monotonic clock).
		m.marqueeOff++
		return m, tickCmd()

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case toastMsg:
		return m.flashToast(msg.text, msg.err)

	case toastExpireMsg:
		if msg.seq == m.toastSeq {
			m.toast = ""
			m.toastErr = false
		}
		return m, nil

	case joinResultMsg:
		return m.handleJoinResult(msg)

	case subscribedMsg:
		return m.handleSubscribed(msg)

	case coreEventMsg:
		return m.handleCoreEvent(msg.Event)

	case coreClosedMsg:
		m.feedEnded = true
		return m.flashToast("connection to room closed", true)

	case searchResultMsg:
		return m.handleSearchResult(msg)
	}

	return m, nil
}

// handleKey routes key presses by screen and focus. Global keys (quit, help)
// are handled first.
func (m Model) handleKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := k.String()

	// ctrl+c always quits (triggers teardown via tea.Quit -> program end).
	if s == "ctrl+c" {
		m.quitting = true
		return m, tea.Quit
	}

	if m.screen == screenJoin {
		return m.handleJoinKey(k)
	}

	// Help overlay: any key (or ? / esc) closes it; while open it swallows
	// input so it cannot leak into chat/search.
	if m.showHelp {
		m.showHelp = false
		return m, nil
	}

	// Room screen. Routing depends on the explicit focus mode so a text input
	// never silently steals a host shortcut and a shortcut never eats typed
	// text. esc always returns to command mode (focusNone).
	switch m.roomFocus {
	case focusChat:
		switch s {
		case "esc":
			m.roomFocus = focusNone
			m.chatInput.Blur()
			return m, nil
		case "tab":
			return m.cycleFocus()
		case "enter":
			return m.sendChat()
		}
		var cmd tea.Cmd
		m.chatInput, cmd = m.chatInput.Update(k)
		return m, cmd

	case focusSearch:
		switch s {
		case "esc":
			m.roomFocus = focusNone
			m.searchOpen = false
			m.searchInput.Blur()
			return m, nil
		case "tab":
			return m.cycleFocus()
		case "enter":
			return m.runSearch()
		case "up":
			if m.searchSel > 0 {
				m.searchSel--
			}
			return m, nil
		case "down":
			if m.searchSel < len(m.searchResults)-1 {
				m.searchSel++
			}
			return m, nil
		case "ctrl+a":
			return m.enqueueSelected()
		}
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(k)
		return m, cmd
	}

	// focusNone: command mode — single-letter shortcuts are active.
	switch s {
	case "?":
		m.showHelp = true
		return m, nil
	case "q", "esc":
		m.quitting = true
		return m, tea.Quit
	case "c":
		m.roomFocus = focusChat
		m.searchOpen = false
		return m, m.chatInput.Focus()
	case "/":
		m.roomFocus = focusSearch
		m.searchOpen = true
		return m, m.searchInput.Focus()
	case "tab":
		return m.cycleFocus()
	}
	return m.handleRoomKey(k)
}

// --- Join screen ---------------------------------------------------------

func (m Model) handleJoinKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "esc":
		m.quitting = true
		return m, tea.Quit
	case "tab", "down":
		m.joinFocus((m.joinIdx + 1) % len(m.joinInputs))
		return m, nil
	case "shift+tab", "up":
		m.joinFocus((m.joinIdx - 1 + len(m.joinInputs)) % len(m.joinInputs))
		return m, nil
	case "enter":
		return m.trySubmitJoin()
	}

	var cmd tea.Cmd
	m.joinInputs[m.joinIdx], cmd = m.joinInputs[m.joinIdx].Update(k)
	return m, cmd
}

func (m *Model) joinFocus(idx int) {
	for i := range m.joinInputs {
		if i == idx {
			m.joinInputs[i].Focus()
		} else {
			m.joinInputs[i].Blur()
		}
	}
	m.joinIdx = idx
}

func (m Model) trySubmitJoin() (tea.Model, tea.Cmd) {
	room := strings.TrimSpace(m.joinInputs[0].Value())
	nick := strings.TrimSpace(m.joinInputs[1].Value())
	pass := m.joinInputs[2].Value()

	if room == "" {
		m.joinErr = "room code is required"
		return m, nil
	}
	if nick == "" {
		m.joinErr = "nickname is required"
		return m, nil
	}
	if m.joining {
		return m, nil
	}
	m.joining = true
	m.joinErr = ""
	return m, m.joinCmd(room, nick, pass)
}

// joinCmd submits a JoinRoom and waits (bounded) for its buffered reply,
// translating the outcome into a joinResultMsg.
func (m Model) joinCmd(room, nick, pass string) tea.Cmd {
	eng := m.engine
	return func() tea.Msg {
		if eng == nil {
			return joinResultMsg{SubmitErr: errEngineUnavailable}
		}
		reply := make(chan core.JoinResult, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := eng.Submit(ctx, core.JoinRoom{
			RoomID:   room,
			Nick:     nick,
			Password: pass,
			Reply:    reply,
		})
		if err != nil {
			return joinResultMsg{SubmitErr: err}
		}
		select {
		case res := <-reply:
			return joinResultMsg{Result: res}
		case <-ctx.Done():
			return joinResultMsg{SubmitErr: ctx.Err()}
		}
	}
}

func (m Model) handleJoinResult(msg joinResultMsg) (tea.Model, tea.Cmd) {
	m.joining = false
	if msg.SubmitErr != nil {
		m.joinErr = msg.SubmitErr.Error()
		return m, nil
	}
	if msg.Result.Err != nil {
		m.joinErr = msg.Result.Err.Error()
		return m, nil
	}
	// Success: record identity and subscribe to the room's event feed.
	m.roomID = msg.Result.RoomID
	m.memberID = msg.Result.Member.ID
	m.hostID = msg.Result.HostID
	m.nick = msg.Result.Member.Nick
	m.screen = screenRoom
	m.joinErr = ""
	m.relayout()
	return m, m.subscribeCmd()
}

// subscribeCmd subscribes the freshly joined member to the room feed. The
// returned cancel is stored; the channel is drained by waitEventCmd. In the
// SSH transport the bridge replaces this drain with program.Send pumping; in
// unit tests the in-process drain is exercised directly.
func (m Model) subscribeCmd() tea.Cmd {
	eng := m.engine
	roomID := m.roomID
	mid := m.memberID
	return func() tea.Msg {
		if eng == nil {
			return subscribedMsg{Err: errEngineUnavailable}
		}
		ch, cancel, err := eng.Subscribe(roomID, mid)
		if err != nil {
			return subscribedMsg{Err: err}
		}
		return subscribedMsg{Events: ch, Cancel: cancel}
	}
}

func (m Model) handleSubscribed(msg subscribedMsg) (tea.Model, tea.Cmd) {
	if msg.Err != nil {
		return m.flashToast("subscribe failed: "+msg.Err.Error(), true)
	}
	m.cancelSub = msg.Cancel
	if m.onSubscribed != nil {
		// A transport (sshtui) owns draining + teardown: hand it the feed and
		// do NOT start the in-process drain (which would race the bridge for
		// events). The bridge pumps events via program.Send, producing the
		// exact same coreEventMsg/coreClosedMsg the in-process path would.
		m.onSubscribed(Subscription{
			Events:   msg.Events,
			Cancel:   msg.Cancel,
			RoomID:   m.roomID,
			MemberID: m.memberID,
		})
		return m, nil
	}
	return m, waitEventCmd(msg.Events)
}

// Subscription is the handle the model hands a transport via the subscription
// hook: the live event feed, its idempotent cancel, and this session's
// identity (so the transport can issue a precise LeaveRoom on teardown).
type Subscription struct {
	Events   <-chan core.Event
	Cancel   func()
	RoomID   string
	MemberID core.MemberID
}

// WithSubscriptionHook returns a copy of the model whose subscription, once
// established, is handed to fn instead of being drained in-process. Used by
// the sshtui transport to install its bridge; never called by unit tests
// (which exercise the in-process drain) so the model stays testable.
func (m Model) WithSubscriptionHook(fn func(sub Subscription)) Model {
	m.onSubscribed = fn
	return m
}

// waitEventCmd blocks on one event from the feed and turns it into a
// coreEventMsg, re-arming itself via the returned command in the handler. A
// closed channel yields coreClosedMsg and the loop ends. This is the
// in-process drain (used by unit tests and any non-SSH embedding); the sshtui
// bridge uses program.Send instead and never calls this.
func waitEventCmd(ch <-chan core.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return coreClosedMsg{}
		}
		return coreEventMsg{Event: ev}
	}
}

// Teardown invokes the stored subscription cancel exactly once. Safe to call
// from a defer/backstop; idempotent because core's cancel is sync.Once-wrapped
// and we also nil it here.
func (m *Model) Teardown() {
	if m.cancelSub != nil {
		m.cancelSub()
		m.cancelSub = nil
	}
}
