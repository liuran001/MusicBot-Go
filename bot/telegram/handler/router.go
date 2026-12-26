package handler

import (
	"context"
	"net/url"
	"strings"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
)

// Router registers bot handlers and delegates to feature handlers.
type Router struct {
	Music                    MessageHandler
	Playlist                 MessageHandler
	Artist                   MessageHandler
	Search                   MessageHandler
	Lyric                    MessageHandler
	Recognize                MessageHandler
	About                    MessageHandler
	Status                   MessageHandler
	Queue                    MessageHandler
	Cancel                   MessageHandler
	RmCache                  MessageHandler
	Settings                 MessageHandler
	Reload                   MessageHandler
	Admin                    MessageHandler
	Favorites                MessageHandler
	GuestMode                MessageHandler
	CommentButtons           MessageHandler
	MentionRouter            *MentionRouter
	GuestSearchCallback      CallbackHandler
	Callback                 CallbackHandler
	SettingsCallback         CallbackHandler
	SearchCallback           CallbackHandler
	PlaylistCallback         CallbackHandler
	InlineCollectionCallback CallbackHandler
	LyricCallback            CallbackHandler
	FavoriteCallback         CallbackHandler
	DownloadQueueCallback    CallbackHandler
	Inline                   InlineHandler
	ChosenInline             ChosenInlineHandler
	Pool                     botpkg.WorkerPool
	PlatformManager          platform.Manager
	AdminCommands            []string
	Whitelist                *Whitelist
	Logger                   botpkg.Logger
	BotName                  string
	// Repo resolves the persisted per-user/group language override. Optional;
	// when nil the router falls back to client-language auto-detection only.
	Repo botpkg.SongRepository
}

// Register registers all handlers to the bot handler.
func (r *Router) Register(bh *th.BotHandler, botName string) {
	if bh == nil {
		return
	}
	r.BotName = botName
	bh.Use(func(ctx *th.Context, update telego.Update) error {
		if r.isOwnInlineMessage(update.Message) {
			return ctx.Next(update)
		}
		if r.Whitelist != nil && update.Message != nil {
			userID, chatID := downloadRequestIdentity(update.Message)
			if !r.Whitelist.IsAllowed(chatID, userID) {
				return ctx.Next(update)
			}
		}
		typingCtx, stop := startSilentLinkTyping(ctx, ctx.Bot(), update.Message)
		defer stop()
		return ctx.WithContext(typingCtx).Next(update)
	})

	// Channel posts auto-forwarded into a linked discussion group arrive as a
	// plain message with IsAutomaticForward set; Telegram strips the inline
	// keyboard from the copy. Detect the bot's own song posts (audio with a
	// "via @bot" caption) and repost the action buttons in the comment thread.
	// Registered first: such messages carry no Text, so the content routes below
	// would never match them, but an explicit early route keeps intent clear.
	if r.CommentButtons != nil {
		bh.Handle(r.wrapCommentButtons(r.CommentButtons), func(ctx context.Context, update telego.Update) bool {
			if update.Message == nil {
				return false
			}
			return update.Message.IsAutomaticForward && update.Message.Audio != nil
		})
	}

	bh.Handle(r.wrapMessage(r.Music), matchCommandFunc(botName, "start"))
	bh.Handle(r.wrapMessage(r.Music), matchCommandFunc(botName, "help"))
	bh.Handle(r.wrapMessage(r.Music), matchCommandFunc(botName, "music"))
	bh.Handle(r.wrapMessage(r.Music), matchCommandFunc(botName, "program"))
	bh.Handle(r.wrapMessage(r.Search), matchCommandFunc(botName, "search"))
	bh.Handle(r.wrapMessage(r.Lyric), matchCommandFunc(botName, "lyric"))
	if r.Recognize != nil {
		bh.Handle(r.wrapMessage(r.Recognize), matchCommandFunc(botName, "recognize"))
	}
	bh.Handle(r.wrapMessage(r.About), matchCommandFunc(botName, "about"))
	bh.Handle(r.wrapMessage(r.Status), matchCommandFunc(botName, "status"))
	bh.Handle(r.wrapMessage(r.Queue), matchCommandFunc(botName, "queue"))
	bh.Handle(r.wrapMessage(r.Cancel), matchCommandFunc(botName, "cancel"))
	bh.Handle(r.wrapMessage(r.Settings), matchCommandFunc(botName, "settings"))
	if r.Favorites != nil {
		bh.Handle(r.wrapMessage(r.Favorites), matchCommandFunc(botName, "fav"))
		bh.Handle(r.wrapMessage(r.Favorites), matchCommandFunc(botName, "favorites"))
	}
	bh.Handle(r.wrapMessage(r.RmCache), matchCommandFunc(botName, "rmcache"))
	bh.Handle(r.wrapMessage(r.Reload), matchCommandFunc(botName, "reload"))
	for _, cmd := range r.AdminCommands {
		if strings.TrimSpace(cmd) == "" {
			continue
		}
		bh.Handle(r.wrapMessage(r.Admin), matchCommandFunc(botName, cmd))
	}
	bh.Handle(r.wrapCallback(r.Admin), func(ctx context.Context, update telego.Update) bool {
		if update.CallbackQuery == nil {
			return false
		}
		return strings.HasPrefix(strings.TrimSpace(update.CallbackQuery.Data), "admin ")
	})

	// "<keyword> @bot" in a chat the bot has joined: route by guest-mode keyword
	// classification (lyric / recognize / song-or-search). Registered before the
	// URL/keyword content routes so a mention is handled uniformly; non-slash
	// commands and plain keywords would otherwise fall through unmatched.
	if r.MentionRouter != nil {
		bh.Handle(r.wrapMessage(r.MentionRouter), func(ctx context.Context, update telego.Update) bool {
			if update.Message == nil || update.Message.Text == "" {
				return false
			}
			if isCommandMessage(update.Message) {
				return false
			}
			_, ok := r.MentionRouter.mentionsBot(update.Message)
			return ok
		})
	}

	if r.Recognize != nil {
		bh.Handle(r.wrapMessage(r.Recognize), func(ctx context.Context, update telego.Update) bool {
			// Songs picked from the bot's own inline results also arrive here as
			// audio messages; recognizing those would answer the bot itself.
			return update.Message != nil && update.Message.Chat.Type == "private" &&
				audioSourceOf(update.Message) != nil && !r.isOwnInlineMessage(update.Message)
		})
	}

	bh.Handle(r.wrapMessage(r.Playlist), func(ctx context.Context, update telego.Update) bool {
		if update.Message == nil || update.Message.Text == "" {
			return false
		}
		if isCommandMessage(update.Message) {
			return false
		}
		if update.Message.Voice != nil {
			return false
		}
		if r.PlatformManager == nil {
			return false
		}
		text := update.Message.Text
		baseText, _, _ := parseTrailingOptions(text, r.PlatformManager)
		if strings.TrimSpace(baseText) == "" {
			return false
		}
		resolvedText := resolveShortLinkText(ctx, r.PlatformManager, baseText)
		platformName, _, matched := matchPlaylistURL(ctx, r.PlatformManager, resolvedText)
		if !matched {
			return false
		}
		if update.Message.Chat.Type != "private" {
			return isAllowedGroupURLPlatform(platformName, resolvedText, r.PlatformManager)
		}
		return true
	})

	bh.Handle(r.wrapMessage(r.Artist), func(ctx context.Context, update telego.Update) bool {
		if update.Message == nil || update.Message.Text == "" {
			return false
		}
		if isCommandMessage(update.Message) {
			return false
		}
		if update.Message.Voice != nil {
			return false
		}
		if r.PlatformManager == nil {
			return false
		}
		text := update.Message.Text
		baseText, _, _ := parseTrailingOptions(text, r.PlatformManager)
		if strings.TrimSpace(baseText) == "" {
			return false
		}
		resolvedText := resolveShortLinkText(ctx, r.PlatformManager, baseText)
		platformName, _, matched := matchArtistURL(ctx, r.PlatformManager, resolvedText)
		if !matched {
			return false
		}
		if update.Message.Chat.Type != "private" {
			return isAllowedGroupURLPlatform(platformName, resolvedText, r.PlatformManager)
		}
		return true
	})

	bh.Handle(r.wrapMessage(r.Music), func(ctx context.Context, update telego.Update) bool {
		if update.Message == nil || update.Message.Text == "" {
			return false
		}
		if hasSearchPlatformSuffix(update.Message.Text, r.PlatformManager) {
			return false
		}
		if update.Message.Chat.Type != "private" {
			if r.PlatformManager == nil {
				return false
			}
			urls := extractURLs(update.Message.Text)
			if len(urls) == 0 {
				return false
			}
			for _, urlStr := range urls {
				resolvedURL := extractResolvedURL(ctx, r.PlatformManager, urlStr)
				if plat, _, matched := r.PlatformManager.MatchURL(resolvedURL); matched {
					return isAllowedGroupURLPlatform(plat, resolvedURL, r.PlatformManager)
				}
				if plat, _, matched := matchTextTrack(r.PlatformManager, resolvedURL); matched {
					return isAllowedGroupURLPlatform(plat, resolvedURL, r.PlatformManager)
				}
			}
			return false
		}
		baseText, _, _ := parseTrailingOptions(update.Message.Text, r.PlatformManager)
		if strings.TrimSpace(baseText) == "" {
			return false
		}
		if r.PlatformManager != nil {
			resolvedText := resolveShortLinkText(ctx, r.PlatformManager, baseText)
			if _, _, matched := r.PlatformManager.MatchURL(resolvedText); matched {
				return true
			}
			if _, _, matched := matchTextTrack(r.PlatformManager, resolvedText); matched {
				return true
			}
		}
		return false
	})

	bh.Handle(r.wrapMessage(r.Search), func(ctx context.Context, update telego.Update) bool {
		if update.Message == nil || update.Message.Text == "" || isCommandMessage(update.Message) {
			return false
		}
		if update.Message.Chat.Type != "private" {
			return false
		}
		if update.Message.Voice != nil {
			return false
		}
		text := update.Message.Text
		baseText, _, _ := parseTrailingOptions(text, r.PlatformManager)
		if strings.TrimSpace(baseText) == "" {
			return false
		}
		if r.PlatformManager != nil {
			resolvedText := resolveShortLinkText(ctx, r.PlatformManager, baseText)
			if _, _, matched := matchPlaylistURL(ctx, r.PlatformManager, resolvedText); matched {
				return false
			}
			if _, _, matched := matchArtistURL(ctx, r.PlatformManager, resolvedText); matched {
				return false
			}
			if _, _, matched := r.PlatformManager.MatchURL(resolvedText); matched {
				return false
			}
			if _, _, matched := matchTextTrack(r.PlatformManager, resolvedText); matched {
				return false
			}
		}
		if hasSearchPlatformSuffix(text, r.PlatformManager) {
			return true
		}
		return true
	})

	bh.Handle(r.wrapCallback(r.Callback), callbackPrefix("music"))
	bh.Handle(r.wrapCallback(r.SettingsCallback), callbackPrefix("settings"))
	bh.Handle(r.wrapCallback(r.SearchCallback), callbackPrefix("search"))
	bh.Handle(r.wrapCallback(r.PlaylistCallback), callbackPrefix("playlist"))
	bh.Handle(r.wrapCallback(r.InlineCollectionCallback), callbackPrefix("ipl"))
	if r.LyricCallback != nil {
		bh.Handle(r.wrapCallback(r.LyricCallback), callbackPrefix("lyric "))
	}
	if r.FavoriteCallback != nil {
		bh.Handle(r.wrapCallback(r.FavoriteCallback), func(ctx context.Context, update telego.Update) bool {
			if update.CallbackQuery == nil {
				return false
			}
			d := strings.TrimSpace(update.CallbackQuery.Data)
			return strings.HasPrefix(d, "fav ") || strings.HasPrefix(d, "favm ")
		})
	}
	if r.GuestSearchCallback != nil {
		bh.Handle(r.wrapCallback(r.GuestSearchCallback), callbackPrefix("guest "))
	}
	if r.DownloadQueueCallback != nil {
		bh.Handle(r.wrapCallback(r.DownloadQueueCallback), callbackPrefix("dlq "))
	}
	bh.Handle(r.wrapInline(r.Inline), func(ctx context.Context, update telego.Update) bool {
		return update.InlineQuery != nil
	})
	bh.Handle(r.wrapChosenInline(r.ChosenInline), func(ctx context.Context, update telego.Update) bool {
		return update.ChosenInlineResult != nil
	})

	if r.GuestMode != nil {
		bh.HandleGuestMessage(func(ctx *th.Context, message telego.Message) error {
			if r.GuestMode != nil {
				// Skip messages sent via the bot's own inline mode —
				// otherwise the inline song card triggers guest mode
				// again ("请输入歌曲名或链接"), creating a loop.
				if r.isOwnInlineMessage(&message) {
					return nil
				}
				update := &telego.Update{GuestMessage: &message}
				reqCtx := r.localize(ctx, update)
				bot := ctx.Bot()
				r.submitEvent(reqCtx, "guest_message", func(runCtx context.Context) {
					r.GuestMode.Handle(runCtx, bot, update)
				})
			}
			return nil
		})
	}
}

// isOwnInlineMessage reports whether message was sent via the bot's own inline
// mode. Such messages must not be processed as new user requests to prevent a
// self-referencing loop: user picks inline result → bot sends song card → bot
// sees its own card in the group → treats the card text as a new search query.
func (r *Router) isOwnInlineMessage(message *telego.Message) bool {
	if message == nil || message.ViaBot == nil {
		return false
	}
	botName := strings.TrimPrefix(strings.TrimSpace(r.BotName), "@")
	if botName == "" && r.MentionRouter != nil {
		botName = strings.TrimPrefix(strings.TrimSpace(r.MentionRouter.BotName), "@")
	}
	if botName == "" {
		return false
	}
	return strings.EqualFold(message.ViaBot.Username, botName)
}

func (r *Router) wrapMessage(handler MessageHandler) th.Handler {
	return func(ctx *th.Context, update telego.Update) error {
		if handler == nil {
			return nil
		}
		if r.isOwnInlineMessage(update.Message) {
			return nil
		}
		reqCtx := r.localize(ctx, &update)
		if r.Whitelist != nil && update.Message != nil {
			chatID := update.Message.Chat.ID
			var userID int64
			if update.Message.From != nil {
				userID = update.Message.From.ID
			}
			if !r.Whitelist.IsAllowed(chatID, userID) {
				if update.Message.Chat.Type == "group" || update.Message.Chat.Type == "supergroup" {
					if r.Logger != nil {
						r.Logger.Info("leave non-whitelisted chat", "chat_id", chatID, "chat_type", update.Message.Chat.Type)
					}
					if err := ctx.Bot().LeaveChat(ctx, &telego.LeaveChatParams{ChatID: telego.ChatID{ID: chatID}}); err != nil {
						if r.Logger != nil {
							r.Logger.Warn("leave chat failed", "chat_id", chatID, "error", err)
						}
					}
				}
				return nil
			}
		}
		bot := ctx.Bot()
		r.submitEvent(reqCtx, "message", func(runCtx context.Context) {
			runCtx, stop := startSilentLinkTyping(runCtx, bot, update.Message)
			defer stop()
			handler.Handle(runCtx, bot, &update)
		})
		return nil
	}
}

// wrapCommentButtons wraps the comment-thread button reposter. Unlike
// wrapMessage it deliberately skips the isOwnInlineMessage guard: the
// auto-forwarded channel copy may still carry ViaBot, which wrapMessage would
// treat as the bot's own inline card and drop. Whitelist and localization are
// preserved.
func (r *Router) wrapCommentButtons(handler MessageHandler) th.Handler {
	return func(ctx *th.Context, update telego.Update) error {
		if handler == nil {
			return nil
		}
		reqCtx := r.localize(ctx, &update)
		if r.Whitelist != nil && update.Message != nil {
			chatID := update.Message.Chat.ID
			var userID int64
			if update.Message.From != nil {
				userID = update.Message.From.ID
			}
			if !r.Whitelist.IsAllowed(chatID, userID) {
				return nil
			}
		}
		bot := ctx.Bot()
		r.submitEvent(reqCtx, "comment_buttons", func(runCtx context.Context) {
			handler.Handle(runCtx, bot, &update)
		})
		return nil
	}
}

func (r *Router) wrapInline(handler InlineHandler) th.Handler {
	return func(ctx *th.Context, update telego.Update) error {
		if handler == nil {
			return nil
		}
		reqCtx := r.localize(ctx, &update)
		if r.Whitelist != nil && update.InlineQuery != nil {
			userID := update.InlineQuery.From.ID
			if !r.Whitelist.IsAllowed(userID, userID) {
				return nil
			}
		}
		bot := ctx.Bot()
		r.submitEvent(reqCtx, "inline", func(runCtx context.Context) {
			handler.Handle(runCtx, bot, &update)
		})
		return nil
	}
}

func (r *Router) wrapCallback(handler CallbackHandler) th.Handler {
	return func(ctx *th.Context, update telego.Update) error {
		if handler == nil {
			return nil
		}
		reqCtx := r.localize(ctx, &update)
		bot := ctx.Bot()
		r.submitEvent(reqCtx, "callback", func(runCtx context.Context) {
			handler.Handle(runCtx, bot, &update)
		})
		return nil
	}
}

func (r *Router) wrapChosenInline(handler ChosenInlineHandler) th.Handler {
	return func(ctx *th.Context, update telego.Update) error {
		if handler == nil {
			return nil
		}
		reqCtx := r.localize(ctx, &update)
		if r.Whitelist != nil && update.ChosenInlineResult != nil {
			userID := update.ChosenInlineResult.From.ID
			if !r.Whitelist.IsAllowed(userID, userID) {
				return nil
			}
		}
		bot := ctx.Bot()
		r.submitEvent(reqCtx, "chosen_inline", func(runCtx context.Context) {
			handler.Handle(runCtx, bot, &update)
		})
		return nil
	}
}

func (r *Router) submitEvent(ctx context.Context, kind string, fn func(context.Context)) {
	if fn == nil {
		return
	}
	runCtx := detachContext(ctx)
	if runCtx == nil {
		runCtx = context.Background()
	}
	if r.Pool == nil {
		fn(runCtx)
		return
	}
	if err := r.Pool.Submit(func() {
		fn(runCtx)
	}); err != nil {
		if r.Logger != nil {
			r.Logger.Error("failed to enqueue telegram event", "kind", kind, "error", err)
		}
	}
}

func callbackPrefix(prefix string) th.Predicate {
	return func(ctx context.Context, update telego.Update) bool {
		if update.CallbackQuery == nil {
			return false
		}
		return strings.HasPrefix(update.CallbackQuery.Data, prefix)
	}
}

func isCommandMessage(message *telego.Message) bool {
	if message == nil || message.Entities == nil || message.Text == "" {
		return false
	}
	if len(message.Entities) == 0 {
		return false
	}
	entity := message.Entities[0]
	if entity.Type != "bot_command" || entity.Offset != 0 {
		return false
	}
	return true
}

func matchCommandFunc(botName, cmd string) th.Predicate {
	return func(ctx context.Context, update telego.Update) bool {
		if update.Message == nil || update.Message.Text == "" {
			return false
		}
		messageText := update.Message.Text
		if !strings.HasPrefix(messageText, "/") {
			return false
		}
		parts := strings.SplitN(messageText, " ", 2)
		command := strings.TrimPrefix(parts[0], "/")
		if command == "" {
			return false
		}
		if strings.Contains(command, "@") {
			seg := strings.SplitN(command, "@", 2)
			command = seg[0]
			if len(seg) > 1 && seg[1] != "" && botName != "" && seg[1] != botName {
				return false
			}
		}
		return command == cmd
	}
}

func hasSearchPlatformSuffix(text string, manager platform.Manager) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	keyword := strings.TrimSpace(text)
	if strings.HasPrefix(keyword, "/") {
		keyword = commandArguments(keyword)
	}
	if strings.TrimSpace(keyword) == "" {
		return false
	}
	baseText, platformName, _ := parseTrailingOptions(keyword, manager)
	if strings.TrimSpace(platformName) == "" {
		return false
	}
	if len(extractURLs(baseText)) > 0 {
		return false
	}
	parts := strings.Fields(strings.TrimSpace(baseText))
	if len(parts) == 1 && isLikelyIDToken(parts[0]) {
		return false
	}
	return true
}

func isAllowedGroupURLPlatform(platformName, rawURL string, manager platform.Manager) bool {
	if manager == nil {
		return false
	}
	meta, _ := manager.Meta(platformName)
	if !meta.AllowGroupURL {
		return false
	}
	if len(meta.GroupURLHosts) == 0 {
		return true
	}
	host := normalizeGroupURLHost(rawURL)
	if host == "" {
		return false
	}
	for _, allowed := range meta.GroupURLHosts {
		allowedHost := normalizeGroupURLHost(allowed)
		if allowedHost == "" {
			continue
		}
		if host == allowedHost || strings.HasSuffix(host, "."+allowedHost) {
			return true
		}
	}
	return false
}

func normalizeGroupURLHost(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if candidate := extractFirstURL(rawURL); candidate != "" {
		rawURL = candidate
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimPrefix(host, "m.")
	return host
}
