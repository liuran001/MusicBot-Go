package soda

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// Public search of the in-car client and the web media-player endpoint. Neither
// needs request signatures. The search never carries the account cookie.
const (
	sodaCarSearchURL   = "https://open.douyin.com/api/luna/v1/platform/search/"
	sodaCarUserAgent   = "com.luna.music.car/1.1.33"
	sodaMediaPlayerURL = "https://api.qishui.com/luna/media-player"

	sodaPCVersionName = "3.7.0"
	sodaPCVersionCode = "30070000"
	sodaPCUserAgent   = "LunaPC/3.7.0(452316191)"

	// sodaCarSearchMaxPages bounds paging (20 rows a page) if the server keeps
	// answering has_more.
	sodaCarSearchMaxPages = 10

	// video_model_type values of /luna/media-player.
	sodaModelFull    = 1
	sodaModelPreview = 2
)

type sodaCarImage struct {
	URLs           []string `json:"urls"`
	URI            string   `json:"uri"`
	TemplatePrefix string   `json:"template_prefix"`
}

type sodaCarEntity struct {
	Track struct {
		BaseInfo struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			DurationMS int    `json:"duration_ms"`
		} `json:"base_info"`
		RelatedInfo struct {
			ArtistLinks []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"artist_links"`
			AlbumLink struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"album_link"`
		} `json:"related_info"`
		DisplayInfo struct {
			CoverURL sodaCarImage `json:"cover_url"`
			URLCover sodaCarImage `json:"url_cover"`
		} `json:"display_info"`
	} `json:"track"`
	Playlist struct {
		BaseInfo struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Desc  string `json:"desc"`
		} `json:"base_info"`
		DisplayInfo struct {
			URLCover sodaCarImage `json:"url_cover"`
		} `json:"display_info"`
		RelationInfo struct {
			Owner struct {
				Nickname   string `json:"nickname"`
				PublicName string `json:"public_name"`
			} `json:"owner"`
		} `json:"relation_info"`
		ResourceCount struct {
			Tracks int `json:"track_cnt"`
			Media  int `json:"media_count"`
		} `json:"resource_cnt"`
	} `json:"playlist"`
}

func (e *sodaCarEntity) track() platform.Track {
	var out sodaTrack
	out.ID = e.Track.BaseInfo.ID
	out.Name = e.Track.BaseInfo.Name
	out.Duration = e.Track.BaseInfo.DurationMS
	for _, artist := range e.Track.RelatedInfo.ArtistLinks {
		out.Artists = append(out.Artists, struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		}{Name: artist.Name, ID: artist.ID})
	}
	out.Album.ID = e.Track.RelatedInfo.AlbumLink.ID
	out.Album.Name = e.Track.RelatedInfo.AlbumLink.Name
	cover := e.Track.DisplayInfo.CoverURL
	if cover.URI == "" && len(cover.URLs) == 0 {
		cover = e.Track.DisplayInfo.URLCover
	}
	out.Album.URLCover.URLs = cover.URLs
	out.Album.URLCover.URI = cover.URI
	out.Album.URLCover.TemplatePrefix = cover.TemplatePrefix
	return convertSodaTrack(out)
}

func (e *sodaCarEntity) playlist() platform.Playlist {
	var out sodaPlaylistMeta
	out.ID = e.Playlist.BaseInfo.ID
	out.Title = e.Playlist.BaseInfo.Title
	out.Desc = e.Playlist.BaseInfo.Desc
	out.TrackCount = maxInt(e.Playlist.ResourceCount.Tracks, e.Playlist.ResourceCount.Media)
	out.Owner.Nickname = e.Playlist.RelationInfo.Owner.Nickname
	out.Owner.PublicName = e.Playlist.RelationInfo.Owner.PublicName
	out.URLCover.URLs = e.Playlist.DisplayInfo.URLCover.URLs
	out.URLCover.URI = e.Playlist.DisplayInfo.URLCover.URI
	out.URLCover.TemplatePrefix = e.Playlist.DisplayInfo.URLCover.TemplatePrefix
	return *convertSodaPlaylist(out)
}

func (c *Client) searchCarTracks(ctx context.Context, keyword string, limit int) ([]platform.Track, error) {
	return sodaCarSearch(ctx, c, "track", keyword, limit, func(entity *sodaCarEntity) (string, platform.Track) {
		track := entity.track()
		return track.ID, track
	})
}

func (c *Client) searchCarPlaylists(ctx context.Context, keyword string, limit int) ([]platform.Playlist, error) {
	return sodaCarSearch(ctx, c, "playlist", keyword, limit, func(entity *sodaCarEntity) (string, platform.Playlist) {
		playlist := entity.playlist()
		return playlist.ID, playlist
	})
}

func sodaCarSearch[T any](ctx context.Context, c *Client, kind, keyword string, limit int, convert func(*sodaCarEntity) (string, T)) ([]T, error) {
	items := make([]T, 0, limit)
	seen := make(map[string]struct{}, limit)
	searchID := newSodaUUID()
	cursor := "0"
	for page := 0; page < sodaCarSearchMaxPages && len(items) < limit; page++ {
		entities, next, err := c.carSearchPage(ctx, kind, keyword, cursor, searchID)
		if err != nil {
			// Later pages are a bonus: keep what the earlier ones returned.
			if len(items) > 0 {
				return items, nil
			}
			return nil, err
		}
		added := 0
		for i := range entities {
			id, item := convert(&entities[i])
			if id == "" {
				continue
			}
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			items = append(items, item)
			added++
			if len(items) >= limit {
				break
			}
		}
		if added == 0 || next == "" || next == cursor {
			break
		}
		cursor = next
	}
	return items, nil
}

// carSearchPage returns one page and the cursor of the next one, empty at the end.
func (c *Client) carSearchPage(ctx context.Context, kind, keyword, cursor, searchID string) ([]sodaCarEntity, string, error) {
	now := time.Now()
	query := url.Values{
		"aid":                   {"765213"},
		"app_id":                {"765213"},
		"app_name":              {"luna_music_car"},
		"version_code":          {"101035"},
		"version_name":          {"1.1.35"},
		"channel":               {"byd"},
		"sdk_aid":               {"753999"},
		"caller_name":           {"luna_open_sdk"},
		"luna_sdk_version_code": {"101033"},
		"sdk_version_name":      {"1.1.33"},
		"sdk_channel":           {"byd"},
		"device_platform":       {"android"},
		"_timestamp":            {strconv.FormatInt(now.Unix(), 10)},
		"_nonce":                {strconv.FormatInt(now.UnixNano()%65535, 10)},
	}
	payload, err := json.Marshal(map[string]any{
		"common_params":  map[string]string{"user_id": ""},
		"q":              keyword,
		"search_type":    kind,
		"cursor":         cursor,
		"search_method":  "input",
		"search_id":      searchID,
		"from_search_id": "",
		"search_scene":   "main",
		"scene_name":     "search",
	})
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sodaCarSearchURL+"?"+query.Encode(), bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", sodaCarUserAgent)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("x-luna-teen-mode", "0")
	req.Header.Set("x-luna-is-background-req", "0")
	req.Header.Set("x-luna-background-type", "0")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", redactSodaRequestError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("soda: car search failed status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	var result struct {
		ErrNo int `json:"err_no"`
		Data  struct {
			ResultGroups []struct {
				HasMore    bool   `json:"has_more"`
				NextCursor string `json:"next_cursor"`
				Data       []struct {
					Entity sodaCarEntity `json:"entity"`
				} `json:"data"`
			} `json:"result_groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, "", fmt.Errorf("soda: parse car search response: %w", err)
	}
	if result.ErrNo != 0 {
		return nil, "", fmt.Errorf("soda: car search err_no=%d", result.ErrNo)
	}
	var entities []sodaCarEntity
	next := ""
	for _, group := range result.Data.ResultGroups {
		for _, item := range group.Data {
			entities = append(entities, item.Entity)
		}
		if group.HasMore && strings.TrimSpace(group.NextCursor) != "" {
			next = strings.TrimSpace(group.NextCursor)
		}
	}
	return entities, next, nil
}

func newSodaUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type sodaMediaPlayerInfo struct {
	VideoModel     string `json:"video_model"`
	VideoModelType int    `json:"video_model_type"`
	IsPreview      bool   `json:"is_preview"`
}

type sodaVideoModel struct {
	Duration  float64 `json:"video_duration"`
	VideoList []struct {
		MainURL   string `json:"main_url"`
		BackupURL string `json:"backup_url"`
		VideoMeta struct {
			Quality   string `json:"quality"`
			CodecType string `json:"codec_type"`
			Bitrate   int    `json:"bitrate"`
			Size      int64  `json:"size"`
		} `json:"video_meta"`
		EncryptInfo struct {
			SpadeA string `json:"spade_a"`
		} `json:"encrypt_info"`
	} `json:"video_list"`
}

// resolveMediaPlayer asks media-player with the login. A session the server no
// longer accepts must not cost free songs their lossless tiers.
func (c *Client) resolveMediaPlayer(ctx context.Context, trackID string, quality platform.Quality) (*platform.DownloadInfo, error) {
	cookie := c.desktopCookie()
	info, err := c.fetchMediaPlayer(ctx, trackID, quality, cookie)
	if cookie != "" && sodaLoginRejected(err) {
		if c.logger != nil {
			c.logger.Warn("soda: login rejected by media-player, continue without it", "error", err)
		}
		return c.fetchMediaPlayer(ctx, trackID, quality, "")
	}
	return info, err
}

// fetchMediaPlayer resolves a track through /luna/media-player. Without a cookie
// free songs come back whole in every tier up to lossless FLAC, while member
// songs are cut to a 30-60 s clip; H5 never lists more than 256k AAC.
func (c *Client) fetchMediaPlayer(ctx context.Context, trackID string, quality platform.Quality, cookie string) (*platform.DownloadInfo, error) {
	params := sodaPCParams(c.pcDevice())
	params.Set("device_platform", "web")
	params.Set("media_type", "track")
	params.Set("media_id", trackID)
	params.Set("queue_type", "search_one_track")
	// This one endpoint is called by the web player inside the desktop client.
	body, err := c.accountRequest(ctx, http.MethodGet, sodaMediaPlayerURL+"?"+params.Encode(), map[string]string{
		"User-Agent": sodaUserAgent,
		"Accept":     "application/json, text/plain, */*",
	}, cookie, nil)
	if err != nil {
		return nil, err
	}
	if err := checkSodaAPIResponse(body); err != nil {
		return nil, err
	}
	var payload struct {
		PlayerInfos []sodaMediaPlayerInfo `json:"player_infos"`
		PlayerInfo  *sodaMediaPlayerInfo  `json:"player_info"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("soda: parse media-player response: %w", err)
	}
	if len(payload.PlayerInfos) == 0 && payload.PlayerInfo != nil {
		payload.PlayerInfos = append(payload.PlayerInfos, *payload.PlayerInfo)
	}
	var (
		player sodaMediaPlayerInfo
		model  sodaVideoModel
	)
	for _, candidate := range payload.PlayerInfos {
		var parsed sodaVideoModel
		if json.Unmarshal([]byte(candidate.VideoModel), &parsed) != nil || len(parsed.VideoList) == 0 {
			continue
		}
		if len(model.VideoList) == 0 || parsed.Duration > model.Duration {
			player, model = candidate, parsed
		}
	}
	if len(model.VideoList) == 0 {
		return nil, platform.NewUnavailableError("soda", "track", trackID)
	}
	if player.IsPreview || player.VideoModelType == sodaModelPreview {
		return nil, fmt.Errorf("%w: soda media-player returned a preview clip", platform.ErrIncompleteAudio)
	}
	if player.VideoModelType != sodaModelFull {
		// Not marked as whole or preview: compare with the catalog instead.
		detail, err := c.fetchTrackWeb(ctx, trackID)
		if err != nil {
			return nil, err
		}
		if sodaPlayInfoIsShorterThanTrack(detail.Track.Duration, model.Duration) {
			return nil, fmt.Errorf("%w: soda media-player returned a shorter stream", platform.ErrIncompleteAudio)
		}
	}
	playInfos := make([]sodaPlayInfo, 0, len(model.VideoList))
	for _, entry := range model.VideoList {
		mainURL := firstNonEmptyString(entry.MainURL, entry.BackupURL)
		if mainURL == "" {
			continue
		}
		info := sodaPlayInfo{
			MainPlayURL:   mainURL,
			BackupPlayURL: strings.TrimSpace(entry.BackupURL),
			PlayAuth:      strings.TrimSpace(entry.EncryptInfo.SpadeA),
			Size:          entry.VideoMeta.Size,
			Bitrate:       entry.VideoMeta.Bitrate,
			Quality:       strings.ToLower(strings.TrimSpace(entry.VideoMeta.Quality)),
			Codec:         strings.ToLower(strings.TrimSpace(entry.VideoMeta.CodecType)),
			Duration:      model.Duration,
			Format:        "m4a",
		}
		if info.Bitrate > 10000 {
			info.Bitrate /= 1000
		}
		if info.Codec == "flac" {
			// FLAC arrives in an MP4 container; the downloader extracts it.
			info.Format = "mp4"
		}
		playInfos = append(playInfos, info)
	}
	info := c.downloadInfoFrom(playInfos, trackID, quality)
	if info == nil {
		return nil, platform.NewUnavailableError("soda", "track", trackID)
	}
	return info, nil
}

// downloadInfoFrom picks the stream for quality, or nil when none is usable.
func (c *Client) downloadInfoFrom(playInfos []sodaPlayInfo, trackID string, quality platform.Quality) *platform.DownloadInfo {
	playInfo := selectSodaPlayInfo(playInfos, quality)
	if playInfo == nil {
		return nil
	}
	if c.logger != nil {
		c.logger.Debug("soda: selected play info", "track_id", trackID, "quality_label", playInfo.Quality, "format", playInfo.Format, "bitrate", playInfo.Bitrate, "size", playInfo.Size, "requested_quality", quality.String())
	}
	rawURL := firstNonEmptyString(playInfo.MainPlayURL, playInfo.BackupPlayURL)
	if rawURL == "" {
		return nil
	}
	bitrate := playInfo.Bitrate
	if bitrate <= 0 && playInfo.Duration > 0 && playInfo.Size > 0 {
		bitrate = int(float64(playInfo.Size) * 8 / playInfo.Duration / 1000)
	}
	candidates := make([]string, 0, 1)
	if backup := strings.TrimSpace(playInfo.BackupPlayURL); backup != "" && backup != rawURL {
		candidates = append(candidates, backup)
	}
	return &platform.DownloadInfo{
		URL:           rawURL,
		CandidateURLs: candidates,
		Headers:       sodaMediaHeaders(playInfo.PlayAuth),
		Size:          playInfo.Size,
		Format:        firstNonEmptyString(strings.ToLower(playInfo.Format), "m4a"),
		Bitrate:       bitrate,
		Quality:       mapSodaQuality(playInfo, bitrate),
		Downloader:    c.DownloadAndDecrypt,
	}
}

// sodaMediaHeaders are the headers of a CDN download. It never carries a login.
func sodaMediaHeaders(playAuth string) map[string]string {
	return map[string]string{
		"User-Agent":       sodaPCUserAgent,
		"Accept-Encoding":  "identity",
		"X-Soda-Play-Auth": playAuth,
	}
}

var errSodaDownloadStalled = errors.New("soda: media server stopped responding")

// readMedia downloads a whole media file. The client timeout limits how long the
// server may stay silent, not the transfer: a FLAC file does not fit in the 15 s
// that suit an API call, and a dead CDN node must still give way to the backup.
func (c *Client) readMedia(req *http.Request) ([]byte, error) {
	client := *c.httpClient
	idle := client.Timeout
	if idle <= 0 {
		idle = 15 * time.Second
	}
	client.Timeout = 0
	ctx, cancel := context.WithCancelCause(req.Context())
	defer cancel(nil)
	timer := time.AfterFunc(idle, func() { cancel(errSodaDownloadStalled) })
	defer timer.Stop()
	failure := func(err error) error {
		if errors.Is(context.Cause(ctx), errSodaDownloadStalled) {
			return errSodaDownloadStalled
		}
		return redactSodaRequestError(err)
	}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, failure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download failed with status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(&sodaProgressReader{reader: resp.Body, onData: func() { timer.Reset(idle) }})
	if err != nil {
		return nil, failure(err)
	}
	return data, nil
}

type sodaProgressReader struct {
	reader io.Reader
	onData func()
}

func (r *sodaProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.onData()
	}
	return n, err
}
