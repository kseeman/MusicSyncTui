package tui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// wsRE collapses runs of whitespace (incl. the newlines/padding lipgloss
// inserts when a panel word-wraps) to a single space so a wrapped framing
// line is still matchable as a contiguous string. Non-vacuous: a removed or
// changed framing constant still fails the substring check below.
var wsRE = regexp.MustCompile(`\s+`)

func normWS(s string) string { return strings.TrimSpace(wsRE.ReplaceAllString(s, " ")) }

// radioTierMarker / syncedTierMarker are hardcoded literal copies of the two
// expected in-panel tier labels — deliberately NOT aliases of the production
// radioTierLabel/syncedTierLabel constants, so reverting or emptying either
// production constant makes the substring checks below FAIL (non-vacuity).
// radio conveys (a) zero-install/universal ("any browser") and (b) slightly
// behind the host ("~secs behind"); synced conveys the install-once,
// responsive companion. Matched after whitespace-normalisation so panel
// word-wrap cannot defeat them.
const (
	radioTierMarker  = "radio · any browser · ~secs behind:"
	syncedTierMarker = "synced · responsive (install once):"
)

// mountForHelp is a representative musicsyncd mount URL; companionCmd must
// derive the exact copy-pasteable command from it for the help screen.
const mountForHelp = "http://music.example.com:8000/room/jazz.mp3"

// TestRadioTierFramingInBothBranches asserts the Listen panel renders BOTH
// listening tiers inline — the radio URL (always the functional escape hatch)
// AND the synced companion command derived from the live mount URL — each
// under its own distinguishable label, in BOTH height regimes: QR hidden
// (short terminal) and QR shown (tall terminal). Deterministic: no
// goroutines/sleeps; ANSI-stripped before assertions.
func TestRadioTierFramingInBothBranches(t *testing.T) {
	const mountURL = "http://host:8000/room/r.mp3"
	// The synced command must be the exact one companionCmd derives from the
	// live mount URL — proves the inline command line is real, not a literal.
	const wantSynced = "musicsync audio --room r host"

	assertBothTiers := func(t *testing.T, c string) {
		t.Helper()
		n := normWS(c)
		if !strings.Contains(n, radioTierMarker) {
			t.Errorf("radio-tier label %q missing; view:\n%s", radioTierMarker, c)
		}
		if !strings.Contains(n, syncedTierMarker) {
			t.Errorf("synced-tier label %q missing; view:\n%s", syncedTierMarker, c)
		}
		if !strings.Contains(c, "room/r.mp3") {
			t.Errorf("radio mount URL must still show (escape hatch); view:\n%s", c)
		}
		if !strings.Contains(c, wantSynced) {
			t.Errorf("synced companion command %q missing inline; view:\n%s", wantSynced, c)
		}
	}

	t.Run("qr_hidden_short", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, true)
		m = step(m, tea.WindowSizeMsg{Width: 100, Height: 24}) // too short for the QR
		m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountURL}})
		c := stripANSI(m.View().Content)
		if strings.Contains(c, qrBlockRune) {
			t.Fatalf("QR should be hidden at height 24; view:\n%s", c)
		}
		assertBothTiers(t, c)
	})

	t.Run("qr_shown_tall", func(t *testing.T) {
		eng := newFakeEngine()
		m := newRoomModel(t, eng, true)
		m = step(m, tea.WindowSizeMsg{Width: 100, Height: 60}) // tall enough for the QR
		m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountURL}})
		c := stripANSI(m.View().Content)
		if !strings.Contains(c, qrBlockRune) {
			t.Fatalf("QR should be shown at height 60; view:\n%s", c)
		}
		assertBothTiers(t, c)
	})
}

// TestRadioTierMarkerMatchesProductionConstant keeps the hardcoded literals the
// view assertions match in lock-step with the production radioTierLabel /
// syncedTierLabel. If either drifts this fails (so the hardcoded copies stay
// honest) WITHOUT making the rendered-content assertions vacuous (they match
// literals, not the constants).
func TestRadioTierMarkerMatchesProductionConstant(t *testing.T) {
	if radioTierLabel != radioTierMarker {
		t.Fatalf("radioTierLabel %q drifted from test literal %q — update radioTierMarker", radioTierLabel, radioTierMarker)
	}
	if syncedTierLabel != syncedTierMarker {
		t.Fatalf("syncedTierLabel %q drifted from test literal %q — update syncedTierMarker", syncedTierLabel, syncedTierMarker)
	}
}

// TestHelpScreenHasCompanionCommand asserts the help/about screen surfaces the
// exact synced-tier companion command derived from the live mount URL, plus
// the two-tier framing and the one-line install reference.
func TestHelpScreenHasCompanionCommand(t *testing.T) {
	eng := newFakeEngine()
	m := newRoomModel(t, eng, true)
	m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountForHelp}})
	m = step(m, key("?"))
	if !m.showHelp {
		t.Fatal("? should open help")
	}
	c := stripANSI(m.View().Content)

	wantCmd := "musicsync audio --room jazz music.example.com"
	if !strings.Contains(c, wantCmd) {
		t.Errorf("help missing exact companion command %q; view:\n%s", wantCmd, c)
	}
	for _, want := range []string{"radio", "synced", "make install"} {
		if !strings.Contains(c, want) {
			t.Errorf("help missing two-tier framing token %q; view:\n%s", want, c)
		}
	}
}

// TestCompanionCmdDerivation pins companionCmd's parsing + its never-panic
// placeholder fallback for unexpected URL shapes (the URL/QR is never
// load-bearing).
func TestCompanionCmdDerivation(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://music.example.com:8000/room/jazz.mp3", "musicsync audio --room jazz music.example.com"},
		{"http://10.0.0.5:8000/room/r.mp3", "musicsync audio --room r 10.0.0.5"},
		{"https://host/room/code.mp3", "musicsync audio --room code host"},
		{"", "musicsync audio --room <code> <host>"},
		{"garbage", "musicsync audio --room <code> <host>"},
		{"http://host:8000/other/path", "musicsync audio --room <code> host"},
	}
	for _, c := range cases {
		if got := companionCmd(c.in); got != c.want {
			t.Errorf("companionCmd(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestMakefileHasRequiredTargets is a non-flaky file-content check (no make
// shelling): the repo Makefile must declare the four required targets and the
// documented install-dir resolution order. Locating it via the package dir
// keeps the test independent of the caller's working directory.
func TestMakefileHasRequiredTargets(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("locate repo root: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	mk := string(b)
	for _, want := range []string{
		"build:", "install:", "install-server:", "test:",
		".PHONY:", "test ./... -timeout 120s",
		".local/bin", "GOBIN",
	} {
		if !strings.Contains(mk, want) {
			t.Errorf("Makefile missing required fragment %q", want)
		}
	}
	// install/install-server must build the right command dirs.
	if !strings.Contains(mk, "./cmd/musicsync") || !strings.Contains(mk, "./cmd/musicsyncd") {
		t.Errorf("Makefile must build ./cmd/musicsync and ./cmd/musicsyncd")
	}
}

// maxLineWidth returns the widest display width across s's lines (ANSI must
// already be stripped). Used to assert the rendered room never exceeds the
// terminal width and the QR never exceeds the panel inner width.
func maxLineWidth(s string) int {
	max := 0
	for _, ln := range strings.Split(s, "\n") {
		if w := lipgloss.Width(ln); w > max {
			max = w
		}
	}
	return max
}

// TestQRNeverOverflowsAcrossWrapRegimes is the regression test for the exact
// bug the user reported ("terminal position jumped around, had to scroll").
//
// radioTierTag is 41 display columns but the Listen panel inner width is only
// ~w/2-4 columns, so lipgloss wraps the tag to 2 rows (w 52..86) or 3 rows
// (w<=50). The old qrFitsHeightBudget reserved a HARDCODED single row for the
// tag, so at ordinary sizes like w=80,h=40 the QR fit horizontally and the
// hardcoded height budget passed, but the wrapped tag made the real left
// column one row taller than budgeted -> the rendered view exceeded the
// terminal height and the terminal scrolled.
//
// The invariant proven here, at every (w,h) and every tag-wrap regime:
// whenever the QR is present, (a) the full rendered View fits within h rows
// and within w columns, and (b) the QR's widest line fits the Listen panel
// inner width. This test FAILS against the buggy hardcoded-chrome code
// (caught first at w=80,h=40) and PASSES after the measure-actual-height +
// horizontal-guard fix.
func TestQRNeverOverflowsAcrossWrapRegimes(t *testing.T) {
	const mountURL = "http://host:8000/room/r.mp3"
	widths := []int{48, 50, 52, 60, 72, 80, 86, 88, 100}
	// The inline two-tier Listen body (labelled radio URL + synced command,
	// each wrapping at ~w/2-4 cols) is taller than the old single tag, so the
	// QR now only fits in roomier terminals. 50 and 72 are added so the sawQR
	// vacuity guard keeps seeing the QR in a meaningful spread of roomy cases
	// (it currently fits at h∈{50,60,72} for w>=80) WITHOUT weakening the
	// zero-overflow assertion, which still runs at every (w,h) the QR appears.
	heights := []int{34, 36, 40, 50, 60, 72}

	sawQR := false
	for _, w := range widths {
		for _, h := range heights {
			t.Run(itoa(w)+"x"+itoa(h), func(t *testing.T) {
				eng := newFakeEngine()
				m := newRoomModel(t, eng, true)
				m = step(m, tea.WindowSizeMsg{Width: w, Height: h})
				m = step(m, coreEventMsg{Event: core.AudioMount{RoomID: "r", MountURL: mountURL}})
				c := stripANSI(m.View().Content)
				if !strings.Contains(c, qrBlockRune) {
					return // QR hidden here: nothing to assert for this case.
				}
				sawQR = true

				// (a) full rendered view must fit the terminal box.
				rows := strings.Count(c, "\n") + 1
				if rows > h {
					t.Fatalf("QR shown but rendered view is %d rows > terminal height %d "+
						"(w=%d): left column overflowed -> scroll bug; view:\n%s", rows, h, w, c)
				}
				if cols := maxLineWidth(c); cols > w {
					t.Fatalf("QR shown but rendered view is %d cols > terminal width %d "+
						"(h=%d): column pushed past right edge; view:\n%s", cols, w, h, c)
				}

				// (b) the QR art itself must fit the Listen panel inner width.
				colW := w/2 - 1
				pw := panelInnerWidth(colW)
				qr, ok := asciiQR(mountURL)
				if !ok {
					t.Fatal("asciiQR failed for a known-good URL")
				}
				if qc := qrDisplayCols(qr); qc > pw {
					t.Fatalf("QR shown but its %d cols exceed panel inner width %d "+
						"(w=%d,h=%d): QR re-wrapped/unscannable", qc, pw, w, h)
				}
			})
		}
	}
	if !sawQR {
		t.Fatal("vacuity guard: QR was never shown in any (w,h) case — the test " +
			"asserted nothing; widen the matrix or check the show/hide logic")
	}
}

// itoa is a tiny dependency-free int->string for subtest names.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// repoRoot walks up from the test binary's package dir to the module root
// (the dir containing go.mod). Bounded walk; never panics.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for i := 0; i < 16; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", os.ErrNotExist
}
