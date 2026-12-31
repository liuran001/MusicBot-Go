package applemusic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/httpproxy"
	logpkg "github.com/liuran001/MusicBot-Go/bot/logger"
	"github.com/liuran001/MusicBot-Go/bot/platform"

	widevine "github.com/iyear/gowidevine"
)

const (
	appleMusicBaseURL = "https://amp-api.music.apple.com"
	appleMusicOrigin  = "https://music.apple.com"
	// appleMusicUA is the browser identity for the web page and web playback;
	// catalog and account requests use the app's own identity.
	appleMusicUA             = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/110.0.0.0 Safari/537.36"
	appleMusicAPIUA          = "Music/5.0.2"
	appleMusicSongExtensions = "extendedAssetUrls,audioVariants"
	defaultArtworkSize       = 1200
)

// Client is the Apple Music API client.
type Client struct {
	httpClient        *http.Client
	developerToken    string
	mediaUserToken    string
	storefront        string
	language          string
	languageExplicit  bool             // user explicitly configured language; don't override on storefront auto-detect
	wrapperHost       string           // Host of the wrapper service (e.g. "127.0.0.1"), empty = disabled
	wvDevice          *widevine.Device // Widevine L3 device for native decryption
	accountMu         sync.RWMutex     // guards mediaUserToken, storefront, language and the fields below
	detectMu          sync.Mutex       // serializes storefront detection
	storefrontToken   string           // media-user-token the storefront was detected for
	storefrontRetryAt time.Time
	logger            *logpkg.Logger
	persistFunc       func(pairs map[string]string) error
	tokenMu           sync.RWMutex
}

// NewClient creates an Apple Music API client.
func NewClient(mediaUserToken, storefront, language string, timeout time.Duration, logger *logpkg.Logger) *Client {
	if storefront == "" {
		storefront = "us"
	}
	if language == "" {
		language = "en-US"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		httpClient:     &http.Client{Timeout: timeout},
		mediaUserToken: normalizeMediaUserToken(mediaUserToken),
		storefront:     storefront,
		language:       language,
		logger:         logger,
	}
}

// SetAPIProxy configures the HTTP client proxy.
func (c *Client) SetAPIProxy(cfg httpproxy.Config) error {
	if c == nil {
		return nil
	}
	timeout := 30 * time.Second
	if c.httpClient != nil && c.httpClient.Timeout > 0 {
		timeout = c.httpClient.Timeout
	}
	proxiedClient, err := httpproxy.NewHTTPClient(cfg, timeout)
	if err != nil {
		return err
	}
	if proxiedClient == nil {
		c.httpClient = &http.Client{Timeout: timeout}
		return nil
	}
	c.httpClient = proxiedClient
	return nil
}

// --- Developer Token ---

var (
	jsAssetPattern = regexp.MustCompile(`/assets/index[^"'\s]*\.js`)
	tokenPattern   = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{40,}\.[A-Za-z0-9_-]{40,}\.[A-Za-z0-9_-]{40,}`)
)

func (c *Client) ensureDeveloperToken(ctx context.Context) error {
	c.tokenMu.RLock()
	if c.developerToken != "" {
		c.tokenMu.RUnlock()
		return nil
	}
	c.tokenMu.RUnlock()

	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	// Double-check after acquiring write lock.
	if c.developerToken != "" {
		return nil
	}

	token, err := c.fetchDeveloperToken(ctx)
	if err != nil {
		return fmt.Errorf("applemusic: fetch developer token: %w", err)
	}
	c.developerToken = token
	if c.logger != nil {
		c.logger.Debug("applemusic: developer token fetched", "length", len(token))
	}
	return nil
}

func (c *Client) fetchDeveloperToken(ctx context.Context) (string, error) {
	// Step 1: Fetch the Apple Music homepage.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, appleMusicOrigin, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", appleMusicUA)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	html := string(body)

	// Step 2: Find JS bundle URL.
	match := jsAssetPattern.FindString(html)
	if match == "" {
		return "", fmt.Errorf("js bundle URL not found in homepage")
	}
	jsURL := appleMusicOrigin + match

	// Step 3: Fetch the JS bundle.
	jsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, jsURL, nil)
	if err != nil {
		return "", err
	}
	jsReq.Header.Set("User-Agent", appleMusicUA)

	jsResp, err := c.httpClient.Do(jsReq)
	if err != nil {
		return "", err
	}
	defer jsResp.Body.Close()

	jsBody, err := io.ReadAll(io.LimitReader(jsResp.Body, 10*1024*1024))
	if err != nil {
		return "", err
	}

	// Step 4: Extract JWT token.
	token := tokenPattern.FindString(string(jsBody))
	if token == "" {
		return "", fmt.Errorf("JWT token not found in JS bundle")
	}
	return token, nil
}

func (c *Client) clearDeveloperToken() {
	c.tokenMu.Lock()
	c.developerToken = ""
	c.tokenMu.Unlock()
}

func (c *Client) getDeveloperToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.developerToken
}

// --- HTTP Requests ---

func (c *Client) doRequest(ctx context.Context, reqURL string) ([]byte, error) {
	if err := c.ensureDeveloperToken(ctx); err != nil {
		return nil, err
	}
	return c.doRequestInner(ctx, reqURL, c.userToken(ctx), true)
}

func (c *Client) doRequestInner(ctx context.Context, reqURL, userToken string, retry bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+c.getDeveloperToken())
	req.Header.Set("Origin", appleMusicOrigin)
	req.Header.Set("User-Agent", appleMusicAPIUA)
	req.Header.Set("Accept", "application/json")
	if userToken != "" {
		req.Header.Set("media-user-token", userToken)
		// Also set as cookie — some endpoints (lyrics) require cookie-based auth.
		req.AddCookie(&http.Cookie{Name: "media-user-token", Value: userToken})
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, err
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusUnauthorized:
		if retry {
			c.clearDeveloperToken()
			if err := c.ensureDeveloperToken(ctx); err != nil {
				return nil, err
			}
			return c.doRequestInner(ctx, reqURL, userToken, false)
		}
		return nil, &platform.PlatformError{Platform: "applemusic", Resource: "api", Err: platform.ErrAuthRequired}
	case http.StatusForbidden:
		// Account endpoints answer 403 for an invalid or expired media-user-token.
		if strings.HasPrefix(req.URL.Path, "/v1/me/") {
			return nil, &platform.PlatformError{Platform: "applemusic", Resource: "account", Err: platform.ErrAuthRequired}
		}
		return nil, fmt.Errorf("applemusic: HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	case http.StatusTooManyRequests:
		return nil, platform.NewRateLimitedError("applemusic")
	case http.StatusNotFound:
		return nil, platform.NewNotFoundError("applemusic", "resource", reqURL)
	default:
		return nil, fmt.Errorf("applemusic: HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	}
}

// --- Search ---

func (c *Client) Search(ctx context.Context, query string, limit int) ([]platform.Track, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 25 {
		limit = 25
	}

	storefront, language := c.region(ctx)
	params := songLinkQuery(language)
	params.Set("term", query)
	params.Set("types", "songs")
	params.Set("limit", strconv.Itoa(limit))
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "search", params))
	if err != nil {
		return nil, err
	}
	if resp.Results == nil || resp.Results.Songs == nil {
		return nil, nil
	}

	tracks := make([]platform.Track, 0, len(resp.Results.Songs.Data))
	for _, song := range resp.Results.Songs.Data {
		tracks = append(tracks, convertSong(song))
	}
	return tracks, nil
}

// --- Track ---

func (c *Client) GetTrack(ctx context.Context, trackID string) (*platform.Track, error) {
	song, err := c.fetchSong(ctx, trackID)
	if err != nil {
		return nil, err
	}
	track := convertSong(*song)
	return &track, nil
}

func (c *Client) fetchSong(ctx context.Context, trackID string) (*appleMusicResource, error) {
	storefront, language := c.region(ctx)
	params := songLinkQuery(language)
	params.Set("extend", appleMusicSongExtensions)
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "songs/"+url.PathEscape(trackID), params))
	if err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 {
		return nil, platform.NewNotFoundError("applemusic", "track", trackID)
	}
	return &resp.Data[0], nil
}

// --- Album ---

func (c *Client) GetAlbum(ctx context.Context, albumID string) (*platform.Album, []platform.Track, error) {
	storefront, language := c.region(ctx)
	params := songLinkQuery(language)
	params.Set("include", "tracks,artists")
	// The album is itself an albums resource; limiting that type would strip it.
	params.Del("fields[albums]")
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "albums/"+url.PathEscape(albumID), params))
	if err != nil {
		return nil, nil, err
	}
	if len(resp.Data) == 0 {
		return nil, nil, platform.NewNotFoundError("applemusic", "album", albumID)
	}

	album := convertAlbum(resp.Data[0])
	tracks, err := c.allTracks(ctx, resp.Data[0], language)
	if err != nil {
		return nil, nil, err
	}
	return &album, tracks, nil
}

// --- Artist ---

func (c *Client) GetArtist(ctx context.Context, artistID string) (*platform.Artist, error) {
	storefront, language := c.region(ctx)
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "artists/"+url.PathEscape(artistID), url.Values{"l": {language}}))
	if err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 {
		return nil, platform.NewNotFoundError("applemusic", "artist", artistID)
	}

	artist := convertArtist(resp.Data[0])
	return &artist, nil
}

// --- Playlist ---

func (c *Client) GetPlaylist(ctx context.Context, playlistID string) (*platform.Playlist, error) {
	storefront, language := c.region(ctx)
	params := songLinkQuery(language)
	params.Set("include", "tracks")
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "playlists/"+url.PathEscape(playlistID), params))
	if err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 {
		return nil, platform.NewNotFoundError("applemusic", "playlist", playlistID)
	}

	res := resp.Data[0]
	attrs := res.Attributes
	tracks, err := c.allTracks(ctx, res, language)
	if err != nil {
		return nil, err
	}

	return &platform.Playlist{
		ID:          res.ID,
		Platform:    "applemusic",
		Title:       attrs.Name,
		Description: descriptionText(attrs.Description),
		CoverURL:    formatArtworkURL(attrs.Artwork, defaultArtworkSize),
		Creator:     attrs.CuratorName,
		TrackCount:  maxInt(attrs.TrackCount, len(tracks)),
		Tracks:      tracks,
		URL:         attrs.URL,
	}, nil
}

// --- Lyrics ---

// GetLyricsTTML returns Apple Music's TTML document for a track: word-timed when
// Apple has it, line-timed otherwise.
func (c *Client) GetLyricsTTML(ctx context.Context, trackID string) (string, error) {
	ttml, err := c.fetchLyricsTTML(ctx, trackID, "syllable-lyrics")
	if err == nil || ctx.Err() != nil || errors.Is(err, platform.ErrRateLimited) {
		return ttml, err
	}
	// Some tracks and storefronts only have line lyrics.
	return c.fetchLyricsTTML(ctx, trackID, "lyrics")
}

func (c *Client) fetchLyricsTTML(ctx context.Context, trackID, endpoint string) (string, error) {
	storefront, language := c.region(ctx)
	path := "songs/" + url.PathEscape(trackID) + "/" + endpoint
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, path, url.Values{"l": {language}}))
	if err != nil {
		return "", err
	}
	if len(resp.Data) == 0 || strings.TrimSpace(resp.Data[0].Attributes.TTML) == "" {
		return "", platform.NewUnavailableError("applemusic", "lyrics", trackID)
	}
	return resp.Data[0].Attributes.TTML, nil
}

// --- Download ---

func (c *Client) GetDownloadInfo(ctx context.Context, trackID string, quality platform.Quality) (*platform.DownloadInfo, error) {
	// Fetch song details to confirm the track exists / is available.
	song, err := c.fetchSong(ctx, trackID)
	if err != nil {
		return nil, err
	}
	if quality == platform.QualityAtmos {
		available := appleMusicAtmosAvailability(
			song.Attributes.AudioTraits,
			song.Attributes.AudioVariants,
		)
		// A nil signal is deliberately not rejected: older storefront/API
		// responses may omit both fields even though the wrapper manifest still
		// contains an Atmos stream. Only an explicit catalog "no" is definitive.
		if available != nil && !*available {
			return nil, platform.NewInvalidQualityError("applemusic", trackID, quality)
		}
	}

	// Routing across the two decrypt paths:
	//   - lossless / Hi-Res / Atmos: ONLY obtainable via the external FairPlay wrapper
	//     (Apple refuses Widevine for enhancedHls, returns -1002). Built-in
	//     native decrypt tops out at AAC 256k.
	//   - standard: prefer the wrapper's 128k AAC stream when a wrapper is
	//     available (true "standard" tier); otherwise fall back to native AAC
	//     256k (better than nothing, zero-config).
	//   - high: native AAC 256k is exactly this tier, so use it directly.
	hasWrapper := strings.TrimSpace(c.wrapperHost) != ""
	wantsAtmos := quality == platform.QualityAtmos
	wantsEnhanced := quality == platform.QualityLossless || quality == platform.QualityHiRes || wantsAtmos
	preferWrapper := wantsEnhanced || quality == platform.QualityStandard

	// Priority 1: external wrapper via enhancedHls (lossless/Hi-Res/Atmos, or the
	// 128k AAC stream for standard).
	if preferWrapper && hasWrapper {
		info, err := c.fetchViaWrapper(ctx, trackID, quality)
		if err == nil && info != nil {
			return info, nil
		}
		// Lossless and Atmos remain strict formats. Hi-Res selection may resolve
		// to a lossless ALAC rendition when the track has no >48kHz master; the
		// returned DownloadInfo carries that resolved quality instead of
		// mislabelling it as Hi-Res.
		if wantsEnhanced {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("no suitable enhancedHls variant for quality %s", quality)
		}
		if c.logger != nil {
			c.logger.Warn("applemusic: wrapper fetch failed, falling back to native AAC",
				"track_id", trackID, "quality", quality.String(), "error", err)
		}
	} else if wantsEnhanced && !hasWrapper {
		return nil, fmt.Errorf("applemusic: %s requested but wrapper host not configured", quality)
	}

	// Priority 2: Native Widevine decryption (built-in, AAC 256k, zero-config).
	if c.wvDevice != nil && c.MediaUserToken() != "" {
		info, err := c.fetchDecrypted(ctx, trackID)
		if err == nil && info != nil {
			return info, nil
		}
		if c.logger != nil {
			c.logger.Warn("applemusic: native decrypt failed, trying fallback", "track_id", trackID, "error", err)
		}
	}

	// Priority 3: External wrapper for any remaining case (e.g. high, or when
	// native decrypt was unavailable).
	if !preferWrapper && hasWrapper {
		info, err := c.fetchViaWrapper(ctx, trackID, quality)
		if err == nil && info != nil {
			return info, nil
		}
		if c.logger != nil {
			c.logger.Warn("applemusic: wrapper decrypt failed, trying fallback", "track_id", trackID, "error", err)
		}
	}

	// No full-quality source succeeded. We intentionally do NOT fall back to the
	// 30-second preview clip or to the still-encrypted web playback file: neither
	// is a playable download, so treat it as "track unavailable".
	return nil, platform.NewUnavailableError("applemusic", "track", trackID)
}

// fetchDecrypted performs native Go Widevine decryption for a full quality track.
// Uses a custom DownloadFunc to run the decryption pipeline and write to disk.
func (c *Client) fetchDecrypted(_ context.Context, trackID string) (*platform.DownloadInfo, error) {
	if c.wvDevice == nil {
		return nil, fmt.Errorf("widevine device not configured")
	}

	downloadFn := func(ctx context.Context, info *platform.DownloadInfo, destPath string, progress func(written, total int64)) (int64, error) {
		// Decrypts straight to destPath — the track never sits in a []byte here.
		if _, err := c.decryptTrackToFile(ctx, trackID, c.wvDevice, destPath); err != nil {
			return 0, fmt.Errorf("applemusic: decrypt track %s: %w", trackID, err)
		}

		// Decryption yields a fragmented MP4, which won't show a progress bar /
		// seek in Telegram or many desktop players. Remux to progressive MP4.
		if err := remuxToProgressive(ctx, destPath); err != nil {
			if c.logger != nil {
				c.logger.Warn("applemusic: remux to progressive failed (file may not seek)",
					"track_id", trackID, "error", err)
			}
		}

		fi, statErr := os.Stat(destPath)
		var n int64
		if statErr == nil {
			n = fi.Size()
		}
		if progress != nil {
			progress(n, n)
		}
		return n, nil
	}

	if c.logger != nil {
		c.logger.Debug("applemusic: using native widevine decrypt", "track_id", trackID)
	}

	return &platform.DownloadInfo{
		URL:        "widevine://" + trackID,
		Format:     "m4a",
		Bitrate:    256,
		Quality:    platform.QualityHigh,
		Downloader: downloadFn,
	}, nil
}

const webPlaybackURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/webPlayback"

// webPlaybackResponse is the response from the WebPlayback API.
type webPlaybackResponse struct {
	SongList []webPlaybackSong `json:"songList"`
}

type webPlaybackSong struct {
	SongID string             `json:"songId"`
	Assets []webPlaybackAsset `json:"assets"`
}

type webPlaybackAsset struct {
	Flavor   string              `json:"flavor"`
	URL      string              `json:"URL"`
	FileSize int64               `json:"file-size"`
	Metadata webPlaybackMetadata `json:"metadata"`
}

type webPlaybackMetadata struct {
	FileExtension string `json:"fileExtension"`
	BitRate       int    `json:"bitRate"`
	SampleRate    int    `json:"sampleRate"`
	ItemName      string `json:"itemName"`
	Duration      int    `json:"duration"` // millis
}

// --- Wrapper Decryption ---

// fetchViaWrapper decrypts an enhancedHls stream (ALAC lossless / Hi-Res /
// Atmos) through the WorldObservationLog/wrapper FairPlay service.
//
// The full flow:
//  1. Resolve the enhancedHls master playlist. For Hi-Res/Atmos, prefer the
//     wrapper's device m3u8 (port 20020) — the catalog enhancedHls is a trimmed
//     "_lossless" variant (ALAC ≤48kHz/24bit, no true Hi-Res/Atmos). Fall back
//     to the catalog enhancedHls when the device m3u8 is unavailable.
//  2. Pick the stream variant matching the requested quality.
//  3. Fetch the variant media playlist (per-segment skd:// keys + mp4 URL).
//  4. Download the single byte-range mp4 from CDN.
//  5. Stream each cbcs sample through wrapper port 10020 to decrypt in place,
//     remux to a progressive MP4, then (ALAC) run alacfix on the progressive
//     file — alacfix needs the progressive sample table to locate packets.
func (c *Client) fetchViaWrapper(ctx context.Context, trackID string, quality platform.Quality) (*platform.DownloadInfo, error) {
	host := strings.TrimSpace(c.wrapperHost)
	if host == "" {
		return nil, fmt.Errorf("wrapper host not configured")
	}

	wrapper := NewWrapperClient(host)

	// Resolve the enhancedHls master playlist. The catalog API's enhancedHls is
	// a trimmed "_lossless" variant: ALAC capped at 48kHz/24bit, no true Hi-Res
	// (96/192kHz) and no Atmos. The wrapper's device m3u8 port (20020) returns
	// the full "_default" master with those streams. For Hi-Res/Atmos requests
	// we must use the device m3u8; for AAC/standard the catalog is enough.
	wantBest := quality == platform.QualityHiRes || quality == platform.QualityAtmos
	var masterURL string
	if wantBest {
		if devURL, err := wrapper.GetM3U8URL(ctx, trackID); err == nil && strings.HasSuffix(devURL, ".m3u8") {
			masterURL = devURL
		} else if c.logger != nil {
			c.logger.Warn("applemusic: device m3u8 unavailable, falling back to catalog enhancedHls",
				"track_id", trackID, "error", err)
		}
	}
	if masterURL == "" {
		catalogURL, err := c.enhancedHLSMasterURL(ctx, trackID)
		if err != nil {
			return nil, fmt.Errorf("enhancedHls master: %w", err)
		}
		masterURL = catalogURL
	}

	masterBody, err := c.downloadURL(ctx, masterURL)
	if err != nil {
		return nil, fmt.Errorf("fetch enhancedHls master: %w", err)
	}
	variants, err := parseEnhancedHLSMaster(string(masterBody))
	if err != nil {
		return nil, err
	}
	variant, ok := selectVariantForQuality(variants, quality)
	if !ok {
		return nil, fmt.Errorf("no suitable enhancedHls variant for quality %s", quality)
	}

	mediaURL := variant.URI
	if !strings.HasPrefix(mediaURL, "http") {
		base := masterURL[:strings.LastIndex(masterURL, "/")+1]
		mediaURL = base + mediaURL
	}

	resolvedQuality := variantQuality(variant)
	resolvedBitrate := variant.AvgBW / 1000
	if resolvedBitrate <= 0 {
		resolvedBitrate = 256
	}
	format := "m4a"
	isALAC := variant.isALAC()

	downloadFn := func(ctx context.Context, info *platform.DownloadInfo, destPath string, progress func(written, total int64)) (int64, error) {
		// Fetch the variant's media playlist (per-segment keys + mp4 URL).
		mediaBody, err := c.downloadURL(ctx, mediaURL)
		if err != nil {
			return 0, fmt.Errorf("fetch media playlist: %w", err)
		}
		media, err := parseEnhancedHLSMedia(mediaURL, string(mediaBody))
		if err != nil {
			return 0, err
		}

		// Stream the encrypted mp4 to a scratch file rather than buffering it.
		// A lossless track is tens of megabytes and a []byte here would stay
		// resident for this whole closure — i.e. through decrypt, remux and
		// alacfix — which is what used to push the container past its memory
		// limit and get the process OOM-killed on small hosts.
		encPath := destPath + ".enc"
		encSize, err := c.downloadToFile(ctx, media.MP4URL, encPath)
		if err != nil {
			return 0, fmt.Errorf("download encrypted mp4: %w", err)
		}
		defer os.Remove(encPath)
		if progress != nil {
			progress(encSize/2, encSize)
		}

		encFile, err := os.Open(encPath)
		if err != nil {
			return 0, fmt.Errorf("open encrypted mp4: %w", err)
		}
		defer encFile.Close()

		f, err := createFile(destPath)
		if err != nil {
			return 0, err
		}

		// Decrypt via the wrapper (FairPlay cbcs, per-fragment/per-sample).
		if err := wrapper.DecryptEnhancedHLS(ctx, trackID, encFile, media.SegKeys, f); err != nil {
			f.Close()
			return 0, fmt.Errorf("wrapper decrypt: %w", err)
		}
		if err := f.Close(); err != nil {
			return 0, fmt.Errorf("close output: %w", err)
		}
		// Release the ciphertext before the remux/alacfix passes below.
		encFile.Close()
		_ = os.Remove(encPath)

		// The wrapper emits a fragmented MP4 (samples in moof/trun, moov's stsz
		// advertises 0 samples); remux to progressive first so it shows a
		// progress bar / seeks in Telegram and desktop players. This must happen
		// BEFORE alacfix, because alacfix locates packets via the progressive
		// sample table (stsz/stsc/stco) — on the fragmented file it would find
		// zero packets and patch nothing.
		if err := remuxToProgressive(ctx, destPath); err != nil {
			if c.logger != nil {
				c.logger.Warn("applemusic: remux to progressive failed (file may not seek)",
					"track_id", trackID, "error", err)
			}
		}

		// ALAC packets from Apple sometimes lack the TYPE_END terminator, which
		// trips ffmpeg ("invalid element channel count") and stalls players at
		// the first bad packet. Patch in place, on the now-progressive file.
		// This is a no-op for files without the defect; failures are non-fatal.
		if isALAC {
			if err := fixALACFile(destPath); err != nil && c.logger != nil {
				c.logger.Warn("applemusic: alac fix failed (file may still play)",
					"track_id", trackID, "error", err)
			}
		}

		fi, statErr := os.Stat(destPath)
		var n int64
		if statErr == nil {
			n = fi.Size()
		}
		if progress != nil {
			progress(n, n)
		}
		return n, nil
	}

	if c.logger != nil {
		c.logger.Debug("applemusic: using wrapper for decrypted download",
			"track_id", trackID, "wrapper_host", host,
			"codecs", variant.Codecs, "quality", resolvedQuality.String())
	}

	return &platform.DownloadInfo{
		URL:        fmt.Sprintf("wrapper://%s/%s", host, trackID),
		Format:     format,
		Bitrate:    resolvedBitrate,
		Quality:    resolvedQuality,
		Downloader: downloadFn,
	}, nil
}

// variantQuality maps a selected enhancedHls variant to the unified Quality.
func variantQuality(v enhancedHLSVariant) platform.Quality {
	switch {
	case v.isALAC():
		if v.SampleRate > 48000 {
			return platform.QualityHiRes
		}
		return platform.QualityLossless
	case v.isAtmos():
		return platform.QualityAtmos
	case v.isAAC():
		if v.AvgBW >= 200000 {
			return platform.QualityHigh
		}
		return platform.QualityStandard
	default:
		return platform.QualityHigh
	}
}

// enhancedHLSMasterURL fetches the catalog song and returns its enhancedHls
// master playlist URL (the source of lossless/Hi-Res/Atmos streams).
func (c *Client) enhancedHLSMasterURL(ctx context.Context, trackID string) (string, error) {
	storefront, language := c.region(ctx)
	params := url.Values{"extend": {appleMusicSongExtensions}, "l": {language}}
	resp, err := c.fetchCatalog(ctx, catalogURL(storefront, "songs/"+url.PathEscape(trackID), params))
	if err != nil {
		return "", err
	}
	if len(resp.Data) == 0 || resp.Data[0].Attributes.ExtendedAssetUrls == nil {
		return "", fmt.Errorf("no extendedAssetUrls (track may lack lossless entitlement)")
	}
	url := strings.TrimSpace(resp.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls)
	if url == "" {
		return "", fmt.Errorf("empty enhancedHls URL")
	}
	return url, nil
}

// downloadURL downloads a URL and returns its content as bytes.
func (c *Client) downloadURL(ctx context.Context, targetURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", appleMusicUA)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, targetURL)
	}
	return io.ReadAll(resp.Body)
}

// downloadToFile streams a URL straight to path and returns the bytes written,
// never holding the body in memory.
//
// This is the path used for encrypted track data, which can be tens of
// megabytes for lossless: buffering it would dominate the process's memory
// footprint for the entire download→decrypt→remux→alacfix chain.
func (c *Client) downloadToFile(ctx context.Context, targetURL, path string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", appleMusicUA)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d for %s", resp.StatusCode, targetURL)
	}

	f, err := createFile(path)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return 0, fmt.Errorf("write %s: %w", path, err)
	}
	return n, nil
}

// createFile creates a file for writing, creating parent directories as needed.
func createFile(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	return os.Create(path)
}

// --- API Types ---

type appleMusicResponse struct {
	Results *appleMusicSearchResults `json:"results,omitempty"`
	Data    []appleMusicResource     `json:"data,omitempty"`
	Next    string                   `json:"next,omitempty"`
	Meta    *appleMusicMeta          `json:"meta,omitempty"`
	Errors  []appleMusicError        `json:"errors,omitempty"`
}

// appleMusicMeta maps each ID of a filter[equivalents] lookup to its matches.
type appleMusicMeta struct {
	Filters struct {
		Equivalents map[string][]appleMusicResource `json:"equivalents"`
	} `json:"filters"`
}

type appleMusicSearchResults struct {
	Songs   *appleMusicResourceList `json:"songs,omitempty"`
	Albums  *appleMusicResourceList `json:"albums,omitempty"`
	Artists *appleMusicResourceList `json:"artists,omitempty"`
}

type appleMusicResourceList struct {
	Data []appleMusicResource `json:"data"`
	Next string               `json:"next,omitempty"`
}

type appleMusicResource struct {
	ID            string                   `json:"id"`
	Type          string                   `json:"type"`
	Attributes    appleMusicAttributes     `json:"attributes"`
	Relationships *appleMusicRelationships `json:"relationships,omitempty"`
}

type appleMusicAttributes struct {
	Name              string                    `json:"name"`
	ArtistName        string                    `json:"artistName"`
	AlbumName         string                    `json:"albumName"`
	DurationInMillis  int                       `json:"durationInMillis"`
	TrackNumber       int                       `json:"trackNumber"`
	DiscNumber        int                       `json:"discNumber"`
	ISRC              string                    `json:"isrc"`
	ReleaseDate       string                    `json:"releaseDate"`
	GenreNames        []string                  `json:"genreNames"`
	Artwork           *appleMusicArtwork        `json:"artwork,omitempty"`
	Previews          []appleMusicPreview       `json:"previews,omitempty"`
	PlayParams        *appleMusicPlayParams     `json:"playParams,omitempty"`
	TrackCount        int                       `json:"trackCount"`
	Description       *appleMusicDescription    `json:"description,omitempty"`
	URL               string                    `json:"url"`
	CuratorName       string                    `json:"curatorName"`
	ExtendedAssetUrls *appleMusicExtendedAssets `json:"extendedAssetUrls,omitempty"`
	AudioTraits       []string                  `json:"audioTraits,omitempty"`
	AudioVariants     []string                  `json:"audioVariants,omitempty"`
	TTML              string                    `json:"ttml"`
}

type appleMusicArtwork struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type appleMusicPreview struct {
	URL string `json:"url"`
}

type appleMusicPlayParams struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

type appleMusicDescription struct {
	Standard string `json:"standard"`
	Short    string `json:"short"`
}

type appleMusicExtendedAssets struct {
	EnhancedHls string `json:"enhancedHls,omitempty"`
}

type appleMusicRelationships struct {
	Albums  *appleMusicResourceList `json:"albums,omitempty"`
	Artists *appleMusicResourceList `json:"artists,omitempty"`
	Tracks  *appleMusicResourceList `json:"tracks,omitempty"`
}

type appleMusicError struct {
	Status string `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

// --- Conversion ---

func convertSong(res appleMusicResource) platform.Track {
	attrs := res.Attributes
	atmosAvailable := appleMusicAtmosAvailability(attrs.AudioTraits, attrs.AudioVariants)

	var artists []platform.Artist
	if rel := res.Relationships; rel != nil && rel.Artists != nil {
		for _, a := range rel.Artists.Data {
			artists = append(artists, convertArtist(a))
		}
	}
	if len(artists) == 0 && attrs.ArtistName != "" {
		artists = []platform.Artist{{Name: attrs.ArtistName, Platform: "applemusic"}}
	}

	var album *platform.Album
	if rel := res.Relationships; rel != nil && rel.Albums != nil && len(rel.Albums.Data) > 0 {
		a := convertAlbum(rel.Albums.Data[0])
		album = &a
	} else if attrs.AlbumName != "" {
		album = &platform.Album{Title: attrs.AlbumName, Platform: "applemusic"}
	}

	year := 0
	if attrs.ReleaseDate != "" {
		if t, err := time.Parse("2006-01-02", attrs.ReleaseDate); err == nil {
			year = t.Year()
		} else if t, err := time.Parse("2006", attrs.ReleaseDate); err == nil {
			year = t.Year()
		}
	}

	return platform.Track{
		ID:             res.ID,
		Platform:       "applemusic",
		Title:          attrs.Name,
		Artists:        artists,
		Album:          album,
		Duration:       time.Duration(attrs.DurationInMillis) * time.Millisecond,
		CoverURL:       formatArtworkURL(attrs.Artwork, defaultArtworkSize),
		URL:            attrs.URL,
		ISRC:           attrs.ISRC,
		Year:           year,
		TrackNumber:    attrs.TrackNumber,
		DiscNumber:     attrs.DiscNumber,
		AtmosAvailable: atmosAvailable,
	}
}

func appleMusicAtmosAvailability(audioTraits, audioVariants []string) *bool {
	// audioVariants is the current, more precise catalog signal. Its presence
	// is authoritative even when the list is empty; audioTraits is retained as
	// a compatibility fallback only for responses that omit audioVariants.
	values, atmosValue := audioVariants, "dolby-atmos"
	if audioVariants == nil {
		values = audioTraits
		atmosValue = "atmos"
		if values == nil {
			return nil
		}
	}
	available := false
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		normalized = strings.NewReplacer("_", "-", " ", "-").Replace(normalized)
		if normalized == atmosValue {
			available = true
		}
	}
	return &available
}

func convertAlbum(res appleMusicResource) platform.Album {
	attrs := res.Attributes

	var artists []platform.Artist
	if rel := res.Relationships; rel != nil && rel.Artists != nil {
		for _, a := range rel.Artists.Data {
			artists = append(artists, convertArtist(a))
		}
	}
	if len(artists) == 0 && attrs.ArtistName != "" {
		artists = []platform.Artist{{Name: attrs.ArtistName, Platform: "applemusic"}}
	}

	var releaseDate *time.Time
	year := 0
	if attrs.ReleaseDate != "" {
		if t, err := time.Parse("2006-01-02", attrs.ReleaseDate); err == nil {
			releaseDate = &t
			year = t.Year()
		}
	}

	return platform.Album{
		ID:          res.ID,
		Platform:    "applemusic",
		Title:       attrs.Name,
		Artists:     artists,
		CoverURL:    formatArtworkURL(attrs.Artwork, defaultArtworkSize),
		Description: descriptionText(attrs.Description),
		ReleaseDate: releaseDate,
		TrackCount:  attrs.TrackCount,
		URL:         attrs.URL,
		Year:        year,
	}
}

func convertArtist(res appleMusicResource) platform.Artist {
	attrs := res.Attributes
	return platform.Artist{
		ID:        res.ID,
		Platform:  "applemusic",
		Name:      attrs.Name,
		AvatarURL: formatArtworkURL(attrs.Artwork, 300),
		URL:       attrs.URL,
	}
}

// --- Helpers ---

func formatArtworkURL(artwork *appleMusicArtwork, size int) string {
	if artwork == nil || artwork.URL == "" {
		return ""
	}
	u := artwork.URL
	u = strings.Replace(u, "{w}", strconv.Itoa(size), 1)
	u = strings.Replace(u, "{h}", strconv.Itoa(size), 1)
	return u
}

func descriptionText(desc *appleMusicDescription) string {
	if desc == nil {
		return ""
	}
	if desc.Standard != "" {
		return desc.Standard
	}
	return desc.Short
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
