package douyin

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/util"
	"golang.org/x/sync/singleflight"
)

const (
	platformName = "douyin"

	douyinUserAgent        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	douyinTTWIDRegisterURL = "https://ttwid.bytedance.com/ttwid/union/register/"
	douyinHomeURL          = "https://www.douyin.com/"
	douyinMusicDetailURL   = "https://www.douyin.com/aweme/v1/web/music/detail/"
	douyinWebAid           = "6383"
	douyinCookieDomain     = ".douyin.com"
	douyinSignatureSecret  = "A96D855A08C0A9707F8BEF0D9A527E4E"
	defaultTimeout         = 15 * time.Second

	douyinTTWIDRegisterBody = `{"region":"cn","aid":1768,"needFid":false,"service":"www.douyin.com","migrate_info":{"ticket":"","source":"node"},"cbUrlProtocol":"https","union":true}`

	// 原声的 play_url 是不带签名的 CDN 对象地址，短时缓存可以让同一次下载里
	// GetTrack 与 GetDownloadInfo 共用一次详情请求。
	douyinMusicCacheTTL  = 10 * time.Minute
	douyinMusicCacheSize = 1024
	douyinMaxBodyBytes   = 4 << 20

	// 抖音原声 CDN 目前统一转码为 128kbps MP3，实际码率由下载后探测覆盖。
	douyinNominalBitrate = 128
)

type Client struct {
	httpClient  *http.Client
	registerURL string
	homeURL     string
	detailURL   string
	cache       *util.TTLCache[*douyinMusic]

	identityMu    sync.RWMutex
	identity      *douyinGuestIdentity
	identityGroup singleflight.Group
}

type douyinGuestIdentity struct {
	ttwid             string
	uifid             string
	passportCSRFToken string
}

type douyinMusicDetailResponse struct {
	StatusCode int          `json:"status_code"`
	StatusMsg  string       `json:"status_msg"`
	MusicInfo  *douyinMusic `json:"music_info"`
}

type douyinURLList struct {
	URI     string   `json:"uri"`
	URLList []string `json:"url_list"`
}

type douyinMusic struct {
	IDStr           string        `json:"id_str"`
	MID             string        `json:"mid"`
	Title           string        `json:"title"`
	Author          string        `json:"author"`
	OwnerNickname   string        `json:"owner_nickname"`
	SecUID          string        `json:"sec_uid"`
	Duration        int           `json:"duration"`
	IsOriginalSound bool          `json:"is_original_sound"`
	IsPGC           bool          `json:"is_pgc"`
	PreventDownload bool          `json:"prevent_download"`
	PlayURL         douyinURLList `json:"play_url"`
	CoverHD         douyinURLList `json:"cover_hd"`
	CoverLarge      douyinURLList `json:"cover_large"`
	CoverMedium     douyinURLList `json:"cover_medium"`
}

func NewClient(httpClient *http.Client, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	client := *httpClient
	if client.Jar == nil {
		client.Jar, _ = cookiejar.New(nil) // nil options cannot fail.
	}
	return &Client{
		httpClient:  &client,
		registerURL: douyinTTWIDRegisterURL,
		homeURL:     douyinHomeURL,
		detailURL:   douyinMusicDetailURL,
		cache:       util.NewTTLCache[*douyinMusic](douyinMusicCacheTTL, douyinMusicCacheSize),
	}
}

func (c *Client) Close() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) GetTrack(ctx context.Context, musicID string) (*platform.Track, error) {
	music, err := c.fetchMusic(ctx, musicID)
	if err != nil {
		return nil, err
	}
	track := convertDouyinMusic(music)
	return &track, nil
}

func (c *Client) FetchDownloadInfo(ctx context.Context, musicID string, _ platform.Quality) (*platform.DownloadInfo, error) {
	music, err := c.fetchMusic(ctx, musicID)
	if err != nil {
		return nil, err
	}
	// 版权曲库（PGC）条目在抖音侧通常只给拍摄用的片段，无法确认是完整音频，
	// 按项目统一策略拒绝，不把片段当完整歌曲发送。
	if music.IsPGC {
		return nil, &platform.PlatformError{Platform: platformName, Resource: "track", ID: musicID, Err: platform.ErrIncompleteAudio}
	}
	// 创作者关闭了下载的原声同样不提供。
	if music.PreventDownload {
		return nil, platform.NewUnavailableError(platformName, "track", musicID)
	}
	urls := playableURLs(music.PlayURL)
	if len(urls) == 0 {
		return nil, platform.NewUnavailableError(platformName, "track", musicID)
	}
	return &platform.DownloadInfo{
		URL:           urls[0],
		CandidateURLs: urls[1:],
		Format:        audioFormatFromURL(urls[0]),
		Bitrate:       douyinNominalBitrate,
		Quality:       platform.QualityStandard,
	}, nil
}

func (c *Client) fetchMusic(ctx context.Context, musicID string) (*douyinMusic, error) {
	musicID = strings.TrimSpace(musicID)
	if !isDouyinMusicID(musicID) {
		return nil, platform.NewNotFoundError(platformName, "track", musicID)
	}
	return c.cache.Do(musicID, func() (*douyinMusic, error) {
		return c.fetchMusicUncached(ctx, musicID)
	})
}

func (c *Client) fetchMusicUncached(ctx context.Context, musicID string) (*douyinMusic, error) {
	identity, err := c.guestIdentity(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.requestMusicDetail(ctx, musicID, identity)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusForbidden {
		discardResponseBody(resp)
		identity, err = c.refreshGuestIdentity(ctx, identity)
		if err != nil {
			return nil, err
		}
		resp, err = c.requestMusicDetail(ctx, musicID, identity)
		if err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, platform.NewRateLimitedError(platformName)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("douyin: music detail status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, douyinMaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("douyin: read music detail: %w", err)
	}

	var payload douyinMusicDetailResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("douyin: decode music detail: %w", err)
	}
	if payload.StatusCode != 0 {
		return nil, fmt.Errorf("douyin: music detail status_code=%d msg=%s", payload.StatusCode, strings.TrimSpace(payload.StatusMsg))
	}
	music := payload.MusicInfo
	if music == nil || util.FirstNonEmpty(music.IDStr, music.MID) == "" {
		return nil, platform.NewNotFoundError(platformName, "track", musicID)
	}
	return music, nil
}

func (c *Client) guestIdentity(ctx context.Context) (*douyinGuestIdentity, error) {
	c.identityMu.RLock()
	identity := c.identity
	c.identityMu.RUnlock()
	if identity != nil {
		return identity, nil
	}
	return c.loadGuestIdentity(ctx, nil)
}

func (c *Client) refreshGuestIdentity(ctx context.Context, stale *douyinGuestIdentity) (*douyinGuestIdentity, error) {
	return c.loadGuestIdentity(ctx, stale)
}

func (c *Client) loadGuestIdentity(ctx context.Context, stale *douyinGuestIdentity) (*douyinGuestIdentity, error) {
	value, err, _ := c.identityGroup.Do("guest", func() (any, error) {
		c.identityMu.RLock()
		current := c.identity
		c.identityMu.RUnlock()
		if current != nil && current != stale {
			return current, nil
		}
		fresh, err := c.initializeGuestIdentity(ctx)
		if err != nil {
			return nil, err
		}
		c.identityMu.Lock()
		c.identity = fresh
		c.identityMu.Unlock()
		return fresh, nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*douyinGuestIdentity), nil
}

func (c *Client) initializeGuestIdentity(ctx context.Context) (*douyinGuestIdentity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.registerURL, strings.NewReader(douyinTTWIDRegisterBody))
	if err != nil {
		return nil, fmt.Errorf("douyin: create ttwid register request: %w", err)
	}
	req.Header.Set("User-Agent", douyinUserAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("douyin: register guest identity: %w", err)
	}
	var ttwid string
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "ttwid" && cookie.Value != "" {
			ttwid = cookie.Value
			break
		}
	}
	discardResponseBody(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("douyin: register guest identity status=%d", resp.StatusCode)
	}
	if ttwid == "" {
		return nil, fmt.Errorf("douyin: register guest identity: ttwid cookie not found")
	}

	homeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.homeURL, nil)
	if err != nil {
		return nil, fmt.Errorf("douyin: create home request: %w", err)
	}
	homeReq.Header.Set("User-Agent", douyinUserAgent)
	homeReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	homeReq.AddCookie(&http.Cookie{Name: "ttwid", Value: ttwid, Domain: douyinCookieDomain, Path: "/", Secure: true})
	homeResp, err := c.httpClient.Do(homeReq)
	if err != nil {
		return nil, fmt.Errorf("douyin: home request: %w", err)
	}
	uifid := strings.TrimSpace(homeResp.Header.Get("x-tt-trace-host"))
	discardResponseBody(homeResp)
	if homeResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("douyin: home request status=%d", homeResp.StatusCode)
	}
	if uifid == "" {
		return nil, fmt.Errorf("douyin: home request: x-tt-trace-host not found")
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("douyin: generate passport csrf token: %w", err)
	}
	return &douyinGuestIdentity{
		ttwid:             ttwid,
		uifid:             uifid,
		passportCSRFToken: hex.EncodeToString(random[:]),
	}, nil
}

func (c *Client) requestMusicDetail(ctx context.Context, musicID string, identity *douyinGuestIdentity) (*http.Response, error) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	encoded := "aid=" + url.QueryEscape(douyinWebAid) +
		"&music_id=" + url.QueryEscape(musicID) +
		"&uifid=" + url.QueryEscape(identity.uifid) +
		"&timestamp=" + timestamp
	digest := md5.Sum([]byte(identity.uifid + "_" + timestamp + "_" + douyinSignatureSecret + "_" + encoded))
	signature := hex.EncodeToString(digest[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.detailURL+"?"+encoded+"&x-secsdk-web-signature="+signature, nil)
	if err != nil {
		return nil, fmt.Errorf("douyin: create music detail request: %w", err)
	}
	req.Header.Set("User-Agent", douyinUserAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://www.douyin.com/music/"+musicID)
	req.Header.Set("uifid", identity.uifid)
	req.AddCookie(&http.Cookie{Name: "ttwid", Value: identity.ttwid, Domain: douyinCookieDomain, Path: "/", Secure: true})
	req.AddCookie(&http.Cookie{Name: "passport_csrf_token", Value: identity.passportCSRFToken, Domain: douyinCookieDomain, Path: "/", Secure: true})

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("douyin: music detail request: %w", err)
	}
	return resp, nil
}

func discardResponseBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, douyinMaxBodyBytes))
	_ = resp.Body.Close()
}

func convertDouyinMusic(music *douyinMusic) platform.Track {
	id := util.FirstNonEmpty(music.IDStr, music.MID)
	track := platform.Track{
		ID:       id,
		Platform: platformName,
		Title:    util.FirstNonEmpty(music.Title, id),
		Duration: time.Duration(music.Duration) * time.Second,
		CoverURL: util.FirstNonEmpty(firstURL(music.CoverHD), firstURL(music.CoverLarge), firstURL(music.CoverMedium)),
		URL:      buildMusicURL(id),
	}
	if name := util.FirstNonEmpty(music.Author, music.OwnerNickname); name != "" {
		artist := platform.Artist{ID: music.SecUID, Platform: platformName, Name: name}
		if music.SecUID != "" {
			artist.URL = "https://www.douyin.com/user/" + music.SecUID
		}
		track.Artists = []platform.Artist{artist}
	}
	return track
}

func playableURLs(list douyinURLList) []string {
	candidates := append(append([]string(nil), list.URLList...), list.URI)
	seen := make(map[string]struct{}, len(candidates))
	urls := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
			continue
		}
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		urls = append(urls, raw)
	}
	return urls
}

func audioFormatFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "mp3"
	}
	switch ext := strings.ToLower(strings.TrimPrefix(path.Ext(parsed.Path), ".")); ext {
	case "mp3", "m4a", "aac":
		return ext
	default:
		return "mp3"
	}
}

func firstURL(list douyinURLList) string {
	for _, raw := range list.URLList {
		if raw = strings.TrimSpace(raw); raw != "" {
			return raw
		}
	}
	return ""
}

func buildMusicURL(musicID string) string {
	return "https://www.douyin.com/music/" + musicID
}
