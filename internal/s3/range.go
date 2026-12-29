package s3

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// DefaultRangeBlockSize is the aligned block size fetched per Range GET (256 KiB).
	DefaultRangeBlockSize int64 = 256 << 10
	// DefaultRangeMaxCacheBytes bounds cached block RAM (4 MiB = 16 blocks).
	DefaultRangeMaxCacheBytes int64 = 4 << 20
)

// ErrRangeNotSupported is returned when the S3-compatible endpoint rejects or
// ignores HTTP Range requests (e.g. HTTP 405/501 or HTTP 200 full body without
// Content-Range).
var ErrRangeNotSupported = errors.New("s3: server does not support HTTP Range requests")

type httpStatusCoder interface {
	HTTPStatusCode() int
}

// DownloadRange fetches the inclusive byte range [start, end] from key.
// If the server ignores Range and responds without a valid Content-Range header,
// DownloadRange closes the response immediately and returns ErrRangeNotSupported.
func (c *Client) DownloadRange(ctx context.Context, key string, start, end int64) ([]byte, error) {
	data, _, err := c.downloadRange(ctx, key, start, end)
	return data, err
}

func (c *Client) downloadRange(ctx context.Context, key string, start, end int64) ([]byte, int64, error) {
	if c == nil || c.client == nil {
		return nil, 0, errors.New("s3: nil client")
	}
	if start < 0 || end < start {
		return nil, 0, fmt.Errorf("s3: invalid byte range %d-%d", start, end)
	}
	out, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", start, end)),
	})
	if err != nil {
		var sc httpStatusCoder
		if errors.As(err, &sc) {
			code := sc.HTTPStatusCode()
			if code == http.StatusMethodNotAllowed || code == http.StatusNotImplemented {
				return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w (%v)", key, start, end, ErrRangeNotSupported, err)
			}
		}
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w", key, start, end, err)
	}
	defer out.Body.Close()

	contentRange := strings.TrimSpace(aws.ToString(out.ContentRange))
	if contentRange == "" {
		// Server returned HTTP 200 full body instead of HTTP 206 Partial Content.
		// Do not drain a potentially huge body.
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w (missing Content-Range)", key, start, end, ErrRangeNotSupported)
	}
	gotStart, gotEnd, total, ok := parseContentRange(contentRange)
	if !ok || gotStart != start || gotEnd > end {
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w (unexpected Content-Range %q)", key, start, end, ErrRangeNotSupported, contentRange)
	}
	wantLen := gotEnd - gotStart + 1
	if wantLen <= 0 || wantLen > end-start+1 {
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: invalid Content-Range length %d", key, start, end, wantLen)
	}

	buf := make([]byte, wantLen)
	if _, err := io.ReadFull(out.Body, buf); err != nil {
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w", key, start, end, err)
	}
	// Trigger EOF on exact-length bodies so net/http reuses Keep-Alive connections,
	// and catch servers streaming more bytes than Content-Range declared.
	var extra [1]byte
	if n, err := out.Body.Read(extra[:]); n > 0 {
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w (body exceeded Content-Range)", key, start, end, ErrRangeNotSupported)
	} else if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, fmt.Errorf("s3 range %s [%d-%d]: %w", key, start, end, err)
	}
	return buf, total, nil
}

// parseContentRange parses RFC 9110 "bytes <start>-<end>/<total|*>" headers.
func parseContentRange(header string) (start, end, total int64, ok bool) {
	s := strings.TrimSpace(header)
	if len(s) < 6 || !strings.EqualFold(s[:6], "bytes ") {
		return 0, 0, 0, false
	}
	s = strings.TrimSpace(s[6:])
	rangePart, totalPart, found := strings.Cut(s, "/")
	if !found {
		return 0, 0, 0, false
	}
	startStr, endStr, found := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !found {
		return 0, 0, 0, false
	}
	var err error
	start, err = strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, 0, false
	}
	end, err = strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || end < start {
		return 0, 0, 0, false
	}
	totalPart = strings.TrimSpace(totalPart)
	if totalPart == "*" {
		return start, end, -1, true
	}
	total, err = strconv.ParseInt(totalPart, 10, 64)
	if err != nil || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

// RangeReaderOptions configures a RangeReaderAt instance.
type RangeReaderOptions struct {
	// Size optionally supplies the known object size in bytes. When <= 0,
	// NewRangeReaderAtWithOptions queries the size via HeadObject.
	Size int64
	// BlockSize is the block/tail window size fetched per HTTP Range request.
	// Defaults to DefaultRangeBlockSize (256 KiB).
	BlockSize int64
	// MaxCacheBytes caps the RAM held by the LRU block cache (excluding the
	// immutable tail prefetch window). Defaults to DefaultRangeMaxCacheBytes (4 MiB).
	MaxCacheBytes int64
	// DisableTail skips the initial tail-window prefetch when true.
	DisableTail bool
}

type rangeCacheEntry struct {
	blockIdx int64
	data     []byte
}

type rangeBlockFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// RangeReaderAt implements io.ReaderAt over an S3 object using HTTP Range GETs,
// a prefetched tail window (covering ZIP EOCD/CD, DMG koly/CodeSignature, and
// PKG XAR trailers in one request), and a bounded concurrency-safe LRU block cache.
type RangeReaderAt struct {
	ctx       context.Context
	client    *Client
	key       string
	size      int64
	blockSize int64
	maxBlocks int

	// Immutable tail window prefetched during construction.
	tailStart int64
	tail      []byte

	mu       sync.Mutex
	cache    map[int64]*list.Element
	lru      *list.List
	inflight map[int64]*rangeBlockFlight

	bytesFetched atomic.Int64
	requests     atomic.Int64

	errMu   sync.Mutex
	lastErr error
}

// NewRangeReaderAt opens an S3 object for random-access reads with default
// 256 KiB blocks, 4 MiB bounded LRU cache, and tail prefetch enabled.
// When knownSize <= 0, the object size is resolved via HeadObject.
func NewRangeReaderAt(ctx context.Context, c *Client, key string, knownSize int64) (*RangeReaderAt, error) {
	return NewRangeReaderAtWithOptions(ctx, c, key, RangeReaderOptions{Size: knownSize})
}

// NewRangeReaderAtWithOptions opens an S3 object for random-access Range reads.
func NewRangeReaderAtWithOptions(ctx context.Context, c *Client, key string, opts RangeReaderOptions) (*RangeReaderAt, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("s3: nil client")
	}
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("s3: empty object key")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultRangeBlockSize
	}
	maxCache := opts.MaxCacheBytes
	if maxCache <= 0 {
		maxCache = DefaultRangeMaxCacheBytes
	}
	maxBlocks := int(maxCache / blockSize)
	if maxBlocks < 1 {
		maxBlocks = 1
	}

	usedHint := opts.Size > 0
	size := opts.Size
	if size <= 0 {
		s, err := c.Size(ctx, key)
		if err != nil {
			return nil, err
		}
		size = s
	}

	r := &RangeReaderAt{
		ctx:       ctx,
		client:    c,
		key:       key,
		size:      size,
		blockSize: blockSize,
		maxBlocks: maxBlocks,
		cache:     make(map[int64]*list.Element, maxBlocks),
		lru:       list.New(),
		inflight:  make(map[int64]*rangeBlockFlight),
	}

	if !opts.DisableTail && size > 0 {
		if err := r.prefetchTail(); err != nil {
			// If a caller-supplied size hint was larger than the actual object,
			// S3 responds with 416; probe HeadObject once and retry tail prefetch.
			var sc httpStatusCoder
			if usedHint && errors.As(err, &sc) && sc.HTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable {
				if realSize, headErr := c.Size(ctx, key); headErr == nil && realSize > 0 && realSize != r.size {
					r.size = realSize
					if retryErr := r.prefetchTail(); retryErr == nil {
						return r, nil
					}
				}
			}
			return nil, err
		}
	}
	return r, nil
}

func (r *RangeReaderAt) prefetchTail() error {
	tailStart := max(int64(0), r.size-r.blockSize)
	data, total, err := r.client.downloadRange(r.ctx, r.key, tailStart, r.size-1)
	if err != nil {
		return err
	}
	r.requests.Add(1)
	r.bytesFetched.Add(int64(len(data)))

	// If caller provided a stale knownSize, reconcile with the authoritative
	// total size reported by Content-Range and re-fetch the real tail once.
	if total > 0 && total != r.size {
		r.size = total
		tailStart = max(int64(0), r.size-r.blockSize)
		data, _, err = r.client.downloadRange(r.ctx, r.key, tailStart, r.size-1)
		if err != nil {
			return err
		}
		r.requests.Add(1)
		r.bytesFetched.Add(int64(len(data)))
	}
	wantLen := r.size - tailStart
	if int64(len(data)) != wantLen {
		return fmt.Errorf("s3 range %s tail [%d-%d]: short read (%d/%d bytes)", r.key, tailStart, r.size-1, len(data), wantLen)
	}
	r.tailStart = tailStart
	r.tail = data
	return nil
}

// Size returns the total object size in bytes.
func (r *RangeReaderAt) Size() int64 { return r.size }

// BytesFetched returns the cumulative network payload bytes transferred via Range GETs.
func (r *RangeReaderAt) BytesFetched() int64 { return r.bytesFetched.Load() }

// Requests returns the cumulative number of Range GET HTTP requests issued.
func (r *RangeReaderAt) Requests() int64 { return r.requests.Load() }

// CachedBlocks returns the current number of blocks retained in the LRU cache.
func (r *RangeReaderAt) CachedBlocks() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lru.Len()
}

// Err returns the first non-EOF I/O error observed by ReadAt, if any.
// Callers that pass RangeReaderAt to parsers that swallow read errors can check
// Err to distinguish a genuine missing artifact from a transient Range failure.
func (r *RangeReaderAt) Err() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.lastErr
}

func (r *RangeReaderAt) recordErr(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	r.errMu.Lock()
	if r.lastErr == nil {
		r.lastErr = err
	}
	r.errMu.Unlock()
}

// ReadAt reads len(p) bytes starting at byte offset off, fulfilling reads from
// the prefetched tail window or bounded LRU block cache before issuing Range GETs.
func (r *RangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("s3: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}

	copied := 0
	pos := off
	tailEnd := r.tailStart + int64(len(r.tail))

	for copied < len(p) && pos < r.size {
		if len(r.tail) > 0 && pos >= r.tailStart && pos < tailEnd {
			n := copy(p[copied:], r.tail[pos-r.tailStart:])
			copied += n
			pos += int64(n)
			continue
		}

		blockIdx := pos / r.blockSize
		block, err := r.loadBlock(blockIdx)
		if err != nil {
			r.recordErr(err)
			return copied, err
		}
		blockOff := pos - blockIdx*r.blockSize
		if blockOff < 0 || blockOff >= int64(len(block)) {
			err := io.ErrUnexpectedEOF
			r.recordErr(err)
			return copied, err
		}
		n := copy(p[copied:], block[blockOff:])
		copied += n
		pos += int64(n)
	}

	if copied < len(p) {
		return copied, io.EOF
	}
	return copied, nil
}

func (r *RangeReaderAt) loadBlock(blockIdx int64) ([]byte, error) {
	r.mu.Lock()
	if elem, ok := r.cache[blockIdx]; ok {
		r.lru.MoveToFront(elem)
		data := elem.Value.(*rangeCacheEntry).data
		r.mu.Unlock()
		return data, nil
	}
	if fl, ok := r.inflight[blockIdx]; ok {
		r.mu.Unlock()
		select {
		case <-fl.done:
			return fl.data, fl.err
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		}
	}
	fl := &rangeBlockFlight{done: make(chan struct{})}
	r.inflight[blockIdx] = fl
	r.mu.Unlock()

	start := blockIdx * r.blockSize
	end := min(start+r.blockSize-1, r.size-1)
	data, total, err := r.client.downloadRange(r.ctx, r.key, start, end)
	if err == nil {
		r.requests.Add(1)
		r.bytesFetched.Add(int64(len(data)))
		if total > 0 && total != r.size {
			err = fmt.Errorf("s3 range %s: object size changed from %d to %d", r.key, r.size, total)
		} else if int64(len(data)) != end-start+1 {
			err = fmt.Errorf("s3 range %s [%d-%d]: short read (%d/%d bytes)", r.key, start, end, len(data), end-start+1)
		}
	}

	r.mu.Lock()
	delete(r.inflight, blockIdx)
	if err == nil {
		if elem, ok := r.cache[blockIdx]; ok {
			r.lru.MoveToFront(elem)
		} else {
			elem = r.lru.PushFront(&rangeCacheEntry{blockIdx: blockIdx, data: data})
			r.cache[blockIdx] = elem
			for r.lru.Len() > r.maxBlocks {
				oldest := r.lru.Back()
				r.lru.Remove(oldest)
				delete(r.cache, oldest.Value.(*rangeCacheEntry).blockIdx)
			}
		}
	}
	fl.data = data
	fl.err = err
	close(fl.done)
	r.mu.Unlock()
	return data, err
}
