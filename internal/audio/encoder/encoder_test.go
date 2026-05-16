package encoder

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain lets the test binary re-exec itself as a trivial "FIFO -> stdout"
// copy process, substituting for ffmpeg in the deterministic unit tests
// (FIFO/silence lifecycle) without needing ffmpeg or a fragile external tool.
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "-fifo-copy" {
		f, err := os.Open(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		_, _ = io.Copy(os.Stdout, f)
		_ = f.Close()
		os.Exit(0)
	}
	// -fifo-die: open the FIFO (so the encoder's O_RDWR open + Start succeed
	// exactly as with a real reader), then exit NON-ZERO on its own a short
	// moment later — simulating ffmpeg dying unexpectedly while the encoder is
	// still running (Close has NOT been called). This drives supervise()'s
	// "unexpected exit" path deterministically without ffmpeg and without the
	// test having to kill the process from the outside.
	if len(os.Args) >= 3 && os.Args[1] == "-fifo-die" {
		f, err := os.Open(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		// Read a little so the FIFO is genuinely a live reader for a beat,
		// then die. The read returns when the encoder writes nothing; the
		// short timer guarantees an autonomous non-zero exit regardless.
		go func() {
			buf := make([]byte, 4096)
			_, _ = f.Read(buf)
		}()
		time.Sleep(75 * time.Millisecond)
		_ = f.Close()
		os.Exit(3) // non-zero: unexpected ffmpeg failure
	}
	os.Exit(m.Run())
}

// fifoCopyArgv builds an argv that re-execs THIS test binary as the FIFO
// reader: `<testbin> -fifo-copy <fifo>`. Used as Config.ArgvFunc so the
// encoder's process is a plain pipe copier (no ffmpeg flags involved).
func fifoCopyArgv(_, fifo string) []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "-fifo-copy", fifo}
}

// fifoDieArgv re-execs THIS test binary as a reader that opens the FIFO then
// exits non-zero ON ITS OWN (see TestMain's -fifo-die mode) — i.e. the
// supervised process dies UNEXPECTEDLY while the encoder is still running.
func fifoDieArgv(_, fifo string) []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "-fifo-die", fifo}
}

// ---------------------------------------------------------------------------
// Deterministic unit tests (no ffmpeg): FIFO lifecycle + silence-trigger logic.
// ---------------------------------------------------------------------------

// fakeClock is a manually-advanced clock for deterministic timing tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// TestFIFOLifecycle: New does not touch the FS; the FIFO is created on Start
// and removed on Close. Uses a stub "ffmpeg" (the system `cat`) so no real
// encoder is needed — we only assert FIFO + process lifecycle here.
func TestFIFOLifecycle(t *testing.T) {
	dir := t.TempDir()
	e, err := New(Config{Dir: dir, RoomID: "life", ArgvFunc: fifoCopyArgv})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := os.Stat(e.FIFOPath()); !os.IsNotExist(err) {
		t.Fatalf("FIFO must not exist before Start (stat err=%v)", err)
	}

	// `cat <fifo>` acts as the reader (opens FIFO, copies to stdout).
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fi, err := os.Stat(e.FIFOPath())
	if err != nil {
		t.Fatalf("FIFO must exist after Start: %v", err)
	}
	if fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("%s is not a named pipe (mode=%v)", e.FIFOPath(), fi.Mode())
	}

	// Write some bytes; `cat` echoes them on stdout.
	payload := []byte("hello-fifo-roundtrip")
	if _, err := e.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(e.Stdout(), got); err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %q, want %q", got, payload)
	}

	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(e.FIFOPath()); !os.IsNotExist(err) {
		t.Fatalf("FIFO must be removed after Close (stat err=%v)", err)
	}
	// Idempotent.
	if err := e.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := e.Write(payload); err == nil {
		t.Fatal("Write after Close must error")
	}
}

// TestSilenceTriggerTiming: with an injected clock, silence is NOT written
// while PCM is fresh and IS written once the idle gap exceeds the threshold.
// `cat` is the FIFO reader; we count bytes it echoes back.
func TestSilenceTriggerTiming(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	e, err := New(Config{
		Dir:              dir,
		RoomID:           "sil",
		ArgvFunc:         fifoCopyArgv,
		SilenceThreshold: 200 * time.Millisecond,
		now:              clk.now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer e.Close()

	// Drain whatever `cat` echoes, counting bytes.
	var echoed atomic.Int64
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		buf := make([]byte, 64*1024)
		r := e.Stdout()
		for {
			n, err := r.Read(buf)
			echoed.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()

	// Real PCM write resets the idle timer.
	pcm := make([]byte, FrameBytes*10)
	if _, err := e.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	waitForAtLeast(t, &echoed, int64(len(pcm)), 2*time.Second, "initial pcm echoed")
	base := echoed.Load()

	// Clock still fresh (idle < threshold): the silence loop must NOT inject.
	// Advance by less than the threshold and let several ticks pass.
	clk.advance(100 * time.Millisecond)
	time.Sleep(80 * time.Millisecond) // wall time for ticker to fire a few times
	if got := echoed.Load(); got != base {
		t.Fatalf("silence injected while PCM fresh: echoed grew %d->%d", base, got)
	}

	// Now exceed the threshold: silence MUST start flowing.
	clk.advance(500 * time.Millisecond)
	waitForGrowth(t, &echoed, base, 2*time.Second, "silence injected after idle > threshold")

	// Silence bytes must be zeroed s16le (we can't read cat's exact framing
	// here, but the FIFO carried our zero buffer; spot-check by writing real
	// audio again and confirming flow continues).
	mark := echoed.Load()
	if _, err := e.Write(pcm); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	waitForGrowth(t, &echoed, mark, 2*time.Second, "real pcm resumes after silence")
}

// ---------------------------------------------------------------------------
// OnExit hook (M3 supervise() guarantee): fires exactly once with the process
// error on an UNEXPECTED exit, and NEVER on an intentional Close().
//
// These are gated with the existing requireFFmpeg skip per the milestone (so
// they RUN in the ffmpeg-bearing env, alongside the other supervised-process
// tests) but they do NOT use ffmpeg's encoding: the supervised process is the
// re-exec'd test-binary stub. supervise() treats ANY supervised process
// identically, so this exercises the real OnExit path deterministically.
//
// Determinism: OnExit delivers onto a buffered channel; the test waits on that
// channel with a context-bounded timeout (no sleep-as-sync). The
// "unexpected exit" trigger is the -fifo-die stub exiting non-zero on its OWN
// (autonomous subprocess lifetime, not a test-side sleep), so supervise() sees
// a real process error while e.closed is still false. The "clean Close" case
// asserts ABSENCE via a select that the channel stays empty for a bounded
// window AND no callback ever arrives after Close() returns.
// ---------------------------------------------------------------------------

// TestOnExitFiresOnceOnUnexpectedExit: when the supervised process dies
// unexpectedly (the stub exits non-zero by itself while the encoder is still
// running and Close has NOT been called), OnExit fires EXACTLY ONCE and is
// given the non-nil process error.
func TestOnExitFiresOnceOnUnexpectedExit(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()

	exited := make(chan error, 4) // buffered: catch any extra (illegal) calls
	var calls atomic.Int64
	e, err := New(Config{
		Dir:      dir,
		RoomID:   "die",
		ArgvFunc: fifoDieArgv,
		OnExit: func(err error) {
			calls.Add(1)
			exited <- err
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Encoder is running and NOT closed; the stub exits non-zero on its own.
	// supervise() must observe the unexpected exit and invoke OnExit once.
	t.Cleanup(func() { _ = e.Close() })

	select {
	case got := <-exited:
		if got == nil {
			t.Fatal("OnExit fired with a nil error on an unexpected exit; want the process error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnExit did not fire within 5s after the supervised process died unexpectedly")
	}

	// Exactly once: no second callback may arrive. supervise() runs once per
	// process and Close() (cleanup) must not produce another OnExit because
	// the process is already reaped / e.closed is set before the wait path.
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case extra := <-exited:
		t.Fatalf("OnExit fired more than once (extra call err=%v, total calls=%d)", extra, calls.Load())
	case <-time.After(200 * time.Millisecond):
		// No further callback — correct.
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("OnExit call count = %d, want exactly 1", n)
	}
}

// TestOnExitDoesNotFireOnCleanClose: an intentional Close() of a healthy
// supervised process must NEVER invoke OnExit (M3 supervise() guarantee: no
// callback on intentional shutdown). The stub is the plain FIFO->stdout copier
// (a long-lived, healthy reader); only Close() ends it.
func TestOnExitDoesNotFireOnCleanClose(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()

	exited := make(chan error, 4)
	var calls atomic.Int64
	e, err := New(Config{
		Dir:      dir,
		RoomID:   "clean",
		ArgvFunc: fifoCopyArgv,
		OnExit: func(err error) {
			calls.Add(1)
			exited <- err
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Healthy: round-trip a write so the supervised process is demonstrably
	// alive (not exiting on its own) before we intentionally Close it.
	payload := []byte("alive")
	if _, err := e.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(e.Stdout(), got); err != nil {
		t.Fatalf("read stdout: %v", err)
	}

	// Intentional shutdown. Close() blocks until supervise() has returned
	// (e.wg.Wait), so once Close returns, supervise() has run to completion;
	// if it were going to call OnExit it already would have.
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case spurious := <-exited:
		t.Fatalf("OnExit fired on a clean Close (err=%v) — must never fire on intentional shutdown", spurious)
	case <-time.After(300 * time.Millisecond):
		// No callback after Close returned — correct.
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("OnExit call count = %d on a clean Close, want 0", n)
	}

	// Idempotent Close still fires nothing.
	if err := e.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("OnExit fired after a second Close; call count = %d, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// ffmpeg-backed integration tests (the M3 de-risking SPIKE). ffmpeg IS present
// in this environment, so these MUST actually run (not skip).
// ---------------------------------------------------------------------------

// genTone returns chunkBytes of s16le 48k stereo PCM (a low-amplitude sine)
// advancing phase across calls so ffmpeg sees real, non-trivial audio.
type toneGen struct{ phase float64 }

func (g *toneGen) chunk(d time.Duration) []byte {
	n := int(float64(SampleRate) * d.Seconds())
	buf := make([]byte, n*FrameBytes)
	const freq = 440.0
	for i := 0; i < n; i++ {
		// s16 sine ~ amplitude 8000.
		v := int16(8000.0 * sineApprox(g.phase))
		g.phase += 2 * 3.141592653589793 * freq / float64(SampleRate)
		off := i * FrameBytes
		buf[off+0] = byte(v)
		buf[off+1] = byte(v >> 8)
		buf[off+2] = byte(v)
		buf[off+3] = byte(v >> 8)
	}
	return buf
}

// sineApprox is a small Taylor/range-reduced sine to avoid importing math just
// for the tone (keeps the test self-contained).
func sineApprox(x float64) float64 {
	const twoPi = 6.283185307179586
	for x > 3.141592653589793 {
		x -= twoPi
	}
	for x < -3.141592653589793 {
		x += twoPi
	}
	x2 := x * x
	return x * (1 - x2/6 + x2*x2/120 - x2*x2*x2/5040)
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not on PATH; skipping ffmpeg-backed integration test")
	}
}

// TestFFmpegProducesContinuousMP3: feed a known Go-generated s16le tone into
// the FIFO and assert ffmpeg emits a non-empty, MP3-framed byte stream.
func TestFFmpegProducesContinuousMP3(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	e, err := New(Config{Dir: dir, RoomID: "mp3"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer e.Close()

	var mp3 bytes.Buffer
	var mu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32*1024)
		r := e.Stdout()
		for {
			n, err := r.Read(buf)
			if n > 0 {
				mu.Lock()
				mp3.Write(buf[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	// Feed 1.5s of tone in 50ms chunks (real-time-ish).
	var tg toneGen
	for i := 0; i < 30; i++ {
		if _, err := e.Write(tg.chunk(50 * time.Millisecond)); err != nil {
			t.Fatalf("Write chunk %d: %v", i, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Let ffmpeg flush.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := mp3.Len()
		mu.Unlock()
		if n > 4096 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	out := mp3.Bytes()
	mu.Unlock()
	if len(out) < 1024 {
		t.Fatalf("ffmpeg produced only %d bytes of MP3, expected a continuous stream", len(out))
	}
	if !looksLikeMP3(out) {
		t.Fatalf("output does not start with an MP3 frame/ID3 header: % x", out[:min(8, len(out))])
	}
	t.Logf("ffmpeg produced %d bytes of MP3 from a 1.5s Go-generated tone (MP3 framing OK)", len(out))
}

// TestSilenceKeepsMP3FlowingAcrossSourceGap is THE de-risking spike: feed PCM,
// STOP feeding for >300ms (simulating a track boundary / source stall), then
// assert MP3 bytes kept flowing across the gap because the silence injector
// fed ffmpeg. This proves the primary (Go-side silence) design.
func TestSilenceKeepsMP3FlowingAcrossSourceGap(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	e, err := New(Config{
		Dir:              dir,
		RoomID:           "gap",
		SilenceThreshold: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer e.Close()

	// Track total bytes AND the largest gap between successive MP3 byte
	// arrivals. The latter is the listener-relevant continuity metric: a
	// listener's mpv (run with --cache-secs=2 per the plan) only sees a
	// "stream ended" if the byte stream stalls for a long time. We assert the
	// max inter-arrival gap stays well under that cache (we use 250ms — an
	// order of magnitude below 2s) THROUGHOUT a 500ms source gap. MP3 is
	// frame-bursty (~26ms frames, ffmpeg buffers/flushes in chunks), so a
	// raw "bytes every 50ms" assertion is finer than the stream's natural
	// delivery cadence and is not the right correctness gate.
	var total atomic.Int64
	var maxGapNs atomic.Int64 // largest observed inter-arrival gap (ns)
	var trackingGaps atomic.Bool
	// lastArrivalNs is the wall-clock UnixNano of the most recent byte
	// arrival. It is published by the reader and read by an independent
	// watchdog so the timing gate does NOT depend on a read completing.
	// Without this, a TOTAL stall (silence injection disabled => ffmpeg
	// starved => zero MP3 bytes => reader blocked in Read) would leave
	// maxGapNs at 0: gap is only ever computed inside `if n > 0`, which
	// never fires under starvation, so the relative/absolute timing gates
	// would pass vacuously and only the byte-count floor would catch it.
	// The watchdog measures (now - lastArrival) against wall-clock on a
	// timer, so a total stall is folded into maxGapNs as a large gap and
	// fails the timing gate on its own (defense-in-depth alongside the
	// byte-count floor).
	var lastArrivalNs atomic.Int64
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32*1024)
		r := e.Stdout()
		last := time.Now()
		lastArrivalNs.Store(last.UnixNano())
		for {
			n, err := r.Read(buf)
			if n > 0 {
				now := time.Now()
				if trackingGaps.Load() {
					if g := now.Sub(last).Nanoseconds(); g > maxGapNs.Load() {
						maxGapNs.Store(g)
					}
				}
				last = now
				lastArrivalNs.Store(now.UnixNano())
				total.Add(int64(n))
			}
			if err != nil {
				return
			}
		}
	}()

	// Watchdog: independently fold the wall-clock time since the last byte
	// arrival into maxGapNs while tracking is on. This is the synthetic
	// "expected next arrival" deadline anchored to wall-clock the design
	// calls for: it advances even if Read never returns (total starvation),
	// so the timing gate fails by itself under disabled silence injection
	// rather than relying solely on the byte-count floor. The 20ms sample
	// period is far finer than the 800ms absolute ceiling / the ~250-600ms
	// ffmpeg pipe-flush cadence, so a real stall is caught with ample
	// resolution while a healthy stream's intrinsic cadence is unaffected
	// (a watchdog sample only ever reports a gap the next real arrival would
	// have reported anyway, just sooner). It is deterministic: bounded by
	// the deliberately paced feed/gap windows, no sleep-as-sync.
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-readDone:
				return
			case now := <-tk.C:
				if !trackingGaps.Load() {
					continue
				}
				la := time.Unix(0, lastArrivalNs.Load())
				if g := now.Sub(la).Nanoseconds(); g > maxGapNs.Load() {
					maxGapNs.Store(g)
				}
			}
		}
	}()

	var tg toneGen
	feed := func(dur, chunk time.Duration) {
		for elapsed := time.Duration(0); elapsed < dur; elapsed += chunk {
			if _, err := e.Write(tg.chunk(chunk)); err != nil {
				t.Errorf("Write: %v", err)
				return
			}
			time.Sleep(chunk / 2)
		}
	}

	// --- Baseline: measure max MP3 inter-arrival gap under a CONTINUOUS
	// feed. ffmpeg buffers MP3 output to a pipe and flushes in bursts, so
	// even with no source gap the byte stream arrives in chunks separated by
	// a non-trivial interval. We capture that intrinsic cadence so the spike
	// asserts the SOURCE GAP does not make delivery materially worse — i.e.
	// silence injection truly substitutes for the missing PCM. ---
	feed(400*time.Millisecond, 50*time.Millisecond) // warm up
	maxGapNs.Store(0)
	trackingGaps.Store(true)
	feed(900*time.Millisecond, 50*time.Millisecond) // continuous feed window
	trackingGaps.Store(false)
	baselineMaxGap := time.Duration(maxGapNs.Load())

	beforeGap := total.Load()

	// --- Phase 2: SOURCE GAP. Stop feeding PCM entirely for 500ms — well
	// over the 300ms spec gap and the 150ms silence threshold, so the
	// silence injector alone keeps ffmpeg fed. Track max inter-arrival gap
	// across the gap AND a little past it (to catch a stall at the
	// gap->resume boundary). ---
	const gap = 500 * time.Millisecond
	maxGapNs.Store(0)
	trackingGaps.Store(true)
	time.Sleep(gap)
	afterGap := total.Load()
	time.Sleep(150 * time.Millisecond) // include the resume boundary
	trackingGaps.Store(false)
	gapMaxGap := time.Duration(maxGapNs.Load())

	// Phase 3: resume real audio; confirm it continues.
	feed(300*time.Millisecond, 50*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	final := total.Load()

	gapGrowth := afterGap - beforeGap
	// 192 kbps MP3 = 24000 B/s; a continuous 500ms window yields ~12000 B.
	// Lower bound absorbs the ffmpeg output-buffer boundary at the sampling
	// instant; the point is that a SUBSTANTIAL amount flows, proving silence
	// reached ffmpeg (not ~0, which would mean a true stall).
	const wantMinGapBytes = 4000
	// Absolute ceiling: a listener's mpv runs --cache-secs=2 (per the plan),
	// so any stall must be far under 2s. 800ms is ~2.5x under the cache and
	// safely above ffmpeg's measured intrinsic ~250-600ms pipe-flush cadence.
	const absMaxStall = 800 * time.Millisecond
	// Relative gate: the source gap must not degrade delivery cadence beyond
	// a small multiple of the no-gap baseline (proves silence == substitute
	// for PCM, not merely "eventually some bytes").
	relCeiling := baselineMaxGap*2 + 100*time.Millisecond

	t.Logf("SPIKE RESULT: baseline max inter-arrival gap (continuous feed, ffmpeg's intrinsic pipe-flush cadence) = %v; during/after the %v SOURCE GAP max gap = %v; %d B of MP3 flowed across the source gap from injected silence; post-resume total=%d B",
		baselineMaxGap, gap, gapMaxGap, gapGrowth, final)

	if gapGrowth < wantMinGapBytes {
		t.Fatalf("FAIL: only %d B of MP3 flowed during the %v source gap (want >=%d) — Go-side silence injection did NOT keep ffmpeg fed; invoke Fallback 1 (ffmpeg-owned gap fill: aresample=async=1 / apad / -re)",
			gapGrowth, gap, wantMinGapBytes)
	}
	if gapMaxGap > absMaxStall {
		t.Fatalf("FAIL: MP3 byte stream stalled for %v during the source gap (> %v absolute ceiling, listener mpv cache is 2s) — invoke Fallback 1",
			gapMaxGap, absMaxStall)
	}
	if gapMaxGap > relCeiling {
		t.Fatalf("FAIL: source-gap max inter-arrival gap %v exceeds %v (2x the %v no-gap baseline + slack) — silence injection did not adequately substitute for the missing PCM; investigate / invoke Fallback 1",
			gapMaxGap, relCeiling, baselineMaxGap)
	}
	if final <= afterGap {
		t.Fatalf("FAIL: stream did not resume after the gap (afterGap=%d final=%d)", afterGap, final)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func looksLikeMP3(b []byte) bool {
	if len(b) < 2 {
		return false
	}
	if b[0] == 'I' && b[1] == 'D' { // ID3 tag
		return true
	}
	// MP3 frame sync: 11 set bits (0xFF Ex/Fx).
	return b[0] == 0xFF && (b[1]&0xE0) == 0xE0
}

func waitForAtLeast(t *testing.T, v *atomic.Int64, want int64, d time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if v.Load() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: value %d did not reach %d within %v", what, v.Load(), want, d)
}

func waitForGrowth(t *testing.T, v *atomic.Int64, base int64, d time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if v.Load() > base {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: value %d did not grow past %d within %v", what, v.Load(), base, d)
}
