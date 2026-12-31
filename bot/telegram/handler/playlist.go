package handler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/telegram"
	"github.com/liuran001/MusicBot-Go/bot/util"
	"github.com/mymmrac/telego"
)

const (
	playlistFetchChunkSize = 30
	playlistCacheTTL       = 10 * time.Minute
	collectionTypeAlbum    = "album"
	collectionTypePlaylist = "playlist"
)

type playlistState struct {
	playlist     platform.Playlist
	platform     string
	collection   string
	quality      string
	requesterID  int64
	currentPage  int
	updatedAt    time.Time
	totalTracks  int
	displayLimit int
	lazy         bool
	cacheOffset  int
}

type PlaylistHandler struct {
	PlatformManager platform.Manager
	Repo            botpkg.SongRepository
	RateLimiter     *telegram.RateLimiter
	ResourceLimiter *ResourceRateLimiter
	DefaultQuality  string
	PageSize        int
	playlistMu      sync.Mutex
	playlistCache   map[int]*playlistState
}

func (h *PlaylistHandler) Handle(ctx context.Context, b *telego.Bot, update *telego.Update) {
	_ = h.TryHandle(ctx, b, update)
}

func (h *PlaylistHandler) TryHandle(ctx context.Context, b *telego.Bot, update *telego.Update) bool {
	if update == nil || update.Message == nil {
		return false
	}
	message := update.Message
	if strings.TrimSpace(message.Text) == "" {
		return false
	}

	text := message.Text
	args := commandArguments(text)
	if args != "" {
		text = args
	} else if strings.HasPrefix(strings.TrimSpace(text), "/") {
		return false
	} else if !isAutoLinkDetectEnabled(ctx, h.Repo, message) {
		return false
	}
	baseText, _, qualityOverride := parseTrailingOptions(text, h.PlatformManager)
	baseText = strings.TrimSpace(baseText)
	if baseText == "" {
		return false
	}
	platformName, playlistID, ok := matchPlaylistURL(ctx, h.PlatformManager, baseText)
	if !ok {
		return false
	}
	collectionType := detectCollectionType(playlistID, "")
	fetchingText := tr(ctx, "fetching_playlist")
	if collectionType == collectionTypeAlbum {
		fetchingText = tr(ctx, "pl_fetching_album")
	}

	threadID := message.MessageThreadID
	replyParams := buildReplyParams(message)
	sendParams := &telego.SendMessageParams{
		ChatID:          telego.ChatID{ID: message.Chat.ID},
		MessageThreadID: threadID,
		Text:            fetchingText,
		ReplyParameters: replyParams,
	}
	var msgResult *telego.Message
	var err error
	if h.RateLimiter != nil {
		msgResult, err = telegram.SendMessageWithRetry(ctx, h.RateLimiter, b, sendParams)
	} else {
		msgResult, err = b.SendMessage(ctx, sendParams)
	}
	if err != nil {
		return true
	}
	if h.PlatformManager == nil {
		h.editPlaylistMessage(ctx, b, msgResult, tr(ctx, "no_results"), nil)
		return true
	}
	plat := h.PlatformManager.Get(platformName)
	if plat == nil {
		h.editPlaylistMessage(ctx, b, msgResult, tr(ctx, "no_results"), nil)
		return true
	}

	playlistUserID := int64(0)
	if message.From != nil {
		playlistUserID = message.From.ID
	}
	if !h.ResourceLimiter.AllowFor(ActionPlaylist, playlistUserID, message.Chat.ID, platformName) {
		h.editPlaylistMessage(ctx, b, msgResult, userVisiblePlaylistError(ctx, platform.ErrRateLimited), nil)
		return true
	}

	lazy := h.shouldLazyLoad(platformName)
	playlist, err := h.fetchInitialPlaylist(ctx, plat, playlistID, lazy)
	if err != nil {
		h.editPlaylistMessage(ctx, b, msgResult, userVisiblePlaylistError(ctx, err), nil)
		return true
	}
	if playlist == nil {
		h.editPlaylistMessage(ctx, b, msgResult, tr(ctx, "no_results"), nil)
		return true
	}
	collectionType = detectCollectionType(playlistID, playlist.URL)
	collectionLabel := collectionTypeLabel(ctx, collectionType)
	totalTracks := playlist.TrackCount
	if totalTracks <= 0 {
		totalTracks = len(playlist.Tracks)
	}
	exactFilteredEmpty := shouldUseExactCollectionPage(platformName) && playlist.TrackCount > 0 && len(playlist.Tracks) == 0
	if len(playlist.Tracks) == 0 && !exactFilteredEmpty {
		emptyText := tr(ctx, "playlist_empty")
		if collectionType == collectionTypeAlbum {
			emptyText = tr(ctx, "pl_album_empty")
		}
		h.editPlaylistMessage(ctx, b, msgResult, emptyText, nil)
		return true
	}

	effectiveTotal := totalTracks
	pageTracks, pageOffset := h.slicePlaylistPage(playlist.Tracks, 1)
	requesterID := int64(0)
	if message.From != nil {
		requesterID = message.From.ID
	}
	qualityValue := h.resolveDefaultQuality(ctx, message, requesterID)
	explicitQuality := strings.TrimSpace(qualityOverride) != ""
	if explicitQuality {
		qualityValue = qualityOverride
	}
	scopeType := botpkg.PluginScopeUser
	scopeID := requesterID
	if message.Chat.Type != "private" {
		scopeType = botpkg.PluginScopeGroup
		scopeID = message.Chat.ID
	}
	qualityValue = resolvePlatformQualityValue(ctx, h.Repo, scopeType, scopeID, platformName, qualityValue, explicitQuality)
	qualityValue = qualityIntentToken(qualityValue, explicitQuality)
	platformEmoji := platformEmoji(h.PlatformManager, platformName)
	displayName := platformDisplayName(ctx, h.PlatformManager, platformName)
	textHeader := fmt.Sprintf("%s *%s* %s\n\n", platformEmoji, mdV2Replacer.Replace(displayName), collectionLabel)
	textHeader += formatPlaylistInfo(ctx, playlist, collectionLabel)
	pageText, keyboard := h.buildPlaylistPage(ctx, pageTracks, effectiveTotal, pageOffset, platformName, qualityValue, requesterID, msgResult.MessageID, 1)
	combinedText := textHeader + pageText
	h.editPlaylistMessage(ctx, b, msgResult, combinedText, keyboard)

	h.storePlaylistState(msgResult.MessageID, &playlistState{
		playlist:     *playlist,
		platform:     platformName,
		collection:   collectionType,
		quality:      qualityValue,
		requesterID:  requesterID,
		currentPage:  1,
		updatedAt:    time.Now(),
		totalTracks:  totalTracks,
		displayLimit: 0,
		lazy:         lazy,
		cacheOffset:  0,
	})
	return true
}

type PlaylistCallbackHandler struct {
	Playlist    *PlaylistHandler
	RateLimiter *telegram.RateLimiter
}

func (h *PlaylistCallbackHandler) Handle(ctx context.Context, b *telego.Bot, update *telego.Update) {
	if update == nil || update.CallbackQuery == nil || h.Playlist == nil {
		return
	}
	query := update.CallbackQuery
	parts := strings.Fields(query.Data)
	if len(parts) < 4 || parts[0] != "playlist" {
		return
	}
	messageID, err := strconv.Atoi(parts[1])
	if err != nil {
		return
	}
	action := parts[2]
	page := 0
	if action == "page" {
		page, err = strconv.Atoi(parts[3])
		if err != nil {
			return
		}
	}
	requesterIDIndex := 3
	if action == "page" {
		requesterIDIndex = 4
	}
	if len(parts) <= requesterIDIndex {
		return
	}
	requesterID, _ := strconv.ParseInt(parts[requesterIDIndex], 10, 64)
	if query.Message == nil {
		return
	}
	msg := query.Message.Message()
	if msg == nil {
		return
	}
	if msg.Chat.Type != "private" {
		if !isRequesterOrAdmin(ctx, b, msg.Chat.ID, query.From.ID, requesterID) {
			_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{
				CallbackQueryID: query.ID,
				Text:            tr(ctx, "callback_denied"),
				ShowAlert:       true,
			})
			return
		}
	}
	state, ok := h.Playlist.getPlaylistState(messageID)
	if !ok {
		_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{
			CallbackQueryID: query.ID,
			Text:            tr(ctx, "pl_list_expired"),
		})
		return
	}
	// 歌单翻页回调会读写共享的 *playlistState（currentPage，以及 lazy 路径下
	// getCachedPage→refreshChunkAtOffset 改写 playlist.Tracks/cacheOffset）。
	// 与 search/episode/inline 回调对齐，用 in-flight 守护序列化同一消息的并发
	// 回调，避免快速连点导致 data race 与页码错乱。
	plGuardKey := fmt.Sprintf("playlist:%d:%d", msg.Chat.ID, msg.MessageID)
	releasePlGuard, acquired := tryAcquireCallbackInFlight(plGuardKey, 8*time.Second)
	if !acquired {
		_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "pl_processing")})
		return
	}
	defer releasePlGuard()
	collectionType := detectCollectionType(state.collection, state.playlist.URL)
	collectionLabel := collectionTypeLabel(ctx, collectionType)
	if action == "close" {
		deleteParams := &telego.DeleteMessageParams{ChatID: telego.ChatID{ID: msg.Chat.ID}, MessageID: msg.MessageID}
		if h.RateLimiter != nil {
			_ = telegram.DeleteMessageWithRetry(ctx, h.RateLimiter, b, deleteParams)
		} else {
			_ = b.DeleteMessage(ctx, deleteParams)
		}
		_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID})
		return
	}
	if action == "home" {
		page = 1
	}
	if page < 1 {
		page = 1
	}
	if state.currentPage == page {
		_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "pl_already_on_page", map[string]any{"Page": page})})
		return
	}
	totalTracks := state.totalTracks
	if totalTracks <= 0 {
		totalTracks = len(state.playlist.Tracks)
	}
	effectiveTotal := totalTracks
	pageCount := h.Playlist.pageCount(effectiveTotal)
	if page > pageCount {
		page = pageCount
	}

	var pageTracks []platform.Track
	pageOffset := 0
	if state.lazy {
		plat := h.Playlist.PlatformManager.Get(state.platform)
		if plat == nil {
			_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "pl_load_failed", map[string]any{"Label": collectionLabel})})
			return
		}
		// A lazy page turn re-fetches a fresh chunk from the platform, so it is an
		// API hit and counts against the playlist quota. Non-lazy turns serve from
		// the already-cached track list and stay free.
		if !h.Playlist.ResourceLimiter.AllowFor(ActionPlaylist, requesterID, msg.Chat.ID, state.platform) {
			_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "err_rate_limited")})
			return
		}
		var err error
		pageTracks, pageOffset, err = h.Playlist.getCachedPage(ctx, plat, state, page)
		if err != nil {
			_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "pl_load_failed", map[string]any{"Label": collectionLabel})})
			return
		}
		if len(pageTracks) == 0 && !(shouldUseExactCollectionPage(state.platform) && state.totalTracks > 0) {
			_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID, Text: tr(ctx, "pl_no_results")})
			return
		}
	} else {
		pageTracks, pageOffset = h.Playlist.slicePlaylistPage(state.playlist.Tracks, page)
	}

	manager := h.Playlist.PlatformManager
	textHeader := fmt.Sprintf("%s *%s* %s\n\n", platformEmoji(manager, state.platform), mdV2Replacer.Replace(platformDisplayName(ctx, manager, state.platform)), collectionLabel)
	textHeader += formatPlaylistInfo(ctx, &state.playlist, collectionLabel)
	pageText, keyboard := h.Playlist.buildPlaylistPage(ctx, pageTracks, effectiveTotal, pageOffset, state.platform, state.quality, state.requesterID, messageID, page)
	text := textHeader + pageText
	params := &telego.EditMessageTextParams{
		ChatID:             telego.ChatID{ID: msg.Chat.ID},
		MessageID:          msg.MessageID,
		Text:               text,
		ParseMode:          telego.ModeMarkdownV2,
		ReplyMarkup:        keyboard,
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	}
	if h.RateLimiter != nil {
		_, err = telegram.EditMessageTextWithRetry(ctx, h.RateLimiter, b, params)
	} else {
		_, err = b.EditMessageText(ctx, params)
	}
	if err != nil {
		return
	}
	state.currentPage = page
	h.Playlist.storePlaylistState(messageID, state)
	_ = b.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: query.ID})
}

func (h *PlaylistHandler) buildPlaylistPage(ctx context.Context, tracks []platform.Track, totalTracks, _ int, platformName, qualityValue string, requesterID int64, messageID int, page int) (string, *telego.InlineKeyboardMarkup) {
	exactFilteredEmpty := len(tracks) == 0 && shouldUseExactCollectionPage(platformName) && totalTracks > 0
	if len(tracks) == 0 && !exactFilteredEmpty {
		return tr(ctx, "no_results"), nil
	}
	if totalTracks <= 0 {
		totalTracks = len(tracks)
	}
	if page < 1 {
		page = 1
	}
	pageSize := h.pageSize()
	pageCount := (totalTracks-1)/pageSize + 1
	if page > pageCount {
		page = pageCount
	}
	callbackQuality, explicitQuality := qualityIntentValue(qualityValue)
	if strings.TrimSpace(callbackQuality) == "" {
		callbackQuality = "hires"
		explicitQuality = false
	}
	callbackQuality = qualityIntentToken(callbackQuality, explicitQuality)
	var textMessage strings.Builder
	if pageCount > 1 {
		textMessage.WriteString(tr(ctx, "pl_page_of", map[string]any{"Page": page, "Total": pageCount}) + "\n\n")
	} else {
		textMessage.WriteString("\n")
	}
	if exactFilteredEmpty {
		textMessage.WriteString(tr(ctx, "pl_no_results") + "\n")
	}
	buttons := make([]telego.InlineKeyboardButton, 0, len(tracks))
	for idx, track := range tracks {
		escapedTitle := mdV2Replacer.Replace(track.Title)
		trackLink := escapedTitle
		if strings.TrimSpace(track.URL) != "" {
			trackLink = fmt.Sprintf("[%s](%s)", escapedTitle, track.URL)
		}
		var artistParts []string
		for _, artist := range track.Artists {
			escapedArtist := mdV2Replacer.Replace(artist.Name)
			if strings.TrimSpace(artist.URL) != "" {
				artistParts = append(artistParts, fmt.Sprintf("[%s](%s)", escapedArtist, artist.URL))
			} else {
				artistParts = append(artistParts, escapedArtist)
			}
		}
		songArtists := strings.Join(artistParts, " / ")
		displayIndex := idx + 1
		textMessage.WriteString(fmt.Sprintf("%d\\. 「%s」 \\- %s\n", displayIndex, trackLink, songArtists))
		callbackData := buildMusicSendCallbackData(platformName, track.ID, callbackQuality, requesterID)
		if callbackData == "" {
			continue
		}
		buttons = append(buttons, telego.InlineKeyboardButton{
			Text:         fmt.Sprintf("%d", displayIndex),
			CallbackData: callbackData,
		})
	}

	var rows [][]telego.InlineKeyboardButton
	if len(buttons) > 0 {
		rows = append(rows, buttons)
	}
	if pageCount > 1 {
		navRow := make([]telego.InlineKeyboardButton, 0, 2)
		if page == 1 {
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_close"), CallbackData: fmt.Sprintf("playlist %d close %d", messageID, requesterID)})
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_next_page"), CallbackData: fmt.Sprintf("playlist %d page %d %d", messageID, page+1, requesterID)})
			rows = append(rows, navRow)
		} else if page == pageCount {
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_prev_page"), CallbackData: fmt.Sprintf("playlist %d page %d %d", messageID, page-1, requesterID)})
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_home"), CallbackData: fmt.Sprintf("playlist %d home %d", messageID, requesterID)})
			rows = append(rows, navRow)
		} else {
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_prev_page"), CallbackData: fmt.Sprintf("playlist %d page %d %d", messageID, page-1, requesterID)})
			navRow = append(navRow, telego.InlineKeyboardButton{Text: tr(ctx, "pl_next_page"), CallbackData: fmt.Sprintf("playlist %d page %d %d", messageID, page+1, requesterID)})
			rows = append(rows, navRow)
			homeRow := []telego.InlineKeyboardButton{{Text: tr(ctx, "pl_home"), CallbackData: fmt.Sprintf("playlist %d home %d", messageID, requesterID)}}
			rows = append(rows, homeRow)
		}
	} else if page == 1 {
		rows = append(rows, []telego.InlineKeyboardButton{{Text: tr(ctx, "pl_close"), CallbackData: fmt.Sprintf("playlist %d close %d", messageID, requesterID)}})
	}
	keyboard := &telego.InlineKeyboardMarkup{InlineKeyboard: rows}
	return textMessage.String(), keyboard
}

func (h *PlaylistHandler) resolveDefaultQuality(ctx context.Context, message *telego.Message, userID int64) string {
	_, stored := storedDefaults(ctx, h.Repo, messageGroupID(message), userID)
	return util.FirstNonEmpty(stored, h.DefaultQuality, builtinDefaultQuality)
}

func (h *PlaylistHandler) pageSize() int {
	if h == nil {
		return 8
	}
	if h.PageSize > 0 {
		return h.PageSize
	}
	return 8
}

func (h *PlaylistHandler) shouldLazyLoad(platformName string) bool {
	return shouldLazyLoadCollection(platformName)
}

func shouldLazyLoadCollection(platformName string) bool {
	name := strings.TrimSpace(platformName)
	return name == "qqmusic" || name == "netease" || name == "soda" || name == "kuwo"
}

func shouldUseExactCollectionPage(platformName string) bool {
	return strings.TrimSpace(platformName) == "kuwo"
}

func collectionChunkForPage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 1
	}
	chunkSize := playlistFetchChunkSize
	if chunkSize < pageSize {
		chunkSize = pageSize
	}
	offset := (page - 1) * pageSize
	if offset < 0 {
		offset = 0
	}
	chunkOffset := (offset / chunkSize) * chunkSize
	chunkLimit := chunkSize
	if chunkLimit < 0 {
		chunkLimit = 0
	}
	return chunkOffset, chunkLimit
}

func collectionChunkForOffset(offset, pageSize int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if pageSize <= 0 {
		pageSize = 1
	}
	page := offset/pageSize + 1
	return collectionChunkForPage(page, pageSize)
}

func (h *PlaylistHandler) pageCount(total int) int {
	if total <= 0 {
		return 1
	}
	pageSize := h.pageSize()
	return (total-1)/pageSize + 1
}

func (h *PlaylistHandler) fetchInitialPlaylist(ctx context.Context, plat platform.Platform, playlistID string, lazy bool) (*platform.Playlist, error) {
	if plat == nil {
		return nil, platform.NewUnavailableError("unknown", "playlist", playlistID)
	}
	requestCtx := ctx
	if lazy {
		if shouldUseExactCollectionPage(plat.Name()) {
			requestCtx = platform.WithPlaylistOffset(requestCtx, 0)
			requestCtx = platform.WithPlaylistLimit(requestCtx, h.pageSize())
		} else {
			chunkOffset, chunkLimit := collectionChunkForPage(1, h.pageSize())
			requestCtx = platform.WithPlaylistOffset(requestCtx, chunkOffset)
			requestCtx = platform.WithPlaylistLimit(requestCtx, chunkLimit)
		}
	}
	return plat.GetPlaylist(requestCtx, playlistID)
}

func (h *PlaylistHandler) slicePlaylistPage(tracks []platform.Track, page int) ([]platform.Track, int) {
	if len(tracks) == 0 {
		return nil, 0
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * h.pageSize()
	if offset < 0 {
		offset = 0
	}
	if offset >= len(tracks) {
		return nil, offset
	}
	end := offset + h.pageSize()
	if end > len(tracks) {
		end = len(tracks)
	}
	return tracks[offset:end], offset
}

func (h *PlaylistHandler) sliceCachedPage(state *playlistState, page int) ([]platform.Track, int) {
	if state == nil || len(state.playlist.Tracks) == 0 {
		return nil, 0
	}
	if page < 1 {
		page = 1
	}
	pageOffset := (page - 1) * h.pageSize()
	localStart := pageOffset - state.cacheOffset
	if localStart < 0 || localStart >= len(state.playlist.Tracks) {
		return nil, pageOffset
	}
	localEnd := localStart + h.pageSize()
	if localEnd > len(state.playlist.Tracks) {
		localEnd = len(state.playlist.Tracks)
	}
	return state.playlist.Tracks[localStart:localEnd], pageOffset
}

func (h *PlaylistHandler) getCachedPage(ctx context.Context, plat platform.Platform, state *playlistState, page int) ([]platform.Track, int, error) {
	if state == nil || plat == nil {
		return nil, 0, platform.NewUnavailableError("unknown", "playlist", "")
	}
	if page < 1 {
		page = 1
	}
	effectiveTotal := state.totalTracks
	if effectiveTotal <= 0 {
		effectiveTotal = len(state.playlist.Tracks)
	}
	pageStart := (page - 1) * h.pageSize()
	if pageStart >= effectiveTotal {
		return nil, pageStart, nil
	}
	if shouldUseExactCollectionPage(state.platform) {
		return h.getCachedExactPage(ctx, plat, state, pageStart)
	}
	pageEnd := pageStart + h.pageSize()
	if effectiveTotal > 0 && pageEnd > effectiveTotal {
		pageEnd = effectiveTotal
	}
	need := pageEnd - pageStart

	if !h.chunkContainsOffset(state, pageStart) {
		if err := h.refreshChunkAtOffset(ctx, plat, state, pageStart); err != nil {
			return nil, pageStart, err
		}
	}
	tracks, _ := h.sliceCachedPage(state, page)
	if len(tracks) >= need {
		return tracks[:need], pageStart, nil
	}
	if pageStart+len(tracks) >= effectiveTotal {
		return tracks, pageStart, nil
	}

	nextOffset := state.cacheOffset + len(state.playlist.Tracks)
	if nextOffset < pageEnd {
		if err := h.refreshChunkAtOffset(ctx, plat, state, nextOffset); err != nil {
			return nil, pageStart, err
		}
		if len(state.playlist.Tracks) > 0 {
			remaining := need - len(tracks)
			if remaining > len(state.playlist.Tracks) {
				remaining = len(state.playlist.Tracks)
			}
			tracks = append(tracks, state.playlist.Tracks[:remaining]...)
		}
	}
	return tracks, pageStart, nil
}

func (h *PlaylistHandler) getCachedExactPage(ctx context.Context, plat platform.Platform, state *playlistState, pageStart int) ([]platform.Track, int, error) {
	if state.cacheOffset == pageStart {
		return state.playlist.Tracks, pageStart, nil
	}

	requestCtx := platform.WithPlaylistOffset(ctx, pageStart)
	requestCtx = platform.WithPlaylistLimit(requestCtx, h.pageSize())
	next, err := plat.GetPlaylist(requestCtx, state.playlist.ID)
	if err != nil {
		return nil, pageStart, err
	}
	if next == nil || next.ID != state.playlist.ID || next.TrackCount != state.totalTracks {
		return nil, pageStart, platform.NewUnavailableError(state.platform, "playlist", state.playlist.ID)
	}

	state.playlist.Tracks = next.Tracks
	state.cacheOffset = pageStart
	return state.playlist.Tracks, pageStart, nil
}

func (h *PlaylistHandler) chunkContainsOffset(state *playlistState, offset int) bool {
	if state == nil || len(state.playlist.Tracks) == 0 {
		return false
	}
	if offset < state.cacheOffset {
		return false
	}
	return offset < state.cacheOffset+len(state.playlist.Tracks)
}

func (h *PlaylistHandler) refreshChunkAtOffset(ctx context.Context, plat platform.Platform, state *playlistState, offset int) error {
	chunkOffset, chunkLimit := collectionChunkForOffset(offset, h.pageSize())
	if chunkLimit <= 0 {
		state.playlist.Tracks = nil
		state.cacheOffset = chunkOffset
		return nil
	}
	requestCtx := platform.WithPlaylistLimit(ctx, chunkLimit)
	requestCtx = platform.WithPlaylistOffset(requestCtx, chunkOffset)
	playlist, err := plat.GetPlaylist(requestCtx, state.playlist.ID)
	if err != nil {
		return err
	}
	if playlist == nil || len(playlist.Tracks) == 0 {
		state.playlist.Tracks = nil
		state.cacheOffset = chunkOffset
		return nil
	}
	tracks := playlist.Tracks
	if chunkLimit > 0 && len(tracks) > chunkLimit {
		tracks = tracks[:chunkLimit]
	}
	state.playlist.Tracks = tracks
	state.cacheOffset = chunkOffset
	return nil
}

func formatPlaylistInfo(ctx context.Context, playlist *platform.Playlist, collectionLabel string) string {
	if playlist == nil {
		return ""
	}
	collectionLabel = strings.TrimSpace(collectionLabel)
	if collectionLabel == "" {
		collectionLabel = collectionTypeLabel(ctx, collectionTypePlaylist)
	}
	var builder strings.Builder
	if title := strings.TrimSpace(playlist.Title); title != "" {
		escapedTitle := mdV2Replacer.Replace(title)
		if strings.TrimSpace(playlist.URL) != "" {
			builder.WriteString(fmt.Sprintf("%s: [%s](%s)\n", collectionLabel, escapedTitle, playlist.URL))
		} else {
			builder.WriteString(fmt.Sprintf("%s: %s\n", collectionLabel, escapedTitle))
		}
	}
	if creator := strings.TrimSpace(playlist.Creator); creator != "" {
		builder.WriteString(fmt.Sprintf("%s: %s\n", tr(ctx, "pl_creator"), mdV2Replacer.Replace(creator)))
	}
	trackCount := playlist.TrackCount
	if trackCount <= 0 {
		trackCount = len(playlist.Tracks)
	}
	if trackCount > 0 {
		builder.WriteString(fmt.Sprintf("%s: %d\n", tr(ctx, "pl_track_count"), trackCount))
	}
	if desc := strings.TrimSpace(playlist.Description); desc != "" {
		if quote := formatExpandableQuote(ctx, mdV2Replacer.Replace(truncateText(desc, 800))); quote != "" {
			builder.WriteString(quote)
			builder.WriteString("\n")
		}
	}
	builder.WriteString("\n")
	return builder.String()
}

func detectCollectionType(rawID, collectionURL string) string {
	trimmedID := strings.ToLower(strings.TrimSpace(rawID))
	if strings.HasPrefix(trimmedID, "album:") {
		return collectionTypeAlbum
	}
	trimmedURL := strings.ToLower(strings.TrimSpace(collectionURL))
	if strings.Contains(trimmedURL, "/album") {
		return collectionTypeAlbum
	}
	if rawType := strings.ToLower(strings.TrimSpace(rawID)); rawType == collectionTypeAlbum || rawType == collectionTypePlaylist {
		return rawType
	}
	return collectionTypePlaylist
}

// collectionTypeFromID returns the language-neutral collection type CODE
// (collectionTypeAlbum / collectionTypePlaylist) for a raw collection ID. Use it
// for sentinel comparisons; use collectionTypeLabel for user-facing display text.
func collectionTypeFromID(collectionID string) string {
	return detectCollectionType(collectionID, "")
}

func collectionTypeLabel(ctx context.Context, collectionType string) string {
	if strings.EqualFold(strings.TrimSpace(collectionType), collectionTypeAlbum) {
		return tr(ctx, "pl_collection_album")
	}
	return tr(ctx, "pl_collection_playlist")
}

func formatExpandableQuote(ctx context.Context, content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	quoted := make([]string, 0, len(lines)+1)
	quoted = append(quoted, ">"+tr(ctx, "pl_description"))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		quoted = append(quoted, ">"+line)
	}
	if len(quoted) == 1 {
		return ""
	}
	quoted[len(quoted)-1] = quoted[len(quoted)-1] + "||"
	return strings.Join(quoted, "\n")
}

func truncateText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if text == "" || limit <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

func (h *PlaylistHandler) editPlaylistMessage(ctx context.Context, b *telego.Bot, msgResult *telego.Message, text string, keyboard *telego.InlineKeyboardMarkup) {
	if msgResult == nil {
		return
	}
	params := &telego.EditMessageTextParams{
		ChatID:             telego.ChatID{ID: msgResult.Chat.ID},
		MessageID:          msgResult.MessageID,
		Text:               text,
		ParseMode:          telego.ModeMarkdownV2,
		ReplyMarkup:        keyboard,
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	}
	if h.RateLimiter != nil {
		_, _ = telegram.EditMessageTextWithRetry(ctx, h.RateLimiter, b, params)
	} else {
		_, _ = b.EditMessageText(ctx, params)
	}
}

func (h *PlaylistHandler) storePlaylistState(messageID int, state *playlistState) {
	if messageID == 0 || state == nil {
		return
	}
	h.playlistMu.Lock()
	defer h.playlistMu.Unlock()
	if h.playlistCache == nil {
		h.playlistCache = make(map[int]*playlistState)
	}
	h.cleanupPlaylistStateLocked()
	h.playlistCache[messageID] = state
}

func (h *PlaylistHandler) getPlaylistState(messageID int) (*playlistState, bool) {
	h.playlistMu.Lock()
	defer h.playlistMu.Unlock()
	if h.playlistCache == nil {
		return nil, false
	}
	h.cleanupPlaylistStateLocked()
	state, ok := h.playlistCache[messageID]
	if ok && state != nil {
		state.updatedAt = time.Now()
	}
	return state, ok
}

func (h *PlaylistHandler) cleanupPlaylistStateLocked() {
	if h.playlistCache == nil {
		return
	}
	cutoff := time.Now().Add(-playlistCacheTTL)
	for key, state := range h.playlistCache {
		if state == nil || state.updatedAt.Before(cutoff) {
			delete(h.playlistCache, key)
		}
	}
}
