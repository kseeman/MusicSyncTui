package core_test

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// forbiddenPrefixes are import paths internal/core (and its full transitive
// dependency closure) must never pull in. This enforces the keystone
// architectural rule: the core is transport-agnostic and points inward only.
//
// The check is on the *transitive* closure (go list -deps) so a violation
// hidden behind a helper package is still caught.
var forbiddenPrefixes = []string{
	"github.com/kseeman/MusicSyncTui/internal/tui",
	"github.com/kseeman/MusicSyncTui/internal/sshserver",
	"github.com/kseeman/MusicSyncTui/internal/transport",
	"github.com/kseeman/MusicSyncTui/internal/audio",
	"github.com/kseeman/MusicSyncTui/internal/source",
	"github.com/kseeman/MusicSyncTui/internal/config",
	"github.com/kseeman/MusicSyncTui/cmd",
	"charm.land/", // bubbletea, lipgloss, wish, log
	"github.com/charmbracelet/",
	"github.com/gorilla/websocket",
	"nhooyr.io/websocket",
	"github.com/coder/websocket",
}

// goListPackage is the subset of `go list -json` we consume.
type goListPackage struct {
	ImportPath string
	Deps       []string
}

// TestCoreImportBoundary asserts internal/core imports nothing forbidden,
// transitively. It shells to the go tool (the authoritative source of the
// build's dependency graph) rather than re-implementing import resolution.
//
// Scope note: `go list -deps` here inspects the *non-test* import graph only
// (test-only imports are excluded), so a forbidden import added in a
// core-internal `package core` _test.go would not be caught by this check.
// Currently moot — every core test lives in external package core_test.
func TestCoreImportBoundary(t *testing.T) {
	out, err := exec.Command(
		"go", "list", "-deps", "-json",
		"github.com/kseeman/MusicSyncTui/internal/core",
	).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list failed: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("go list failed: %v", err)
	}

	// `go list -deps -json` emits a stream of concatenated JSON objects.
	dec := json.NewDecoder(strings.NewReader(string(out)))
	var allImports []string
	for dec.More() {
		var p goListPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decoding go list output: %v", err)
		}
		// The core package itself plus every dependency's path.
		allImports = append(allImports, p.ImportPath)
	}
	if len(allImports) == 0 {
		t.Fatal("go list returned no packages")
	}

	for _, imp := range allImports {
		// The core package and its own test-only coretest subpackage are
		// allowed; everything else is checked against the deny list. (Tests
		// are not part of `go list -deps` of the non-test package, so the
		// coretest fake never appears here anyway.)
		if imp == "github.com/kseeman/MusicSyncTui/internal/core" {
			continue
		}
		for _, bad := range forbiddenPrefixes {
			if strings.HasPrefix(imp, bad) {
				t.Errorf("internal/core transitively imports forbidden package %q (matched prefix %q)", imp, bad)
			}
		}
	}
}

// TestCoreOnlyStdlibFirstParty is a stricter companion: every non-stdlib
// dependency of internal/core must live under this module. The core has no
// legitimate third-party dependency at all in M2.
func TestCoreOnlyStdlibFirstParty(t *testing.T) {
	out, err := exec.Command(
		"go", "list", "-deps", "-json",
		"github.com/kseeman/MusicSyncTui/internal/core",
	).Output()
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var p goListPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ip := p.ImportPath
		if ip == "github.com/kseeman/MusicSyncTui/internal/core" {
			continue
		}
		// Stdlib paths have no dot in the first path segment.
		first := ip
		if i := strings.IndexByte(ip, '/'); i >= 0 {
			first = ip[:i]
		}
		isStdlib := !strings.Contains(first, ".")
		isFirstParty := strings.HasPrefix(ip, "github.com/kseeman/MusicSyncTui/")
		if !isStdlib && !isFirstParty {
			t.Errorf("internal/core depends on unexpected third-party package %q (M2 core must be stdlib-only)", ip)
		}
	}
}
