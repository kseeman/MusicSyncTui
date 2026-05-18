package encoder

import (
	"context"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// The FIFO kernel pipe buffer sits between mpv and ffmpeg, so its size adds
// in full to play/pause response latency. Start must shrink it from the OS
// default (~64KiB) and honor/clamp the configured size.
func TestFIFOPipeSizeShrunkAndClamped(t *testing.T) {
	const osDefault = 64 * 1024
	pg := os.Getpagesize()

	effective := func(t *testing.T, cfg Config) (int, *Encoder) {
		t.Helper()
		cfg.Dir = t.TempDir()
		cfg.RoomID = "pipe"
		cfg.ArgvFunc = fifoCopyArgv
		e, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := e.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		// Cross-check the recorded size against the live fd WITHOUT
		// poisoning the *os.File (use SyscallConn, never .Fd()).
		rc, cerr := e.fifoW.SyscallConn()
		if cerr != nil {
			t.Fatalf("SyscallConn: %v", cerr)
		}
		var live int
		if err := rc.Control(func(fd uintptr) {
			live, _ = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
		}); err != nil {
			t.Fatalf("rc.Control: %v", err)
		}
		if e.pipeBytes != live {
			t.Fatalf("recorded pipeBytes=%d != live pipe size=%d", e.pipeBytes, live)
		}
		return live, e
	}

	t.Run("default shrinks below OS default", func(t *testing.T) {
		sz, e := effective(t, Config{})
		defer e.Close()
		if sz >= osDefault {
			t.Fatalf("default FIFO pipe size = %d, want < %d (latency not reduced)", sz, osDefault)
		}
		if sz < pg {
			t.Fatalf("pipe size %d below page size %d", sz, pg)
		}
		// Kernel rounds up to a power-of-two/page multiple; 16KiB request
		// should land in (page, 32KiB].
		if sz > 32*1024 {
			t.Fatalf("default pipe size %d larger than expected for a 16KiB request", sz)
		}
	})

	t.Run("custom honored", func(t *testing.T) {
		sz, e := effective(t, Config{FIFOPipeBytes: 8 * 1024})
		defer e.Close()
		if sz < pg || sz > 16*1024 {
			t.Fatalf("custom 8KiB request -> %d, want within [page, 16KiB]", sz)
		}
	})

	t.Run("tiny value clamped to >= page size", func(t *testing.T) {
		sz, e := effective(t, Config{FIFOPipeBytes: 1})
		defer e.Close()
		if sz < pg {
			t.Fatalf("tiny request not clamped: pipe size %d < page %d", sz, pg)
		}
		if sz >= osDefault {
			t.Fatalf("tiny request should still be small, got %d", sz)
		}
	})
}
