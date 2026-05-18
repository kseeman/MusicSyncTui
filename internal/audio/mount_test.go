package audio

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/audio/encoder"
)

// TestMountInfoUnknownRoom: a room that was never started has no mount.
func TestMountInfoUnknownRoom(t *testing.T) {
	c, _ := newController(t, &toneLauncher{available: true})
	info, ok := c.MountInfo("nope")
	if ok {
		t.Fatalf("MountInfo for unknown room: ok=true, want false (info=%+v)", info)
	}
	if info.Active || info.MountURL != "" {
		t.Fatalf("unknown-room MountInfo = %+v, want inactive/empty", info)
	}
	if info.RoomID != "nope" {
		t.Fatalf("RoomID = %q, want echoed %q", info.RoomID, "nope")
	}
}

// TestMountInfoActiveRoom: a started room reports its public mount URL.
func TestMountInfoActiveRoom(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required to start a room")
	}
	c, _ := newController(t, &toneLauncher{available: true})
	if _, err := c.StartRoom("abc"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	defer c.StopRoom("abc")

	info, ok := c.MountInfo("abc")
	if !ok {
		t.Fatal("MountInfo for active room: ok=false, want true")
	}
	want := "http://music.test:8000/room/abc.mp3"
	if !info.Active || info.MountURL != want {
		t.Fatalf("active MountInfo = %+v, want active w/ MountURL %q", info, want)
	}

	// After StopRoom the projection flips back to inactive.
	if err := c.StopRoom("abc"); err != nil {
		t.Fatalf("StopRoom: %v", err)
	}
	if _, ok := c.MountInfo("abc"); ok {
		t.Fatal("MountInfo after StopRoom: ok=true, want false")
	}
}

// TestMountHandlerRouting exercises the read-only HTTP discovery endpoint:
// unknown room -> 404 + JSON{active:false}; active room -> 200 + JSON{mountURL};
// malformed path -> plain 404; non-GET -> 405; HEAD allowed (no body).
func TestMountHandlerRouting(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required to start a room")
	}
	c, mux := newController(t, &toneLauncher{available: true})
	mux.Handle(MountAPIPattern, c.MountHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	get := func(method, path string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		buf := make([]byte, 4096)
		n, _ := resp.Body.Read(buf)
		return resp, buf[:n]
	}

	// Unknown room: 404 WITH a JSON body whose active=false (the client polls
	// on this — it must be distinguishable from a routing 404 by the body).
	resp, body := get(http.MethodGet, "/rooms/ghost/mount")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown room status = %d, want 404", resp.StatusCode)
	}
	var mi MountInfo
	if err := json.Unmarshal(body, &mi); err != nil {
		t.Fatalf("unknown-room body not JSON (%q): %v", body, err)
	}
	if mi.Active || mi.RoomID != "ghost" {
		t.Fatalf("unknown-room JSON = %+v, want {RoomID:ghost Active:false}", mi)
	}

	// Active room: 200 + mountURL.
	if _, err := c.StartRoom("live"); err != nil {
		t.Fatalf("StartRoom: %v", err)
	}
	defer c.StopRoom("live")
	resp, body = get(http.MethodGet, "/rooms/live/mount")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("active room status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	mi = MountInfo{}
	if err := json.Unmarshal(body, &mi); err != nil {
		t.Fatalf("active body not JSON (%q): %v", body, err)
	}
	if !mi.Active || mi.MountURL != "http://music.test:8000/room/live.mp3" {
		t.Fatalf("active JSON = %+v, want active w/ live mount", mi)
	}

	// HEAD is allowed and returns no body.
	resp, body = get(http.MethodHead, "/rooms/live/mount")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("HEAD returned a body %q, want none", body)
	}

	// Malformed paths -> plain routing 404 (no JSON body).
	for _, p := range []string{"/rooms/", "/rooms/abc", "/rooms/a/b/mount", "/rooms/x/mountx"} {
		resp, _ := get(http.MethodGet, p)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", p, resp.StatusCode)
		}
	}

	// Non-GET/HEAD -> 405.
	resp, _ = get(http.MethodPost, "/rooms/live/mount")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}
	if a := resp.Header.Get("Allow"); a == "" {
		t.Fatal("405 response missing Allow header")
	}
}

// TestRoomIDFromMountAPIPath unit-tests the pure path parser.
func TestRoomIDFromMountAPIPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/rooms/abc/mount", "abc"},
		{"/rooms/ABC123/mount", "ABC123"},
		{"/rooms//mount", ""},
		{"/rooms/abc", ""},
		{"/rooms/abc/", ""},
		{"/rooms/a/b/mount", ""},
		{"/rooms/abc/mountx", ""},
		{"/room/abc.mp3", ""},
		{"/rooms/", ""},
		{"", ""},
		{"/rooms/x/mount/extra", ""},
	}
	for _, tc := range cases {
		if got := roomIDFromMountAPIPath(tc.in); got != tc.want {
			t.Errorf("roomIDFromMountAPIPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestMountInfoConcurrentWithStartStop: the projection is read-safe while room
// actors mutate the rooms map (StartRoom/StopRoom). -race proves it.
func TestMountInfoConcurrentWithStartStop(t *testing.T) {
	if !encoder.FFmpegAvailable() {
		t.Skip("ffmpeg required")
	}
	c, _ := newController(t, &toneLauncher{available: true})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_, _ = c.StartRoom("r")
			time.Sleep(time.Millisecond)
			_ = c.StopRoom("r")
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-done:
			return
		case <-deadline:
			t.Fatal("timeout")
		default:
			_, _ = c.MountInfo("r")
		}
	}
}
