package handler

import (
	"testing"

	"github.com/mymmrac/telego"
)

func TestAudioSourceOf(t *testing.T) {
	document := func(name, mimeType string) *telego.Message {
		return &telego.Message{Document: &telego.Document{FileID: "file", FileName: name, MimeType: mimeType, FileSize: 7}}
	}
	for _, tc := range []struct {
		name    string
		message *telego.Message
		want    bool
	}{
		{"nil", nil, false},
		{"text", &telego.Message{Text: "hi"}, false},
		{"voice", &telego.Message{Voice: &telego.Voice{FileID: "file", FileSize: 7}}, true},
		{"music", &telego.Message{Audio: &telego.Audio{FileID: "file", FileSize: 7}}, true},
		{"audio mime", document("", "audio/x-flac"), true},
		{"ogg mime", document("a", "application/ogg"), true},
		{"extension only", document("Song.FLAC", "application/octet-stream"), true},
		{"pdf", document("a.pdf", "application/pdf"), false},
		{"lyrics", document("song.lrc", "text/plain"), false},
	} {
		got := audioSourceOf(tc.message)
		if (got != nil) != tc.want {
			t.Errorf("%s: source = %v, want found = %v", tc.name, got, tc.want)
		}
		if got != nil && (got.fileID != "file" || got.size != 7 || got.message != tc.message) {
			t.Errorf("%s: unexpected source %+v", tc.name, got)
		}
	}
}

func TestFindRecognizeSource(t *testing.T) {
	reply := &telego.Message{MessageID: 1, Audio: &telego.Audio{FileID: "reply"}}
	if got := findRecognizeSource(&telego.Message{Text: "/recognize", ReplyToMessage: reply}); got == nil || got.fileID != "reply" {
		t.Errorf("command reply: got %+v", got)
	}
	own := &telego.Message{Voice: &telego.Voice{FileID: "own"}, ReplyToMessage: reply}
	if got := findRecognizeSource(own); got == nil || got.fileID != "own" {
		t.Errorf("own attachment must win: got %+v", got)
	}
	if got := findRecognizeSource(&telego.Message{Text: "/recognize"}); got != nil {
		t.Errorf("no audio: got %+v", got)
	}
}

func TestBareReplyWantsRecognition(t *testing.T) {
	voice := &telego.Voice{FileID: "f"}
	audio := &telego.Audio{FileID: "f"}
	for _, tc := range []struct {
		name  string
		reply *telego.Message
		want  bool
	}{
		{"no reply", nil, false},
		{"text", &telego.Message{Text: "晴天"}, false},
		{"voice", &telego.Message{Voice: voice}, true},
		{"voice with caption", &telego.Message{Voice: voice, Caption: "?"}, true},
		{"music", &telego.Message{Audio: audio}, true},
		// Songs sent by the bot link to their track, which is more exact.
		{"music with caption", &telego.Message{Audio: audio, Caption: "晴天"}, false},
	} {
		if got := bareReplyWantsRecognition(tc.reply); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
