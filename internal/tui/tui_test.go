package tui

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// ansiRE strips ANSI escape sequences so content assertions are robust to the
// Lipgloss styling applied by View.
var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

// runCmd invokes a tea.Cmd and returns the message it produces (nil for a nil
// command). tea.Quit is a Cmd that returns tea.QuitMsg when called.
func runCmd(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	return cmd()
}

// --- fakes ---------------------------------------------------------------

// fakeEngine is a deterministic in-memory Engine for model tests. It records
// every submitted command and lets a test script JoinResults and feed events
// onto the subscription channel. No goroutines, no sleeps.
type fakeEngine struct {
	mu sync.Mutex

	submitted []core.Command
	submitErr error // returned by every Submit when set

	// joinResult is delivered on a JoinRoom's Reply channel. joinSubmitErr,
	// when set, makes Submit(JoinRoom) fail before any reply.
	joinResult    core.JoinResult
	joinSubmitErr error

	events    chan core.Event
	cancelled int
	subErr    error
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{events: make(chan core.Event, 32)}
}

func (f *fakeEngine) Submit(_ context.Context, c core.Command) error {
	f.mu.Lock()
	f.submitted = append(f.submitted, c)
	submitErr := f.submitErr
	joinErr := f.joinSubmitErr
	jr := f.joinResult
	f.mu.Unlock()

	if j, ok := c.(core.JoinRoom); ok {
		if joinErr != nil {
			return joinErr
		}
		j.Reply <- jr
		return nil
	}
	return submitErr
}

func (f *fakeEngine) Subscribe(roomID string, m core.MemberID) (<-chan core.Event, func(), error) {
	if f.subErr != nil {
		return nil, nil, f.subErr
	}
	cancel := func() {
		f.mu.Lock()
		f.cancelled++
		f.mu.Unlock()
	}
	return f.events, cancel, nil
}

func (f *fakeEngine) cmds() []core.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.Command(nil), f.submitted...)
}

func (f *fakeEngine) cancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelled
}

// lastCmdOfType returns the most recently submitted command of type T.
func lastCmdOfType[T core.Command](f *fakeEngine) (T, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var zero T
	for i := len(f.submitted) - 1; i >= 0; i-- {
		if c, ok := f.submitted[i].(T); ok {
			return c, true
		}
	}
	return zero, false
}

// fakeSearcher returns scripted results / error.
type fakeSearcher struct {
	results []SearchResult
	err     error
	lastQ   string
}

func (s *fakeSearcher) Search(_ context.Context, q string) ([]SearchResult, error) {
	s.lastQ = q
	if s.err != nil {
		return nil, s.err
	}
	return s.results, nil
}

// --- test helpers --------------------------------------------------------

func key(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+a":
		return tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	}
	r := []rune(s)
	return tea.KeyPressMsg{Code: r[0], Text: s}
}

func step(m tea.Model, msg tea.Msg) Model {
	nm, _ := m.Update(msg)
	return nm.(Model)
}

func stepCmd(m tea.Model, msg tea.Msg) (Model, tea.Cmd) {
	nm, cmd := m.Update(msg)
	return nm.(Model), cmd
}

// typeText feeds each rune of s as a key press into the model.
func typeText(m Model, s string) Model {
	for _, r := range s {
		m = step(m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m
}

// completeSubscribe runs the subscribe command + its result so the model is
// draining the fake engine's event channel.
func completeSubscribe(t *testing.T, m Model) Model {
	t.Helper()
	cmd := m.subscribeCmd()
	msg := runCmd(cmd)
	sm, ok := msg.(subscribedMsg)
	if !ok {
		t.Fatalf("subscribeCmd produced %T, want subscribedMsg", msg)
	}
	m2, _ := m.Update(sm)
	return m2.(Model)
}

func roomState(host core.MemberID, members []core.Member, q []core.Track, np *core.Track, clk core.PlaybackClock) core.RoomState {
	return core.RoomState{RoomID: "r", Members: members, Queue: q, NowPlaying: np, Clock: clk, HostID: host}
}

// --- Join flow tests -----------------------------------------------------

func TestJoinValidationRequiresRoomAndNick(t *testing.T) {
	eng := newFakeEngine()
	m := New(eng, nil, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})

	// Enter with empty room.
	m, cmd := stepCmd(m, key("enter"))
	if cmd != nil {
		t.Errorf("empty room should not submit; got cmd")
	}
	if m.joinErr == "" || !strings.Contains(m.joinErr, "room code") {
		t.Errorf("expected room-code error, got %q", m.joinErr)
	}

	// Fill room, leave nick empty.
	m = typeText(m, "café")
	m, cmd = stepCmd(m, key("enter"))
	if cmd != nil {
		t.Errorf("empty nick should not submit")
	}
	if !strings.Contains(m.joinErr, "nickname") {
		t.Errorf("expected nickname error, got %q", m.joinErr)
	}
	if len(eng.cmds()) != 0 {
		t.Errorf("no command should have been submitted, got %v", eng.cmds())
	}
}

func TestJoinSuccessTransitionsToRoom(t *testing.T) {
	eng := newFakeEngine()
	eng.joinResult = core.JoinResult{
		RoomID: "r", Member: core.Member{ID: "r-m1", Nick: "alice"}, HostID: "r-m1",
	}
	m := New(eng, nil, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = typeText(m, "r")
	m = step(m, key("tab"))
	m = typeText(m, "alice")

	m, cmd := stepCmd(m, key("enter"))
	if !m.joining {
		t.Fatal("model should be in joining state")
	}
	m = step(m, runCmd(cmd))
	if m.screen != screenRoom {
		t.Fatalf("expected screenRoom, joinErr=%q", m.joinErr)
	}
	if m.memberID != "r-m1" || m.hostID != "r-m1" || !m.isHost() {
		t.Errorf("identity not recorded: member=%q host=%q isHost=%v", m.memberID, m.hostID, m.isHost())
	}
	js, ok := lastCmdOfType[core.JoinRoom](eng)
	if !ok || js.RoomID != "r" || js.Nick != "alice" {
		t.Errorf("JoinRoom not submitted correctly: %+v ok=%v", js, ok)
	}
}

func TestJoinWrongPasswordStaysOnJoin(t *testing.T) {
	eng := newFakeEngine()
	eng.joinResult = core.JoinResult{RoomID: "r", Err: core.ErrWrongPassword}
	m := New(eng, nil, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = typeText(m, "r")
	m = step(m, key("tab"))
	m = typeText(m, "bob")

	m, cmd := stepCmd(m, key("enter"))
	m = step(m, runCmd(cmd))

	if m.screen != screenJoin {
		t.Fatalf("wrong password must keep the join screen, got screen=%d", m.screen)
	}
	if !strings.Contains(m.joinErr, "password") {
		t.Errorf("expected password error surfaced, got %q", m.joinErr)
	}
	if m.joining {
		t.Error("joining flag should be cleared after failure")
	}
}

func TestJoinSubmitErrorSurfaced(t *testing.T) {
	eng := newFakeEngine()
	eng.joinSubmitErr = core.ErrEngineClosed
	m := New(eng, nil, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = typeText(m, "r")
	m = step(m, key("tab"))
	m = typeText(m, "bob")
	m, cmd := stepCmd(m, key("enter"))
	m = step(m, runCmd(cmd))
	if m.screen != screenJoin || !strings.Contains(m.joinErr, "closed") {
		t.Errorf("submit error not surfaced: screen=%d err=%q", m.screen, m.joinErr)
	}
}

// --- Host-control gating -------------------------------------------------

func newRoomModel(t *testing.T, eng *fakeEngine, isHost bool) Model {
	t.Helper()
	self := core.MemberID("r-m1")
	host := self
	if !isHost {
		host = core.MemberID("r-m9")
	}
	eng.joinResult = core.JoinResult{RoomID: "r", Member: core.Member{ID: self, Nick: "me"}, HostID: host}
	m := New(eng, &fakeSearcher{}, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = typeText(m, "r")
	m = step(m, key("tab"))
	m = typeText(m, "me")
	m, cmd := stepCmd(m, key("enter"))
	m = step(m, runCmd(cmd))
	m = completeSubscribe(t, m)
	// Deliver an initial RoomState so now-playing/queue exist.
	np := &core.Track{ID: "t1", Title: "Song One", Artist: "Artist", Duration: 3 * time.Minute}
	m = step(m, coreEventMsg{Event: roomState(host,
		[]core.Member{{ID: self, Nick: "me"}, {ID: "r-m9", Nick: "hostie"}},
		[]core.Track{{ID: "t2", Title: "Next"}}, np, core.PlaybackClock{TrackID: "t1", Anchor: time.Now()})})
	return m
}

func TestHostControlsGatedForNonHost(t *testing.T) {
	keys := []string{"space", "n", "right", "left", "J", "K"}
	for _, k := range keys {
		t.Run("nonhost_"+k, func(t *testing.T) {
			eng := newFakeEngine()
			m := newRoomModel(t, eng, false)
			before := len(eng.cmds())
			m, _ = stepCmd(m, key(k))
			if got := len(eng.cmds()); got != before {
				if c, ok := lastCmdOfType[core.Play](eng); ok {
					t.Fatalf("non-host key %q submitted a host command %+v", k, c)
				}
				// Any new submitted command from a host key is a violation.
				t.Fatalf("non-host key %q submitted a command (count %d -> %d)", k, before, got)
			}
			if m.toast == "" || !m.toastErr {
				t.Errorf("non-host key %q should surface an error toast, got %q (err=%v)", k, m.toast, m.toastErr)
			}
		})
	}
}

func TestHostControlsWorkForHost(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)

	// space => Pause (track is playing, not paused).
	m, cmd := stepCmd(m, key("space"))
	step(m, runCmd(cmd)) // execute the submit command
	if _, ok := lastCmdOfType[core.Pause](eng); !ok {
		t.Errorf("host space did not submit Pause; cmds=%v", eng.cmds())
	}

	// n => Skip.
	_, cmd = m.Update(key("n"))
	runCmd(cmd)
	if _, ok := lastCmdOfType[core.Skip](eng); !ok {
		t.Errorf("host n did not submit Skip")
	}

	// right => Seek forward.
	_, cmd = m.Update(key("right"))
	runCmd(cmd)
	sk, ok := lastCmdOfType[core.Seek](eng)
	if !ok || sk.Pos < 0 {
		t.Errorf("host right did not submit a valid Seek: %+v ok=%v", sk, ok)
	}
}

// --- progress derived from PlaybackClock without network -----------------

func TestProgressDerivedFromClockNoNetwork(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)

	// A clock anchored 30s in the past, not paused -> Now() ~= 30s.
	np := &core.Track{ID: "t1", Title: "T", Artist: "A", Duration: 2 * time.Minute}
	clk := core.PlaybackClock{TrackID: "t1", PosAtAnchor: 30 * time.Second, Anchor: time.Now()}
	m = step(m, coreEventMsg{Event: roomState("r-m1", m.members, m.queue, np, clk)})

	before := len(eng.cmds())
	// Several ticks must NOT cause any engine calls (no per-tick network).
	for i := 0; i < 5; i++ {
		m, _ = stepCmd(m, tickMsg(time.Now()))
	}
	if got := len(eng.cmds()); got != before {
		t.Errorf("ticks caused engine calls (%d -> %d): progress must be local", before, got)
	}
	content := stripANSI(m.View().Content)
	if !strings.Contains(content, "0:30") && !strings.Contains(content, "0:31") {
		t.Errorf("progress position not rendered from clock; view:\n%s", content)
	}
}

// --- chat ----------------------------------------------------------------

func TestChatSendSubmitsAndClears(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, false) // chat is NOT host-locked
	m = step(m, key("c"))            // command mode -> focus chat
	if m.roomFocus != focusChat {
		t.Fatalf("c should focus chat, got roomFocus=%d", m.roomFocus)
	}
	m = typeText(m, "hello world")
	m, cmd := stepCmd(m, key("enter"))
	if cmd == nil {
		t.Fatal("chat enter produced no command")
	}
	runCmd(cmd)
	sc, ok := lastCmdOfType[core.SendChat](eng)
	if !ok || sc.Text != "hello world" {
		t.Errorf("SendChat not submitted correctly: %+v ok=%v", sc, ok)
	}
	if m.chatInput.Value() != "" {
		t.Errorf("chat input should be cleared after send, got %q", m.chatInput.Value())
	}
}

func TestChatPostedAppendsToLog(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	m = step(m, coreEventMsg{Event: core.ChatPosted{RoomID: "r", Nick: "zoe", Text: "yo", At: time.Now()}})
	content := stripANSI(m.View().Content)
	if !strings.Contains(content, "zoe") || !strings.Contains(content, "yo") {
		t.Errorf("chat message not rendered; view:\n%s", content)
	}
}

// --- search -> enqueue gating -------------------------------------------

func TestSearchThenEnqueueHostVsNonHost(t *testing.T) {
	results := []SearchResult{{TrackID: "s1", Title: "Found Song", Artist: "FA", StreamURL: "stream://s1"}}

	t.Run("host enqueues", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, true)
		m.searcher = &fakeSearcher{results: results}
		m = step(m, key("/")) // open search
		m = typeText(m, "song")
		m, cmd := stepCmd(m, key("enter")) // run search
		m = step(m, runCmd(cmd))           // searchResultMsg
		if len(m.searchResults) != 1 {
			t.Fatalf("expected 1 result, got %d", len(m.searchResults))
		}
		m, cmd = stepCmd(m, key("ctrl+a")) // enqueue selected
		// cmd is a Batch(clear, submit); run it (returns BatchMsg of cmds).
		runBatch(cmd)
		et, ok := lastCmdOfType[core.EnqueueTrack](eng)
		if !ok || et.Track.ID != "s1" {
			t.Errorf("host enqueue did not submit EnqueueTrack: %+v ok=%v", et, ok)
		}
	})

	t.Run("non-host gated", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, false)
		m.searcher = &fakeSearcher{results: results}
		m = step(m, key("/"))
		m = typeText(m, "song")
		m, cmd := stepCmd(m, key("enter"))
		m = step(m, runCmd(cmd))
		m, _ = stepCmd(m, key("ctrl+a"))
		if _, ok := lastCmdOfType[core.EnqueueTrack](eng); ok {
			t.Error("non-host must NOT submit EnqueueTrack")
		}
		if m.toast == "" || !m.toastErr {
			t.Errorf("non-host enqueue should surface a gating toast, got %q", m.toast)
		}
	})
}

func runBatch(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			runBatch(c)
		}
	}
}

func TestSearchErrorSurfacedNoCrash(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	m.searcher = &fakeSearcher{err: errors.New("navidrome down")}
	m = step(m, key("/"))
	m = typeText(m, "x")
	m, cmd := stepCmd(m, key("enter"))
	m = step(m, runCmd(cmd))
	if m.toast == "" || !m.toastErr {
		t.Errorf("search error should surface a toast, got %q", m.toast)
	}
}

// --- PlaybackError surfaced, not a crash ---------------------------------

func TestPlaybackErrorSurfacedAsToast(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, false)

	// Unscoped error: shown to everyone.
	m = step(m, coreEventMsg{Event: core.PlaybackError{RoomID: "r", Message: "audio start failed"}})
	if !strings.Contains(m.toast, "audio start failed") || !m.toastErr {
		t.Errorf("unscoped PlaybackError not surfaced; toast=%q", m.toast)
	}

	// Member-scoped error for a DIFFERENT member: must be ignored.
	m = step(m, coreEventMsg{Event: core.PlaybackError{RoomID: "r", Member: "someone-else", Message: "not yours"}})
	if strings.Contains(m.toast, "not yours") {
		t.Error("member-scoped error for another member must not be shown")
	}

	// Member-scoped error for THIS member: shown.
	m = step(m, coreEventMsg{Event: core.PlaybackError{RoomID: "r", Member: m.memberID, Message: "only the host may skip"}})
	if !strings.Contains(m.toast, "only the host may skip") {
		t.Errorf("own member-scoped error not surfaced; toast=%q", m.toast)
	}
	// View must still render (no crash).
	if stripANSI(m.View().Content) == "" {
		t.Error("View empty after PlaybackError")
	}
}

// --- window resize / tiny sizes do not panic ------------------------------

func TestViewNeverPanicsAcrossSizes(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	sizes := []struct{ w, h int }{
		{0, 0}, {1, 1}, {5, 3}, {20, 8}, {39, 11}, {40, 12}, {80, 24}, {200, 60}, {1, 100}, {100, 1},
	}
	for _, s := range sizes {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("View panicked at %dx%d: %v", s.w, s.h, r)
				}
			}()
			mm := step(m, tea.WindowSizeMsg{Width: s.w, Height: s.h})
			_ = mm.View()
			// Also exercise the join screen at this size.
			jm := New(eng, nil, Options{})
			jm = step(jm, tea.WindowSizeMsg{Width: s.w, Height: s.h})
			_ = jm.View()
		}()
	}
}

// --- View content assertions (ANSI-stripped) -----------------------------

func TestJoinViewContainsKeyElements(t *testing.T) {
	m := New(newFakeEngine(), nil, Options{})
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	c := stripANSI(m.View().Content)
	for _, want := range []string{"MusicSyncTui", "Room code", "Nickname", "Password"} {
		if !strings.Contains(c, want) {
			t.Errorf("join view missing %q; view:\n%s", want, c)
		}
	}
}

func TestRoomViewContainsKeyPanels(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: "http://host:8000/room/r.mp3"}})
	c := stripANSI(m.View().Content)
	for _, want := range []string{"Now Playing", "Listen", "Queue", "Chat", "Listeners", "Song One", "HOST"} {
		if !strings.Contains(c, want) {
			t.Errorf("room view missing %q; view:\n%s", want, c)
		}
	}
	if !strings.Contains(c, "room/r.mp3") {
		t.Errorf("mount URL not shown; view:\n%s", c)
	}
}

// qrBlockRune is the full-block glyph go-qrcode's ToSmallString uses for QR
// modules. It appears nowhere else in the room view (the progress bar uses
// box-drawing ━/─), so its presence in the ANSI-stripped content is a
// deterministic, exact signal that the QR was rendered.
const qrBlockRune = "█" // █

// TestMountQRHeightBudget asserts panelMount's documented height-budget
// behaviour: the QR is OMITTED when the terminal is too short to hold it
// without overflowing the left column, and PRESENT when the terminal is tall
// enough. The mount URL itself must remain visible in both cases (it is the
// always-functional escape hatch). Fully deterministic: no goroutines, no
// sleeps; output is ANSI-stripped before assertions.
func TestMountQRHeightBudget(t *testing.T) {
	const mountURL = "http://host:8000/room/r.mp3"

	// Small terminal (meets minWidth/minHeight so we get the full room
	// layout, but far too short for a ~20-row QR): QR must be hidden.
	t.Run("hidden_when_short", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, true)
		m = step(m, tea.WindowSizeMsg{Width: 100, Height: 24})
		m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountURL}})
		c := stripANSI(m.View().Content)
		if strings.Contains(c, qrBlockRune) {
			t.Errorf("QR should be hidden at height 24; view:\n%s", c)
		}
		if !strings.Contains(c, "room/r.mp3") {
			t.Errorf("mount URL must still be shown when QR is hidden; view:\n%s", c)
		}
	})

	// Tall terminal: QR must be rendered (and the URL still present).
	t.Run("present_when_tall", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, true)
		m = step(m, tea.WindowSizeMsg{Width: 100, Height: 60})
		m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountURL}})
		c := stripANSI(m.View().Content)
		if !strings.Contains(c, qrBlockRune) {
			t.Errorf("QR should be shown at height 60; view:\n%s", c)
		}
		if !strings.Contains(c, "room/r.mp3") {
			t.Errorf("mount URL must still be shown alongside QR; view:\n%s", c)
		}
	})
}

func TestHelpOverlayTogglesAndContainsBindings(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	m = step(m, key("?"))
	if !m.showHelp {
		t.Fatal("? should open help")
	}
	c := stripANSI(m.View().Content)
	for _, want := range []string{"Help", "play / pause", "skip", "quit"} {
		if !strings.Contains(c, want) {
			t.Errorf("help missing %q; view:\n%s", want, c)
		}
	}
	m = step(m, key("esc"))
	if m.showHelp {
		t.Error("esc should close help")
	}
}

// --- quit / teardown -----------------------------------------------------

func TestQuitKeysReturnQuitCmd(t *testing.T) {
	eng := newFakeEngine()

	// ctrl+c always quits, from any mode.
	m := newRoomModel(t, eng, true)
	_, cmd := m.Update(key("ctrl+c"))
	if msg := runCmd(cmd); msg != (tea.QuitMsg{}) {
		t.Errorf("ctrl+c did not yield QuitMsg, got %T", msg)
	}

	// 'q' quits in command mode (the room's default).
	m = newRoomModel(t, eng, true)
	if m.roomFocus != focusNone {
		t.Fatalf("room should start in command mode, got %d", m.roomFocus)
	}
	_, cmd = m.Update(key("q"))
	if msg := runCmd(cmd); msg != (tea.QuitMsg{}) {
		t.Errorf("q did not quit in command mode, got %T", msg)
	}

	// 'q' while typing in chat is TEXT, not quit.
	m = newRoomModel(t, eng, true)
	m = step(m, key("c")) // focus chat
	_, cmd = m.Update(key("q"))
	if msg := runCmd(cmd); msg == (tea.QuitMsg{}) {
		t.Error("q while typing in chat must not quit")
	}
}

func TestTeardownCancelsSubscriptionOnce(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	if m.cancelSub == nil {
		t.Fatal("subscription cancel not stored after subscribe")
	}
	m.Teardown()
	m.Teardown() // idempotent
	if eng.cancelCount() != 1 {
		t.Errorf("cancel called %d times, want exactly 1", eng.cancelCount())
	}
}

// --- in-process drain rearms (Elm loop) ----------------------------------

func TestInitReturnsBatchCommand(t *testing.T) {
	m := New(newFakeEngine(), nil, Options{})
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("Init should return a batched startup command (blink+spinner+tick)")
	}
	// Running the batch yields a tea.BatchMsg (slice of sub-commands).
	if _, ok := runCmd(cmd).(tea.BatchMsg); !ok {
		t.Errorf("Init command should produce a BatchMsg, got %T", runCmd(cmd))
	}
}

func TestCycleFocusTabSwapsChatAndSearch(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	if m.roomFocus != focusNone {
		t.Fatalf("room should start in command mode")
	}
	m = step(m, key("tab")) // command mode tab -> search
	if m.roomFocus != focusSearch || !m.searchOpen {
		t.Fatalf("tab should focus search, got focus=%d open=%v", m.roomFocus, m.searchOpen)
	}
	m = step(m, key("tab")) // search -> chat
	if m.roomFocus != focusChat {
		t.Fatalf("tab from search should focus chat, got %d", m.roomFocus)
	}
}

func TestExportedMessageConstructors(t *testing.T) {
	ev := CoreEventMsg(core.QueueEmpty{RoomID: "r"})
	if _, ok := ev.(coreEventMsg); !ok {
		t.Errorf("CoreEventMsg should wrap into coreEventMsg, got %T", ev)
	}
	if _, ok := CoreClosedMsg().(coreClosedMsg); !ok {
		t.Errorf("CoreClosedMsg should be coreClosedMsg, got %T", CoreClosedMsg())
	}
}

func TestAccessorsReflectState(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	if !m.InRoom() || !m.IsHost() || m.RoomID() != "r" || m.MemberID() != "r-m1" {
		t.Errorf("accessors wrong: inRoom=%v host=%v room=%q member=%q",
			m.InRoom(), m.IsHost(), m.RoomID(), m.MemberID())
	}
	if m.MemberCount() != 2 || m.NowPlayingTitle() != "Song One" || m.QueueLen() != 1 {
		t.Errorf("snapshot accessors wrong: members=%d np=%q qlen=%d",
			m.MemberCount(), m.NowPlayingTitle(), m.QueueLen())
	}
	m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: "http://h/x.mp3"}})
	if m.MountURL() != "http://h/x.mp3" {
		t.Errorf("MountURL accessor wrong: %q", m.MountURL())
	}
	m = step(m, coreEventMsg{Event: core.ChatPosted{RoomID: "r", Nick: "z", Text: "ping", At: time.Now()}})
	if !m.ChatContains("ping") {
		t.Error("ChatContains should find a posted message")
	}
	m = step(m, coreClosedMsg{})
	if !m.FeedEnded() {
		t.Error("FeedEnded should be true after coreClosedMsg")
	}
}

func TestWaitEventReArmsOnEachEvent(t *testing.T) {
	eng := newFakeEngine()
	// waitEventCmd is the in-process drain newRoomModel's subscribe path
	// installs. Feed an event, run the drain, assert it produces coreEventMsg.
	eng.events <- core.ChatPosted{RoomID: "r", Nick: "a", Text: "hi", At: time.Now()}
	msg := runCmd(waitEventCmd(eng.events))
	ce, ok := msg.(coreEventMsg)
	if !ok {
		t.Fatalf("waitEventCmd produced %T, want coreEventMsg", msg)
	}
	if _, ok := ce.Event.(core.ChatPosted); !ok {
		t.Errorf("event not delivered: %T", ce.Event)
	}
	// Closed channel -> coreClosedMsg.
	close(eng.events)
	if _, ok := runCmd(waitEventCmd(eng.events)).(coreClosedMsg); !ok {
		t.Error("closed channel should yield coreClosedMsg")
	}
}
