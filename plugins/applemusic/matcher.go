package applemusic

import (
	"net/url"
	"regexp"
	"strings"
)

// URLMatcher matches Apple Music URLs and extracts track, playlist, album, and artist IDs.
type URLMatcher struct{}

var (
	appleNumericIDRe  = regexp.MustCompile(`^[0-9]+$`)
	applePlaylistIDRe = regexp.MustCompile(`^pl\.[A-Za-z0-9_-]+$`)
	appleStorefrontRe = regexp.MustCompile(`^[a-z]{2}$`)
)

func NewURLMatcher() *URLMatcher { return &URLMatcher{} }

func (m *URLMatcher) MatchURL(rawURL string) (trackID string, matched bool) {
	link, ok := parseAppleURL(rawURL)
	if !ok {
		return "", false
	}
	// ?i= or ?songId= carries the song of an album URL.
	if link.songID != "" {
		return link.songID, true
	}
	return link.numericID("song")
}

func (m *URLMatcher) MatchPlaylistURL(rawURL string) (playlistID string, matched bool) {
	link, ok := parseAppleURL(rawURL)
	if !ok {
		return "", false
	}
	// Albums are encoded as collections, unless the URL points at one song.
	if id, ok := link.numericID("album"); ok && link.songID == "" {
		return buildAlbumCollectionID(id), true
	}
	if link.kind == "playlist" && applePlaylistIDRe.MatchString(link.tail) {
		return link.tail, true
	}
	return "", false
}

func (m *URLMatcher) MatchArtistURL(rawURL string) (artistID string, matched bool) {
	link, ok := parseAppleURL(rawURL)
	if !ok {
		return "", false
	}
	return link.numericID("artist")
}

// appleLink is a parsed Apple Music URL:
// https://music.apple.com[/{storefront}]/{kind}[/{slug}]/{id}[?i={song}]
type appleLink struct {
	kind   string
	tail   string
	songID string
}

func (l appleLink) numericID(kind string) (string, bool) {
	// Old iTunes links write the ID as id123.
	id := strings.TrimPrefix(l.tail, "id")
	if l.kind != kind || !appleNumericIDRe.MatchString(id) {
		return "", false
	}
	return id, true
}

func parseAppleURL(rawURL string) (appleLink, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !isAppleMusicHost(parsed.Hostname()) {
		return appleLink{}, false
	}
	segments := strings.FieldsFunc(parsed.Path, func(r rune) bool { return r == '/' })
	if len(segments) > 1 && appleStorefrontRe.MatchString(segments[0]) {
		segments = segments[1:]
	}
	if len(segments) < 2 {
		return appleLink{}, false
	}
	link := appleLink{kind: strings.ToLower(segments[0]), tail: segments[len(segments)-1]}
	query := parsed.Query()
	for _, key := range []string{"i", "songId"} {
		if id := strings.TrimSpace(query.Get(key)); appleNumericIDRe.MatchString(id) {
			link.songID = id
			break
		}
	}
	return link, true
}

func isAppleMusicHost(host string) bool {
	host = strings.ToLower(host)
	for _, base := range []string{"music.apple.com", "itunes.apple.com"} {
		if host == base || strings.HasSuffix(host, "."+base) {
			return true
		}
	}
	return false
}
