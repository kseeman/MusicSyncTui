package sshserver

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/ssh"
)

// nopProgramHandler is a TUIHandler that returns a minimal program. The
// constructor never runs it (no port is bound), so a bare program is enough to
// satisfy the signature.
func nopProgramHandler(ssh.Session) *tea.Program {
	return tea.NewProgram(nopModel{})
}

type nopModel struct{}

func (nopModel) Init() tea.Cmd                       { return nil }
func (nopModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return nopModel{}, nil }
func (nopModel) View() tea.View                      { return tea.NewView("") }

// TestEnsureHostKeyGenerates verifies that EnsureHostKey creates an ed25519
// key pair when none exists, that the containing directory is 0700 and the
// private key file is 0600.
func TestEnsureHostKeyGenerates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ssh")
	keyPath := filepath.Join(dir, "musicsync_ed25519")

	if err := EnsureHostKey(keyPath); err != nil {
		t.Fatalf("EnsureHostKey: %v", err)
	}

	// Private key must exist with 0600 perms.
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat host key: %v", err)
	}
	if got := keyInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("host key perms = %o, want %o", got, 0o600)
	}

	// Public key (path + ".pub") should also have been written.
	if _, err := os.Stat(keyPath + ".pub"); err != nil {
		t.Errorf("expected public key at %s: %v", keyPath+".pub", err)
	}

	// Containing directory must be 0700.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat host key dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("host key dir perms = %o, want %o", got, 0o700)
	}

	// The generated key must be a usable ed25519 OpenSSH private key.
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host key: %v", err)
	}
	if !bytes.Contains(raw, []byte("OPENSSH PRIVATE KEY")) {
		t.Errorf("host key does not look like an OpenSSH private key:\n%s", raw)
	}
}

// TestEnsureHostKeyIdempotent verifies that a second EnsureHostKey call reuses
// the existing key on disk rather than regenerating it.
func TestEnsureHostKeyIdempotent(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "ssh", "musicsync_ed25519")

	if err := EnsureHostKey(keyPath); err != nil {
		t.Fatalf("first EnsureHostKey: %v", err)
	}
	first, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host key after first call: %v", err)
	}

	if err := EnsureHostKey(keyPath); err != nil {
		t.Fatalf("second EnsureHostKey: %v", err)
	}
	second, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host key after second call: %v", err)
	}

	if !bytes.Equal(first, second) {
		t.Errorf("host key changed across calls: EnsureHostKey is not idempotent")
	}
}

// TestNewReturnsServer verifies that New builds a non-nil *ssh.Server without
// error given a valid host key path and handler. It does not bind any port.
func TestNewReturnsServer(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "ssh", "musicsync_ed25519")

	srv, err := New(keyPath, nopProgramHandler, Hardening{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv == nil {
		t.Fatal("New returned a nil *ssh.Server")
	}

	// The constructor must have produced (or loaded) the host key as a
	// side effect, so a usable host signer is configured.
	if len(srv.HostSigners) == 0 {
		t.Errorf("expected at least one configured host signer")
	}
}
