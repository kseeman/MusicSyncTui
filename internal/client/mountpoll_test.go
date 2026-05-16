package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// mountServer is a controllable httptest backend mimicking the audio mount
// endpoint contract: 200+JSON{active} when set, 404+JSON{active:false} when
// not, configurable hard failures.
type mountServer struct {
	srv     *httptest.Server
	mu      atomic.Value // string mountURL ("" => not active)
	status  atomic.Int32 // override status (0 => normal)
	hits    atomic.Int64
	garbage atomic.Bool // emit non-JSON body
}

func newMountServer(t *testing.T) *mountServer {
	t.Helper()
	ms := &mountServer{}
	ms.mu.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("/rooms/", func(w http.ResponseWriter, r *http.Request) {
		ms.hits.Add(1)
		if s := ms.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		url, _ := ms.mu.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		if ms.garbage.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not json <<<"))
			return
		}
		if url == "" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(mountResponse{RoomID: "r", Active: false})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(mountResponse{RoomID: "r", Active: true, MountURL: url})
	})
	ms.srv = httptest.NewServer(mux)
	t.Cleanup(ms.srv.Close)
	return ms
}

func (ms *mountServer) setMount(u string) { ms.mu.Store(u) }

func newTestPoller(ms *mountServer) *MountPoller {
	return &MountPoller{
		BaseURL:  ms.srv.URL,
		RoomCode: "r",
		Interval: 20 * time.Millisecond, // clamped up to 2s by Run; see below
		Client:   ms.srv.Client(),
	}
}

// recvWithin fails the test if no MountUpdate arrives within d.
func recvWithin(t *testing.T, ch <-chan MountUpdate, d time.Duration, why string) MountUpdate {
	t.Helper()
	select {
	case u := <-ch:
		return u
	case <-time.After(d):
		t.Fatalf("timeout waiting for %s", why)
		return MountUpdate{}
	}
}

func mustNotRecv(t *testing.T, ch <-chan MountUpdate, d time.Duration, why string) {
	t.Helper()
	select {
	case u := <-ch:
		t.Fatalf("unexpected MountUpdate %v (%s)", u, why)
	case <-time.After(d):
	}
}

// TestPollerMountAppears: poller emits once the room becomes active.
func TestPollerMountAppears(t *testing.T) {
	ms := newMountServer(t)
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond // smallest accepted interval

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 4)
	errs := make(chan error, 4)
	done := make(chan struct{})
	go func() { _ = p.Run(ctx, out, errs); close(done) }()

	// Initially inactive: no update for a bit.
	mustNotRecv(t, out, 350*time.Millisecond, "no update while room inactive")

	ms.setMount("http://host:8000/room/r.mp3")
	u := recvWithin(t, out, 2*time.Second, "mount appearance")
	if u.URL != "http://host:8000/room/r.mp3" {
		t.Fatalf("URL = %q, want the active mount", u.URL)
	}

	cancel()
	<-done
}

// TestPollerDedupesUnchanged: a stable URL emits exactly once.
func TestPollerDedupesUnchanged(t *testing.T) {
	ms := newMountServer(t)
	ms.setMount("http://host/room/r.mp3")
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 8)
	go func() { _ = p.Run(ctx, out, nil) }()

	_ = recvWithin(t, out, 2*time.Second, "first emit")
	mustNotRecv(t, out, 800*time.Millisecond, "no re-emit for unchanged URL")
}

// TestPollerRetargetOnChange: a changed mount URL (room/track repoint) emits a
// new update.
func TestPollerRetargetOnChange(t *testing.T) {
	ms := newMountServer(t)
	ms.setMount("http://host/room/a.mp3")
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 8)
	go func() { _ = p.Run(ctx, out, nil) }()

	if u := recvWithin(t, out, 2*time.Second, "first mount"); u.URL != "http://host/room/a.mp3" {
		t.Fatalf("got %q", u.URL)
	}
	ms.setMount("http://host/room/b.mp3")
	if u := recvWithin(t, out, 2*time.Second, "retarget"); u.URL != "http://host/room/b.mp3" {
		t.Fatalf("retarget URL = %q, want b", u.URL)
	}
}

// TestPoller404ThenAppears: a 404 (room not active) is NOT fatal; once the
// room appears the poller emits.
func TestPoller404ThenAppears(t *testing.T) {
	ms := newMountServer(t)
	ms.status.Store(http.StatusNotFound) // hard 404, no JSON body
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 4)
	errs := make(chan error, 8)
	go func() { _ = p.Run(ctx, out, errs) }()

	mustNotRecv(t, out, 500*time.Millisecond, "no update on bare 404")
	// A bare 404 must NOT be reported as an error (it is the not-active steady
	// state).
	select {
	case e := <-errs:
		t.Fatalf("bare 404 surfaced as error: %v", e)
	default:
	}

	ms.status.Store(0)
	ms.setMount("http://host/room/r.mp3")
	if u := recvWithin(t, out, 2*time.Second, "appears after 404"); u.URL == "" {
		t.Fatal("empty URL after appearance")
	}
}

// TestPollerServerError: a 500 is surfaced on errs but is non-fatal; recovery
// still emits.
func TestPollerServerError(t *testing.T) {
	ms := newMountServer(t)
	ms.status.Store(http.StatusInternalServerError)
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 4)
	errs := make(chan error, 16)
	go func() { _ = p.Run(ctx, out, errs) }()

	select {
	case e := <-errs:
		if e == nil {
			t.Fatal("nil error on 500")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("500 not surfaced on errs channel")
	}

	ms.status.Store(0)
	ms.setMount("http://host/room/r.mp3")
	if u := recvWithin(t, out, 2*time.Second, "recovery after 500"); u.URL == "" {
		t.Fatal("no recovery emit after server error cleared")
	}
}

// TestPollerGarbageBody: a 200 with a non-JSON body is a protocol error,
// surfaced and non-fatal.
func TestPollerGarbageBody(t *testing.T) {
	ms := newMountServer(t)
	ms.garbage.Store(true)
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 4)
	errs := make(chan error, 16)
	go func() { _ = p.Run(ctx, out, errs) }()

	select {
	case e := <-errs:
		if e == nil {
			t.Fatal("nil error on garbage body")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("garbage body not surfaced")
	}
}

// TestPollerContextCancel: Run returns promptly on ctx cancel and leaks no
// goroutine (it returns => the only goroutine ends).
func TestPollerContextCancel(t *testing.T) {
	ms := newMountServer(t)
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan MountUpdate)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, out, nil) }()

	cancel()
	select {
	case err := <-done:
		if err == nil || err != context.Canceled {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return on ctx cancel")
	}
}

// TestPollerValidation: missing BaseURL/RoomCode are config errors.
func TestPollerValidation(t *testing.T) {
	if err := (&MountPoller{RoomCode: "r"}).Run(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error for missing BaseURL")
	}
	if err := (&MountPoller{BaseURL: "http://x"}).Run(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error for missing RoomCode")
	}
}

// TestPollerInactiveJSON404: the documented 404+JSON{active:false} contract is
// treated as "keep polling", not an error.
func TestPollerInactiveJSON404(t *testing.T) {
	ms := newMountServer(t) // default: "" => 404 + JSON{active:false}
	p := newTestPoller(ms)
	p.Interval = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan MountUpdate, 2)
	errs := make(chan error, 4)
	go func() { _ = p.Run(ctx, out, errs) }()

	mustNotRecv(t, out, 600*time.Millisecond, "no update while inactive JSON 404")
	select {
	case e := <-errs:
		t.Fatalf("inactive JSON 404 surfaced as error: %v", e)
	default:
	}
}
