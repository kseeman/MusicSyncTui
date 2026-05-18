package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/mpvipc"
)

// fakeMPVServer is an in-test unix-socket server speaking enough of mpv's
// line-delimited JSON IPC to exercise the LOCAL-mpv driver end-to-end through
// the REAL mpvipc client (the same fake-mpv-socket pattern internal/audio/mpvipc
// uses; mpv is intentionally absent in this environment). It records loadfile
// commands so tests can assert retargeting.
type fakeMPVServer struct {
	t    *testing.T
	ln   net.Listener
	path string

	wg        sync.WaitGroup
	closeOnce sync.Once

	mu    sync.Mutex
	loads []string // "<url>|<mode>" for each loadfile seen
	conns []net.Conn
}

func newFakeMPVServer(t *testing.T) *fakeMPVServer {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "m.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	f := &fakeMPVServer{t: t, ln: ln, path: path}
	f.wg.Add(1)
	go f.acceptLoop()
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMPVServer) acceptLoop() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()
		f.wg.Add(1)
		go f.serve(conn)
	}
}

func (f *fakeMPVServer) serve(conn net.Conn) {
	defer f.wg.Done()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var req struct {
			Command   []any  `json:"command"`
			RequestID uint64 `json:"request_id"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if len(req.Command) >= 3 {
			if name, _ := req.Command[0].(string); name == "loadfile" {
				url, _ := req.Command[1].(string)
				mode, _ := req.Command[2].(string)
				f.mu.Lock()
				f.loads = append(f.loads, url+"|"+mode)
				f.mu.Unlock()
			}
		}
		b, _ := json.Marshal(map[string]any{
			"error": "success", "data": nil, "request_id": req.RequestID,
		})
		b = append(b, '\n')
		_, _ = conn.Write(b)
	}
}

func (f *fakeMPVServer) seenLoads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.loads...)
}

func (f *fakeMPVServer) Close() {
	f.closeOnce.Do(func() {
		_ = f.ln.Close()
		f.mu.Lock()
		conns := append([]net.Conn(nil), f.conns...)
		f.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
		f.wg.Wait()
		_ = os.Remove(f.path)
	})
}

// fakeProc is an MPVProcess that hands out the fake server's socket path.
type fakeProc struct {
	sock    string
	stopped flag
}

type flag struct {
	mu sync.Mutex
	b  bool
}

func (a *flag) set()      { a.mu.Lock(); a.b = true; a.mu.Unlock() }
func (a *flag) get() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.b }

func (p *fakeProc) IPCSocket() string { return p.sock }
func (p *fakeProc) Stop() error       { p.stopped.set(); return nil }

// fakeLauncher launches the fakeProc pointed at a fake mpv server.
type fakeLauncher struct {
	available bool
	sock      string
	proc      *fakeProc
}

func (l *fakeLauncher) Available() bool { return l.available }
func (l *fakeLauncher) Launch(_ context.Context, _ string) (MPVProcess, error) {
	l.proc = &fakeProc{sock: l.sock}
	return l.proc, nil
}

// TestLocalPlayerLoadAndRetarget: NewLocalPlayer dials the (fake) mpv socket
// via the REAL mpvipc client, and Retarget issues `loadfile <url> replace`,
// including a fresh load on a room/track change.
func TestLocalPlayerLoadAndRetarget(t *testing.T) {
	fs := newFakeMPVServer(t)
	l := &fakeLauncher{available: true, sock: fs.path}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lp, err := NewLocalPlayer(ctx, l, t.TempDir(), withDialer(func(c context.Context, sock string) (mpvConn, error) {
		return mpvipc.Dial(c, sock)
	}))
	if err != nil {
		t.Fatalf("NewLocalPlayer: %v", err)
	}
	defer lp.Close()

	if err := lp.Retarget(ctx, "http://host/room/a.mp3"); err != nil {
		t.Fatalf("Retarget a: %v", err)
	}
	if err := lp.Retarget(ctx, "http://host/room/b.mp3"); err != nil {
		t.Fatalf("Retarget b: %v", err)
	}
	// Same URL again => no-op (no extra loadfile).
	if err := lp.Retarget(ctx, "http://host/room/b.mp3"); err != nil {
		t.Fatalf("Retarget b dup: %v", err)
	}

	want := []string{
		"http://host/room/a.mp3|replace",
		"http://host/room/b.mp3|replace",
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if loads := fs.seenLoads(); len(loads) == len(want) {
			for i := range want {
				if loads[i] != want[i] {
					t.Fatalf("load[%d] = %q, want %q", i, loads[i], want[i])
				}
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("loadfile commands = %v, want %v (dedupe of repeat URL)", fs.seenLoads(), want)
}

// TestLocalPlayerMPVAbsent: an unavailable launcher yields ErrMPVNotFound with
// NO panic — the wrapper degrades on this.
func TestLocalPlayerMPVAbsent(t *testing.T) {
	_, err := NewLocalPlayer(context.Background(), &fakeLauncher{available: false}, t.TempDir())
	if !errors.Is(err, ErrMPVNotFound) {
		t.Fatalf("err = %v, want ErrMPVNotFound", err)
	}
}

// TestLocalPlayerCloseLeakFree: Close stops the process, closes the IPC client
// and is idempotent.
func TestLocalPlayerCloseLeakFree(t *testing.T) {
	fs := newFakeMPVServer(t)
	l := &fakeLauncher{available: true, sock: fs.path}
	lp, err := NewLocalPlayer(context.Background(), l, t.TempDir(),
		withDialer(func(c context.Context, sock string) (mpvConn, error) {
			return mpvipc.Dial(c, sock)
		}))
	if err != nil {
		t.Fatalf("NewLocalPlayer: %v", err)
	}
	if err := lp.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := lp.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
	if !l.proc.stopped.get() {
		t.Fatal("mpv process not stopped on Close")
	}
	// Retarget after Close must error, not panic.
	if err := lp.Retarget(context.Background(), "http://x"); err == nil {
		t.Fatal("Retarget after Close: want error")
	}
}

// TestRealLauncherUnavailableHere documents/asserts the dev environment: mpv
// is ABSENT, so the real launcher reports unavailable (the wrapper then prints
// guidance and runs the TUI without local audio).
func TestRealLauncherUnavailableHere(t *testing.T) {
	if (realMPVLauncher{}).Available() {
		t.Skip("mpv present: the absence path is exercised only where mpv is missing")
	}
	_, err := NewLocalPlayer(context.Background(), realMPVLauncher{}, t.TempDir())
	if !errors.Is(err, ErrMPVNotFound) {
		t.Fatalf("real launcher w/o mpv: err = %v, want ErrMPVNotFound", err)
	}
}
