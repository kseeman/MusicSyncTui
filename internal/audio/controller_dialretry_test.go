package audio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// Regression coverage for the IPC dial race: a freshly exec'd mpv creates its
// --input-ipc-server socket asynchronously (~150ms observed in the bundled
// image). The original controller dialed once, immediately, with no retry, so
// the dial always failed -> the room came up ipc:false -> Load never issued a
// loadfile -> listeners heard only the silence-injector. The existing test
// doubles all returned IPCSocketPath() == "" (the ipcProvider shortcut), so
// the real dial path was never exercised. These tests cover it without a real
// mpv by exposing a unix socket PATH that only starts listening after a delay.

// lateSocketHandle exposes a real IPC socket path; the socket starts listening
// only after a delay. It deliberately does NOT implement ipcProvider, forcing
// the controller down the real dialMPVWithRetry path.
type lateSocketHandle struct {
	sock string

	mu     sync.Mutex
	ln     net.Listener
	conns  []net.Conn
	closed bool
}

func (h *lateSocketHandle) IPCSocketPath() string { return h.sock }

func (h *lateSocketHandle) Stop() error {
	h.mu.Lock()
	h.closed = true
	ln, conns := h.ln, h.conns
	h.conns = nil
	h.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	return nil
}

// lateSocketLauncher simulates mpv: Launch returns immediately but the IPC
// socket only becomes connectable after delay. delay < 0 means "never".
type lateSocketLauncher struct {
	delay time.Duration
}

func (l *lateSocketLauncher) Available() bool { return true }

func (l *lateSocketLauncher) Launch(parent context.Context, _ string, ipcSocket, _ string) (MPVHandle, error) {
	h := &lateSocketHandle{sock: ipcSocket}
	if l.delay < 0 {
		return h, nil
	}
	go func() {
		select {
		case <-parent.Done():
			return
		case <-time.After(l.delay):
		}
		ln, err := net.Listen("unix", ipcSocket)
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = ln.Close()
			return
		}
		h.ln = ln
		h.mu.Unlock()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			h.mu.Lock()
			if h.closed {
				h.mu.Unlock()
				_ = c.Close()
				return
			}
			h.conns = append(h.conns, c)
			h.mu.Unlock()
		}
	}()
	return h, nil
}

func newDialTestController(t *testing.T, l MPVLauncher, dialTimeout time.Duration, logbuf *bytes.Buffer) *Controller {
	t.Helper()
	h := slog.NewJSONHandler(logbuf, &slog.HandlerOptions{Level: slog.LevelDebug})
	c, err := New(Config{
		Mux:            http.NewServeMux(),
		RuntimeDir:     t.TempDir(),
		PublicHostBase: "http://test.local:8000",
		Launcher:       l,
		MPVDialTimeout: dialTimeout,
		Logger:         slog.New(h),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// lastPipelineIPC returns whether a "room audio pipeline started" line was
// logged and the value of its ipc field — the operator-visible signal that
// was false (silent room) before the fix.
func lastPipelineIPC(t *testing.T, logbuf *bytes.Buffer) (found, ipc bool) {
	t.Helper()
	sc := bufio.NewScanner(bytes.NewReader(logbuf.Bytes()))
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if rec["msg"] == "room audio pipeline started" {
			found = true
			ipc, _ = rec["ipc"].(bool)
		}
	}
	return found, ipc
}

func TestStartRoomDialsLateAppearingMPVSocket(t *testing.T) {
	// Socket appears 250ms after launch — like a real mpv. Pre-fix this came
	// up ipc:false (silent); the dial must retry until the socket is up.
	var logbuf bytes.Buffer
	c := newDialTestController(t, &lateSocketLauncher{delay: 250 * time.Millisecond}, 5*time.Second, &logbuf)

	url, err := c.StartRoom("r1")
	if err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	if url == "" {
		t.Fatal("empty mount URL")
	}
	found, ipc := lastPipelineIPC(t, &logbuf)
	if !found {
		t.Fatal(`no "room audio pipeline started" log line`)
	}
	if !ipc {
		t.Fatal("room came up WITHOUT an IPC channel even though the socket appeared within the dial timeout — dial did not retry (the silent-playback regression)")
	}
	if err := c.StopRoom("r1"); err != nil {
		t.Fatalf("StopRoom: %v", err)
	}
}

func TestStartRoomDialGiveUpIsNonFatalAndBounded(t *testing.T) {
	// Socket never appears: StartRoom must still succeed (silence streams),
	// log ipc:false, return within ~the dial timeout, and Load must error
	// fast (no IPC) rather than hang.
	var logbuf bytes.Buffer
	c := newDialTestController(t, &lateSocketLauncher{delay: -1}, 300*time.Millisecond, &logbuf)

	start := time.Now()
	url, err := c.StartRoom("r2")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("StartRoom must be non-fatal when mpv IPC never connects: %v", err)
	}
	if url == "" {
		t.Fatal("empty mount URL")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("StartRoom hung %v; dial-retry budget not bounded by MPVDialTimeout", elapsed)
	}
	if found, ipc := lastPipelineIPC(t, &logbuf); !found || ipc {
		t.Fatalf("expected room up with ipc:false; found=%v ipc=%v", found, ipc)
	}
	if err := c.Load("r2", "stream://x"); err == nil {
		t.Fatal("Load should error when there is no IPC channel")
	}
	if err := c.StopRoom("r2"); err != nil {
		t.Fatalf("StopRoom: %v", err)
	}
}
