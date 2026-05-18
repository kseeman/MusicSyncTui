package audio

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/encoder"
	"github.com/kseeman/MusicSyncTui/internal/logging"
)

// dialFailHandle exposes a bogus IPC socket path and does NOT implement
// ipcProvider, so StartRoom takes the real dialMPV path, which fails (no mpv
// listening on the socket). It still feeds the FIFO a tone so the encoder /
// broadcaster path is real.
type dialFailHandle struct {
	cancel context.CancelFunc
	wg     *sync.WaitGroup
}

func (h *dialFailHandle) IPCSocketPath() string { return "/nonexistent/musicsync-no-such.sock" }
func (h *dialFailHandle) Stop() error {
	h.cancel()
	h.wg.Wait()
	return nil
}

type dialFailLauncher struct{ inner *toneLauncher }

func (l *dialFailLauncher) Available() bool { return true }
func (l *dialFailLauncher) Launch(parent context.Context, roomID, ipc, fifoPath string) (MPVHandle, error) {
	// Reuse the tone feeder for a real PCM source, but return a handle that
	// only exposes a (dead) socket path so the controller must dial+fail.
	inner := &toneLauncher{available: true}
	if _, err := inner.Launch(parent, roomID, ipc, fifoPath); err != nil {
		return nil, err
	}
	inner.mu.Lock()
	fake := inner.handles[0]
	inner.mu.Unlock()
	return &dialFailHandle{cancel: fake.cancel, wg: fake.wg}, nil
}

// TestDialMPVFailureLogsWarn proves the previously-silent swallowed IPC dial
// failure (the TODO(M6) site) now emits a WARN carrying the room id, the
// socket path and the dial error.
func TestDialMPVFailureLogsWarn(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required")
	}
	var logBuf bytes.Buffer
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:              mux,
		RuntimeDir:       t.TempDir(),
		PublicHostBase:   "http://music.test:8000",
		Launcher:         &dialFailLauncher{},
		SilenceThreshold: 150 * time.Millisecond,
		Logger:           logging.New(&logBuf, logging.Options{Level: "warn"}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.StartRoom("dialfail"); err != nil {
		t.Fatalf("StartRoom should still succeed (silence streams) even with a failed IPC dial: %v", err)
	}
	defer c.StopRoom("dialfail")

	logged := logBuf.String()
	if !strings.Contains(logged, "mpv IPC dial failed") {
		t.Fatalf("expected a WARN about the failed IPC dial, got:\n%s", logged)
	}
	if !strings.Contains(logged, "room=dialfail") {
		t.Fatalf("WARN must carry the room id, got:\n%s", logged)
	}
	if !strings.Contains(logged, "musicsync-no-such.sock") {
		t.Fatalf("WARN must carry the socket path, got:\n%s", logged)
	}
	if !strings.Contains(logged, "level=WARN") {
		t.Fatalf("the dial-failure diagnostic must be at WARN level, got:\n%s", logged)
	}

	// Load must error cleanly (no IPC channel) — never panic.
	if err := c.Load("dialfail", "x"); err == nil {
		t.Fatal("Load must error when the room has no IPC channel")
	}
}

// TestMPVAbsentLogsWarn: StartRoom with an unavailable launcher logs a WARN
// (mpv-absent is the dev/CI reality; an operator outside the bundled image
// must see exactly why audio never starts).
func TestMPVAbsentLogsWarn(t *testing.T) {
	var logBuf bytes.Buffer
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:            mux,
		RuntimeDir:     t.TempDir(),
		PublicHostBase: "http://music.test:8000",
		Launcher:       &toneLauncher{available: false},
		Logger:         logging.New(&logBuf, logging.Options{Level: "info"}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.StartRoom("noaudio"); err == nil {
		t.Fatal("StartRoom must fail when mpv is unavailable")
	}
	out := logBuf.String()
	if !strings.Contains(out, "mpv unavailable") || !strings.Contains(out, "level=WARN") {
		t.Fatalf("mpv-absent must log a WARN, got:\n%s", out)
	}
	if !strings.Contains(out, "room=noaudio") {
		t.Fatalf("mpv-absent WARN must carry the room id, got:\n%s", out)
	}
}

// TestListenerCapRejectsWithUnder503AndFreesOnDisconnect proves the audio
// fan-out per-room cap: under-cap listeners get 200, the at-cap listener gets
// 503 + a WARN, and an existing listener disconnecting frees a slot so a new
// listener is admitted.
func TestListenerCapRejectsWithUnder503AndFreesOnDisconnect(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required for the broadcaster path")
	}
	var logBuf bytes.Buffer
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:                 mux,
		RuntimeDir:          t.TempDir(),
		PublicHostBase:      "http://music.test:8000",
		Launcher:            &toneLauncher{available: true},
		SilenceThreshold:    150 * time.Millisecond,
		MaxListenersPerRoom: 1,
		Logger:              logging.New(&logBuf, logging.Options{Level: "warn"}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.StartRoom("capped"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	defer c.StopRoom("capped")

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Listener 1 holds the only slot: open with a cancelable context and read
	// a byte so the handler is actively registered (slot held).
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL+"/room/capped.mp3", nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("listener 1: %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("listener 1 status = %d, want 200", resp1.StatusCode)
	}
	one := make([]byte, 1)
	_, _ = resp1.Body.Read(one) // ensure the handler is past add() (slot held)

	// Listener 2: cap is 1 -> must be 503 with a clear message.
	resp2, err := http.Get(srv.URL + "/room/capped.mp3")
	if err != nil {
		t.Fatalf("listener 2: %v", err)
	}
	body2 := make([]byte, 256)
	n, _ := resp2.Body.Read(body2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over-cap listener status = %d, want 503", resp2.StatusCode)
	}
	if !strings.Contains(string(body2[:n]), "listener capacity") {
		t.Fatalf("over-cap body = %q, want a clear capacity message", string(body2[:n]))
	}
	if !strings.Contains(logBuf.String(), "room at listener cap") {
		t.Fatalf("expected a WARN for the listener-cap rejection, got:\n%s", logBuf.String())
	}

	// Listener 1 disconnects -> its deferred Release frees the slot.
	cancel1()
	resp1.Body.Close()

	// Poll (no sleep-as-sync) until a new listener is admitted (200).
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp3, err := http.Get(srv.URL + "/room/capped.mp3")
		if err == nil {
			sc := resp3.StatusCode
			resp3.Body.Close()
			if sc == http.StatusOK {
				break // freed slot admitted a new listener
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("a freed listener slot was never re-admitted after disconnect")
		}
	}
}
