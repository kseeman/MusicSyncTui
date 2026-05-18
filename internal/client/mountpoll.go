package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// mountResponse mirrors audio.MountInfo on the wire. It is duplicated here
// (rather than importing internal/audio) so the client wrapper does NOT pull
// the whole server audio stack — it only depends on the tiny JSON contract.
type mountResponse struct {
	RoomID   string `json:"roomID"`
	Active   bool   `json:"active"`
	MountURL string `json:"mountURL"`
}

// MountUpdate is emitted by the poller every time the room's mount URL
// (re)appears or CHANGES (a new room/track repoint). The driver retargets
// local mpv to URL.
type MountUpdate struct {
	URL string
}

// MountPoller polls the server's read-only discovery endpoint
// (GET <base>/rooms/<code>/mount) on a bounded interval and emits a MountUpdate
// whenever the active mount URL changes. It never scrapes the TUI.
//
// Contract it relies on (defined & tested in internal/audio):
//   - 200 + JSON{active:true,mountURL} -> mount is live at mountURL
//   - 404 + JSON{active:false}         -> room not active yet (keep polling)
//   - any transport/decode error       -> transient; keep polling
type MountPoller struct {
	// BaseURL is the audio HTTP server base, e.g. "http://music.example.com:8000".
	BaseURL string
	// RoomCode is the room to follow.
	RoomCode string
	// Interval is the poll period (default 2s; clamped to >=250ms).
	Interval time.Duration
	// Client is the HTTP client (default http.DefaultClient; tests inject the
	// httptest server's client).
	Client *http.Client
}

// endpoint builds the discovery URL for the configured room, escaping the code.
func (p *MountPoller) endpoint() (string, error) {
	if p.BaseURL == "" {
		return "", errors.New("client: mount poller BaseURL is required")
	}
	if p.RoomCode == "" {
		return "", errors.New("client: mount poller RoomCode is required")
	}
	base := strings.TrimRight(p.BaseURL, "/")
	return base + "/rooms/" + url.PathEscape(p.RoomCode) + "/mount", nil
}

// pollOnce performs a single discovery request. It returns (mountURL, active,
// err). A 404 with a well-formed JSON body is NOT an error — it is the
// "room not active yet" steady state (active=false, no URL). err is only
// non-nil for genuine transport/protocol failures the caller should log-and-
// retry, never fatal.
func (p *MountPoller) pollOnce(ctx context.Context, endpoint string) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, err
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNotFound:
		var mr mountResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&mr); err != nil {
			// A bare routing 404 (no JSON body) lands here: treat as
			// "not active yet", not fatal — the route may simply not be
			// wired until the server finishes booting.
			if resp.StatusCode == http.StatusNotFound {
				return "", false, nil
			}
			return "", false, fmt.Errorf("client: decode mount response: %w", err)
		}
		if !mr.Active || mr.MountURL == "" {
			return "", false, nil
		}
		return mr.MountURL, true, nil
	default:
		return "", false, fmt.Errorf("client: mount endpoint status %d", resp.StatusCode)
	}
}

// Run polls until ctx is cancelled, sending a MountUpdate on out every time the
// active mount URL transitions to a NEW non-empty value (first appearance, or
// a change after a room/track repoint). It deduplicates: an unchanged URL on
// subsequent polls emits nothing. Transport/protocol errors are surfaced on
// errs (best-effort, non-blocking) and polling continues — the poller is never
// fatal. Run blocks; callers run it in a goroutine. It returns ctx.Err() (or
// nil) and guarantees no goroutine/FD leak (every response body is drained &
// closed; the ticker is stopped).
//
// out and errs are sent with a ctx-aware select so a stuck consumer can never
// wedge the poller; errs sends are additionally non-blocking (dropped if the
// consumer is not ready — errors are advisory).
func (p *MountPoller) Run(ctx context.Context, out chan<- MountUpdate, errs chan<- error) error {
	endpoint, err := p.endpoint()
	if err != nil {
		return err
	}
	interval := p.Interval
	if interval < 250*time.Millisecond {
		interval = 2 * time.Second
	}

	var last string
	// emit attempts a poll and dispatches a MountUpdate on change.
	emit := func() {
		mountURL, active, perr := p.pollOnce(ctx, endpoint)
		if perr != nil {
			if errs != nil {
				select {
				case errs <- perr:
				default:
				}
			}
			return
		}
		if !active || mountURL == last {
			return
		}
		last = mountURL
		select {
		case out <- MountUpdate{URL: mountURL}:
		case <-ctx.Done():
		}
	}

	// Poll immediately so a known-room start does not wait a whole interval.
	emit()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			emit()
		}
	}
}
