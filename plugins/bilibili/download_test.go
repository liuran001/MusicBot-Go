package bilibili

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/download"
	"github.com/liuran001/MusicBot-Go/bot/platform"
)

func TestAutoParseCategoryStripsVideoPage(t *testing.T) {
	for _, tc := range []struct {
		id, query string
	}{
		{"BV1SPxG6EEk2_p1", "bvid=BV1SPxG6EEk2"},
		{"BV1SPxG6EEk2_p2", "bvid=BV1SPxG6EEk2"},
		{"av170001_p2", "aid=170001"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/x/web-interface/view" || r.URL.RawQuery != tc.query {
					t.Errorf("unexpected category request: %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprint(w, `{"code":0,"data":{"tid_v2":1003,"tname_v2":"音乐"}}`)
			}))
			defer server.Close()
			b := NewPlatform(newOfflineClient(t, server), 5)
			parse, err := b.ShouldAutoParse(offlineContext(t), tc.id, ParseModeMusicKichiku)
			if err != nil || !parse {
				t.Fatalf("ShouldAutoParse(%q) = (%v, %v), want true", tc.id, parse, err)
			}
		})
	}
}

// Reproduce the overseas CDN: metadata succeeds, but HEAD and plain GET fail
// with 567. The API provides no file size, so the transfer must probe by Range.
func TestVideoDownloadUsesRangeWhenCDNRejectsPlainRequests(t *testing.T) {
	payload := bytes.Repeat([]byte{0x12, 0x34, 0x56}, 2*1024*1024+1)
	var probes, chunks, rejected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			if r.URL.Query().Get("bvid") != "BV1SPxG6EEk2" {
				t.Errorf("video ID includes page suffix: %s", r.URL)
			}
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"bvid":"BV1SPxG6EEk2","cid":11,"pages":[{"cid":11,"page":1},{"cid":22,"page":2}]}}`)
		case "/x/player/playurl":
			if r.URL.Query().Get("cid") != "22" {
				t.Errorf("wrong video page: %s", r.URL)
			}
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"dash":{"audio":[{"id":30216,"baseUrl":"http://bili-cdn.invalid/audio","bandwidth":64000,"codecs":"mp4a.40.2"}],"flac":{"audio":{"id":30251,"baseUrl":"http://bili-cdn.invalid/audio","bandwidth":1901487,"codecs":"fLaC"}}}}}`)
		case "/audio":
			if r.URL.Host != "bili-cdn.invalid" {
				t.Error("CDN request did not use the download proxy")
			}
			if r.Header.Get("Referer") != "https://www.bilibili.com/" || r.Header.Get("User-Agent") == "" {
				t.Error("missing CDN request headers")
			}
			var start, end int
			if r.Method != http.MethodGet {
				rejected.Add(1)
				w.WriteHeader(567)
				return
			}
			if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || start < 0 || end < start || end >= len(payload) || end-start+1 > 4*1024*1024 {
				rejected.Add(1)
				w.WriteHeader(567)
				return
			}
			if start == 0 && end == 0 {
				probes.Add(1)
			} else {
				chunks.Add(1)
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[start : end+1])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	b := NewPlatform(newOfflineClient(t, server), 5)
	ctx := offlineContext(t)
	info, err := b.GetDownloadInfo(ctx, "BV1SPxG6EEk2_p2", platform.QualityHiRes)
	if err != nil {
		t.Fatal(err)
	}
	if info.Quality != platform.QualityHiRes || info.MaxChunkSize <= 0 {
		t.Fatalf("unexpected audio selection: quality=%s chunk size=%d", info.Quality, info.MaxChunkSize)
	}
	// Required Range downloads also work with optional multipart disabled.
	svc := download.NewDownloadService(download.DownloadServiceOptions{Timeout: 5 * time.Second, Proxy: server.URL})
	dest := filepath.Join(t.TempDir(), "audio.m4a")
	written, err := svc.Download(ctx, info, dest, nil)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if written != int64(len(payload)) || info.Size != written || !bytes.Equal(actual, payload) {
		t.Fatalf("audio differs: written=%d size=%d expected=%d", written, info.Size, len(payload))
	}
	if probes.Load() != 1 || chunks.Load() < 2 || rejected.Load() != 0 {
		t.Fatalf("requests: probes=%d chunks=%d rejected=%d", probes.Load(), chunks.Load(), rejected.Load())
	}
}
