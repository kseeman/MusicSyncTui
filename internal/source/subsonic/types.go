package subsonic

import "time"

// envelope is the standard Subsonic JSON wrapper: every JSON response is an
// object with a single "subsonic-response" key.
type envelope struct {
	Response response `json:"subsonic-response"`
}

// response is the common header present on every subsonic-response, plus the
// optional embedded payloads this client parses.
type response struct {
	Status        string         `json:"status"`
	Version       string         `json:"version"`
	Type          string         `json:"type"`
	ServerVersion string         `json:"serverVersion"`
	Error         *responseError `json:"error,omitempty"`

	SearchResult3 *searchResult3 `json:"searchResult3,omitempty"`
}

// responseError is the error object on a failed response.
type responseError struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// searchResult3 is the payload of a search3 call. Subsonic omits a category
// entirely when it has no matches, so all slices may be nil.
type searchResult3 struct {
	Artist []rawArtist `json:"artist"`
	Album  []rawAlbum  `json:"album"`
	Song   []rawSong   `json:"song"`
}

type rawArtist struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AlbumCount int    `json:"albumCount"`
	CoverArt   string `json:"coverArt"`
}

type rawAlbum struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Artist    string `json:"artist"`
	ArtistID  string `json:"artistId"`
	SongCount int    `json:"songCount"`
	// Duration is the album length in whole seconds.
	Duration int    `json:"duration"`
	Year     int    `json:"year"`
	CoverArt string `json:"coverArt"`
}

type rawSong struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Album    string `json:"album"`
	AlbumID  string `json:"albumId"`
	Artist   string `json:"artist"`
	ArtistID string `json:"artistId"`
	// Duration is the track length in whole seconds.
	Duration    int    `json:"duration"`
	Track       int    `json:"track"`
	Year        int    `json:"year"`
	Suffix      string `json:"suffix"`
	BitRate     int    `json:"bitRate"`
	CoverArt    string `json:"coverArt"`
	ContentType string `json:"contentType"`
}

// Artist is a search artist result.
type Artist struct {
	ID         string
	Name       string
	AlbumCount int
	CoverArt   string
}

// Album is a search album result.
type Album struct {
	ID        string
	Name      string
	Artist    string
	ArtistID  string
	SongCount int
	Duration  time.Duration
	Year      int
	CoverArt  string
}

// Song is a search song (track) result. ID is what StreamURL and the room
// queue use to address the track.
type Song struct {
	ID          string
	Title       string
	Album       string
	AlbumID     string
	Artist      string
	ArtistID    string
	Duration    time.Duration
	Track       int
	Year        int
	Suffix      string
	BitRate     int
	CoverArt    string
	ContentType string
}

// SearchResults groups the three result categories of a search3 call. Any
// category with no matches is an empty (non-nil) slice.
type SearchResults struct {
	Artists []Artist
	Albums  []Album
	Songs   []Song
}

func (r searchResult3) toResults() SearchResults {
	out := SearchResults{
		Artists: make([]Artist, 0, len(r.Artist)),
		Albums:  make([]Album, 0, len(r.Album)),
		Songs:   make([]Song, 0, len(r.Song)),
	}
	for _, a := range r.Artist {
		out.Artists = append(out.Artists, Artist{
			ID:         a.ID,
			Name:       a.Name,
			AlbumCount: a.AlbumCount,
			CoverArt:   a.CoverArt,
		})
	}
	for _, a := range r.Album {
		out.Albums = append(out.Albums, Album{
			ID:        a.ID,
			Name:      a.Name,
			Artist:    a.Artist,
			ArtistID:  a.ArtistID,
			SongCount: a.SongCount,
			Duration:  time.Duration(a.Duration) * time.Second,
			Year:      a.Year,
			CoverArt:  a.CoverArt,
		})
	}
	for _, s := range r.Song {
		out.Songs = append(out.Songs, Song{
			ID:          s.ID,
			Title:       s.Title,
			Album:       s.Album,
			AlbumID:     s.AlbumID,
			Artist:      s.Artist,
			ArtistID:    s.ArtistID,
			Duration:    time.Duration(s.Duration) * time.Second,
			Track:       s.Track,
			Year:        s.Year,
			Suffix:      s.Suffix,
			BitRate:     s.BitRate,
			CoverArt:    s.CoverArt,
			ContentType: s.ContentType,
		})
	}
	return out
}
