package download

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// CDN nodes that accept a connection and stay silent, break off halfway, or
// serve something else must not stall or corrupt a download.
func TestSourceBytesSurvivesBadNodes(t *testing.T) {
	want := randomBytes(5<<20 + 123)
	good := serving(want)
	var broken atomic.Int32
	breaks := func(w http.ResponseWriter, r *http.Request) {
		if broken.Add(1)%2 == 1 {
			w = &breakingWriter{ResponseWriter: w, left: 100_000}
		}
		good(w, r)
	}
	whole := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(want) }
	crawl := func(w http.ResponseWriter, r *http.Request) {
		good(&crawlingWriter{ResponseWriter: w, ctx: r.Context()}, r)
	}
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }

	for name, tt := range map[string]struct {
		nodes  []http.HandlerFunc
		size   int64
		spread bool
		fails  bool
	}{
		"silent main address":    {[]http.HandlerFunc{hang, good}, int64(len(want)), false, false},
		"silent spread address":  {[]http.HandlerFunc{good, hang}, int64(len(want)), true, false},
		"crawling main address":  {[]http.HandlerFunc{crawl, good}, int64(len(want)), false, false},
		"crawling spread one":    {[]http.HandlerFunc{good, crawl}, int64(len(want)), true, false},
		"connections break off":  {[]http.HandlerFunc{breaks}, int64(len(want)), false, false},
		"no range support":       {[]http.HandlerFunc{whole}, int64(len(want)), false, false},
		"declared size is wrong": {[]http.HandlerFunc{good}, int64(len(want)) + 7, false, false},
		"unknown size":           {[]http.HandlerFunc{refuse, good}, 0, false, false},
		"every address refuses":  {[]http.HandlerFunc{refuse, refuse}, int64(len(want)), true, true},
		"every address is dead":  {[]http.HandlerFunc{hang, hang}, int64(len(want)), true, true},
	} {
		t.Run(name, func(t *testing.T) {
			source := Source{URLs: serve(t, tt.nodes...), Size: tt.size, Spread: tt.spread, Window: 100 * time.Millisecond}
			var reported int64
			began := time.Now()
			got, err := source.Bytes(context.Background(), func(written, _ int64) {
				if written < reported {
					t.Errorf("progress went back from %d to %d", reported, written)
				}
				reported = written
			})
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
			if tt.fails {
				if err == nil {
					t.Fatal("no error")
				}
			} else if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%d of %d bytes, %v", len(got), len(want), err)
			}
		})
	}
}

// A connection that breaks off is not a file that contradicts its size: the
// download continues where it stopped, or on another address.
func TestDownloadContinuesAfterBrokenConnection(t *testing.T) {
	want := randomBytes(2<<20 + 5)
	for name, tt := range map[string]struct {
		multipart bool
		size      int64
		backup    bool
	}{
		"ranged":                 {true, int64(len(want)), false},
		"ranged, unknown size":   {true, 0, false},
		"in one piece":           {false, int64(len(want)), true},
		"in one piece, no size":  {false, 0, true},
		"ranged with other node": {true, int64(len(want)), true},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			good := serving(want)
			urls := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-0" && requests.Add(1) == 1 {
					w = &breakingWriter{ResponseWriter: w, left: 300_000}
				}
				good(w, r)
			}, good)
			info := &platform.DownloadInfo{URL: urls[0], Size: tt.size}
			if tt.backup {
				info.CandidateURLs = urls
			}
			dest := filepath.Join(t.TempDir(), "audio.bin")
			written, err := newPolicyTestService(tt.multipart).Download(context.Background(), info, dest, nil)
			if err != nil || written != int64(len(want)) {
				t.Fatalf("Download() = (%d, %v)", written, err)
			}
			if got, _ := os.ReadFile(dest); !bytes.Equal(got, want) {
				t.Fatal("content differs")
			}
		})
	}
}

func hang(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func serving(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}
}

func serve(t *testing.T, nodes ...http.HandlerFunc) (urls []string) {
	t.Helper()
	for _, node := range nodes {
		server := httptest.NewServer(node)
		t.Cleanup(server.Close)
		t.Cleanup(server.CloseClientConnections)
		urls = append(urls, server.URL)
	}
	return urls
}

func randomBytes(size int) []byte {
	data := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(data)
	return data
}

type breakingWriter struct {
	http.ResponseWriter
	left int
}

func (w *breakingWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		_, _ = w.ResponseWriter.Write(p[:w.left])
		panic(http.ErrAbortHandler)
	}
	w.left -= len(p)
	return w.ResponseWriter.Write(p)
}

// crawlingWriter keeps sending, so the connection never looks dead.
type crawlingWriter struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *crawlingWriter) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += 8 << 10 {
		if _, err := w.ResponseWriter.Write(p[i:min(i+8<<10, len(p))]); err != nil {
			return i, err
		}
		w.ResponseWriter.(http.Flusher).Flush()
		select {
		case <-w.ctx.Done():
			return i, w.ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
	return len(p), nil
}

// Progress edits a Telegram message, which may take seconds; the transfer must
// go on meanwhile, and no report may arrive after Download has returned.
func TestSlowProgressDoesNotHoldUpDownload(t *testing.T) {
	service := NewDownloadService(DownloadServiceOptions{})
	finished := make(chan struct{})
	var reports []int64
	info := &platform.DownloadInfo{URL: "test://audio", Downloader: func(_ context.Context, _ *platform.DownloadInfo, _ string, progress func(int64, int64)) (int64, error) {
		for i := range int64(100) {
			progress(i+1, 100)
		}
		close(finished)
		return 100, nil
	}}
	_, err := service.Download(context.Background(), info, filepath.Join(t.TempDir(), "song"), func(written, _ int64) {
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("the download waited for progress")
		}
		reports = append(reports, written)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) == 0 || len(reports) > 2 || reports[len(reports)-1] != 100 {
		t.Fatalf("reports = %v", reports)
	}
}

// Callers create a scratch file, keep it open and read it after the download. It
// must stay the same file when the server refuses ranges and the download starts
// over (only Unix can tell: Windows does not delete an open file).
func TestToFileKeepsOpenFileWhenStartingOver(t *testing.T) {
	want := bytes.Repeat([]byte("whole"), 1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(want)
	}))
	defer server.Close()
	file, err := os.Create(filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info := &platform.DownloadInfo{URL: server.URL, Size: int64(len(want))}
	if _, err := ToFile(context.Background(), server.Client(), info, file.Name(), nil); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("open file holds %d bytes, err = %v", len(got), err)
	}
}
