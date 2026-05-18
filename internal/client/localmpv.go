package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/mpvipc"
)

// ErrMPVNotFound is returned by the launcher when the mpv binary is absent.
// The wrapper degrades gracefully on this: it prints actionable guidance and
// keeps the SSH TUI running WITHOUT local audio (never panics/hangs/fatals).
var ErrMPVNotFound = errors.New("client: mpv not found on PATH")

// MPVProcess is a running local mpv (or a test substitute). Stop must reap the
// process and is safe to call once.
type MPVProcess interface {
	// IPCSocket is the unix socket path mpv's JSON IPC listens on.
	IPCSocket() string
	// Stop terminates mpv and releases its resources.
	Stop() error
}

// MPVLauncher starts a local mpv configured for listener-side playback of an
// HTTP MP3 stream. Injected so the driver is testable without a real mpv: the
// production impl runs `mpv --idle ... --input-ipc-server=<sock>`; tests inject
// a substitute that stands up the in-test fake-mpv socket server.
type MPVLauncher interface {
	// Available reports whether mpv can be launched (on PATH).
	Available() bool
	// Launch starts mpv listening on an IPC socket under runtimeDir and
	// returns a handle. ctx bounds the process lifetime.
	Launch(ctx context.Context, runtimeDir string) (MPVProcess, error)
}

// realMPVLauncher launches an actual local mpv. mpv is ABSENT in this dev
// environment; this path is exercised end-to-end only where mpv is installed.
// Its absence is handled gracefully (Available()==false -> the wrapper skips
// local audio and says so).
type realMPVLauncher struct{}

func (realMPVLauncher) Available() bool {
	_, err := exec.LookPath("mpv")
	return err == nil
}

func (realMPVLauncher) Launch(ctx context.Context, runtimeDir string) (MPVProcess, error) {
	path, err := exec.LookPath("mpv")
	if err != nil {
		return nil, ErrMPVNotFound
	}
	// Short socket name: unix sun_path is ~104 bytes.
	sock := filepath.Join(runtimeDir, "mpv-"+strconv.Itoa(os.Getpid())+".sock")
	cmd := exec.CommandContext(ctx, path,
		"--idle=yes",
		"--no-video",
		"--no-terminal",
		"--input-ipc-server="+sock,
		// Bound inter-listener skew (~1-2s) per the Phase-1 plan.
		"--cache=yes",
		"--cache-secs=2",
	)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("client: start mpv: %w", err)
	}
	return &realMPVProcess{cmd: cmd, sock: sock}, nil
}

type realMPVProcess struct {
	cmd  *exec.Cmd
	sock string
	once sync.Once
}

func (p *realMPVProcess) IPCSocket() string { return p.sock }

func (p *realMPVProcess) Stop() error {
	p.once.Do(func() {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
		_ = os.Remove(p.sock)
	})
	return nil
}

// mpvConn is the narrow slice of *mpvipc.Client the driver needs. An interface
// so the driver's own tests can substitute a recorder; the real mpvipc client
// is independently covered against an in-test fake mpv server, and the driver
// is ALSO covered against that same fake-mpv-socket pattern end-to-end.
type mpvConn interface {
	LoadFile(ctx context.Context, url, mode string) error
	Close() error
}

var _ mpvConn = (*mpvipc.Client)(nil)

// dialMPV connects to a local mpv IPC socket, retrying briefly because mpv
// creates the socket asynchronously after process start. ctx bounds the wait.
func dialMPV(ctx context.Context, sock string) (*mpvipc.Client, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		c, err := mpvipc.Dial(ctx, sock)
		if err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("client: dial mpv socket %s: %w", sock, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// LocalPlayer owns a local mpv and retargets it to a stream URL on demand. It
// is the consumer of the mount poller: Retarget is called with each new mount
// URL (first appearance or room/track repoint) and issues mpv `loadfile <url>
// replace` so playback follows the room.
//
// Lifecycle: NewLocalPlayer launches mpv + dials IPC; Close stops mpv, closes
// the IPC client and removes the socket — leak-free and idempotent. When mpv
// is absent NewLocalPlayer returns ErrMPVNotFound and the caller skips local
// audio entirely (the SSH TUI still runs).
type LocalPlayer struct {
	proc MPVProcess
	conn mpvConn

	mu       sync.Mutex
	lastURL  string
	closed   bool
	closeErr error
}

// dialFunc lets tests substitute the IPC dial (e.g. wrap a net.Conn from the
// in-test fake mpv server) without a real socket race. nil -> real dial.
type localPlayerOpts struct {
	dial func(ctx context.Context, sock string) (mpvConn, error)
}

// LocalPlayerOption configures NewLocalPlayer (test seam).
type LocalPlayerOption func(*localPlayerOpts)

// withDialer overrides how the IPC client is obtained (tests only).
func withDialer(d func(ctx context.Context, sock string) (mpvConn, error)) LocalPlayerOption {
	return func(o *localPlayerOpts) { o.dial = d }
}

// NewLocalPlayer launches mpv via l under runtimeDir and connects its IPC. It
// returns ErrMPVNotFound (no panic) when mpv is unavailable so the caller can
// degrade gracefully.
func NewLocalPlayer(ctx context.Context, l MPVLauncher, runtimeDir string, opts ...LocalPlayerOption) (*LocalPlayer, error) {
	if !l.Available() {
		return nil, ErrMPVNotFound
	}
	var o localPlayerOpts
	for _, fn := range opts {
		fn(&o)
	}
	proc, err := l.Launch(ctx, runtimeDir)
	if err != nil {
		return nil, err
	}
	dial := o.dial
	if dial == nil {
		dial = func(ctx context.Context, sock string) (mpvConn, error) {
			return dialMPV(ctx, sock)
		}
	}
	conn, err := dial(ctx, proc.IPCSocket())
	if err != nil {
		_ = proc.Stop()
		return nil, err
	}
	return &LocalPlayer{proc: proc, conn: conn}, nil
}

// Retarget points local mpv at streamURL via `loadfile <url> replace` (the
// listener-side equivalent of the room repoint). A no-op if streamURL equals
// the last target (the poller already dedupes, this is defence in depth) or
// the player is closed. ctx bounds the IPC round-trip.
func (p *LocalPlayer) Retarget(ctx context.Context, streamURL string) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("client: local player closed")
	}
	if streamURL == p.lastURL {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if err := p.conn.LoadFile(ctx, streamURL, "replace"); err != nil {
		return fmt.Errorf("client: mpv loadfile: %w", err)
	}
	p.mu.Lock()
	p.lastURL = streamURL
	p.mu.Unlock()
	return nil
}

// Close stops mpv, closes the IPC client and removes the socket. Idempotent
// and leak-free.
func (p *LocalPlayer) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return p.closeErr
	}
	p.closed = true
	p.mu.Unlock()

	var first error
	if p.conn != nil {
		if err := p.conn.Close(); err != nil {
			first = err
		}
	}
	if p.proc != nil {
		if err := p.proc.Stop(); err != nil && first == nil {
			first = err
		}
	}
	p.closeErr = first
	return first
}
