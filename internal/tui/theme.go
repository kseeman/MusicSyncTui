package tui

import "charm.land/lipgloss/v2"

// theme holds the Lipgloss styles for the TUI. Colours are true-color and
// Lipgloss auto-downsamples to the client terminal's profile (Wish forwards
// the SSH client's COLORTERM/TERM), so a 16-color terminal still renders
// sanely. Borders are rounded for the "modern" feel called for in the plan.
type theme struct {
	app           lipgloss.Style
	title         lipgloss.Style
	subtitle      lipgloss.Style
	panel         lipgloss.Style
	panelTitle    lipgloss.Style
	hostBadge     lipgloss.Style
	listenerBadge lipgloss.Style

	nowTitle  lipgloss.Style
	nowArtist lipgloss.Style

	progressFill  lipgloss.Style
	progressTrack lipgloss.Style

	queueItem    lipgloss.Style
	queueCurrent lipgloss.Style
	queueIndex   lipgloss.Style

	chatNick lipgloss.Style
	chatText lipgloss.Style
	chatMeta lipgloss.Style

	mount lipgloss.Style
	qr    lipgloss.Style
	// tier tags the Listen panel's zero-install "radio" path: informational,
	// not an error — faint accent so it reads as a known tradeoff, not a bug.
	tier lipgloss.Style

	toastInfo  lipgloss.Style
	toastError lipgloss.Style

	help    lipgloss.Style
	helpKey lipgloss.Style

	// avatarPalette is cycled by stable hash to colour presence initials.
	avatarPalette []lipgloss.Style
}

// accent colours (true-color; downsampled automatically by Lipgloss).
const (
	colPrimary = "#7D56F4"
	colAccent  = "#43BF6D"
	colError   = "#E5484D"
	colMuted   = "#8C8C9A"
	colText    = "#E6E6EB"
	colTrackBg = "#2A2A35"
)

// newTheme builds the style set. It is constructed once per session.
func newTheme() theme {
	primary := lipgloss.Color(colPrimary)
	accent := lipgloss.Color(colAccent)
	muted := lipgloss.Color(colMuted)
	text := lipgloss.Color(colText)

	panel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(muted).
		Padding(0, 1)

	avatarHues := []string{
		"#7D56F4", "#43BF6D", "#F2C14E", "#E5484D",
		"#56B6F4", "#F46FB2", "#9B59B6", "#1ABC9C",
	}
	avatars := make([]lipgloss.Style, 0, len(avatarHues))
	for _, h := range avatarHues {
		avatars = append(avatars, lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#101018")).
			Background(lipgloss.Color(h)).
			Padding(0, 1))
	}

	return theme{
		app: lipgloss.NewStyle().Foreground(text),
		title: lipgloss.NewStyle().
			Bold(true).
			Foreground(primary),
		subtitle: lipgloss.NewStyle().Foreground(muted),
		panel:    panel,
		panelTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(primary),
		hostBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#101018")).
			Background(accent).
			Padding(0, 1),
		listenerBadge: lipgloss.NewStyle().Foreground(muted),

		nowTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(text),
		nowArtist: lipgloss.NewStyle().Foreground(muted),

		progressFill:  lipgloss.NewStyle().Foreground(primary),
		progressTrack: lipgloss.NewStyle().Foreground(lipgloss.Color(colTrackBg)),

		queueItem: lipgloss.NewStyle().Foreground(text),
		queueCurrent: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		queueIndex: lipgloss.NewStyle().Foreground(muted),

		chatNick: lipgloss.NewStyle().Bold(true).Foreground(primary),
		chatText: lipgloss.NewStyle().Foreground(text),
		chatMeta: lipgloss.NewStyle().Faint(true).Foreground(muted),

		mount: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		qr:   lipgloss.NewStyle().Foreground(text),
		tier: lipgloss.NewStyle().Faint(true).Foreground(accent),

		toastInfo: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#101018")).
			Background(accent).
			Padding(0, 1),
		toastError: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(lipgloss.Color(colError)).
			Padding(0, 1),

		help: lipgloss.NewStyle().Foreground(text),
		helpKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(primary),

		avatarPalette: avatars,
	}
}

// avatar returns the colour style for a member, chosen by a stable hash of the
// member ID so the same member keeps the same colour across renders.
func (t theme) avatar(id string) lipgloss.Style {
	if len(t.avatarPalette) == 0 {
		return lipgloss.NewStyle()
	}
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return t.avatarPalette[int(h)%len(t.avatarPalette)]
}
