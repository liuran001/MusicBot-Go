package handler

import (
	"context"

	"github.com/liuran001/MusicBot-Go/bot/telegram"
	"github.com/mymmrac/telego"
)

// replyText answers message with a plain text. Failures are logged by the
// rate limiter.
func replyText(ctx context.Context, rl *telegram.RateLimiter, b *telego.Bot, message *telego.Message, text string) {
	_, _ = telegram.SendMessageWithRetry(ctx, rl, b, &telego.SendMessageParams{
		ChatID:          telego.ChatID{ID: message.Chat.ID},
		Text:            text,
		ReplyParameters: &telego.ReplyParameters{MessageID: message.MessageID},
	})
}

// editText replaces the text of a message the bot sent.
func editText(ctx context.Context, rl *telegram.RateLimiter, b *telego.Bot, message *telego.Message, text string) {
	_, _ = telegram.EditMessageTextWithRetry(ctx, rl, b, &telego.EditMessageTextParams{
		ChatID:    telego.ChatID{ID: message.Chat.ID},
		MessageID: message.MessageID,
		Text:      text,
	})
}
