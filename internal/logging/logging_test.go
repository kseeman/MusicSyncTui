package logging

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// TestParseLevel maps strings (case-insensitively) to slog levels, defaulting
// to info for unknown/empty input.
func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		" info ":  slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"":        slog.LevelInfo,
		"bogus":   slog.LevelInfo,
	}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestLevelFiltering: a logger built at warn must drop info/debug and keep
// warn/error — asserted by parsing the captured buffer.
func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: "warn", Format: FormatText})

	l.Debug("d-msg")
	l.Info("i-msg")
	l.Warn("w-msg")
	l.Error("e-msg")

	out := buf.String()
	if strings.Contains(out, "d-msg") {
		t.Error("debug emitted at warn level")
	}
	if strings.Contains(out, "i-msg") {
		t.Error("info emitted at warn level")
	}
	if !strings.Contains(out, "w-msg") {
		t.Error("warn NOT emitted at warn level")
	}
	if !strings.Contains(out, "e-msg") {
		t.Error("error NOT emitted at warn level")
	}
}

// TestJSONFormatAndAttrs: JSON format emits parseable records carrying the
// level and structured attributes (the shape an operator's log pipeline sees).
func TestJSONFormatAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: "info", Format: FormatJSON}).With("component", "audio")

	l.Warn("mpv IPC dial failed", "room", "abcd", "socket", "/run/x.sock")

	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); err != nil {
		t.Fatalf("JSON handler did not emit valid JSON: %v\n%s", err, buf.String())
	}
	if rec["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", rec["level"])
	}
	if rec["msg"] != "mpv IPC dial failed" {
		t.Errorf("msg = %v", rec["msg"])
	}
	if rec["component"] != "audio" {
		t.Errorf("component attr = %v, want audio", rec["component"])
	}
	if rec["room"] != "abcd" || rec["socket"] != "/run/x.sock" {
		t.Errorf("structured attrs missing/wrong: %+v", rec)
	}
}

// TestNopAndOr: Nop discards everything; Or coalesces nil to the safe no-op so
// call sites never need a nil check.
func TestNopAndOr(t *testing.T) {
	// Nop must not panic and must emit nothing observable.
	n := Nop()
	n.Error("should be discarded") // highest real level, still dropped

	if Or(nil) == nil {
		t.Fatal("Or(nil) must return a usable no-op logger, not nil")
	}
	real := New(io.Discard, Options{})
	if Or(real) != real {
		t.Fatal("Or(non-nil) must return the same logger")
	}
	// A nil-coalesced logger is safe to call.
	Or(nil).Info("safe no-op")
}

// TestDefaultFormatIsText: an unknown/empty format falls back to text (not a
// panic, not JSON).
func TestDefaultFormatIsText(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: "info", Format: Format("nonsense")})
	l.Info("hello", "k", "v")
	out := buf.String()
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Errorf("unknown format should fall back to text, got JSON-looking: %s", out)
	}
	if !strings.Contains(out, "hello") || !strings.Contains(out, "k=v") {
		t.Errorf("text handler output unexpected: %s", out)
	}
}
