package subsonic

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIVersion is the Subsonic protocol version this client advertises (the v
// query parameter). Navidrome implements at least this revision.
const APIVersion = "1.16.1"

// DefaultClientName is the c query parameter identifying this application to
// the server. It is used when Config.ClientName is empty.
const DefaultClientName = "musicsynctui"

// defaultTimeout is the per-request HTTP timeout applied when Config.Timeout
// is zero. Stream URLs are built, not fetched, so this only bounds the
// JSON/cover-art calls.
const defaultTimeout = 30 * time.Second

// saltBytes is the number of random bytes hex-encoded into each per-request
// salt. 8 bytes -> 16 hex chars, comfortably above the spec's 6-char floor.
const saltBytes = 8

// maxJSONBytes bounds how much of a JSON response body doJSON will read
// before giving up. It guards process memory against a hostile or buggy
// server that streams an unbounded body. 8 MiB is far larger than any real
// subsonic-response (even a huge search3 result is well under this) yet
// finite, so a pathological response fails cleanly instead of OOMing.
const maxJSONBytes = 8 << 20

// Config configures a Subsonic Client. The composition root maps the
// application config (internal/config) onto this struct so that this package
// has no dependency on, and no import cycle with, internal/config.
type Config struct {
	// BaseURL is the Navidrome/Subsonic server root, e.g.
	// "http://navidrome.local:4533". A trailing "/rest" is optional and
	// added if absent.
	BaseURL string
	// Username is the Subsonic account name (the u parameter).
	Username string
	// Password is the Subsonic account password. It is never sent in
	// cleartext: only md5(password+salt) leaves the process.
	Password string
	// ClientName overrides the c parameter. Defaults to DefaultClientName.
	ClientName string
	// Timeout bounds each JSON / cover-art HTTP request. Defaults to
	// defaultTimeout when zero. Ignored if HTTPClient is supplied.
	Timeout time.Duration
	// HTTPClient, when non-nil, is used verbatim for HTTP requests
	// (primarily a test seam). When nil a client with Timeout is built.
	HTTPClient *http.Client
}

// Client is a Subsonic API client. It is safe for concurrent use.
type Client struct {
	baseURL    *url.URL
	username   string
	password   string
	clientName string
	httpClient *http.Client
}

// NewClient validates cfg and returns a ready Client. BaseURL, Username and
// Password are required.
func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("subsonic: BaseURL is required")
	}
	if cfg.Username == "" {
		return nil, errors.New("subsonic: Username is required")
	}
	if cfg.Password == "" {
		return nil, errors.New("subsonic: Password is required")
	}

	u, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil {
		return nil, fmt.Errorf("subsonic: parse BaseURL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("subsonic: BaseURL %q must be absolute (scheme://host)", cfg.BaseURL)
	}
	// Subsonic endpoints live under /rest. Accept a BaseURL with or
	// without it and normalise to ".../rest".
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/rest") {
		u.Path += "/rest"
	}
	// Query/fragment on the base URL would corrupt every request.
	u.RawQuery = ""
	u.Fragment = ""

	clientName := cfg.ClientName
	if clientName == "" {
		clientName = DefaultClientName
	}

	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultTimeout
		}
		hc = &http.Client{Timeout: timeout}
	}

	return &Client{
		baseURL:    u,
		username:   cfg.Username,
		password:   cfg.Password,
		clientName: clientName,
		httpClient: hc,
	}, nil
}

// newSalt returns a fresh cryptographically random hex salt. A new salt is
// generated per request so md5(password+salt) is never reused.
func newSalt() (string, error) {
	b := make([]byte, saltBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("subsonic: generate salt: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// token returns the Subsonic auth token t = md5(password+salt), hex encoded.
func token(password, salt string) string {
	sum := md5.Sum([]byte(password + salt))
	return hex.EncodeToString(sum[:])
}

// authParams returns a url.Values pre-populated with the salted-token
// authentication parameters plus the JSON format flag, using a freshly
// generated salt. Callers add endpoint-specific parameters before encoding.
func (c *Client) authParams() (url.Values, error) {
	salt, err := newSalt()
	if err != nil {
		return nil, err
	}
	v := url.Values{}
	v.Set("u", c.username)
	v.Set("t", token(c.password, salt))
	v.Set("s", salt)
	v.Set("v", APIVersion)
	v.Set("c", c.clientName)
	v.Set("f", "json")
	return v, nil
}

// endpoint builds the absolute URL for a Subsonic view (e.g. "ping") with the
// supplied (already auth-populated) query parameters.
func (c *Client) endpoint(view string, params url.Values) string {
	u := *c.baseURL
	u.Path = c.baseURL.Path + "/" + view + ".view"
	u.RawQuery = params.Encode()
	return u.String()
}

// errResponseTooLarge is returned when a server's JSON body exceeds
// maxJSONBytes. It is a plain (non-typed) error: it is a transport/safety
// failure, not a Subsonic application error.
var errResponseTooLarge = fmt.Errorf("response body exceeds %d-byte limit", maxJSONBytes)

// decodeEnvelope reads and JSON-decodes a subsonic-response envelope from r,
// bounding the read at maxJSONBytes so a hostile or buggy server cannot
// exhaust process memory. json.Decoder stops at the end of the first JSON
// value, so a well-formed in-bounds response is decoded normally and never
// reads the whole stream. A body that does not yield a complete value within
// the cap (e.g. an unterminated object streamed forever) is rejected cleanly
// with errResponseTooLarge instead of being read unbounded or surfacing as a
// confusing truncated-JSON syntax error.
func decodeEnvelope(r io.Reader) (*envelope, error) {
	// Read at most one byte past the cap: if the decoder still has not seen a
	// complete value by then, the body is oversized/never-ending.
	limited := &io.LimitedReader{R: r, N: maxJSONBytes + 1}
	var env envelope
	if err := json.NewDecoder(limited).Decode(&env); err != nil {
		if limited.N <= 0 {
			// We consumed the entire cap without a complete value: the body
			// is (at least) oversized; report that rather than the
			// truncation artefact (an io.ErrUnexpectedEOF / syntax error).
			return nil, errResponseTooLarge
		}
		return nil, err
	}
	return &env, nil
}

// doJSON performs a GET against the named view, decodes the standard
// subsonic-response envelope, and maps a failed status onto a typed *Error.
// It returns the parsed response header/payload on success.
func (c *Client) doJSON(ctx context.Context, view string, params url.Values) (*response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(view, params), nil)
	if err != nil {
		return nil, fmt.Errorf("subsonic: build request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// Surfaces context.Canceled / DeadlineExceeded wrapped by net/http.
		return nil, fmt.Errorf("subsonic: %s request: %w", view, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Drain a bounded amount so the connection can be reused, then fail.
		// The error is deliberately ignored: this is a best-effort drain for
		// connection reuse and we are about to discard the response anyway.
		_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
		return nil, fmt.Errorf("subsonic: %s: unexpected HTTP status %s", view, resp.Status)
	}

	env, err := decodeEnvelope(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("subsonic: %s: decode response: %w", view, err)
	}

	r := &env.Response
	if r.Status == "failed" {
		if r.Error != nil {
			return nil, &Error{Code: r.Error.Code, Message: r.Error.Message}
		}
		return nil, &Error{Code: CodeGeneric, Message: "request failed without an error body"}
	}
	if r.Status != "ok" {
		return nil, fmt.Errorf("subsonic: %s: unexpected response status %q", view, r.Status)
	}
	return r, nil
}

// Ping checks connectivity and credentials against the server. A nil error
// means the server answered with status "ok"; a *Error (e.g. code 40 wrong
// credentials) means it answered "failed".
func (c *Client) Ping(ctx context.Context) error {
	params, err := c.authParams()
	if err != nil {
		return err
	}
	_, err = c.doJSON(ctx, "ping", params)
	return err
}

// SearchLimits bounds how many of each category search3 returns. A zero or
// negative field omits the corresponding count parameter, letting the server
// apply its own default.
type SearchLimits struct {
	ArtistCount int
	AlbumCount  int
	SongCount   int
}

// Search runs a search3 query and returns the artist/album/song matches. An
// empty query is rejected before any network call.
func (c *Client) Search(ctx context.Context, query string, limits SearchLimits) (*SearchResults, error) {
	if strings.TrimSpace(query) == "" {
		return nil, errors.New("subsonic: Search query must not be empty")
	}

	params, err := c.authParams()
	if err != nil {
		return nil, err
	}
	params.Set("query", query)
	if limits.ArtistCount > 0 {
		params.Set("artistCount", strconv.Itoa(limits.ArtistCount))
	}
	if limits.AlbumCount > 0 {
		params.Set("albumCount", strconv.Itoa(limits.AlbumCount))
	}
	if limits.SongCount > 0 {
		params.Set("songCount", strconv.Itoa(limits.SongCount))
	}

	r, err := c.doJSON(ctx, "search3", params)
	if err != nil {
		return nil, err
	}

	var raw searchResult3
	if r.SearchResult3 != nil {
		raw = *r.SearchResult3
	}
	res := raw.toResults()
	return &res, nil
}

// CoverArt holds the bytes and content type of a fetched cover image.
type CoverArt struct {
	Data        []byte
	ContentType string
}

// GetCoverArt fetches the raw cover-art image for coverArtID. size, when > 0,
// requests a scaled (square, size-pixel) variant. Unlike the JSON endpoints
// this returns binary data; if the server hits an error it answers with a
// JSON envelope, which is decoded into a typed *Error.
func (c *Client) GetCoverArt(ctx context.Context, coverArtID string, size int) (*CoverArt, error) {
	if coverArtID == "" {
		return nil, errors.New("subsonic: GetCoverArt requires a cover art ID")
	}

	params, err := c.authParams()
	if err != nil {
		return nil, err
	}
	params.Set("id", coverArtID)
	if size > 0 {
		params.Set("size", strconv.Itoa(size))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("getCoverArt", params), nil)
	if err != nil {
		return nil, fmt.Errorf("subsonic: build getCoverArt request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("subsonic: getCoverArt request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Best-effort bounded drain so the connection can be reused; the
		// error is deliberately ignored as the response is discarded anyway.
		_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
		return nil, fmt.Errorf("subsonic: getCoverArt: unexpected HTTP status %s", resp.Status)
	}

	ct := resp.Header.Get("Content-Type")
	ctJSON := strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "text/json")

	// Defence in depth: on error the server returns the JSON envelope instead
	// of an image. Trust the Content-Type when it says JSON, but also sniff
	// the body: a misconfigured/buggy server can mislabel an error envelope
	// with an image content type. Buffer the body so peeking does not consume
	// the bytes we still need for a genuine image.
	br := bufio.NewReader(resp.Body)
	bodyLooksJSON := false
	if b, err := peekFirstNonSpace(br); err == nil && (b == '{' || b == '[') {
		bodyLooksJSON = true
	}

	if ctJSON || bodyLooksJSON {
		env, err := decodeEnvelope(br)
		if err != nil {
			return nil, fmt.Errorf("subsonic: getCoverArt: decode error envelope: %w", err)
		}
		if e := env.Response.Error; e != nil {
			return nil, &Error{Code: e.Code, Message: e.Message}
		}
		return nil, &Error{Code: CodeGeneric, Message: "getCoverArt failed without an error body"}
	}

	data, err := io.ReadAll(br)
	if err != nil {
		return nil, fmt.Errorf("subsonic: getCoverArt: read image: %w", err)
	}
	return &CoverArt{Data: data, ContentType: ct}, nil
}

// peekFirstNonSpace returns the first non-whitespace byte of br without
// consuming any bytes from it (a subsequent read still sees the full body).
// Leading ASCII whitespace is skipped so a server that pretty-prints or pads
// its JSON error envelope is still recognised. It peeks a small bounded
// window only; real image data (PNG/JPEG/etc.) never begins with '{' or '['
// after whitespace, so this cannot misclassify a genuine image.
func peekFirstNonSpace(br *bufio.Reader) (byte, error) {
	const window = 64
	for n := 1; n <= window; n++ {
		buf, err := br.Peek(n)
		if len(buf) == n {
			c := buf[n-1]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				continue
			}
			return c, nil
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, io.EOF
}

// StreamFormat selects the transcoding target for a stream URL.
type StreamFormat string

const (
	// StreamMP3 asks the server to transcode to MP3 (the Phase-1 default;
	// mpv consumes it and ffmpeg re-encodes downstream).
	StreamMP3 StreamFormat = "mp3"
	// StreamRaw asks the server to stream the original file untranscoded.
	StreamRaw StreamFormat = "raw"
)

// StreamOptions tunes a built stream URL.
type StreamOptions struct {
	// Format selects the transcoding target. Empty defaults to StreamMP3.
	Format StreamFormat
	// MaxBitRate, when > 0, caps the transcoded bitrate in kbps
	// (maxBitRate). Ignored for StreamRaw, which the server never
	// transcodes.
	MaxBitRate int
}

// StreamURL builds — but does not fetch — the authenticated stream endpoint
// URL for songID. The returned URL embeds a fresh salted token and is meant
// to be handed straight to mpv's loadfile. Because the salt is per-call the
// URL is single-use-ish; build it immediately before use.
func (c *Client) StreamURL(songID string, opts StreamOptions) (string, error) {
	if songID == "" {
		return "", errors.New("subsonic: StreamURL requires a song ID")
	}

	params, err := c.authParams()
	if err != nil {
		return "", err
	}
	params.Set("id", songID)

	format := opts.Format
	if format == "" {
		format = StreamMP3
	}
	params.Set("format", string(format))

	// maxBitRate only makes sense when the server is transcoding.
	if format != StreamRaw && opts.MaxBitRate > 0 {
		params.Set("maxBitRate", strconv.Itoa(opts.MaxBitRate))
	}

	return c.endpoint("stream", params), nil
}
