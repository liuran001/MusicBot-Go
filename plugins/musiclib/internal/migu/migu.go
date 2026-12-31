// Source adapted from github.com/guohuiyuan/music-lib at commit 3b22e851f4fa2f55ceab943fa846a71536fed4f9.
// Format collection and quality ranking adapted from upstream commit 28e1080ba416.
// Licensed under GNU AGPL v3.0; see the bundled upstream license.

package migu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/liuran001/MusicBot-Go/bot/util"
	"github.com/liuran001/MusicBot-Go/plugins/musiclib/internal/model"
	utils "github.com/liuran001/MusicBot-Go/plugins/musiclib/internal/request"
)

const (
	UserAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 9_1 like Mac OS X) AppleWebKit/601.1.46 (KHTML, like Gecko) Version/9.0 Mobile/13B143 Safari/601.1"
	Referer   = "http://music.migu.cn/"
)

type Migu struct {
	ctx    context.Context
	cookie string
	client *http.Client
}

func New(ctx context.Context, cookie string, client *http.Client) *Migu {
	return &Migu{ctx: ctx, cookie: cookie, client: client}
}

func (m *Migu) fetchPlaylistInfo(id string) (*model.Playlist, error) {
	playlistID := strings.TrimSpace(id)
	if playlistID == "" {
		return nil, errors.New("playlist id is empty")
	}

	params := url.Values{}
	params.Set("needSimple", "00")
	params.Set("resourceType", "2021")
	params.Set("resourceId", playlistID)

	apiURL := "https://app.c.nf.migu.cn/MIGUM2.0/v1.0/content/resourceinfo.do?" + params.Encode()
	body, err := utils.Get(m.ctx, m.client, apiURL,
		utils.WithHeader("User-Agent", UserAgent),
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Cookie", m.cookie),
	)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Code     string `json:"code"`
		Info     string `json:"info"`
		Resource []struct {
			MusicListID    string `json:"musicListId"`
			Title          string `json:"title"`
			Summary        string `json:"summary"`
			MusicNum       int    `json:"musicNum"`
			OriginalImgURL string `json:"originalImgUrl"`
			OwnerName      string `json:"ownerName"`
			ResourceType   string `json:"resourceType"`
			ImgItem        struct {
				Img     string `json:"img"`
				ImgOri  string `json:"imgOri"`
				WebpImg string `json:"webpImg"`
			} `json:"imgItem"`
			OpNumItem struct {
				PlayNum int `json:"playNum"`
			} `json:"opNumItem"`
		} `json:"resource"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("migu playlist info json parse error: %w", err)
	}
	if resp.Code != "" && resp.Code != "000000" {
		return nil, fmt.Errorf("migu api error: %s (code %s)", resp.Info, resp.Code)
	}
	if len(resp.Resource) == 0 {
		return nil, errors.New("migu playlist info not found")
	}

	info := resp.Resource[0]
	playlistID = util.FirstNonEmpty(info.MusicListID, playlistID)
	playlist := &model.Playlist{
		Source:      "migu",
		ID:          playlistID,
		Name:        util.FirstNonEmpty(info.Title, playlistID),
		Cover:       util.FirstNonEmpty(info.OriginalImgURL, info.ImgItem.Img, info.ImgItem.WebpImg, info.ImgItem.ImgOri),
		TrackCount:  info.MusicNum,
		PlayCount:   info.OpNumItem.PlayNum,
		Creator:     info.OwnerName,
		Description: info.Summary,
		Link:        miguPlaylistLink(playlistID),
		Extra: map[string]string{
			"type":          "playlist",
			"playlist_id":   playlistID,
			"resource_type": util.FirstNonEmpty(info.ResourceType, "2021"),
		},
	}

	return playlist, nil
}

func (m *Migu) fetchPlaylistDetail(id string) (*model.Playlist, []model.Song, error) {
	playlistID := strings.TrimSpace(id)
	if playlistID == "" {
		return nil, nil, errors.New("playlist id is empty")
	}

	songs, err := m.GetPlaylistSongs(playlistID)
	if err != nil {
		return nil, nil, err
	}

	playlist, infoErr := m.fetchPlaylistInfo(playlistID)
	if infoErr != nil {
		playlist = &model.Playlist{
			Source:     "migu",
			ID:         playlistID,
			Name:       playlistID,
			TrackCount: len(songs),
			Link:       miguPlaylistLink(playlistID),
			Extra: map[string]string{
				"type":        "playlist",
				"playlist_id": playlistID,
			},
		}
	}
	if playlist.TrackCount == 0 {
		playlist.TrackCount = len(songs)
	}
	if playlist.Cover == "" && len(songs) > 0 {
		playlist.Cover = songs[0].Cover
	}

	return playlist, songs, nil
}

// Parse 解析链接并获取完整信息
func (m *Migu) fetchAlbumDetail(id string) (*model.Playlist, []model.Song, error) {
	albumID := strings.TrimSpace(id)
	if albumID == "" {
		return nil, nil, errors.New("album id is empty")
	}

	songs, totalSongs, err := m.fetchAlbumSongs(albumID)
	if err != nil {
		return nil, nil, err
	}

	params := url.Values{}
	params.Set("needSimple", "00")
	params.Set("resourceType", "2003")
	params.Set("resourceId", albumID)

	apiURL := "https://app.c.nf.migu.cn/MIGUM2.0/v1.0/content/resourceinfo.do?" + params.Encode()
	body, err := utils.Get(m.ctx, m.client, apiURL,
		utils.WithHeader("User-Agent", UserAgent),
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Cookie", m.cookie),
	)
	if err != nil {
		return nil, nil, err
	}

	var resp struct {
		Code     string `json:"code"`
		Info     string `json:"info"`
		Resource []struct {
			ResourceType   string          `json:"resourceType"`
			AlbumID        string          `json:"albumId"`
			ImgItems       []miguImageItem `json:"imgItems"`
			Title          string          `json:"title"`
			Singer         string          `json:"singer"`
			Summary        string          `json:"summary"`
			TotalCount     string          `json:"totalCount"`
			PublishTime    string          `json:"publishTime"`
			PublishCorp    string          `json:"publishCorp"`
			AlbumAliasName string          `json:"albumAliasName"`
			AlbumClass     string          `json:"albumClass"`
			Language       string          `json:"language"`
			PublishCompany string          `json:"publishCompany"`
			PublishDate    string          `json:"publishDate"`
			TranslateName  string          `json:"translateName"`
		} `json:"resource"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("migu album detail json parse error: %w", err)
	}
	if resp.Code != "" && resp.Code != "000000" {
		return nil, nil, fmt.Errorf("migu api error: %s (code %s)", resp.Info, resp.Code)
	}
	if len(resp.Resource) == 0 {
		return nil, nil, errors.New("album not found")
	}

	info := resp.Resource[0]
	albumID = util.FirstNonEmpty(strings.TrimSpace(info.AlbumID), albumID)
	trackCount, _ := strconv.Atoi(strings.TrimSpace(info.TotalCount))
	if trackCount == 0 {
		if totalSongs > 0 {
			trackCount = totalSongs
		} else {
			trackCount = len(songs)
		}
	}

	album := &model.Playlist{
		Source:      "migu",
		ID:          albumID,
		Name:        strings.TrimSpace(info.Title),
		Cover:       pickMiguImage(info.ImgItems),
		TrackCount:  trackCount,
		Creator:     strings.TrimSpace(info.Singer),
		Description: strings.TrimSpace(info.Summary),
		Link:        miguAlbumLink(albumID),
		Extra: map[string]string{
			"type":            "album",
			"album_id":        albumID,
			"resource_type":   util.FirstNonEmpty(strings.TrimSpace(info.ResourceType), "2003"),
			"publish_time":    strings.TrimSpace(info.PublishTime),
			"publish_date":    strings.TrimSpace(info.PublishDate),
			"publish_corp":    strings.TrimSpace(info.PublishCorp),
			"publish_company": strings.TrimSpace(info.PublishCompany),
			"album_alias":     strings.TrimSpace(info.AlbumAliasName),
			"album_class":     strings.TrimSpace(info.AlbumClass),
			"language":        strings.TrimSpace(info.Language),
			"translate_name":  strings.TrimSpace(info.TranslateName),
		},
	}

	return album, songs, nil
}

func (m *Migu) fetchAlbumSongs(id string) ([]model.Song, int, error) {
	albumID := strings.TrimSpace(id)
	if albumID == "" {
		return nil, 0, errors.New("album id is empty")
	}

	const pageSize = 50

	seen := make(map[string]struct{})
	songs := make([]model.Song, 0, pageSize)
	totalCount := 0

	for pageNo := 1; ; pageNo++ {
		params := url.Values{}
		params.Set("albumId", albumID)
		params.Set("pageNo", strconv.Itoa(pageNo))
		params.Set("pageSize", strconv.Itoa(pageSize))

		apiURL := "https://app.c.nf.migu.cn/MIGUM2.0/v1.0/content/queryAlbumSong?" + params.Encode()
		body, err := utils.Get(m.ctx, m.client, apiURL,
			utils.WithHeader("User-Agent", UserAgent),
			utils.WithHeader("Referer", Referer),
			utils.WithHeader("Cookie", m.cookie),
		)
		if err != nil {
			return nil, 0, err
		}

		var resp struct {
			Code string `json:"code"`
			Info string `json:"info"`
			Data struct {
				SongList   []MiguSongItem `json:"songList"`
				TotalCount int            `json:"totalCount"`
			} `json:"data"`
		}

		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, 0, fmt.Errorf("migu album songs json parse error: %w", err)
		}
		if resp.Code != "" && resp.Code != "000000" {
			return nil, 0, fmt.Errorf("migu api error: %s (code %s)", resp.Info, resp.Code)
		}

		if totalCount == 0 {
			totalCount = resp.Data.TotalCount
		}
		if len(resp.Data.SongList) == 0 {
			break
		}

		before := len(songs)
		for _, item := range resp.Data.SongList {
			song := m.convertItemToSong(item)
			if song == nil {
				continue
			}

			key := util.FirstNonEmpty(song.Extra["content_id"], item.ContentID, song.ID, item.CopyrightID)
			if key == "" {
				key = song.Name + "|" + song.Artist
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			songs = append(songs, *song)
		}

		if len(resp.Data.SongList) < pageSize {
			break
		}
		if totalCount > 0 && len(songs) >= totalCount {
			break
		}
		if len(songs) == before {
			break
		}
	}

	if len(songs) == 0 {
		return nil, totalCount, errors.New("album has no playable songs")
	}

	return songs, totalCount, nil
}

// 内部结构体定义，用于 Search 和 Parse 复用
type miguImageItem struct {
	ImgSizeType string `json:"imgSizeType"`
	Img         string `json:"img"`
}

type miguArtistItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type miguAlbumItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type miguRateFormat struct {
	FormatType      string `json:"formatType"`
	ResourceType    string `json:"resourceType"`
	Size            string `json:"size"`
	AndroidSize     string `json:"androidSize"`
	ISize           string `json:"isize"`
	ASize           string `json:"asize"`
	FileType        string `json:"fileType"`
	AndroidFileType string `json:"androidFileType"`
	IFormat         string `json:"iformat"`
	AFormat         string `json:"aformat"`
}

type MiguSongItem struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	SongName       string           `json:"songName"`
	SongID         string           `json:"songId"`
	Singers        []miguArtistItem `json:"singers"`
	Artists        []miguArtistItem `json:"artists"`
	SingerList     []miguArtistItem `json:"singerList"`
	Albums         []miguAlbumItem  `json:"albums"`
	AlbumID        string           `json:"albumId"`
	Album          string           `json:"album"`
	Singer         string           `json:"singer"`
	ContentID      string           `json:"contentId"`
	CopyrightID    string           `json:"copyrightId"`
	ImgItems       []miguImageItem  `json:"imgItems"`
	AlbumImgs      []miguImageItem  `json:"albumImgs"`
	RateFormats    []miguRateFormat `json:"rateFormats"`
	NewRateFormats []miguRateFormat `json:"newRateFormats"`
	AudioFormats   []miguRateFormat `json:"audioFormats"`
	Img1           string           `json:"img1"`
	Img2           string           `json:"img2"`
	Img3           string           `json:"img3"`
	Duration       int              `json:"duration"`
}

// fetchSongDetail 通过 contentId 获取歌曲详情
func (m *Migu) fetchSongDetail(contentID string) (*model.Song, error) {
	params := url.Values{}
	params.Set("resourceType", "2")
	params.Set("resourceId", contentID)

	apiURL := "http://c.musicapp.migu.cn/MIGUM2.0/v1.0/content/resourceinfo.do?" + params.Encode()
	body, err := utils.Get(m.ctx, m.client, apiURL,
		utils.WithHeader("User-Agent", UserAgent),
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Cookie", m.cookie),
	)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Resource []MiguSongItem `json:"resource"`
	}

	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	if len(resp.Resource) == 0 {
		return nil, errors.New("song detail not found")
	}

	song := m.convertItemToSong(resp.Resource[0])
	if song == nil {
		return nil, errors.New("no valid format found for this song")
	}
	return song, nil
}

// convertItemToSong 将 API 返回的 Item 转换为 Song 模型 (复用 Search 中的逻辑)
func (m *Migu) convertItemToSong(item MiguSongItem) *model.Song {
	artists := collectMiguArtists(item)
	artistNames := make([]string, 0, len(artists))
	for _, artist := range artists {
		artistNames = append(artistNames, artist.Name)
	}
	songName := util.FirstNonEmpty(strings.TrimSpace(item.Name), strings.TrimSpace(item.SongName))
	albumName := strings.TrimSpace(item.Album)
	albumID := strings.TrimSpace(item.AlbumID)
	if len(item.Albums) > 0 && strings.TrimSpace(item.Albums[0].Name) != "" {
		albumName = strings.TrimSpace(item.Albums[0].Name)
		albumID = util.FirstNonEmpty(strings.TrimSpace(item.Albums[0].ID), albumID)
	}

	rateFormats := collectMiguFormats(item)
	if len(rateFormats) == 0 {
		return nil
	}

	type validFormat struct {
		index int
		size  int64
		ext   string
	}
	var candidates []validFormat
	var duration int64 = int64(item.Duration)

	for i, fmtItem := range rateFormats {
		sizeStr := firstNonZeroString(fmtItem.AndroidSize, fmtItem.ASize, fmtItem.Size, fmtItem.ISize)
		sizeVal, _ := strconv.ParseInt(sizeStr, 10, 64)

		ext := util.FirstNonEmpty(fmtItem.AndroidFileType, fmtItem.FileType)
		if ext == "" {
			ext = miguFormatExt(fmtItem.FormatType, util.FirstNonEmpty(fmtItem.AFormat, fmtItem.IFormat))
		}

		if duration == 0 && sizeVal > 0 {
			var bitrate int64 = 0
			switch fmtItem.FormatType {
			case "PQ":
				bitrate = 128000
			case "HQ":
				bitrate = 320000
			case "LQ":
				bitrate = 64000
			}
			if bitrate > 0 {
				duration = (sizeVal * 8) / bitrate
			}
		}

		candidates = append(candidates, validFormat{index: i, size: sizeVal, ext: ext})
	}

	if len(candidates) == 0 {
		return nil
	}

	// File size alone can prefer a large compressed rendition over lossless.
	// Prefer supported plain-audio tones; encrypted 3D audio needs a separate
	// decryption pipeline and must not outrank an available plain rendition.
	sort.SliceStable(candidates, func(i, j int) bool {
		left := miguFormatRank(rateFormats[candidates[i].index].FormatType)
		right := miguFormatRank(rateFormats[candidates[j].index].FormatType)
		if left != right {
			return left > right
		}
		return candidates[i].size > candidates[j].size
	})
	bestInfo := candidates[0]
	bestFormat := rateFormats[bestInfo.index]

	bitrate := 0
	if duration > 0 && bestInfo.size > 0 {
		bitrate = int(bestInfo.size * 8 / 1000 / duration)
	}

	coverURL := normalizeMiguImageURL(util.FirstNonEmpty(pickMiguImage(item.ImgItems), pickMiguImage(item.AlbumImgs), item.Img1, item.Img2, item.Img3))

	linkID := util.FirstNonEmpty(item.ContentID, item.CopyrightID)
	extra := map[string]string{
		"content_id":    item.ContentID,
		"resource_type": bestFormat.ResourceType,
		"format_type":   bestFormat.FormatType,
	}
	for _, format := range rateFormats {
		if size := firstNonZeroString(format.AndroidSize, format.ASize, format.Size, format.ISize); size != "" {
			extra["size_"+normalizeMiguTone(format.FormatType)] = size
		}
	}
	if item.CopyrightID != "" {
		extra["copyright_id"] = item.CopyrightID
	}
	if item.SongID != "" {
		extra["song_id"] = item.SongID
	}
	if item.AlbumID != "" {
		extra["album_id"] = item.AlbumID
	}

	return &model.Song{
		Source:   "migu",
		ID:       fmt.Sprintf("%s|%s|%s", item.ContentID, bestFormat.ResourceType, bestFormat.FormatType),
		Name:     songName,
		Artist:   strings.Join(artistNames, " / "),
		Artists:  artists,
		Album:    albumName,
		AlbumID:  albumID,
		Size:     bestInfo.size,
		Duration: int(duration),
		Bitrate:  bitrate,
		Cover:    coverURL,
		Ext:      bestInfo.ext,
		Link:     miguSongLink(linkID),
		Extra:    extra,
	}
}

func collectMiguFormats(item MiguSongItem) []miguRateFormat {
	var formats []miguRateFormat
	seen := make(map[string]bool)
	for _, group := range [][]miguRateFormat{item.NewRateFormats, item.RateFormats, item.AudioFormats} {
		for _, format := range group {
			format.FormatType = strings.ToUpper(strings.TrimSpace(format.FormatType))
			format.ResourceType = strings.TrimSpace(format.ResourceType)
			key := format.FormatType + "|" + format.ResourceType
			if key == "|" || seen[key] {
				continue
			}
			seen[key] = true
			formats = append(formats, format)
		}
	}
	return formats
}

func miguFormatRank(tone string) int {
	switch normalizeMiguTone(tone) {
	case "ZQ32":
		return 80
	case "ZQ", "ZQ24":
		return 75
	case "SQ":
		return 70
	case "HQ":
		return 60
	case "PQ":
		return 30
	case "LQ":
		return 20
	default:
		return 0
	}
}

func collectMiguArtists(item MiguSongItem) []model.Artist {
	artists := make([]model.Artist, 0, len(item.Singers)+len(item.Artists)+1)
	seen := make(map[string]int)

	appendArtist := func(id, name string) {
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if name == "" {
			return
		}
		if index, ok := seen[name]; ok {
			if artists[index].ID == "" {
				artists[index].ID = id
			}
			return
		}
		seen[name] = len(artists)
		artists = append(artists, model.Artist{ID: id, Name: name})
	}

	for _, singer := range item.Singers {
		appendArtist(singer.ID, singer.Name)
	}
	for _, singer := range item.SingerList {
		appendArtist(singer.ID, singer.Name)
	}
	for _, artist := range item.Artists {
		appendArtist(artist.ID, artist.Name)
	}
	if len(artists) == 0 {
		for _, name := range strings.Split(item.Singer, "|") {
			appendArtist("", name)
		}
	}

	return artists
}

func pickMiguImage(items []miguImageItem) string {
	for _, preferred := range []string{"02", "01", "03"} {
		for _, item := range items {
			if item.ImgSizeType == preferred && strings.TrimSpace(item.Img) != "" {
				return item.Img
			}
		}
	}
	for _, item := range items {
		if strings.TrimSpace(item.Img) != "" {
			return item.Img
		}
	}
	return ""
}

func firstNonZeroString(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && value != "0" {
			return value
		}
	}
	return ""
}

func normalizeMiguImageURL(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}
	if strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") {
		return image
	}
	if strings.HasPrefix(image, "//") {
		return "https:" + image
	}
	if strings.HasPrefix(image, "/") {
		return "https://d.musicapp.migu.cn" + image
	}
	return image
}

func miguFormatExt(formatType, formatCode string) string {
	formatType = strings.ToUpper(strings.TrimSpace(formatType))
	formatCode = strings.TrimSpace(formatCode)
	switch formatType {
	case "SQ", "ZQ", "ZQ24":
		return "flac"
	case "ZQ32", "Z3D", "3D60":
		return "wav"
	case "I3D":
		return "m4a"
	case "PQ", "HQ", "LQ":
		return "mp3"
	}
	if strings.Contains(formatType, "SQ") || strings.HasPrefix(formatCode, "011") {
		return "flac"
	}
	return "mp3"
}

// The v5 web app has no song page and the v3 pages redirect to the site root,
// so songs link to the H5 share page, which takes the content ID.
func miguSongLink(contentID string) string {
	return "https://h5.nf.migu.cn/app/v4/p/share/song/index.html?id=" + url.QueryEscape(contentID)
}

func miguAlbumLink(id string) string {
	return fmt.Sprintf("https://music.migu.cn/v5/#/albumDetail?albumId=%s&playlistType=2003", id)
}

func miguPlaylistLink(id string) string {
	return fmt.Sprintf("https://music.migu.cn/v5/#/playlist?playlistId=%s&playlistType=ordinary", id)
}
