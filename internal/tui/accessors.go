package tui

import (
	"strings"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// This file exposes a small set of read-only accessors over the model's
// observable state. They let a transport (or a test) inspect what the user
// currently sees without reaching into unexported fields, keeping Model's
// internals encapsulated while still being verifiable.

// InRoom reports whether the session has joined a room (past the join screen).
func (m Model) InRoom() bool { return m.screen == screenRoom && m.memberID != "" }

// IsHost reports whether this session is the room host.
func (m Model) IsHost() bool { return m.isHost() }

// MemberID returns this session's server-assigned member ID (empty until
// joined).
func (m Model) MemberID() core.MemberID { return m.memberID }

// RoomID returns the joined room's ID (empty until joined).
func (m Model) RoomID() string { return m.roomID }

// MemberCount returns the number of members in the latest room snapshot.
func (m Model) MemberCount() int { return len(m.members) }

// NowPlayingTitle returns the current track title, or "" if nothing plays.
func (m Model) NowPlayingTitle() string {
	if m.nowPlaying == nil {
		return ""
	}
	return m.nowPlaying.Title
}

// QueueLen returns the number of pending (not-yet-playing) queued tracks.
func (m Model) QueueLen() int { return len(m.queue) }

// MountURL returns the audio mount URL once the room's audio has started
// (empty otherwise — e.g. mpv absent).
func (m Model) MountURL() string { return m.mountURL }

// Toast returns the current transient status text ("" when none).
func (m Model) Toast() string { return m.toast }

// ToastIsError reports whether the current toast is an error toast.
func (m Model) ToastIsError() bool { return m.toast != "" && m.toastErr }

// ChatContains reports whether any chat line currently contains sub.
func (m Model) ChatContains(sub string) bool {
	for _, l := range m.chatLog {
		if strings.Contains(l.text, sub) {
			return true
		}
	}
	return false
}

// FeedEnded reports whether the live event feed has closed (room GC / cancel).
func (m Model) FeedEnded() bool { return m.feedEnded }
