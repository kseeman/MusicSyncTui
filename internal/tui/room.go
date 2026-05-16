package tui

import (
	"context"
	"errors"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// errEngineUnavailable is surfaced (never panicked) when a command is issued
// with no engine wired — only possible in a misconfigured embedding.
var errEngineUnavailable = errors.New("engine unavailable")

// cycleFocus toggles keyboard focus between the chat input and the library
// search input (opening the search pane if needed). Used by tab in command
// mode for a quick chat<->search swap.
func (m Model) cycleFocus() (tea.Model, tea.Cmd) {
	if m.roomFocus == focusSearch {
		m.roomFocus = focusChat
		m.searchOpen = false
		m.searchInput.Blur()
		return m, m.chatInput.Focus()
	}
	m.roomFocus = focusSearch
	m.searchOpen = true
	m.chatInput.Blur()
	return m, m.searchInput.Focus()
}

// handleRoomKey handles command-mode (focusNone) keys: the host transport
// controls. They are gated on m.isHost(): a non-host's key is swallowed and a
// local toast explains why (the core would also reject it and emit a
// member-scoped PlaybackError; we never trust the client alone). Non-control
// keys in command mode are no-ops (never a crash).
func (m Model) handleRoomKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case " ", "space":
		return m.hostControl(func() core.Command {
			if m.clock.Paused || m.nowPlaying == nil {
				return core.Play{RoomID: m.roomID, By: m.memberID}
			}
			return core.Pause{RoomID: m.roomID, By: m.memberID}
		}, "play/pause")
	case "n":
		return m.hostControl(func() core.Command {
			return core.Skip{RoomID: m.roomID, By: m.memberID}
		}, "skip")
	case "right", "l":
		return m.hostControl(func() core.Command {
			return core.Seek{RoomID: m.roomID, By: m.memberID, Pos: m.seekTarget(+5 * time.Second)}
		}, "seek")
	case "left", "h":
		return m.hostControl(func() core.Command {
			return core.Seek{RoomID: m.roomID, By: m.memberID, Pos: m.seekTarget(-5 * time.Second)}
		}, "seek")
	case "K":
		return m.hostControl(func() core.Command {
			return core.Reorder{RoomID: m.roomID, By: m.memberID, From: m.queueSel(), To: m.queueSel() - 1}
		}, "reorder")
	case "J":
		return m.hostControl(func() core.Command {
			return core.Reorder{RoomID: m.roomID, By: m.memberID, From: m.queueSel(), To: m.queueSel() + 1}
		}, "reorder")
	}
	return m, nil
}

// hostControl issues a host-locked command if this session is the host;
// otherwise it shows a local explanatory toast (mirroring the core's
// member-scoped PlaybackError) and changes no state. build constructs the
// command lazily so non-hosts never even build one.
func (m Model) hostControl(build func() core.Command, action string) (tea.Model, tea.Cmd) {
	if !m.isHost() {
		return m.flashToast("only the host may "+action, true)
	}
	return m, m.submit(build())
}

// seekTarget clamps a relative seek to [0, duration]. Duration may be zero
// (unknown) in which case only the lower bound is enforced.
func (m Model) seekTarget(delta time.Duration) time.Duration {
	pos := m.clock.Now() + delta
	if pos < 0 {
		pos = 0
	}
	if m.nowPlaying != nil && m.nowPlaying.Duration > 0 && pos > m.nowPlaying.Duration {
		pos = m.nowPlaying.Duration
	}
	return pos
}

// queueSel returns the currently "selected" queue index for reorder. The MVP
// reorders the head of the queue; a full drag selection is deferred. Returns 0
// so K/J nudge the first pending track (still proves the gated path).
func (m Model) queueSel() int { return 0 }

// sendChat posts the chat input's text (if any) and clears the field.
func (m Model) sendChat() (tea.Model, tea.Cmd) {
	text := strings.TrimSpace(m.chatInput.Value())
	if text == "" {
		return m, nil
	}
	m.chatInput.SetValue("")
	return m, m.submit(core.SendChat{RoomID: m.roomID, By: m.memberID, Text: text})
}

// runSearch fires an async library search for the current query.
func (m Model) runSearch() (tea.Model, tea.Cmd) {
	q := strings.TrimSpace(m.searchInput.Value())
	if q == "" {
		return m, nil
	}
	if m.searcher == nil {
		return m.flashToast("library search unavailable", true)
	}
	m.searching = true
	srch := m.searcher
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		res, err := srch.Search(ctx, q)
		return searchResultMsg{Query: q, Results: res, Err: err}
	}
}

func (m Model) handleSearchResult(msg searchResultMsg) (tea.Model, tea.Cmd) {
	m.searching = false
	if msg.Err != nil {
		return m.flashToast("search failed: "+msg.Err.Error(), true)
	}
	m.searchResults = msg.Results
	m.searchSel = 0
	if len(msg.Results) == 0 {
		return m.flashToast("no results for "+msg.Query, false)
	}
	return m, nil
}

// enqueueSelected enqueues the highlighted search result. Host-only: a
// non-host's request is gated locally (and would be rejected by the core too).
func (m Model) enqueueSelected() (tea.Model, tea.Cmd) {
	if len(m.searchResults) == 0 {
		return m, nil
	}
	if m.searchSel < 0 || m.searchSel >= len(m.searchResults) {
		return m, nil
	}
	if !m.isHost() {
		return m.flashToast("only the host may enqueue tracks", true)
	}
	sel := m.searchResults[m.searchSel]
	nm, clear := m.flashToast("enqueued: "+sel.Title, false)
	return nm, tea.Batch(clear, m.submit(core.EnqueueTrack{RoomID: m.roomID, By: m.memberID, Track: sel.Track()}))
}

// handleCoreEvent folds one core.Event into the model. RoomState fully
// replaces the snapshot (the core re-broadcasts a complete state on every
// change), so the model never accumulates deltas and a missed event self-heals
// on the next snapshot. A member-scoped PlaybackError is shown only to the
// member it targets; an unscoped one to everyone.
func (m Model) handleCoreEvent(ev core.Event) (tea.Model, tea.Cmd) {
	switch e := ev.(type) {
	case core.RoomState:
		m.members = e.Members
		m.queue = e.Queue
		m.nowPlaying = e.NowPlaying
		m.clock = e.Clock
		m.hostID = e.HostID
		m.buffering = e.NowPlaying != nil && e.Clock.TrackID != "" && e.Clock.PosAtAnchor == 0 && !e.Clock.Paused
		m.relayout()
		return m, nil

	case core.AudioMount:
		m.mountURL = e.MountURL
		m.relayout()
		return m, nil

	case core.ChatPosted:
		m.appendChat(chatLine{nick: e.Nick, text: e.Text, at: e.At})
		m.relayout()
		return m, nil

	case core.MemberJoined:
		if e.Member.ID != m.memberID {
			m.appendChat(chatLine{system: true, text: e.Member.Nick + " joined", at: time.Now()})
			return m.flashToast(e.Member.Nick+" joined", false)
		}
		return m, nil

	case core.MemberLeft:
		m.appendChat(chatLine{system: true, text: e.Nick + " left", at: time.Now()})
		return m.flashToast(e.Nick+" left", false)

	case core.PlaybackError:
		// Member-scoped errors only concern that member.
		if e.Member != "" && e.Member != m.memberID {
			return m, nil
		}
		return m.flashToast(e.Message, true)

	case core.QueueEmpty:
		return m.flashToast("queue is empty", false)
	}
	return m, nil
}

// appendChat adds a line to the bounded chat log.
func (m *Model) appendChat(l chatLine) {
	m.chatLog = append(m.chatLog, l)
	if len(m.chatLog) > chatLogCap {
		m.chatLog = m.chatLog[len(m.chatLog)-chatLogCap:]
	}
}

// withToast sets a transient status toast (guarded by a monotonically
// increasing sequence so an older expiry timer cannot clear a newer toast) and
// returns the model. State mutation only — no command — so it is safe to call
// in pure Update-return expressions and in assertions. Callers that want the
// toast to auto-expire return toast (below) instead, which also schedules the
// clear timer.
func (m Model) withToast(text string, isErr bool) Model {
	m.toast = text
	m.toastErr = isErr
	m.toastSeq++
	return m
}

// flashToast sets a transient toast AND returns the command that clears it
// after toastDuration (unless a newer toast supersedes it first). This is the
// form used from Update so the toast actually fades; tests can still use
// withToast to assert the toast text without scheduling a real timer.
func (m Model) flashToast(text string, isErr bool) (tea.Model, tea.Cmd) {
	nm := m.withToast(text, isErr)
	seq := nm.toastSeq
	return nm, tea.Tick(toastDuration, func(time.Time) tea.Msg {
		return toastExpireMsg{seq: seq}
	})
}
