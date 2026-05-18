// Package subsonic is a minimal client for the Subsonic API, as implemented
// by Navidrome (the MusicSyncTui music source).
//
// It speaks the salted-token authentication scheme: every request carries the
// username (u), a fresh random salt (s), and a token t = md5(password+salt),
// so the cleartext password never crosses the wire and replay is bounded by
// the salt being regenerated per request. The API version (v) is pinned and
// the client name (c) identifies this application; JSON responses are
// requested with f=json.
//
// The client exposes only the subset of endpoints MusicSyncTui needs
// downstream: Ping (health), Search (search3), GetCoverArt (raw image bytes),
// and StreamURL, which *builds* — but does not fetch — the authenticated
// stream endpoint URL that is later handed to mpv's loadfile.
//
// The standard subsonic-response envelope is parsed and a failed status with
// an error code/message is surfaced as a typed *Error (see ErrorCode).
//
// This package takes its own Config to avoid an import cycle with
// internal/config; the composition root maps application config onto it.
//
// Implemented in milestone M1.
package subsonic
