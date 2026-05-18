// Package mpvipc is a thin mpv JSON-IPC client, shared by the Phase-1 server
// (server-side per-room mpv) and the Phase-2 local client (the reused
// playback-control layer).
//
// # Protocol
//
// mpv exposes a line-delimited JSON protocol over a unix socket
// (--input-ipc-server). Each line is one JSON object terminated by '\n'.
//
// Requests sent by us look like:
//
//	{"command": ["loadfile", "<url>", "append-play"], "request_id": 42}
//
// mpv replies (eventually, possibly out of order) with:
//
//	{"error": "success", "data": <any>, "request_id": 42}
//
// mpv also emits unsolicited asynchronous events with no request_id:
//
//	{"event": "property-change", "id": 7, "name": "time-pos", "data": 12.3}
//	{"event": "end-file", "reason": "eof"}
//
// Correlation is by request_id (a monotonically increasing integer we assign).
// A single reader goroutine demultiplexes the socket: lines carrying a
// request_id are routed to the waiting caller's channel; lines carrying an
// "event" are routed to registered observers / the event handler.
//
// The client is safe for concurrent use: many goroutines may issue commands
// at once. It is robust to response timeouts, mid-request socket closure and
// context cancellation, and leaks no goroutines (the single reader exits when
// the socket closes or Close is called, and every pending request is failed).
package mpvipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed is returned by command methods once the client has been closed or
// the underlying socket has failed.
var ErrClosed = errors.New("mpvipc: client closed")

// ErrTimeout is returned when mpv does not answer a command within the
// configured timeout (or the caller's context deadline, whichever is first).
var ErrTimeout = errors.New("mpvipc: response timeout")

// mpvError wraps a non-"success" error string reported by mpv for a command.
type mpvError struct{ Status string }

func (e *mpvError) Error() string { return "mpvipc: mpv error: " + e.Status }

// request is an outbound command serialized to the socket.
type request struct {
	Command   []any  `json:"command"`
	RequestID uint64 `json:"request_id"`
	Async     bool   `json:"async,omitempty"`
}

// response models any line mpv sends back. A line is a command reply if
// RequestID != 0 (we never use request_id 0); otherwise, if Event != "", it
// is an asynchronous event.
type response struct {
	Error     string          `json:"error"`
	Data      json.RawMessage `json:"data"`
	RequestID uint64          `json:"request_id"`
	Event     string          `json:"event"`
	ID        uint64          `json:"id"`   // observe_property registration id
	Name      string          `json:"name"` // property name for property-change
	Reason    string          `json:"reason"`
}

// pending is a caller waiting for the reply to one request.
type pending struct {
	ch chan response
}

// Client is an mpv JSON-IPC client over a unix socket connection.
type Client struct {
	conn net.Conn
	w    *bufio.Writer

	writeMu sync.Mutex // serializes socket writes (one line at a time)

	nextID atomic.Uint64

	mu      sync.Mutex // guards pending, observers, closed
	pending map[uint64]*pending
	// observers maps an observe_property registration id to its handler.
	observers map[uint64]func(json.RawMessage)
	closeErr  error // non-nil once closed; returned by subsequent calls
	closed    chan struct{}
	closeOnce sync.Once

	// eventFn, if set, receives every non-property-change async event
	// (e.g. end-file). It runs on the reader goroutine and must not block.
	eventFn func(Event)

	// timeout bounds how long a command waits for its reply.
	timeout time.Duration

	wg sync.WaitGroup // tracks the reader goroutine
}

// Event is a decoded asynchronous mpv event other than property-change.
type Event struct {
	Name   string // e.g. "end-file", "start-file", "idle"
	Reason string // e.g. "eof", "stop", "error" (end-file)
}

// Option configures a Client.
type Option func(*Client)

// WithTimeout sets the per-command response timeout (default 5s).
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithEventHandler registers a handler for asynchronous events that are not
// property changes (notably end-file). It is invoked from the reader
// goroutine and must return promptly (hand off to a channel if it may block).
func WithEventHandler(fn func(Event)) Option {
	return func(c *Client) { c.eventFn = fn }
}

// Dial connects to an mpv IPC unix socket at path and starts the reader.
// The provided context bounds only the dial; the returned Client lives until
// Close or socket failure.
func Dial(ctx context.Context, path string, opts ...Option) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("mpvipc: dial %s: %w", path, err)
	}
	return newClient(conn, opts...), nil
}

// NewClientConn wraps an already-connected net.Conn (used by tests with a
// fake server, and by any caller that established the socket itself).
func NewClientConn(conn net.Conn, opts ...Option) *Client {
	return newClient(conn, opts...)
}

func newClient(conn net.Conn, opts ...Option) *Client {
	c := &Client{
		conn:      conn,
		w:         bufio.NewWriter(conn),
		pending:   make(map[uint64]*pending),
		observers: make(map[uint64]func(json.RawMessage)),
		closed:    make(chan struct{}),
		timeout:   5 * time.Second,
	}
	for _, o := range opts {
		o(c)
	}
	c.wg.Add(1)
	go c.readLoop()
	return c
}

// readLoop is the single demultiplexer goroutine. It exits when the socket
// returns an error (EOF / closed) or Close is called, after failing every
// pending request so no caller blocks forever.
func (c *Client) readLoop() {
	defer c.wg.Done()
	sc := bufio.NewScanner(c.conn)
	// mpv property data can be large-ish (playlists); allow up to 1 MiB lines.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var r response
		if err := json.Unmarshal(line, &r); err != nil {
			// Malformed line: ignore it (mpv occasionally emits noise; a bad
			// line must never kill the client or wedge a caller).
			continue
		}
		switch {
		case r.RequestID != 0:
			c.deliverReply(r)
		case r.Event == "property-change":
			c.deliverPropertyChange(r)
		case r.Event != "":
			if c.eventFn != nil {
				c.eventFn(Event{Name: r.Event, Reason: r.Reason})
			}
		}
	}
	// Socket closed or scan error. Fail everything.
	c.shutdown(ErrClosed)
}

func (c *Client) deliverReply(r response) {
	c.mu.Lock()
	p := c.pending[r.RequestID]
	delete(c.pending, r.RequestID)
	c.mu.Unlock()
	if p != nil {
		// p.ch is buffered (cap 1) and read at most once; never blocks.
		p.ch <- r
	}
}

func (c *Client) deliverPropertyChange(r response) {
	c.mu.Lock()
	fn := c.observers[r.ID]
	c.mu.Unlock()
	if fn != nil {
		fn(r.Data)
	}
}

// shutdown fails all pending requests with cause and marks the client closed.
// Idempotent and safe from any goroutine.
func (c *Client) shutdown(cause error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		if c.closeErr == nil {
			c.closeErr = cause
		}
		pend := c.pending
		c.pending = make(map[uint64]*pending)
		c.mu.Unlock()
		close(c.closed)
		for _, p := range pend {
			// Non-blocking: each pending channel is buffered cap 1 and only
			// the matching reply (which will never arrive now) would fill it.
			select {
			case p.ch <- response{Error: cause.Error()}:
			default:
			}
		}
		_ = c.conn.Close()
	})
}

// Close shuts the client down: closes the socket, fails pending requests and
// waits for the reader goroutine to exit. Safe to call multiple times.
func (c *Client) Close() error {
	c.shutdown(ErrClosed)
	c.wg.Wait()
	return nil
}

// send marshals and writes one request line, then waits for the correlated
// reply (or ctx / timeout). It registers the pending entry BEFORE writing so a
// reply that races the write is never missed.
func (c *Client) send(ctx context.Context, args ...any) (json.RawMessage, error) {
	select {
	case <-c.closed:
		return nil, c.closeError()
	default:
	}

	id := c.nextID.Add(1)
	p := &pending{ch: make(chan response, 1)}

	c.mu.Lock()
	if c.closeErr != nil {
		c.mu.Unlock()
		return nil, c.closeErr
	}
	c.pending[id] = p
	c.mu.Unlock()

	// Ensure the pending entry is reclaimed on every exit path.
	cleanup := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	buf, err := json.Marshal(request{Command: args, RequestID: id})
	if err != nil {
		cleanup()
		return nil, err
	}
	buf = append(buf, '\n')

	c.writeMu.Lock()
	_, werr := c.w.Write(buf)
	if werr == nil {
		werr = c.w.Flush()
	}
	c.writeMu.Unlock()
	if werr != nil {
		cleanup()
		c.shutdown(ErrClosed)
		return nil, fmt.Errorf("mpvipc: write: %w", werr)
	}

	timer := time.NewTimer(c.timeout)
	defer timer.Stop()

	select {
	case r := <-p.ch:
		if r.Error != "" && r.Error != "success" {
			return nil, &mpvError{Status: r.Error}
		}
		return r.Data, nil
	case <-timer.C:
		cleanup()
		return nil, ErrTimeout
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-c.closed:
		cleanup()
		return nil, c.closeError()
	}
}

func (c *Client) closeError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr != nil {
		return c.closeErr
	}
	return ErrClosed
}

// Command issues an arbitrary mpv command (the JSON command array) and returns
// the raw data payload of the reply.
func (c *Client) Command(ctx context.Context, args ...any) (json.RawMessage, error) {
	return c.send(ctx, args...)
}

// LoadFile issues `loadfile <url> <mode>`. Use mode "append-play" for the
// gapless internal-playlist behaviour required by the audio pipeline.
func (c *Client) LoadFile(ctx context.Context, url, mode string) error {
	_, err := c.send(ctx, "loadfile", url, mode)
	return err
}

// SetProperty issues `set_property <name> <value>`.
func (c *Client) SetProperty(ctx context.Context, name string, value any) error {
	_, err := c.send(ctx, "set_property", name, value)
	return err
}

// GetProperty issues `get_property <name>` and unmarshals the result into out.
func (c *Client) GetProperty(ctx context.Context, name string, out any) error {
	data, err := c.send(ctx, "get_property", name)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// SetPause is a convenience for set_property pause <bool>.
func (c *Client) SetPause(ctx context.Context, paused bool) error {
	return c.SetProperty(ctx, "pause", paused)
}

// SeekAbsolute issues an absolute seek to d (`seek <secs> absolute`).
func (c *Client) SeekAbsolute(ctx context.Context, d time.Duration) error {
	_, err := c.send(ctx, "seek", d.Seconds(), "absolute")
	return err
}

// ObserveProperty registers an observe_property for name. handler is invoked
// (from the reader goroutine) on every change with the raw JSON data; it must
// not block. The returned id can be passed to UnobserveProperty. The handler
// is stored before the command is sent so an immediate change is never lost.
func (c *Client) ObserveProperty(ctx context.Context, name string, handler func(json.RawMessage)) (uint64, error) {
	id := c.nextID.Add(1)
	c.mu.Lock()
	if c.closeErr != nil {
		c.mu.Unlock()
		return 0, c.closeErr
	}
	c.observers[id] = handler
	c.mu.Unlock()

	if _, err := c.send(ctx, "observe_property", id, name); err != nil {
		c.mu.Lock()
		delete(c.observers, id)
		c.mu.Unlock()
		return 0, err
	}
	return id, nil
}

// ObserveTimePos is a typed convenience over ObserveProperty for "time-pos":
// fn receives the decoded position. mpv reports null when no file is loaded;
// those updates are skipped.
func (c *Client) ObserveTimePos(ctx context.Context, fn func(time.Duration)) (uint64, error) {
	return c.ObserveProperty(ctx, "time-pos", func(raw json.RawMessage) {
		if len(raw) == 0 || string(raw) == "null" {
			return
		}
		var secs float64
		if err := json.Unmarshal(raw, &secs); err != nil {
			return
		}
		fn(time.Duration(secs * float64(time.Second)))
	})
}

// UnobserveProperty removes the observer registered under id and tells mpv to
// stop sending it (unobserve_property <id>).
func (c *Client) UnobserveProperty(ctx context.Context, id uint64) error {
	c.mu.Lock()
	delete(c.observers, id)
	c.mu.Unlock()
	_, err := c.send(ctx, "unobserve_property", id)
	return err
}
