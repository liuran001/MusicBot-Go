package soda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/util"
)

// Second verification of a QR login (error_code=2046). The official component is
// a browser script for a page on api.qishui.com, so the relay Worker shows it to
// the user and queues its /passport requests here. They are sent from the machine
// and with the cookies the code was scanned with; the cookies never leave the bot.
// See workers/kugou-verification/README.md.
const (
	sodaVerifyTimeout   = 10 * time.Minute
	sodaVerifyRoundMax  = 3
	sodaVerifyBodyLimit = 256 << 10
	// The page a request comes from when the component runs in the client.
	sodaVerifyReferer = sodaAPIHost + "/luna/pc/me"
)

var (
	sodaVerifyInterval   = time.Second
	errSodaVerifyExpired = errors.New("soda verification expired")
)

type sodaVerifyRelay struct {
	base, secret string
	client       *http.Client
}

type sodaVerifyRequest struct {
	ID      int64             `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type sodaVerifyResponse struct {
	ID      int64             `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// newSodaVerifyRelay returns nil when no relay is configured.
func newSodaVerifyRelay(rawURL, secret string) (*sodaVerifyRelay, error) {
	rawURL, secret = strings.TrimRight(strings.TrimSpace(rawURL), "/"), strings.TrimSpace(secret)
	if rawURL == "" && secret == "" {
		return nil, nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("soda verification relay URL must be HTTPS")
	}
	if len(secret) < 32 {
		return nil, errors.New("soda verification relay secret is too short")
	}
	return &sodaVerifyRelay{base: rawURL, secret: secret, client: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (r *sodaVerifyRelay) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+"/api/soda/sessions"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.secret)
	req.Header.Set("User-Agent", "MusicBot-Verification/1.0")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound && path != "" {
		return errSodaVerifyExpired
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("soda verification relay: HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// verifyQR shows the challenge to the user and returns nil once the official
// component reported success.
func (c *Client) verifyQR(ctx context.Context, qr *sodaQR, show func(link string)) error {
	ctx, cancel := context.WithTimeout(ctx, sodaVerifyTimeout)
	defer cancel()
	relay := c.verifyRelay
	var session struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	err := relay.call(ctx, http.MethodPost, "", map[string]any{
		"expires_in": int(sodaVerifyTimeout / time.Second),
		"config": map[string]any{
			"decision": qr.decision, "device_id": qr.device.DeviceID, "install_id": qr.device.InstallID, "portrait": qr.portrait,
		},
	}, &session)
	if err != nil {
		return err
	}
	if session.ID == "" || !strings.HasPrefix(session.URL, "https://") {
		return errors.New("soda verification relay: unexpected answer")
	}
	path := "/" + url.PathEscape(session.ID)
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = relay.call(cleanup, http.MethodDelete, path, nil, nil)
	}()
	show(session.URL)

	// An answer the relay did not take is sent again; the request behind it is not,
	// because it may have sent a text message.
	answers := map[int64]*sodaVerifyResponse{}
	for {
		var state struct {
			Status   string              `json:"status"`
			Requests []sodaVerifyRequest `json:"requests"`
		}
		err := relay.call(ctx, http.MethodGet, path, nil, &state)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errSodaVerifyExpired), state.Status == "expired":
			return errSodaVerifyExpired
		case state.Status == "done":
			return nil
		}
		for _, request := range state.Requests {
			if answers[request.ID] == nil {
				answers[request.ID] = c.forwardVerify(ctx, qr, request)
			}
			if err := relay.call(ctx, http.MethodPost, path+"/responses", answers[request.ID], nil); err != nil && c.logger != nil {
				c.logger.Debug("soda: verification answer not delivered", "path", request.Path)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sodaVerifyInterval):
		}
	}
}

// forwardVerify sends one request of the verification page as its browser would
// have. The query carries a signature over itself, the body and the user agent, so
// all three stay untouched.
func (c *Client) forwardVerify(ctx context.Context, qr *sodaQR, request sodaVerifyRequest) *sodaVerifyResponse {
	failed := func(status int) *sodaVerifyResponse {
		return &sodaVerifyResponse{ID: request.ID, Status: status, Headers: map[string]string{}, Body: "{}"}
	}
	// The link must not be usable to finish the login somewhere else.
	if !strings.HasPrefix(request.Path, "/passport/") || strings.Contains(request.Path, "..") || strings.Contains(request.Path, "%") || strings.Contains(request.Path, "qrconnect") {
		return failed(http.StatusForbidden)
	}
	target, err := url.Parse(sodaAPIHost + request.Path)
	if err != nil {
		return failed(http.StatusBadRequest)
	}
	target.RawQuery = request.Query
	var body io.Reader
	if request.Method != http.MethodGet {
		body = strings.NewReader(request.Body)
	}
	req, err := http.NewRequestWithContext(ctx, request.Method, target.String(), body)
	if err != nil {
		return failed(http.StatusBadRequest)
	}
	// The component keeps its trace id in a cookie as well.
	if trace := target.Query().Get("biz_trace_id"); trace != "" {
		qr.cookies.set("biz_trace_id", trace)
	}
	for name, value := range request.Headers {
		req.Header.Set(name, value)
	}
	if csrf := util.FirstNonEmpty(qr.cookies.get("passport_csrf_token"), qr.cookies.get("passport_csrf_token_default")); csrf != "" {
		req.Header.Set("x-tt-passport-csrf-token", csrf)
	}
	req.Header.Set("Cookie", qr.cookies.String())
	req.Header.Set("Referer", sodaVerifyReferer)
	if request.Method != http.MethodGet {
		req.Header.Set("Origin", sodaAPIHost)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")

	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return failed(http.StatusBadGateway)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, sodaVerifyBodyLimit))
	if err != nil {
		return failed(http.StatusBadGateway)
	}
	// Some of these are HttpOnly, which is why the page could not collect them.
	qr.cookies.merge((&sodaPassportResponse{header: resp.Header}).cookies())
	if c.logger != nil {
		c.logger.Info("soda: verification request forwarded", "path", request.Path, "status", resp.StatusCode)
	}
	headers := map[string]string{}
	for _, name := range []string{"content-type", "x-ms-token", "x-tt-logid"} {
		if value := resp.Header.Get(name); value != "" {
			headers[name] = value
		}
	}
	return &sodaVerifyResponse{ID: request.ID, Status: resp.StatusCode, Headers: headers, Body: string(raw)}
}

// sodaBizParams turns the challenge parameters into the form fields that resume
// the login. The server sends them as an object, as JSON text or as a query.
func sodaBizParams(raw any) []sodaPair {
	if text, ok := raw.(string); ok {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		var decoded any
		if err := decoder.Decode(&decoded); err == nil {
			raw = decoded
		} else if query, err := url.ParseQuery(text); err == nil {
			object := make(map[string]any, len(query))
			for key := range query {
				object[key] = query.Get(key)
			}
			raw = object
		}
	}
	object, _ := raw.(map[string]any)
	var pairs []sodaPair
	for key, value := range object {
		switch value.(type) {
		case nil:
			continue
		case map[string]any, []any:
			var encoded bytes.Buffer
			encoder := json.NewEncoder(&encoded)
			encoder.SetEscapeHTML(false)
			_ = encoder.Encode(value)
			pairs = append(pairs, sodaPair{key, strings.TrimSuffix(encoded.String(), "\n")})
		default:
			pairs = append(pairs, sodaPair{key, fmt.Sprint(value)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].key < pairs[j].key })
	return pairs
}

// withSodaPairs adds the pairs, replacing fields that are already there.
func withSodaPairs(form, extra []sodaPair) []sodaPair {
next:
	for _, pair := range extra {
		for i := range form {
			if form[i].key == pair.key {
				form[i] = pair
				continue next
			}
		}
		form = append(form, pair)
	}
	return form
}
