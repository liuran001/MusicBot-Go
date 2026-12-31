package soda

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sodaMediaConnections = 4
	sodaMediaPartSize    = 1 << 20
	// sodaMediaMaxSize bounds the buffer allocated from a size the API declared.
	sodaMediaMaxSize = 1 << 30
	// A part gives up after this many attempts in a row that brought no data.
	sodaMediaMaxFailures = 6
	// Leaving a slow connection only helps while another one may be faster.
	sodaMediaMaxSlowSwitches = 2
	sodaMediaSlowBytes       = 256 << 10
	// Changing address costs a new connection, so it has to be clearly faster.
	sodaMediaFasterBy = 1.5
)

// sodaMediaWindow is how long a connection may take to answer, and the interval
// over which its speed is judged afterwards.
var sodaMediaWindow = 4 * time.Second

var (
	errSodaRangeUnsupported = errors.New("soda: media server ignored the byte range")
	errSodaMediaSlow        = errors.New("soda: media connection too slow")
)

// fetchMedia downloads one media file from several equivalent addresses.
//
// The CDN hands out nodes that accept a connection and then stay silent, and a
// single connection often runs far below the bandwidth of the line. So the file
// is split into parts taken by a few connections, which start on different
// addresses and move on to the next one when theirs is dead or slow.
func (c *Client) fetchMedia(ctx context.Context, urls []string, headers map[string]string, size int64, progress func(written, total int64)) ([]byte, error) {
	if size > 0 && size <= sodaMediaMaxSize {
		data, err := c.fetchMediaParts(ctx, urls, headers, size, progress)
		if err == nil || ctx.Err() != nil {
			return data, err
		}
		if !errors.Is(err, errSodaRangeUnsupported) {
			return nil, err
		}
		if c.logger != nil {
			c.logger.Debug("soda: ranged download unusable, fetch in one piece", "error", err)
		}
	}
	var lastErr error
	for _, rawURL := range urls {
		req, err := newSodaMediaRequest(ctx, rawURL, headers)
		if err != nil {
			return nil, err
		}
		data, err := c.readMedia(req)
		if err == nil || ctx.Err() != nil {
			return data, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func newSodaMediaRequest(ctx context.Context, rawURL string, headers map[string]string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, redactSodaRequestError(err)
	}
	for name, value := range headers {
		if !strings.EqualFold(name, "X-Soda-Play-Auth") && !strings.EqualFold(name, "X-Soda-Container") {
			req.Header.Set(name, value)
		}
	}
	return req, nil
}

func (c *Client) fetchMediaParts(ctx context.Context, urls []string, headers map[string]string, size int64, progress func(written, total int64)) ([]byte, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	client, closeIdle := c.mediaClient()
	defer closeIdle()

	d := newSodaPartDownload(ctx, size, len(urls), progress)
	stop := context.AfterFunc(ctx, d.wake)
	defer stop()
	var workers sync.WaitGroup
	for i := range sodaMediaConnections {
		workers.Add(1)
		go func() {
			defer workers.Done()
			source, proven := i%len(urls), false
			buf := make([]byte, min(sodaMediaPartSize, size))
			for {
				part, taken := d.take()
				if part == nil {
					return
				}
				if taken >= 0 && !proven {
					source = (taken + 1) % len(urls)
				}
				part.source.Store(int32(source))
				began := time.Now()
				used, err := fetchSodaPart(part.ctx, client, urls, source, headers, buf[:part.end-part.start], part.start, size, func(at int, done int) {
					part.source.Store(int32(at))
					d.report(part, done)
				})
				if err == nil {
					source, proven = d.faster(used, float64(part.end-part.start)/time.Since(began).Seconds()), true
				}
				if err := d.finish(part, buf, err); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return d.data, nil
}

type sodaPart struct {
	start, end int64
	ctx        context.Context
	cancel     context.CancelFunc
	source     atomic.Int32 // address in use, for a helper to avoid

	// Guarded by sodaPartDownload.mu.
	runners  int
	lost     int
	done     bool
	reported int
}

// sodaPartDownload hands out the parts. Once none are left, idle connections
// fetch the unfinished ones a second time and the first copy wins: at the end
// of a file one slow connection would otherwise hold up all the others.
type sodaPartDownload struct {
	mu       sync.Mutex
	changed  *sync.Cond
	ctx      context.Context
	data     []byte
	parts    []*sodaPart
	written  int64
	speeds   []float64 // bytes per second of the latest part from each address
	progress func(written, total int64)
}

func newSodaPartDownload(ctx context.Context, size int64, sources int, progress func(written, total int64)) *sodaPartDownload {
	d := &sodaPartDownload{ctx: ctx, data: make([]byte, size), speeds: make([]float64, sources), progress: progress}
	d.changed = sync.NewCond(&d.mu)
	for start := int64(0); start < size; start += sodaMediaPartSize {
		part := &sodaPart{start: start, end: min(start+sodaMediaPartSize, size)}
		part.ctx, part.cancel = context.WithCancel(ctx)
		d.parts = append(d.parts, part)
	}
	return d
}

func (d *sodaPartDownload) wake() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.changed.Broadcast()
}

// take returns the next part, or nil when the download is over. For a part that
// someone else is still fetching it also returns the address in use, else -1.
func (d *sodaPartDownload) take() (*sodaPart, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.ctx.Err() == nil {
		var help *sodaPart
		pending := false
		for _, part := range d.parts {
			switch {
			case part.done:
			case part.runners == 0:
				part.runners++
				return part, -1
			default:
				pending = true
				if part.runners == 1 && help == nil {
					help = part
				}
			}
		}
		if help != nil {
			help.runners++
			return help, int(help.source.Load())
		}
		if !pending {
			break
		}
		d.changed.Wait()
	}
	return nil, -1
}

// faster records the speed seen on source and returns the address to use next.
func (d *sodaPartDownload) faster(source int, speed float64) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.speeds[source] = speed
	for other, known := range d.speeds {
		if known > sodaMediaFasterBy*speed {
			source, speed = other, known
		}
	}
	return source
}

func (d *sodaPartDownload) report(part *sodaPart, done int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if done <= part.reported {
		return
	}
	d.written += int64(done - part.reported)
	part.reported = done
	if d.progress != nil {
		d.progress(d.written, int64(len(d.data)))
	}
}

// finish records one attempt at a part and returns an error only when the part
// is lost.
func (d *sodaPartDownload) finish(part *sodaPart, buf []byte, err error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.changed.Broadcast()
	part.runners--
	if part.done {
		return nil
	}
	if err != nil {
		// Two lost attempts end the download, or dead addresses would be
		// tried in turns for ever.
		if part.lost++; part.lost < 2 && part.runners > 0 && !errors.Is(err, errSodaRangeUnsupported) {
			return nil
		}
		return err
	}
	copy(d.data[part.start:part.end], buf)
	part.done = true
	part.cancel()
	return nil
}

// mediaClient returns a client whose requests do not share one HTTP/2
// connection, which would put every part behind the same node.
func (c *Client) mediaClient() (*http.Client, func()) {
	client := *c.httpClient
	client.Timeout = 0
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return &client, func() {}
	}
	transport = transport.Clone()
	// The clone keeps the HTTP/2 setup of a transport that was already in use.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	transport.MaxIdleConnsPerHost = sodaMediaConnections
	client.Transport = transport
	return &client, transport.CloseIdleConnections
}

// fetchSodaPart fills part and returns the address to use for the next one. A
// new attempt continues where the previous one stopped.
func fetchSodaPart(ctx context.Context, client *http.Client, urls []string, source int, headers map[string]string, part []byte, start, size int64, onData func(source, done int)) (int, error) {
	done, failures, slow := 0, 0, 0
	for {
		n, err := readSodaRange(ctx, client, urls[source], headers, part[done:], start+int64(done), size, slow < sodaMediaMaxSlowSwitches, func(n int) { onData(source, done+n) })
		done += n
		if done == len(part) {
			return source, nil
		}
		if ctx.Err() != nil {
			return source, context.Cause(ctx)
		}
		switch {
		case errors.Is(err, errSodaRangeUnsupported):
			return source, err
		case errors.Is(err, errSodaMediaSlow):
			slow++
		case n > 0:
			failures = 0
		default:
			if failures++; failures >= sodaMediaMaxFailures {
				return source, err
			}
		}
		source = (source + 1) % len(urls)
	}
}

func readSodaRange(ctx context.Context, client *http.Client, rawURL string, headers map[string]string, dst []byte, start, size int64, leaveSlow bool, onData func(int)) (int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := newSodaMediaRequest(ctx, rawURL, headers)
	if err != nil {
		return 0, err
	}
	end := start + int64(len(dst)) - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	timer := time.AfterFunc(sodaMediaWindow, func() { cancel(errSodaDownloadStalled) })
	defer timer.Stop()
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(context.Cause(ctx), errSodaDownloadStalled) {
			return 0, errSodaDownloadStalled
		}
		return 0, redactSodaRequestError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return 0, errSodaRangeUnsupported
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("download failed with status %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", start, end, size) {
		return 0, errSodaRangeUnsupported
	}

	done, windowBytes, windowStart := 0, 0, time.Now()
	for done < len(dst) {
		timer.Reset(sodaMediaWindow)
		n, err := resp.Body.Read(dst[done:min(done+64<<10, len(dst))])
		done += n
		windowBytes += n
		if n > 0 {
			onData(done)
		}
		if done == len(dst) {
			break
		}
		if err != nil {
			if errors.Is(context.Cause(ctx), errSodaDownloadStalled) {
				return done, errSodaDownloadStalled
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return done, redactSodaRequestError(err)
		}
		if time.Since(windowStart) >= sodaMediaWindow {
			if leaveSlow && windowBytes < sodaMediaSlowBytes {
				return done, errSodaMediaSlow
			}
			windowBytes, windowStart = 0, time.Now()
		}
	}
	return done, nil
}
