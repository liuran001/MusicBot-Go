package applemusic

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// catalogClient answers requests by path. Unknown paths are 404.
func catalogClient(token string, answer func(*http.Request) (int, string)) *Client {
	client := NewClient(token, "us", "en-US", time.Second, nil)
	client.developerToken = "developer-token"
	client.persistFunc = func(map[string]string) error { return nil }
	client.httpClient.Transport = qualityRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, body := answer(req)
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return client
}

func TestPlaylistFollowsEveryPage(t *testing.T) {
	const song = `{"id":"%","attributes":{"name":"Song","artistName":"Artist"},"relationships":{"artists":{"data":[{"id":"7","attributes":{"name":"Artist"}}]}}}`
	client := catalogClient("", func(req *http.Request) (int, string) {
		query := req.URL.Query()
		if query.Get("include[songs]") != "artists,albums" || query.Get("l") != "en-US" {
			t.Errorf("page lost its parameters: %s", req.URL)
		}
		switch query.Get("offset") {
		case "":
			return 200, `{"data":[{"id":"pl.x","attributes":{"name":"Mix"},"relationships":{"tracks":{"data":[` + strings.Replace(song, "%", "1", 1) + `],"next":"/v1/catalog/us/playlists/pl.x/tracks?offset=1"}}}]}`
		case "1":
			return 200, `{"data":[` + strings.Replace(song, "%", "2", 1) + `],"next":"/v1/catalog/us/playlists/pl.x/tracks?offset=2"}`
		default:
			return 200, `{"data":[` + strings.Replace(song, "%", "3", 1) + `]}`
		}
	})
	playlist, err := client.GetPlaylist(context.Background(), "pl.x")
	if err != nil {
		t.Fatal(err)
	}
	if playlist.TrackCount != 3 || playlist.Tracks[2].ID != "3" || playlist.Tracks[2].Artists[0].ID != "7" {
		t.Fatalf("playlist = %+v", playlist)
	}
}

func TestPagesNeverLeaveApple(t *testing.T) {
	for _, next := range []string{"https://evil.example/v1/catalog/us", "//evil.example/v1/x", "http://amp-api.music.apple.com/v1/x", "/other"} {
		if got, err := nextPageURL(next, nil); err == nil {
			t.Errorf("nextPageURL(%q) = %q, want an error", next, got)
		}
	}
	client := catalogClient("", func(*http.Request) (int, string) {
		return 200, `{"data":[],"next":"/v1/catalog/us/playlists/pl.x/tracks?offset=1"}`
	})
	resource := appleMusicResource{Relationships: &appleMusicRelationships{Tracks: &appleMusicResourceList{Next: "/v1/catalog/us/playlists/pl.x/tracks?offset=1"}}}
	if _, err := client.allTracks(context.Background(), resource, "en-US"); err == nil {
		t.Fatal("a repeating page link must end with an error")
	}
}

func TestLyricsUseAccountStorefrontAndFallBackToLines(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	client := catalogClient("token", func(req *http.Request) (int, string) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		switch req.URL.Path {
		case "/v1/me/storefront":
			return 200, `{"data":[{"id":"jp","attributes":{"defaultLanguageTag":"ja"}}]}`
		case "/v1/catalog/jp/songs/1/lyrics":
			return 200, `{"data":[{"attributes":{"ttml":"<tt/>"}}]}`
		default:
			return 404, `{}`
		}
	})
	if got, err := client.GetLyricsTTML(context.Background(), "1"); err != nil || got != "<tt/>" {
		t.Fatalf("lyrics = %q, %v", got, err)
	}
	want := "/v1/me/storefront /v1/catalog/jp/songs/1/syllable-lyrics /v1/catalog/jp/songs/1/lyrics"
	if got := strings.Join(paths, " "); got != want {
		t.Fatalf("requests = %s, want %s", got, want)
	}
}

func TestImportRejectsInvalidTokenAndKeepsLogin(t *testing.T) {
	client := catalogClient("old", func(req *http.Request) (int, string) {
		if req.URL.Path != "/v1/me/storefront" {
			t.Errorf("token check asked %s", req.URL.Path)
		}
		if req.Header.Get("media-user-token") == "bad" {
			return 403, `{}`
		}
		return 200, `{"data":[{"id":"cn","attributes":{"defaultLanguageTag":"zh-Hans-CN"}}]}`
	})
	saved := ""
	client.persistFunc = func(pairs map[string]string) error { saved = pairs["media_user_token"]; return nil }
	account := NewPlatform(client)

	if _, err := account.ImportCookie(context.Background(), "bad"); err == nil || saved != "" || client.MediaUserToken() != "old" {
		t.Fatalf("invalid token replaced the login: err=%v", err)
	}
	result, err := account.ImportCookie(context.Background(), "geo=CN; media-user-token=new")
	if err != nil || !result.Updated || saved != "new" || client.MediaUserToken() != "new" {
		t.Fatalf("import = %+v, %v", result, err)
	}
	if client.CurrentStorefront() != "cn" || client.CurrentLanguage() != "zh-Hans-CN" {
		t.Fatalf("storefront = %s, language = %s", client.CurrentStorefront(), client.CurrentLanguage())
	}
	client.SetMediaUserToken("bad")
	if check, _ := account.CheckCookie(context.Background()); check.OK {
		t.Fatal("expired token reported as valid")
	}
}

func TestEncryptedWebPlaybackIsNotDelivered(t *testing.T) {
	client := catalogClient("token", func(req *http.Request) (int, string) {
		if req.URL.Path == "/v1/me/storefront" {
			return 200, `{"data":[{"id":"us"}]}`
		}
		if req.URL.Host != "amp-api.music.apple.com" {
			t.Errorf("unexpected request to %s", req.URL.Host)
		}
		return 200, `{"data":[{"id":"1","attributes":{"name":"Song"}}]}`
	})
	if info, err := client.GetDownloadInfo(context.Background(), "1", platform.QualityHigh); err == nil {
		t.Fatalf("download = %+v, want unavailable", info)
	}
}
