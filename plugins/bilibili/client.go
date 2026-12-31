package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sync"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/liuran001/MusicBot-Go/bot"
	"github.com/sony/gobreaker"
)

// Client provides resilient Bilibili API calls.
type Client struct {
	httpClient *retryablehttp.Client
	breaker    *gobreaker.CircuitBreaker
	// maxRetries bounds the transport-level retries performed by httpClient.
	maxRetries int
	// businessRetries bounds the outer retry loop. It is deliberately smaller
	// than maxRetries: httpClient already retries connection errors, 5xx and
	// 429 with backoff, so letting the outer loop multiply that turned one
	// unreachable endpoint into ~20 requests and ~35s of sleep.
	businessRetries int
	minBackoff      time.Duration
	maxBackoff      time.Duration
	logger          bot.Logger
	cookie          string
	refreshToken    string
	cookieMutex     sync.RWMutex
	autoRenew       bilibiliAutoRenewConfig
	persistFunc     func(map[string]string) error
}

type bilibiliAutoRenewConfig struct {
	enabled  bool
	interval time.Duration
	started  bool
	// cancel 停止当前运行的自动续期守护协程；nil 表示未运行。
	// 受 cookieMutex 保护。
	cancel context.CancelFunc
}

// autoRenewImmediateTimeout 限定后台「立即检查一次」续期请求的最长耗时，
// 避免底层 HTTP（retryablehttp 默认无 client 级超时）卡死时 goroutine 永久泄漏。
const autoRenewImmediateTimeout = 60 * time.Second

// AudioSongInfoRequestParams for requesting Audio song info
type AudioSongInfoRequestParams struct {
	Sid int `json:"sid"`
}

// AudioSongInfoData represents the Bilibili song metadata info
type AudioSongInfoData struct {
	ID       int    `json:"id"`
	UID      int    `json:"uid"`
	UName    string `json:"uname"`
	Author   string `json:"author"`
	Title    string `json:"title"`
	Cover    string `json:"cover"`
	Intro    string `json:"intro"`
	Lyric    string `json:"lyric"`
	Duration int    `json:"duration"` // in seconds
	Bvid     string `json:"bvid"`
}

// AudioSongInfoResponse is the top level structure for song info API
type AudioSongInfoResponse struct {
	Code    int                `json:"code"`
	Message string             `json:"msg"`
	Data    *AudioSongInfoData `json:"data"`
}

// AudioStreamUrlRequestParams defines the request parameters for stream URL
type AudioStreamUrlRequestParams struct {
	SongID    int    `json:"songid"`
	Quality   int    `json:"quality"`
	Privilege int    `json:"privilege"`
	Mid       int    `json:"mid"`
	Platform  string `json:"platform"`
}

// AudioStreamUrlData holds the actual stream URL data
type AudioStreamUrlData struct {
	Sid     int      `json:"sid"`
	Type    int      `json:"type"`
	Timeout int      `json:"timeout"`
	Size    int      `json:"size"`
	Cdns    []string `json:"cdns"`
	Title   string   `json:"title"`
	Cover   string   `json:"cover"`
}

// AudioStreamUrlResponse is the top level structure for stream URL API
type AudioStreamUrlResponse struct {
	Code    int                 `json:"code"`
	Message string              `json:"msg"`
	Data    *AudioStreamUrlData `json:"data"`
}

// VideoInfoData contains metadata for a video
type VideoInfoData struct {
	Bvid      string      `json:"bvid"`
	Aid       int         `json:"aid"`
	Cid       int         `json:"cid"`
	Pages     []VideoPage `json:"pages"`
	Tid       int         `json:"tid"`
	Tname     string      `json:"tname"`
	TypeName  string      `json:"type_name"`
	TidV2     int         `json:"tid_v2"`
	TnameV2   string      `json:"tname_v2"`
	PidV2     int         `json:"pid_v2"`
	PidNameV2 string      `json:"pid_name_v2"`
	Title     string      `json:"title"`
	Pic       string      `json:"pic"`
	Desc      string      `json:"desc"`
	Duration  int         `json:"duration"`
	Owner     struct {
		Mid  int    `json:"mid"`
		Name string `json:"name"`
		Face string `json:"face"`
	} `json:"owner"`
}

type VideoPage struct {
	Cid      int    `json:"cid"`
	Page     int    `json:"page"`
	Part     string `json:"part"`
	Duration int    `json:"duration"`
}

type VideoInfoResponse struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    *VideoInfoData `json:"data"`
}

// VideoDashAudio represents an audio stream within the DASH format
type VideoDashAudio struct {
	ID             int      `json:"id"`
	BaseURL        string   `json:"baseUrl"`
	Bandwidth      int      `json:"bandwidth"`
	MimeType       string   `json:"mimeType"`
	Codecs         string   `json:"codecs"`
	BackupURL      []string `json:"backupUrl"`
	BackupURLSnake []string `json:"backup_url"`
}

func (v VideoDashAudio) CandidateURLs() []string {
	seen := make(map[string]struct{})
	urls := make([]string, 0, 1+len(v.BackupURL)+len(v.BackupURLSnake))
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if _, ok := seen[raw]; ok {
			return
		}
		seen[raw] = struct{}{}
		urls = append(urls, raw)
	}
	add(v.BaseURL)
	for _, item := range v.BackupURL {
		add(item)
	}
	for _, item := range v.BackupURLSnake {
		add(item)
	}
	return urls
}

type VideoPlayUrlData struct {
	Dash struct {
		Duration int              `json:"duration"`
		Audio    []VideoDashAudio `json:"audio"`
		Dolby    *struct {
			Type  int              `json:"type"`
			Audio []VideoDashAudio `json:"audio"`
		} `json:"dolby"`
		Flac *struct {
			Display bool            `json:"display"`
			Audio   *VideoDashAudio `json:"audio"`
		} `json:"flac"`
	} `json:"dash"`
}

type VideoPlayUrlResponse struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Data    *VideoPlayUrlData `json:"data"`
}

type VideoSubtitleItem struct {
	SubtitleURL   string `json:"subtitle_url"`
	SubtitleURLV2 string `json:"subtitle_url_v2"`
	Lan           string `json:"lan"`
	LanDoc        string `json:"lan_doc"`
	AiType        int    `json:"ai_type"`
}

type VideoSubtitleData struct {
	Subtitle struct {
		Subtitles []VideoSubtitleItem `json:"subtitles"`
	} `json:"subtitle"`
}

type VideoSubtitleResponse struct {
	Code    int                `json:"code"`
	Message string             `json:"message"`
	Data    *VideoSubtitleData `json:"data"`
}

type VideoSearchItem struct {
	TypeName string `json:"typename"`
	ArcURL   string `json:"arcurl"`
	AID      int    `json:"aid"`
	BVID     string `json:"bvid"`
	Title    string `json:"title"`
	Pic      string `json:"pic"`
	Duration string `json:"duration"`
	Author   string `json:"author"`
	Mid      int    `json:"mid"`
	TypeID   string `json:"typeid"`
}

type VideoSearchData struct {
	Result []VideoSearchItem `json:"result"`
}

type VideoSearchResponse struct {
	Code    int              `json:"code"`
	Message string           `json:"message"`
	Data    *VideoSearchData `json:"data"`
}

type SubtitleBodyLine struct {
	From    float64 `json:"from"`
	To      float64 `json:"to"`
	Content string  `json:"content"`
}

type SubtitleBodyResponse struct {
	Body []SubtitleBodyLine `json:"body"`
}

// New returns an instance of Bilibili client.
func New(logger bot.Logger, cookie string, refreshToken string, autoRenewEnabled bool, autoRenewInterval time.Duration, persist func(map[string]string) error) *Client {
	c := &Client{
		httpClient:      retryablehttp.NewClient(),
		maxRetries:      3,
		businessRetries: 1,
		minBackoff:      1 * time.Second,
		maxBackoff:      5 * time.Second,
		logger:          logger,
		cookie:          cookie,
		refreshToken:    refreshToken,
		autoRenew: bilibiliAutoRenewConfig{
			enabled:  autoRenewEnabled,
			interval: autoRenewInterval,
		},
		persistFunc: persist,
	}

	c.httpClient.RetryMax = c.maxRetries
	c.httpClient.RetryWaitMin = c.minBackoff
	c.httpClient.RetryWaitMax = c.maxBackoff
	c.httpClient.Logger = nil
	if c.httpClient.HTTPClient != nil {
		// retryablehttp leaves the underlying client without a deadline, so a
		// stalled response body could hang a request indefinitely.
		c.httpClient.HTTPClient.Timeout = 30 * time.Second
	}

	settings := gobreaker.Settings{
		Name:        "bilibili-api",
		MaxRequests: 3,
		Interval:    10 * time.Second,
		Timeout:     30 * time.Second,
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			return counts.ConsecutiveFailures > 5
		},
		// A non-zero business code says the service answered and declined --
		// a deleted video, a region lock. That is a property of the request,
		// not of bilibili's health, so it must not open the breaker and take
		// every other request down with it. This matters now that such errors
		// fail fast: previously each one burned enough seconds for the
		// Interval above to reset the consecutive-failure count.
		IsSuccessful: func(err error) bool {
			return err == nil || isNonRetryable(err)
		},
	}

	c.breaker = gobreaker.NewCircuitBreaker(settings)
	return c
}

func (c *Client) setHeaders(req *retryablehttp.Request, explicitCookie ...string) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.bilibili.com/")

	if len(explicitCookie) > 0 && explicitCookie[0] != "" {
		req.Header.Set("Cookie", explicitCookie[0])
		return
	}

	c.cookieMutex.RLock()
	currentCookie := c.cookie
	c.cookieMutex.RUnlock()

	if currentCookie != "" {
		req.Header.Set("Cookie", currentCookie)
	}
}

// GetAudioSongInfo fetches metadata for an audio track using its auid.
func (c *Client) GetAudioSongInfo(ctx context.Context, sid int) (*AudioSongInfoData, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: fetching audio song info", "sid", sid)
	}

	url := fmt.Sprintf("https://www.bilibili.com/audio/music-service-c/web/song/info?sid=%d", sid)

	var result AudioSongInfoResponse
	err := c.getJSON(ctx, url, "song info", &result, &result.Code, &result.Message)
	if err != nil {
		return nil, err
	}
	return result.Data, nil
}

// GetAudioStreamUrl fetches the actual playback URL for an audio track.
func (c *Client) GetAudioStreamUrl(ctx context.Context, sid int, quality int) (*AudioStreamUrlData, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: fetching audio stream url", "sid", sid, "quality", quality)
	}

	url := fmt.Sprintf("https://api.bilibili.com/audio/music-service-c/url?songid=%d&quality=%d&privilege=2&mid=1&platform=pc", sid, quality)

	var result AudioStreamUrlResponse
	err := c.getJSON(ctx, url, "stream url info", &result, &result.Code, &result.Message)
	if err != nil {
		return nil, err
	}
	return result.Data, nil
}

// GetLyric fetches the lyric string from the provided URL (from GetAudioSongInfo)
func (c *Client) GetLyric(ctx context.Context, lyricUrl string) (string, error) {
	if lyricUrl == "" {
		return "", errors.New("bilibili: empty lyric url")
	}

	if c.logger != nil {
		c.logger.Debug("bilibili: fetching lyric", "url", lyricUrl)
	}

	var lyric string
	err := c.get(ctx, lyricUrl, func(body []byte) error {
		lyric = string(body)
		return nil
	})
	if err != nil {
		return "", err
	}
	return lyric, nil
}

// GetAudioSongLyric fetches lyric content directly by bilibili audio sid.
func (c *Client) GetAudioSongLyric(ctx context.Context, sid int) (string, error) {
	if sid <= 0 {
		return "", errors.New("bilibili: invalid audio sid")
	}

	if c.logger != nil {
		c.logger.Debug("bilibili: fetching audio lyric by sid", "sid", sid)
	}

	apiURL := fmt.Sprintf("https://www.bilibili.com/audio/music-service-c/web/song/lyric?sid=%d", sid)

	var result struct {
		Code    int     `json:"code"`
		Message string  `json:"msg"`
		Data    *string `json:"data"`
	}

	err := c.getJSON(ctx, apiURL, "song lyric", &result, &result.Code, &result.Message)
	if err != nil {
		return "", err
	}

	if result.Data == nil {
		return "", nil
	}

	return strings.TrimSpace(*result.Data), nil
}

func pickBestSubtitleURL(items []VideoSubtitleItem) string {
	if len(items) == 0 {
		return ""
	}

	// Priority policy:
	// 1) non-AI Chinese subtitles
	// 2) non-AI other language subtitles
	// 3) AI subtitles fallback
	// If the best priority has multiple different candidates, do not guess.
	tier0 := make([]string, 0)
	tier1 := make([]string, 0)
	tier2 := make([]string, 0)
	for _, item := range items {
		u := strings.TrimSpace(item.SubtitleURL)
		if u == "" {
			u = strings.TrimSpace(item.SubtitleURLV2)
		}
		if u == "" {
			continue
		}
		if strings.HasPrefix(u, "//") {
			u = "https:" + u
		}

		if item.AiType != 0 {
			tier2 = append(tier2, u)
			continue
		}

		if isChineseSubtitle(item.Lan, item.LanDoc) {
			tier0 = append(tier0, u)
		} else {
			tier1 = append(tier1, u)
		}
	}

	if selected := pickUniqueSubtitleCandidate(tier0); selected != "" {
		return selected
	}
	if len(tier0) > 0 {
		return ""
	}

	if selected := pickUniqueSubtitleCandidate(tier1); selected != "" {
		return selected
	}
	if len(tier1) > 0 {
		return ""
	}

	return pickUniqueSubtitleCandidate(tier2)
}

func pickUniqueSubtitleCandidate(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	unique := make(map[string]struct{}, len(urls))
	for _, u := range urls {
		if strings.TrimSpace(u) == "" {
			continue
		}
		unique[u] = struct{}{}
	}
	if len(unique) != 1 {
		return ""
	}
	for u := range unique {
		return u
	}
	return ""
}

func isChineseSubtitle(lan, lanDoc string) bool {
	lanNorm := strings.ToLower(strings.TrimSpace(lan))
	lanDocNorm := strings.ToLower(strings.TrimSpace(lanDoc))

	switch {
	case lanNorm == "zh-cn" || lanNorm == "zh-hans" || lanNorm == "zh":
		return true
	case strings.Contains(lanDocNorm, "中文") || strings.Contains(lanDocNorm, "汉") || strings.Contains(lanDocNorm, "漢"):
		return true
	default:
		return false
	}
}

// ResolveB23ID follows a b23.tv shortlink and finds the actual track ID
func (c *Client) ResolveB23ID(ctx context.Context, shortID string) (string, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: resolving b23.tv shortlink", "shortID", shortID)
	}

	urlStr := fmt.Sprintf("https://b23.tv/%s", shortID)

	var finalUrl string
	err := c.execute(ctx, func() error {
		req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodHead, urlStr, nil)
		if err != nil {
			return err
		}

		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		finalUrl = resp.Request.URL.String()
		return nil
	})

	if err != nil {
		return "", err
	}

	matcher := NewURLMatcher()
	id, ok := matcher.MatchURL(finalUrl)
	if !ok || strings.HasPrefix(id, "b23:") {
		return "", fmt.Errorf("could not resolve b23 link or it did not resolve to a media track (resolved to %s)", finalUrl)
	}

	return id, nil
}

// GetVideoInfo fetches metadata for a video track using its id (bvid or av).
func (c *Client) GetVideoInfo(ctx context.Context, id string) (*VideoInfoData, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: fetching video info", "id", id)
	}

	lowerId := strings.ToLower(id)
	var url string
	if strings.HasPrefix(lowerId, "av") {
		url = fmt.Sprintf("https://api.bilibili.com/x/web-interface/view?aid=%s", id[2:])
	} else {
		url = fmt.Sprintf("https://api.bilibili.com/x/web-interface/view?bvid=%s", id)
	}

	var result VideoInfoResponse
	err := c.getJSON(ctx, url, "video info", &result, &result.Code, &result.Message)
	if err != nil {
		return nil, err
	}
	return result.Data, nil
}

func (c *Client) SearchVideo(ctx context.Context, keyword string, page int) ([]VideoSearchItem, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: searching video", "keyword", keyword, "page", page)
	}
	if page <= 0 {
		page = 1
	}

	query := url.Values{}
	query.Set("search_type", "video")
	query.Set("keyword", keyword)
	query.Set("page", fmt.Sprintf("%d", page))

	apiURL := "https://api.bilibili.com/x/web-interface/search/type?" + query.Encode()

	var result VideoSearchResponse
	err := c.getJSON(ctx, apiURL, "video search", &result, &result.Code, &result.Message)
	if err != nil {
		return nil, err
	}

	if result.Data == nil {
		return nil, nil
	}
	return result.Data.Result, nil
}

// GetVideoPlayUrl fetches the actual raw dash audio streams for a video track.
func (c *Client) GetVideoPlayUrl(ctx context.Context, bvid string, cid int) ([]VideoDashAudio, error) {
	if c.logger != nil {
		c.logger.Debug("bilibili: fetching video play url", "bvid", bvid, "cid", cid)
	}

	// qn=16 and fnval=16 returns DASH format containing raw audio streams
	url := fmt.Sprintf("https://api.bilibili.com/x/player/playurl?bvid=%s&cid=%d&qn=16&fnval=16", bvid, cid)

	var result VideoPlayUrlResponse
	err := c.getJSON(ctx, url, "video play url info", &result, &result.Code, &result.Message)
	if err != nil {
		return nil, err
	}

	if result.Data == nil || len(result.Data.Dash.Audio) == 0 {
		return nil, fmt.Errorf("bilibili: no audio stream found in response")
	}

	// Collect all available audio streams
	var allAudio []VideoDashAudio
	allAudio = append(allAudio, result.Data.Dash.Audio...)

	// Also append FLAC and Dolby if available
	if result.Data.Dash.Flac != nil && result.Data.Dash.Flac.Audio != nil {
		allAudio = append(allAudio, *result.Data.Dash.Flac.Audio)
	}

	if result.Data.Dash.Dolby != nil && len(result.Data.Dash.Dolby.Audio) > 0 {
		allAudio = append(allAudio, result.Data.Dash.Dolby.Audio...)
	}

	return allAudio, nil
}

// GetVideoSubtitleURL fetches an available subtitle URL for a video.
// It performs a lightweight warmup request on the video web page first, to
// reduce mismatched/poisoned subtitle results observed on subtitle APIs.
func (c *Client) GetVideoSubtitleURL(ctx context.Context, bvid string, cid int, aid int, page int) (string, error) {
	if c.logger != nil {
		c.cookieMutex.RLock()
		cookieLen := len(c.cookie)
		hasSESSDATA := strings.Contains(c.cookie, "SESSDATA=")
		c.cookieMutex.RUnlock()

		c.logger.Debug("bilibili: fetching video subtitle list", "bvid", bvid, "cid", cid, "cookie_len", cookieLen, "cookie_has_sessdata", hasSESSDATA)
	}

	_ = c.warmupVideoPage(ctx, bvid, page)

	baseQuery := url.Values{}
	baseQuery.Set("bvid", bvid)
	baseQuery.Set("cid", fmt.Sprintf("%d", cid))
	if aid > 0 {
		baseQuery.Set("aid", fmt.Sprintf("%d", aid))
	}

	type subtitleEndpoint struct {
		Name string
		URL  string
	}

	wbiQuery := baseQuery.Encode()
	v2Query := baseQuery.Encode()

	endpoints := []subtitleEndpoint{
		{
			Name: "player.wbi.v2",
			URL:  "https://api.bilibili.com/x/player/wbi/v2?" + wbiQuery,
		},
		{
			Name: "player.v2",
			URL:  "https://api.bilibili.com/x/player/v2?" + v2Query,
		},
	}

	var lastErr error
	hasSuccessResponse := false

	for _, ep := range endpoints {
		var result VideoSubtitleResponse
		err := c.getJSON(ctx, ep.URL, "subtitle list", &result, &result.Code, &result.Message)
		if err != nil {
			lastErr = err
			if c.logger != nil {
				c.logger.Debug("bilibili: subtitle list fetch failed", "bvid", bvid, "cid", cid, "endpoint", ep.Name, "err", err)
			}
			continue
		}

		hasSuccessResponse = true

		subtitleCount := 0
		if result.Data != nil {
			subtitleCount = len(result.Data.Subtitle.Subtitles)
		}
		if c.logger != nil {
			c.logger.Debug("bilibili: subtitle list fetched", "bvid", bvid, "cid", cid, "endpoint", ep.Name, "api_code", result.Code, "subtitle_count", subtitleCount)
		}

		if ep.Name == "player.wbi.v2" && subtitleCount == 0 {
			if c.logger != nil {
				c.logger.Debug("bilibili: wbi subtitle list is empty, skip fallback endpoint to avoid poisoned subtitles", "bvid", bvid, "cid", cid)
			}
			return "", nil
		}

		if subtitleCount == 0 {
			continue
		}

		if selected := pickBestSubtitleURL(result.Data.Subtitle.Subtitles); selected != "" {
			return selected, nil
		}
	}

	if !hasSuccessResponse && lastErr != nil {
		return "", lastErr
	}

	return "", nil
}

func (c *Client) warmupVideoPage(ctx context.Context, bvid string, page int) error {
	bvid = strings.TrimSpace(bvid)
	if bvid == "" {
		return nil
	}
	if page <= 0 {
		page = 1
	}

	videoURL := fmt.Sprintf("https://www.bilibili.com/video/%s?p=%d", bvid, page)

	return c.execute(ctx, func() error {
		req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, videoURL, nil)
		if err != nil {
			return err
		}

		c.setHeaders(req)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			return err
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusBadRequest {
			return fmt.Errorf("bilibili: warmup video page status %d", resp.StatusCode)
		}
		return nil
	})
}

// GetVideoSubtitleLines fetches subtitle body lines from subtitle URL.
func (c *Client) GetVideoSubtitleLines(ctx context.Context, subtitleURL string) ([]SubtitleBodyLine, error) {
	subtitleURL = strings.TrimSpace(subtitleURL)
	if subtitleURL == "" {
		return nil, errors.New("bilibili: empty subtitle url")
	}

	if c.logger != nil {
		c.logger.Debug("bilibili: fetching subtitle body", "url", subtitleURL)
	}

	var result SubtitleBodyResponse
	err := c.getJSON(ctx, subtitleURL, "subtitle body", &result, nil, nil)
	if err != nil {
		return nil, err
	}

	return result.Body, nil
}

// nonRetryableError marks a failure the API has already adjudicated: an
// HTTP 200 carrying a non-zero business code. Asking again returns the same
// answer, so the retry loop must not spend more round trips on it.
type nonRetryableError struct{ err error }

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// apiCodeError builds a non-retryable error for a non-zero API business code.
func apiCodeError(code int, message string) error {
	return &nonRetryableError{err: fmt.Errorf("bilibili: API error code %d: %s", code, message)}
}

func isNonRetryable(err error) bool {
	var target *nonRetryableError
	return errors.As(err, &target)
}

// get requests rawURL, with retries, and passes the body of a 200 answer to parse.
func (c *Client) get(ctx context.Context, rawURL string, parse func(body []byte) error) error {
	return c.execute(ctx, func() error {
		req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return err
		}
		c.setHeaders(req)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("bilibili: unexpected status code %d: %s", resp.StatusCode, string(body))
		}
		return parse(body)
	})
}

// getJSON decodes the answer of rawURL into result. code and message point into
// result; they are nil for answers without a business code.
func (c *Client) getJSON(ctx context.Context, rawURL, what string, result any, code *int, message *string) error {
	return c.get(ctx, rawURL, func(body []byte) error {
		if err := json.Unmarshal(body, result); err != nil {
			return fmt.Errorf("bilibili: decode %s: %w", what, err)
		}
		if code != nil && *code != 0 {
			return apiCodeError(*code, *message)
		}
		return nil
	})
}

func (c *Client) execute(ctx context.Context, fn func() error) error {
	if fn == nil {
		return nil
	}

	_, err := c.breaker.Execute(func() (interface{}, error) {
		return nil, c.withRetry(ctx, fn)
	})
	return err
}

func (c *Client) withRetry(ctx context.Context, fn func() error) error {
	if fn == nil {
		return nil
	}

	retries := c.businessRetries
	if retries < 0 {
		retries = 0
	}

	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
			// A rejection the API already decided on (deleted video, region
			// lock, risk control) returns the same answer however many times
			// it is asked. Retrying only multiplies latency.
			if isNonRetryable(err) {
				return err
			}
		}

		if attempt == retries {
			break
		}

		wait := c.httpClient.Backoff(c.minBackoff, c.maxBackoff, attempt, nil)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}

	if lastErr == nil {
		lastErr = errors.New("bilibili: retry failed")
	}
	return lastErr
}
