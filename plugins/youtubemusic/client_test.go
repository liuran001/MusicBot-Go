package youtubemusic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

const (
	testVideoID       = "PvcPUpVSJFc"
	testBotFlagged    = `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you’re not a bot"}}`
	testUnplayable    = `{"playabilityStatus":{"status":"UNPLAYABLE","reason":"This video is not available"},"videoDetails":{"videoId":"PvcPUpVSJFc","title":"Song"}}`
	testMissingVideo  = `{"playabilityStatus":{"status":"ERROR","reason":"This video is unavailable"}}`
	testPlayableVideo = `{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"PvcPUpVSJFc","title":"Song","author":"Artist - Topic","lengthSeconds":"247"},"streamingData":{"adaptiveFormats":[{"itag":140,"url":"https://media.example/audio","mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":130000,"contentLength":"3995424"}]}}`
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newPlayerTestClient answers watch-page fetches with a fresh visitor ID each
// time and delegates /player calls to answer(clientName, visitorID).
func newPlayerTestClient(t *testing.T, answer func(clientName, visitor string) (int, string)) (*Client, *[]string) {
	t.Helper()
	calls := &[]string{}
	visitors := 0
	c := NewClient("", 0, nil)
	c.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		if strings.HasSuffix(r.URL.Path, "/player") {
			var req playerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode player request: %v", err)
			}
			info := req.Context.Client
			visitor := r.Header.Get("X-Goog-Visitor-Id")
			if visitor != info.VisitorData {
				t.Errorf("visitor header %q != context %q", visitor, info.VisitorData)
			}
			if got := r.Header.Get("User-Agent"); got != info.UserAgent {
				t.Errorf("User-Agent header %q != context %q", got, info.UserAgent)
			}
			if got := r.Header.Get("X-YouTube-Client-Version"); got != info.ClientVersion {
				t.Errorf("client version header %q != context %q", got, info.ClientVersion)
			}
			*calls = append(*calls, info.ClientName+"/"+visitor)
			status, body = answer(info.ClientName, visitor)
		} else {
			visitors++
			body = fmt.Sprintf(`{"visitorData":"v%d"}`, visitors)
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	return c, calls
}

func TestPlayerUsesFirstWorkingClient(t *testing.T) {
	c, calls := newPlayerTestClient(t, func(string, string) (int, string) { return 200, testPlayableVideo })
	info, err := c.GetDownloadInfo(context.Background(), testVideoID, platform.QualityHigh)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*calls, ","); got != "IOS_PRODUCER/v1" {
		t.Fatalf("player calls = %s", got)
	}
	if info.Format != "m4a" || info.Size != 3995424 || info.MaxChunkSize != googleVideoMaxChunk {
		t.Fatalf("unexpected download info: %+v", info)
	}
	if got := info.Headers["User-Agent"]; got != playerClients[0].info.UserAgent {
		t.Fatalf("stream User-Agent = %q", got)
	}
}

// The stream must be fetched as the client that obtained it, not the first one.
func TestPlayerFallsBackToNextClient(t *testing.T) {
	for name, first := range map[string]struct {
		status int
		body   string
	}{
		"unplayable": {200, testUnplayable},
		"http error": {400, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			c, calls := newPlayerTestClient(t, func(clientName, _ string) (int, string) {
				if clientName == "IOS_PRODUCER" {
					return first.status, first.body
				}
				return 200, testPlayableVideo
			})
			info, err := c.GetDownloadInfo(context.Background(), testVideoID, platform.QualityHigh)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(*calls, ","); got != "IOS_PRODUCER/v1,VISIONOS/v1" {
				t.Fatalf("player calls = %s", got)
			}
			if got := info.Headers["User-Agent"]; got != playerClients[1].info.UserAgent {
				t.Fatalf("stream User-Agent = %q", got)
			}
		})
	}
}

func TestPlayerRefreshesStaleVisitorOnce(t *testing.T) {
	c, calls := newPlayerTestClient(t, func(_, visitor string) (int, string) {
		if visitor == "v1" {
			return 200, testBotFlagged
		}
		return 200, testPlayableVideo
	})
	track, err := c.GetTrack(context.Background(), testVideoID)
	if err != nil {
		t.Fatal(err)
	}
	if track.Title != "Song" || track.Artists[0].Name != "Artist" {
		t.Fatalf("unexpected track: %+v", track)
	}
	if got := strings.Join(*calls, ","); got != "IOS_PRODUCER/v1,IOS_PRODUCER/v2" {
		t.Fatalf("player calls = %s", got)
	}
}

func TestGetTrackErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
		calls      string
	}{
		// A bot-flag says nothing about whether the video exists.
		{"bot flagged", testBotFlagged, 200, platform.ErrUnavailable, "IOS_PRODUCER/v1,IOS_PRODUCER/v2,VISIONOS/v2"},
		{"missing", testMissingVideo, 200, platform.ErrNotFound, "IOS_PRODUCER/v1,VISIONOS/v1"},
		{"rate limited", `{}`, 429, platform.ErrRateLimited, "IOS_PRODUCER/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, calls := newPlayerTestClient(t, func(string, string) (int, string) { return tc.status, tc.body })
			if _, err := c.GetTrack(context.Background(), testVideoID); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got := strings.Join(*calls, ","); got != tc.calls {
				t.Fatalf("player calls = %s, want %s", got, tc.calls)
			}
		})
	}
}

// Details stay usable even when no client can stream the video.
func TestGetTrackKeepsDetailsOfUnplayableVideo(t *testing.T) {
	c, _ := newPlayerTestClient(t, func(clientName, _ string) (int, string) {
		if clientName == "VISIONOS" {
			return 200, testUnplayable
		}
		return 200, testMissingVideo
	})
	track, err := c.GetTrack(context.Background(), testVideoID)
	if err != nil || track.Title != "Song" {
		t.Fatalf("track = %+v, err = %v", track, err)
	}
}
