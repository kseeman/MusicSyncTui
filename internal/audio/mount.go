package audio

import (
	"encoding/json"
	"net/http"
	"strings"
)

// MountInfo is the read-only projection of a room's audio-mount state that the
// Controller already owns. It is what the unauthenticated discovery endpoint
// returns so the local `musicsync` client wrapper can learn (and follow
// changes to) a room's listener URL WITHOUT scraping the SSH TUI.
//
// This is deliberately a thin read-only view: no room/business logic lives
// here. The Controller is the single source of truth for "what is the mount
// URL for this room"; this just exposes the value it computed at StartRoom.
type MountInfo struct {
	// RoomID echoes the requested room code.
	RoomID string `json:"roomID"`
	// Active is true when the room's audio pipeline is running and the mount
	// is being served. When false the client should keep polling (the host
	// may not have started a track yet, or mpv is absent server-side).
	Active bool `json:"active"`
	// MountURL is the listener-facing HTTP MP3 URL (empty when !Active).
	MountURL string `json:"mountURL,omitempty"`
}

// MountInfo returns the current mount projection for roomID. ok is false when
// the room has no active audio pipeline (never started, mpv absent so
// StartRoom failed, or already torn down) — the contract the discovery
// endpoint and the client poller rely on.
//
// Safe for concurrent use (it only reads the rooms map under the same lock the
// rest of the Controller uses); callable from the HTTP server goroutine while
// room actors call StartRoom/StopRoom.
func (c *Controller) MountInfo(roomID string) (MountInfo, bool) {
	c.mu.Lock()
	rp := c.rooms[roomID]
	c.mu.Unlock()
	if rp == nil {
		return MountInfo{RoomID: roomID, Active: false}, false
	}
	return MountInfo{
		RoomID:   roomID,
		Active:   true,
		MountURL: c.cfg.PublicHostBase + rp.path,
	}, true
}

// mountAPIPrefix is the path prefix of the discovery endpoint:
// GET /rooms/<code>/mount
const mountAPIPrefix = "/rooms/"

// roomIDFromMountAPIPath extracts "<code>" from "/rooms/<code>/mount", or ""
// if the path does not match that exact shape. The code itself may not contain
// a '/' (room codes are short opaque tokens), so a single segment is required.
func roomIDFromMountAPIPath(p string) string {
	if !strings.HasPrefix(p, mountAPIPrefix) {
		return ""
	}
	rest := strings.TrimPrefix(p, mountAPIPrefix)
	const suffix = "/mount"
	if !strings.HasSuffix(rest, suffix) {
		return ""
	}
	code := strings.TrimSuffix(rest, suffix)
	if code == "" || strings.Contains(code, "/") {
		return ""
	}
	return code
}

// MountHandler returns the read-only, unauthenticated discovery handler. It is
// registered by the composition root on the SAME audio HTTP mux that already
// serves /room/<id>.mp3, so it reuses the audio server's lifecycle and adds no
// new listener. It is intentionally minimal:
//
//	GET /rooms/<code>/mount
//	  200 {"roomID":"<code>","active":true,"mountURL":"http://host:port/room/<code>.mp3"}
//	  404 {"roomID":"<code>","active":false}        room not active (keep polling)
//	  404 (plain)                                    path does not match the route
//	  405                                            non-GET method
//
// "Unknown room" is represented as HTTP 404 WITH a JSON body whose active=false
// — distinguishable from a routing 404 by the presence of the JSON body — so a
// polling client can treat "room not yet active" identically to "room active"
// (just keep polling) without special-casing transport errors.
func (c *Controller) MountHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		code := roomIDFromMountAPIPath(r.URL.Path)
		if code == "" {
			http.NotFound(w, r)
			return
		}
		info, ok := c.MountInfo(code)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if !ok {
			// Room not active yet (or mpv absent server-side): a real,
			// well-formed answer the client polls on — NOT an error.
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(info)
	})
}

// MountAPIPattern is the ServeMux pattern the composition root registers the
// discovery handler under. Exported so the wiring site and tests agree on the
// single source of truth for the route.
const MountAPIPattern = mountAPIPrefix
