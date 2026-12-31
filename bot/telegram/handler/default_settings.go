package handler

import (
	"context"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/util"
	"github.com/mymmrac/telego"
)

const (
	builtinDefaultPlatform = "netease"
	builtinDefaultQuality  = "hires"
)

// storedDefaults returns the platform and quality saved for the group, or for
// the user when groupID is 0. Both are blank when nothing is saved.
func storedDefaults(ctx context.Context, repo botpkg.SongRepository, groupID, userID int64) (platformName, quality string) {
	if repo == nil {
		return "", ""
	}
	if groupID != 0 {
		if settings, err := repo.GetGroupSettings(ctx, groupID); err == nil && settings != nil {
			return settings.DefaultPlatform, settings.DefaultQuality
		}
		return "", ""
	}
	if userID != 0 {
		if settings, err := repo.GetUserSettings(ctx, userID); err == nil && settings != nil {
			return settings.DefaultPlatform, settings.DefaultQuality
		}
	}
	return "", ""
}

// messageGroupID is the chat whose settings apply to the message, or 0 in a
// private chat, where the user's own settings apply.
func messageGroupID(message *telego.Message) int64 {
	if message == nil || message.Chat.Type == "private" {
		return 0
	}
	return message.Chat.ID
}

func messageUserID(message *telego.Message) int64 {
	if message == nil || message.From == nil {
		return 0
	}
	return message.From.ID
}

// defaultPlatformFor is the platform to search when the message names none.
func defaultPlatformFor(ctx context.Context, repo botpkg.SongRepository, message *telego.Message, configured string) string {
	stored, _ := storedDefaults(ctx, repo, messageGroupID(message), messageUserID(message))
	return util.FirstNonEmpty(stored, configured, builtinDefaultPlatform)
}
