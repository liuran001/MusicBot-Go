package soda

import (
	"bytes"
	"context"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// CDN nodes that accept a connection and stay silent, break off halfway, or
// serve something else must not stall or corrupt a download.
func TestFetchMediaSurvivesBadNodes(t *testing.T) {
	window := sodaMediaWindow
	sodaMediaWindow = 150 * time.Millisecond
	defer func() { sodaMediaWindow = window }()

	want := make([]byte, 5*sodaMediaPartSize+123)
	rand.New(rand.NewSource(1)).Read(want)
	good := func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(want))
	}
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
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
		nodes []http.HandlerFunc
		size  int64
		fails bool
	}{
		"silent main address":    {[]http.HandlerFunc{hang, good}, int64(len(want)), false},
		"one crawling address":   {[]http.HandlerFunc{good, crawl}, int64(len(want)), false},
		"connections break off":  {[]http.HandlerFunc{breaks}, int64(len(want)), false},
		"no range support":       {[]http.HandlerFunc{whole}, int64(len(want)), false},
		"declared size is wrong": {[]http.HandlerFunc{good}, int64(len(want)) + 7, false},
		"unknown size":           {[]http.HandlerFunc{refuse, good}, 0, false},
		"every address refuses":  {[]http.HandlerFunc{refuse, refuse}, int64(len(want)), true},
	} {
		t.Run(name, func(t *testing.T) {
			var urls []string
			for _, node := range tt.nodes {
				server := httptest.NewServer(node)
				defer server.Close()
				defer server.CloseClientConnections()
				urls = append(urls, server.URL)
			}
			client := &Client{httpClient: &http.Client{Timeout: 5 * time.Second}}
			var reported int64
			began := time.Now()
			got, err := client.fetchMedia(context.Background(), urls, nil, tt.size, func(written, _ int64) {
				if written < reported {
					t.Errorf("progress went back from %d to %d", reported, written)
				}
				reported = written
			})
			if tt.fails {
				if err == nil {
					t.Fatal("no error")
				}
				return
			}
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%d of %d bytes, %v", len(got), len(want), err)
			}
			if took := time.Since(began); took > 4*time.Second {
				t.Fatalf("took %v", took)
			}
		})
	}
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
