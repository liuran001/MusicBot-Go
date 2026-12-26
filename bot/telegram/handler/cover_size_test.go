package handler

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	botpkg "github.com/liuran001/MusicBot-Go/bot"
	"github.com/liuran001/MusicBot-Go/bot/download"
	"github.com/liuran001/MusicBot-Go/bot/platform"
)

func encodeTestCover(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewPaletted(image.Rect(0, 0, width, height), color.Palette{color.Black, color.White})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSmallerCoverURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://y.gtimg.cn/music/photo_new/T002M000003cKIKZ1J4Yyu.jpg":           "https://y.gtimg.cn/music/photo_new/T002R1200x1200M000003cKIKZ1J4Yyu.jpg",
		"https://y.qq.com/music/photo_new/T062M0000037PjBY3tjPVk.jpg":             "https://y.qq.com/music/photo_new/T062R1200x1200M0000037PjBY3tjPVk.jpg",
		"https://y.gtimg.cn/music/photo_new/T002R300x300M000003cKIKZ1J4Yyu.jpg":   "",
		"https://p1.music.126.net/6y-UleORITEDbvrOLV0Q8A==/5639395138885805.jpg":  "https://p1.music.126.net/6y-UleORITEDbvrOLV0Q8A==/5639395138885805.jpg?param=1200y1200",
		"https://p1.music.126.net/6y-UleORITEDbvrOLV0Q8A==/5.jpg?param=9000y9000": "",
		"https://img.example/cover.jpg":                                           "",
	} {
		if got := smallerCoverURL(in); got != want {
			t.Errorf("smallerCoverURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResizeImgRejectsOversizedCover(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cover.png")
	if err := os.WriteFile(file, encodeTestCover(t, 3001, 3000), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resizeImg(file); !errors.Is(err, errCoverTooLarge) {
		t.Fatalf("err = %v, want errCoverTooLarge", err)
	}
}

// A 6000x6000 cover once took 630 MB to decode and got the bot OOM-killed.
func TestPrepareCoverFilesReplacesOversizedCover(t *testing.T) {
	big, small := encodeTestCover(t, 3001, 3000), encodeTestCover(t, 1200, 1200)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "R1200x1200") {
			_, _ = w.Write(small)
			return
		}
		_, _ = w.Write(big)
	}))
	defer server.Close()

	for name, tc := range map[string]struct {
		path      string
		wantCover bool
	}{
		"smaller variant available": {"/music/photo_new/T002M000abc.png", true},
		"no smaller variant":        {"/covers/abc.png", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			h := &MusicHandler{CacheDir: dir, DownloadService: download.NewDownloadService(download.DownloadServiceOptions{})}
			var info botpkg.SongInfo
			var cleanup []string
			pic, thumb := h.prepareCoverFiles(context.Background(), &platform.Track{CoverURL: server.URL + tc.path}, "1", 1, &info, &cleanup)
			if (pic != "") != tc.wantCover || (thumb != "") != tc.wantCover {
				t.Fatalf("pic = %q, thumb = %q, want cover %v", pic, thumb, tc.wantCover)
			}
			if tc.wantCover && info.PicSize != len(small) {
				t.Errorf("PicSize = %d, want %d", info.PicSize, len(small))
			}
			for _, file := range cleanup {
				_ = os.Remove(file)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("files left behind: %v", left)
			}
		})
	}
}
