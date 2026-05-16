// Package core is the transport-agnostic synchronized-listening engine of
// MusicSyncTui. It owns the room aggregate, the in-memory room registry, the
// command sink / event source [Engine], the [Command] and [Event] type
// families, the authoritative [PlaybackClock], the per-room actor goroutine
// and the drop-on-full pub/sub fan-out.
//
// # Architectural boundary
//
// This package imports ONLY the Go standard library. It deliberately imports
// nothing from internal/tui, internal/sshserver, internal/transport,
// internal/audio, internal/source, internal/config, charmbracelet/wish,
// Bubble Tea, Lipgloss, WebSocket, mpv or ffmpeg. Dependencies point inward
// only: transports adapt to the core, never the reverse. The composition root
// (cmd/musicsyncd) maps Subsonic search results onto [Track] and supplies a
// concrete [AudioController]. The architecture_test.go enforces this by
// parsing the package's own import graph.
//
// # Concurrency model
//
// Each room is owned by a single actor goroutine (see room.go). All mutable
// room state lives on that goroutine's stack/struct and is never guarded by a
// mutex — single-goroutine ownership is the synchronization. Commands are
// delivered to the actor over a channel by [Engine.Submit]; events are
// fanned out to subscribers over per-subscriber buffered channels that are
// dropped-on-full so a slow or stuck consumer (e.g. a frozen SSH session)
// can never block the actor or other subscribers. The only shared mutable
// state in the package is the registry map, guarded by a single mutex used
// purely for room lookup/creation/teardown — never for room business state.
//
// # Host lock
//
// Synchronized listening is strict-host-locked: only the current room host
// may mutate playback or the queue (Enqueue/Play/Pause/Seek/Skip/Reorder).
// The host lock is enforced inside the room actor (the single authority on
// who the host is), and rejected attempts surface a [PlaybackError] to the
// submitting member without mutating any state.
//
// Implemented in milestone M2.
package core
