package audio

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/encoder"
	"github.com/kseeman/MusicSyncTui/internal/core"
)

// ---------------------------------------------------------------------------
// Test doubles: a substitute mpv launcher that, instead of a real mpv process,
// (a) feeds the room FIFO a generated PCM tone (so the real encoder+broadcaster
// produce a live MP3 stream) and (b) supplies a fake mpvClient so the
// controller's IPC paths are exercised without a real mpv socket. The mpvipc
// wire protocol is independently covered by its own fake-mpv-server tests.
// ---------------------------------------------------------------------------

type fakeIPC struct {
	mu      sync.Mutex
	loads   []string
	pauses  []bool
	seeks   []time.Duration
	timePos func(time.Duration)
	closed  bool
}

func (f *fakeIPC) LoadFile(_ context.Context, url, mode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, url+"|"+mode)
	return nil
}
func (f *fakeIPC) SetPause(_ context.Context, p bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses = append(f.pauses, p)
	return nil
}
func (f *fakeIPC) SeekAbsolute(_ context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seeks = append(f.seeks, d)
	return nil
}
func (f *fakeIPC) ObserveTimePos(_ context.Context, fn func(time.Duration)) (uint64, error) {
	f.mu.Lock()
	f.timePos = fn
	f.mu.Unlock()
	return 1, nil
}
func (f *fakeIPC) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}
func (f *fakeIPC) emit(d time.Duration) {
	f.mu.Lock()
	fn := f.timePos
	f.mu.Unlock()
	if fn != nil {
		fn(d)
	}
}
func (f *fakeIPC) snapshot() (loads []string, pauses []bool, seeks []time.Duration, closed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.loads...), append([]bool(nil), f.pauses...),
		append([]time.Duration(nil), f.seeks...), f.closed
}

type fakeHandle struct {
	ipc     *fakeIPC
	cancel  context.CancelFunc
	stopped atomic.Bool
	wg      *sync.WaitGroup
}

func (h *fakeHandle) IPCSocketPath() string { return "" }
func (h *fakeHandle) IPCClient() mpvClient  { return h.ipc }
func (h *fakeHandle) Stop() error {
	h.stopped.Store(true)
	h.cancel() // stops the tone feeder
	h.wg.Wait()
	return nil
}

// toneLauncher substitutes mpv: on Launch it spawns a goroutine that writes a
// continuous s16le tone into the room FIFO (the same FIFO ffmpeg reads), so
// the real encoder/broadcaster path produces a real MP3 stream over HTTP.
type toneLauncher struct {
	available bool
	handles   []*fakeHandle
	mu        sync.Mutex
}

func (l *toneLauncher) Available() bool { return l.available }

func (l *toneLauncher) Launch(parent context.Context, roomID, _ipc, fifoPath string) (MPVHandle, error) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	h := &fakeHandle{ipc: &fakeIPC{}, cancel: cancel, wg: &wg}

	wg.Add(1)
	go func() {
		defer wg.Done()
		// Open the FIFO O_RDWR so opening never blocks regardless of ffmpeg
		// timing (mirrors the encoder's own writer-open strategy).
		f, err := os.OpenFile(fifoPath, os.O_RDWR, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		phase := 0.0
		const chunk = 20 * time.Millisecond
		n := int(float64(encoder.SampleRate) * chunk.Seconds())
		buf := make([]byte, n*encoder.FrameBytes)
		t := time.NewTicker(chunk)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				for i := 0; i < n; i++ {
					v := int16(6000.0 * sinApprox(phase))
					phase += 2 * 3.14159265 * 440.0 / float64(encoder.SampleRate)
					o := i * encoder.FrameBytes
					buf[o], buf[o+1] = byte(v), byte(v>>8)
					buf[o+2], buf[o+3] = byte(v), byte(v>>8)
				}
				if _, err := f.Write(buf); err != nil {
					return
				}
			}
		}
	}()

	l.mu.Lock()
	l.handles = append(l.handles, h)
	l.mu.Unlock()
	return h, nil
}

func sinApprox(x float64) float64 {
	const twoPi = 6.283185307179586
	for x > 3.14159265 {
		x -= twoPi
	}
	x2 := x * x
	return x * (1 - x2/6 + x2*x2/120)
}

func newController(t *testing.T, l MPVLauncher) (*Controller, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:              mux,
		RuntimeDir:       t.TempDir(),
		PublicHostBase:   "http://music.test:8000",
		Launcher:         l,
		SilenceThreshold: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, mux
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestSatisfiesCoreInterface is the compile-time + runtime proof.
func TestSatisfiesCoreInterface(t *testing.T) {
	var _ core.AudioController = (*Controller)(nil)
	c, _ := newController(t, &toneLauncher{available: true})
	var ac core.AudioController = c
	_ = ac
}

// TestStartRoomMPVAbsentReturnsErrorNoPanic: with mpv absent the controller
// must return ErrMPVNotFound, not panic or hang. This is the real environment
// here (mpv is not installed); the default launcher's Available() is false.
func TestStartRoomMPVAbsentReturnsErrorNoPanic(t *testing.T) {
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:            mux,
		RuntimeDir:     t.TempDir(),
		PublicHostBase: "http://music.test:8000",
		// no Launcher -> realMPVLauncher -> mpv not on PATH here.
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan struct{})
	var url string
	var sErr error
	go func() {
		defer close(done)
		url, sErr = c.StartRoom("absent")
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("StartRoom hung when mpv is absent (must fail fast)")
	}
	if !errors.Is(sErr, ErrMPVNotFound) {
		t.Fatalf("StartRoom err = %v, want ErrMPVNotFound", sErr)
	}
	if url != "" {
		t.Fatalf("mount URL = %q, want empty on failure", url)
	}
	// A simulated launcher that is explicitly unavailable must behave the same.
	c2, _ := newController(t, &toneLauncher{available: false})
	if _, err := c2.StartRoom("x"); !errors.Is(err, ErrMPVNotFound) {
		t.Fatalf("unavailable launcher: err = %v, want ErrMPVNotFound", err)
	}
}

// TestStartRoomServesBroadcasterOverHTTP: with a substitute launcher feeding a
// real tone into the real encoder, StartRoom registers the mount and an HTTP
// client receives a live, non-empty MP3 stream; StopRoom then 404s the mount.
func TestStartRoomServesBroadcasterOverHTTP(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required for the end-to-end broadcaster test")
	}
	c, mux := newController(t, &toneLauncher{available: true})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mountURL, err := c.StartRoom("live")
	if err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	if mountURL != "http://music.test:8000/room/live.mp3" {
		t.Fatalf("mount URL = %q", mountURL)
	}

	// Fetch the stream from the httptest server (path component of the mount).
	resp, err := http.Get(srv.URL + "/room/live.mp3")
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("Content-Type = %q, want audio/mpeg", ct)
	}

	// Read a meaningful amount of MP3 within a deadline.
	got := make([]byte, 0, 8192)
	buf := make([]byte, 4096)
	// Bound the read with a watchdog so a stalled stream fails fast instead
	// of hanging the test.
	type readResult struct {
		n   int
		err error
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(got) < 4096 && time.Now().Before(deadline) {
		rc := make(chan readResult, 1)
		go func() {
			n, err := resp.Body.Read(buf)
			rc <- readResult{n, err}
		}()
		select {
		case rr := <-rc:
			got = append(got, buf[:rr.n]...)
			if rr.err != nil {
				deadline = time.Now() // break the loop
			}
		case <-time.After(3 * time.Second):
			deadline = time.Now()
		}
	}
	_ = resp.Body.Close()
	if len(got) < 1024 {
		t.Fatalf("received only %d bytes of MP3 over HTTP, want a continuous stream", len(got))
	}
	t.Logf("controller served %d bytes of live MP3 over HTTP (encoder+broadcaster real, mpv substituted)", len(got))

	// StopRoom then the mount must 404.
	if err := c.StopRoom("live"); err != nil {
		t.Fatalf("StopRoom: %v", err)
	}
	resp2, err := http.Get(srv.URL + "/room/live.mp3")
	if err != nil {
		t.Fatalf("GET after stop: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("after StopRoom status = %d, want 404", resp2.StatusCode)
	}
}

// TestIPCForwarding: Load/SetPaused/SeekTo reach the (fake) mpv IPC with the
// right arguments; Load uses append-play (gapless).
func TestIPCForwarding(t *testing.T) {
	l := &toneLauncher{available: true}
	c, _ := newController(t, l)
	if !encoder.FFmpegAvailable() {
		// Without ffmpeg the encoder can't start; skip (ffmpeg IS present here).
		t.Skip("ffmpeg required")
	}
	if _, err := c.StartRoom("r"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	defer c.StopRoom("r")

	if err := c.Load("r", "subsonic://stream/42"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := c.SetPaused("r", true); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if err := c.SeekTo("r", 73*time.Second); err != nil {
		t.Fatalf("SeekTo: %v", err)
	}

	l.mu.Lock()
	h := l.handles[0]
	l.mu.Unlock()
	loads, pauses, seeks, _ := h.ipc.snapshot()
	if len(loads) != 1 || loads[0] != "subsonic://stream/42|append-play" {
		t.Fatalf("loads = %v, want one append-play", loads)
	}
	if len(pauses) != 1 || pauses[0] != true {
		t.Fatalf("pauses = %v, want [true]", pauses)
	}
	if len(seeks) != 1 || seeks[0] != 73*time.Second {
		t.Fatalf("seeks = %v, want [73s]", seeks)
	}

	// Operations on an unknown room error rather than panic.
	if err := c.Load("nope", "x"); err == nil {
		t.Fatal("Load on unknown room should error")
	}
}

// TestStopRoomIdempotentAndLeakFree: StopRoom can be called repeatedly and
// leaves no goroutines/processes behind.
func TestStopRoomIdempotentAndLeakFree(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required")
	}
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 5; i++ {
		c, _ := newController(t, &toneLauncher{available: true})
		if _, err := c.StartRoom("loop"); err != nil {
			t.Fatalf("StartRoom: %v", err)
		}
		// Let the pipeline run briefly.
		time.Sleep(120 * time.Millisecond)
		if err := c.StopRoom("loop"); err != nil {
			t.Fatalf("StopRoom: %v", err)
		}
		// Idempotent.
		if err := c.StopRoom("loop"); err != nil {
			t.Fatalf("second StopRoom: %v", err)
		}
		if err := c.StopRoom("never-started"); err != nil {
			t.Fatalf("StopRoom unknown room: %v", err)
		}
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if n := runtime.NumGoroutine(); n <= before+3 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after Start/Stop cycles: before=%d after=%d", before, runtime.NumGoroutine())
}

// TestCoreWiringIntegration wires the REAL controller into internal/core: a
// host enqueue must trigger Load+SetPaused on the (stubbed) mpv, and a
// position report from the controller must re-anchor the core PlaybackClock.
func TestCoreWiringIntegration(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required for the encoder pipeline")
	}
	l := &toneLauncher{available: true}
	c, _ := newController(t, l)

	eng := core.New(core.WithAudioController(c), core.WithGracePeriod(time.Minute))
	t.Cleanup(func() { _ = eng.Close() })

	const rid = "wired"
	jr := joinHost(t, eng, rid)
	ch, cancel, _ := eng.Subscribe(rid, jr)
	defer cancel()

	// Host enqueues a track -> core should drive controller.Load + SetPaused.
	mustSubmit(t, eng, core.EnqueueTrack{
		RoomID: rid, By: jr,
		Track: core.Track{ID: "song-1", Title: "T", StreamURL: "stream://song-1"},
	})

	// Wait until the fake IPC saw the load.
	l.mu.Lock()
	for len(l.handles) == 0 {
		l.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		l.mu.Lock()
	}
	h := l.handles[0]
	l.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		loads, _, _, _ := h.ipc.snapshot()
		if len(loads) >= 1 {
			if loads[0] != "stream://song-1|append-play" {
				t.Fatalf("Load = %q, want stream://song-1|append-play (gapless)", loads[0])
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if loads, _, _, _ := h.ipc.snapshot(); len(loads) == 0 {
		t.Fatal("core enqueue did not trigger controller.Load on the stubbed mpv")
	}

	// Controller reports a decoded position -> core re-anchors its clock.
	c.EmitPositionForTest(rid, 33*time.Second)
	got := drainUntil(t, ch, "clock re-anchored to 33s", func(ev core.Event) bool {
		rs, ok := ev.(core.RoomState)
		return ok && rs.Clock.PosAtAnchor == 33*time.Second
	}).(core.RoomState)
	if got.Clock.PosAtAnchor != 33*time.Second {
		t.Fatalf("PosAtAnchor = %v, want 33s", got.Clock.PosAtAnchor)
	}
}

// TestOnPositionChangeViaIPCObserver: when the player exposes IPC, mpv's
// time-pos observe_property drives the registered callback (the path the real
// mpv uses). Here the fake IPC's ObserveTimePos callback stands in for mpv.
func TestOnPositionChangeViaIPCObserver(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required")
	}
	l := &toneLauncher{available: true}
	c, _ := newController(t, l)
	if _, err := c.StartRoom("obs"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	defer c.StopRoom("obs")

	got := make(chan time.Duration, 1)
	c.OnPositionChange("obs", func(d time.Duration) {
		select {
		case got <- d:
		default:
		}
	})

	// Simulate mpv emitting a time-pos property change through the IPC layer.
	l.mu.Lock()
	h := l.handles[0]
	l.mu.Unlock()
	h.ipc.emit(58 * time.Second)

	select {
	case d := <-got:
		if d != 58*time.Second {
			t.Fatalf("position callback got %v, want 58s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("IPC time-pos observer did not drive the position callback")
	}

	// OnPositionChange / EmitPositionForTest on an unknown room must be safe.
	c.OnPositionChange("nope", func(time.Duration) {})
	c.EmitPositionForTest("nope", time.Second) // no panic
}

// TestServeMountEdgeCases: the single dispatcher 404s unknown/malformed paths.
func TestServeMountEdgeCases(t *testing.T) {
	c, mux := newController(t, &toneLauncher{available: true})
	c.ensureMounted()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, p := range []string{"/room/", "/room/unknown.mp3", "/room/bad.ogg"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", p, resp.StatusCode)
		}
	}
}

// TestStartRoomEncoderFailureCleansUp: an unusable ffmpeg path makes the
// encoder fail to start; StartRoom must return an error and leave no room
// registered (no half-open pipeline).
func TestStartRoomEncoderFailureCleansUp(t *testing.T) {
	mux := http.NewServeMux()
	c, err := New(Config{
		Mux:            mux,
		RuntimeDir:     t.TempDir(),
		PublicHostBase: "http://music.test:8000",
		Launcher:       &toneLauncher{available: true},
		FFmpegPath:     "/nonexistent/definitely-not-ffmpeg",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.StartRoom("boom"); err == nil {
		t.Fatal("StartRoom should fail when ffmpeg cannot start")
	}
	// Room must not be registered; a subsequent op errors cleanly.
	if err := c.Load("boom", "x"); err == nil {
		t.Fatal("Load on a room whose StartRoom failed should error")
	}
	// StopRoom on the never-registered room is a safe no-op.
	if err := c.StopRoom("boom"); err != nil {
		t.Fatalf("StopRoom after failed start: %v", err)
	}
}

// TestNewValidation rejects missing required config.
func TestNewValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("New with no Mux should error")
	}
	if _, err := New(Config{Mux: http.NewServeMux()}); err == nil {
		t.Fatal("New with no RuntimeDir should error")
	}
	if _, err := New(Config{Mux: http.NewServeMux(), RuntimeDir: t.TempDir()}); err == nil {
		t.Fatal("New with no PublicHostBase should error")
	}
}

// ---- small core test helpers (kept local; mirror core's own helpers) ----

func mustSubmit(t *testing.T, e core.Engine, cmd core.Command) {
	t.Helper()
	if err := e.Submit(context.Background(), cmd); err != nil {
		t.Fatalf("Submit %T: %v", cmd, err)
	}
}

func joinHost(t *testing.T, e core.Engine, rid string) core.MemberID {
	t.Helper()
	reply := make(chan core.JoinResult, 1)
	if err := e.Submit(context.Background(), core.JoinRoom{
		RoomID: rid, Nick: "host", Reply: reply,
	}); err != nil {
		t.Fatalf("JoinRoom submit: %v", err)
	}
	select {
	case jr := <-reply:
		if jr.Err != nil {
			t.Fatalf("join: %v", jr.Err)
		}
		return jr.Member.ID
	case <-time.After(2 * time.Second):
		t.Fatal("join timed out")
		return ""
	}
}

func drainUntil(t *testing.T, ch <-chan core.Event, what string, pred func(core.Event) bool) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for: %s", what)
			return nil
		}
	}
}
