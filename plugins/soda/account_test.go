package soda

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

const sodaTestProfile = `{"status_code":0,"my_info":{"id":"12345678","nickname":"Tester","vip_stage":"svip"}}`

// sodaTestConfig stands in for the plugin section of the config file.
type sodaTestConfig map[string]string

func (cfg sodaTestConfig) client(handle func(*http.Request) (*http.Response, error)) *Client {
	client := &Client{httpClient: &http.Client{Transport: roundTripFunc(handle)}}
	client.loadLogin(func(key string) string { return cfg[key] })
	client.persistFunc = func(pairs map[string]string) error {
		for key, value := range pairs {
			cfg[key] = value
		}
		return nil
	}
	return client
}

func fastSodaPolling(t *testing.T) {
	interval, limited, restore := sodaQRInterval, sodaQRRateLimitDelay, sodaRestoreRetryDelay
	sodaQRInterval, sodaQRRateLimitDelay, sodaRestoreRetryDelay = time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { sodaQRInterval, sodaQRRateLimitDelay, sodaRestoreRetryDelay = interval, limited, restore })
}

func wantSodaValues(t *testing.T, where string, got url.Values, want map[string]string) {
	t.Helper()
	for key, value := range want {
		if values, ok := got[key]; !ok || values[0] != value {
			t.Errorf("%s: %s = %q, want %q", where, key, values, value)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%s: sent %d parameters, want %d: %v", where, len(got), len(want), got)
	}
}

func runSodaQR(t *testing.T, client *Client) []platform.QRLoginUpdate {
	t.Helper()
	session, err := NewPlatform(client).StartQRLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var updates []platform.QRLoginUpdate
	session.Poll(context.Background(), func(update platform.QRLoginUpdate, err error) {
		if err != nil {
			t.Fatal(err)
		}
		updates = append(updates, update)
	})
	if len(updates) == 0 || !updates[len(updates)-1].Final {
		t.Fatalf("login did not end: %+v", updates)
	}
	return updates
}

// One wrong parameter is enough for the server to answer error_code=7 after the
// scan, or to drop the session later, so the whole exchange is compared.
func TestQRLoginMatchesDesktopClient(t *testing.T) {
	fastSodaPolling(t)
	const device, install = "7001234567890123", "8001234567890123"
	cfg := sodaTestConfig{}
	polls, msToken := 0, ""
	client := cfg.client(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		respond := func(body string, cookies ...string) (*http.Response, error) {
			resp := sodaHTTPResponse(req, body)
			for _, cookie := range cookies {
				resp.Header.Add("Set-Cookie", cookie)
			}
			return resp, nil
		}
		wantHeaders := func(want map[string]string) {
			for name, value := range want {
				if got := req.Header.Get(name); got != value {
					t.Errorf("%s: header %s = %q, want %q", req.URL.Path, name, got, value)
				}
			}
		}
		if strings.HasPrefix(req.URL.Path, "/passport/") {
			if token := query.Get("msToken"); msToken == "" {
				msToken = token
				if raw, err := base64.URLEncoding.DecodeString(token); err != nil || len(raw) != 88 {
					t.Errorf("msToken has %d bytes, %v", len(raw), err)
				}
			}
			want := map[string]string{
				"aid": "386088", "passport_jssdk_version": "2.4.13", "passport_jssdk_type": "normal",
				"is_from_ttaccountsdk": "1", "is_from_iesaccountsaas": "1", "language": "zh",
				"account_sdk_source": "web", "account_sdk_source_info": "00", "p_js_v": "2.4.13", "p_js_t": "pro",
				"p_zt": "3.3.5", "p_ver": "1.0.29", "p_bd": "1.0.0.41", "request_host": "app%3A%2F%2Fresources",
				"device_platform": "PC", "version_code": "3.7.0", "is_new_login": "1",
				"device_id": device, "did": device, "install_id": install, "iid": install,
				"msToken": msToken, "biz_trace_id": query.Get("biz_trace_id"),
			}
			if req.Method == http.MethodGet {
				want["need_logo"], want["need_short_url"], want["next"] = "false", "false", "https://api.qishui.com"
			}
			wantSodaValues(t, req.URL.Path, query, want)
			key, err := base64.RawURLEncoding.DecodeString(cfg["guard_key"])
			if err != nil {
				t.Fatal(err)
			}
			private, err := ecdh.P256().NewPrivateKey(key)
			if err != nil {
				t.Fatal(err)
			}
			wantHeaders(map[string]string{
				"User-Agent":                        "LunaPC/3.7.0(452316191)",
				"Accept":                            "application/json, text/javascript",
				"X-Tt-Passport-Verify-Portrait":     cfg["verify_portrait_id"],
				"X-Tt-Passport-Trace-Id":            query.Get("biz_trace_id"),
				"Bd-Ticket-Guard-Version":           "2",
				"Bd-Ticket-Guard-Iteration-Version": "2",
				"Bd-Ticket-Guard-Ree-Public-Key":    base64.StdEncoding.EncodeToString(private.PublicKey().Bytes()),
				"Bd-Ticket-Guard-Server-Cert-Sn":    "533240336124694022040808462028007165443034493949",
			})
		}
		switch req.URL.Path {
		case "/service/2/desktop/device_register/":
			var payload struct {
				Header map[string]any `json:"header"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.Header) != 23 || payload.Header["pc_uuid"] != cfg["cdid"] || payload.Header["package"] != "com.soda.music" {
				t.Errorf("registration header = %v", payload.Header)
			}
			return respond(`{"device_id_str":"` + device + `","install_id_str":"` + install + `"}`)
		case "/passport/web/get_qrcode/":
			return respond(`{"data":{"token":"tk","qrcode":"`+base64.StdEncoding.EncodeToString([]byte("png"))+`","is_frontier":true}}`, "passport_csrf_token=csrf; Path=/")
		case "/passport/web/check_qrconnect/":
			polls++
			if want := "need_logo=false&need_short_url=false&is_new_login=1&next=https%3A%2F%2Fapi.qishui.com&is_frontier=true&token=tk"; string(body) != want {
				t.Errorf("poll body = %s", body)
			}
			wantHeaders(map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
				"X-Ss-Stub":    sodaBodyStub(body),
			})
			switch polls {
			case 1:
				wantHeaders(map[string]string{"Cookie": "passport_csrf_token=csrf"})
				return respond(`{"data":{"status":"new","error_code":0}}`, "ttwid=1; Path=/; HttpOnly")
			case 2:
				return respond(`{"data":{"error_code":7}}`)
			case 3:
				return respond(`{"data":{"status":"scanned"}}`)
			default:
				wantHeaders(map[string]string{"Cookie": "passport_csrf_token=csrf; ttwid=1"})
				return respond(`{"data":{"status":"confirmed","redirect_url":"https://sso.douyin.com/next"}}`)
			}
		case "/next":
			wantHeaders(map[string]string{"User-Agent": "LunaPC/3.7.0(452316191)", "Cookie": "passport_csrf_token=csrf; ttwid=1"})
			resp, _ := respond("", "sessionid=new; Path=/", "ssid_ucp_v1=ucp; Path=/")
			resp.Header.Set("bd-ticket-guard-server-data", "ticket==")
			return resp, nil
		case "/luna/pc/me":
			wantSodaValues(t, req.URL.Path, query, map[string]string{
				"aid": "386088", "app_name": "luna_pc", "region": "cn", "geo_region": "cn", "os_region": "cn", "sim_region": "",
				"device_id": device, "cdid": "", "iid": install, "version_name": "3.7.0", "version_code": "30070000",
				"channel": "official", "build_mode": "master", "network_carrier": "", "ac": "wifi", "tz_name": "Asia/Shanghai",
				"resolution": "", "device_platform": "windows", "device_type": "Windows", "os_version": "Windows 11", "fp": device,
			})
			wantHeaders(map[string]string{
				"User-Agent": "LunaPC/3.7.0(452316191)", "Accept": "application/json, text/plain, */*",
				"X-Luna-Background-Type": "foreground", "X-Luna-Is-Background-Req": "0", "X-Luna-Is-Local-User": "1",
				"Cookie": "passport_csrf_token=csrf; ttwid=1; bd_ticket_guard_server_data=ticket==; sessionid=new; ssid_ucp_v1=ucp",
			})
			// The very first answer may already renew the session.
			return respond(sodaTestProfile, "sessionid=renewed; Path=/")
		default:
			t.Fatalf("unexpected request %s", req.URL)
			return nil, nil
		}
	})
	updates := runSodaQR(t, client)
	if last := updates[len(updates)-1]; last.State != "success" || !strings.Contains(last.Caption, "Tester（SVIP）") {
		t.Fatalf("updates = %+v", updates)
	}
	if len(updates) != 2 || updates[0].State != "scanned" {
		t.Fatalf("updates = %+v, want scanned and success once each", updates)
	}

	// After a restart the login still lives on the device it was scanned with.
	restarted := cfg.client(nil)
	if id, iid := restarted.pcDevice(); id != device || iid != install || restarted.account.device().GuardKey != cfg["guard_key"] {
		t.Fatalf("device after restart = %s %s", id, iid)
	}
	if cookie := restarted.Cookie(); !strings.Contains(cookie, "sessionid=renewed") || strings.Contains(cookie, "yinyue_") {
		t.Fatalf("cookie after restart = %s", cookie)
	}
}

func TestQRLoginReportsDeadEnds(t *testing.T) {
	fastSodaPolling(t)
	for name, tt := range map[string]struct{ poll, want string }{
		"verification": {`{"data":{"error_code":2046,"url":"https://x.example/a.js"}}`, "2046"},
		"rate limit":   {`{"data":{"error_code":7}}`, "错误码 7"},
		"expired":      {`{"data":{"status":"5"}}`, "过期"},
		"bad redirect": {`{"data":{"status":"confirmed","redirect_url":"https://qishui.com.evil.example/"}}`, "不受信任"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := sodaTestConfig{"cookie": "sessionid=old", "device_registered": "true"}
			client := cfg.client(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/passport/web/get_qrcode/":
					return sodaHTTPResponse(req, `{"data":{"token":"tk","qrcode":"cG5n"}}`), nil
				case "/passport/web/check_qrconnect/":
					return sodaHTTPResponse(req, tt.poll), nil
				default:
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				}
			})
			updates := runSodaQR(t, client)
			if last := updates[len(updates)-1]; last.State != "failed" || !strings.Contains(last.Caption, tt.want) {
				t.Fatalf("updates = %+v", updates)
			}
			if client.Cookie() != "sessionid=old" {
				t.Fatal("a failed login replaced the current one")
			}
		})
	}
}

func TestImportCookieKeepsItsDevice(t *testing.T) {
	const device, install = "7001234567890123", "8001234567890123"
	guard := newSodaGuardKey()
	cfg := sodaTestConfig{"cookie": "sessionid=old"}
	reject := false
	client := cfg.client(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/luna/pc/me" {
			t.Fatalf("unexpected request %s", req.URL)
		}
		if strings.Contains(req.Header.Get("Cookie"), "yinyue_") {
			t.Error("export fields sent to the server")
		}
		if reject {
			return sodaHTTPResponse(req, `{"status_code":1000016}`), nil
		}
		return sodaHTTPResponse(req, sodaTestProfile), nil
	})
	soda := NewPlatform(client)
	exported := "sessionid=new; ttwid=1; yinyue_device_id=" + device + "; yinyue_install_id=" + install + "; yinyue_guard_key=" + guard
	if _, err := soda.ImportCookie(context.Background(), exported); err != nil {
		t.Fatal(err)
	}
	if id, iid := client.pcDevice(); id != device || iid != install {
		t.Fatalf("device = %s %s", id, iid)
	}
	if cfg["cookie"] != exported {
		t.Fatalf("saved cookie = %s", cfg["cookie"])
	}

	reject = true
	if _, err := soda.ImportCookie(context.Background(), "sessionid=dead"); err == nil {
		t.Fatal("a rejected cookie was imported")
	}
	if client.Cookie() != "sessionid=new; ttwid=1" {
		t.Fatalf("cookie = %s", client.Cookie())
	}

	// A plain cookie moves to the local device, unsigned, not to the previous one.
	reject = false
	if _, err := soda.ImportCookie(context.Background(), "sessionid_ss=plain"); err != nil {
		t.Fatal(err)
	}
	if id, _ := client.pcDevice(); id == device || id != cfg["device_id"] || client.account.device().GuardKey != "" {
		t.Fatalf("plain cookie uses device %s", id)
	}
	status, err := soda.AccountStatus(context.Background())
	if err != nil || !status.LoggedIn || status.UserID != "12345678" || !strings.Contains(status.Summary, "SVIP") {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

// Using outdated cookies is what gets a session signed out.
func TestLoginFollowsRenewedCookies(t *testing.T) {
	cfg := sodaTestConfig{}
	client := cfg.client(nil)
	client.cookie = "sessionid=a; ttwid=1; odin_tt=1"
	answer := func(sent string, cookies ...string) {
		header := http.Header{"Set-Cookie": cookies}
		client.receiveLogin(sent, header)
	}
	answer("sessionid=a", "ttwid=2; Path=/", "odin_tt=; Max-Age=0", "sessionid=deleted; Path=/", "sid_guard=g; Path=/")
	if got := client.Cookie(); got != "sessionid=a; ttwid=2; sid_guard=g" {
		t.Fatalf("cookie = %s", got)
	}
	answer("sessionid=a", "sessionid=b; Path=/")
	answer("sessionid=a", "sessionid=stale; Path=/", "ttwid=stale")
	if got := client.Cookie(); got != "sessionid=b; ttwid=2; sid_guard=g" || cfg["cookie"] != got {
		t.Fatalf("cookie = %s, saved %s", got, cfg["cookie"])
	}
}

// The login is a desktop one: it must reach every desktop request, always with
// the same device, and none of the phone, in-car, web page or CDN requests.
func TestLoginStaysOnDesktopRequests(t *testing.T) {
	const device, install = "7001234567890123", "8001234567890123"
	cfg := sodaTestConfig{"cookie": "sessionid=a; yinyue_device_id=" + device + "; yinyue_install_id=" + install}
	desktop := map[string]bool{"/luna/media-player": true, "/luna/pc/playlist/detail": true, "/luna/playlist/detail": true, "/luna/pc/me": true}
	seen := map[string]bool{}
	client := cfg.client(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		seen[path] = true
		if got := req.Header.Get("Cookie"); desktop[path] != (got == "sessionid=a") || !desktop[path] && got != "" {
			t.Errorf("%s: Cookie = %q", req.URL.Path, got)
		}
		if desktop[path] {
			query := req.URL.Query()
			if query.Get("device_id") != device || query.Get("iid") != install || query.Get("fp") != device {
				t.Errorf("%s used another device: %s", path, req.URL.RawQuery)
			}
		}
		switch path {
		case "/luna/media-player":
			if ua := req.Header.Get("User-Agent"); !strings.Contains(ua, "Chrome/136.0.0.0") {
				t.Errorf("media-player User-Agent = %s", ua)
			}
			return sodaHTTPResponse(req, mediaPlayerBody(sodaModelPreview, 60, "highest/aac")), nil
		case "/luna/pc/playlist/detail":
			return sodaHTTPResponse(req, ""), nil
		case "/luna/playlist/detail":
			body, _ := io.ReadAll(req.Body)
			if req.Header.Get("X-SS-STUB") != sodaBodyStub(body) || !strings.Contains(string(body), `"playlist_id":"p"`) {
				t.Errorf("playlist body = %s", body)
			}
			return sodaHTTPResponse(req, `{"playlist":{"id":"p","count_tracks":1},"media_resources":[{"type":"track","entity":{"track_wrapper":{"track":{"id":"t1"}}}}]}`), nil
		case "/luna/h5/seo_track":
			return sodaHTTPResponse(req, `{"seo_track":{"track":{"id":"1","duration":180000}},"track_player":{"url_player_info":"https://media.example/player"}}`), nil
		case "/player":
			return sodaHTTPResponse(req, `{"Result":{"Data":{"PlayInfoList":[{"MainPlayUrl":"https://cdn.example/a","Bitrate":257000,"Format":"m4a","Quality":"highest","Duration":180}]}}}`), nil
		case "/a":
			if req.Header.Get("User-Agent") != "LunaPC/3.7.0(452316191)" || req.Header.Get("Accept-Encoding") != "identity" {
				t.Errorf("CDN headers = %v", req.Header)
			}
			return sodaHTTPResponse(req, "audio"), nil
		default:
			resp := sodaHTTPResponse(req, "")
			resp.StatusCode = http.StatusServiceUnavailable
			return resp, nil
		}
	})
	ctx := context.Background()
	_, _ = client.Search(ctx, "song", 5)
	if playlist, err := client.GetPlaylist(ctx, "p"); err != nil || len(playlist.Tracks) != 1 {
		t.Fatalf("playlist = %+v, %v", playlist, err)
	}
	info, err := client.FetchDownloadInfo(ctx, "1", platform.QualityHigh)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, info.URL, nil)
	for name, value := range info.Headers {
		req.Header.Set(name, value)
	}
	if _, err := client.readMedia(req); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/luna/v1/platform/search/", "/luna/search/track", "/luna/playlist/detail", "/luna/h5/seo_track", "/a"} {
		if !seen[path] {
			t.Errorf("%s was not exercised", path)
		}
	}
}

func TestRejectedLoginFallsBackToAnonymous(t *testing.T) {
	fastSodaPolling(t)
	offline := false
	cfg := sodaTestConfig{"cookie": "sessionid=dead"}
	client := cfg.client(func(req *http.Request) (*http.Response, error) {
		if offline {
			return nil, errors.New("offline")
		}
		if req.Header.Get("Cookie") != "" {
			return sodaHTTPResponse(req, `{"status_code":1000016}`), nil
		}
		return sodaHTTPResponse(req, mediaPlayerBody(sodaModelFull, 180, "lossless/flac")), nil
	})
	info, err := client.FetchDownloadInfo(context.Background(), "1", platform.QualityLossless)
	if err != nil || info.Quality != platform.QualityLossless {
		t.Fatalf("free song lost with a dead login: %+v, %v", info, err)
	}

	offline = true
	client.restoreLogin(context.Background())
	if client.desktopCookie() == "" {
		t.Fatal("being offline signed the bot out")
	}
	offline = false
	client.restoreLogin(context.Background())
	if client.desktopCookie() != "" || !strings.Contains(cfg["cookie"], "sessionid=dead") {
		t.Fatalf("expired login still used, or removed from the config: %s", cfg["cookie"])
	}
	status, _ := NewPlatform(client).AccountStatus(context.Background())
	if status.LoggedIn || !strings.Contains(status.Summary, "已失效") {
		t.Fatalf("status = %+v", status)
	}
}
