package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
)

// ErrFFplayNotFound is returned by the ffplay launcher when the ffplay binary
// is absent. Like ErrMPVNotFound it is non-fatal: the wrapper degrades to the
// "play it yourself" guidance and keeps the SSH TUI running.
var ErrFFplayNotFound = errors.New("client: ffplay not found on PATH")

// ffplayArgs is the verified low-latency ffplay invocation. ffplay has NO
// control socket, so a "retarget" is a process respawn (see ffplayPlayer):
// these flags minimise the join latency of the fresh process against the
// continuous server-side MP3 fan-out (self-synchronising frames).
//
//	ffplay -hide_banner -nodisp -fflags nobuffer -flags low_delay \
//	       -probesize 32 -analyzeduration 0 <streamURL>
//
// The stream URL is appended by ffplayProcess.start; this slice is the exact,
// asserted argv prefix (order-significant).
var ffplayArgs = []string{
	"-hide_banner",
	"-nodisp",
	"-fflags", "nobuffer",
	"-flags", "low_delay",
	"-probesize", "32",
	"-analyzeduration", "0",
}

// ffplayProc is a single running ffplay child (or a test substitute). Stop
// must kill AND reap the process (no zombie) and be safe to call repeatedly.
type ffplayProc interface {
	// Stop terminates ffplay and waits for it (reap; no zombie/leak).
	Stop() error
}

// ffplayLauncher resolves and spawns ffplay on a stream URL. Injected so tests
// never spawn a real ffplay or hit the network: the production impl shells out
// via os/exec with stdout/stderr discarded and the process bound to ctx; tests
// inject a fake recorder.
type ffplayLauncher interface {
	// Available reports whether ffplay can be launched (on PATH).
	Available() bool
	// Launch starts ffplay on streamURL. ctx bounds the process lifetime so
	// wrapper shutdown (ctx cancel) kills the child.
	Launch(ctx context.Context, streamURL string) (ffplayProc, error)
}

// realFFplayLauncher launches an actual local ffplay. ffplay ships with
// ffmpeg, which is PRESENT in this environment (mpv is not); this is the
// fallback local-audio engine the wrapper auto-selects when mpv is absent.
type realFFplayLauncher struct{}

func (realFFplayLauncher) Available() bool {
	_, err := exec.LookPath("ffplay")
	return err == nil
}

func (realFFplayLauncher) Launch(ctx context.Context, streamURL string) (ffplayProc, error) {
	path, err := exec.LookPath("ffplay")
	if err != nil {
		return nil, ErrFFplayNotFound
	}
	// exec.CommandContext ties the child to ctx: wrapper shutdown kills it.
	args := append(append([]string(nil), ffplayArgs...), streamURL)
	cmd := exec.CommandContext(ctx, path, args...)
	// Bound stdout/stderr so a chatty ffplay can never block on a full pipe
	// (we have no reader); discard is sufficient — diagnostics come from the
	// TUI, not the local player.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("client: start ffplay: %w", err)
	}
	return &realFFplayProc{cmd: cmd}, nil
}

type realFFplayProc struct {
	cmd  *exec.Cmd
	once sync.Once
}

// Stop kills ffplay and reaps it (Wait) so no zombie/FD is leaked. Idempotent
// via sync.Once; safe even if the process already exited (Kill/Wait errors are
// the benign "already finished" kind and intentionally ignored).
func (p *realFFplayProc) Stop() error {
	p.once.Do(func() {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
	})
	return nil
}

// ffplayPlayer satisfies the audioClient interface (Retarget/Close) used by
// client.go, mirroring LocalPlayer's contract but for the socket-less ffplay
// engine.
//
// Retarget semantics — respawn, because ffplay has NO control socket:
//   - unchanged URL  -> no-op (no respawn): the mount URL is per-ROOM and
//     stable for the room's life (server-side mpv handles track changes within
//     one continuous stream), so a steady stream legitimately needs ffplay to
//     keep playing the SAME URL untouched.
//   - new/first URL  -> kill+reap any running ffplay, then spawn a fresh one
//     on the new URL with the low-latency flags. This only happens on a ROOM
//     switch (mountpoll only emits on (re)appear/change), so respawn cost is
//     paid rarely, not per track.
//
// Lifecycle/leak-freedom: at most one child is alive at a time (each respawn
// stops the previous proc first); Close kills+reaps and is idempotent; the
// child is also bound to the launch ctx so wrapper/ctx teardown kills it even
// without an explicit Close. No goroutines are spawned (stdout/stderr go to
// io.Discard, so there is nothing to pump), so there is no goroutine to leak.
type ffplayPlayer struct {
	ctx      context.Context
	launcher ffplayLauncher

	mu      sync.Mutex
	proc    ffplayProc
	lastURL string
	started bool
	closed  bool
}

// newFFplayPlayer builds an ffplay-backed audioClient. ctx bounds every child
// ffplay (wrapper shutdown kills them). It does NOT spawn anything until the
// first Retarget (the mount poller drives the first/each URL), mirroring how
// LocalPlayer waits for the poller to supply the room mount.
func newFFplayPlayer(ctx context.Context, l ffplayLauncher) (*ffplayPlayer, error) {
	if !l.Available() {
		return nil, ErrFFplayNotFound
	}
	return &ffplayPlayer{ctx: ctx, launcher: l}, nil
}

// Retarget points local audio at streamURL. A no-op when streamURL equals the
// current target (defence in depth — the poller already dedupes — and the
// expected steady state since the mount URL is per-room stable). On a new (or
// first) URL it kills+reaps any running ffplay and spawns a fresh one. ctx
// bounds this call's spawn; the child itself is bound to the player's launch
// ctx so it outlives this call and is killed on wrapper teardown.
func (p *ffplayPlayer) Retarget(ctx context.Context, streamURL string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("client: ffplay player closed")
	}
	if p.started && streamURL == p.lastURL {
		return nil // unchanged room mount: leave the running ffplay alone.
	}
	// New/first URL: tear down any running child before spawning the next so
	// at most one ffplay is ever alive (no overlap, no leak).
	if p.proc != nil {
		_ = p.proc.Stop()
		p.proc = nil
	}
	// Honour an already-cancelled call/launch ctx without spawning.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	proc, err := p.launcher.Launch(p.ctx, streamURL)
	if err != nil {
		return fmt.Errorf("client: spawn ffplay: %w", err)
	}
	p.proc = proc
	p.lastURL = streamURL
	p.started = true
	return nil
}

// Close kills+reaps any running ffplay. Idempotent and leak-free; a subsequent
// Retarget errors (does not panic or spawn).
func (p *ffplayPlayer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	if p.proc != nil {
		err := p.proc.Stop()
		p.proc = nil
		return err
	}
	return nil
}

// Compile-time assertions that the real impls satisfy the seams.
var (
	_ audioClient    = (*ffplayPlayer)(nil)
	_ ffplayLauncher = realFFplayLauncher{}
	_ ffplayProc     = (*realFFplayProc)(nil)
)
