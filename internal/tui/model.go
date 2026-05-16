// Package tui holds the Bubble Tea (v2) models and views for MusicSyncTui:
// the join screen, the composite room screen (now-playing + progress, audio
// mount + ASCII QR, queue, chat, presence), a library-search overlay and a
// help overlay. It is transport-agnostic: it depends on the small Engine and
// Searcher consumer ports (this package), never on internal/audio,
// internal/source or the SSH layer, so it is fully unit-testable without
// mpv/network/SSH. It may import core *types* — dependencies point inward
// (tui -> core); core never imports tui (asserted by TestCoreImportBoundary).
package tui

import (
	"context"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// screen is the top-level UI state.
type screen int

const (
	// screenJoin collects room code, nickname and optional password and
	// submits a JoinRoom; on success it transitions to screenRoom.
	screenJoin screen = iota
	// screenRoom is the live composite room view.
	screenRoom
)

// roomFocus is which interactive pane currently has keyboard focus in the
// room screen (chat input vs. library search). The help screen is an overlay
// flag, not a focus.
type roomFocus int

const (
	// focusNone is "command mode": no text input is capturing keys, so
	// single-letter shortcuts (host controls, ?, q, c, /) are active. The room
	// starts here so the host can drive playback immediately and help/quit
	// work without first dismissing an input.
	focusNone roomFocus = iota
	// focusChat: the chat input captures keys (printables/enter go to chat);
	// esc returns to command mode.
	focusChat
	// focusSearch: the library search input captures keys; esc closes search.
	focusSearch
)

// tickInterval is the progress/animation cadence. ~250ms per the plan: cheap,
// smooth enough for a progress bar, and crucially does NO network work — the
// position is derived locally from the last PlaybackClock.
const tickInterval = 250 * time.Millisecond

// toastDuration is how long a transient status toast stays visible.
const toastDuration = 4 * time.Second

// chatLogCap bounds retained chat lines so a long-lived session does not grow
// unbounded.
const chatLogCap = 200

// Model is the per-session Bubble Tea model. It is constructed via New with
// injected ports so it never depends on concrete audio/subsonic/SSH. The Elm
// contract is honoured: Update returns (tea.Model, tea.Cmd); View returns a
// tea.View.
type Model struct {
	engine   Engine
	searcher Searcher

	// onSubscribed, when set by a transport (sshtui), receives the event
	// channel + cancel + this session's identity the instant the model
	// subscribes. The transport then owns draining (a bridge goroutine ->
	// program.Send) and teardown (including a precise LeaveRoom), and the
	// model does NOT start its in-process drain. When nil (unit tests, simple
	// embeddings) the model drains the channel itself via waitEventCmd. Either
	// way the resulting messages (coreEventMsg/coreClosedMsg) are identical, so
	// Update is transport-agnostic and fully testable without SSH.
	onSubscribed func(sub Subscription)

	screen screen
	width  int
	height int

	theme theme

	// join screen inputs.
	joinInputs []textinput.Model
	joinIdx    int
	joining    bool
	joinErr    string

	// identity / room (populated after a successful join).
	roomID   string
	memberID core.MemberID
	hostID   core.MemberID
	nick     string

	// live room state (latest snapshot).
	members    []core.Member
	queue      []core.Track
	nowPlaying *core.Track
	clock      core.PlaybackClock
	mountURL   string

	// subscription handle (set after Subscribe; called on teardown).
	cancelSub func()
	feedEnded bool

	// chat.
	chatLog   []chatLine
	chatVP    viewport.Model
	chatInput textinput.Model

	// library search.
	searchInput   textinput.Model
	searchResults []SearchResult
	searchSel     int
	searching     bool
	searchOpen    bool

	roomFocus roomFocus
	showHelp  bool

	// transient toast.
	toast    string
	toastErr bool
	toastSeq uint64

	spinner   spinner.Model
	buffering bool

	// marquee animation offset for long now-playing titles.
	marqueeOff int

	// quitting guards a single teardown.
	quitting bool
}

// chatLine is one rendered chat entry (or a system join/leave notice).
type chatLine struct {
	nick   string
	text   string
	at     time.Time
	system bool
}

// Options configures a Model.
type Options struct {
	// InitialRoom / InitialNick pre-fill (and, if both non-empty, can be used
	// by a transport to auto-submit) the join form. Optional.
	InitialRoom string
	InitialNick string
}

// New constructs a Model with the injected engine and searcher ports. A nil
// searcher disables library search (the panel shows a hint instead) but the
// model is still fully usable; a nil engine makes join a no-op error (guarded,
// never a panic) — the composition root always supplies both.
func New(engine Engine, searcher Searcher, opts Options) Model {
	th := newTheme()

	mkInput := func(placeholder string, width int) textinput.Model {
		ti := textinput.New()
		ti.Placeholder = placeholder
		ti.SetWidth(width)
		ti.CharLimit = 64
		return ti
	}

	room := mkInput("room code", 24)
	room.SetValue(opts.InitialRoom)
	room.Focus()
	nick := mkInput("nickname", 24)
	nick.SetValue(opts.InitialNick)
	pass := mkInput("password (optional)", 24)
	pass.EchoMode = textinput.EchoPassword

	chatIn := mkInput("message — enter to send", 40)
	chatIn.CharLimit = 280

	searchIn := mkInput("search library — enter to search", 40)

	sp := spinner.New(spinner.WithSpinner(spinner.Dot))
	sp.Style = th.subtitle

	vp := viewport.New()
	vp.SoftWrap = true

	return Model{
		engine:      engine,
		searcher:    searcher,
		screen:      screenJoin,
		theme:       th,
		joinInputs:  []textinput.Model{room, nick, pass},
		chatInput:   chatIn,
		chatVP:      vp,
		searchInput: searchIn,
		spinner:     sp,
		roomFocus:   focusNone, // room starts in command mode
	}
}

// Init implements tea.Model. It starts the cursor blink and the progress tick.
func (m Model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, m.spinner.Tick, tickCmd())
}

// tickCmd schedules the next progress/animation tick. It performs no network
// work; the position is derived from the last PlaybackClock in the handler.
func tickCmd() tea.Cmd {
	return tea.Tick(tickInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// isHost reports whether this session's member is the room host. Host controls
// are gated on this and never on client-side trust alone — the core re-checks
// every host-locked command and surfaces a PlaybackError if violated.
func (m Model) isHost() bool {
	return m.memberID != "" && m.memberID == m.hostID
}

// submit is a guarded engine.Submit: a nil engine (only possible in a
// misconfigured embedding) yields a surfaced error instead of a panic.
func (m Model) submit(c core.Command) tea.Cmd {
	eng := m.engine
	return func() tea.Msg {
		if eng == nil {
			return toastMsg{text: "engine unavailable", err: true}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := eng.Submit(ctx, c); err != nil {
			return toastMsg{text: err.Error(), err: true}
		}
		return nil
	}
}

// toastMsg is an internal request to show a transient toast (used by submit
// failures and other async commands).
type toastMsg struct {
	text string
	err  bool
}
