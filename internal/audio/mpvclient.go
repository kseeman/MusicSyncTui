package audio

import (
	"context"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/mpvipc"
)

// mpvClient is the controller's narrow view of an mpv IPC connection. It is an
// interface so the controller's tests can substitute a fake without a real
// mpv socket (the mpvipc package itself is independently tested against an
// in-test fake mpv server).
type mpvClient interface {
	LoadFile(ctx context.Context, url, mode string) error
	SetPause(ctx context.Context, paused bool) error
	SeekAbsolute(ctx context.Context, d time.Duration) error
	ObserveTimePos(ctx context.Context, fn func(time.Duration)) (uint64, error)
	Close() error
}

// dialMPV connects to an mpv IPC unix socket and returns the client. Used by
// StartRoom when the launched player exposes a socket.
func dialMPV(ctx context.Context, sock string) (mpvClient, error) {
	c, err := mpvipc.Dial(ctx, sock)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// dialMPVWithRetry repeatedly attempts dialMPV until it connects, the timeout
// elapses, or ctx is cancelled (room teardown). A freshly exec'd mpv does not
// create its --input-ipc-server socket instantly — ~150ms was observed in the
// bundled image — so a single immediate dial always loses that race and the
// room comes up with no control channel (ipc:false): no loadfile is ever
// issued and listeners hear only the silence-injector. Retrying with a short
// backoff is the intended behaviour. timeout <= 0 defaults to 5s.
func dialMPVWithRetry(ctx context.Context, sock string, timeout time.Duration) (mpvClient, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	const backoff = 75 * time.Millisecond
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		// Bound a single connect attempt so a pathological hang cannot
		// overrun the overall budget; ENOENT (socket not yet created)
		// returns immediately, so this normally just spins the backoff.
		attemptCtx, cancel := context.WithTimeout(ctx, time.Second)
		c, err := dialMPV(attemptCtx, sock)
		cancel()
		if err == nil {
			return c, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !time.Now().Add(backoff).Before(deadline) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
}

// Compile-time check that the real mpvipc client satisfies the narrow view.
var _ mpvClient = (*mpvipc.Client)(nil)
