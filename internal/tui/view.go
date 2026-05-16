package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// minWidth/minHeight are the smallest terminal the room layout targets. Below
// this we render a compact single-column fallback (never panic).
const (
	minWidth  = 40
	minHeight = 12
)

// relayout resizes the embedded Bubbles components to the current terminal
// size. It is defensive against tiny/zero sizes (pre-first WindowSizeMsg, or a
// hostile client) so View never indexes out of range or panics.
func (m *Model) relayout() {
	w := m.width
	h := m.height
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}

	// Chat viewport: right column, lower half. Clamp to >=1.
	chatW := w/2 - 4
	if chatW < 10 {
		chatW = 10
	}
	chatH := h/2 - 4
	if chatH < 3 {
		chatH = 3
	}
	m.chatVP.SetWidth(chatW)
	m.chatVP.SetHeight(chatH)
	m.chatVP.SetContent(m.renderChatLog(chatW))
	m.chatVP.GotoBottom()

	inW := w/2 - 6
	if inW < 8 {
		inW = 8
	}
	m.chatInput.SetWidth(inW)
	m.searchInput.SetWidth(inW)
}

// View implements tea.Model. In Bubble Tea v2 View returns a tea.View wrapping
// the rendered (styled) content. It never panics regardless of terminal size.
func (m Model) View() tea.View {
	var content string
	switch m.screen {
	case screenJoin:
		content = m.viewJoin()
	default:
		if m.showHelp {
			content = m.viewHelp()
		} else {
			content = m.viewRoom()
		}
	}
	return tea.NewView(m.theme.app.Render(content))
}

// --- Join screen ---------------------------------------------------------

func (m Model) viewJoin() string {
	t := m.theme
	var b strings.Builder
	b.WriteString(t.title.Render("MusicSyncTui"))
	b.WriteString("  ")
	b.WriteString(t.subtitle.Render("terminal-native shared listening"))
	b.WriteString("\n\n")

	labels := []string{"Room code", "Nickname", "Password"}
	for i, ti := range m.joinInputs {
		marker := "  "
		if i == m.joinIdx {
			marker = t.helpKey.Render("> ")
		}
		b.WriteString(marker)
		b.WriteString(t.subtitle.Render(fmt.Sprintf("%-9s ", labels[i])))
		b.WriteString(ti.View())
		b.WriteString("\n")
	}

	b.WriteString("\n")
	if m.joining {
		b.WriteString(m.spinner.View() + t.subtitle.Render(" joining…"))
	} else if m.joinErr != "" {
		b.WriteString(t.toastError.Render(" " + m.joinErr + " "))
	} else {
		b.WriteString(t.subtitle.Render("tab to move · enter to join · esc to quit"))
	}

	box := t.panel.BorderForeground(lipgloss.Color(colPrimary)).Render(b.String())
	if m.width > 0 && m.height > 0 {
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	}
	return box
}

// --- Room screen ---------------------------------------------------------

func (m Model) viewRoom() string {
	t := m.theme
	w := m.width
	h := m.height
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}

	// Compact fallback for very small terminals: single column, no panic.
	if w < minWidth || h < minHeight {
		small := strings.Join([]string{
			t.title.Render("MusicSyncTui"),
			m.nowPlayingLine(),
			t.subtitle.Render(fmt.Sprintf("%d listeners · %d queued", len(m.members), len(m.queue))),
			t.subtitle.Render("terminal too small — resize"),
		}, "\n")
		return small + m.toastBar(w)
	}

	colW := w/2 - 1

	left := lipgloss.JoinVertical(lipgloss.Left,
		m.panelNowPlaying(colW),
		m.panelMount(colW),
		m.panelQueue(colW),
	)
	right := lipgloss.JoinVertical(lipgloss.Left,
		m.panelPresence(colW),
		m.panelChatOrSearch(colW),
	)

	header := m.header(w)
	body := lipgloss.JoinHorizontal(lipgloss.Top, left, right)
	footer := m.footer(w) + m.toastBar(w)
	return lipgloss.JoinVertical(lipgloss.Left, header, body, footer)
}

// nowPlayingLine is a one-line summary of the current track for the compact
// (tiny-terminal) fallback layout.
func (m Model) nowPlayingLine() string {
	t := m.theme
	if m.nowPlaying == nil {
		return t.subtitle.Render("— nothing playing —")
	}
	state := "▶"
	if m.clock.Paused {
		state = "❚❚"
	}
	return t.nowTitle.Render(state+" "+m.nowPlaying.Title) + t.nowArtist.Render(" — "+m.nowPlaying.Artist)
}

func (m Model) header(w int) string {
	t := m.theme
	role := t.listenerBadge.Render(" listener ")
	if m.isHost() {
		role = t.hostBadge.Render(" HOST ")
	}
	title := t.title.Render("MusicSyncTui")
	room := t.subtitle.Render("room " + m.roomID + " · " + m.nick)
	left := title + "  " + room
	pad := w - lipgloss.Width(left) - lipgloss.Width(role)
	if pad < 1 {
		pad = 1
	}
	return left + strings.Repeat(" ", pad) + role
}

func (m Model) footer(w int) string {
	t := m.theme
	var keys string
	switch m.roomFocus {
	case focusChat:
		keys = "typing chat · enter send · esc command mode"
	case focusSearch:
		keys = "searching · enter run · ↑↓ select · ctrl+a enqueue · esc back"
	default:
		keys = "c chat · / search · ? help · q quit"
		if m.isHost() {
			keys = "space play/pause · n skip · ←/→ seek · J/K reorder · " + keys
		}
	}
	return t.subtitle.Render(truncate(keys, w))
}

// panelNowPlaying renders the now-playing title/artist plus a progress bar
// driven by PlaybackClock.Now() — derived locally on each tick, never via a
// network call.
func (m Model) panelNowPlaying(w int) string {
	t := m.theme
	inner := w - 4
	if inner < 4 {
		inner = 4
	}
	var title, artist string
	if m.nowPlaying != nil {
		title = m.marquee(m.nowPlaying.Title, inner)
		artist = m.nowPlaying.Artist
	} else {
		title = "— nothing playing —"
		artist = ""
	}
	pos := m.clock.Now()
	if pos < 0 {
		pos = 0
	}
	var dur time.Duration
	if m.nowPlaying != nil {
		dur = m.nowPlaying.Duration
	}
	bar := m.progressBar(inner, pos, dur)
	state := "▶"
	if m.clock.Paused || m.nowPlaying == nil {
		state = "❚❚"
	}
	buf := ""
	if m.buffering {
		buf = "  " + m.spinner.View() + t.subtitle.Render(" buffering")
	}
	body := strings.Join([]string{
		t.nowTitle.Render(title) + buf,
		t.nowArtist.Render(artist),
		"",
		t.subtitle.Render(state) + " " + bar,
		t.subtitle.Render(fmt.Sprintf("%s / %s", fmtDur(pos), fmtDur(dur))),
	}, "\n")
	return m.boxed("Now Playing", body, w)
}

func (m Model) panelMount(w int) string {
	t := m.theme
	if m.mountURL == "" {
		return m.boxed("Listen", t.subtitle.Render("audio mount not ready\n(host has not started a track,\nor mpv is unavailable)"), w)
	}
	body := t.mount.Render(m.mountURL) + "\n\n" + t.subtitle.Render("open this URL in any audio player")
	if qr, ok := asciiQR(m.mountURL); ok && m.qrFitsHeightBudget(qr) {
		// Show the QR only when it fits the panel's height budget; otherwise
		// the URL alone is the (still-functional, never load-bearing) escape
		// hatch. Without this guard a ~20-row QR overflows the left column on
		// ordinary-height terminals.
		body = t.mount.Render(m.mountURL) + "\n" + t.qr.Render(qr)
	}
	return m.boxed("Listen", body, w)
}

// qrFitsHeightBudget reports whether the rendered QR (qr) is short enough to
// add to the Listen panel without the left column (NowPlaying + Listen +
// Queue) plus header/footer overflowing the current terminal height.
//
// The left column shares the screen with the header (1 row), footer (~1 row),
// the NowPlaying panel (~7 rows incl. its border) and the Queue panel (a
// 3-row minimum incl. its border). The Listen panel itself adds a title row,
// the URL row and its own 2-row border. Everything below is what remains for
// the QR art; we require the QR to fit strictly inside it. The check is purely
// arithmetic on m.height (set from WindowSizeMsg) so it is deterministic and
// cannot panic at any size — a zero/garbage height simply hides the QR.
func (m Model) qrFitsHeightBudget(qr string) bool {
	h := m.height
	if h <= 0 {
		return false
	}
	qrRows := strings.Count(qr, "\n") + 1
	const chrome = 1 + 1 + 7 + 3 + 4 // header+footer+NowPlaying+Queue+Listen frame
	return qrRows+chrome <= h
}

func (m Model) panelQueue(w int) string {
	t := m.theme
	if m.nowPlaying == nil && len(m.queue) == 0 {
		return m.boxed("Queue", t.subtitle.Render("empty — host can / to search & enqueue"), w)
	}
	var lines []string
	if m.nowPlaying != nil {
		lines = append(lines, t.queueCurrent.Render("♪ "+truncate(m.nowPlaying.Title+" — "+m.nowPlaying.Artist, w-6)))
	}
	for i, tr := range m.queue {
		if i >= 8 {
			lines = append(lines, t.queueIndex.Render(fmt.Sprintf("  …and %d more", len(m.queue)-i)))
			break
		}
		idx := t.queueIndex.Render(fmt.Sprintf("%2d ", i+1))
		lines = append(lines, idx+t.queueItem.Render(truncate(tr.Title+" — "+tr.Artist, w-8)))
	}
	return m.boxed("Queue", strings.Join(lines, "\n"), w)
}

func (m Model) panelPresence(w int) string {
	t := m.theme
	var chips []string
	for _, mem := range m.members {
		initials := initialsOf(mem.Nick)
		chip := t.avatar(string(mem.ID)).Render(initials)
		if mem.ID == m.hostID {
			chip += t.hostBadge.Render("H")
		}
		chips = append(chips, chip)
	}
	body := strings.Join(chips, " ")
	if body == "" {
		body = t.subtitle.Render("(no listeners)")
	}
	return m.boxed(fmt.Sprintf("Listeners (%d)", len(m.members)), body, w)
}

func (m Model) panelChatOrSearch(w int) string {
	if m.searchOpen && m.roomFocus == focusSearch {
		return m.panelSearch(w)
	}
	return m.panelChat(w)
}

func (m Model) panelChat(w int) string {
	t := m.theme
	body := m.chatVP.View() + "\n" + t.subtitle.Render("» ") + m.chatInput.View()
	title := "Chat"
	if m.roomFocus == focusChat {
		title = "Chat ◂"
	}
	return m.boxed(title, body, w)
}

func (m Model) panelSearch(w int) string {
	t := m.theme
	var b strings.Builder
	b.WriteString(t.subtitle.Render("🔎 ") + m.searchInput.View() + "\n")
	if m.searching {
		b.WriteString(m.spinner.View() + t.subtitle.Render(" searching…"))
	} else if len(m.searchResults) == 0 {
		b.WriteString(t.subtitle.Render("type a query, enter to search"))
	} else {
		for i, r := range m.searchResults {
			if i >= 8 {
				b.WriteString(t.queueIndex.Render(fmt.Sprintf("  …and %d more\n", len(m.searchResults)-i)))
				break
			}
			cur := "  "
			st := t.queueItem
			if i == m.searchSel {
				cur = t.helpKey.Render("> ")
				st = t.queueCurrent
			}
			b.WriteString(cur + st.Render(truncate(r.Title+" — "+r.Artist, w-8)) + "\n")
		}
		hint := "ctrl+a to enqueue"
		if !m.isHost() {
			hint = "enqueue is host-only"
		}
		b.WriteString(t.subtitle.Render(hint))
	}
	return m.boxed("Library Search ◂", b.String(), w)
}

func (m Model) viewHelp() string {
	t := m.theme
	row := func(k, d string) string {
		return t.helpKey.Render(fmt.Sprintf("%-12s", k)) + t.help.Render(d)
	}
	lines := []string{
		t.title.Render("MusicSyncTui — Help"),
		"",
		t.subtitle.Render("The room starts in command mode (no input focused)."),
		row("c", "focus chat (esc to return)"),
		row("/", "focus library search (esc to return)"),
		row("tab", "swap chat / search focus"),
		row("enter", "send chat / run search"),
		row("↑ ↓", "move search selection"),
		row("ctrl+a", "enqueue selected track (host only)"),
		"",
		t.panelTitle.Render("Host controls (only the host)"),
		row("space", "play / pause"),
		row("n", "skip to next track"),
		row("←/→ h/l", "seek -5s / +5s"),
		row("J / K", "move queued track down / up"),
		"",
		row("?", "toggle this help"),
		row("q / ctrl+c", "quit (leaves the room)"),
		"",
		t.subtitle.Render("Non-host playback keys are disabled and show a notice."),
		t.subtitle.Render("press any key to close"),
	}
	box := t.panel.BorderForeground(lipgloss.Color(colPrimary)).Render(strings.Join(lines, "\n"))
	if m.width > 0 && m.height > 0 {
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	}
	return box
}

// --- helpers -------------------------------------------------------------

func (m Model) boxed(title, body string, w int) string {
	t := m.theme
	// Panel width is the caller's column minus the 1-cell border on each side.
	// Clamp to >=1 so a hostile/zero size can never feed lipgloss a negative
	// width (defensive: callers only reach here at w>=minWidth, but View must
	// never panic regardless of terminal size).
	pw := w - 2
	if pw < 1 {
		pw = 1
	}
	head := t.panelTitle.Render(title)
	st := t.panel
	return st.Width(pw).Render(head + "\n" + body)
}

// toastBar renders the transient status toast (if any) as a final line.
func (m Model) toastBar(w int) string {
	if m.toast == "" {
		return ""
	}
	st := m.theme.toastInfo
	if m.toastErr {
		st = m.theme.toastError
	}
	return "\n" + st.Render(" "+truncate(m.toast, w-2)+" ")
}

func (m Model) renderChatLog(w int) string {
	t := m.theme
	if len(m.chatLog) == 0 {
		return t.subtitle.Render("no messages yet — say hi 👋")
	}
	var b strings.Builder
	for i, l := range m.chatLog {
		if i > 0 {
			b.WriteByte('\n')
		}
		if l.system {
			b.WriteString(t.chatMeta.Render("— " + l.text + " —"))
			continue
		}
		b.WriteString(t.chatNick.Render(l.nick) + t.chatMeta.Render(" "+l.at.Format("15:04")+" ") + t.chatText.Render(l.text))
	}
	return b.String()
}

// progressBar draws a fixed-width unicode progress bar from pos/dur. A zero or
// unknown duration renders an empty track (no division by zero).
func (m Model) progressBar(width int, pos, dur time.Duration) string {
	if width < 1 {
		width = 1
	}
	frac := 0.0
	if dur > 0 {
		frac = float64(pos) / float64(dur)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
	}
	filled := int(frac * float64(width))
	if filled > width {
		filled = width
	}
	t := m.theme
	return t.progressFill.Render(strings.Repeat("━", filled)) +
		t.progressTrack.Render(strings.Repeat("─", width-filled))
}

// marquee scrolls text horizontally when it exceeds width, animated by the
// model's tick-driven offset. Short text is returned unchanged.
func (m Model) marquee(s string, width int) string {
	if width < 4 || len([]rune(s)) <= width {
		return s
	}
	r := []rune(s + "   •   ")
	off := m.marqueeOff % len(r)
	rotated := append(append([]rune{}, r[off:]...), r[:off]...)
	return string(rotated[:width])
}

func truncate(s string, w int) string {
	if w < 1 {
		w = 1
	}
	r := []rune(s)
	if len(r) <= w {
		return s
	}
	if w <= 1 {
		return "…"
	}
	return string(r[:w-1]) + "…"
}

func initialsOf(nick string) string {
	nick = strings.TrimSpace(nick)
	if nick == "" {
		return "??"
	}
	parts := strings.Fields(nick)
	if len(parts) >= 2 {
		return strings.ToUpper(string([]rune(parts[0])[:1]) + string([]rune(parts[1])[:1]))
	}
	r := []rune(nick)
	if len(r) >= 2 {
		return strings.ToUpper(string(r[:2]))
	}
	return strings.ToUpper(string(r))
}

func fmtDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	mnt := d / time.Minute
	sec := (d % time.Minute) / time.Second
	return fmt.Sprintf("%d:%02d", mnt, sec)
}

// compile-time guard: Model satisfies tea.Model.
var _ tea.Model = Model{}

// compile-time guard: core types are referenced (keeps the import meaningful
// even if the event switch is later refactored).
var _ = core.RoomState{}
