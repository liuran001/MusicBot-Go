package soda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// newEndpointsUnavailable lets the tests of the older endpoints skip the car
// search and media-player, which are tried first and covered in this file.
func newEndpointsUnavailable(req *http.Request) *http.Response {
	if req.URL.Path != "/luna/media-player" && req.URL.Path != "/api/luna/v1/platform/search/" {
		return nil
	}
	resp := sodaHTTPResponse(req, "")
	resp.StatusCode = http.StatusServiceUnavailable
	return resp
}

func TestSearchUsesCarEndpointWithoutAccount(t *testing.T) {
	var cursors []string
	client := &Client{
		cookie: "sessionid=private",
		httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "open.douyin.com" {
				t.Fatalf("unexpected request %s", req.URL)
			}
			if req.Header.Get("Cookie") != "" {
				t.Fatal("account cookie sent to the public search")
			}
			var body struct {
				Cursor string `json:"cursor"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			cursors = append(cursors, body.Cursor)
			row := func(id string) string {
				return `{"entity":{"track":{"base_info":{"id":"` + id + `","name":"欧若拉","duration_ms":254291},"related_info":{"artist_links":[{"id":"9","name":"张韶涵"}],"album_link":{"id":"8","name":"欧若拉"}},"display_info":{"cover_url":{"urls":["https://p3-luna.douyinpic.com/img/"],"uri":"tos/cover","template_prefix":"tplv"}}}}}`
			}
			if body.Cursor == "0" {
				return sodaHTTPResponse(req, `{"err_no":0,"data":{"extra":{"empty_search":2},"result_groups":[{"has_more":true,"next_cursor":"20","data":[`+row("1")+`,`+row("2")+`]}]}}`), nil
			}
			return sodaHTTPResponse(req, `{"err_no":0,"data":{"result_groups":[{"has_more":false,"data":[`+row("2")+`,`+row("3")+`]}]}}`), nil
		})},
	}
	tracks, err := client.Search(context.Background(), "欧若拉", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 3 || tracks[2].ID != "3" || strings.Join(cursors, ",") != "0,20" {
		t.Fatalf("tracks=%d cursors=%v, want 3 unique tracks from two pages", len(tracks), cursors)
	}
	first := tracks[0]
	if first.Title != "欧若拉" || first.Artists[0].Name != "张韶涵" || first.Album.ID != "8" || first.Duration != 254*time.Second || !strings.Contains(first.CoverURL, "tos/cover") {
		t.Fatalf("track = %+v", first)
	}
}

func mediaPlayerBody(modelType int, duration float64, streams ...string) string {
	list := make([]map[string]any, 0, len(streams))
	for _, stream := range streams {
		quality, codec, _ := strings.Cut(stream, "/")
		list = append(list, map[string]any{
			"main_url":     "https://cdn.example/" + quality,
			"backup_url":   "https://backup.example/" + quality,
			"video_meta":   map[string]any{"quality": quality, "codec_type": codec, "bitrate": map[string]int{"flac": 900000}[codec] + 321000, "size": 1000},
			"encrypt_info": map[string]any{"spade_a": "key-" + quality},
		})
	}
	model, _ := json.Marshal(map[string]any{"video_duration": duration, "video_list": list})
	body, _ := json.Marshal(map[string]any{"player_infos": []any{map[string]any{"video_model": string(model), "video_model_type": modelType}}})
	return string(body)
}

func TestMediaPlayerPicksRequestedTier(t *testing.T) {
	tests := []struct {
		name    string
		streams []string
		request platform.Quality
		url     string
		quality platform.Quality
	}{
		{"lossless", []string{"higher/aac", "highest/aac", "lossless/flac", "hi_res/aac"}, platform.QualityLossless, "lossless", platform.QualityLossless},
		{"lossy hi_res loses to FLAC", []string{"lossless/flac", "hi_res/aac", "spatial/aac"}, platform.QualityHiRes, "lossless", platform.QualityLossless},
		{"real hi_res wins", []string{"lossless/flac", "hi_res/flac"}, platform.QualityHiRes, "hi_res", platform.QualityHiRes},
		{"high never becomes FLAC", []string{"medium/aac", "higher/aac", "lossless/flac"}, platform.QualityHigh, "higher", platform.QualityHigh},
		{"hi_res AAC is not hi-res", []string{"higher/aac", "hi_res/aac"}, platform.QualityHiRes, "hi_res", platform.QualityHigh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/luna/media-player" || req.URL.Query().Get("media_id") != "1" {
					t.Fatalf("unexpected request %s", req.URL)
				}
				return sodaHTTPResponse(req, mediaPlayerBody(sodaModelFull, 180, tt.streams...)), nil
			})}}
			info, err := client.FetchDownloadInfo(context.Background(), "1", tt.request)
			if err != nil {
				t.Fatal(err)
			}
			if info.URL != "https://cdn.example/"+tt.url || info.Quality != tt.quality {
				t.Fatalf("got %s %s, want %s %s", info.URL, info.Quality, tt.url, tt.quality)
			}
			if len(info.CandidateURLs) != 1 || info.Headers["X-Soda-Play-Auth"] != "key-"+tt.url {
				t.Fatalf("backup or key lost: %+v", info)
			}
		})
	}
}

func TestMediaPlayerNeverServesClips(t *testing.T) {
	for _, modelType := range []int{sodaModelPreview, 0} {
		t.Run(fmt.Sprint("type ", modelType), func(t *testing.T) {
			client := &Client{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/luna/media-player":
					return sodaHTTPResponse(req, mediaPlayerBody(modelType, 60, "highest/aac")), nil
				case "/luna/h5/seo_track":
					return sodaHTTPResponse(req, `{"seo_track":{"track":{"id":"1","duration":217000}}}`), nil
				default:
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				}
			})}}
			if info, err := client.fetchMediaPlayer(context.Background(), "1", platform.QualityHigh, ""); !errors.Is(err, platform.ErrIncompleteAudio) {
				t.Fatalf("got %+v, %v, want ErrIncompleteAudio", info, err)
			}
		})
	}
}

func TestPCDeviceStaysWithTheLogin(t *testing.T) {
	device := func(cookie string) string {
		id, iid := (&Client{cookie: cookie}).pcDevice()
		if len(id) != 19 || len(iid) != 16 {
			t.Fatalf("device %q iid %q have the wrong length", id, iid)
		}
		return id + iid
	}
	if device("sessionid=a; ttwid=1") != device("ttwid=2; sessionid=a") {
		t.Fatal("the same login got two devices")
	}
	if device("sessionid=a") == device("sessionid=b") || device("") != device("") {
		t.Fatal("devices must differ between logins and stay fixed without one")
	}
}

func TestReadMediaTimesOutOnSilenceOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 6; i++ {
			_, _ = w.Write(bytes.Repeat([]byte("x"), 10))
			w.(http.Flusher).Flush()
			if r.URL.Path == "/dead" {
				<-r.Context().Done()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer server.Close()
	client := &Client{httpClient: &http.Client{Timeout: 300 * time.Millisecond}}
	read := func(path string) ([]byte, error) {
		req, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
		return client.readMedia(req)
	}
	if data, err := read("/slow"); err != nil || len(data) != 60 {
		t.Fatalf("slow but steady download: %d bytes, %v", len(data), err)
	}
	if _, err := read("/dead"); !errors.Is(err, errSodaDownloadStalled) {
		t.Fatalf("dead node error = %v", err)
	}
}
