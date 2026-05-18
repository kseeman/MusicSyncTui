package tui

import qrcode "github.com/skip2/go-qrcode"

// asciiQR renders content as a compact half-block ASCII QR code string,
// suitable for embedding in a Lipgloss panel. It uses the lowest recovery
// level (smallest module count -> fewest terminal rows, which matters in a
// constrained SSH TUI) since the encoded value is a short, low-stakes URL.
//
// On any encoding failure it returns ("", false) so the caller can fall back
// to showing the URL prominently without the QR — the QR is a convenience
// "audio escape hatch", never load-bearing.
//
// Dependency justification: github.com/skip2/go-qrcode is a single, widely
// used, pure-Go library whose go.mod declares zero third-party dependencies
// (stdlib only). ToSmallString returns the rendered QR directly as a string
// (half-block characters), so no io.Writer plumbing or extra terminal-render
// dependency (e.g. qrterminal -> rsc.io/qr) is pulled in. This keeps the
// dependency surface minimal while still giving the universal, zero-install
// audio escape hatch the plan calls for.
func asciiQR(content string) (string, bool) {
	if content == "" {
		return "", false
	}
	q, err := qrcode.New(content, qrcode.Low)
	if err != nil {
		return "", false
	}
	// Keep the quiet-zone border (DisableBorder defaults to false) so the code
	// stays scannable by phone cameras.
	s := q.ToSmallString(false)
	if s == "" {
		return "", false
	}
	return s, true
}
