package download

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultConnections = 4
	minPartSize        = 1 << 20
	maxPartSize        = 4 << 20
	// maxBufferedSize bounds what Source.Bytes allocates for a declared size.
	maxBufferedSize = 1 << 30

	// A part gives up after this many attempts in a row that brought no data.
	maxPartFailures = 6
	// Attempts that end sooner than this count as having brought nothing.
	minPartProgress = 32 << 10
	// Leaving a slow connection only helps while another one may be faster.
	maxSlowSwitches = 2
	slowWindowBytes = 256 << 10
	// Changing address costs a new connection, so it has to be clearly faster.
	fasterBy = 1.5

	// defaultTransferWindow is how long a connection may take to answer, and the
	// interval over which its speed is judged afterwards.
	defaultTransferWindow = 4 * time.Second
	// defaultSilenceLimit is how long an unranged download may stay silent.
	defaultSilenceLimit = 15 * time.Second
	progressInterval    = 500 * time.Millisecond
)

// ErrRejected marks an address that a redirect policy refuses to request.
var ErrRejected = errors.New("download address rejected")

var (
	errRangeNotSupported = errors.New("range request not supported by server")
	errTransferStalled   = errors.New("media server stopped responding")
	errTransferSlow      = errors.New("media connection too slow")
)

// httpStatusError is an answer other than the requested file.
type httpStatusError int

func (e httpStatusError) Error() string {
	return fmt.Sprintf("download failed with status %d", int(e))
}

// StatusCode returns the HTTP status that made a download fail, or 0.
func StatusCode(err error) int {
	var status httpStatusError
	errors.As(err, &status)
	return int(status)
}

// isRejection reports an answer that asking the same address again won't change.
func isRejection(err error) bool {
	if errors.Is(err, ErrRejected) {
		return true
	}
	var status httpStatusError
	if !errors.As(err, &status) || status < 400 || status >= 500 {
		return false
	}
	return status != http.StatusRequestTimeout && status != http.StatusTooEarly && status != http.StatusTooManyRequests
}

var bufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 64<<10)
		return &buf
	},
}

// Source is one file that several equivalent addresses serve.
type Source struct {
	Client  *http.Client
	URLs    []string
	Headers map[string]string
	// Size is the exact length of the file.
	Size int64
	// Connections defaults to 4.
	Connections int
	// PartSize defaults to one that suits Size and Connections.
	PartSize int64
	// Spread starts the connections on different addresses. By default they all
	// start on the first one and the others are only used when it is dead or slow.
	Spread bool
	// Window replaces defaultTransferWindow in tests.
	Window time.Duration
}

// WriteTo downloads the file into out with bounded Range requests.
//
// CDNs hand out nodes that accept a connection and then stay silent or crawl,
// and one connection often runs far below the bandwidth of the line. So the file
// is split into parts taken by a few connections, which continue on the next
// address when theirs is dead, broken or slow.
func (s Source) WriteTo(ctx context.Context, out io.WriterAt, progress ProgressFunc) error {
	_, err := s.fetch(ctx, out, progress)
	return err
}

// Bytes downloads the file into memory. Unlike WriteTo it treats Size as a hint,
// and requests the file in one piece when the server does not serve ranges of it.
func (s Source) Bytes(ctx context.Context, progress ProgressFunc) ([]byte, error) {
	if s.Size > 0 && s.Size <= maxBufferedSize {
		data := make(memoryFile, s.Size)
		err := s.WriteTo(ctx, data, progress)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil || !errors.Is(err, errRangeNotSupported) && !errors.Is(err, ErrIntegrity) {
			return nil, err
		}
	}
	client, silence := idleLimited(s.Client)
	var lastErr error
	for _, rawURL := range s.URLs {
		var data []byte
		err := getWhole(ctx, client, rawURL, s.Headers, silence, func(resp *http.Response, body io.Reader) error {
			read, err := io.ReadAll(body)
			data = read
			return err
		})
		if err == nil || ctx.Err() != nil {
			return data, err
		}
		lastErr = err
	}
	return nil, lastErr
}

type memoryFile []byte

func (m memoryFile) WriteAt(p []byte, at int64) (int, error) {
	return copy(m[at:], p), nil
}

// fetch also returns the index of the address that served the last part.
func (s Source) fetch(ctx context.Context, out io.WriterAt, progress ProgressFunc) (int, error) {
	if s.Size <= 0 || len(s.URLs) == 0 {
		return 0, errors.New("download source incomplete")
	}
	s.Client, _ = idleLimited(s.Client)
	if s.Connections <= 0 {
		s.Connections = defaultConnections
	}
	if s.PartSize <= 0 {
		s.PartSize = min(max(s.Size/int64(4*s.Connections), minPartSize), maxPartSize)
	}
	if s.Window <= 0 {
		s.Window = defaultTransferWindow
	}

	t := newTransfer(ctx, s, out, progress)
	defer t.cancel()
	stop := context.AfterFunc(t.ctx, t.wake)
	defer stop()
	var workers sync.WaitGroup
	// A file of one part still gets a second connection to help it.
	for i := range min(s.Connections, max(len(t.parts), 2)) {
		source := 0
		if s.Spread {
			source = i % len(s.URLs)
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			t.work(source)
		}()
	}
	workers.Wait()

	if t.err != nil {
		return 0, t.err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if progress != nil {
		progress(t.written, s.Size)
	}
	return t.served, nil
}

// transfer hands out the parts of one download. Once none are left, idle
// connections help with the unfinished ones: at the end of a file one slow
// connection would otherwise hold up all the others. Whoever is ahead writes.
type transfer struct {
	Source
	ctx      context.Context
	cancel   context.CancelFunc
	out      io.WriterAt
	progress ProgressFunc

	mu       sync.Mutex
	changed  *sync.Cond
	parts    []*transferPart
	written  int64
	reported time.Time
	speeds   []float64 // bytes per second of the latest part from each address
	served   int
	err      error
}

type transferPart struct {
	end    int64
	ctx    context.Context
	cancel context.CancelFunc
	source atomic.Int32 // address in use, for a helper to avoid

	// Guarded by transfer.mu.
	filled  int64 // everything before this offset is written
	runners int
	lost    int
}

func newTransfer(ctx context.Context, s Source, out io.WriterAt, progress ProgressFunc) *transfer {
	t := &transfer{Source: s, out: out, progress: progress, speeds: make([]float64, len(s.URLs))}
	t.ctx, t.cancel = context.WithCancel(ctx)
	t.changed = sync.NewCond(&t.mu)
	for start := int64(0); start < s.Size; start += s.PartSize {
		part := &transferPart{filled: start, end: min(start+s.PartSize, s.Size)}
		part.ctx, part.cancel = context.WithCancel(t.ctx)
		t.parts = append(t.parts, part)
	}
	return t
}

func (t *transfer) work(source int) {
	proven := false
	for {
		part, taken := t.take()
		if part == nil {
			return
		}
		if taken >= 0 && !proven {
			source = (taken + 1) % len(t.URLs)
		}
		began := time.Now()
		used, received, err := t.fetchPart(part, source)
		if err == nil {
			source, proven = t.faster(used, float64(received)/time.Since(began).Seconds()), true
		}
		t.finish(part, err)
	}
}

func (t *transfer) wake() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.changed.Broadcast()
}

// take returns the next part, or nil when the download is over. For a part that
// someone else is still fetching it also returns the address in use, else -1.
func (t *transfer) take() (*transferPart, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Helping costs traffic, so healthy connections get a moment to finish.
	helpAfter := t.Window / 4
	var idleSince time.Time
	for t.ctx.Err() == nil {
		var help *transferPart
		pending := false
		for _, part := range t.parts {
			switch {
			case part.filled == part.end:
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
		if !pending {
			break
		}
		if idleSince.IsZero() {
			idleSince = time.Now()
			timer := time.AfterFunc(helpAfter, t.wake)
			defer timer.Stop()
		}
		if help != nil && time.Since(idleSince) >= helpAfter {
			help.runners++
			return help, int(help.source.Load())
		}
		t.changed.Wait()
	}
	return nil, -1
}

// faster records the speed seen on source and returns the address to use next.
func (t *transfer) faster(source int, speed float64) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.served = source
	t.speeds[source] = speed
	for other, known := range t.speeds {
		if known > fasterBy*speed {
			source, speed = other, known
		}
	}
	return source
}

// finish records the end of one attempt at a part. Two lost attempts end the
// download, or dead addresses would be tried in turns for ever.
func (t *transfer) finish(part *transferPart, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer t.changed.Broadcast()
	part.runners--
	if part.filled == part.end {
		part.cancel()
		return
	}
	if part.lost++; part.lost >= 2 || part.runners == 0 {
		t.fail(err)
	}
}

// fail ends the download. A server that contradicts the expected size is the
// more telling error, whichever connection notices first.
func (t *transfer) fail(err error) {
	if t.err == nil && t.ctx.Err() == nil ||
		errors.Is(err, ErrIntegrity) && !errors.Is(t.err, ErrIntegrity) {
		t.err = err
	}
	t.cancel()
}

func (t *transfer) abort(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fail(err)
	return err
}

func (t *transfer) filled(part *transferPart) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return part.filled
}

// store writes the bytes read at offset at, unless a helper was ahead of us.
func (t *transfer) store(part *transferPart, data []byte, at int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	skip := part.filled - at
	if skip >= int64(len(data)) {
		return nil
	}
	data = data[skip:]
	if _, err := t.out.WriteAt(data, part.filled); err != nil {
		err = fmt.Errorf("write download: %w", err)
		t.fail(err)
		return err
	}
	part.filled += int64(len(data))
	t.written += int64(len(data))
	if t.progress != nil && time.Since(t.reported) >= progressInterval {
		t.reported = time.Now()
		t.progress(t.written, t.Size)
	}
	return nil
}

// fetchPart completes part and returns the address that finished it and the
// bytes received. A new attempt continues where the previous one stopped.
func (t *transfer) fetchPart(part *transferPart, source int) (int, int64, error) {
	var received int64
	failures, rejections, slow := 0, 0, 0
	for {
		at := t.filled(part)
		if at == part.end {
			return source, received, nil
		}
		part.source.Store(int32(source))
		// Give a busy server more time once every address has had its chance.
		window := t.Window * time.Duration(1+min(failures/len(t.URLs), 2))
		n, err := t.readRange(part, source, at, window, slow < maxSlowSwitches)
		received += n
		if t.filled(part) == part.end {
			return source, received, nil
		}
		if part.ctx.Err() != nil {
			return source, received, err
		}
		switch {
		case errors.Is(err, errTransferSlow):
			slow++
		case n >= minPartProgress:
			failures, rejections = 0, 0
		default:
			if failures++; failures >= maxPartFailures {
				return source, received, err
			}
			if isRejection(err) {
				if rejections++; rejections >= len(t.URLs) {
					return source, received, err
				}
			}
		}
		source = (source + 1) % len(t.URLs)
		if failures > 0 && failures%len(t.URLs) == 0 && !errors.Is(err, errTransferStalled) {
			select {
			case <-part.ctx.Done():
			case <-time.After(min(100*time.Millisecond<<failures, 2*time.Second)):
			}
		}
	}
}

// readRange requests the rest of part from offset at and returns the number of
// bytes received.
func (t *transfer) readRange(part *transferPart, source int, at int64, window time.Duration, leaveSlow bool) (int64, error) {
	ctx, cancel := context.WithCancelCause(withDownloadOwnedHeader(part.ctx, "Range"))
	defer cancel(nil)
	req, err := newDownloadRequest(ctx, t.URLs[source], t.Headers)
	if err != nil {
		return 0, t.abort(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, part.end-1))

	timer := time.AfterFunc(window, func() { cancel(errTransferStalled) })
	defer timer.Stop()
	resp, err := t.Client.Do(req)
	if err != nil {
		return 0, transferError(ctx, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK, http.StatusRequestedRangeNotSatisfiable:
		return 0, t.abort(errRangeNotSupported)
	default:
		return 0, httpStatusError(resp.StatusCode)
	}
	length := part.end - at
	expected := fmt.Sprintf("bytes %d-%d/%d", at, part.end-1, t.Size)
	if got := resp.Header.Get("Content-Range"); got != expected {
		return 0, t.abort(fmt.Errorf("%w: range content mismatch: got %q, expected %q", ErrIntegrity, got, expected))
	}
	if resp.ContentLength >= 0 && resp.ContentLength != length {
		return 0, t.abort(fmt.Errorf("%w: range body size mismatch: got %d bytes, expected %d", ErrIntegrity, resp.ContentLength, length))
	}

	bufp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bufp)
	buf := *bufp
	var done, windowBytes int64
	windowStart := time.Now()
	for done < length {
		timer.Reset(window)
		n, err := resp.Body.Read(buf[:min(int64(len(buf)), length-done)])
		if n > 0 {
			if err := t.store(part, buf[:n], at+done); err != nil {
				return done, err
			}
			done += int64(n)
			windowBytes += int64(n)
		}
		if done == length {
			break
		}
		if err != nil {
			return done, transferError(ctx, err)
		}
		if time.Since(windowStart) >= window {
			if leaveSlow && windowBytes < slowWindowBytes {
				return done, errTransferSlow
			}
			windowBytes, windowStart = 0, time.Now()
		}
	}
	if resp.ContentLength < 0 {
		if n, _ := io.ReadFull(resp.Body, buf[:1]); n > 0 {
			return done, t.abort(fmt.Errorf("%w: range body exceeds expected %d bytes", ErrIntegrity, length))
		}
	}
	return done, nil
}

// getWhole requests a file in one piece. The server may take as long as it needs
// for the transfer, but not stay silent for longer than silence.
func getWhole(ctx context.Context, client *http.Client, rawURL string, headers map[string]string, silence time.Duration, receive func(resp *http.Response, body io.Reader) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := newDownloadRequest(ctx, rawURL, headers)
	if err != nil {
		return err
	}
	timer := time.AfterFunc(silence, func() { cancel(errTransferStalled) })
	defer timer.Stop()
	resp, err := client.Do(req)
	if err != nil {
		return transferError(ctx, err)
	}
	defer resp.Body.Close()
	// This request has no Range, so a 206 cannot be the complete file.
	if resp.StatusCode == http.StatusPartialContent {
		return fmt.Errorf("%w: unexpected partial content for un-ranged request", ErrIntegrity)
	}
	if resp.StatusCode != http.StatusOK {
		return httpStatusError(resp.StatusCode)
	}
	if err := receive(resp, &watchedReader{resp.Body, func() { timer.Reset(silence) }}); err != nil {
		return transferError(ctx, err)
	}
	return nil
}

type watchedReader struct {
	reader io.Reader
	onData func()
}

func (r *watchedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.onData()
	}
	return n, err
}

func newDownloadRequest(ctx context.Context, rawURL string, headers map[string]string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, withoutURL(err)
	}
	for name, value := range headers {
		if !strings.EqualFold(name, "Range") {
			req.Header.Set(name, value)
		}
	}
	return req, nil
}

func transferError(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errTransferStalled) {
		return errTransferStalled
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return withoutURL(err)
}

// withoutURL drops the address from an error: media addresses are signed, and
// errors end up in logs.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// idleLimited splits the overall timeout off client. It suits an API call but
// would cut off a large file, so it limits the silence of the server instead.
func idleLimited(client *http.Client) (*http.Client, time.Duration) {
	if client == nil {
		client = http.DefaultClient
	}
	if client.Timeout <= 0 {
		return client, defaultSilenceLimit
	}
	silence := client.Timeout
	limited := *client
	limited.Timeout = 0
	return &limited, silence
}

// SeparateConnections returns a client whose requests do not share one HTTP/2
// connection, which would put every part of a file behind the same node.
func SeparateConnections(base *http.Client) (client *http.Client, closeIdle func()) {
	if base == nil {
		base = http.DefaultClient
	}
	separate := *base
	roundTripper := separate.Transport
	if roundTripper == nil {
		roundTripper = http.DefaultTransport
	}
	transport, ok := roundTripper.(*http.Transport)
	if !ok {
		return &separate, func() {}
	}
	transport = transport.Clone()
	// The clone keeps the HTTP/2 setup of a transport that was already in use.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	transport.MaxIdleConnsPerHost = defaultConnections
	separate.Transport = transport
	return &separate, transport.CloseIdleConnections
}
