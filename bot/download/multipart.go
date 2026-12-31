package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// MultipartDownloadOptions configures multipart download behavior
type MultipartDownloadOptions struct {
	// Number of concurrent parts (default: 4)
	Concurrency int
	// Minimum file size for multipart download in bytes (default: 5MB)
	MinSize int64
	// Size of each part in bytes (default: auto-calculated)
	PartSize int64
}

// MultipartDownloader downloads a file from its addresses over several
// connections where the server allows it, and in one piece where it does not.
type MultipartDownloader struct {
	client  *http.Client
	silence time.Duration
	opts    MultipartDownloadOptions
}

func NewMultipartDownloader(client *http.Client, opts MultipartDownloadOptions) *MultipartDownloader {
	if opts.Concurrency <= 0 {
		opts.Concurrency = defaultConnections
	}
	if opts.MinSize <= 0 {
		opts.MinSize = 5 * 1024 * 1024 // 5MB
	}
	client, silence := idleLimited(client)
	return &MultipartDownloader{client: client, silence: silence, opts: opts}
}

// ToFile downloads info to path for a platform that processes the file further.
func ToFile(ctx context.Context, client *http.Client, info *platform.DownloadInfo, path string, progress ProgressFunc) (int64, error) {
	client, closeIdle := SeparateConnections(client)
	defer closeIdle()
	return NewMultipartDownloader(client, MultipartDownloadOptions{}).Download(ctx, info.URL, info, path, progress)
}

// Download stores the file behind rawURL, or behind info.CandidateURLs when that
// address fails, at destPath.
func (md *MultipartDownloader) Download(ctx context.Context, rawURL string, info *platform.DownloadInfo, destPath string, progress ProgressFunc) (int64, error) {
	urls := []string{rawURL}
	for _, candidate := range info.CandidateURLs {
		if candidate != rawURL {
			urls = append(urls, candidate)
		}
	}
	written, _, err := md.download(ctx, urls, info, destPath, progress, 1)
	return written, err
}

// download also returns the index of the address that served the file.
func (md *MultipartDownloader) download(ctx context.Context, urls []string, info *platform.DownloadInfo, destPath string, progress ProgressFunc, rounds int) (int64, int, error) {
	written, served, err := md.downloadParts(ctx, urls, info, destPath, progress)
	// Sources that set MaxChunkSize reject anything but bounded ranges.
	if err == nil {
		return written, served, nil
	}
	if info.MaxChunkSize > 0 || !errors.Is(err, errRangeNotSupported) && !isRejection(err) {
		_ = os.Remove(destPath)
		return 0, 0, err
	}
	return md.downloadWhole(ctx, urls, info, destPath, progress, rounds)
}

func (md *MultipartDownloader) downloadParts(ctx context.Context, urls []string, info *platform.DownloadInfo, destPath string, progress ProgressFunc) (int64, int, error) {
	size := info.Size
	if size <= 0 || info.SizeIsAdvisory {
		var err error
		if size, err = md.probeSize(ctx, urls, info); err != nil {
			return 0, 0, err
		}
		if violatesDeclaredSize(info, size) {
			return 0, 0, declaredSizeError(info, size, "download content length")
		}
	}

	source := Source{
		Client:      md.client,
		URLs:        urls,
		Headers:     info.Headers,
		Size:        size,
		Connections: md.opts.Concurrency,
		PartSize:    md.opts.PartSize,
	}
	if limit := info.MaxChunkSize; limit > 0 {
		if source.PartSize <= 0 {
			source.PartSize = maxPartSize
		}
		source.PartSize = min(source.PartSize, limit)
	} else if size < md.opts.MinSize {
		source.Connections, source.PartSize = 1, size
	}

	// Every connection writes into its own slice of the preallocated file, so
	// the track is written once and never held twice on disk.
	served := 0
	err := createFile(destPath, func(file *os.File) error {
		if err := file.Truncate(size); err != nil {
			return fmt.Errorf("failed to preallocate destination: %w", err)
		}
		var err error
		served, err = source.fetch(ctx, file, progress)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	if info.Size <= 0 {
		info.Size = size
	}
	return size, served, nil
}

// createFile empties the file at path, or creates it, and fills it. A failed
// attempt leaves the file in place for the next one: the caller may have it open
// already and has to see what the attempt that succeeds writes. Whoever gives up
// removes it, because a file full of holes could be mistaken for a complete track.
func createFile(path string, fill func(file *os.File) error) error {
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create destination: %w", err)
	}
	err = fill(file)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// RemoteSize asks the server for the exact size of a file without fetching it.
func RemoteSize(ctx context.Context, url string, headers map[string]string) (int64, error) {
	md := NewMultipartDownloader(nil, MultipartDownloadOptions{})
	return md.probeSize(ctx, []string{url}, &platform.DownloadInfo{Headers: headers})
}

// probeSize asks the addresses in turn for the exact size of the file. A server
// that does not answer HEAD (or answers it without a length) still has to name
// the total in the Content-Range of a one-byte request.
func (md *MultipartDownloader) probeSize(ctx context.Context, urls []string, info *platform.DownloadInfo) (int64, error) {
	var lastErr error
	for range 2 {
		for _, rawURL := range urls {
			size, err := md.probeRangeSize(ctx, rawURL, info)
			if err == nil || errors.Is(err, ErrIntegrity) || ctx.Err() != nil {
				return size, err
			}
			lastErr = err
		}
		if errors.Is(lastErr, errRangeNotSupported) || isRejection(lastErr) {
			break
		}
	}
	return 0, lastErr
}

// probeRangeSize uses the same client, proxy and redirect policy as the transfer.
// A rejected probe or a partial response without an exact total must never turn
// an error page (or a one-byte response) into the declared file size.
func (md *MultipartDownloader) probeRangeSize(ctx context.Context, rawURL string, info *platform.DownloadInfo) (int64, error) {
	ctx, cancel := context.WithTimeoutCause(withDownloadOwnedHeader(ctx, "Range"), 2*defaultTransferWindow, errTransferStalled)
	defer cancel()
	req, err := newDownloadRequest(ctx, rawURL, info.Headers)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := md.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("probe range size: %w", transferError(ctx, err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK, http.StatusRequestedRangeNotSatisfiable:
		return 0, errRangeNotSupported
	default:
		return 0, fmt.Errorf("probe range size: %w", httpStatusError(resp.StatusCode))
	}
	totalString, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes 0-0/")
	total, err := strconv.ParseInt(totalString, 10, 64)
	if !ok || err != nil || total <= 0 {
		return 0, fmt.Errorf("%w: invalid size probe Content-Range %q", ErrIntegrity, resp.Header.Get("Content-Range"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2))
	if err != nil {
		return 0, fmt.Errorf("read size probe: %w", transferError(ctx, err))
	}
	if len(body) != 1 {
		return 0, fmt.Errorf("%w: size probe returned %d bytes, expected 1", ErrIntegrity, len(body))
	}
	return total, nil
}

// downloadWhole requests the file in one piece, from each address in turn and
// for the given number of rounds.
func (md *MultipartDownloader) downloadWhole(ctx context.Context, urls []string, info *platform.DownloadInfo, destPath string, progress ProgressFunc, rounds int) (_ int64, _ int, err error) {
	defer func() {
		if err != nil {
			_ = os.Remove(destPath)
		}
	}()
	var lastErr error
	for round := range max(rounds, 1) {
		if round > 0 {
			select {
			case <-ctx.Done():
				return 0, 0, ctx.Err()
			case <-time.After(retryDelayWithJitter(round - 1)):
			}
		}
		rejections := 0
		for i, rawURL := range urls {
			written, err := md.downloadOnce(ctx, rawURL, info, destPath, progress)
			if err == nil {
				return written, i, nil
			}
			if ctx.Err() != nil || errors.Is(err, ErrIntegrity) {
				return 0, 0, err
			}
			if isRejection(err) {
				rejections++
			}
			lastErr = err
		}
		if rejections == len(urls) {
			break
		}
	}
	return 0, 0, lastErr
}

func (md *MultipartDownloader) downloadOnce(ctx context.Context, rawURL string, info *platform.DownloadInfo, destPath string, progress ProgressFunc) (written int64, err error) {
	err = getWhole(ctx, md.client, rawURL, info.Headers, md.silence, func(resp *http.Response, body io.Reader) error {
		if resp.ContentLength >= 0 && violatesDeclaredSize(info, resp.ContentLength) {
			return declaredSizeError(info, resp.ContentLength, "download content length")
		}
		fillMetadata(info, resp)
		return createFile(destPath, func(file *os.File) error {
			var err error
			written, err = copyWithThrottledProgress(file, body, max(info.Size, resp.ContentLength, 0), progress)
			if err != nil {
				return fmt.Errorf("download broke off after %d bytes: %w", written, err)
			}
			if written == 0 {
				return errors.New("download returned empty file")
			}
			if violatesDeclaredSize(info, written) {
				return declaredSizeError(info, written, "download size")
			}
			return nil
		})
	})
	return written, err
}
