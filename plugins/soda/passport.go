package soda

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/util"
	"github.com/skip2/go-qrcode"
)

// QR login of the desktop client. The parameters are one consistent set: with a
// browser user agent or another SDK version the code is issued and scanned as
// usual, but the poll then answers error_code=7 forever.
const (
	sodaQRTimeout        = 5 * time.Minute
	sodaQRRateLimitMax   = 5
	sodaQRNetworkMax     = 3
	sodaQRRedirectMax    = 5
	sodaPassportQRCode   = "/passport/web/get_qrcode/"
	sodaPassportQRCheck  = "/passport/web/check_qrconnect/"
	sodaDeviceRegisterAt = "/service/2/desktop/device_register/"
)

var (
	// Polling faster than this triggers error_code=7.
	sodaQRInterval       = 3500 * time.Millisecond
	sodaQRRateLimitDelay = 5 * time.Second
)

type sodaPair struct{ key, value string }

var sodaQRForm = []sodaPair{
	{"need_logo", "false"},
	{"need_short_url", "false"},
	{"is_new_login", "1"},
	{"next", sodaAPIHost},
}

func encodeSodaForm(pairs []sodaPair) string {
	parts := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		parts = append(parts, url.QueryEscape(pair.key)+"="+url.QueryEscape(pair.value))
	}
	return strings.Join(parts, "&")
}

func sodaPassportParams(device sodaDevice, msToken, traceID string) url.Values {
	return url.Values{
		"aid":                    {sodaAid},
		"passport_jssdk_version": {"2.4.13"},
		"passport_jssdk_type":    {"normal"},
		"is_from_ttaccountsdk":   {"1"},
		"is_from_iesaccountsaas": {"1"},
		"language":               {"zh"},
		"account_sdk_source":     {"web"},
		// The client sends these two values exactly as written, encoded once more.
		"account_sdk_source_info": {"00"},
		"request_host":            {"app%3A%2F%2Fresources"},
		"p_js_v":                  {"2.4.13"},
		"p_js_t":                  {"pro"},
		"p_zt":                    {"3.3.5"},
		"p_ver":                   {"1.0.29"},
		"p_bd":                    {"1.0.0.41"},
		"device_platform":         {"PC"},
		"version_code":            {sodaPCVersionName},
		"is_new_login":            {"1"},
		"device_id":               {device.DeviceID},
		"did":                     {device.DeviceID},
		"install_id":              {device.InstallID},
		"iid":                     {device.InstallID},
		"msToken":                 {msToken},
		"biz_trace_id":            {traceID},
	}
}

func randomSodaBytes(count int) []byte {
	raw := make([]byte, count)
	_, _ = rand.Read(raw)
	return raw
}

type sodaPassportResponse struct {
	status int
	header http.Header
	data   map[string]any
	body   map[string]any
}

func (r *sodaPassportResponse) text(key string) string { return sodaText(r.data[key]) }

// cookies returns what the response set, including a guard ticket that came only
// as a header.
func (r *sodaPassportResponse) cookies() sodaCookies {
	var jar sodaCookies
	if ticket := r.header.Get(sodaGuardServerDataHeader); ticket != "" {
		jar.set(sodaGuardServerDataCookie, ticket)
	}
	jar.merge(sodaSetCookies(r.header))
	return jar
}

func sodaText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// doPassport never follows redirects: the caller decides which hosts may see the
// login cookies.
func (c *Client) doPassport(req *http.Request) (*sodaPassportResponse, error) {
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, redactSodaRequestError(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, redactSodaRequestError(err)
	}
	out := &sodaPassportResponse{status: resp.StatusCode, header: resp.Header}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	out.data = out.body
	if data, ok := out.body["data"].(map[string]any); ok && len(data) > 0 {
		out.data = data
	}
	return out, nil
}

func (c *Client) passportRequest(ctx context.Context, qr *sodaQR, method, path string, query, form []sodaPair) (*sodaPassportResponse, error) {
	traceID := hex.EncodeToString(randomSodaBytes(4))
	params := sodaPassportParams(qr.device, qr.msToken, traceID)
	for _, pair := range query {
		params.Set(pair.key, pair.value)
	}
	var reader io.Reader
	body := encodeSodaForm(form)
	if form != nil {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, sodaAPIHost+path+"?"+params.Encode(), reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", sodaPCUserAgent)
	req.Header.Set("Accept", "application/json, text/javascript")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("x-ss-stub", sodaBodyStub([]byte(body)))
	}
	req.Header.Set("x-tt-passport-verify-portrait", qr.portrait)
	req.Header.Set("x-tt-passport-trace-id", traceID)
	if len(qr.cookies) > 0 {
		req.Header.Set("Cookie", qr.cookies.String())
	}
	for name, value := range sodaGuardLoginHeaders(qr.device.GuardKey) {
		req.Header.Set(name, value)
	}
	return c.doPassport(req)
}

// registerDevice asks the server for a device identity once. Failing keeps the
// locally generated one and does not block the login.
func (c *Client) registerDevice(ctx context.Context) {
	a := &c.account
	a.registerMu.Lock()
	defer a.registerMu.Unlock()
	a.mu.Lock()
	a.ensureLocalDevice()
	registered, cdid := a.registered, a.cdid
	a.mu.Unlock()
	if registered {
		return
	}
	// Keep the identity even if the request below fails.
	c.saveLoginLogged()
	type header struct {
		DeviceID       string `json:"device_id"`
		InstallID      string `json:"install_id"`
		OS             string `json:"os"`
		DevicePlatform string `json:"device_platform"`
		SDKVersion     string `json:"sdk_version"`
		SDKVersionCode int    `json:"sdk_version_code"`
		Aid            int    `json:"aid"`
		MC             string `json:"mc"`
		Channel        string `json:"channel"`
		Package        string `json:"package"`
		Language       string `json:"language"`
		AppVersion     string `json:"app_version"`
		OSVersion      string `json:"os_version"`
		DeviceModel    string `json:"device_model"`
		TimeZone       string `json:"time_zone"`
		TZName         string `json:"tz_name"`
		TZOffset       int    `json:"tz_offset"`
		Resolution     string `json:"resolution"`
		AppRegion      string `json:"app_region"`
		AppLanguage    string `json:"app_language"`
		DisplayName    string `json:"display_name"`
		PCUUID         string `json:"pc_uuid"`
		PCSerial       string `json:"pc_serial"`
	}
	const osVersion = "Windows 10: 10.0"
	payload, err := json.Marshal(struct {
		Header   header `json:"header"`
		GenTime  int64  `json:"gen_time"`
		MagicTag string `json:"magic_tag"`
	}{
		Header: header{
			OS: "Windows", DevicePlatform: "PC", SDKVersion: "1.0", SDKVersionCode: 1, Aid: 386088,
			MC: "00:00:00:00:00:00", Channel: "official", Package: "com.soda.music", Language: "zh-CN",
			AppVersion: sodaPCVersionName, OSVersion: osVersion, DeviceModel: "no detected",
			TimeZone: "Asia/Shanghai", TZName: "Asia/Shanghai", Resolution: "no detected",
			AppRegion: "cn", AppLanguage: "zh-CN", DisplayName: "汽水音乐", PCUUID: cdid,
		},
		GenTime:  time.Now().UnixMilli(),
		MagicTag: "ss_app_log",
	})
	if err != nil {
		return
	}
	params := url.Values{
		"aid": {sodaAid}, "channel": {"official"}, "os": {"Windows"}, "os_version": {osVersion},
		"device_platform": {"PC"}, "app_version": {sodaPCVersionName},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sodaAPIHost+sodaDeviceRegisterAt+"?"+params.Encode(), bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", sodaUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.doPassport(req)
	if err != nil || resp.status != http.StatusOK {
		if c.logger != nil {
			c.logger.Debug("soda: device registration failed, keep the local identity", "error", err)
		}
		return
	}
	deviceID, installID := resp.text("device_id_str"), resp.text("install_id_str")
	if !sodaDeviceIDPattern.MatchString(deviceID) || !sodaInstallIDPattern.MatchString(installID) {
		return
	}
	a.mu.Lock()
	a.local.DeviceID, a.local.InstallID, a.registered = deviceID, installID, true
	if cdid := resp.text("cdid"); cdid != "" {
		a.cdid = cdid
	}
	a.mu.Unlock()
	c.saveLoginLogged()
}

// sodaQR is what stays the same, or accumulates, between issuing a QR code and
// the confirmed login.
type sodaQR struct {
	device   sodaDevice
	portrait string
	msToken  string
	token    string
	// frontier must be sent back exactly as the server returned it.
	frontier bool
	cookies  sodaCookies

	image []byte
	link  string

	// decision is the pending second verification; resend holds the parameters that
	// resume the login once it has been passed.
	decision map[string]any
	resend   []sodaPair

	scanned     bool
	rateLimited int
}

func (c *Client) createQR(ctx context.Context) (*sodaQR, error) {
	c.registerDevice(ctx)
	a := &c.account
	a.mu.Lock()
	a.ensureLocalDevice()
	qr := &sodaQR{
		device:   a.local,
		portrait: a.portrait,
		msToken:  base64.URLEncoding.EncodeToString(randomSodaBytes(88)),
	}
	a.mu.Unlock()
	resp, err := c.passportRequest(ctx, qr, http.MethodGet, sodaPassportQRCode, sodaQRForm, nil)
	if err != nil {
		return nil, err
	}
	qr.token = resp.text("token")
	qr.link = resp.text("qrcode_index_url")
	qr.frontier = resp.data["is_frontier"] == true
	qr.cookies = sodaSetCookies(resp.header)
	encoded := strings.TrimPrefix(resp.text("qrcode"), "data:image/png;base64,")
	if image, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(encoded), "")); err == nil {
		qr.image = image
	}
	if len(qr.image) == 0 && qr.link != "" {
		if qr.image, err = qrcode.Encode(qr.link, qrcode.Medium, 320); err != nil {
			return nil, err
		}
	}
	if qr.token == "" || len(qr.image) == 0 {
		return nil, fmt.Errorf("汽水音乐登录二维码暂时不可用（HTTP %d，错误码 %s）", resp.status, util.FirstNonEmpty(resp.text("error_code"), "无"))
	}
	return qr, nil
}

type sodaQRState int

const (
	sodaQRWaiting sodaQRState = iota
	sodaQRScanned
	sodaQRVerify
	sodaQRFailed
	sodaQRDone
)

type sodaQRResult struct {
	state   sodaQRState
	message string
	// wait is how long to hold the next poll.
	wait time.Duration
}

// checkQR polls once. An error is a transport failure that may be retried;
// everything the server decided is in the result.
func (c *Client) checkQR(ctx context.Context, qr *sodaQR) (sodaQRResult, error) {
	failed := func(message string) (sodaQRResult, error) {
		return sodaQRResult{state: sodaQRFailed, message: message}, nil
	}
	pending := func(wait time.Duration) (sodaQRResult, error) {
		state := sodaQRWaiting
		if qr.scanned {
			state = sodaQRScanned
		}
		return sodaQRResult{state: state, wait: wait}, nil
	}
	form := append(append([]sodaPair(nil), sodaQRForm...),
		sodaPair{"is_frontier", strconv.FormatBool(qr.frontier)},
		sodaPair{"token", qr.token},
	)
	var query []sodaPair
	if qr.resend != nil {
		query = []sodaPair{{"isResend", "true"}}
		form = withSodaPairs(form, qr.resend)
	}
	resp, err := c.passportRequest(ctx, qr, http.MethodPost, sodaPassportQRCheck, query, form)
	if err != nil {
		return sodaQRResult{}, err
	}
	if resp.status != http.StatusOK {
		return failed(fmt.Sprintf("汽水扫码轮询失败（HTTP %d）", resp.status))
	}
	qr.cookies.merge(resp.cookies())

	code := util.FirstNonEmpty(resp.text("error_code"), sodaText(resp.body["error_code"]), "0")
	switch code {
	case "0":
		qr.rateLimited = 0
	case "2046":
		if c.verifyRelay == nil {
			return failed("汽水音乐要求这个账号先完成安全验证（错误码 2046）。\n机器人还没有配置验证页面（verification_relay_url），请配置后重新扫码，或改用已经完成验证的登录：/login soda cookie <cookie>")
		}
		qr.decision, qr.resend = resp.data, nil
		return sodaQRResult{state: sodaQRVerify}, nil
	case "7":
		// Usually temporary; a login that keeps getting it will not go through.
		if qr.rateLimited++; qr.rateLimited >= sodaQRRateLimitMax {
			return failed("汽水音乐限制了这次扫码登录（错误码 7），请过几分钟再试，或改用 Cookie 登录")
		}
		return pending(sodaQRRateLimitDelay)
	default:
		description := util.FirstNonEmpty(resp.text("description"), resp.text("error_msg"), sodaText(resp.body["message"]), "汽水扫码登录失败")
		return failed(description + "（错误码 " + code + "）")
	}

	switch status := strings.ToLower(resp.text("status")); status {
	case "new", "1", "":
		return pending(sodaQRInterval)
	case "scanned", "2":
		qr.scanned = true
		return pending(sodaQRInterval)
	case "expired", "5":
		return failed("二维码已过期，请重新获取")
	case "refused", "4":
		return failed("已取消扫码授权")
	case "confirmed", "3":
		return c.finishQR(ctx, qr, resp)
	default:
		return failed(util.FirstNonEmpty(resp.text("description"), sodaText(resp.body["message"]), "汽水音乐返回了未知登录状态（"+status+"）"))
	}
}

func (c *Client) finishQR(ctx context.Context, qr *sodaQR, resp *sodaPassportResponse) (sodaQRResult, error) {
	failed := func(message string) (sodaQRResult, error) {
		return sodaQRResult{state: sodaQRFailed, message: message}, nil
	}
	received := sodaSetCookies(resp.header)
	for _, name := range []string{"sessionid", "sessionid_ss"} {
		if value := resp.text(name); value != "" {
			received.set(name, value)
		}
	}
	redirect := resp.text("redirect_url")
	if received.get("sessionid") == "" && redirect != "" {
		if parsed, err := url.Parse(redirect); err == nil {
			if value := strings.TrimSpace(parsed.Query().Get("sessionid")); value != "" {
				received.set("sessionid", value)
			}
		}
	}
	if received.session() == "" && redirect != "" {
		if !trustedSodaRedirect(redirect) {
			return failed("扫码登录回跳地址不受信任，请重新扫码")
		}
		collected, err := c.followSodaRedirect(ctx, redirect, qr)
		if err != nil {
			return failed("扫码确认成功但获取登录 Cookie 失败，请重新扫码")
		}
		received.merge(collected)
	}
	if received.session() == "" {
		return failed("扫码确认成功但未返回 sessionid，请重新扫码")
	}
	jar := append(sodaCookies(nil), qr.cookies...)
	jar.merge(received)
	device := qr.device
	profile, err := c.login(ctx, jar, &device)
	if profile == nil {
		return failed("扫码已确认，但登录校验失败：" + err.Error())
	}
	if c.logger != nil {
		c.logger.Info("soda: qr login finished", "fields", strings.Join(jar.names(), ","))
	}
	message := "汽水音乐登录成功：" + describeSodaProfile(profile)
	if err != nil {
		message += "\n" + err.Error()
	}
	return sodaQRResult{state: sodaQRDone, message: message}, nil
}

func trustedSodaRedirect(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, trusted := range []string{"qishui.com", "douyin.com"} {
		if host == trusted || strings.HasSuffix(host, "."+trusted) {
			return true
		}
	}
	return false
}

// followSodaRedirect collects the cookies set along the login redirect. It only
// visits trusted hosts and stops as soon as there is a session.
func (c *Client) followSodaRedirect(ctx context.Context, next string, qr *sodaQR) (sodaCookies, error) {
	var collected sodaCookies
	cookies := append(sodaCookies(nil), qr.cookies...)
	for hop := 0; hop < sodaQRRedirectMax && trustedSodaRedirect(next); hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", sodaPCUserAgent)
		req.Header.Set("Accept", "application/json, text/javascript, */*")
		if len(cookies) > 0 {
			req.Header.Set("Cookie", cookies.String())
		}
		for name, value := range sodaGuardLoginHeaders(qr.device.GuardKey) {
			req.Header.Set(name, value)
		}
		resp, err := c.doPassport(req)
		if err != nil {
			return nil, err
		}
		collected.merge(resp.cookies())
		if collected.session() != "" {
			break
		}
		cookies.merge(sodaSetCookies(resp.header))
		location, err := req.URL.Parse(resp.header.Get("Location"))
		if err != nil || resp.header.Get("Location") == "" {
			break
		}
		next = location.String()
	}
	return collected, nil
}

func describeSodaProfile(profile *sodaProfile) string {
	if profile.VIP == "" {
		return profile.Nickname
	}
	return profile.Nickname + "（" + profile.VIP + "）"
}

// ---- platform interface ----

type sodaQRCancels struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

var sodaQRStore = &sodaQRCancels{cancels: make(map[string]context.CancelFunc)}

func (s *sodaQRCancels) add(id string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[id] = cancel
}

func (s *sodaQRCancels) cancel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cancel, ok := s.cancels[id]
	if ok {
		delete(s.cancels, id)
		cancel()
	}
	return ok
}

func (s *SodaPlatform) StartQRLogin(ctx context.Context) (*platform.QRLoginSession, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("soda client unavailable")
	}
	if err := s.client.desktopLoginAllowed(); err != nil {
		return nil, err
	}
	qr, err := s.client.createQR(ctx)
	if err != nil {
		return nil, err
	}
	id := "soda-" + hex.EncodeToString(randomSodaBytes(8))
	// Cancelling works from the moment the code is shown, before Poll starts.
	life, stop := context.WithCancel(context.Background())
	sodaQRStore.add(id, stop)
	return &platform.QRLoginSession{
		Platform: s.Name(),
		Image: platform.QRLoginImage{
			URL:      qr.link,
			PNG:      qr.image,
			FileName: "soda_qr.png",
		},
		CancelID: id,
		Caption:  "请用汽水音乐或抖音 App 扫描二维码并确认登录",
		// Each verification starts a new wait of its own, see pollQR.
		Timeout: sodaQRTimeout + sodaVerifyRoundMax*(sodaVerifyTimeout+sodaQRTimeout),
		Cancel:  func() { sodaQRStore.cancel(id) },
		Poll: func(ctx context.Context, onUpdate func(platform.QRLoginUpdate, error)) {
			defer sodaQRStore.cancel(id)
			if onUpdate == nil {
				return
			}
			pollCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(life, cancel)()
			err := s.client.pollQR(pollCtx, qr, func(state, message string, final bool) {
				onUpdate(platform.QRLoginUpdate{State: state, Message: message, Caption: message, Final: final}, nil)
			})
			if errors.Is(err, context.DeadlineExceeded) {
				onUpdate(platform.QRLoginUpdate{}, context.DeadlineExceeded)
			}
		},
	}, nil
}

func (s *SodaPlatform) CancelQRLogin(_ context.Context, cancelID string) error {
	if !sodaQRStore.cancel(strings.TrimSpace(cancelID)) {
		return fmt.Errorf("qr login session not found")
	}
	return nil
}

// pollQR reports each change until the login ends. Running out of time is returned
// instead, because the caller has its own message for it.
func (c *Client) pollQR(ctx context.Context, qr *sodaQR, report func(state, message string, final bool)) error {
	announced, networkErrors, verifications := false, 0, 0
	deadline := time.Now().Add(sodaQRTimeout)
	for {
		result, err := c.checkQR(ctx, qr)
		switch {
		case err == nil && result.state == sodaQRDone:
			report("success", result.message, true)
			return nil
		case ctx.Err() != nil:
		case err != nil:
			if networkErrors++; networkErrors >= sodaQRNetworkMax {
				report("failed", "汽水扫码轮询失败，请检查网络后重新获取二维码", true)
				return nil
			}
			result.wait = sodaQRInterval
		case result.state == sodaQRFailed:
			report("failed", result.message, true)
			return nil
		case result.state == sodaQRVerify:
			networkErrors = 0
			if verifications++; verifications > sodaVerifyRoundMax {
				report("failed", "已多次完成安全验证，但汽水音乐仍要求验证，请稍后重新扫码", true)
				return nil
			}
			err := c.verifyQR(ctx, qr, func(link string) {
				report("verify", "汽水音乐要求先完成安全验证，请在 10 分钟内打开链接，按页面提示操作：\n"+link+"\n完成后会自动登录。链接只用于这次登录，请勿转发。", false)
			})
			switch {
			case ctx.Err() != nil:
			case errors.Is(err, errSodaVerifyExpired), errors.Is(err, context.DeadlineExceeded):
				report("failed", "安全验证超时，请重新扫码", true)
				return nil
			case err != nil:
				if c.logger != nil {
					c.logger.Warn("soda: verification page unavailable", "error", err)
				}
				report("failed", "汽水音乐要求安全验证，但验证页面暂时打不开。请检查验证 Worker 是否已更新到支持汽水音乐的版本，再重新扫码", true)
				return nil
			default:
				report("verified", "安全验证已完成，正在登录…", false)
				qr.resend = append([]sodaPair{}, sodaBizParams(qr.decision["biz_params"])...)
				qr.decision = nil
				deadline = time.Now().Add(sodaQRTimeout)
				continue
			}
		default:
			networkErrors = 0
			if result.state == sodaQRScanned && !announced {
				announced = true
				report("scanned", "已扫码，请在手机上确认登录", false)
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return ctx.Err()
			}
			report("cancelled", "已取消汽水音乐扫码登录", true)
			return nil
		case <-time.After(result.wait):
		}
		if time.Now().After(deadline) {
			return context.DeadlineExceeded
		}
	}
}
