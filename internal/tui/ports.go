package tui

import (
	"context"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// Engine is the narrow consumer interface the TUI needs from the room engine.
// It is deliberately a subset of core.Engine: the model depends on this small
// port (not the concrete engine, not internal/audio, not internal/source) so
// it is fully unit-testable with a fake. core.Engine satisfies it structurally,
// so the composition root passes the real engine without an adapter.
//
// Importing core *types* here is fine and does not violate the
// transport-agnostic boundary: dependencies still point inward (tui -> core).
// core itself imports nothing from tui/transport, which the existing
// TestCoreImportBoundary continues to assert.
type Engine interface {
	Submit(ctx context.Context, c core.Command) error
	Subscribe(roomID string, m core.MemberID) (<-chan core.Event, func(), error)
}

// SearchResult is the TUI's minimal, source-agnostic view of one searchable
// track. The composition root maps subsonic.Song onto this (and resolves a
// StreamURL) so the TUI never imports internal/source/subsonic.
type SearchResult struct {
	// TrackID is the source-side track identifier (subsonic song ID).
	TrackID string
	Title   string
	Artist  string
	Album   string
	// Duration is the track length; zero when unknown.
	Duration time.Duration
	// StreamURL is the already-authenticated source URL handed to the engine
	// when this result is enqueued. The TUI never fetches it.
	StreamURL string
}

// Searcher is the narrow consumer interface for library search. The
// composition root adapts subsonic.Client (Search + StreamURL) onto this so
// the TUI has no source dependency and is testable with a fake.
type Searcher interface {
	// Search returns track matches for query. A blank query should yield a
	// nil/empty slice and no error. ctx bounds the call.
	Search(ctx context.Context, query string) ([]SearchResult, error)
}

// Track converts a SearchResult into the core.Track the engine enqueues.
func (r SearchResult) Track() core.Track {
	return core.Track{
		ID:        r.TrackID,
		Title:     r.Title,
		Artist:    r.Artist,
		Album:     r.Album,
		Duration:  r.Duration,
		StreamURL: r.StreamURL,
	}
}
