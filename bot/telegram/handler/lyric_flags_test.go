package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/mymmrac/telego"
)

type translatedLyricPlatform struct{ *stubPlatform }

func (p *translatedLyricPlatform) GetLyrics(context.Context, string) (*platform.Lyrics, error) {
	return &platform.Lyrics{
		Plain:       "[00:01.00]ありがとう",
		Translation: "[00:01.00]谢谢",
		Roma:        "[00:01.00]arigatou",
	}, nil
}

// newLyricUploadBot records the bodies of document uploads.
func newLyricUploadBot(t *testing.T) (*telego.Bot, func() string) {
	t.Helper()
	var mu sync.Mutex
	var uploads strings.Builder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sendDocument") {
			mu.Lock()
			uploads.Write(body)
			mu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") || strings.HasSuffix(r.URL.Path, "/deleteMessage") {
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":7,"date":1,"chat":{"id":1,"type":"private"},"document":{"file_id":"f","file_unique_id":"u"}}}`)
	}))
	t.Cleanup(server.Close)
	b, err := telego.NewBot("123456:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghi", telego.WithAPIServer(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	return b, func() string { mu.Lock(); defer mu.Unlock(); return uploads.String() }
}

// newLyricFlagsRepo saves opposite choices for the user and the group, so a
// lookup in the wrong scope is caught too.
func newLyricFlagsRepo() *stubSongRepository {
	on, off := true, false
	repo := newStubRepo()
	repo.userSettings[scopeTestUserID] = &botpkg.UserSettings{
		UserID: scopeTestUserID, DefaultLyricFormat: "lrc",
		DefaultLyricIncludeTranslation: &on, DefaultLyricIncludeRoma: &off,
	}
	repo.groupSettings[scopeTestGroupID] = &botpkg.GroupSettings{
		ChatID: scopeTestGroupID, DefaultLyricFormat: "lrc",
		DefaultLyricIncludeTranslation: &off, DefaultLyricIncludeRoma: &on,
	}
	return repo
}

// TestLyricEntryPointsHonourSavedTranslation is the regression test for issue
// #6: only /lyric applied the saved translation/roma switches, so lyrics opened
// from search results or a song's lyric button came without translation.
func TestLyricEntryPointsHonourSavedTranslation(t *testing.T) {
	manager := newStubManager()
	manager.Register(&translatedLyricPlatform{newStubPlatform("qqmusic")})
	privateChat := telego.Chat{ID: scopeTestUserID, Type: telego.ChatTypePrivate}
	groupChat := telego.Chat{ID: scopeTestGroupID, Type: telego.ChatTypeSupergroup}

	callback := func(query telego.CallbackQuery) func(*telego.Bot, *stubSongRepository) {
		return func(b *telego.Bot, repo *stubSongRepository) {
			h := &LyricCallbackHandler{PlatformManager: manager, Repo: repo, InlineUploadChatID: 1, UploadBot: b}
			query.ID = "q"
			query.From = telego.User{ID: scopeTestUserID}
			query.Data = "lyric qqmusic track1 high 4242"
			h.Handle(zhCtx(), b, &telego.Update{CallbackQuery: &query})
		}
	}
	search := func(chat telego.Chat) func(*telego.Bot, *stubSongRepository) {
		return func(b *telego.Bot, repo *stubSongRepository) {
			h := &LyricHandler{PlatformManager: manager, Repo: repo}
			h.SendTrackLyrics(zhCtx(), b, chat.Type, chat.ID, 1, "qqmusic", "track1", scopeTestUserID)
		}
	}

	for _, tc := range []struct {
		name            string
		run             func(*telego.Bot, *stubSongRepository)
		wantTranslation bool
	}{
		{"direct request in private chat", search(privateChat), true},
		{"direct request in group", search(groupChat), false},
		{"button in private chat", callback(telego.CallbackQuery{Message: &telego.Message{MessageID: 5, Date: 1, Chat: privateChat}}), true},
		{"button in group", callback(telego.CallbackQuery{Message: &telego.Message{MessageID: 5, Date: 1, Chat: groupChat}}), false},
		{"button on inline message", callback(telego.CallbackQuery{InlineMessageID: "inline"}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, uploads := newLyricUploadBot(t)
			tc.run(b, newLyricFlagsRepo())
			got := uploads()
			if !strings.Contains(got, "[00:01.00]ありがとう") {
				t.Fatalf("no lyric document uploaded: %q", got)
			}
			if has := strings.Contains(got, "[00:01.00]谢谢"); has != tc.wantTranslation {
				t.Errorf("translation in document = %v, want %v", has, tc.wantTranslation)
			}
			if has := strings.Contains(got, "[00:01.00]arigatou"); has == tc.wantTranslation {
				t.Errorf("roma in document = %v, want %v", has, !tc.wantTranslation)
			}
		})
	}
}

func TestResolveDefaultLyricFlagsFallsBackToFormatDefault(t *testing.T) {
	h := &LyricHandler{Repo: newStubRepo()}
	scope := privateLyricScope(scopeTestUserID)
	for format, want := range map[string]bool{"lrc": false, "ttml": true} {
		if trans, roma := h.resolveDefaultLyricFlags(context.Background(), scope, format); trans != want || roma {
			t.Errorf("%s defaults = %v/%v, want %v/false", format, trans, roma, want)
		}
	}
}
