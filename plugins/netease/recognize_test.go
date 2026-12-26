package netease

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liuran001/MusicBot-Go/bot/recognize"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubRecognizer answers every match request with body and stores the last
// submitted form in the returned pointer.
func stubRecognizer(t *testing.T, body string) (*Recognizer, *url.Values) {
	t.Helper()
	form := &url.Values{}
	r := NewRecognizer()
	r.client.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if *form, err = url.ParseQuery(string(raw)); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	return r, form
}

func readTestAudio(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const matchBody = `{"code":200,"data":{"result":[{"song":{"id":458697809,"name":"a"}},{"song":{"id":2}}]}}`

// TestRecognizeWithoutFFmpeg runs with an empty PATH to prove that the formats
// Telegram normally delivers need no external program. The 3-second voice note
// also covers clips the former fixed 4s+6s window rejected as too short.
func TestRecognizeWithoutFFmpeg(t *testing.T) {
	t.Setenv("PATH", "")
	for _, tc := range []struct{ file, duration string }{
		{"recognize_voice.ogg", "3"},
		{"recognize_tone.mp3", "12"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			r, form := stubRecognizer(t, matchBody)
			got, err := r.Recognize(context.Background(), readTestAudio(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got.Platform != "netease" || got.TrackID != "458697809" || got.URL != "https://music.163.com/song/458697809" {
				t.Errorf("unexpected result: %+v", got)
			}
			if d := form.Get("duration"); d != tc.duration {
				t.Errorf("duration = %q, want %q", d, tc.duration)
			}
			if form.Get("rawdata") == "" {
				t.Error("no fingerprint submitted")
			}
		})
	}
}

func TestRecognizeFallsBackToFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	// ADTS AAC is not covered by the native decoders.
	aac, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=60",
		"-c:a", "aac", "-f", "adts", "pipe:1").Output()
	if err != nil {
		t.Skipf("cannot synthesise test audio: %v", err)
	}
	if _, err := decodeNative(aac, 0); err == nil {
		t.Fatal("native decoder unexpectedly accepted AAC")
	}

	audio, err := decodeAudio(context.Background(), aac, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The decode must stay bounded instead of covering the whole upload.
	if n := len(audio.PCM); n < 16*recognizeFallbackRate || n > (recognizeDecodeSeconds+1)*recognizeFallbackRate {
		t.Errorf("decoded %d samples, want about %d seconds", n, recognizeDecodeSeconds)
	}
	r, form := stubRecognizer(t, matchBody)
	if _, err := r.Recognize(context.Background(), aac); err != nil {
		t.Fatal(err)
	}
	if d := form.Get("duration"); d != "15" {
		t.Errorf("duration = %q, want 15", d)
	}
}

func TestRecognizeRejectsUnmatchedResponses(t *testing.T) {
	voice := readTestAudio(t, "recognize_voice.ogg")
	for name, body := range map[string]string{
		"error code": `{"code":400,"message":"bad request"}`,
		"not json":   `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := stubRecognizer(t, body)
			got, err := r.Recognize(context.Background(), voice)
			if err == nil || errors.Is(err, recognize.ErrNoMatch) {
				t.Fatalf("got %+v, %v; want a service error", got, err)
			}
		})
	}
	for name, body := range map[string]string{
		"null data":    `{"code":200,"data":null}`,
		"null result":  `{"code":200,"data":{"result":null}}`,
		"empty result": `{"code":200,"data":{"result":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := stubRecognizer(t, body)
			if got, err := r.Recognize(context.Background(), voice); !errors.Is(err, recognize.ErrNoMatch) {
				t.Fatalf("got %+v, %v; want ErrNoMatch", got, err)
			}
		})
	}
}

// TestRecognizeRetriesLaterInTrack covers full tracks whose opening does not
// match, for both decoders.
func TestRecognizeRetriesLaterInTrack(t *testing.T) {
	for _, format := range []struct{ name, codec, muxer string }{
		{"native", "libmp3lame", "mp3"},
		{"ffmpeg", "flac", "flac"},
	} {
		t.Run(format.name, func(t *testing.T) {
			for _, tc := range []struct {
				seconds  string
				requests int
			}{{"20", 1}, {"40", 2}} {
				data := synthesize(t, tc.seconds, "-c:a", format.codec, "-f", format.muxer, "pipe:1")
				requests := 0
				r := NewRecognizer()
				r.client.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					body := `{"code":200,"data":{"result":null}}`
					if requests == 2 {
						body = matchBody
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				})
				_, err := r.Recognize(context.Background(), data)
				if requests != tc.requests || (err == nil) != (tc.requests == 2) {
					t.Errorf("%ss track: %d requests, error %v; want %d requests", tc.seconds, requests, err, tc.requests)
				}
			}
		})
	}
}

// TestRecognizeMusicFormats covers files sent as music or documents, including
// an M4A whose index follows the audio, which cannot be decoded from a pipe.
func TestRecognizeMusicFormats(t *testing.T) {
	for name, args := range map[string][]string{
		"track.flac": {"-c:a", "flac"},
		"track.wav":  {"-c:a", "pcm_s24le"},
		"track.m4a":  {"-c:a", "aac"},
		"alac.m4a":   {"-c:a", "alac"},
		"track.aiff": {"-c:a", "pcm_s16be"},
		"track.wma":  {"-c:a", "wmav2"},
		"vorbis.ogg": {"-c:a", "libvorbis"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			synthesize(t, "5", append(args, path)...)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			r, form := stubRecognizer(t, matchBody)
			if _, err := r.Recognize(context.Background(), data); err != nil {
				t.Fatal(err)
			}
			if form.Get("rawdata") == "" {
				t.Error("no fingerprint submitted")
			}
		})
	}
}

func TestRecognizeRefusesPlaylists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.wav")
	synthesize(t, "5", path)
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\n" + filepath.ToSlash(path) + "\n#EXT-X-ENDLIST\n"
	if _, err := decodeFFmpeg(context.Background(), []byte(playlist), 0); err == nil {
		t.Fatal("a playlist upload must not open other files")
	}
}

// synthesize renders a tone of the given length with extra ffmpeg output
// arguments and returns what ffmpeg wrote to stdout.
func synthesize(t *testing.T, seconds string, output ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	args := append([]string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + seconds}, output...)
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		t.Skipf("cannot synthesise test audio: %v", err)
	}
	return out
}

// TestRecognizeRejectsMalformedAudio feeds damaged uploads through the native
// decoders; they must produce an error or a result, never a panic.
func TestRecognizeRejectsMalformedAudio(t *testing.T) {
	t.Setenv("PATH", "")
	r, _ := stubRecognizer(t, matchBody)
	for name, data := range map[string][]byte{
		"empty":   nil,
		"unknown": []byte("not audio at all"),
		"ogg":     []byte("OggS"),
		"id3":     []byte("ID3"),
	} {
		if _, err := r.Recognize(context.Background(), data); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}

	voice := readTestAudio(t, "recognize_voice.ogg")
	for i := 0; i < len(voice); i += 37 {
		damaged := append([]byte(nil), voice...)
		damaged[i] ^= 0xff
		_, _ = r.Recognize(context.Background(), damaged)
	}
}

// TestNativeDecoderRejectsForgedHeaders covers headers whose size fields would
// make the native decoders allocate gigabytes, which cannot be recovered from.
func TestNativeDecoderRejectsForgedHeaders(t *testing.T) {
	voice := readTestAudio(t, "recognize_voice.ogg")
	if err := checkNativeInput(voice); err != nil {
		t.Fatalf("valid voice note rejected: %v", err)
	}
	tags := bytes.Index(voice, []byte("OpusTags"))
	if tags < 0 {
		t.Fatal("fixture has no OpusTags packet")
	}
	vendor := int(binary.LittleEndian.Uint32(voice[tags+8:]))
	forged := bytes.Clone(voice)
	binary.LittleEndian.PutUint32(forged[tags+12+vendor:], 0xffffffff)
	// Checksums are recomputed by an attacker, so the check must not rely on them.
	fixOggChecksum(forged, bytes.LastIndex(forged[:tags], []byte("OggS")))

	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"opus comment count": {forged, "comment count"},
		"id3 size":           {[]byte("ID3\x03\x00\x00\xff\xff\xff\xff\xff\xfb"), "ID3 tag"},
		"wav":                {[]byte("RIFF\x00\x00\x00\x00WAVEfmt "), "no native decoder"},
		"flac":               {[]byte("fLaC\x00\x00\x00\x22"), "no native decoder"},
		"vorbis":             {[]byte("OggS\x00\x02\x01vorbis"), "not opus"},
	} {
		if _, err := decodeNative(tc.data, 0); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

// fixOggChecksum recomputes the CRC of the Ogg page starting at offset.
func fixOggChecksum(data []byte, offset int) {
	page := data[offset:]
	size := 27 + int(page[26])
	for _, n := range page[27:size] {
		size += int(n)
	}
	clear(page[22:26])
	var crc uint32
	for _, b := range page[:size] {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(page[22:], crc)
}
