// Package client implements the `musicsync` local wrapper: it (1) launches the
// interactive SSH TUI to musicsyncd and (2) drives a LOCAL mpv pointed at the
// room's audio mount, retargeting when the room/track changes, degrading
// gracefully when mpv is absent.
//
// Every effectful boundary is an injectable interface so the whole wrapper is
// unit-testable without a real ssh client, a real mpv, or a real network:
//
//   - SSHCommand is a PURE builder (host/port/user/identity/extra -> argv).
//   - Runner runs the built command (real impl = os/exec, stdio inherited;
//     tests inject a fake that never spawns ssh).
//   - The mount poller talks to an httptest.Server in tests.
//   - The local-mpv driver reuses internal/audio/mpvipc against the same
//     in-test fake-mpv-socket pattern the mpvipc package itself uses.
package client

import (
	"errors"
	"strconv"
)

// SSHCommand is the fully-specified, pure description of the ssh invocation to
// the musicsyncd SSH TUI. Build it with NewSSHCommand and turn it into an argv
// with Args (both side-effect free and table-tested).
type SSHCommand struct {
	// Host is the server hostname (required).
	Host string
	// Port is the SSH port; 0 / 22 means "do not pass -p" (ssh default).
	Port int
	// User is the SSH login user; empty means "do not prefix user@".
	User string
	// IdentityFile, if set, is passed as `-i <file>`.
	IdentityFile string
	// Extra are additional raw ssh arguments inserted before the destination
	// (e.g. ["-o","StrictHostKeyChecking=accept-new"]). Never trusted to
	// contain the destination.
	Extra []string
}

// ErrNoHost is returned by Args when Host is empty.
var ErrNoHost = errors.New("client: ssh host is required")

// NewSSHCommand builds an SSHCommand. It performs no validation (Args does), so
// it is trivially pure and the zero-value rules live in one place.
func NewSSHCommand(host string, port int, user, identityFile string, extra ...string) SSHCommand {
	return SSHCommand{
		Host:         host,
		Port:         port,
		User:         user,
		IdentityFile: identityFile,
		Extra:        extra,
	}
}

// Args returns the argv (NOT including the leading "ssh" program name) for the
// invocation, or ErrNoHost if Host is empty.
//
// Ordering is deterministic: [-p PORT] [-i IDENTITY] [extra...] DEST, where
// DEST is "user@host" when User is set else "host". The destination is always
// last so injected Extra args can never be confused with it.
func (s SSHCommand) Args() ([]string, error) {
	if s.Host == "" {
		return nil, ErrNoHost
	}
	args := make([]string, 0, 6+len(s.Extra))
	// Only emit -p for a non-default, positive port (22 and 0 use ssh's default).
	if s.Port > 0 && s.Port != 22 {
		args = append(args, "-p", strconv.Itoa(s.Port))
	}
	if s.IdentityFile != "" {
		args = append(args, "-i", s.IdentityFile)
	}
	args = append(args, s.Extra...)
	dest := s.Host
	if s.User != "" {
		dest = s.User + "@" + s.Host
	}
	args = append(args, dest)
	return args, nil
}

// Program is the ssh client binary name. Kept as a constant (not configurable)
// so the builder stays pure; the Runner resolves it on PATH.
const Program = "ssh"
