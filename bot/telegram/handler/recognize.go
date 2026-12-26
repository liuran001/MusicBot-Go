package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	logpkg "github.com/liuran001/MusicBot-Go/bot/logger"
	"github.com/liuran001/MusicBot-Go/bot/recognize"
	"github.com/liuran001/MusicBot-Go/bot/telegram"
	"github.com/mymmrac/telego"
)

// maxRecognizeFileSize is the largest file the Bot API lets a bot download.
const maxRecognizeFileSize = 20 * 1024 * 1024

// recognizeSlots bounds how many uploads are held in memory at once.
var recognizeSlots = make(chan struct{}, 2)

// recognizeExtensions lists file names treated as audio when a document comes
// without an audio MIME type.
var recognizeExtensions = map[string]bool{
	".aac": true, ".aif": true, ".aiff": true, ".ape": true, ".flac": true,
	".m4a": true, ".mka": true, ".mp3": true, ".oga": true, ".ogg": true,
	".opus": true, ".wav": true, ".wma": true,
}

// recognizeSource is a message carrying audio that can be recognized.
type recognizeSource struct {
	message *telego.Message
	fileID  string
	size    int64
}

// audioSourceOf returns the audio attached to message: a voice note, a music
// message, or a document that is an audio file. It returns nil without one.
func audioSourceOf(message *telego.Message) *recognizeSource {
	switch {
	case message == nil:
		return nil
	case message.Voice != nil:
		return &recognizeSource{message, message.Voice.FileID, message.Voice.FileSize}
	case message.Audio != nil:
		return &recognizeSource{message, message.Audio.FileID, message.Audio.FileSize}
	case message.Document != nil && isAudioDocument(message.Document):
		return &recognizeSource{message, message.Document.FileID, message.Document.FileSize}
	}
	return nil
}

func isAudioDocument(doc *telego.Document) bool {
	mimeType := strings.ToLower(strings.TrimSpace(doc.MimeType))
	return strings.HasPrefix(mimeType, "audio/") || mimeType == "application/ogg" ||
		recognizeExtensions[strings.ToLower(filepath.Ext(doc.FileName))]
}

// findRecognizeSource picks the audio a recognition request refers to: the
// message's own attachment, or else that of the message it replies to.
func findRecognizeSource(message *telego.Message) *recognizeSource {
	if source := audioSourceOf(message); source != nil {
		return source
	}
	if message == nil {
		return nil
	}
	return audioSourceOf(message.ReplyToMessage)
}

// bareReplyWantsRecognition reports whether "@bot" without any text, sent as a
// reply, asks for recognition. Music and files that carry a link or caption,
// such as songs sent by the bot, are handled through that text instead.
func bareReplyWantsRecognition(reply *telego.Message) bool {
	if audioSourceOf(reply) == nil {
		return false
	}
	return reply.Voice != nil || strings.TrimSpace(repliedMessageQuery(reply)) == ""
}

// recognizeAudio downloads the source and identifies it. On failure it returns
// the text key describing the problem to the user.
func recognizeAudio(ctx context.Context, b *telego.Bot, service recognize.Service, source *recognizeSource, onDownloaded func()) (*recognize.Result, string, error) {
	if source.size > maxRecognizeFileSize {
		return nil, "guest_voice_too_large", nil
	}
	select {
	case recognizeSlots <- struct{}{}:
		defer func() { <-recognizeSlots }()
	case <-ctx.Done():
		return nil, "guest_recognize_failed_retry", ctx.Err()
	}

	fileInfo, err := b.GetFile(ctx, &telego.GetFileParams{FileID: source.fileID})
	if err != nil {
		return nil, "guest_get_voice_failed", fmt.Errorf("get file: %w", err)
	}
	if fileInfo == nil || fileInfo.FilePath == "" {
		return nil, "guest_get_voice_failed", errors.New("get file: empty file path")
	}
	if fileInfo.FileSize > maxRecognizeFileSize {
		return nil, "guest_voice_too_large", nil
	}
	audioData, err := downloadTelegramFile(ctx, b, fileInfo.FilePath)
	if err != nil {
		return nil, "guest_download_voice_failed", fmt.Errorf("download file: %w", err)
	}
	if onDownloaded != nil {
		onDownloaded()
	}

	result, err := service.Recognize(ctx, audioData)
	switch {
	case errors.Is(err, recognize.ErrNoMatch):
		return nil, "guest_recognize_failed_short", nil
	case err != nil:
		return nil, "guest_recognize_failed_retry", fmt.Errorf("recognize %d bytes: %w", len(audioData), err)
	case result == nil || strings.TrimSpace(result.TrackID) == "" || strings.TrimSpace(result.Platform) == "":
		return nil, "guest_recognize_failed_short", nil
	}
	return result, "", nil
}

// RecognizeHandler identifies songs in voice notes, music and audio files.
type RecognizeHandler struct {
	CacheDir         string
	Music            *MusicHandler
	RateLimiter      *telegram.RateLimiter
	ResourceLimiter  *ResourceRateLimiter
	RecognizeService recognize.Service
	Logger           *logpkg.Logger
	DownloadBot      *telego.Bot
}

func (h *RecognizeHandler) Handle(ctx context.Context, b *telego.Bot, update *telego.Update) {
	if update == nil || update.Message == nil {
		return
	}
	message := update.Message
	chatID := message.Chat.ID
	replyID := message.MessageID
	source := findRecognizeSource(message)
	if source == nil {
		sendText(ctx, b, chatID, replyID, tr(ctx, "guest_reply_voice_note"))
		return
	}
	replyID = source.message.MessageID

	if h.CacheDir == "" {
		h.CacheDir = "./cache"
	}
	ensureDir(h.CacheDir)

	// Recognition is the single most expensive op (Telegram file download +
	// decode + external fingerprint API, then a chained download), so
	// throttle it before any of that work begins. Platform is unknown until after
	// recognition, so this keys on user + global only.
	var recognizeUserID int64
	if message.From != nil {
		recognizeUserID = message.From.ID
	}
	if !h.ResourceLimiter.AllowFor(ActionRecognize, recognizeUserID, chatID, "") {
		sendText(ctx, b, chatID, replyID, tr(ctx, "err_rate_limited"))
		return
	}

	fileBot := b
	if h.DownloadBot != nil {
		fileBot = h.DownloadBot
	}
	if h.RecognizeService == nil {
		sendText(ctx, b, chatID, replyID, tr(ctx, "guest_recognize_service_unavailable_admin"))
		return
	}

	result, failure, err := recognizeAudio(ctx, fileBot, h.RecognizeService, source, nil)
	if err != nil && h.Logger != nil {
		h.Logger.Warn("song recognition failed", "error", err)
	}
	if failure != "" {
		sendText(ctx, b, chatID, replyID, tr(ctx, failure))
		return
	}

	if h.Logger != nil {
		h.Logger.Debug("recognition result", "platform", result.Platform, "track_id", result.TrackID)
	}

	if result.URL != "" {
		params := &telego.SendMessageParams{
			ChatID:          telego.ChatID{ID: chatID},
			Text:            result.URL,
			ReplyParameters: &telego.ReplyParameters{MessageID: replyID},
		}
		if h.RateLimiter != nil {
			_, _ = telegram.SendMessageWithRetry(ctx, h.RateLimiter, b, params)
		} else {
			_, _ = b.SendMessage(ctx, params)
		}
	}

	if h.Music != nil {
		// Reply to the audio, but act for whoever asked: the audio may have been
		// posted by someone else or by the bot itself.
		target := *source.message
		target.From = message.From
		h.Music.dispatch(ctx, b, &target, result.Platform, result.TrackID, "")
	}
}

func sendText(ctx context.Context, b *telego.Bot, chatID int64, replyID int, text string) {
	if b == nil {
		return
	}
	params := &telego.SendMessageParams{
		ChatID:          telego.ChatID{ID: chatID},
		Text:            text,
		ReplyParameters: &telego.ReplyParameters{MessageID: replyID},
	}
	_, _ = b.SendMessage(ctx, params)
}

func downloadTelegramFile(ctx context.Context, b *telego.Bot, filePath string) ([]byte, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil, fmt.Errorf("empty file path")
	}
	if filepath.IsAbs(filePath) {
		if data, err := os.ReadFile(filePath); err == nil {
			return data, nil
		}
	}
	if b == nil {
		return nil, fmt.Errorf("bot client is nil")
	}
	fileURLs := make([]string, 0, 3)
	fileURLs = append(fileURLs, b.FileDownloadURL(filePath))
	trimmed := strings.TrimLeft(filePath, "/")
	if trimmed != filePath {
		fileURLs = append(fileURLs, b.FileDownloadURL(trimmed))
	}
	if token := b.Token(); token != "" {
		needle := token + "/"
		if idx := strings.Index(filePath, needle); idx >= 0 {
			relative := strings.TrimLeft(filePath[idx+len(needle):], "/")
			if relative != "" {
				fileURLs = append(fileURLs, b.FileDownloadURL(relative))
			}
		}
		for _, urlStr := range append([]string(nil), fileURLs...) {
			noTokenURL := strings.Replace(urlStr, "/file/bot"+token+"/", "/file/", 1)
			if noTokenURL != urlStr {
				fileURLs = append(fileURLs, noTokenURL)
			}
		}
	}
	client := &http.Client{Timeout: 30 * time.Second}
	var lastErr error
	for _, fileURL := range fileURLs {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("unexpected status: %s", resp.Status)
			_ = resp.Body.Close()
			continue
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		return data, nil
	}
	if lastErr == nil {
		lastErr = errors.New("download failed")
	}
	return nil, lastErr
}
