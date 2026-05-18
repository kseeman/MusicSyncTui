// Package logging provides the MusicSyncTui structured-logging setup built
// entirely on the standard library's log/slog (ZERO new dependencies).
//
// The composition root builds a *slog.Logger from config (level + format) once
// and injects it into the server-side packages that need it (audio, sshserver,
// transport, the composition root itself). internal/core stays
// transport-agnostic and is NOT given a logger: it has no slog import and the
// architecture/import-boundary tests continue to assert that. Diagnostics that
// would naturally belong to the core (audio start failure, host-lock denial)
// are already surfaced as PlaybackError events; the server layers log when they
// observe those or their own infrastructure events.
//
// A nil *slog.Logger is always safe to pass around: use Or to coalesce a
// possibly-nil logger to a no-op logger so call sites never need a nil check.
package logging

import (
	"io"
	"log/slog"
	"strings"
)

// Format selects the log encoding.
type Format string

const (
	// FormatText is slog's human-readable text handler (default).
	FormatText Format = "text"
	// FormatJSON is slog's JSON handler (machine-ingestable; good for a
	// container log pipeline).
	FormatJSON Format = "json"
)

// Options configures New. The zero value yields a text logger at info level.
type Options struct {
	// Level is the minimum level to emit ("debug", "info", "warn", "error").
	// Case-insensitive; unknown/empty falls back to info.
	Level string
	// Format is "text" or "json"; unknown/empty falls back to text.
	Format Format
	// AddSource includes source file:line in records (useful for debugging,
	// noisier in production). Default false.
	AddSource bool
}

// ParseLevel maps a case-insensitive level string to a slog.Level, defaulting
// to slog.LevelInfo for unknown/empty input. Exported so config validation can
// reuse the exact same mapping.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// New builds a *slog.Logger writing to w with the requested level/format. w is
// typically os.Stderr in the composition root and a *bytes.Buffer in tests.
func New(w io.Writer, opts Options) *slog.Logger {
	ho := &slog.HandlerOptions{
		Level:     ParseLevel(opts.Level),
		AddSource: opts.AddSource,
	}
	var h slog.Handler
	switch Format(strings.ToLower(string(opts.Format))) {
	case FormatJSON:
		h = slog.NewJSONHandler(w, ho)
	default:
		h = slog.NewTextHandler(w, ho)
	}
	return slog.New(h)
}

// Nop returns a logger that discards everything. Used as the safe default when
// no logger is injected so call sites never need nil checks.
func Nop() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{
		Level: slog.LevelError + 1, // above every real level: nothing is emitted
	}))
}

// Or returns l if non-nil, else a no-op logger. Every package that accepts an
// injected logger calls this once so a nil logger is always safe.
func Or(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return Nop()
}
