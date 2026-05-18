// Package broadcast is the HTTP fan-out broadcaster and stream handler.
//
// One pump goroutine reads from a single source io.Reader (the encoder's MP3
// stdout) and copies each chunk to every registered listener. Each listener
// has its own bounded buffered channel; if a listener's buffer is full the
// chunk is DROPPED for that listener only (drop-on-full). A slow, stuck or
// malicious listener therefore can never block the pump or any peer — MP3
// frames are self-synchronizing, so a listener that lost some bytes simply
// resyncs at the next frame header.
//
// The http.Handler streams audio/mpeg with no Content-Length and flushes
// after every write so listeners get a live stream. A listener is registered
// when its request starts and deregistered when its request context is done
// (client disconnect / server shutdown). An optional small ring of the most
// recent chunks is replayed to a new listener so a mid-stream join starts
// producing sound quickly without waiting for the next pumped chunk; the ring
// is intentionally tiny so inter-listener skew stays bounded.
package broadcast

import (
	"io"
	"net/http"
	"sync"
)

// listener is one fan-out sink. ch is buffered; drop-on-full guarantees the
// pump never blocks on it.
type listener struct {
	ch     chan []byte
	closed chan struct{} // closed by Broadcaster when the listener is removed
}

// Broadcaster fans one source byte stream out to many listeners.
type Broadcaster struct {
	// chunkBuf is the per-listener channel capacity (number of chunks that
	// may queue before drop-on-full kicks in).
	chunkBuf int
	// prebuffer is how many recent chunks to replay to a new joiner (0 = off).
	prebuffer int

	mu        sync.Mutex
	listeners map[*listener]struct{}
	recent    [][]byte // ring of the last `prebuffer` chunks
	closed    bool

	// metrics (atomic-free; guarded by mu where written from the pump).
	pumpedChunks uint64
	droppedTotal uint64

	done chan struct{} // closed when the pump exits
	once sync.Once
}

// Option configures a Broadcaster.
type Option func(*Broadcaster)

// WithChunkBuffer sets the per-listener channel capacity (default 64).
func WithChunkBuffer(n int) Option {
	return func(b *Broadcaster) {
		if n > 0 {
			b.chunkBuf = n
		}
	}
}

// WithPrebuffer sets how many recent chunks are replayed to a new listener so
// a mid-stream join produces audio quickly (default 0 = disabled). Keep small
// to bound inter-listener skew.
func WithPrebuffer(n int) Option {
	return func(b *Broadcaster) {
		if n >= 0 {
			b.prebuffer = n
		}
	}
}

// New returns a Broadcaster. Call Pump (typically in its own goroutine) to
// start copying from the source.
func New(opts ...Option) *Broadcaster {
	b := &Broadcaster{
		chunkBuf:  64,
		listeners: make(map[*listener]struct{}),
		done:      make(chan struct{}),
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Pump reads src until EOF/error and fans every chunk out to listeners. It
// returns the read error (nil on clean EOF). On return the broadcaster is
// closed and all listeners are released. Run it once.
func (b *Broadcaster) Pump(src io.Reader) error {
	defer b.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			b.fanout(chunk)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// fanout delivers chunk to every listener (drop-on-full) and records it in the
// prebuffer ring.
func (b *Broadcaster) fanout(chunk []byte) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.pumpedChunks++
	if b.prebuffer > 0 {
		b.recent = append(b.recent, chunk)
		if len(b.recent) > b.prebuffer {
			b.recent = b.recent[len(b.recent)-b.prebuffer:]
		}
	}
	// Snapshot listeners so the actual sends happen without holding the lock.
	ls := make([]*listener, 0, len(b.listeners))
	for l := range b.listeners {
		ls = append(ls, l)
	}
	b.mu.Unlock()

	for _, l := range ls {
		select {
		case l.ch <- chunk:
		default:
			// Listener buffer full: drop this chunk for this listener only.
			b.mu.Lock()
			b.droppedTotal++
			b.mu.Unlock()
		}
	}
}

// add registers a new listener and returns it plus any prebuffered chunks to
// replay first. Returns nil if the broadcaster is already closed.
func (b *Broadcaster) add() (*listener, [][]byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil
	}
	l := &listener{
		ch:     make(chan []byte, b.chunkBuf),
		closed: make(chan struct{}),
	}
	b.listeners[l] = struct{}{}
	var pre [][]byte
	if len(b.recent) > 0 {
		pre = make([][]byte, len(b.recent))
		copy(pre, b.recent)
	}
	return l, pre
}

// remove deregisters a listener and signals its closed channel exactly once.
func (b *Broadcaster) remove(l *listener) {
	b.mu.Lock()
	if _, ok := b.listeners[l]; ok {
		delete(b.listeners, l)
		close(l.closed)
	}
	b.mu.Unlock()
}

// Close releases every listener and stops accepting new ones. Idempotent.
func (b *Broadcaster) Close() {
	b.once.Do(func() {
		b.mu.Lock()
		b.closed = true
		for l := range b.listeners {
			close(l.closed)
		}
		b.listeners = make(map[*listener]struct{})
		b.recent = nil
		b.mu.Unlock()
		close(b.done)
	})
}

// Done returns a channel closed when the pump has stopped / the broadcaster
// has been closed.
func (b *Broadcaster) Done() <-chan struct{} { return b.done }

// ListenerCount returns the number of currently-registered listeners.
func (b *Broadcaster) ListenerCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.listeners)
}

// Stats returns (chunks pumped, total per-listener drops). Test/diagnostic.
func (b *Broadcaster) Stats() (pumped, dropped uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pumpedChunks, b.droppedTotal
}

// ServeHTTP streams the broadcast to one HTTP listener as audio/mpeg. It
// registers on connect and deregisters when the request context is done
// (client disconnect / server shutdown) or the broadcaster closes.
func (b *Broadcaster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	l, pre := b.add()
	if l == nil {
		http.Error(w, "stream unavailable", http.StatusServiceUnavailable)
		return
	}
	defer b.remove(l)

	h := w.Header()
	h.Set("Content-Type", "audio/mpeg")
	h.Set("Cache-Control", "no-cache, no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Connection", "close")
	// Deliberately no Content-Length: this is an unbounded live stream.
	w.WriteHeader(http.StatusOK)

	// Replay the small prebuffer so audio starts promptly on a mid-join.
	for _, c := range pre {
		if _, err := w.Write(c); err != nil {
			return
		}
	}
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.closed:
			return
		case chunk := <-l.ch:
			if _, err := w.Write(chunk); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
