// Package coretest provides test doubles for internal/core. It lives in its
// own package (not core) so production builds never link the fakes, and so
// both the core's external tests and the M4 TUI work can build against a
// FakeAudioController without an internal/audio dependency.
package coretest

import (
	"sync"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// Call is one recorded AudioController invocation. Method is the method name;
// the remaining fields hold whichever arguments that method carried.
type Call struct {
	Method string
	RoomID string
	URL    string
	Paused bool
	Dur    time.Duration
}

// FakeAudioController is an in-memory core.AudioController that records every
// call for assertions and lets a test drive the position callback (to
// exercise the clock re-anchoring path). All methods are safe for concurrent
// use so it can back many rooms under -race.
type FakeAudioController struct {
	mu    sync.Mutex
	calls []Call
	// posFns maps roomID -> the callback registered via OnPositionChange.
	posFns map[string]func(time.Duration)

	// MountURL is returned by StartRoom (default "http://test/<room>.mp3"
	// when empty). StartErr, if set, is returned by StartRoom.
	MountURL string
	StartErr error
}

// NewFakeAudioController returns a ready FakeAudioController.
func NewFakeAudioController() *FakeAudioController {
	return &FakeAudioController{posFns: make(map[string]func(time.Duration))}
}

var _ core.AudioController = (*FakeAudioController)(nil)

func (f *FakeAudioController) record(c Call) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

// Calls returns a copy of every recorded call in order.
func (f *FakeAudioController) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// CallsFor returns the recorded calls whose Method equals method, in order.
func (f *FakeAudioController) CallsFor(method string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// EmitPosition invokes the position callback registered for roomID (if any),
// simulating the real controller reporting a decoded playback position. It is
// safe to call from any goroutine; the core funnels the value back onto the
// room actor.
func (f *FakeAudioController) EmitPosition(roomID string, d time.Duration) {
	f.mu.Lock()
	fn := f.posFns[roomID]
	f.mu.Unlock()
	if fn != nil {
		fn(d)
	}
}

// StartRoom records the call and returns the configured mount URL / error.
func (f *FakeAudioController) StartRoom(roomID string) (string, error) {
	f.record(Call{Method: "StartRoom", RoomID: roomID})
	if f.StartErr != nil {
		return "", f.StartErr
	}
	url := f.MountURL
	if url == "" {
		url = "http://test/" + roomID + ".mp3"
	}
	return url, nil
}

// Load records a Load call.
func (f *FakeAudioController) Load(roomID, streamURL string) error {
	f.record(Call{Method: "Load", RoomID: roomID, URL: streamURL})
	return nil
}

// SetPaused records a SetPaused call.
func (f *FakeAudioController) SetPaused(roomID string, paused bool) error {
	f.record(Call{Method: "SetPaused", RoomID: roomID, Paused: paused})
	return nil
}

// SeekTo records a SeekTo call.
func (f *FakeAudioController) SeekTo(roomID string, d time.Duration) error {
	f.record(Call{Method: "SeekTo", RoomID: roomID, Dur: d})
	return nil
}

// OnPositionChange records the call and stores the callback for EmitPosition.
func (f *FakeAudioController) OnPositionChange(roomID string, fn func(time.Duration)) {
	f.mu.Lock()
	f.posFns[roomID] = fn
	f.mu.Unlock()
	f.record(Call{Method: "OnPositionChange", RoomID: roomID})
}

// StopRoom records a StopRoom call.
func (f *FakeAudioController) StopRoom(roomID string) error {
	f.record(Call{Method: "StopRoom", RoomID: roomID})
	return nil
}
