package handler

import (
	"context"
	"strings"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/telegram"
	"github.com/mymmrac/telego"
)

// RmCacheHandler handles /rmcache command.
type RmCacheHandler struct {
	Repo            botpkg.SongRepository
	PlatformManager platform.Manager
	RateLimiter     *telegram.RateLimiter
	AdminIDs        *AdminSet
}

func (h *RmCacheHandler) Handle(ctx context.Context, b *telego.Bot, update *telego.Update) {
	if update == nil || update.Message == nil || h.Repo == nil {
		return
	}
	message := update.Message
	if message.From == nil || !isBotAdmin(h.AdminIDs, message.From.ID) {
		return
	}
	args := strings.TrimSpace(commandArguments(message.Text))
	reply := func(key string, values ...map[string]any) {
		replyText(ctx, h.RateLimiter, b, message, tr(ctx, key, values...))
	}
	if args == "" {
		reply("input_id_or_keyword")
		return
	}
	if strings.EqualFold(args, "all") {
		if err := h.Repo.DeleteAll(ctx); err != nil {
			reply("adm_rmcache_failed")
			return
		}
		reply("adm_rmcache_all_done")
		return
	}
	if h.PlatformManager == nil {
		reply("adm_rmcache_invalid")
		return
	}
	removeTrack := func(platformName, trackID string) {
		if err := h.Repo.DeleteAllQualitiesByPlatformTrackID(ctx, platformName, trackID); err != nil {
			reply("adm_rmcache_failed")
			return
		}
		reply("adm_rmcache_track_done", map[string]any{"Platform": platformName, "TrackID": trackID})
	}

	if parts := strings.Fields(args); len(parts) >= 2 {
		platformName := parts[0]
		target := strings.Join(parts[1:], " ")
		if resolved, ok := h.PlatformManager.ResolveAlias(platformName); ok {
			platformName = resolved
		}
		if plat := h.PlatformManager.Get(platformName); plat != nil {
			if strings.EqualFold(target, "all") {
				if err := h.Repo.DeleteAllByPlatform(ctx, platformName); err != nil {
					reply("adm_rmcache_failed")
					return
				}
				reply("adm_rmcache_platform_all_done", map[string]any{"Platform": platformName})
				return
			}

			resolvedTarget := resolveShortLinkText(ctx, h.PlatformManager, target)
			trackID := resolvedTarget
			if matcher, ok := plat.(platform.URLMatcher); ok {
				if matchedTrackID, matched := matcher.MatchURL(resolvedTarget); matched {
					trackID = matchedTrackID
				}
			}
			if platformFromURL, matchedTrackID, matched := h.PlatformManager.MatchURL(resolvedTarget); matched && platformFromURL == platformName {
				trackID = matchedTrackID
			}
			if trackID = strings.TrimSpace(trackID); trackID == "" {
				reply("adm_rmcache_invalid")
				return
			}
			removeTrack(platformName, trackID)
			return
		}
	}

	resolvedArgs := resolveShortLinkText(ctx, h.PlatformManager, args)
	platformName, trackID, matched := h.PlatformManager.MatchText(resolvedArgs)
	if !matched {
		platformName, trackID, matched = h.PlatformManager.MatchURL(resolvedArgs)
	}
	if !matched {
		reply("adm_rmcache_invalid")
		return
	}
	removeTrack(platformName, trackID)
}
