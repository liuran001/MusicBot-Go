package soda

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/util"
)

// The login belongs to the desktop client. A session that shows up with another
// device, another client identity or an outdated cookie gets signed out, so all
// requests carrying it are built here, and phone, in-car, H5 and CDN requests
// stay anonymous.
const (
	sodaAPIHost = "https://api.qishui.com"

	sodaGuardServerDataHeader = "bd-ticket-guard-server-data"
	sodaGuardServerDataCookie = "bd_ticket_guard_server_data"
	sodaGuardServerCertSN     = "533240336124694022040808462028007165443034493949"

	// Fields appended to an exported login so that the device it is bound to
	// moves together with the cookie. They are never sent to the server.
	sodaExportDeviceID  = "yinyue_device_id"
	sodaExportInstallID = "yinyue_install_id"
	sodaExportGuardKey  = "yinyue_guard_key"
	sodaExportVerified  = "yinyue_verified"
)

var (
	sodaDeviceIDPattern  = regexp.MustCompile(`^[0-9]{16,19}$`)
	sodaInstallIDPattern = regexp.MustCompile(`^[0-9]{15,19}$`)
	sodaPortraitPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.login$`)
	sodaGuardKeyPattern  = regexp.MustCompile(`^[0-9A-Za-z_-]{43}$`)
	sodaCookieName       = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")
	sodaMaxAgeZero       = regexp.MustCompile(`(?i);\s*max-age=0\s*(;|$)`)

	// sodaRestoreRetryDelay separates the two checks that must both be rejected
	// before a saved login counts as expired.
	sodaRestoreRetryDelay = 10 * time.Second
)

var errSodaSessionChanged = errors.New("汽水音乐登录操作已取消")

// sodaDevice is the device a login was made on. GuardKey is the private key the
// session was bound to, empty when the login was not scanned with a known key.
type sodaDevice struct {
	DeviceID  string
	InstallID string
	GuardKey  string
}

// sodaAccount holds everything about the login except the cookie text itself,
// which stays in Client.cookie. mu guards both.
type sodaAccount struct {
	mu sync.Mutex
	// saveMu orders config writes; each one stores a fresh snapshot.
	saveMu     sync.Mutex
	registerMu sync.Mutex

	local      sodaDevice
	portrait   string
	cdid       string
	registered bool

	// session is the device of the current login; nil means the local one.
	session *sodaDevice
	// expired is set when the server refused the saved login at startup.
	expired    bool
	generation int
	// validating is a login being checked that is not the current one yet.
	validating *sodaCookies
}

// ---- cookies ----

type sodaCookie struct{ name, value string }

// sodaCookies keeps the order in which cookies were received.
type sodaCookies []sodaCookie

func (j sodaCookies) get(name string) string {
	for _, cookie := range j {
		if cookie.name == name {
			return cookie.value
		}
	}
	return ""
}

func (j *sodaCookies) set(name, value string) {
	for i := range *j {
		if (*j)[i].name == name {
			(*j)[i].value = value
			return
		}
	}
	*j = append(*j, sodaCookie{name, value})
}

func (j *sodaCookies) remove(name string) {
	for i := range *j {
		if (*j)[i].name == name {
			*j = append((*j)[:i:i], (*j)[i+1:]...)
			return
		}
	}
}

func (j *sodaCookies) merge(other sodaCookies) {
	for _, cookie := range other {
		j.set(cookie.name, cookie.value)
	}
}

func (j sodaCookies) names() []string {
	names := make([]string, 0, len(j))
	for _, cookie := range j {
		names = append(names, cookie.name)
	}
	return names
}

func (j sodaCookies) String() string {
	parts := make([]string, 0, len(j))
	for _, cookie := range j {
		parts = append(parts, cookie.name+"="+cookie.value)
	}
	return strings.Join(parts, "; ")
}

// session identifies the login the cookies belong to.
func (j sodaCookies) session() string {
	return util.FirstNonEmpty(j.get("sessionid"), j.get("sessionid_ss"))
}

func sodaCookiePairs(header string) sodaCookies {
	var jar sodaCookies
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(part, "=")
		if name = strings.TrimSpace(name); ok && name != "" {
			jar.set(name, strings.TrimSpace(value))
		}
	}
	return jar
}

// accepted keeps the whole set of login cookies and drops Set-Cookie attributes
// and the fields added by an export.
func (j sodaCookies) accepted() sodaCookies {
	var out sodaCookies
	for _, cookie := range j {
		if !sodaCookieName.MatchString(cookie.name) || cookie.value == "" || strings.ContainsAny(cookie.value, "\r\n;") {
			continue
		}
		switch strings.ToLower(cookie.name) {
		case "path", "domain", "expires", "max-age", "samesite", "secure", "httponly",
			sodaExportVerified, sodaExportDeviceID, sodaExportInstallID, sodaExportGuardKey:
			continue
		}
		out.set(cookie.name, encodeSodaCookieValue(cookie.value))
	}
	return out
}

// encodeSodaCookieValue escapes what RFC 6265 does not allow on the wire and
// leaves everything else, including existing %xx, unchanged.
func encodeSodaCookieValue(value string) string {
	var sb strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b <= 0x20 || b >= 0x7f || b == '"' || b == ',' || b == ';' || b == '\\' {
			fmt.Fprintf(&sb, "%%%02X", b)
		} else {
			sb.WriteByte(b)
		}
	}
	return sb.String()
}

// parseSodaCookie reads a pasted cookie: a Cookie header, an exported login or a
// bare sessionid value.
func parseSodaCookie(raw string) sodaCookies {
	raw = strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), "`\"'"))
	if len(raw) > 7 && strings.EqualFold(raw[:7], "cookie:") || strings.HasPrefix(raw, "cookie=") {
		raw = strings.TrimSpace(raw[7:])
	}
	var jar sodaCookies
	if raw != "" && !strings.ContainsAny(raw, "=; \t\r\n") {
		jar.set("sessionid", raw)
	} else {
		jar = sodaCookiePairs(raw)
	}
	jar = jar.accepted()
	if jar.get("sessionid") == "" && jar.get("sessionid_ss") != "" {
		jar.set("sessionid", jar.get("sessionid_ss"))
	}
	return jar
}

// parseSodaDevice returns the device an exported login is bound to, nil for a
// plain cookie.
func parseSodaDevice(raw string) *sodaDevice {
	jar := sodaCookiePairs(strings.Trim(strings.TrimSpace(raw), "`\"'"))
	device := sodaDevice{
		DeviceID:  jar.get(sodaExportDeviceID),
		InstallID: jar.get(sodaExportInstallID),
		GuardKey:  jar.get(sodaExportGuardKey),
	}
	if !sodaDeviceIDPattern.MatchString(device.DeviceID) || !sodaInstallIDPattern.MatchString(device.InstallID) {
		return nil
	}
	return &device
}

func sodaSetCookies(header http.Header) sodaCookies {
	var jar sodaCookies
	for _, line := range header.Values("Set-Cookie") {
		pair, _, _ := strings.Cut(line, ";")
		jar.merge(sodaCookiePairs(pair))
	}
	return jar
}

// ---- device ----

func randomSodaDigits(count int) string {
	digits := make([]byte, count)
	for i := range digits {
		low, span := int64(0), int64(10)
		if i == 0 {
			low, span = 1, 9
		}
		n, err := rand.Int(rand.Reader, big.NewInt(span))
		if err != nil {
			n = big.NewInt(0)
		}
		digits[i] = byte('0' + low + n.Int64())
	}
	return string(digits)
}

func newSodaGuardKey() string {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(key.Bytes())
}

// sodaGuardLoginHeaders reports the public key the server binds a login to.
func sodaGuardLoginHeaders(guardKey string) map[string]string {
	if !sodaGuardKeyPattern.MatchString(guardKey) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(guardKey)
	if err != nil {
		return nil
	}
	key, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return nil
	}
	return map[string]string{
		"bd-ticket-guard-version":           "2",
		"bd-ticket-guard-iteration-version": "2",
		"bd-ticket-guard-ree-public-key":    base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
		"bd-ticket-guard-server-cert-sn":    sodaGuardServerCertSN,
	}
}

// ensureLocalDevice fills in whatever the local identity is missing and reports
// whether something was generated. The caller holds mu.
func (a *sodaAccount) ensureLocalDevice() bool {
	changed := false
	fill := func(field *string, pattern *regexp.Regexp, generate func() string) {
		if !pattern.MatchString(*field) {
			*field = generate()
			changed = true
		}
	}
	fill(&a.local.DeviceID, sodaDeviceIDPattern, func() string { return randomSodaDigits(16) })
	fill(&a.local.InstallID, sodaInstallIDPattern, func() string { return randomSodaDigits(15) })
	fill(&a.local.GuardKey, sodaGuardKeyPattern, newSodaGuardKey)
	fill(&a.portrait, sodaPortraitPattern, func() string { return newSodaUUID() + ".login" })
	if a.cdid == "" {
		a.cdid = newSodaUUID()
		changed = true
	}
	return changed
}

// device returns the device of requests outside the QR login. The caller holds mu.
func (a *sodaAccount) device() sodaDevice {
	if a.session != nil {
		return *a.session
	}
	a.ensureLocalDevice()
	return a.local
}

// unboundDevice is the local device for a login that was not scanned here: the
// session is not bound to the local key. The caller holds mu.
func (a *sodaAccount) unboundDevice() sodaDevice {
	a.ensureLocalDevice()
	return sodaDevice{DeviceID: a.local.DeviceID, InstallID: a.local.InstallID}
}

// pcDevice returns the device_id and iid of desktop requests.
func (c *Client) pcDevice() (deviceID, iid string) {
	c.account.mu.Lock()
	defer c.account.mu.Unlock()
	device := c.account.device()
	return device.DeviceID, device.InstallID
}

// loadLogin reads the saved login and local identity from the plugin config.
func (c *Client) loadLogin(get func(key string) string) {
	raw := get("cookie")
	a := &c.account
	a.mu.Lock()
	defer a.mu.Unlock()
	a.local = sodaDevice{
		DeviceID:  strings.TrimSpace(get("device_id")),
		InstallID: strings.TrimSpace(get("install_id")),
		GuardKey:  strings.TrimSpace(get("guard_key")),
	}
	a.portrait = strings.TrimSpace(get("verify_portrait_id"))
	a.cdid = strings.TrimSpace(get("cdid"))
	a.registered = strings.EqualFold(strings.TrimSpace(get("device_registered")), "true")
	c.cookie = parseSodaCookie(raw).String()
	a.session = parseSodaDevice(raw)
}

// saveLogin writes the login together with its device, and the local identity.
func (c *Client) saveLogin() error {
	if c.persistFunc == nil {
		return fmt.Errorf("soda persist func unavailable")
	}
	a := &c.account
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	a.mu.Lock()
	a.ensureLocalDevice()
	cookie := strings.TrimSpace(c.cookie)
	if sodaCookiePairs(cookie).session() != "" && a.session != nil {
		cookie += "; " + sodaExportDeviceID + "=" + a.session.DeviceID + "; " + sodaExportInstallID + "=" + a.session.InstallID
		if a.session.GuardKey != "" {
			cookie += "; " + sodaExportGuardKey + "=" + a.session.GuardKey
		}
	}
	pairs := map[string]string{
		"cookie":             cookie,
		"device_id":          a.local.DeviceID,
		"install_id":         a.local.InstallID,
		"guard_key":          a.local.GuardKey,
		"verify_portrait_id": a.portrait,
		"cdid":               a.cdid,
		"device_registered":  fmt.Sprint(a.registered),
	}
	a.mu.Unlock()
	return c.persistFunc(pairs)
}

func (c *Client) saveLoginLogged() {
	if err := c.saveLogin(); err != nil && c.logger != nil {
		c.logger.Warn("soda: save login failed", "error", err)
	}
}

// ---- requests carrying the login ----

// sodaAPIError is a non-zero status code of an API response.
type sodaAPIError struct {
	Code  int
	field string
}

func (e *sodaAPIError) Error() string {
	return fmt.Sprintf("soda: API %s=%d", e.field, e.Code)
}

// sodaLoginRejected tells whether the server refused the session itself.
func sodaLoginRejected(err error) bool {
	var apiErr *sodaAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case 2, 8, http.StatusUnauthorized, 1000016:
		return true
	}
	return false
}

// pcHeaders are the common headers of the desktop client.
func sodaPCHeaders(cookie string, body []byte) map[string]string {
	localUser := "0"
	if cookie != "" {
		localUser = "1"
	}
	headers := map[string]string{
		"User-Agent":               sodaPCUserAgent,
		"Accept":                   "application/json, text/plain, */*",
		"x-luna-background-type":   "foreground",
		"x-luna-is-background-req": "0",
		"x-luna-is-local-user":     localUser,
	}
	if body != nil {
		headers["Content-Type"] = "application/json; charset=utf-8"
		headers["X-SS-STUB"] = sodaBodyStub(body)
	}
	return headers
}

func sodaBodyStub(body []byte) string {
	sum := md5.Sum(body)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// accountRequest sends a request with the given login and keeps the cookies the
// server renews in the response.
func (c *Client) accountRequest(ctx context.Context, method, rawURL string, headers map[string]string, cookie string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, redactSodaRequestError(err)
	}
	defer resp.Body.Close()
	if cookie != "" {
		c.receiveLogin(cookie, resp.Header)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &sodaAPIError{Code: resp.StatusCode, field: "http_status"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("soda: request failed status=%d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func sodaSessionCookie(name string) bool {
	switch name {
	case "sessionid", "sessionid_ss", "sid_tt", "sid_guard", sodaGuardServerDataCookie:
		return true
	}
	return false
}

// receiveLogin takes over the cookies and the guard ticket of a response, as the
// desktop client does. A session the server renewed is useless in its old form.
func (c *Client) receiveLogin(sent string, header http.Header) {
	lines := header.Values("Set-Cookie")
	ticket := header.Get(sodaGuardServerDataHeader)
	if len(lines) == 0 && ticket == "" {
		return
	}
	session := sodaCookiePairs(sent).session()
	a := &c.account
	a.mu.Lock()
	validating := a.validating != nil && a.validating.session() == session
	current := sodaCookiePairs(c.cookie)
	// Only answers to the current login count: a late one of the previous login
	// must not overwrite the new cookies.
	if !validating && (session == "" || current.session() != session) {
		a.mu.Unlock()
		return
	}
	if validating {
		current = *a.validating
	}
	var received sodaCookies
	if ticket != "" {
		received.set(sodaGuardServerDataCookie, ticket)
	}
	var updated, removed, refused []string
	for _, line := range lines {
		pair, _, _ := strings.Cut(line, ";")
		name, value, ok := strings.Cut(pair, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" {
			continue
		}
		if value != "" && value != "deleted" && !sodaMaxAgeZero.MatchString(line) {
			received.set(name, value)
			continue
		}
		if current.get(name) == "" {
			continue
		}
		// Whether the session is dead is decided by status codes, not by the
		// server clearing a cookie once.
		if sodaSessionCookie(name) {
			refused = append(refused, name)
		} else {
			removed = append(removed, name)
		}
	}
	for _, cookie := range received.accepted() {
		if current.get(cookie.name) != cookie.value {
			current.set(cookie.name, cookie.value)
			updated = append(updated, cookie.name)
		}
	}
	for _, name := range removed {
		current.remove(name)
	}
	changed := len(updated) > 0 || len(removed) > 0
	if validating {
		*a.validating = current
	} else if changed {
		c.cookie = current.String()
	}
	a.mu.Unlock()

	// Names only: the values are credentials.
	if c.logger != nil {
		if len(updated) > 0 {
			c.logger.Debug("soda: login cookies updated", "fields", strings.Join(updated, ","))
		}
		if len(refused) > 0 {
			c.logger.Warn("soda: server asked to clear login cookies", "fields", strings.Join(refused, ","))
		}
	}
	if changed && !validating {
		c.saveLoginLogged()
	}
}

// ---- profile ----

type sodaProfile struct {
	UserID   string
	Nickname string
	VIP      string
}

// fetchProfile checks a login with /luna/pc/me.
func (c *Client) fetchProfile(ctx context.Context, cookie string, device sodaDevice) (*sodaProfile, error) {
	params := sodaPCParams(device.DeviceID, device.InstallID)
	body, err := c.accountRequest(ctx, http.MethodGet, sodaAPIHost+"/luna/pc/me?"+params.Encode(), sodaPCHeaders(cookie, nil), cookie, nil)
	if err != nil {
		return nil, err
	}
	if err := checkSodaAPIResponse(body); err != nil {
		return nil, err
	}
	type user struct {
		ID         json.RawMessage `json:"id"`
		Nickname   string          `json:"nickname"`
		PublicName string          `json:"public_name"`
		VIPStage   string          `json:"vip_stage"`
		IsVIP      json.RawMessage `json:"is_vip"`
	}
	var payload struct {
		MyInfo *user `json:"my_info"`
		User   *user `json:"user"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("soda: parse profile response: %w", err)
	}
	info := payload.MyInfo
	if info == nil {
		info = payload.User
	}
	if info == nil {
		return nil, &sodaAPIError{Code: 1000016, field: "missing_profile"}
	}
	profile := &sodaProfile{
		UserID:   strings.Trim(string(info.ID), `" `),
		Nickname: util.FirstNonEmpty(info.Nickname, info.PublicName, "汽水音乐用户"),
	}
	if profile.UserID == "" || strings.Trim(profile.UserID, "0123456789") != "" || profile.UserID == "0" {
		return nil, &sodaAPIError{Code: 1000016, field: "missing_profile"}
	}
	isVIP := string(info.IsVIP)
	switch stage := strings.ToLower(strings.TrimSpace(info.VIPStage)); {
	case strings.Contains(stage, "svip"):
		profile.VIP = "SVIP"
	case stage == "vip" || isVIP == "true" || isVIP == "1":
		profile.VIP = "VIP"
	}
	return profile, nil
}

// login checks the cookies and makes them the current login. device is the one
// the login was made on; nil uses the local device without a bound key.
func (c *Client) login(ctx context.Context, jar sodaCookies, device *sodaDevice) (*sodaProfile, error) {
	pending := jar.accepted()
	if pending.get("sessionid") == "" && pending.get("sessionid_ss") != "" {
		pending.set("sessionid", pending.get("sessionid_ss"))
	}
	if pending.session() == "" {
		return nil, errors.New("请提供包含 sessionid 的汽水音乐 Cookie")
	}
	a := &c.account
	a.mu.Lock()
	bound := a.unboundDevice()
	if device != nil {
		bound = *device
	}
	a.generation++
	generation := a.generation
	a.validating = &pending
	cookie := pending.String()
	a.mu.Unlock()

	profile, err := c.fetchProfile(ctx, cookie, bound)

	a.mu.Lock()
	if a.validating == &pending {
		a.validating = nil
	}
	if err == nil && a.generation != generation {
		err = errSodaSessionChanged
	}
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	c.cookie = pending.String()
	a.session = &bound
	a.expired = false
	a.mu.Unlock()
	if err := c.saveLogin(); err != nil {
		return profile, fmt.Errorf("登录成功，但没能写入配置文件: %w", err)
	}
	return profile, nil
}

// refreshProfile checks the current login on the device it is bound to.
func (c *Client) refreshProfile(ctx context.Context) (*sodaProfile, error) {
	a := &c.account
	a.mu.Lock()
	cookie, device, generation := strings.TrimSpace(c.cookie), a.device(), a.generation
	a.mu.Unlock()
	profile, err := c.fetchProfile(ctx, cookie, device)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.generation == generation {
		a.expired = false
	}
	a.mu.Unlock()
	return profile, nil
}

// restoreLogin checks the saved login at startup. Two rejections in a row mark it
// as expired: requests turn anonymous, the config keeps the cookie. Being offline
// or a temporary error changes nothing.
func (c *Client) restoreLogin(ctx context.Context) {
	a := &c.account
	a.mu.Lock()
	if sodaCookiePairs(c.cookie).session() == "" {
		a.mu.Unlock()
		return
	}
	bound := a.session != nil
	if !bound {
		device := a.unboundDevice()
		a.session = &device
	}
	generation := a.generation
	a.mu.Unlock()
	if !bound {
		c.saveLoginLogged()
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(sodaRestoreRetryDelay):
			}
		}
		_, err := c.refreshProfile(ctx)
		if !sodaLoginRejected(err) {
			return
		}
		if c.logger != nil {
			c.logger.Warn("soda: saved login rejected", "attempt", attempt, "error", err)
		}
	}
	a.mu.Lock()
	if a.generation == generation {
		a.expired = true
	}
	a.mu.Unlock()
}

// liveCookie returns the cookie of a login the server has not refused.
func (c *Client) liveCookie() string {
	c.account.mu.Lock()
	defer c.account.mu.Unlock()
	if c.account.expired {
		return ""
	}
	return strings.TrimSpace(c.cookie)
}

func (c *Client) loginExpired() bool {
	c.account.mu.Lock()
	defer c.account.mu.Unlock()
	return c.account.expired
}

func sodaPCParams(deviceID, iid string) url.Values {
	return url.Values{
		"aid":             {sodaAid},
		"app_name":        {"luna_pc"},
		"region":          {"cn"},
		"geo_region":      {"cn"},
		"os_region":       {"cn"},
		"sim_region":      {""},
		"device_id":       {deviceID},
		"cdid":            {""},
		"iid":             {iid},
		"version_name":    {sodaPCVersionName},
		"version_code":    {sodaPCVersionCode},
		"channel":         {"official"},
		"build_mode":      {"master"},
		"network_carrier": {""},
		"ac":              {"wifi"},
		"tz_name":         {"Asia/Shanghai"},
		"resolution":      {""},
		"device_platform": {"windows"},
		"device_type":     {"Windows"},
		"os_version":      {"Windows 11"},
		"fp":              {deviceID},
	}
}
