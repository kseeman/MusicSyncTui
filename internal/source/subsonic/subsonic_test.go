package subsonic

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	testUser = "alice"
	testPass = "s3cr3t"
)

// assertAuthParams verifies that a request carries a well-formed salted-token
// auth set, that the token equals md5(password+salt), and that the version,
// client name and JSON format flag are present. It returns the parsed query
// so individual tests can assert endpoint-specific parameters too.
func assertAuthParams(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	q := r.URL.Query()

	if got := q.Get("u"); got != testUser {
		t.Errorf("u = %q, want %q", got, testUser)
	}
	salt := q.Get("s")
	if len(salt) < 6 {
		t.Errorf("salt %q too short (Subsonic requires >= 6 chars)", salt)
	}
	gotToken := q.Get("t")
	sum := md5.Sum([]byte(testPass + salt))
	wantToken := hex.EncodeToString(sum[:])
	if gotToken != wantToken {
		t.Errorf("token = %q, want md5(pass+salt) = %q", gotToken, wantToken)
	}
	if gotToken == "" || salt == "" {
		t.Error("token and salt must both be present")
	}
	// The cleartext password must never appear anywhere in the query.
	if strings.Contains(r.URL.RawQuery, testPass) {
		t.Errorf("cleartext password leaked in query: %s", r.URL.RawQuery)
	}
	if got := q.Get("v"); got != APIVersion {
		t.Errorf("v = %q, want %q", got, APIVersion)
	}
	if got := q.Get("c"); got != DefaultClientName {
		t.Errorf("c = %q, want %q", got, DefaultClientName)
	}
	if got := q.Get("f"); got != "json" {
		t.Errorf("f = %q, want json", got)
	}
	return q
}

// okEnvelope marshals a minimal successful subsonic-response with the given
// extra payload merged into the response object.
func okEnvelope(t *testing.T, extra map[string]any) []byte {
	t.Helper()
	resp := map[string]any{
		"status":  "ok",
		"version": APIVersion,
		"type":    "navidrome",
	}
	for k, v := range extra {
		resp[k] = v
	}
	b, err := json.Marshal(map[string]any{"subsonic-response": resp})
	if err != nil {
		t.Fatalf("marshal ok envelope: %v", err)
	}
	return b
}

// failEnvelope marshals a failed subsonic-response with an error code/message.
func failEnvelope(t *testing.T, code ErrorCode, msg string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"subsonic-response": map[string]any{
			"status":  "failed",
			"version": APIVersion,
			"error":   map[string]any{"code": int(code), "message": msg},
		},
	})
	if err != nil {
		t.Fatalf("marshal fail envelope: %v", err)
	}
	return b
}

// newTestClient builds a Client pointed at srv using the test credentials.
func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewClient(Config{
		BaseURL:    srv.URL,
		Username:   testUser,
		Password:   testPass,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestNewClient(t *testing.T) {
	tests := []struct {
		name       string
		cfg        Config
		wantErr    bool
		wantPath   string
		wantClient string
	}{
		{
			name:       "appends /rest when missing",
			cfg:        Config{BaseURL: "http://nav.local:4533", Username: "u", Password: "p"},
			wantPath:   "/rest",
			wantClient: DefaultClientName,
		},
		{
			name:     "keeps existing /rest and trims trailing slash",
			cfg:      Config{BaseURL: "http://nav.local/rest/", Username: "u", Password: "p"},
			wantPath: "/rest",
		},
		{
			name:       "honours custom client name",
			cfg:        Config{BaseURL: "http://nav.local", Username: "u", Password: "p", ClientName: "tuiclient"},
			wantPath:   "/rest",
			wantClient: "tuiclient",
		},
		{name: "rejects empty BaseURL", cfg: Config{Username: "u", Password: "p"}, wantErr: true},
		{name: "rejects empty username", cfg: Config{BaseURL: "http://x", Password: "p"}, wantErr: true},
		{name: "rejects empty password", cfg: Config{BaseURL: "http://x", Username: "u"}, wantErr: true},
		{name: "rejects relative BaseURL", cfg: Config{BaseURL: "nav.local", Username: "u", Password: "p"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := NewClient(tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if tt.wantPath != "" && c.baseURL.Path != tt.wantPath {
				t.Errorf("baseURL.Path = %q, want %q", c.baseURL.Path, tt.wantPath)
			}
			if tt.wantClient != "" && c.clientName != tt.wantClient {
				t.Errorf("clientName = %q, want %q", c.clientName, tt.wantClient)
			}
			if c.httpClient == nil {
				t.Error("httpClient must be non-nil")
			}
		})
	}
}

func TestNewClientDefaultTimeout(t *testing.T) {
	c, err := NewClient(Config{BaseURL: "http://x", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.httpClient.Timeout != defaultTimeout {
		t.Errorf("default timeout = %v, want %v", c.httpClient.Timeout, defaultTimeout)
	}
}

func TestToken(t *testing.T) {
	// Fixed vector: md5("sesame" + "c19b2d") must be stable.
	got := token("sesame", "c19b2d")
	sum := md5.Sum([]byte("sesame" + "c19b2d"))
	want := hex.EncodeToString(sum[:])
	if got != want {
		t.Errorf("token = %q, want %q", got, want)
	}
	if len(got) != 32 {
		t.Errorf("md5 hex length = %d, want 32", len(got))
	}
}

func TestNewSaltUniqueAndRandom(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 200; i++ {
		s, err := newSalt()
		if err != nil {
			t.Fatalf("newSalt: %v", err)
		}
		if len(s) < 6 {
			t.Fatalf("salt %q shorter than spec minimum", s)
		}
		if seen[s] {
			t.Fatalf("duplicate salt %q on iteration %d (not random)", s, i)
		}
		seen[s] = true
	}
}

func TestPing(t *testing.T) {
	tests := []struct {
		name         string
		body         func(t *testing.T) []byte
		status       int
		wantErr      bool
		wantCode     ErrorCode
		wantTypedErr bool
	}{
		{
			name:   "success",
			body:   func(t *testing.T) []byte { return okEnvelope(t, nil) },
			status: http.StatusOK,
		},
		{
			name:         "failed status maps to typed error",
			body:         func(t *testing.T) []byte { return failEnvelope(t, CodeWrongCredentials, "Wrong username or password.") },
			status:       http.StatusOK,
			wantErr:      true,
			wantCode:     CodeWrongCredentials,
			wantTypedErr: true,
		},
		{
			name:    "non-2xx HTTP status",
			body:    func(t *testing.T) []byte { return []byte("upstream down") },
			status:  http.StatusBadGateway,
			wantErr: true,
		},
		{
			name:    "malformed JSON",
			body:    func(t *testing.T) []byte { return []byte("{not json") },
			status:  http.StatusOK,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/rest/ping.view") {
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				assertAuthParams(t, r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				w.Write(tt.body(t))
			}))
			defer srv.Close()

			err := newTestClient(t, srv).Ping(context.Background())
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Ping: unexpected error %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tt.wantTypedErr {
				var se *Error
				if !errors.As(err, &se) {
					t.Fatalf("error %v is not *subsonic.Error", err)
				}
				if se.Code != tt.wantCode {
					t.Errorf("error code = %d, want %d", se.Code, tt.wantCode)
				}
				if !errors.Is(err, ErrSubsonic) {
					t.Error("errors.Is(err, ErrSubsonic) = false, want true")
				}
				if !errIs(err, tt.wantCode) {
					t.Errorf("errIs(err, %d) = false", tt.wantCode)
				}
			}
		})
	}
}

func TestSearch(t *testing.T) {
	full := okEnvelope(t, map[string]any{
		"searchResult3": map[string]any{
			"artist": []map[string]any{
				{"id": "ar-1", "name": "Radiohead", "albumCount": 9, "coverArt": "ar-1"},
			},
			"album": []map[string]any{
				{"id": "al-1", "name": "OK Computer", "artist": "Radiohead", "artistId": "ar-1", "songCount": 12, "duration": 3193, "year": 1997, "coverArt": "al-1"},
			},
			"song": []map[string]any{
				{"id": "so-1", "title": "Airbag", "album": "OK Computer", "albumId": "al-1", "artist": "Radiohead", "artistId": "ar-1", "duration": 284, "track": 1, "year": 1997, "suffix": "flac", "bitRate": 1000, "coverArt": "al-1", "contentType": "audio/flac"},
				{"id": "so-2", "title": "Paranoid Android", "album": "OK Computer", "albumId": "al-1", "artist": "Radiohead", "duration": 383, "track": 2},
			},
		},
	})

	t.Run("parses multiple results", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/rest/search3.view") {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			q := assertAuthParams(t, r)
			if q.Get("query") != "radiohead" {
				t.Errorf("query = %q, want radiohead", q.Get("query"))
			}
			if q.Get("songCount") != "25" {
				t.Errorf("songCount = %q, want 25", q.Get("songCount"))
			}
			if q.Get("artistCount") != "5" {
				t.Errorf("artistCount = %q, want 5", q.Get("artistCount"))
			}
			// A non-positive limit must be omitted entirely.
			if q.Has("albumCount") {
				t.Errorf("albumCount should be omitted when zero, got %q", q.Get("albumCount"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(full)
		}))
		defer srv.Close()

		res, err := newTestClient(t, srv).Search(context.Background(), "radiohead", SearchLimits{ArtistCount: 5, SongCount: 25})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(res.Artists) != 1 || res.Artists[0].ID != "ar-1" || res.Artists[0].AlbumCount != 9 {
			t.Errorf("artists = %+v", res.Artists)
		}
		if len(res.Albums) != 1 {
			t.Fatalf("albums = %+v", res.Albums)
		}
		al := res.Albums[0]
		if al.ID != "al-1" || al.Artist != "Radiohead" || al.Year != 1997 {
			t.Errorf("album = %+v", al)
		}
		if al.Duration != 3193*time.Second {
			t.Errorf("album duration = %v, want %v", al.Duration, 3193*time.Second)
		}
		if len(res.Songs) != 2 {
			t.Fatalf("songs = %+v", res.Songs)
		}
		s0 := res.Songs[0]
		if s0.ID != "so-1" || s0.Title != "Airbag" || s0.Artist != "Radiohead" || s0.Album != "OK Computer" {
			t.Errorf("song[0] = %+v", s0)
		}
		if s0.Duration != 284*time.Second {
			t.Errorf("song[0] duration = %v, want %v", s0.Duration, 284*time.Second)
		}
		if s0.ContentType != "audio/flac" || s0.Suffix != "flac" {
			t.Errorf("song[0] content type/suffix = %q/%q", s0.ContentType, s0.Suffix)
		}
		if res.Songs[1].ID != "so-2" || res.Songs[1].Duration != 383*time.Second {
			t.Errorf("song[1] = %+v", res.Songs[1])
		}
	})

	t.Run("empty results yield non-nil slices", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Subsonic omits searchResult3 entirely on no matches.
			w.Write(okEnvelope(t, map[string]any{"searchResult3": map[string]any{}}))
		}))
		defer srv.Close()

		res, err := newTestClient(t, srv).Search(context.Background(), "zzzznomatch", SearchLimits{})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if res.Artists == nil || res.Albums == nil || res.Songs == nil {
			t.Errorf("empty result slices must be non-nil: %+v", res)
		}
		if len(res.Artists)+len(res.Albums)+len(res.Songs) != 0 {
			t.Errorf("expected zero results, got %+v", res)
		}
	})

	t.Run("missing searchResult3 entirely", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(okEnvelope(t, nil))
		}))
		defer srv.Close()

		res, err := newTestClient(t, srv).Search(context.Background(), "x", SearchLimits{})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if res == nil || len(res.Songs) != 0 {
			t.Errorf("expected empty results, got %+v", res)
		}
	})

	t.Run("empty query rejected before any call", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("server must not be called for an empty query")
		}))
		defer srv.Close()

		if _, err := newTestClient(t, srv).Search(context.Background(), "   ", SearchLimits{}); err == nil {
			t.Fatal("expected error for empty query")
		}
	})

	t.Run("server failure maps to typed error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(failEnvelope(t, CodeNotAuthorized, "User not authorized."))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).Search(context.Background(), "x", SearchLimits{})
		if !errIs(err, CodeNotAuthorized) {
			t.Fatalf("expected CodeNotAuthorized typed error, got %v", err)
		}
	})
}

func TestGetCoverArt(t *testing.T) {
	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xde, 0xad}

	t.Run("returns image bytes and content type", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/rest/getCoverArt.view") {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			q := assertAuthParams(t, r)
			if q.Get("id") != "al-1" {
				t.Errorf("id = %q, want al-1", q.Get("id"))
			}
			if q.Get("size") != "300" {
				t.Errorf("size = %q, want 300", q.Get("size"))
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBytes)
		}))
		defer srv.Close()

		art, err := newTestClient(t, srv).GetCoverArt(context.Background(), "al-1", 300)
		if err != nil {
			t.Fatalf("GetCoverArt: %v", err)
		}
		if art.ContentType != "image/png" {
			t.Errorf("ContentType = %q, want image/png", art.ContentType)
		}
		if string(art.Data) != string(pngBytes) {
			t.Errorf("image bytes mismatch: got %x", art.Data)
		}
	})

	t.Run("omits size when not positive", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("size") {
				t.Errorf("size must be omitted when <= 0, got %q", r.URL.Query().Get("size"))
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte{0xff, 0xd8, 0xff})
		}))
		defer srv.Close()

		art, err := newTestClient(t, srv).GetCoverArt(context.Background(), "al-1", 0)
		if err != nil {
			t.Fatalf("GetCoverArt: %v", err)
		}
		if art.ContentType != "image/jpeg" {
			t.Errorf("ContentType = %q", art.ContentType)
		}
	})

	t.Run("JSON error envelope maps to typed error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Subsonic returns the JSON envelope (not an image) on error.
			w.Header().Set("Content-Type", "application/json")
			w.Write(failEnvelope(t, CodeNotFound, "Cover art not found."))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).GetCoverArt(context.Background(), "missing", 0)
		if !errIs(err, CodeNotFound) {
			t.Fatalf("expected CodeNotFound typed error, got %v", err)
		}
	})

	t.Run("image content-type but JSON error body maps to typed error", func(t *testing.T) {
		// Defence in depth: a buggy/hostile server mislabels a JSON error
		// envelope with an image content type. The magic-byte sniff must
		// still surface a typed *Error, not hand back "image bytes".
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write(failEnvelope(t, CodeNotFound, "Cover art not found."))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).GetCoverArt(context.Background(), "missing", 0)
		if !errIs(err, CodeNotFound) {
			t.Fatalf("expected CodeNotFound typed error for mislabelled JSON, got %v", err)
		}
	})

	t.Run("image content-type with leading-whitespace JSON error still typed", func(t *testing.T) {
		// Pretty-printed / padded envelope: leading whitespace must not
		// defeat the sniff.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("  \n\t"))
			w.Write(failEnvelope(t, CodeNotAuthorized, "Nope."))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).GetCoverArt(context.Background(), "x", 0)
		if !errIs(err, CodeNotAuthorized) {
			t.Fatalf("expected CodeNotAuthorized for whitespace-padded JSON, got %v", err)
		}
	})

	t.Run("real image bytes are not misclassified as JSON", func(t *testing.T) {
		// Regression guard for the magic-byte change: genuine image bytes
		// (here a PNG signature, plus a contrived body whose first byte is
		// neither '{' nor '[') must pass through untouched.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBytes)
		}))
		defer srv.Close()

		art, err := newTestClient(t, srv).GetCoverArt(context.Background(), "al-1", 0)
		if err != nil {
			t.Fatalf("GetCoverArt on real image: unexpected error %v", err)
		}
		if string(art.Data) != string(pngBytes) || art.ContentType != "image/png" {
			t.Errorf("image round-trip mismatch: %x / %q", art.Data, art.ContentType)
		}
	})

	t.Run("non-2xx status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		if _, err := newTestClient(t, srv).GetCoverArt(context.Background(), "al-1", 0); err == nil {
			t.Fatal("expected error on 500")
		}
	})

	t.Run("empty id rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("server must not be called with empty cover art id")
		}))
		defer srv.Close()

		if _, err := newTestClient(t, srv).GetCoverArt(context.Background(), "", 0); err == nil {
			t.Fatal("expected error for empty id")
		}
	})
}

func TestStreamURL(t *testing.T) {
	c, err := NewClient(Config{
		BaseURL:  "http://nav.local:4533",
		Username: testUser,
		Password: testPass,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	tests := []struct {
		name        string
		songID      string
		opts        StreamOptions
		wantErr     bool
		wantFormat  string
		wantBitRate string // "" means must be absent
	}{
		{
			name:        "default format is mp3",
			songID:      "so-1",
			opts:        StreamOptions{},
			wantFormat:  "mp3",
			wantBitRate: "",
		},
		{
			name:        "explicit mp3 with max bitrate",
			songID:      "so-1",
			opts:        StreamOptions{Format: StreamMP3, MaxBitRate: 192},
			wantFormat:  "mp3",
			wantBitRate: "192",
		},
		{
			name:        "raw format ignores max bitrate",
			songID:      "so-2",
			opts:        StreamOptions{Format: StreamRaw, MaxBitRate: 320},
			wantFormat:  "raw",
			wantBitRate: "",
		},
		{
			name:    "empty song id rejected",
			songID:  "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.StreamURL(tt.songID, tt.opts)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("StreamURL: %v", err)
			}

			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("StreamURL produced unparseable URL %q: %v", got, err)
			}
			if u.Scheme != "http" || u.Host != "nav.local:4533" {
				t.Errorf("scheme/host = %s://%s, want http://nav.local:4533", u.Scheme, u.Host)
			}
			if u.Path != "/rest/stream.view" {
				t.Errorf("path = %q, want /rest/stream.view", u.Path)
			}

			q := u.Query()
			if q.Get("id") != tt.songID {
				t.Errorf("id = %q, want %q", q.Get("id"), tt.songID)
			}
			if q.Get("format") != tt.wantFormat {
				t.Errorf("format = %q, want %q", q.Get("format"), tt.wantFormat)
			}
			if tt.wantBitRate == "" {
				if q.Has("maxBitRate") {
					t.Errorf("maxBitRate should be absent, got %q", q.Get("maxBitRate"))
				}
			} else if q.Get("maxBitRate") != tt.wantBitRate {
				t.Errorf("maxBitRate = %q, want %q", q.Get("maxBitRate"), tt.wantBitRate)
			}

			// Auth params must be embedded so mpv can fetch without extra work.
			if q.Get("u") != testUser {
				t.Errorf("u = %q, want %q", q.Get("u"), testUser)
			}
			salt := q.Get("s")
			if len(salt) < 6 {
				t.Errorf("salt %q too short", salt)
			}
			sum := md5.Sum([]byte(testPass + salt))
			if q.Get("t") != hex.EncodeToString(sum[:]) {
				t.Errorf("token mismatch for salt %q", salt)
			}
			if q.Get("v") != APIVersion || q.Get("c") != DefaultClientName || q.Get("f") != "json" {
				t.Errorf("missing/incorrect v/c/f: v=%q c=%q f=%q", q.Get("v"), q.Get("c"), q.Get("f"))
			}
			if strings.Contains(u.RawQuery, testPass) {
				t.Errorf("cleartext password leaked in stream URL: %s", u.RawQuery)
			}
		})
	}
}

func TestStreamURLFreshSaltPerCall(t *testing.T) {
	c, err := NewClient(Config{BaseURL: "http://x", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	u1, _ := c.StreamURL("s", StreamOptions{})
	u2, _ := c.StreamURL("s", StreamOptions{})

	q1, _ := url.Parse(u1)
	q2, _ := url.Parse(u2)
	if q1.Query().Get("s") == q2.Query().Get("s") {
		t.Error("expected a fresh random salt per StreamURL call")
	}
}

func TestContextCancellation(t *testing.T) {
	// Server blocks until the request context is cancelled.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // already cancelled
		err := c.Ping(ctx)
		if err == nil {
			t.Fatal("expected error on cancelled context")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want it to wrap context.Canceled", err)
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := c.Search(ctx, "x", SearchLimits{})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		var se *Error
		if errors.As(err, &se) {
			t.Errorf("timeout should not be a typed subsonic error, got %v", se)
		}
	})

	t.Run("cover art respects cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.GetCoverArt(ctx, "id", 0); err == nil {
			t.Fatal("expected error on cancelled context")
		}
	})
}

func TestClientTimeoutConfigurable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	c, err := NewClient(Config{
		BaseURL:  srv.URL,
		Username: testUser,
		Password: testPass,
		Timeout:  40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	start := time.Now()
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("configured 40ms timeout did not fire promptly: took %v", elapsed)
	}
}

func TestErrorType(t *testing.T) {
	e := &Error{Code: CodeWrongCredentials, Message: "nope"}

	if !strings.Contains(e.Error(), "40") || !strings.Contains(e.Error(), "nope") {
		t.Errorf("Error() = %q, want code and message", e.Error())
	}
	// Sentinel matches any code.
	if !errors.Is(e, ErrSubsonic) {
		t.Error("errors.Is(e, ErrSubsonic) = false")
	}
	// Specific code matches only itself.
	if !errors.Is(e, &Error{Code: CodeWrongCredentials}) {
		t.Error("errors.Is should match the same code")
	}
	if errors.Is(e, &Error{Code: CodeNotFound}) {
		t.Error("errors.Is should not match a different code")
	}
	// A non-*Error target must not match.
	if errors.Is(e, errors.New("other")) {
		t.Error("errors.Is should not match an unrelated error")
	}
	// Wrapped error is still discoverable.
	wrapped := fmt.Errorf("context: %w", e)
	if !errors.Is(wrapped, ErrSubsonic) {
		t.Error("wrapped subsonic error not discoverable via ErrSubsonic")
	}
}

// TestFailedStatusWithoutErrorBody covers a "failed" envelope that omits the
// error object entirely (defensive: spec-compliant servers always include it).
func TestFailedStatusWithoutErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{
			"subsonic-response": map[string]any{"status": "failed", "version": APIVersion},
		})
		w.Write(b)
	}))
	defer srv.Close()

	err := newTestClient(t, srv).Ping(context.Background())
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *Error, got %v", err)
	}
	if se.Code != CodeGeneric {
		t.Errorf("code = %d, want CodeGeneric for missing error body", se.Code)
	}
}

// TestUnexpectedStatusString covers an envelope whose status is neither "ok"
// nor "failed".
func TestUnexpectedStatusString(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{
			"subsonic-response": map[string]any{"status": "weird", "version": APIVersion},
		})
		w.Write(b)
	}))
	defer srv.Close()

	err := newTestClient(t, srv).Ping(context.Background())
	if err == nil {
		t.Fatal("expected error for unknown status")
	}
	var se *Error
	if errors.As(err, &se) {
		t.Errorf("unknown status should be a plain error, not typed: %v", se)
	}
}

// countingReader emits prefix, then an unbounded run of pad bytes, tracking
// how many bytes were read. It lets the size-cap tests prove decodeEnvelope
// stays bounded without allocating (or depending on) a real 8 MiB buffer.
type countingReader struct {
	prefix []byte
	pad    byte
	n      int64 // total bytes handed out
}

func (c *countingReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if int(c.n) < len(c.prefix) {
			p[n] = c.prefix[c.n]
		} else {
			p[n] = c.pad
		}
		c.n++
		n++
	}
	return n, nil
}

// TestDecodeEnvelopeSizeCap verifies the io.LimitReader guard in
// decodeEnvelope: an in-bounds body decodes normally, while a body that
// streams past maxJSONBytes is rejected cleanly with errResponseTooLarge and
// without reading materially more than the cap (no OOM, no unbounded read).
func TestDecodeEnvelopeSizeCap(t *testing.T) {
	t.Run("in-bounds body decodes", func(t *testing.T) {
		good := okEnvelope(t, nil)
		env, err := decodeEnvelope(strings.NewReader(string(good)))
		if err != nil {
			t.Fatalf("decodeEnvelope on valid body: %v", err)
		}
		if env.Response.Status != "ok" {
			t.Errorf("status = %q, want ok", env.Response.Status)
		}
	})

	t.Run("oversized body rejected cleanly and bounded", func(t *testing.T) {
		// A valid-looking opening that never terminates: the decoder keeps
		// reading until the cap trips. We do not pre-allocate 8 MiB; bytes
		// are generated lazily.
		cr := &countingReader{prefix: []byte(`{"subsonic-response":{"status":"`), pad: 'x'}
		_, err := decodeEnvelope(cr)
		if !errors.Is(err, errResponseTooLarge) {
			t.Fatalf("error = %v, want errResponseTooLarge", err)
		}
		// LimitedReader caps the read at maxJSONBytes+1; allow a small slack
		// for bufio's internal buffering. The point: it is bounded, not that
		// the exact byte count matters.
		if cr.n > int64(maxJSONBytes)+1+64<<10 {
			t.Errorf("decodeEnvelope read %d bytes, expected <= ~%d (unbounded read!)", cr.n, maxJSONBytes)
		}
		if cr.n < int64(maxJSONBytes) {
			t.Errorf("decodeEnvelope read only %d bytes, cap not exercised", cr.n)
		}
	})

	t.Run("complete value with endless trailing stream decodes without reading the tail", func(t *testing.T) {
		// Memory-safety property: a complete envelope followed by an infinite
		// trailing stream must decode the leading value and STOP — it must
		// not drain the unbounded tail. We assert success plus a bounded
		// read count well under the cap.
		cr := &countingReader{prefix: okEnvelope(t, nil), pad: ' '}
		env, err := decodeEnvelope(cr)
		if err != nil {
			t.Fatalf("decodeEnvelope: unexpected error %v", err)
		}
		if env.Response.Status != "ok" {
			t.Errorf("status = %q, want ok", env.Response.Status)
		}
		// json.Decoder may buffer a little past the value, but it must not
		// have read anywhere near the 8 MiB cap.
		if cr.n > int64(len(cr.prefix))+64<<10 {
			t.Errorf("read %d bytes; decoder drained the unbounded tail instead of stopping at the value", cr.n)
		}
	})
}

// TestPingResponseTooLargeIsNotTyped wires the size cap through the public
// Ping path and asserts an oversized server body fails as a plain transport
// error (not a typed *subsonic.Error) so callers do not misattribute it to a
// server-side application failure.
func TestPingResponseTooLargeIsNotTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Stream a never-terminating JSON object well past the 8 MiB cap.
		w.Write([]byte(`{"subsonic-response":{"status":"`))
		flusher, _ := w.(http.Flusher)
		chunk := strings.Repeat("x", 64<<10)
		for written := 0; written < maxJSONBytes+(128<<10); written += len(chunk) {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	err := newTestClient(t, srv).Ping(context.Background())
	if err == nil {
		t.Fatal("expected error for oversized response body")
	}
	if !errors.Is(err, errResponseTooLarge) {
		t.Errorf("error = %v, want it to wrap errResponseTooLarge", err)
	}
	var se *Error
	if errors.As(err, &se) {
		t.Errorf("oversized body must not be a typed subsonic error, got %v", se)
	}
}

// TestStreamURLNotFetched proves StreamURL performs no I/O: it succeeds even
// though no server exists at the configured base URL.
func TestStreamURLNotFetched(t *testing.T) {
	c, err := NewClient(Config{
		BaseURL:  "http://127.0.0.1:1/", // nothing listening here
		Username: testUser,
		Password: testPass,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got, err := c.StreamURL("song-42", StreamOptions{Format: StreamMP3, MaxBitRate: 192})
	if err != nil {
		t.Fatalf("StreamURL: %v", err)
	}
	if !strings.Contains(got, "stream.view") || !strings.Contains(got, "song-42") {
		t.Errorf("unexpected stream URL %q", got)
	}
}

// TestAuthParamsHelper sanity-checks the per-request auth construction in
// isolation (token == md5(pass+salt), all required keys present).
func TestAuthParamsHelper(t *testing.T) {
	c, err := NewClient(Config{BaseURL: "http://x", Username: testUser, Password: testPass})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	p, err := c.authParams()
	if err != nil {
		t.Fatalf("authParams: %v", err)
	}
	for _, k := range []string{"u", "t", "s", "v", "c", "f"} {
		if p.Get(k) == "" {
			t.Errorf("auth param %q missing", k)
		}
	}
	sum := md5.Sum([]byte(testPass + p.Get("s")))
	if p.Get("t") != hex.EncodeToString(sum[:]) {
		t.Error("token != md5(password+salt)")
	}
	if got := p.Get("v"); got != APIVersion {
		t.Errorf("version param v = %q, want exported APIVersion %q", got, APIVersion)
	}
}
