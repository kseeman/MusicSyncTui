// Package audio wires mpvipc, encoder and broadcast into a concrete
// core.AudioController (controller.go), with a fake_controller.go for tests.
//
// Implemented in milestone M3.
//
// M5 adds a read-only mount-discovery endpoint (mount.go): GET
// /rooms/<code>/mount returns JSON {roomID,active,mountURL}, a thin read-only
// projection of the Controller's existing mount state (no room/business logic).
// Unknown or not-yet-started rooms answer 404 with active:false so a polling
// client can keep retrying uniformly.
package audio
