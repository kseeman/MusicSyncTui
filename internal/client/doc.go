// Package client — design notes.
//
// # Room-detection UX decision
//
// The plan asks: can the wrapper learn which room the user joined from OUTSIDE
// the SSH TUI, so local audio auto-follows without the user telling us twice?
//
// Decision: NO cross-process room detection. The room is joined inside the
// server-side Bubble Tea TUI (state that lives on the server, in the user's
// SSH session); there is no authenticated side channel from that session back
// to the local wrapper, and scraping the rendered TUI frames is explicitly
// forbidden by the plan (and brittle). Building a real channel would mean a
// per-session token + an authenticated control API — well beyond M5 scope and
// over-engineered for the MVP.
//
// Therefore the contract is pragmatic and explicit:
//
//   - `musicsync --room <code> <host>`  -> auto local audio: the wrapper polls
//     the server's read-only mount endpoint for <code> and points local mpv at
//     the stream as soon as the host starts a track, retargeting on any change.
//   - `musicsync <host>` (no --room)    -> the SSH TUI still launches and (per
//     M4, already done) shows the stream URL + ASCII QR; the user plays the
//     stream manually in any player. We print one line explaining this.
//
// This keeps the wrapper transport-light (it only needs the tiny mount JSON
// contract), avoids inventing an auth/control plane, and still delivers the
// headline M5 UX — `musicsync --room CODE host` = TUI + auto local playback
// that retargets on room/track change — exactly the M5 exit criterion.
//
// # Where the mount endpoint lives (core stays transport-agnostic)
//
// The discovery endpoint (GET /rooms/<code>/mount) is implemented in
// internal/audio (audio.Controller.MountHandler / MountInfo) as a thin
// read-only projection of the mount state the Controller ALREADY computed at
// StartRoom. It is wired onto the existing audio HTTP mux in the composition
// root (cmd/musicsyncd). internal/core is untouched: no room/business logic is
// added there and core still imports nothing from transport/audio/tui — proven
// by the unchanged TestCoreImportBoundary / TestCoreOnlyStdlibFirstParty.
package client
