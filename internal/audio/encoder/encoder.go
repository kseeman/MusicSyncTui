// Package encoder supervises an ffmpeg process that transcodes raw PCM into a
// continuous MP3 byte stream, manages the named FIFO that carries PCM from the
// player (mpv) to ffmpeg, and injects silence so the encoder timeline never
// starves across track boundaries.
//
// # Pipeline
//
//	mpv --ao=pcm --ao-pcm-file=<fifo>   (writer, s16le 48k stereo)
//	        │
//	     named FIFO  (syscall.Mkfifo; backpressure + decoupling)
//	        │
//	ffmpeg -f s16le -ar 48000 -ac 2 -i <fifo> -c:a libmp3lame -b:a 192k -f mp3 -
//	        │
//	     ffmpeg stdout  ──►  broadcast.Broadcaster source
//
// # FIFO open ordering (deadlock avoidance)
//
// Opening a FIFO O_WRONLY blocks until a reader opens it; opening O_RDONLY
// blocks until a writer opens it. To avoid an open-time deadlock between the
// Go writer side and ffmpeg, the Encoder:
//
//  1. creates the FIFO,
//  2. starts ffmpeg FIRST (ffmpeg opens the FIFO O_RDONLY — it will block
//     inside ffmpeg until a writer appears, which is fine, ffmpeg is its own
//     process),
//  3. opens the FIFO from Go with O_RDWR. O_RDWR on a FIFO never blocks (a
//     reader is implicitly present), so the Go writer side is always
//     available regardless of ffmpeg timing. ffmpeg remains the real consumer.
//
// # Silence-gap injection
//
// mpv's internal playlist (loadfile append-play) makes track→track transitions
// gapless at the decoder, but a momentary stall (track change, buffering,
// seek) can still pause PCM flow. If PCM stops, ffmpeg's stdin starves;
// listeners would then experience the MP3 stream stalling and their local mpv
// may treat it as end-of-stream and disconnect.
//
// The silenceInjector watches the time since the last real PCM write. If it
// exceeds a threshold (~200ms) it writes zeroed s16le frames at real-time
// pace, keeping ffmpeg fed and the MP3 timeline continuous, until real PCM
// resumes. The clock and threshold are injectable so the timing logic is unit
// tested deterministically without ffmpeg.
package encoder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// PCM format constants for the FIFO / ffmpeg input (s16le, 48kHz, stereo).
const (
	SampleRate   = 48000
	Channels     = 2
	BytesPerSamp = 2 // s16 = 16-bit = 2 bytes
	// FrameBytes is the byte size of one (stereo) sample frame.
	FrameBytes = Channels * BytesPerSamp
	// BytesPerSecond is the s16le byte rate of the stream.
	BytesPerSecond = SampleRate * FrameBytes
)

// DefaultSilenceThreshold is how long PCM may be absent before silence is
// injected to keep the encoder timeline continuous.
const DefaultSilenceThreshold = 200 * time.Millisecond

// DefaultFIFOPipeBytes is the kernel pipe-buffer size for the PCM FIFO. This
// raw-PCM buffer sits directly between mpv and ffmpeg, so it adds in full to
// play/pause response latency. The OS default (~64KiB) holds ~340ms of
// s16le/48k/stereo; 16KiB (~85ms) still gives ffmpeg's -re-paced reads enough
// cushion to not starve while cutting ~0.25s of pause lag. Clamped to the
// kernel limits; a failed resize is non-fatal (the OS default stands).
const DefaultFIFOPipeBytes = 16 * 1024

// ErrFFmpegNotFound is returned by Start if the ffmpeg binary is not on PATH.
var ErrFFmpegNotFound = errors.New("encoder: ffmpeg not found on PATH")

// FFmpegAvailable reports whether the ffmpeg binary can be located. Tests use
// this to skip the ffmpeg-backed integration tests when ffmpeg is absent.
func FFmpegAvailable() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// DefaultFFmpegArgv is the production ffmpeg invocation: read raw s16le PCM
// from the FIFO and emit a live MP3 stream on stdout.
//
// -re is load-bearing: it paces the raw-PCM *input* at its native real-time
// rate (192000 B/s for s16le/48k/stereo). It is the pipeline's only real-time
// clock — the FIFO fills, backpressuring the PCM writer (mpv via WriteFrom)
// down to ~1x. Without -re mpv's --ao=pcm dumps a whole track in a fraction of
// a second (~384x): it bursts past the broadcaster (drop-on-full -> choppy)
// and makes server-side pause/seek inaudible (playback lives in the listener
// buffer). It MUST appear before -i. -fflags +nobuffer / -flush_packets 1
// keep latency low so listeners get a live stream.
func DefaultFFmpegArgv(bin, fifo string) []string {
	return []string{
		bin,
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-fflags", "+nobuffer",
		"-re",
		"-f", "s16le",
		"-ar", fmt.Sprint(SampleRate),
		"-ac", fmt.Sprint(Channels),
		"-i", fifo,
		"-c:a", "libmp3lame",
		"-b:a", "192k",
		"-flush_packets", "1",
		"-f", "mp3",
		"-",
	}
}

// Config configures an Encoder.
type Config struct {
	// Dir is the directory the per-room FIFO is created in (use t.TempDir in
	// tests). Required.
	Dir string
	// RoomID names the FIFO file (<Dir>/<RoomID>.pcm). Required.
	RoomID string
	// FFmpegPath overrides the ffmpeg binary (default: "ffmpeg" on PATH).
	FFmpegPath string
	// ArgvFunc, if set, overrides the entire process argv given the resolved
	// binary path and the FIFO path. Used by unit tests to substitute a
	// trivial FIFO->stdout copy process for ffmpeg (so FIFO/silence lifecycle
	// can be tested deterministically without ffmpeg). Production leaves this
	// nil and gets the standard ffmpeg s16le->MP3 invocation.
	ArgvFunc func(bin, fifo string) []string

	// SilenceThreshold overrides DefaultSilenceThreshold.
	SilenceThreshold time.Duration
	// FIFOPipeBytes overrides DefaultFIFOPipeBytes (the FIFO kernel pipe
	// buffer). Smaller = lower play/pause latency, less jitter cushion. 0
	// uses the default; values below the page size are clamped up.
	FIFOPipeBytes int
	// now overrides the clock (for deterministic tests). Defaults to
	// time.Now.
	now func() time.Time

	// OnExit, if set, is invoked (once) when the supervised ffmpeg process
	// exits unexpectedly (i.e. not via Close). Used by the controller to
	// surface a PlaybackError / log it / trigger a restart. It never fires on
	// a clean Close and never fires more than once.
	OnExit func(error)
}

// Encoder owns a room's FIFO + supervised ffmpeg process and exposes the MP3
// byte stream on Stdout. PCM is written via Write (or WriteFrom); if writes
// stall, silence is injected automatically.
type Encoder struct {
	cfg      Config
	fifoPath string
	now      func() time.Time
	thresh   time.Duration

	// pipeBytes is the effective FIFO kernel pipe-buffer size after Start
	// (best-effort F_SETPIPE_SZ result, or the OS default if unchanged).
	// Written once in Start before goroutines; read-only thereafter.
	pipeBytes int

	mu       sync.Mutex
	started  bool
	closed   bool
	cmd      *exec.Cmd
	stdout   io.ReadCloser
	fifoW    *os.File // Go's O_RDWR handle to the FIFO (writer side)
	lastPCM  time.Time
	writing  int // >0 while a real PCM write is in flight (incl. -re-blocked)
	injected int // count of silence chunks injected (test observability)
	closeErr error

	// writeMu serializes the actual FIFO write syscall across the real PCM
	// path and the silence injector so a long, -re-backpressured real write
	// and a silence chunk can never interleave into a torn (>PIPE_BUF) write
	// that corrupts the s16le stream. It is intentionally separate from mu:
	// Close() only takes mu (never writeMu) and unblocks a stuck write by
	// killing ffmpeg / closing fifoW, so holding writeMu cannot deadlock
	// teardown.
	writeMu sync.Mutex

	stopSilence chan struct{}
	wg          sync.WaitGroup
	closeOnce   sync.Once
}

// New constructs an Encoder. It does not touch the filesystem or start ffmpeg
// until Start is called.
func New(cfg Config) (*Encoder, error) {
	if cfg.Dir == "" || cfg.RoomID == "" {
		return nil, errors.New("encoder: Dir and RoomID are required")
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	thresh := cfg.SilenceThreshold
	if thresh <= 0 {
		thresh = DefaultSilenceThreshold
	}
	return &Encoder{
		cfg:         cfg,
		fifoPath:    filepath.Join(cfg.Dir, cfg.RoomID+".pcm"),
		now:         now,
		thresh:      thresh,
		stopSilence: make(chan struct{}),
	}, nil
}

// FIFOPath is the named-pipe path PCM is written into. It is also the path
// passed to mpv's --ao-pcm-file by the controller.
func (e *Encoder) FIFOPath() string { return e.fifoPath }

// setPipeSize best-effort resizes f's kernel pipe buffer to want bytes and
// returns the effective size (0 on failure). It uses SyscallConn().Control
// rather than f.Fd() so the *os.File keeps its runtime-poller integration
// (non-blocking semantics) — essential so Close() can still interrupt a
// blocked Write. F_SETPIPE_SZ on any fd resizes the shared pipe object that
// ffmpeg's read end also sees.
func setPipeSize(f *os.File, want int) int {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0
	}
	var effective int
	_ = rc.Control(func(fd uintptr) {
		if g, e := unix.FcntlInt(fd, unix.F_SETPIPE_SZ, want); e == nil {
			effective = g
		} else if sz, e2 := unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0); e2 == nil {
			effective = sz // resize failed; report the unchanged OS default
		}
	})
	return effective
}

// makeFIFO creates the named pipe, removing any stale file first.
func (e *Encoder) makeFIFO() error {
	_ = os.Remove(e.fifoPath)
	if err := syscall.Mkfifo(e.fifoPath, 0o600); err != nil {
		return fmt.Errorf("encoder: mkfifo %s: %w", e.fifoPath, err)
	}
	return nil
}

// Start creates the FIFO, launches ffmpeg (the reader, started first), opens
// the Go writer side O_RDWR (never blocks), and begins the silence injector.
// Stdout becomes readable with the MP3 stream once ffmpeg produces output.
func (e *Encoder) Start(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return errors.New("encoder: already started")
	}
	if e.closed {
		return errors.New("encoder: closed")
	}

	ffPath := e.cfg.FFmpegPath
	if ffPath == "" {
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			return ErrFFmpegNotFound
		}
		ffPath = p
	}

	if err := e.makeFIFO(); err != nil {
		return err
	}

	// 1. Start ffmpeg FIRST — it opens the FIFO O_RDONLY and blocks (inside
	//    its own process) until a writer appears. -nostdin so it never reads
	//    our process stdin; stdout is the MP3 stream.
	//
	//    -fflags +nobuffer and -flush_packets 1 keep latency low and ensure
	//    MP3 frames are emitted promptly so listeners get a live stream.
	var argv []string
	if e.cfg.ArgvFunc != nil {
		argv = e.cfg.ArgvFunc(ffPath, e.fifoPath)
	} else {
		argv = DefaultFFmpegArgv(ffPath, e.fifoPath)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.Remove(e.fifoPath)
		return fmt.Errorf("encoder: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(e.fifoPath)
		return fmt.Errorf("encoder: start ffmpeg: %w", err)
	}

	// 2. Open the Go writer side O_RDWR. O_RDWR on a FIFO never blocks
	//    (a reader is implicitly present even before ffmpeg opens it), so
	//    this cannot deadlock against ffmpeg's open.
	fifoW, err := os.OpenFile(e.fifoPath, os.O_RDWR, 0o600)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = os.Remove(e.fifoPath)
		return fmt.Errorf("encoder: open fifo writer: %w", err)
	}

	// Shrink the FIFO kernel pipe buffer: this raw-PCM buffer sits between
	// mpv and ffmpeg and adds in full to play/pause response latency.
	// Best-effort and clamped; on any failure the OS default stands (never
	// fatal). F_SETPIPE_SZ on this fd resizes the shared pipe object that
	// ffmpeg also reads.
	want := e.cfg.FIFOPipeBytes
	if want <= 0 {
		want = DefaultFIFOPipeBytes
	}
	if pg := os.Getpagesize(); want < pg {
		want = pg
	}
	// NOTE: must NOT use fifoW.Fd() — that disables the *os.File's runtime
	// poller integration (puts it in blocking mode), which would stop
	// Close() from interrupting a blocked Write and deadlock teardown.
	// SyscallConn().Control hands us the fd for fcntl while preserving
	// non-blocking/poller semantics.
	if n := setPipeSize(fifoW, want); n > 0 {
		e.pipeBytes = n
	}

	e.cmd = cmd
	e.stdout = stdout
	e.fifoW = fifoW
	e.lastPCM = e.now()
	e.started = true

	// Supervise ffmpeg: report an unexpected exit.
	e.wg.Add(1)
	go e.supervise()

	// Silence injector keeps the timeline continuous when PCM stalls.
	e.wg.Add(1)
	go e.silenceLoop()

	return nil
}

// Stdout returns the MP3 byte stream produced by ffmpeg. Pass it to the
// broadcaster's Pump. Valid only after Start.
func (e *Encoder) Stdout() io.Reader {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stdout
}

// supervise waits on ffmpeg and reports an unexpected exit via cfg.OnExit.
func (e *Encoder) supervise() {
	defer e.wg.Done()
	err := e.cmd.Wait()
	e.mu.Lock()
	closing := e.closed
	e.mu.Unlock()
	if closing {
		return // expected: Close killed it
	}
	if e.cfg.OnExit != nil {
		if err == nil {
			err = errors.New("encoder: ffmpeg exited unexpectedly")
		}
		e.cfg.OnExit(err)
	}
}

// Write delivers one PCM buffer to ffmpeg via the FIFO and records the time so
// the silence injector backs off. Safe for concurrent use.
func (e *Encoder) Write(p []byte) (int, error) {
	e.mu.Lock()
	if !e.started || e.closed {
		err := e.closeErr
		if err == nil {
			err = errors.New("encoder: not started")
		}
		e.mu.Unlock()
		return 0, err
	}
	w := e.fifoW
	// Mark a real write in flight: while writing>0 the FIFO is being fed
	// (possibly just -re-backpressured, i.e. full), so the silence injector
	// must NOT treat it as a stall — injecting then would splice silence into
	// continuous audio (the post-pacing-fix choppiness).
	e.writing++
	e.mu.Unlock()

	e.writeMu.Lock()
	n, err := w.Write(p)
	e.writeMu.Unlock()

	e.mu.Lock()
	e.writing--
	if err == nil {
		// Activity is marked AFTER the bytes actually land, so the injector's
		// idle clock reflects real delivery, not write-submission time.
		e.lastPCM = e.now()
	}
	e.mu.Unlock()
	return n, err
}

// WriteFrom copies PCM from src into the FIFO until src is exhausted or ctx is
// done. Each successful read defers the silence injector. Used by the
// controller to bridge a PCM source (mpv's pipe, or a test tone) into ffmpeg.
func (e *Encoder) WriteFrom(ctx context.Context, src io.Reader) error {
	buf := make([]byte, 16*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := e.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return nil
			}
			return rerr
		}
	}
}

// silenceLoop injects zeroed s16le frames whenever PCM has been absent for
// longer than the threshold, keeping ffmpeg fed and the MP3 timeline
// continuous. It paces injected silence to real time so the encoder does not
// run ahead of wall-clock.
func (e *Encoder) silenceLoop() {
	defer e.wg.Done()

	// Check at a fraction of the threshold so injection starts promptly.
	tick := e.thresh / 2
	if tick <= 0 {
		tick = 10 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	// One injection chunk ~= `tick` worth of audio, so paced injection keeps
	// pace with wall-clock without overrunning.
	chunkSamples := int(float64(SampleRate) * tick.Seconds())
	if chunkSamples < 1 {
		chunkSamples = 1
	}
	silence := make([]byte, chunkSamples*FrameBytes)

	for {
		select {
		case <-e.stopSilence:
			return
		case <-ticker.C:
			e.mu.Lock()
			if e.closed || !e.started {
				e.mu.Unlock()
				return
			}
			// A real write in flight (incl. -re-backpressured: FIFO full of
			// real PCM) is NOT a stall — never inject then, or silence gets
			// spliced into continuous audio.
			if e.writing > 0 {
				e.mu.Unlock()
				continue
			}
			idle := e.now().Sub(e.lastPCM)
			w := e.fifoW
			needSilence := idle >= e.thresh
			if needSilence {
				// Advance lastPCM by the injected duration so the next tick
				// only injects what is still missing (paced, not bursty).
				e.lastPCM = e.lastPCM.Add(tick)
				e.injected++
			}
			e.mu.Unlock()

			if needSilence && w != nil {
				// Serialize against real writes so the two never tear.
				e.writeMu.Lock()
				_, werr := w.Write(silence)
				e.writeMu.Unlock()
				if werr != nil {
					return // FIFO gone; supervise() handles the exit
				}
			}
		}
	}
}

// Close stops silence injection, kills and reaps ffmpeg, closes the FIFO
// handle and removes the FIFO file. Idempotent; waits for all goroutines.
func (e *Encoder) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		if e.closeErr == nil {
			e.closeErr = errors.New("encoder: closed")
		}
		cmd := e.cmd
		fifoW := e.fifoW
		started := e.started
		e.mu.Unlock()

		close(e.stopSilence)

		if started && cmd != nil && cmd.Process != nil {
			// Killing ffmpeg makes it close its FIFO read end; closing our
			// O_RDWR handle then fully drains the pipe.
			_ = cmd.Process.Kill()
		}
		if fifoW != nil {
			_ = fifoW.Close()
		}
		// Drain stdout so cmd.Wait (in supervise) can complete.
		if e.stdout != nil {
			_, _ = io.Copy(io.Discard, e.stdout)
		}
		e.wg.Wait()
		_ = os.Remove(e.fifoPath)
	})
	return nil
}
