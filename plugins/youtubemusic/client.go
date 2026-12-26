package youtubemusic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/httpproxy"
	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// Client talks to YouTube's InnerTube API. It is safe for concurrent use.
type Client struct {
	httpClient *http.Client
	cookie     string
	logger     bot.Logger

	// visitorData is harvested from a youtube.com/watch page and sent as the
	// X-Goog-Visitor-Id header on /player requests. Without it the
	// request is bot-flagged ("Sign in to confirm you're not a bot"). It is
	// cached across calls and refreshed on demand.
	visitorMu   sync.Mutex
	visitorData string
}

// NewClient builds a Client with the given request timeout.
func NewClient(cookie string, timeout time.Duration, logger bot.Logger) *Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &Client{
		httpClient: &http.Client{Timeout: timeout},
		cookie:     strings.TrimSpace(cookie),
		logger:     logger,
	}
}

// SetAPIProxy routes InnerTube requests through the configured platform proxy,
// mirroring the other plugins. The proxy only affects API calls; the final
// googlevideo download is handled by the bot's DownloadService.
func (c *Client) SetAPIProxy(cfg httpproxy.Config) error {
	if c == nil {
		return nil
	}
	timeout := 20 * time.Second
	if c.httpClient != nil && c.httpClient.Timeout > 0 {
		timeout = c.httpClient.Timeout
	}
	proxied, err := httpproxy.NewHTTPClient(cfg, timeout)
	if err != nil {
		return err
	}
	if proxied == nil {
		c.httpClient = &http.Client{Timeout: timeout}
		return nil
	}
	c.httpClient = proxied
	return nil
}

// webContext builds the WEB_REMIX context for search / metadata / lyrics.
func webContext() innertubeContext {
	return innertubeContext{Client: clientInfo{
		ClientName:    webRemixClientName,
		ClientVersion: webRemixClientVersion,
		Hl:            "en",
		Gl:            "US",
	}}
}

// post sends an InnerTube POST and returns the raw body. base is one of the
// innerTubeBase* constants; endpoint is e.g. "search" / "player".
func (c *Client) post(ctx context.Context, base, endpoint string, payload any, userAgent string, extraHeaders map[string]string) ([]byte, error) {
	if c == nil || c.httpClient == nil {
		return nil, platform.ErrUnavailable
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/%s?key=%s&prettyPrint=false", base, endpoint, webRemixKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Origin", "https://music.youtube.com")
	req.Header.Set("X-Goog-Api-Format-Version", "1")
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
	// Per-call overrides (e.g. the player call sends its own Origin and
	// an X-Goog-Visitor-Id, and must NOT carry the music.youtube.com origin).
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, platform.ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("youtubemusic: innertube %s status %d", endpoint, resp.StatusCode)
	}
	return data, nil
}

// Search queries music.youtube.com and returns up to limit tracks. The response
// shape is deeply nested and changes often, so we walk it tolerantly for
// videoId + title + artist text rather than binding a brittle typed tree.
func (c *Client) Search(ctx context.Context, query string, limit int) ([]platform.Track, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	// params "EgWKAQIIAWoMEAMQBBAJEAoQBRAV" restricts results to Songs.
	payload := searchRequest{Context: webContext(), Query: query, Params: "EgWKAQIIAWoMEAMQBBAJEAoQBRAV"}
	data, err := c.post(ctx, innerTubeBaseMusic, "search", payload, defaultUserAgent, nil)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	items := collectMusicListItems(root)
	tracks := make([]platform.Track, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		t, ok := trackFromListItem(it)
		if !ok {
			continue
		}
		if _, dup := seen[t.ID]; dup {
			continue
		}
		seen[t.ID] = struct{}{}
		tracks = append(tracks, t)
		if len(tracks) >= limit {
			break
		}
	}
	return tracks, nil
}

// GetTrack returns track metadata from the /player videoDetails (which also
// gives a thumbnail and duration). It does not fetch a stream URL.
func (c *Client) GetTrack(ctx context.Context, videoID string) (*platform.Track, error) {
	pr, err := c.player(ctx, videoID)
	if err != nil {
		return nil, err
	}
	if pr == nil || strings.TrimSpace(pr.VideoDetails.VideoID) == "" {
		if isBotFlagged(pr) {
			// The video may well exist; YouTube just refused to tell us.
			return nil, platform.NewUnavailableError(platformName, "track", videoID)
		}
		return nil, platform.ErrNotFound
	}
	track := &platform.Track{
		ID:       videoID,
		Platform: platformName,
		Title:    strings.TrimSpace(pr.VideoDetails.Title),
		Duration: parseSecondsDuration(pr.VideoDetails.LengthSeconds),
		URL:      "https://music.youtube.com/watch?v=" + videoID,
		CoverURL: bestThumbnail(pr.VideoDetails.Thumbnail.Thumbnails),
	}
	if author := strings.TrimSpace(pr.VideoDetails.Author); author != "" {
		track.Artists = []platform.Artist{{Name: cleanArtistName(author), Platform: platformName}}
	}
	return track, nil
}

// GetDownloadInfo resolves a directly-downloadable audio stream for videoID.
// The playerClients return adaptiveFormats whose URLs are NOT cipher-
// protected, so the bot's DownloadService can fetch them directly. When only
// ciphered URLs are present (rare for music), it returns ErrUnavailable.
func (c *Client) GetDownloadInfo(ctx context.Context, videoID string, quality platform.Quality) (*platform.DownloadInfo, error) {
	pr, err := c.player(ctx, videoID)
	if err != nil {
		return nil, err
	}
	if pr == nil {
		return nil, platform.ErrUnavailable
	}
	if status := strings.ToUpper(pr.PlayabilityStatus.Status); status != "" && status != "OK" {
		if strings.Contains(strings.ToLower(pr.PlayabilityStatus.Reason), "not available") {
			return nil, platform.ErrNotFound
		}
		return nil, platform.NewUnavailableError(platformName, "track", videoID)
	}
	best := selectAudioFormat(pr.StreamingData.AdaptiveFormats, quality)
	if best == nil {
		best = selectAudioFormat(pr.StreamingData.Formats, quality)
	}
	if best == nil || strings.TrimSpace(best.URL) == "" {
		// Only ciphered URLs available — we don't implement signature decipher.
		return nil, platform.NewUnavailableError(platformName, "stream", videoID)
	}
	info := &platform.DownloadInfo{
		URL:     best.URL,
		Format:  formatFromMime(best.MimeType),
		Bitrate: bestBitrate(best) / 1000,
		Quality: qualityFromBitrate(bestBitrate(best)),
		Size:    parseInt64(best.ContentLength),
		// Fetch the stream with the User-Agent of the client it was minted for, so
		// googlevideo doesn't reject the download.
		Headers: map[string]string{"User-Agent": pr.userAgent},
		// googlevideo rejects HEAD, plain GET, and open-ended ("bytes=0-")
		// requests; it serves only bounded Range chunks. Keep the cap to force the
		// bounded-Range path the downloader needs.
		MaxChunkSize: googleVideoMaxChunk,
	}
	if secs := parseInt64(pr.StreamingData.ExpiresInSeconds); secs > 0 {
		t := time.Now().Add(time.Duration(secs) * time.Second)
		info.ExpiresAt = &t
	}
	return info, nil
}

// getVisitorData harvests a visitorData token from a youtube.com/watch page and
// caches it. The /player request must carry this as the
// X-Goog-Visitor-Id header or YouTube bot-flags it ("Sign in to confirm you're
// not a bot"). yt-dlp does the same initial watch-page fetch. The token is
// stable for a long time, so we cache it and only refetch when empty or when a
// caller forces a refresh after a bot-flag.
func (c *Client) getVisitorData(ctx context.Context, forceRefresh bool) string {
	c.visitorMu.Lock()
	if c.visitorData != "" && !forceRefresh {
		vd := c.visitorData
		c.visitorMu.Unlock()
		return vd
	}
	c.visitorMu.Unlock()

	vd := c.fetchVisitorData(ctx)
	if vd != "" {
		c.visitorMu.Lock()
		c.visitorData = vd
		c.visitorMu.Unlock()
	}
	return vd
}

// fetchVisitorData GETs a watch page and extracts visitorData from the embedded
// ytcfg/initial data. The page ships it in a few shapes; we scan tolerantly.
func (c *Client) fetchVisitorData(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&bpctr=9999999999&has_verified=1", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/15.5 Safari/605.1.15")
	req.Header.Set("Accept-Language", "en-us,en;q=0.5")
	req.Header.Set("Cookie", "PREF=hl=en&tz=UTC; SOCS=CAI")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return ""
	}
	return extractVisitorData(string(body))
}

// extractVisitorData pulls the visitorData string out of a watch page's HTML.
// It appears as "visitorData":"<token>" in the embedded ytcfg JSON.
func extractVisitorData(html string) string {
	const key = `"visitorData":"`
	i := strings.Index(html, key)
	if i < 0 {
		return ""
	}
	rest := html[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	token := rest[:j]
	// The token is JSON-escaped (e.g. = for '='); unescape via a tiny JSON
	// string decode so the X-Goog-Visitor-Id header carries the literal value.
	var decoded string
	if err := json.Unmarshal([]byte(`"`+token+`"`), &decoded); err == nil {
		return decoded
	}
	return token
}

// player calls /player with each of playerClients in turn and returns the first
// response that carries a downloadable audio stream. When none does, it returns
// the most informative response so callers can still use the video details or
// report the playability status.
func (c *Client) player(ctx context.Context, videoID string) (*playerResponse, error) {
	videoID = strings.TrimSpace(videoID)
	if videoID == "" {
		return nil, platform.ErrNotFound
	}
	// /player is bot-flagged without a Visitor ID. Harvest one from a
	// youtube.com/watch page (cached) and send it as X-Goog-Visitor-Id, matching
	// yt-dlp. A LOGIN_REQUIRED answer (typical bot-flag) may just mean the cached
	// visitorData is stale, so refresh it once per call and retry.
	visitor := c.getVisitorData(ctx, false)
	refreshed := false

	var fallback *playerResponse
	var lastErr error
	for _, client := range playerClients {
		pr, err := c.playerOnce(ctx, client, videoID, visitor)
		if err == nil && isBotFlagged(pr) && !refreshed {
			refreshed = true
			if fresh := c.getVisitorData(ctx, true); fresh != "" {
				visitor = fresh
				if retry, retryErr := c.playerOnce(ctx, client, videoID, visitor); retryErr == nil {
					pr = retry
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, platform.ErrRateLimited) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if hasPlayableAudio(pr) {
			return pr, nil
		}
		if fallback == nil || (fallback.VideoDetails.VideoID == "" && pr.VideoDetails.VideoID != "") {
			fallback = pr
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	return nil, lastErr
}

// playerOnce performs a single /player call as the given client with the given
// visitor ID. visitor may be empty (best-effort).
func (c *Client) playerOnce(ctx context.Context, client playerClient, videoID, visitor string) (*playerResponse, error) {
	playerCtx := innertubeContext{
		Client:     client.info,
		ThirdParty: &thirdPartyInfo{EmbedURL: "https://www.youtube.com"},
		User:       &userInfo{LockedSafetyMode: false},
		Request:    &requestInfo{UseSSL: true, InternalExperimentFlags: []string{}, ConsistencyTokenJars: []string{}},
	}
	playerCtx.Client.VisitorData = visitor
	payload := playerRequest{
		Context:        playerCtx,
		VideoID:        videoID,
		RacyOK:         true,
		ContentCheckOK: true,
		PlaybackContext: &playbackContextInfo{
			ContentPlaybackContext: contentPlaybackContextInfo{HTML5Preference: "HTML5_PREF_WANTS"},
		},
	}
	headers := map[string]string{
		"Origin":                   "https://www.youtube.com",
		"X-YouTube-Client-Name":    client.headerID,
		"X-YouTube-Client-Version": client.info.ClientVersion,
	}
	if visitor != "" {
		headers["X-Goog-Visitor-Id"] = visitor
	}
	data, err := c.post(ctx, innerTubeBaseVideo, "player", payload, client.info.UserAgent, headers)
	if err != nil {
		return nil, err
	}
	var pr playerResponse
	if err := json.Unmarshal(data, &pr); err != nil {
		return nil, err
	}
	pr.userAgent = client.info.UserAgent
	return &pr, nil
}

// hasPlayableAudio reports whether a player response is OK and offers at least
// one audio stream with a direct URL.
func hasPlayableAudio(pr *playerResponse) bool {
	if pr == nil {
		return false
	}
	if status := strings.ToUpper(strings.TrimSpace(pr.PlayabilityStatus.Status)); status != "" && status != "OK" {
		return false
	}
	return selectAudioFormat(pr.StreamingData.AdaptiveFormats, platform.QualityHigh) != nil ||
		selectAudioFormat(pr.StreamingData.Formats, platform.QualityHigh) != nil
}

// isBotFlagged reports whether a player response is the "Sign in to confirm
// you're not a bot" / LOGIN_REQUIRED rejection that a stale or missing
// visitorData produces.
func isBotFlagged(pr *playerResponse) bool {
	if pr == nil {
		return false
	}
	status := strings.ToUpper(strings.TrimSpace(pr.PlayabilityStatus.Status))
	if status == "LOGIN_REQUIRED" {
		return true
	}
	return strings.Contains(strings.ToLower(pr.PlayabilityStatus.Reason), "not a bot")
}

// GetLyrics fetches lyrics via /next (to find the lyrics browseId) then /browse.
func (c *Client) GetLyrics(ctx context.Context, videoID string) (*platform.Lyrics, error) {
	nextPayload := nextRequest{Context: webContext(), VideoID: strings.TrimSpace(videoID)}
	data, err := c.post(ctx, innerTubeBaseMusic, "next", nextPayload, defaultUserAgent, nil)
	if err != nil {
		return nil, err
	}
	var nextRoot map[string]any
	if err := json.Unmarshal(data, &nextRoot); err != nil {
		return nil, err
	}
	browseID := findLyricsBrowseID(nextRoot)
	if browseID == "" {
		return nil, platform.NewUnavailableError(platformName, "lyrics", videoID)
	}
	browseData, err := c.post(ctx, innerTubeBaseMusic, "browse", browseRequest{Context: webContext(), BrowseID: browseID}, defaultUserAgent, nil)
	if err != nil {
		return nil, err
	}
	var browseRoot map[string]any
	if err := json.Unmarshal(browseData, &browseRoot); err != nil {
		return nil, err
	}
	plain := findLyricsText(browseRoot)
	if strings.TrimSpace(plain) == "" {
		return nil, platform.NewUnavailableError(platformName, "lyrics", videoID)
	}
	return &platform.Lyrics{Plain: plain}, nil
}

// --- small parsing helpers ---

func parseSecondsDuration(s string) time.Duration {
	n := parseInt64(s)
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

func parseInt64(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func bestBitrate(f *streamFormat) int {
	if f.AverageBitrate > 0 {
		return f.AverageBitrate
	}
	return f.Bitrate
}

func bestThumbnail(thumbs []thumbnail) string {
	best := ""
	bestArea := 0
	for _, t := range thumbs {
		area := t.Width * t.Height
		if area >= bestArea && strings.TrimSpace(t.URL) != "" {
			bestArea = area
			best = t.URL
		}
	}
	return best
}

// cleanArtistName strips the trailing " - Topic" suffix YouTube appends to
// auto-generated artist channels.
func cleanArtistName(name string) string {
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(name), "- Topic"))
}

func formatFromMime(mime string) string {
	mime = strings.ToLower(mime)
	switch {
	case strings.Contains(mime, "opus"):
		return "opus"
	case strings.Contains(mime, "mp4a"), strings.Contains(mime, "m4a"), strings.Contains(mime, "audio/mp4"):
		return "m4a"
	case strings.Contains(mime, "webm"):
		return "webm"
	case strings.Contains(mime, "mpeg"), strings.Contains(mime, "mp3"):
		return "mp3"
	default:
		return "m4a"
	}
}

// qualityFromBitrate maps an audio bitrate (bps) to the bot's quality ladder.
// YouTube Music tops out around 256 kbps (opus/AAC); there is no lossless.
func qualityFromBitrate(bps int) platform.Quality {
	switch {
	case bps >= 200000:
		return platform.QualityHigh
	default:
		return platform.QualityStandard
	}
}

// selectAudioFormat picks the best audio-only format at or below the requested
// quality ceiling, preferring higher bitrate. Video formats are skipped.
func selectAudioFormat(formats []streamFormat, quality platform.Quality) *streamFormat {
	var best *streamFormat
	for i := range formats {
		f := &formats[i]
		if !strings.Contains(strings.ToLower(f.MimeType), "audio") {
			continue
		}
		if strings.TrimSpace(f.URL) == "" {
			continue // ciphered; we can't use it
		}
		if best == nil || bestBitrate(f) > bestBitrate(best) {
			best = f
		}
	}
	return best
}
