package broadcast

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"
)

// blockingReader yields one chunk per receive on gate, letting tests drive the
// pump deterministically (no sleeps).
type blockingReader struct {
	gate  chan []byte
	doneR chan struct{}
}

func newBlockingReader() *blockingReader {
	return &blockingReader{gate: make(chan []byte), doneR: make(chan struct{})}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	select {
	case c, ok := <-r.gate:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, c), nil
	case <-r.doneR:
		return 0, io.EOF
	}
}

func (r *blockingReader) push(b []byte) { r.gate <- b }
func (r *blockingReader) eof()          { close(r.gate) }

// collect drains a listener channel into a buffer until closed signals.
func collectN(l *listener, n int, timeout time.Duration) ([]byte, bool) {
	var buf bytes.Buffer
	deadline := time.After(timeout)
	for buf.Len() < n {
		select {
		case c := <-l.ch:
			buf.Write(c)
		case <-deadline:
			return buf.Bytes(), false
		}
	}
	return buf.Bytes(), true
}

// TestMultipleListenersSameBytes: concurrent listeners receive identical bytes.
func TestMultipleListenersSameBytes(t *testing.T) {
	b := New(WithChunkBuffer(128))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	const nL = 4
	ls := make([]*listener, nL)
	for i := range ls {
		l, _ := b.add()
		ls[i] = l
	}

	want := []byte("ABCDEFGHIJ")
	go func() {
		for _, c := range want {
			r.push([]byte{c})
		}
		r.eof()
	}()

	for i, l := range ls {
		got, ok := collectN(l, len(want), 2*time.Second)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("listener %d got %q (ok=%v), want %q", i, got, ok, want)
		}
	}
}

// TestStuckListenerDroppedDoesNotStallOthersOrPump is the drop-on-full proof:
// one listener never drains its channel; the pump must keep progressing and a
// healthy listener must still receive every byte. Drops must be recorded.
func TestStuckListenerDroppedDoesNotStallOthersOrPump(t *testing.T) {
	const (
		total = 200
		bufN  = 4 // tiny per-listener buffer
	)
	b := New(WithChunkBuffer(bufN))
	r := newBlockingReader()
	pumpErr := make(chan error, 1)
	go func() { pumpErr <- b.Pump(r) }()

	stuck, _ := b.add()   // NEVER drained -> overflows after bufN, gets dropped
	healthy, _ := b.add() // drained in lockstep -> never overflows

	// Lockstep: push one chunk, then synchronously consume it from the
	// healthy listener before pushing the next. Deterministic: the healthy
	// listener never has >1 chunk queued so it must receive ALL bytes; the
	// stuck listener's buffer fills at bufN and the pump's non-blocking send
	// drops every subsequent chunk for it only. If the pump were blocked by
	// the stuck listener, the r.gate send would deadlock and time out.
	healthyBuf := &bytes.Buffer{}
	for i := 0; i < total; i++ {
		select {
		case r.gate <- []byte{byte('a' + i%26)}:
		case <-time.After(3 * time.Second):
			t.Fatalf("pump stalled at chunk %d — a stuck listener blocked it", i)
		}
		select {
		case c := <-healthy.ch:
			healthyBuf.Write(c)
		case <-time.After(3 * time.Second):
			t.Fatalf("healthy listener did not receive chunk %d", i)
		}
	}
	r.eof()

	if healthyBuf.Len() != total {
		t.Fatalf("healthy listener got %d bytes, want %d (a stuck peer must not cost it data)", healthyBuf.Len(), total)
	}
	select {
	case err := <-pumpErr:
		if err != nil {
			t.Fatalf("pump err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not return after EOF")
	}
	pumped, dropped := b.Stats()
	if pumped != total {
		t.Fatalf("pumped = %d, want %d", pumped, total)
	}
	wantDrops := uint64(total - bufN) // everything past the stuck buffer
	if dropped != wantDrops {
		t.Fatalf("dropped = %d, want exactly %d (total-bufN for the stuck listener)", dropped, wantDrops)
	}
	t.Logf("drop-on-full proof: pumped=%d, healthy received ALL %d, stuck listener dropped exactly %d (=total-buf), pump never stalled",
		pumped, total, dropped)
	_ = stuck
}

// TestMidStreamJoinReceivesSubsequentBytes: a listener that joins after some
// bytes were pumped still receives everything sent after it joined.
func TestMidStreamJoinReceivesSubsequentBytes(t *testing.T) {
	b := New(WithChunkBuffer(64))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	early, _ := b.add()
	r.push([]byte("111"))
	if got, ok := collectN(early, 3, time.Second); !ok || string(got) != "111" {
		t.Fatalf("early listener got %q ok=%v", got, ok)
	}

	// Join mid-stream.
	late, _ := b.add()
	r.push([]byte("222"))
	r.eof()

	if got, ok := collectN(late, 3, 2*time.Second); !ok || string(got) != "222" {
		t.Fatalf("late joiner got %q ok=%v, want 222", got, ok)
	}
}

// TestPrebufferReplayedToJoiner: with a prebuffer, a mid-stream joiner gets
// the recent chunks replayed (bounded skew, faster audio start).
func TestPrebufferReplayedToJoiner(t *testing.T) {
	b := New(WithChunkBuffer(64), WithPrebuffer(3))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	first, _ := b.add()
	for _, s := range []string{"AA", "BB", "CC", "DD"} {
		r.push([]byte(s))
	}
	if _, ok := collectN(first, 8, 2*time.Second); !ok {
		t.Fatal("first listener did not receive all 8 bytes")
	}

	// New joiner: add() returns the prebuffered recent chunks (last 3).
	_, pre := b.add()
	var got bytes.Buffer
	for _, c := range pre {
		got.Write(c)
	}
	if got.String() != "BBCCDD" {
		t.Fatalf("prebuffer replay = %q, want BBCCDD (last 3 of 4)", got.String())
	}
	r.eof()
}

// TestDeregisterOnContextCancel: the HTTP handler exits and the listener is
// removed when the request context is cancelled.
func TestDeregisterOnContextCancel(t *testing.T) {
	b := New(WithChunkBuffer(8))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	srv := httptest.NewServer(http.HandlerFunc(b.ServeHTTP))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("Content-Type = %q, want audio/mpeg", ct)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatal("Content-Length must be absent for a live stream")
	}

	// Wait until the listener is registered.
	waitFor(t, 2*time.Second, func() bool { return b.ListenerCount() == 1 })

	cancel()
	_ = resp.Body.Close()

	waitFor(t, 2*time.Second, func() bool { return b.ListenerCount() == 0 })
}

// TestHTTPEndToEnd: bytes pumped reach an HTTP client over httptest.
func TestHTTPEndToEnd(t *testing.T) {
	b := New(WithChunkBuffer(64))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	srv := httptest.NewServer(http.HandlerFunc(b.ServeHTTP))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	waitFor(t, 2*time.Second, func() bool { return b.ListenerCount() == 1 })

	payload := []byte("MP3-LIKE-PAYLOAD-0123456789")
	go func() {
		r.push(payload)
	}()

	got := make([]byte, len(payload))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("HTTP body = %q, want %q", got, payload)
	}
}

// TestNoGoroutineLeakAfterDisconnect: after listeners disconnect and the pump
// stops, no broadcaster goroutines remain (each handler returns).
func TestNoGoroutineLeakAfterDisconnect(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 8; i++ {
		b := New(WithChunkBuffer(16))
		r := newBlockingReader()
		pumpDone := make(chan struct{})
		go func() { _ = b.Pump(r); close(pumpDone) }()

		srv := httptest.NewServer(http.HandlerFunc(b.ServeHTTP))
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		waitFor(t, 2*time.Second, func() bool { return b.ListenerCount() == 1 })
		cancel()
		_ = resp.Body.Close()
		r.eof()
		<-pumpDone
		srv.Close()
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if n := runtime.NumGoroutine(); n <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: before=%d after=%d", before, runtime.NumGoroutine())
}

// TestCloseIdempotent: Close can be called repeatedly.
func TestCloseIdempotent(t *testing.T) {
	b := New()
	b.Close()
	b.Close()
	select {
	case <-b.Done():
	default:
		t.Fatal("Done() not closed after Close()")
	}
	if l, _ := b.add(); l != nil {
		t.Fatal("add() must return nil after Close()")
	}
}

// TestConcurrentListenersRace exercises many listeners joining/leaving while
// the pump runs, for the -race detector.
func TestConcurrentListenersRace(t *testing.T) {
	b := New(WithChunkBuffer(8), WithPrebuffer(2))
	r := newBlockingReader()
	go func() { _ = b.Pump(r) }()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			l, _ := b.add()
			if l == nil {
				return
			}
			for j := 0; j < 5; j++ {
				select {
				case <-l.ch:
				case <-l.closed:
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
			b.remove(l)
		}(i)
	}
	feeder := make(chan struct{})
	go func() {
		defer close(feeder)
		for i := 0; i < 100; i++ {
			r.gate <- []byte(fmt.Sprintf("c%02d", i%100))
		}
		r.eof()
	}()
	wg.Wait()
	<-feeder
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}
