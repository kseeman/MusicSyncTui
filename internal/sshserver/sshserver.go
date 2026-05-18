// Package sshserver builds the Wish (v2) SSH server: it ensures an ed25519
// host key exists, configures anonymous authentication for the MVP (any
// public key plus keyboard-interactive), and serves a per-session Bubble Tea
// program through the wish/bubbletea middleware.
//
// Auth is anonymous at the SSH layer (any key / keyboard-interactive);
// identity is the nickname and room membership is established inside the TUI
// via a room code + optional password (M4). The per-session Bubble Tea
// program is supplied by the composition root as a ProgramHandler so this
// package never imports internal/tui or internal/transport, keeping the SSH
// layer independent of the concrete UI and the live-event bridge. Returning a
// *tea.Program (not just a model) is what lets the sshtui bridge call
// program.Send to push live core events into a running session.
package sshserver

import (
	"fmt"
	"os"
	"path/filepath"

	"charm.land/wish/v2"
	"charm.land/wish/v2/bubbletea"
	"github.com/charmbracelet/keygen"
	"github.com/charmbracelet/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// TUIHandler returns the per-session *tea.Program to run for an SSH session.
// It is supplied by the composition root (wiring in the sshtui bridge) so this
// package never imports internal/tui or internal/transport. It is an alias of
// the wish/bubbletea ProgramHandler, whose contract requires the program's
// input/output to be wired to the session (use bubbletea.MakeOptions).
type TUIHandler = bubbletea.ProgramHandler

// EnsureHostKey loads the ed25519 host key at path, generating (and writing)
// a new one if it does not yet exist. It returns the path that Wish should
// be pointed at.
func EnsureHostKey(path string) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create host key dir: %w", err)
		}
	}
	// keygen.New loads the pair if it exists, otherwise generates ed25519.
	// WithWrite persists a freshly generated key to disk.
	if _, err := keygen.New(path, keygen.WithKeyType(keygen.Ed25519), keygen.WithWrite()); err != nil {
		return fmt.Errorf("ensure ed25519 host key: %w", err)
	}
	return nil
}

// New constructs the Wish SSH server. hostKeyPath is the (existing or
// to-be-generated) ed25519 host key, and handler returns the per-session
// Bubble Tea program. h carries the SSH-layer resource caps / rate limits
// (its zero value disables every limit, so passing Hardening{} is a safe
// no-op).
//
// The listen address is intentionally not configured here: the composition
// root binds its own net.Listener (fail-fast on a bad address) and hands it to
// srv.Serve, which ignores srv.Addr entirely. Keeping the address out of this
// constructor leaves exactly one source of truth for the bind address.
//
// Middleware ordering note: wish composes first-to-last and runs the LAST
// entry first, so the hardening middleware is placed last to wrap (and gate)
// the Bubble Tea middleware — an over-cap / rate-limited connection is
// rejected with a clear message before any TUI/program is started.
func New(hostKeyPath string, handler TUIHandler, h Hardening) (*ssh.Server, error) {
	if err := EnsureHostKey(hostKeyPath); err != nil {
		return nil, err
	}

	srv, err := wish.NewServer(
		wish.WithHostKeyPath(hostKeyPath),
		// MVP auth: accept anyone. Identity becomes nickname/room-code in M4.
		wish.WithPublicKeyAuth(func(ssh.Context, ssh.PublicKey) bool { return true }),
		wish.WithKeyboardInteractiveAuth(func(ssh.Context, gossh.KeyboardInteractiveChallenge) bool { return true }),
		wish.WithMiddleware(
			// ProgramHandler (not the plain model Handler) so the sshtui
			// bridge can obtain the *tea.Program and push live core events
			// into the running session via program.Send.
			bubbletea.MiddlewareWithProgramHandler(handler),
			// Outermost (runs first): caps + per-IP rate limit.
			hardeningMiddleware(h),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("build wish server: %w", err)
	}
	return srv, nil
}
