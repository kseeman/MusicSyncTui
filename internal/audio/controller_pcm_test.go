package audio

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/encoder"
)

// Regression coverage for the silent/choppy/unpausable production path. The
// real mpv handle is a pcmSource: it streams PCM on a pipe that the controller
// must drain through enc.WriteFrom (so ffmpeg's -re backpressure throttles the
// producer to ~1x and the silence-injector activity clock stays accurate).
// Before the fix, production used mpv --ao-pcm-file=<fifo> directly, bypassing
// WriteFrom entirely — never covered, because the only fake (toneLauncher)
// writes the FIFO itself and is NOT a pcmSource. This launcher IS one.

type pcmToneHandle struct {
	done chan struct{}
	once sync.Once
}

func (h *pcmToneHandle) IPCSocketPath() string { return "" } // no IPC: isolate the PCM path
func (h *pcmToneHandle) PCM() io.Reader        { return &toneReader{done: h.done} }
func (h *pcmToneHandle) Stop() error {
	h.once.Do(func() { close(h.done) })
	return nil
}

// toneReader emits a continuous s16le/48k/stereo sine until done is closed
// (then io.EOF, unblocking WriteFrom). It does not pace itself: ffmpeg's -re
// + FIFO backpressure pace the pipeline, which is exactly what we exercise.
type toneReader struct {
	done  <-chan struct{}
	phase float64
}

func (r *toneReader) Read(p []byte) (int, error) {
	select {
	case <-r.done:
		return 0, io.EOF
	default:
	}
	frames := len(p) / encoder.FrameBytes
	if frames == 0 {
		return 0, nil
	}
	for i := 0; i < frames; i++ {
		v := int16(6000.0 * sinApprox(r.phase))
		r.phase += 2 * 3.14159265 * 440.0 / float64(encoder.SampleRate)
		o := i * encoder.FrameBytes
		p[o], p[o+1] = byte(v), byte(v>>8)
		p[o+2], p[o+3] = byte(v), byte(v>>8)
	}
	return frames * encoder.FrameBytes, nil
}

type pcmToneLauncher struct{ available bool }

func (l *pcmToneLauncher) Available() bool { return l.available }
func (l *pcmToneLauncher) Launch(_ context.Context, _, _, _ string) (MPVHandle, error) {
	if !l.available {
		return nil, ErrMPVNotFound
	}
	return &pcmToneHandle{done: make(chan struct{})}, nil
}

func mustReq(ctx context.Context, url string) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	return req
}

func TestStartRoomDrainsPCMSourceThroughEncoder(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required")
	}
	runtime.GC()
	before := runtime.NumGoroutine()

	c, mux := newController(t, &pcmToneLauncher{available: true})
	srv := httptest.NewServer(mux)
	// A dedicated keep-alive-free client so the leak check below measures the
	// audio pipeline, not idle HTTP transport goroutines.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()

	if _, err := c.StartRoom("pcm"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}

	// The PCM source must reach the encoder and the broadcaster must serve a
	// live, non-trivial MP3 stream. ffmpeg -re paces output to real time, so
	// allow a generous deadline for a few KB.
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	req, _ := http.NewRequestWithContext(rctx, http.MethodGet, srv.URL+"/room/pcm.mp3", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET mount: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mount status = %d, want 200", resp.StatusCode)
	}

	got := 0
	buf := make([]byte, 4096)
	for got < 2048 {
		n, rerr := resp.Body.Read(buf) // rctx deadline aborts a stalled read
		got += n
		if rerr != nil {
			break
		}
	}
	resp.Body.Close()
	if got < 2048 {
		t.Fatalf("expected a live MP3 stream drained from the PCM source; got only %d bytes (PCM->WriteFrom->encoder wiring broken?)", got)
	}

	if err := c.StopRoom("pcm"); err != nil {
		t.Fatalf("StopRoom: %v", err)
	}
	if err := c.StopRoom("pcm"); err != nil {
		t.Fatalf("StopRoom idempotent: %v", err)
	}
	if resp2, e2 := client.Do(mustReq(rctx, srv.URL+"/room/pcm.mp3")); e2 == nil {
		if resp2.StatusCode != http.StatusNotFound {
			resp2.Body.Close()
			t.Fatalf("after StopRoom status = %d, want 404", resp2.StatusCode)
		}
		resp2.Body.Close()
	}

	// Tear down the test's HTTP plumbing so the leak check measures only the
	// audio pipeline (the pump must be joined by StopRoom's rp.pcmWG.Wait).
	client.CloseIdleConnections()
	srv.Close()

	leakDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= before+3 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after PCM-source room Start/Stop: before=%d after=%d", before, runtime.NumGoroutine())
}
