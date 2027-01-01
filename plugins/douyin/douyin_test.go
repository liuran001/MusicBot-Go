package douyin

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

func TestURLMatcherMatchURL(t *testing.T) {
	matcher := NewURLMatcher()
	tests := []struct {
		url    string
		wantID string
		ok     bool
	}{
		{"https://www.douyin.com/music/7687226746303580947", "7687226746303580947", true},
		{"https://www.douyin.com/music/7687226746303580947/?previous_page=app_code_link", "7687226746303580947", true},
		{"https://www.iesdouyin.com/share/music/7687226746303580947?from_ssr=1", "7687226746303580947", true},
		{"https://m.douyin.com/share/music/7424808309091224357", "7424808309091224357", true},
		{"https://www.douyin.com/video/7463740532703907129", "", false},
		{"https://music.douyin.com/qishui/share/track?track_id=987654321", "", false},
		{"https://www.douyin.com/music/abc", "", false},
		{"https://fakedouyin.com/music/7687226746303580947", "", false},
	}
	for _, tt := range tests {
		gotID, gotOK := matcher.MatchURL(tt.url)
		if gotID != tt.wantID || gotOK != tt.ok {
			t.Fatalf("MatchURL(%q) = (%q,%v), want (%q,%v)", tt.url, gotID, gotOK, tt.wantID, tt.ok)
		}
	}
}

func TestTextMatcherMatchText(t *testing.T) {
	matcher := NewTextMatcher()
	tests := []struct {
		text   string
		wantID string
		ok     bool
	}{
		{"douyin:7687226746303580947", "7687226746303580947", true},
		{"抖音：7687226746303580947", "7687226746303580947", true},
		{"@小鱼儿嘤嘤创作的原声 https://www.douyin.com/music/7687226746303580947，快来听", "7687226746303580947", true},
		{"7687226746303580947", "", false},
		{"soda:7687226746303580947", "", false},
		{"https://www.douyin.com/video/7463740532703907129", "", false},
	}
	for _, tt := range tests {
		gotID, gotOK := matcher.MatchText(tt.text)
		if gotID != tt.wantID || gotOK != tt.ok {
			t.Fatalf("MatchText(%q) = (%q,%v), want (%q,%v)", tt.text, gotID, gotOK, tt.wantID, tt.ok)
		}
	}
}

// 精简自 2026-09 实测的 /aweme/v1/web/music/detail/ 响应。
const originalSoundResponse = `{"status_code":0,"msg":"success","music_info":{
	"id":7687226746303580947,"id_str":"7687226746303580947","mid":"7687226746303580947",
	"title":"@小鱼儿嘤嘤创作的原声","author":"小鱼儿嘤嘤","owner_nickname":"小鱼儿嘤嘤",
	"sec_uid":"MS4wLjABAAAAwZ0IZkEVZ22rfhY1bd_S3-eMlBJlnpEcsoKO_zGRtug",
	"duration":84,"is_original_sound":true,"is_pgc":false,"prevent_download":false,
	"cover_hd":{"uri":"1080x1080/aweme-avatar/x","url_list":["https://p3-pc.douyinpic.com/aweme/1080x1080/aweme-avatar/x.jpeg"]},
	"play_url":{"uri":"https://sf11-cdn-tos.douyinstatic.com/obj/ies-music/7687226786569964342.mp3","url_key":"7687226746303580947",
		"url_list":["https://sf11-cdn-tos.douyinstatic.com/obj/ies-music/7687226786569964342.mp3","https://sf6-cdn-tos.douyinstatic.com/obj/ies-music/7687226786569964342.mp3"]}
}}`

const (
	testRegisterPath = "/ttwid/union/register/"
	testHomePath     = "/"
	testDetailPath   = "/aweme/v1/web/music/detail/"
	testTTWID        = "test-ttwid"
	testUIFID        = "test-uifid"
)

type testRequestCounts struct {
	register atomic.Int32
	home     atomic.Int32
	detail   atomic.Int32
}

func newClientForServer(server *httptest.Server) *Client {
	client := NewClient(server.Client(), 5*time.Second)
	client.registerURL = server.URL + testRegisterPath
	client.homeURL = server.URL + testHomePath
	client.detailURL = server.URL + testDetailPath
	return client
}

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	client, _ := newTestClientWithCounts(t, handler)
	return client
}

func newTestClientWithCounts(t *testing.T, handler http.HandlerFunc) (*Client, *testRequestCounts) {
	t.Helper()
	counts := &testRequestCounts{}
	mux := http.NewServeMux()
	mux.HandleFunc(testRegisterPath, func(w http.ResponseWriter, r *http.Request) {
		counts.register.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("register method = %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read register body: %v", err)
		}
		const wantBody = `{"region":"cn","aid":1768,"needFid":false,"service":"www.douyin.com","migrate_info":{"ticket":"","source":"node"},"cbUrlProtocol":"https","union":true}`
		if string(body) != wantBody {
			t.Errorf("register body = %s", body)
		}
		// The jar must not treat this .bytedance.com cookie as a douyin.com cookie.
		http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: testTTWID, Domain: ".bytedance.com", Path: "/", Secure: true})
		_, _ = w.Write([]byte(`{"status_code":0}`))
	})
	mux.HandleFunc(testDetailPath, func(w http.ResponseWriter, r *http.Request) {
		counts.detail.Add(1)
		handler(w, r)
	})
	mux.HandleFunc(testHomePath, func(w http.ResponseWriter, r *http.Request) {
		counts.home.Add(1)
		cookie, err := r.Cookie("ttwid")
		if err != nil || cookie.Value != testTTWID {
			t.Errorf("home ttwid cookie = %v, %v", cookie, err)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("x-tt-trace-host", testUIFID)
		http.SetCookie(w, &http.Cookie{Name: "home_session", Value: "test-home-session", Path: "/"})
		_, _ = w.Write([]byte(`<html></html>`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return newClientForServer(server), counts
}

func singleRequestCookie(r *http.Request, name string) (string, error) {
	var values []string
	for _, cookie := range r.Cookies() {
		if cookie.Name == name {
			values = append(values, cookie.Value)
		}
	}
	if len(values) != 1 {
		return "", fmt.Errorf("cookie %s count = %d", name, len(values))
	}
	return values[0], nil
}

func validateSignedMusicDetailRequest(r *http.Request, musicID, wantTTWID, wantUIFID string) error {
	if r.Method != http.MethodGet {
		return fmt.Errorf("method = %s", r.Method)
	}
	query := r.URL.Query()
	if len(query) != 5 {
		return fmt.Errorf("query is not minimal: %v", query)
	}
	if got := query.Get("aid"); got != "6383" {
		return fmt.Errorf("aid = %q", got)
	}
	if got := query.Get("music_id"); got != musicID {
		return fmt.Errorf("music_id = %q", got)
	}
	if got := query.Get("uifid"); got != wantUIFID || r.Header.Get("uifid") != wantUIFID {
		return fmt.Errorf("uifid query/header = %q/%q", got, r.Header.Get("uifid"))
	}
	timestampText := query.Get("timestamp")
	timestamp, err := strconv.ParseInt(timestampText, 10, 64)
	if err != nil {
		return fmt.Errorf("timestamp = %q: %w", timestampText, err)
	}
	if now := time.Now().Unix(); timestamp < now-30 || timestamp > now+30 {
		return fmt.Errorf("timestamp = %d, now = %d", timestamp, now)
	}
	encoded := "aid=6383&music_id=" + url.QueryEscape(musicID) +
		"&uifid=" + url.QueryEscape(wantUIFID) + "&timestamp=" + timestampText
	digest := md5.Sum([]byte(wantUIFID + "_" + timestampText + "_A96D855A08C0A9707F8BEF0D9A527E4E_" + encoded))
	wantSignature := hex.EncodeToString(digest[:])
	if got := query.Get("x-secsdk-web-signature"); got != wantSignature {
		return fmt.Errorf("signature = %q, want %q", got, wantSignature)
	}
	if wantRawQuery := encoded + "&x-secsdk-web-signature=" + wantSignature; r.URL.RawQuery != wantRawQuery {
		return fmt.Errorf("raw query = %q, want %q", r.URL.RawQuery, wantRawQuery)
	}
	if got := r.Header.Get("Referer"); got != "https://www.douyin.com/music/"+musicID {
		return fmt.Errorf("referer = %q", got)
	}
	if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "Mozilla/5.0") || !strings.Contains(ua, "Chrome/") {
		return fmt.Errorf("user agent = %q", ua)
	}
	if got, err := singleRequestCookie(r, "ttwid"); err != nil || got != wantTTWID {
		return fmt.Errorf("ttwid = %q, %v", got, err)
	}
	passport, err := singleRequestCookie(r, "passport_csrf_token")
	if err != nil {
		return err
	}
	if len(passport) != 32 {
		return fmt.Errorf("passport_csrf_token length = %d", len(passport))
	}
	if _, err := hex.DecodeString(passport); err != nil {
		return fmt.Errorf("passport_csrf_token is not hex: %w", err)
	}
	if got, err := singleRequestCookie(r, "home_session"); err != nil || got != "test-home-session" {
		return fmt.Errorf("home_session = %q, %v", got, err)
	}
	return nil
}

func TestClientGetTrackAndDownloadInfo(t *testing.T) {
	var requests atomic.Int32
	client, counts := newTestClientWithCounts(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if err := validateSignedMusicDetailRequest(r, "7687226746303580947", testTTWID, testUIFID); err != nil {
			// Reject legacy unsigned or incorrectly signed requests like the upstream endpoint.
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(originalSoundResponse))
	})
	ctx := context.Background()

	track, err := client.GetTrack(ctx, "7687226746303580947")
	if err != nil {
		t.Fatalf("GetTrack: %v", err)
	}
	if track.ID != "7687226746303580947" || track.Platform != platformName || track.Title != "@小鱼儿嘤嘤创作的原声" {
		t.Fatalf("unexpected track: %+v", track)
	}
	if track.Duration != 84*time.Second {
		t.Fatalf("duration = %v", track.Duration)
	}
	if track.URL != "https://www.douyin.com/music/7687226746303580947" || !strings.HasSuffix(track.CoverURL, ".jpeg") {
		t.Fatalf("unexpected links: url=%q cover=%q", track.URL, track.CoverURL)
	}
	if len(track.Artists) != 1 || track.Artists[0].Name != "小鱼儿嘤嘤" || !strings.HasPrefix(track.Artists[0].URL, "https://www.douyin.com/user/MS4w") {
		t.Fatalf("unexpected artists: %+v", track.Artists)
	}

	info, err := client.FetchDownloadInfo(ctx, "7687226746303580947", platform.QualityHiRes)
	if err != nil {
		t.Fatalf("FetchDownloadInfo: %v", err)
	}
	if info.URL != "https://sf11-cdn-tos.douyinstatic.com/obj/ies-music/7687226786569964342.mp3" {
		t.Fatalf("url = %q", info.URL)
	}
	if len(info.CandidateURLs) != 1 || !strings.Contains(info.CandidateURLs[0], "sf6-cdn-tos") {
		t.Fatalf("candidates = %v", info.CandidateURLs)
	}
	if info.Format != "mp3" || info.Quality != platform.QualityStandard || info.Bitrate != douyinNominalBitrate {
		t.Fatalf("unexpected info: %+v", info)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("detail requests = %d, want 1 (cached)", got)
	}
	if counts.register.Load() != 1 || counts.home.Load() != 1 || counts.detail.Load() != 1 {
		t.Fatalf("protocol requests = register:%d home:%d detail:%d, want one each", counts.register.Load(), counts.home.Load(), counts.detail.Load())
	}
}

func TestClientRejectsUnavailableMusic(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{"not found", `{"status_code":0,"music_info":null}`, platform.ErrNotFound},
		{"no play url", `{"status_code":0,"music_info":{"id_str":"7000000000000000001","duration":60,"play_url":{"url_list":[]}}}`, platform.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := client.FetchDownloadInfo(context.Background(), "7000000000000000001", platform.QualityStandard)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestClientUsesAudioReturnedWithPolicyFlags(t *testing.T) {
	for _, flag := range []string{"is_pgc", "prevent_download"} {
		t.Run(flag, func(t *testing.T) {
			body := `{"status_code":0,"music_info":{"id_str":"7000000000000000001","duration":60,"` + flag + `":true,"play_url":{"url_list":["https://sf6-cdn-tos.douyinstatic.com/obj/ies-music/a.mp3"]}}}`
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			})
			info, err := client.FetchDownloadInfo(context.Background(), "7000000000000000001", platform.QualityStandard)
			if err != nil {
				t.Fatalf("FetchDownloadInfo: %v", err)
			}
			if info.URL != "https://sf6-cdn-tos.douyinstatic.com/obj/ies-music/a.mp3" {
				t.Fatalf("url = %q", info.URL)
			}
		})
	}
}

func TestClientReportsUpstreamErrors(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if _, err := client.GetTrack(context.Background(), "7687226746303580947"); !errors.Is(err, platform.ErrRateLimited) {
		t.Fatalf("err = %v, want rate limited", err)
	}

	client = newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status_code":8,"status_msg":"blocked"}`))
	})
	if _, err := client.GetTrack(context.Background(), "7687226746303580947"); err == nil || !strings.Contains(err.Error(), "status_code=8") {
		t.Fatalf("err = %v, want status_code error", err)
	}
}

func TestClientGuestIdentityInitializationFailure(t *testing.T) {
	var registerRequests, homeRequests, detailRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testRegisterPath:
			registerRequests.Add(1)
			http.Error(w, "unavailable", http.StatusBadGateway)
		case testHomePath:
			homeRequests.Add(1)
			w.Header().Set("x-tt-trace-host", testUIFID)
		case testDetailPath:
			detailRequests.Add(1)
			_, _ = w.Write([]byte(originalSoundResponse))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client := newClientForServer(server)

	_, err := client.GetTrack(context.Background(), "7687226746303580947")
	if err == nil || !strings.Contains(err.Error(), "register guest identity status=502") {
		t.Fatalf("err = %v, want register failure", err)
	}
	if registerRequests.Load() != 1 || homeRequests.Load() != 0 || detailRequests.Load() != 0 {
		t.Fatalf("requests = register:%d home:%d detail:%d", registerRequests.Load(), homeRequests.Load(), detailRequests.Load())
	}
}

func TestClientRefreshesGuestIdentityOnceOnForbidden(t *testing.T) {
	tests := []struct {
		name         string
		secondStatus int
		wantError    bool
	}{
		{name: "refresh succeeds", secondStatus: http.StatusOK},
		{name: "persistent forbidden stops after refresh", secondStatus: http.StatusForbidden, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var registerRequests, homeRequests, detailRequests atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc(testRegisterPath, func(w http.ResponseWriter, r *http.Request) {
				generation := registerRequests.Add(1)
				http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: fmt.Sprintf("ttwid-%d", generation), Domain: ".bytedance.com", Path: "/", Secure: true})
				_, _ = w.Write([]byte(`{"status_code":0}`))
			})
			mux.HandleFunc(testDetailPath, func(w http.ResponseWriter, r *http.Request) {
				generation := int(detailRequests.Add(1))
				if generation > 2 {
					t.Errorf("unexpected extra detail request %d", generation)
					http.Error(w, "too many retries", http.StatusInternalServerError)
					return
				}
				if err := validateSignedMusicDetailRequest(r, "7687226746303580947", fmt.Sprintf("ttwid-%d", generation), fmt.Sprintf("uifid-%d", generation)); err != nil {
					http.Error(w, err.Error(), http.StatusForbidden)
					return
				}
				if generation == 1 {
					http.Error(w, "stale identity", http.StatusForbidden)
					return
				}
				if tt.secondStatus != http.StatusOK {
					w.WriteHeader(tt.secondStatus)
					return
				}
				_, _ = w.Write([]byte(originalSoundResponse))
			})
			mux.HandleFunc(testHomePath, func(w http.ResponseWriter, r *http.Request) {
				generation := homeRequests.Add(1)
				cookie, err := r.Cookie("ttwid")
				if err != nil || cookie.Value != fmt.Sprintf("ttwid-%d", generation) {
					t.Errorf("home generation %d ttwid cookie = %v, %v", generation, cookie, err)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.Header().Set("x-tt-trace-host", fmt.Sprintf("uifid-%d", generation))
				http.SetCookie(w, &http.Cookie{Name: "home_session", Value: "test-home-session", Path: "/"})
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			client := newClientForServer(server)

			_, err := client.GetTrack(context.Background(), "7687226746303580947")
			if tt.wantError {
				if err == nil || !strings.Contains(err.Error(), "music detail status=403") {
					t.Fatalf("err = %v, want final 403", err)
				}
			} else if err != nil {
				t.Fatalf("GetTrack after refresh: %v", err)
			}
			if registerRequests.Load() != 2 || homeRequests.Load() != 2 || detailRequests.Load() != 2 {
				t.Fatalf("requests = register:%d home:%d detail:%d, want exactly two each", registerRequests.Load(), homeRequests.Load(), detailRequests.Load())
			}
		})
	}
}

func TestPlatformMetadata(t *testing.T) {
	p := NewPlatform(NewClient(nil, 0))
	if p.SupportsSearch() || !p.SupportsDownload() {
		t.Fatalf("capabilities = %+v", p.Capabilities())
	}
	if hosts := p.ShortLinkHosts(); len(hosts) != 1 || hosts[0] != "v.douyin.com" {
		t.Fatalf("short link hosts = %v", hosts)
	}
	if _, err := p.Search(context.Background(), "x", 1); !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("search err = %v", err)
	}
}
