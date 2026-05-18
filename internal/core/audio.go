package core

import "time"

// AudioController is the core's outward-pointing port to the audio subsystem.
// It is defined HERE, in core, so the core never imports internal/audio:
// internal/audio implements this interface and the composition root injects
// it. The room actor drives it on playback transitions; the controller drives
// the clock back via the callback registered with OnPositionChange.
//
// All methods are called only from the owning room's actor goroutine, so
// implementations need not be safe for concurrent use per room (though a
// shared controller must be safe across rooms).
type AudioController interface {
	// StartRoom provisions the per-room audio pipeline and returns the
	// listener-facing mount URL. Called once when a room's actor starts.
	StartRoom(roomID string) (mountURL string, err error)

	// Load hands an authenticated source stream URL to the room's player
	// (mpv loadfile append-play for gapless transitions).
	Load(roomID, streamURL string) error

	// SetPaused pauses or resumes the room's player.
	SetPaused(roomID string, paused bool) error

	// SeekTo seeks the room's current track to d.
	SeekTo(roomID string, d time.Duration) error

	// OnPositionChange registers a callback the controller invokes with the
	// authoritative decoded playback position; the room actor uses it to
	// re-anchor its PlaybackClock. Registered once, when the room starts.
	OnPositionChange(roomID string, f func(time.Duration))

	// StopRoom tears the room's audio pipeline down. Called when the room is
	// GC'd after the empty-room grace period.
	StopRoom(roomID string) error
}

// nopAudioController is the default controller used when none is injected. It
// satisfies the interface and discards every call, letting the core run
// (rooms, queue, chat, host-lock) with no audio backend wired up — useful for
// the M4 TUI work before M3 lands and for tests that do not assert on audio.
type nopAudioController struct{}

func (nopAudioController) StartRoom(roomID string) (string, error)      { return "", nil }
func (nopAudioController) Load(roomID, streamURL string) error          { return nil }
func (nopAudioController) SetPaused(roomID string, paused bool) error   { return nil }
func (nopAudioController) SeekTo(roomID string, d time.Duration) error  { return nil }
func (nopAudioController) OnPositionChange(string, func(time.Duration)) {}
func (nopAudioController) StopRoom(roomID string) error                 { return nil }
