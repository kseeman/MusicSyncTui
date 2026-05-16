package client

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// Runner runs the SSH client to completion, wiring it to an interactive
// terminal. It is an interface purely for testability: the production impl
// shells out via os/exec with the process's real stdio inherited (so ssh sees
// a tty and allocates a PTY for the Wish/Bubble Tea TUI); tests inject a fake
// that records the argv and returns a scripted result WITHOUT spawning ssh.
type Runner interface {
	// Run executes program with args, blocking until it exits or ctx is
	// cancelled (Ctrl-C / SSH session end coordination). It returns the
	// command's error (nil on clean exit; *exec.ExitError on non-zero exit).
	Run(ctx context.Context, program string, args []string) error
}

// ExecRunner is the production Runner: os/exec with inherited stdio.
//
// Inheriting os.Stdin/os.Stdout/os.Stderr DIRECTLY (not through pipes) hands
// the child ssh the process's real terminal file descriptors. ssh then detects
// a tty on its own stdin and requests a remote PTY itself — exactly what the
// Wish server-side Bubble Tea TUI needs — with no extra pty dependency.
type ExecRunner struct{}

// Run resolves program on PATH and runs it interactively. ctx cancellation
// (Ctrl-C or the wrapper tearing down) kills the ssh process via
// exec.CommandContext, so no orphan ssh is left behind.
func (ExecRunner) Run(ctx context.Context, program string, args []string) error {
	path, err := exec.LookPath(program)
	if err != nil {
		return fmt.Errorf("client: %q not found on PATH: %w", program, err)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// On ctx cancel, exec.CommandContext sends Kill. ssh exiting restores the
	// terminal; we additionally reset on our side is unnecessary because we
	// never put the local terminal into raw mode (ssh owns the tty).
	return cmd.Run()
}
