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
		m.panelMount(colW, h),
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

// radioTierLabel / syncedTierLabel are the in-panel labels that frame the two
// listening tiers shown inline in the Listen panel: the zero-install "radio"
// URL/QR (works in any browser, trails the host's pause/skip by a few seconds
// — the browser media-element buffer we cannot control, a known tradeoff not a
// bug) and the install-once "synced" companion command (tight, responsive to
// host controls). Both are short, but the Listen panel inner width is only
// ~w/2-4 columns so the labelled lines WRAP at narrow widths; the QR show/hide
// guard therefore measures the body's ACTUAL rendered height at the live panel
// width rather than assuming a row count — see listenBody / qrFits.
const (
	radioTierLabel  = "radio · any browser · ~secs behind:"
	syncedTierLabel = "synced · responsive (install once):"
)

// panelInnerWidth is the single source of truth for the content width inside
// a left-column panel rendered at column width colW. boxed() renders the
// panel body via t.panel.Width(colW-2) and the rounded border consumes one
// more cell per side, so the wrappable inner content is colW-4. panelMount
// and qrFits BOTH derive the tag-wrap width from here so they
// cannot diverge (the BLOCKER: a hardcoded "tag is 1 row" assumption made
// the height guard reserve too few rows whenever the tag wrapped). Clamped
// to >=1 so a hostile/zero terminal size can never feed lipgloss a negative
// width.
func panelInnerWidth(colW int) int {
	pw := colW - 4
	if pw < 1 {
		pw = 1
	}
	return pw
}

// listenBody is the SINGLE construction of the Listen panel's content, shared
// verbatim by BOTH panelMount (what is drawn) and qrFits (what is measured).
// Routing both call sites through one expression is the structural guarantee
// the two can never diverge — the regression class (a hardcoded per-line/row
// assumption making the height guard reserve too few rows once a line wrapped)
// is impossible by construction because the height guard measures THIS exact
// string. It renders the two listening tiers inline — radio (the mount URL/QR,
// zero install) and synced (the copy-pasteable companion command) — each on
// its own labelled, width-constrained block so the wrap is deterministic and
// identical between measurement and render. qr == "" builds the no-QR body
// (URL + command, always visible); a non-empty qr appends the QR art.
func (m Model) listenBody(pw int, qr string) string {
	t := m.theme
	parts := []string{
		t.tier.Width(pw).Render(radioTierLabel),
		t.mount.Width(pw).Render(m.mountURL),
		t.tier.Width(pw).Render(syncedTierLabel),
		t.mount.Width(pw).Render(companionCmd(m.mountURL)),
	}
	if qr != "" {
		parts = append(parts, t.qr.Render(qr))
	}
	return strings.Join(parts, "\n")
}

// qrDisplayCols is the maximum display width across the QR's lines — the
// horizontal space the QR art needs inside the panel. Used by the
// horizontal-fit guard so a QR wider than the panel inner width is never
// shown (lipgloss would otherwise re-wrap it into unscannable garbage and
// push the column wider than the terminal).
func qrDisplayCols(qr string) int {
	max := 0
	for _, ln := range strings.Split(qr, "\n") {
		if w := lipgloss.Width(ln); w > max {
			max = w
		}
	}
	return max
}

func (m Model) panelMount(w, termH int) string {
	if m.mountURL == "" {
		return m.boxed("Listen", m.theme.subtitle.Render("audio mount not ready\n(host has not started a track,\nor mpv is unavailable)"), w)
	}
	pw := panelInnerWidth(w)
	body := m.listenBody(pw, "") // URL + synced command, always visible
	if qr, ok := asciiQR(m.mountURL); ok && m.qrFits(qr, w, termH) {
		// Show the QR only when it fits BOTH the panel's height budget and
		// its inner width. Otherwise the URL+command alone are the (still-
		// functional, never load-bearing) escape hatch. Without these guards a
		// ~18-row, 33-col QR overflows the left column / pushes it past the
		// terminal edge on ordinary terminals (the reviewer-reproduced scroll
		// bug). Built via the SAME listenBody as the height guard measures.
		body = m.listenBody(pw, qr)
	}
	return m.boxed("Listen", body, w)
}

// companionCmd derives the copy-pasteable synced-tier command from a mount URL
// shaped like "http://<host>:8000/room/<code>.mp3" (what musicsyncd serves).
// Parsing is best-effort and never load-bearing: on any unexpected shape it
// falls back to the literal placeholder form so the help screen always shows a
// usable command and never panics (the URL/QR escape hatch still works).
func companionCmd(mountURL string) string {
	host, code := "<host>", "<code>"
	s := mountURL
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	slash := strings.IndexByte(s, '/')
	if slash > 0 {
		hostport := s[:slash]
		if c := strings.IndexByte(hostport, ':'); c > 0 {
			hostport = hostport[:c]
		}
		if hostport != "" {
			host = hostport
		}
		rest := s[slash+1:]
		if r, ok := strings.CutPrefix(rest, "room/"); ok {
			r = strings.TrimSuffix(r, ".mp3")
			if r != "" {
				code = r
			}
		}
	}
	return "musicsync audio --room " + code + " " + host
}

// qrFits reports whether the QR can be shown without the room layout
// overflowing the terminal. It is the single show/hide decision for the QR
// and enforces TWO independent guards, both required:
//
//   - Vertical: the left column is NowPlaying + Listen + Queue stacked. Its
//     height depends on how each panel's content wraps at the live width
//     (track titles, listener chips and — the BLOCKER — the Listen body's
//     labelled URL/command lines all wrap at narrow widths), so we MEASURE
//     the actual rendered heights of the sibling panels and the Listen panel
//     built from the SAME listenBody panelMount draws, rather than trusting a
//     hardcoded per-line/row constant. We require
//     leftColRows + header + footer <= termH where leftColRows already
//     accounts for the QR.
//   - Horizontal: the QR's widest line must fit the panel inner width pw, or
//     lipgloss re-wraps the QR (unscannable) and the column is pushed past
//     the terminal's right edge.
//
// Purely deterministic measurement on the model + the passed terminal size;
// a zero/garbage height or width simply hides the QR (never panics).
func (m Model) qrFits(qr string, colW, termH int) bool {
	if termH <= 0 || colW <= 0 {
		return false
	}
	pw := panelInnerWidth(colW)

	// Horizontal guard: QR art must fit the panel inner width.
	if qrDisplayCols(qr) > pw {
		return false
	}

	// Vertical guard. Measure the siblings and the Listen frame as actually
	// rendered so wrapping at any width is accounted for exactly.
	header := lipgloss.Height(m.header(m.viewW()))
	footer := lipgloss.Height(m.footer(m.viewW()))
	npRows := lipgloss.Height(m.panelNowPlaying(colW))
	queueRows := lipgloss.Height(m.panelQueue(colW))

	// Listen panel WITH the QR, built via the SAME listenBody panelMount draws
	// (labelled radio URL + synced command, each width-wrapped, then the QR)
	// inside the 2-row rounded border — so the measured height is exactly the
	// drawn height and the two can never diverge.
	listenRows := lipgloss.Height(m.boxed("Listen", m.listenBody(pw, qr), colW))

	leftColRows := npRows + listenRows + queueRows
	return leftColRows+header+footer <= termH
}

// viewW is the effective terminal width View() lays out at (mirrors viewRoom's
// w<=0 -> 80 fallback) so header/footer height measurement in qrFits matches
// what View actually renders.
func (m Model) viewW() int {
	if m.width <= 0 {
		return 80
	}
	return m.width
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
		t.panelTitle.Render("Hearing the audio — two tiers"),
		t.tier.Render("radio (zero install)") + t.help.Render("  the Listen URL/QR — open in any"),
		t.help.Render("  browser or player. Works everywhere; runs ~a few seconds"),
		t.help.Render("  behind the host's pause/skip (browser buffer, not a bug)."),
		t.tier.Render("synced (install once)") + t.help.Render("  the companion command shown"),
		t.help.Render("  in the Listen panel — tight, responsive to host controls."),
		t.help.Render("  Install once with ") + t.helpKey.Render("make install") + t.help.Render(", then run it:"),
		"  " + t.mount.Render(companionCmd(m.mountURL)),
		t.subtitle.Render("  (the Listen panel shows BOTH the radio URL and this synced"),
		t.subtitle.Render("  command inline, clearly labelled — copy whichever you want.)"),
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
