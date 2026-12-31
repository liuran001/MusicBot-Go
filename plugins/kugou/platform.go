package kugou

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/util"
)

type KugouPlatform struct {
	client *Client
}

const kugouCookieCheckTrackID = "f73f22fb046ca1a135c70417163af82e"

func NewPlatform(client *Client) *KugouPlatform {
	return &KugouPlatform{client: client}
}

func (k *KugouPlatform) Name() string {
	return "kugou"
}

func (k *KugouPlatform) SupportsDownload() bool {
	return true
}

func (k *KugouPlatform) SupportsSearch() bool {
	return true
}

func (k *KugouPlatform) SupportsLyrics() bool {
	return true
}

func (k *KugouPlatform) SupportsRecognition() bool {
	return false
}

func (k *KugouPlatform) Capabilities() platform.Capabilities {
	return platform.Capabilities{
		Download: true,
		Search:   true,
		Lyrics:   true,
		HiRes:    true,
	}
}

func (k *KugouPlatform) Metadata() platform.Meta {
	return platform.Meta{
		Name:          "kugou",
		DisplayName:   "酷狗音乐",
		Emoji:         "🐶",
		Aliases:       []string{"kugou", "kg", "酷狗", "酷狗音乐"},
		AllowGroupURL: true,
	}
}

func (k *KugouPlatform) CheckCookie(ctx context.Context) (platform.CookieCheckResult, error) {
	if k == nil || k.client == nil {
		return platform.CookieCheckResult{OK: false, Message: "kugou client unavailable"}, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ok, err := k.client.CheckCookie(checkCtx)
	if err != nil {
		return platform.CookieCheckResult{OK: false, Message: fmt.Sprintf("Cookie 校验失败: %v", err)}, nil
	}
	if !ok {
		return platform.CookieCheckResult{OK: false, Message: "Cookie 未检测到 VIP 能力或未配置"}, nil
	}
	info, err := k.GetDownloadInfo(checkCtx, kugouCookieCheckTrackID, platform.QualityHiRes)
	if err != nil {
		return platform.CookieCheckResult{OK: false, Message: fmt.Sprintf("VIP 已识别，但测试曲目下载链路校验失败: %v", err)}, nil
	}
	if info == nil || strings.TrimSpace(info.URL) == "" {
		return platform.CookieCheckResult{OK: false, Message: "VIP 已识别，但测试曲目下载链接为空"}, nil
	}
	if size, probeErr := probeKugouContentLength(checkCtx, info.URL); probeErr == nil && size > 0 {
		info.Size = size
	}
	message := fmt.Sprintf("%s 可用", formatCookieCheckQuality(info.Quality))
	if info.Size > 0 {
		message = fmt.Sprintf("%s 可用: %.2fMB", formatCookieCheckQuality(info.Quality), float64(info.Size)/1024/1024)
	}
	return platform.CookieCheckResult{OK: true, Message: message}, nil
}

func formatCookieCheckQuality(q platform.Quality) string {
	switch q {
	case platform.QualityHiRes:
		return "Hi-Res"
	case platform.QualityLossless:
		return "Lossless"
	case platform.QualityHigh:
		return "High"
	case platform.QualityStandard:
		return "Standard"
	default:
		return q.String()
	}
}

func (k *KugouPlatform) ManualRenew(ctx context.Context) (string, error) {
	if k == nil || k.client == nil {
		return "", fmt.Errorf("kugou client unavailable")
	}
	return k.client.ManualRenew(ctx)
}

func (k *KugouPlatform) GetAutoRenewStatus(ctx context.Context) (platform.AutoRenewStatus, error) {
	_ = ctx
	if k == nil || k.client == nil || k.client.Concept() == nil {
		return platform.AutoRenewStatus{}, fmt.Errorf("kugou concept session unavailable")
	}
	state := k.client.Concept().Snapshot()
	interval := state.AutoRefreshPeriod
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	return platform.AutoRenewStatus{Enabled: state.AutoRefresh, Interval: interval}, nil
}

func (k *KugouPlatform) SetAutoRenew(ctx context.Context, enabled bool, interval time.Duration) (platform.AutoRenewStatus, error) {
	_ = ctx
	if k == nil || k.client == nil || k.client.Concept() == nil {
		return platform.AutoRenewStatus{}, fmt.Errorf("kugou concept session unavailable")
	}
	return k.client.Concept().SetAutoRefresh(enabled, interval)
}

// Close 实现 io.Closer，停止概念版会话的后台自动续期守护协程。
// 在应用关闭或 /reload 丢弃旧平台实例时被调用，防止守护协程泄漏。
func (k *KugouPlatform) Close() error {
	if k == nil || k.client == nil {
		return nil
	}
	if concept := k.client.Concept(); concept != nil {
		return concept.Close()
	}
	return nil
}

func (k *KugouPlatform) GetDownloadInfo(ctx context.Context, trackID string, quality platform.Quality) (*platform.DownloadInfo, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "track", trackID)
	}
	song, err := k.client.GetTrack(ctx, trackID)
	if err != nil {
		return nil, err
	}
	resolvedSong, err := k.client.ResolveDownloadByQuality(ctx, song, normalizeRequestedQuality(quality))
	if err != nil {
		return nil, err
	}
	song = resolvedSong
	if song == nil || strings.TrimSpace(song.URL) == "" {
		return nil, platform.NewUnavailableError("kugou", "track", trackID)
	}
	resolvedQuality := qualityFromSong(song.Bitrate, util.FirstNonEmpty(song.Ext, detectExtFromURL(song.URL)))
	if q := strings.TrimSpace(song.Extra["resolved_quality"]); q != "" {
		if parsed, err := platform.ParseQuality(q); err == nil {
			resolvedQuality = parsed
		}
	}
	urls := collectCandidateURLs(song.URL, song.Extra)
	return &platform.DownloadInfo{
		URL:           strings.TrimSpace(song.URL),
		CandidateURLs: urls,
		Size:          song.Size,
		Format:        util.FirstNonEmpty(song.Ext, detectExtFromURL(song.URL), "mp3"),
		Bitrate:       song.Bitrate,
		Quality:       resolvedQuality,
	}, nil
}

func probeKugouContentLength(ctx context.Context, rawURL string) (int64, error) {
	if strings.TrimSpace(rawURL) == "" {
		return 0, nil
	}
	headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	headReq.Header.Set("User-Agent", kugouPlaylistWebUA)
	headResp, headErr := http.DefaultClient.Do(headReq)
	if headErr == nil {
		defer headResp.Body.Close()
		if headResp.ContentLength > 0 {
			return headResp.ContentLength, nil
		}
	}
	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		if headErr != nil {
			return 0, headErr
		}
		return 0, err
	}
	rangeReq.Header.Set("User-Agent", kugouPlaylistWebUA)
	rangeReq.Header.Set("Range", "bytes=0-0")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		if headErr != nil {
			return 0, headErr
		}
		return 0, err
	}
	defer rangeResp.Body.Close()
	if contentRange := strings.TrimSpace(rangeResp.Header.Get("Content-Range")); contentRange != "" {
		parts := strings.Split(contentRange, "/")
		if len(parts) == 2 {
			totalStr := strings.TrimSpace(parts[1])
			if totalStr != "" && totalStr != "*" {
				total, parseErr := strconv.ParseInt(totalStr, 10, 64)
				if parseErr == nil && total > 0 {
					return total, nil
				}
			}
		}
	}
	if rangeResp.ContentLength > 0 {
		return rangeResp.ContentLength, nil
	}
	if headErr != nil {
		return 0, headErr
	}
	return 0, nil
}

func (k *KugouPlatform) Search(ctx context.Context, query string, limit int) ([]platform.Track, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "search", "")
	}
	songs, err := k.client.Search(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	tracks := make([]platform.Track, 0, len(songs))
	for _, song := range songs {
		track := convertSong(song)
		if strings.TrimSpace(track.ID) == "" {
			continue
		}
		tracks = append(tracks, track)
	}
	return tracks, nil
}

func (k *KugouPlatform) GetLyrics(ctx context.Context, trackID string) (*platform.Lyrics, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "lyrics", trackID)
	}

	// Prefer the word-by-word ("逐词") KRC lyric; fall back to plain LRC.
	if krc, err := k.client.GetLyricsKRC(ctx, trackID); err == nil && krc != nil && strings.TrimSpace(krc.RawQRC) != "" {
		result := &platform.Lyrics{
			Plain:       krc.Lyric,
			Translation: strings.TrimSpace(krc.Translation),
			Roma:        strings.TrimSpace(krc.Roma),
			RawQRC:      strings.TrimSpace(krc.RawQRC),
		}
		if parsed := platform.ParseLRCTimestampedLines(krc.Lyric); len(parsed) > 0 {
			result.Timestamped = parsed
		}
		return result, nil
	}

	lyric, err := k.client.GetLyrics(ctx, trackID)
	if err != nil {
		return nil, err
	}
	result := &platform.Lyrics{Plain: lyric}
	if parsed := platform.ParseLRCTimestampedLines(lyric); len(parsed) > 0 {
		result.Timestamped = parsed
	}
	return result, nil
}

func (k *KugouPlatform) RecognizeAudio(ctx context.Context, audioData io.Reader) (*platform.Track, error) {
	return nil, platform.NewUnsupportedError("kugou", "audio recognition")
}

func (k *KugouPlatform) GetTrack(ctx context.Context, trackID string) (*platform.Track, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "track", trackID)
	}
	song, err := k.client.GetTrack(ctx, trackID)
	if err != nil {
		return nil, err
	}
	track := convertSong(*song)
	if strings.TrimSpace(track.ID) == "" {
		return nil, platform.NewNotFoundError("kugou", "track", trackID)
	}
	return &track, nil
}

func (k *KugouPlatform) GetArtist(ctx context.Context, artistID string) (*platform.Artist, error) {
	artist, _, err := k.GetArtistDetails(ctx, artistID)
	return artist, err
}

// GetArtistDetails implements the handler's artistDetailProvider so the artist
// card can report Kugou's song count.
func (k *KugouPlatform) GetArtistDetails(ctx context.Context, artistID string) (*platform.Artist, int, error) {
	if k == nil || k.client == nil {
		return nil, 0, platform.NewUnavailableError("kugou", "artist", artistID)
	}
	return k.client.GetSingerInfo(ctx, artistID)
}

// MatchArtistURL implements platform.ArtistURLMatcher so a Kugou singer link
// pasted into chat resolves to the artist card.
func (k *KugouPlatform) MatchArtistURL(rawURL string) (string, bool) {
	return NewURLMatcher().MatchArtistURL(rawURL)
}

func (k *KugouPlatform) GetAlbum(ctx context.Context, albumID string) (*platform.Album, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "album", albumID)
	}
	playlist, _, err := k.client.GetAlbumPlaylist(ctx, albumID)
	if err != nil {
		return nil, err
	}
	if playlist == nil {
		return nil, platform.NewNotFoundError("kugou", "album", albumID)
	}
	album := &platform.Album{
		ID:         strings.TrimSpace(albumID),
		Platform:   "kugou",
		Title:      strings.TrimSpace(playlist.Name),
		CoverURL:   strings.TrimSpace(playlist.Cover),
		URL:        buildAlbumURL(albumID),
		TrackCount: playlist.TrackCount,
	}
	if creator := strings.TrimSpace(playlist.Creator); creator != "" {
		album.Artists = splitArtists(creator, nil)
	}
	return album, nil
}

func (k *KugouPlatform) GetPlaylist(ctx context.Context, playlistID string) (*platform.Playlist, error) {
	if k == nil || k.client == nil {
		return nil, platform.NewUnavailableError("kugou", "playlist", playlistID)
	}
	kind, rawID := parseCollectionID(playlistID)
	playlistData, songs, err := k.client.GetPlaylist(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	tracks := make([]platform.Track, 0, len(songs))
	for _, song := range songs {
		tracks = append(tracks, convertSong(song))
	}
	offset := platform.PlaylistOffsetFromContext(ctx)
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if offset >= len(tracks) {
			tracks = nil
		} else {
			tracks = tracks[offset:]
		}
	}
	limit := platform.PlaylistLimitFromContext(ctx)
	if limit > 0 && len(tracks) > limit {
		tracks = tracks[:limit]
	}
	trackCount := playlistData.TrackCount
	if trackCount <= 0 {
		trackCount = len(songs)
	}
	playlistURL := strings.TrimSpace(playlistData.Link)
	if kind == "album" {
		playlistURL = buildAlbumURL(rawID)
	}
	playlistIDValue := strings.TrimSpace(playlistData.ID)
	if playlistIDValue == "" {
		playlistIDValue = strings.TrimSpace(rawID)
	}
	return &platform.Playlist{
		ID:          playlistIDValue,
		Platform:    "kugou",
		Title:       strings.TrimSpace(playlistData.Name),
		Description: strings.TrimSpace(playlistData.Description),
		CoverURL:    strings.TrimSpace(playlistData.Cover),
		Creator:     strings.TrimSpace(playlistData.Creator),
		TrackCount:  trackCount,
		Tracks:      tracks,
		URL:         playlistURL,
	}, nil
}

func (k *KugouPlatform) MatchURL(rawURL string) (string, bool) {
	return NewURLMatcher().MatchURL(rawURL)
}

func (k *KugouPlatform) MatchPlaylistURL(rawURL string) (string, bool) {
	return NewURLMatcher().MatchPlaylistURL(rawURL)
}

func (k *KugouPlatform) MatchText(text string) (string, bool) {
	return NewTextMatcher().MatchText(text)
}

func (k *KugouPlatform) ShortLinkHosts() []string {
	return []string{"t1.kugou.com", "m.kugou.com"}
}

func convertSongModel(song songModelLike) platform.Track {
	artists := splitArtists(song.Artist, song.Extra)
	var album *platform.Album
	if strings.TrimSpace(song.Album) != "" || strings.TrimSpace(song.AlbumID) != "" {
		album = &platform.Album{
			ID:       strings.TrimSpace(song.AlbumID),
			Platform: "kugou",
			Title:    strings.TrimSpace(song.Album),
			Artists:  artists,
			CoverURL: strings.TrimSpace(song.Cover),
			URL:      buildAlbumURL(song.AlbumID),
		}
	}
	trackURL := buildTrackURL(song.ID, song.AlbumID, song.Link, song.Extra)
	return platform.Track{
		ID:       inferTrackID(song.ID, song.Link, song.Extra),
		Platform: "kugou",
		Title:    strings.TrimSpace(song.Name),
		Artists:  artists,
		Album:    album,
		Duration: time.Duration(song.Duration) * time.Second,
		CoverURL: strings.TrimSpace(song.Cover),
		URL:      trackURL,
	}
}

type songModelLike struct {
	ID       string
	Name     string
	Artist   string
	Album    string
	AlbumID  string
	Duration int
	Cover    string
	Link     string
	Extra    map[string]string
	Bitrate  int
	Ext      string
	Size     int64
}

func convertSong(song model.Song) platform.Track {
	return convertSongModel(songModelLike{
		ID:       song.ID,
		Name:     song.Name,
		Artist:   song.Artist,
		Album:    song.Album,
		AlbumID:  song.AlbumID,
		Duration: song.Duration,
		Cover:    song.Cover,
		Link:     song.Link,
		Extra:    song.Extra,
		Bitrate:  song.Bitrate,
		Ext:      song.Ext,
		Size:     song.Size,
	})
}

func inferTrackID(id, link string, extra map[string]string) string {
	if extra != nil {
		for _, candidate := range []string{
			extra["hash"],
			extra["sq_hash"],
			extra["hq_hash"],
			extra["res_hash"],
			extra["ogg_320_hash"],
			extra["file_hash"],
			extra["ogg_128_hash"],
		} {
			if normalized := normalizeHash(candidate); normalized != "" {
				return normalized
			}
		}
	}
	if normalized := normalizeHash(link); normalized != "" {
		return normalized
	}
	if normalized := normalizeHash(id); normalized != "" {
		return normalized
	}
	return strings.TrimSpace(id)
}

func collectCandidateURLs(primary string, extra map[string]string) []string {
	urls := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	appendURL := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		urls = append(urls, value)
	}
	appendURL(primary)
	if extra != nil {
		appendURL(extra["play_backup_url"])
		appendURL(extra["play_url"])
	}
	return urls
}

func normalizeRequestedQuality(requested platform.Quality) platform.Quality {
	switch requested {
	case platform.QualityStandard, platform.QualityHigh, platform.QualityLossless, platform.QualityHiRes:
		return requested
	default:
		return platform.QualityHigh
	}
}

func splitArtists(value string, extra map[string]string) []platform.Artist {
	fields := strings.FieldsFunc(strings.TrimSpace(value), func(r rune) bool {
		switch r {
		case '/', '&', '、', ',', '，':
			return true
		default:
			return false
		}
	})
	artistIDs := splitArtistIDs(extra)
	artists := make([]platform.Artist, 0, len(fields))
	for idx, field := range fields {
		name := strings.TrimSpace(field)
		if name == "" {
			continue
		}
		artist := platform.Artist{Platform: "kugou", Name: name}
		if idx < len(artistIDs) {
			artist.ID = artistIDs[idx]
			artist.URL = buildArtistURL(artist.ID)
		}
		artists = append(artists, artist)
	}
	if len(artists) == 0 && strings.TrimSpace(value) != "" {
		artist := platform.Artist{Platform: "kugou", Name: strings.TrimSpace(value)}
		if len(artistIDs) > 0 {
			artist.ID = artistIDs[0]
			artist.URL = buildArtistURL(artist.ID)
		}
		artists = append(artists, artist)
	}
	return artists
}

func buildTrackLink(hash string) string {
	return buildTrackLinkWithAlbum(hash, "")
}

func buildTrackLinkWithAlbum(hash, albumID string) string {
	hash = normalizeHash(hash)
	if hash == "" {
		return ""
	}
	albumID = strings.TrimSpace(albumID)
	if albumID != "" {
		return "https://www.kugou.com/song/#hash=" + hash + "&album_id=" + albumID
	}
	return "https://www.kugou.com/song/#hash=" + hash
}

func buildTrackURL(id, albumID, link string, extra map[string]string) string {
	if chain := mapValue(extra, "share_chain"); chain != "" {
		return buildShareTrackLink(chain, id, util.FirstNonEmpty(albumID, mapValue(extra, "album_id")), mapValue(extra, "album_audio_id"))
	}
	if strings.TrimSpace(link) != "" {
		return strings.TrimSpace(link)
	}
	return buildShareTrackLink("", id, util.FirstNonEmpty(albumID, mapValue(extra, "album_id")), mapValue(extra, "album_audio_id"))
}

func buildArtistURL(artistID string) string {
	artistID = strings.TrimSpace(artistID)
	if artistID == "" {
		return ""
	}
	if _, err := strconv.ParseInt(artistID, 10, 64); err != nil {
		return ""
	}
	return "https://www.kugou.com/singer/" + artistID + ".html"
}

func normalizeHash(value string) string {
	value = strings.TrimSpace(value)
	if matches := kugouHashPattern.FindStringSubmatch(value); len(matches) == 2 {
		return strings.ToLower(matches[1])
	}
	if kugouHashOnlyPattern.MatchString(value) {
		return strings.ToLower(value)
	}
	return ""
}

func qualityFromSong(bitrate int, ext string) platform.Quality {
	ext = strings.ToLower(strings.TrimSpace(ext))
	switch {
	case ext == "flac" || ext == "ape" || ext == "wav":
		if bitrate >= 2000 {
			return platform.QualityHiRes
		}
		return platform.QualityLossless
	case bitrate >= 1000:
		return platform.QualityHiRes
	case bitrate >= 700:
		return platform.QualityLossless
	case bitrate >= 320:
		return platform.QualityHigh
	default:
		return platform.QualityStandard
	}
}

func detectExtFromURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	pathValue := strings.ToLower(parsed.Path)
	switch {
	case strings.HasSuffix(pathValue, ".flac"):
		return "flac"
	case strings.HasSuffix(pathValue, ".ape"):
		return "ape"
	case strings.HasSuffix(pathValue, ".wav"):
		return "wav"
	case strings.HasSuffix(pathValue, ".m4a"):
		return "m4a"
	case strings.HasSuffix(pathValue, ".aac"):
		return "aac"
	case strings.HasSuffix(pathValue, ".mp3"):
		return "mp3"
	default:
		return ""
	}
}

func buildAlbumURL(albumID string) string {
	albumID = strings.TrimSpace(albumID)
	if albumID == "" {
		return ""
	}
	if _, err := strconv.Atoi(albumID); err != nil {
		return ""
	}
	return "https://www.kugou.com/album/" + albumID + ".html"
}

func splitArtistIDs(extra map[string]string) []string {
	value := mapValue(extra, "singer_ids")
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	ids := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ids = append(ids, part)
	}
	return ids
}

func mapValue(values map[string]string, key string) string {
	if values == nil {
		return ""
	}
	return strings.TrimSpace(values[key])
}
