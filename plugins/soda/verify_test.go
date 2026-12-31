package soda

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const sodaTestDecision = `{"data":{"error_code":2046,"url":"https://lf.yhgfb-cn-static.com/verify.js","verify_ticket":"vt",
	"biz_params":{"std_verify_token":"challenge","retry":1,"nested":{"a":"<b>"},"none":null}}}`

// The whole challenge: the page's request goes out with the cookies of the scan and
// an untouched signature, what it sets comes back to the login, and nothing of that
// reaches the page.
func TestQRLoginPassesVerification(t *testing.T) {
	fastSodaPolling(t)
	interval := sodaVerifyInterval
	sodaVerifyInterval = time.Millisecond
	t.Cleanup(func() { sodaVerifyInterval = interval })

	const query = "aid=386088&biz_trace_id=0a1b2c3d&next=%2f&a_bogus=x%2Fy%3D"
	cfg := sodaTestConfig{"device_registered": "true", "device_id": "7001234567890123", "install_id": "8001234567890123", "verify_portrait_id": "11111111-2222-4333-8444-555555555555.login"}
	polls, sends, deliveries, removed := 0, 0, 0, false
	done := false
	client := cfg.client(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		resp := sodaHTTPResponse(req, "{}")
		answer := func(body string) (*http.Response, error) {
			next := sodaHTTPResponse(req, body)
			next.Header, next.StatusCode = resp.Header, resp.StatusCode
			return next, nil
		}
		if req.URL.Host == "relay.example" {
			if req.Header.Get("Authorization") != "Bearer "+strings.Repeat("s", 32) {
				t.Errorf("relay authorization = %q", req.Header.Get("Authorization"))
			}
			if strings.Contains(string(body), "csrf-value") || strings.Contains(string(body), "mfa-value") {
				t.Errorf("a cookie reached the relay: %s", body)
			}
			switch req.Method + " " + req.URL.Path {
			case "POST /api/soda/sessions":
				var input struct {
					Config struct {
						Decision  map[string]any `json:"decision"`
						DeviceID  string         `json:"device_id"`
						InstallID string         `json:"install_id"`
						Portrait  string         `json:"portrait"`
					} `json:"config"`
				}
				if err := json.Unmarshal(body, &input); err != nil {
					t.Fatal(err)
				}
				if input.Config.Decision["verify_ticket"] != "vt" || input.Config.DeviceID != cfg["device_id"] || input.Config.InstallID != cfg["install_id"] || input.Config.Portrait != cfg["verify_portrait_id"] {
					t.Errorf("page config = %+v", input.Config)
				}
				resp.StatusCode = http.StatusCreated
				return answer(`{"id":"job","url":"https://relay.example/s/link"}`)
			case "GET /api/soda/sessions/job":
				if done {
					return answer(`{"status":"done","requests":[]}`)
				}
				return answer(`{"status":"pending","requests":[
					{"id":1,"method":"POST","path":"/passport/web/validate_code/","query":"` + query + `","headers":{"user-agent":"Phone/1","x-tt-passport-csrf-token":"","content-type":"application/x-www-form-urlencoded"},"body":"code=31"},
					{"id":2,"method":"POST","path":"/passport/web/check_qrconnect/","query":"","headers":{},"body":""}]}`)
			case "POST /api/soda/sessions/job/responses":
				var out sodaVerifyResponse
				if err := json.Unmarshal(body, &out); err != nil {
					t.Fatal(err)
				}
				if out.ID == 2 {
					if out.Status != http.StatusForbidden {
						t.Errorf("the page could poll the login: %+v", out)
					}
					return answer("{}")
				}
				if out.Status != 200 || out.Body != `{"message":"success"}` || out.Headers["x-ms-token"] != "ms" || len(out.Headers) != 2 {
					t.Errorf("answer = %+v", out)
				}
				if deliveries++; deliveries == 1 {
					resp.StatusCode = http.StatusServiceUnavailable
					return answer("{}")
				}
				done = true
				return answer("{}")
			case "DELETE /api/soda/sessions/job":
				removed = true
				return answer("{}")
			}
		}
		switch req.URL.Path {
		case "/passport/web/get_qrcode/":
			resp.Header.Add("Set-Cookie", "passport_csrf_token=csrf-value; Path=/")
			return answer(`{"data":{"token":"tk","qrcode":"cG5n"}}`)
		case "/passport/web/validate_code/":
			sends++
			for name, want := range map[string]string{
				"User-Agent": "Phone/1", "X-Tt-Passport-Csrf-Token": "csrf-value", "Origin": "https://api.qishui.com",
				"Referer": "https://api.qishui.com/luna/pc/me", "Cookie": "passport_csrf_token=csrf-value; biz_trace_id=0a1b2c3d",
			} {
				if got := req.Header.Get(name); got != want {
					t.Errorf("verification header %s = %q, want %q", name, got, want)
				}
			}
			if req.URL.Host != "api.qishui.com" || req.URL.RawQuery != query || string(body) != "code=31" {
				t.Errorf("verification request = %s %s", req.URL, body)
			}
			resp.Header.Set("Content-Type", "application/json")
			resp.Header.Set("X-Ms-Token", "ms")
			resp.Header.Add("Set-Cookie", "passport_mfa_token=mfa-value; Path=/; HttpOnly")
			return answer(`{"message":"success"}`)
		case "/passport/web/check_qrconnect/":
			if polls++; polls == 1 {
				if req.URL.Query().Has("isResend") {
					t.Error("the first poll is marked as resent")
				}
				return answer(sodaTestDecision)
			}
			form, _ := url.ParseQuery(string(body))
			if req.URL.Query().Get("isResend") != "true" || form.Get("token") != "tk" || form.Get("std_verify_token") != "challenge" || form.Get("retry") != "1" || form.Get("nested") != `{"a":"<b>"}` || form.Has("none") {
				t.Errorf("resumed poll = %s %s", req.URL.RawQuery, body)
			}
			if cookie := req.Header.Get("Cookie"); !strings.Contains(cookie, "passport_mfa_token=mfa-value") {
				t.Errorf("resumed poll cookies = %s", cookie)
			}
			resp.Header.Add("Set-Cookie", "sessionid=new; Path=/")
			return answer(`{"data":{"status":"confirmed"}}`)
		case "/luna/pc/me":
			return answer(sodaTestProfile)
		}
		t.Errorf("unexpected request %s %s", req.Method, req.URL)
		return answer("{}")
	})
	relay, err := newSodaVerifyRelay("https://relay.example/", strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	relay.client = client.httpClient
	client.verifyRelay = relay

	updates := runSodaQR(t, client)
	if updates[0].State != "verify" || !strings.Contains(updates[0].Caption, "https://relay.example/s/link") {
		t.Fatalf("updates = %+v", updates)
	}
	if last := updates[len(updates)-1]; last.State != "success" {
		t.Fatalf("updates = %+v", updates)
	}
	if sends != 1 || deliveries != 2 || !removed {
		t.Fatalf("sent %d times, delivered %d times, removed %v", sends, deliveries, removed)
	}
}

func TestSodaBizParamsFormats(t *testing.T) {
	want := encodeSodaForm([]sodaPair{{"a", "1"}, {"b", "x y"}})
	for name, raw := range map[string]any{
		"object": map[string]any{"b": "x y", "a": json.Number("1")},
		"json":   `{"a":1,"b":"x y"}`,
		"query":  "b=x+y&a=1",
	} {
		if got := encodeSodaForm(sodaBizParams(raw)); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}
