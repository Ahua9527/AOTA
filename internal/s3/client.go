package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	maxClientCacheEntries   = 16
	multipartThreshold      = 16 << 20 // 16 MiB
	multipartPartSize       = 8 << 20  // 8 MiB
	multipartMaxParts       = 10000
	multipartWorkers        = 6
	maxPutObjectSize        = 5 << 30 // 5 GiB S3 single-PUT limit
	deleteObjectsBatchLimit = 1000
	deleteFallbackWorkers   = 12
)

var errMultipartUnsupported = errors.New("s3 multipart upload unsupported")

type clientCacheKey struct {
	endpoint string
	bucket   string
	region   string
	credHash [32]byte
}

var (
	clientCacheMu           sync.RWMutex
	clientCache             = make(map[clientCacheKey]*Client, maxClientCacheEntries)
	clientCacheOrder        []clientCacheKey
	sharedHTTPClient        = &http.Client{Transport: newSharedTransport()}
	defaultEndpointResolver = s3.NewDefaultEndpointResolverV2()
)

func newSharedTransport() *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	}
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}

type Client struct {
	client                 *s3.Client
	presign                *s3.PresignClient
	endpoint               string
	bucket                 string
	cacheKey               string
	isHTTPS                bool
	batchDeleteUnsupported atomic.Bool
}

// unsignedAcceptEncodingSigner wraps SigV4 signing so Accept-Encoding is never
// included in SignedHeaders while still being sent on the wire (e.g. "identity"
// to disable transparent gzip decoding). Google Front End (GFE) may rewrite
// Accept-Encoding before GCS verifies SigV4, causing 403 SignatureDoesNotMatch
// if Accept-Encoding is signed.
type unsignedAcceptEncodingSigner struct {
	signer v4.HTTPSigner
}

func (s unsignedAcceptEncodingSigner) SignHTTP(
	ctx context.Context,
	creds aws.Credentials,
	r *http.Request,
	payloadHash, service, region string,
	signingTime time.Time,
	optFns ...func(*v4.SignerOptions),
) error {
	if ae, ok := r.Header["Accept-Encoding"]; ok {
		delete(r.Header, "Accept-Encoding")
		defer func() {
			r.Header["Accept-Encoding"] = ae
		}()
	}
	return s.signer.SignHTTP(ctx, creds, r, payloadHash, service, region, signingTime, optFns...)
}

func (c *Client) Endpoint() string { return c.endpoint }
func (c *Client) Bucket() string   { return c.bucket }

// CacheKey returns an opaque, secret-free identifier for this client's
// endpoint, bucket, region, and credentials so callers can scope derived
// caches (such as presigned URLs) without retaining secret keys.
func (c *Client) CacheKey() string { return c.cacheKey }

func s3Region() string {
	if region := strings.TrimSpace(os.Getenv("AOTA_S3_REGION")); region != "" {
		return region
	}
	return "auto"
}

func isGCSEndpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "storage.googleapis.com" ||
		host == "storage.mtls.googleapis.com" ||
		strings.HasSuffix(host, ".storage.googleapis.com")
}

func hashCredentials(accessKey, secretKey string) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(accessKey)))
	h.Write(lenBuf[:])
	h.Write([]byte(accessKey))
	h.Write([]byte{0})
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(secretKey)))
	h.Write(lenBuf[:])
	h.Write([]byte(secretKey))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func computeClientCacheID(k clientCacheKey) string {
	h := sha256.New()
	var lenBuf [8]byte
	for _, s := range []string{k.endpoint, k.bucket, k.region} {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	h.Write(k.credHash[:])
	return hex.EncodeToString(h.Sum(nil))
}

func isHTTPSEndpoint(endpoint string) bool {
	return len(endpoint) >= 8 && strings.EqualFold(endpoint[:8], "https://")
}

// Target identifies the bucket a client for endpoint and bucket sends its
// requests to: the URL the SDK resolves for them, with the scheme and host in
// lower case and the scheme's default port dropped. An IPv6 zone keeps its
// case, as interface names are case-sensitive. The path stays as the SDK sends
// it, so "/gateway" and "/gateway/" match but "/gateway//" and "/Gateway" do not.
func Target(endpoint, bucket string) (string, error) {
	// Delegate S3Express (--x-s3) and ARN buckets to the SDK's endpoint rules
	// without constructing a full S3 client.
	if strings.HasSuffix(bucket, "--x-s3") || strings.HasPrefix(bucket, "arn:") {
		region := s3Region()
		resolved, err := defaultEndpointResolver.ResolveEndpoint(context.Background(), s3.EndpointParameters{
			Bucket: aws.String(bucket), Region: aws.String(region), Endpoint: aws.String(endpoint), ForcePathStyle: aws.Bool(true),
		})
		if err != nil {
			return "", err
		}
		return normalizeTargetURI(resolved.URI), nil
	}

	u, err := url.Parse(endpoint)
	if err != nil || u.RawQuery != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("endpoint rule error, Custom endpoint `%s` was not a valid URI", endpoint)
	}
	normalizedPath := u.Path
	if !strings.HasPrefix(normalizedPath, "/") {
		normalizedPath = "/" + normalizedPath
	}
	if !strings.HasSuffix(normalizedPath, "/") {
		normalizedPath += "/"
	}

	var resolved url.URL
	if !strings.ContainsAny(normalizedPath, "%?#") && isUnreservedBucket(bucket) {
		resolved = url.URL{
			Scheme: u.Scheme,
			Host:   u.Host,
			Path:   normalizedPath + bucket,
		}
	} else {
		authority := strings.ReplaceAll(u.Host, "%", "%25")
		uriString := u.Scheme + "://" + authority + normalizedPath + uriEncodeRFC3986(bucket)
		parsed, err := url.Parse(uriString)
		if err != nil {
			return "", fmt.Errorf("failed to parse uri: %s", uriString)
		}
		resolved = *parsed
	}
	return normalizeTargetURI(resolved), nil
}

func normalizeTargetURI(u url.URL) string {
	port := u.Port()
	host, zone, _ := strings.Cut(u.Hostname(), "%")
	if u.Host = strings.ToLower(host); zone != "" {
		u.Host += "%" + zone
	}
	if port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		u.Host = net.JoinHostPort(u.Host, port)
	} else if strings.Contains(u.Host, ":") {
		u.Host = "[" + u.Host + "]"
	}
	return u.String()
}

func isUnreservedBucket(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isRFC3986Unreserved(s[i]) {
			return false
		}
	}
	return true
}

func isRFC3986Unreserved(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}

func uriEncodeRFC3986(input string) string {
	var out strings.Builder
	out.Grow(len(input))
	for _, c := range []byte(input) {
		if isRFC3986Unreserved(c) {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "%%%X", c)
	}
	return out.String()
}

func NewClient(endpoint, bucket, accessKey, secretKey string) *Client {
	region := s3Region()
	key := clientCacheKey{
		endpoint: endpoint,
		bucket:   bucket,
		region:   region,
		credHash: hashCredentials(accessKey, secretKey),
	}

	clientCacheMu.RLock()
	if c, ok := clientCache[key]; ok {
		clientCacheMu.RUnlock()
		return c
	}
	clientCacheMu.RUnlock()

	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()
	if c, ok := clientCache[key]; ok {
		return c
	}

	cfg := aws.Config{
		Region:                     region,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		HTTPClient:                 sharedHTTPClient,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	sdkClient := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		if o.HTTPSignerV4 != nil {
			o.HTTPSignerV4 = unsignedAcceptEncodingSigner{signer: o.HTTPSignerV4}
		}
	})
	c := &Client{
		client:   sdkClient,
		presign:  s3.NewPresignClient(sdkClient),
		endpoint: endpoint,
		bucket:   bucket,
		cacheKey: computeClientCacheID(key),
		isHTTPS:  isHTTPSEndpoint(endpoint),
	}
	if isGCSEndpoint(endpoint) {
		c.batchDeleteUnsupported.Store(true)
	}

	if len(clientCache) >= maxClientCacheEntries && len(clientCacheOrder) > 0 {
		oldest := clientCacheOrder[0]
		clientCacheOrder = clientCacheOrder[1:]
		delete(clientCache, oldest)
	}
	clientCache[key] = c
	clientCacheOrder = append(clientCacheOrder, key)
	return c
}

func (c *Client) PresignDownload(ctx context.Context, key, disposition string, ttl time.Duration) (string, error) {
	input := &s3.GetObjectInput{Bucket: aws.String(c.bucket), Key: aws.String(key)}
	if disposition != "" {
		input.ResponseContentDisposition = aws.String(disposition)
	}
	result, err := c.presign.PresignGetObject(ctx, input, func(o *s3.PresignOptions) {
		o.Expires = ttl
	})
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

func (c *Client) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := c.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	return object.Body, nil
}

func (c *Client) Upload(ctx context.Context, key string, body io.Reader, contentType string) error {
	if ra, offset, size, ok := readerAtWithSize(body); ok && size >= multipartThreshold {
		err := c.uploadMultipart(ctx, key, ra, offset, size, contentType)
		if err == nil {
			return nil
		}
		if size <= maxPutObjectSize && errors.Is(err, errMultipartUnsupported) {
			return c.putObject(ctx, key, io.NewSectionReader(ra, offset, size), size, contentType)
		}
		return err
	}
	return c.putObject(ctx, key, body, -1, contentType)
}

func (c *Client) putObject(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	in := &s3.PutObjectInput{
		Bucket:      aws.String(c.bucket),
		Key:         aws.String(key),
		Body:        body,
		ContentType: aws.String(contentType),
	}
	if size >= 0 {
		in.ContentLength = aws.Int64(size)
	}
	var opts []func(*s3.Options)
	if !c.isHTTPS {
		if _, seekable := body.(io.ReadSeeker); !seekable {
			opts = append(opts, s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
		}
	}
	_, err := c.client.PutObject(ctx, in, opts...)
	if err != nil {
		return fmt.Errorf("s3 upload %s: %w", key, err)
	}
	return nil
}

func readerAtWithSize(r io.Reader) (io.ReaderAt, int64, int64, bool) {
	ra, ok := r.(io.ReaderAt)
	if !ok {
		return nil, 0, 0, false
	}
	if rs, ok := r.(io.Seeker); ok {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, 0, 0, false
		}
		if st, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
			if info, err := st.Stat(); err == nil && info.Mode().IsRegular() {
				if info.Size() >= cur {
					return ra, cur, info.Size() - cur, true
				}
			}
		}
		if sz, ok := r.(interface{ Size() int64 }); ok {
			if total := sz.Size(); total >= cur {
				return ra, cur, total - cur, true
			}
		}
		end, err := rs.Seek(0, io.SeekEnd)
		if err != nil {
			return nil, 0, 0, false
		}
		if _, err := rs.Seek(cur, io.SeekStart); err != nil {
			return nil, 0, 0, false
		}
		if end >= cur {
			return ra, cur, end - cur, true
		}
		return nil, 0, 0, false
	}
	if st, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := st.Stat(); err == nil && info.Mode().IsRegular() {
			return ra, 0, info.Size(), true
		}
	}
	if sz, ok := r.(interface{ Size() int64 }); ok {
		if total := sz.Size(); total >= 0 {
			return ra, 0, total, true
		}
	}
	return nil, 0, 0, false
}

func readExactAt(ra io.ReaderAt, buf []byte, off int64) error {
	var total int
	for total < len(buf) {
		n, err := ra.ReadAt(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if err == io.EOF && total == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func (c *Client) uploadMultipart(ctx context.Context, key string, ra io.ReaderAt, baseOffset, size int64, contentType string) error {
	partSize := int64(multipartPartSize)
	if need := (size + multipartMaxParts - 1) / multipartMaxParts; need > partSize {
		partSize = ((need + (1 << 20) - 1) / (1 << 20)) * (1 << 20)
	}
	numParts := int((size + partSize - 1) / partSize)

	uploadID, err := c.CreateMultipartUpload(ctx, key, contentType)
	if err != nil {
		if isUnsupportedMultipartStatus(s3HTTPStatusCode(err)) {
			return fmt.Errorf("%w: %v", errMultipartUnsupported, err)
		}
		return err
	}
	if uploadID == "" {
		return errMultipartUnsupported
	}

	abort := func() {
		abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer abortCancel()
		_ = c.AbortMultipartUpload(abortCtx, key, uploadID)
	}

	type partJob struct {
		partNumber int32
		offset     int64
		length     int64
	}
	jobs := make(chan partJob, numParts)
	for i := 0; i < numParts; i++ {
		off := int64(i) * partSize
		length := partSize
		if rem := size - off; rem < length {
			length = rem
		}
		jobs <- partJob{
			partNumber: int32(i + 1),
			offset:     baseOffset + off,
			length:     length,
		}
	}
	close(jobs)

	etags := make([]string, numParts)
	partCtx, cancelParts := context.WithCancel(ctx)
	defer cancelParts()

	var (
		firstErr error
		errOnce  sync.Once
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancelParts()
		})
	}

	workers := min(multipartWorkers, numParts)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// On plain HTTP, AWS SDK v2 computes a SHA-256 payload hash before
			// sending and rewinds the body, which would read an io.SectionReader
			// from disk twice. Buffering each part once per worker guarantees a
			// single disk read while keeping HTTPS zero-copy via SectionReader.
			var buf []byte
			if !c.isHTTPS {
				buf = make([]byte, partSize)
			}
			for job := range jobs {
				if partCtx.Err() != nil {
					return
				}
				var partBody io.Reader
				if c.isHTTPS {
					partBody = io.NewSectionReader(ra, job.offset, job.length)
				} else {
					slice := buf[:job.length]
					if err := readExactAt(ra, slice, job.offset); err != nil {
						recordErr(fmt.Errorf("read part %d: %w", job.partNumber, err))
						return
					}
					partBody = bytes.NewReader(slice)
				}
				out, err := c.client.UploadPart(partCtx, &s3.UploadPartInput{
					Bucket:        aws.String(c.bucket),
					Key:           aws.String(key),
					UploadId:      aws.String(uploadID),
					PartNumber:    aws.Int32(job.partNumber),
					Body:          partBody,
					ContentLength: aws.Int64(job.length),
				})
				if err != nil {
					if status := s3HTTPStatusCode(err); status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
						recordErr(fmt.Errorf("%w: %v", errMultipartUnsupported, err))
					} else {
						recordErr(fmt.Errorf("upload part %d: %w", job.partNumber, err))
					}
					return
				}
				etag := aws.ToString(out.ETag)
				if etag == "" {
					recordErr(fmt.Errorf("upload part %d: missing ETag", job.partNumber))
					return
				}
				etags[job.partNumber-1] = etag
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		abort()
		if errors.Is(firstErr, errMultipartUnsupported) {
			return firstErr
		}
		return fmt.Errorf("s3 upload %s: %w", key, firstErr)
	}
	if err := c.CompleteMultipartUpload(ctx, key, uploadID, etags); err != nil {
		abort()
		return err
	}
	return nil
}

// CreateMultipartUpload starts a multipart upload and returns its upload ID.
func (c *Client) CreateMultipartUpload(ctx context.Context, key, contentType string) (string, error) {
	out, err := c.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(c.bucket), Key: aws.String(key), ContentType: aws.String(contentType),
	})
	if err != nil {
		return "", fmt.Errorf("s3 create multipart upload %s: %w", key, err)
	}
	return aws.ToString(out.UploadId), nil
}

// PresignUploadPart returns a URL a client can PUT one part to.
func (c *Client) PresignUploadPart(ctx context.Context, key, uploadID string, part int32, ttl time.Duration) (string, error) {
	result, err := c.presign.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(c.bucket), Key: aws.String(key), UploadId: aws.String(uploadID), PartNumber: aws.Int32(part),
	}, func(o *s3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

// normalizePartETag ensures an ETag passed to CompleteMultipartUpload is
// enclosed in double quotes as required by strict S3 XML APIs such as GCS.
func normalizePartETag(etag string) string {
	s := strings.TrimSpace(etag)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "W/\"") || (len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"') {
		return s
	}
	return `"` + s + `"`
}

// CompleteMultipartUpload joins the parts, given as ETags in part order.
func (c *Client) CompleteMultipartUpload(ctx context.Context, key, uploadID string, etags []string) error {
	parts := make([]types.CompletedPart, len(etags))
	for i, etag := range etags {
		parts[i] = types.CompletedPart{ETag: aws.String(normalizePartETag(etag)), PartNumber: aws.Int32(int32(i + 1))}
	}
	_, err := c.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(c.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return fmt.Errorf("s3 complete multipart upload %s: %w", key, err)
	}
	return nil
}

func (c *Client) AbortMultipartUpload(ctx context.Context, key, uploadID string) error {
	_, err := c.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String(c.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
	})
	return err
}

// Size returns the stored size of an object.
func (c *Client) Size(ctx context.Context, key string) (int64, error) {
	out, err := c.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.bucket), Key: aws.String(key)})
	if err != nil {
		return 0, fmt.Errorf("s3 head %s: %w", key, err)
	}
	return aws.ToInt64(out.ContentLength), nil
}

func (c *Client) Delete(ctx context.Context, key string) error {
	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(c.bucket), Key: aws.String(key),
	})
	if err != nil && isNoSuchKeyError(err) {
		return nil
	}
	return err
}

// DeleteObjects deletes up to 1,000 keys per S3 DeleteObjects API call and
// returns the keys confirmed deleted along with the first error encountered.
// If the S3 endpoint does not support DeleteObjects (HTTP 400/404/405/501 or
// an empty non-S3 response), it falls back to bounded concurrent single Delete
// calls so minimal mocks and older S3-compatible stores continue to work.
func (c *Client) DeleteObjects(ctx context.Context, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	unique := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	if len(unique) == 1 {
		if err := c.Delete(ctx, unique[0]); err != nil {
			return nil, err
		}
		return unique, nil
	}

	deleted := make([]string, 0, len(unique))
	var firstErr error
	useSingleDelete := c.batchDeleteUnsupported.Load()

	for i := 0; i < len(unique); i += deleteObjectsBatchLimit {
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
		end := min(i+deleteObjectsBatchLimit, len(unique))
		chunk := unique[i:end]

		if useSingleDelete {
			del, err := c.deleteObjectsFallback(ctx, chunk)
			deleted = append(deleted, del...)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			continue
		}

		objs := make([]types.ObjectIdentifier, len(chunk))
		for j, k := range chunk {
			objs[j] = types.ObjectIdentifier{Key: aws.String(k)}
		}
		out, err := c.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(c.bucket),
			Delete: &types.Delete{
				Objects: objs,
				Quiet:   aws.Bool(false),
			},
		})
		if err != nil {
			if isUnsupportedDeleteObjectsStatus(s3HTTPStatusCode(err)) {
				useSingleDelete = true
				c.batchDeleteUnsupported.Store(true)
				del, fbErr := c.deleteObjectsFallback(ctx, chunk)
				deleted = append(deleted, del...)
				if fbErr != nil && firstErr == nil {
					firstErr = fbErr
				}
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("s3 delete objects: %w", err)
			}
			break
		}
		if len(out.Deleted) == 0 && len(out.Errors) == 0 {
			useSingleDelete = true
			c.batchDeleteUnsupported.Store(true)
			del, fbErr := c.deleteObjectsFallback(ctx, chunk)
			deleted = append(deleted, del...)
			if fbErr != nil && firstErr == nil {
				firstErr = fbErr
			}
			continue
		}
		seenDeleted := make(map[string]struct{}, len(out.Deleted)+len(out.Errors))
		for _, d := range out.Deleted {
			if k := aws.ToString(d.Key); k != "" {
				if _, dup := seenDeleted[k]; !dup {
					seenDeleted[k] = struct{}{}
					deleted = append(deleted, k)
				}
			}
		}
		var realErrors []types.Error
		for _, e := range out.Errors {
			k := aws.ToString(e.Key)
			if strings.EqualFold(aws.ToString(e.Code), "NoSuchKey") && k != "" {
				if _, dup := seenDeleted[k]; !dup {
					seenDeleted[k] = struct{}{}
					deleted = append(deleted, k)
				}
				continue
			}
			realErrors = append(realErrors, e)
		}
		if len(realErrors) > 0 && firstErr == nil {
			e0 := realErrors[0]
			firstErr = fmt.Errorf("s3 delete objects: %d failed (first %s: %s %s)",
				len(realErrors), aws.ToString(e0.Key), aws.ToString(e0.Code), aws.ToString(e0.Message))
		}
	}
	return deleted, firstErr
}

func (c *Client) deleteObjectsFallback(ctx context.Context, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	jobs := make(chan int, len(keys))
	for i := range keys {
		jobs <- i
	}
	close(jobs)

	okFlags := make([]bool, len(keys))
	var (
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	workers := min(deleteFallbackWorkers, len(keys))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					errMu.Unlock()
					return
				}
				if err := c.Delete(ctx, keys[idx]); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					continue
				}
				okFlags[idx] = true
			}
		}()
	}
	wg.Wait()

	deleted := make([]string, 0, len(keys))
	for i, ok := range okFlags {
		if ok {
			deleted = append(deleted, keys[i])
		}
	}
	return deleted, firstErr
}

type httpStatusCoder interface {
	HTTPStatusCode() int
}

type apiErrorCoder interface {
	ErrorCode() string
}

func s3HTTPStatusCode(err error) int {
	var sc httpStatusCoder
	if errors.As(err, &sc) {
		return sc.HTTPStatusCode()
	}
	return 0
}

// isNoSuchKeyError reports whether err is a NoSuchKey object-not-found error
// (e.g. returned by Google Cloud Storage XML API on DELETE of an already-absent
// key). NoSuchBucket and other 404 responses return false so misconfigurations
// remain visible.
func isNoSuchKeyError(err error) bool {
	var ae apiErrorCoder
	return errors.As(err, &ae) && strings.EqualFold(ae.ErrorCode(), "NoSuchKey")
}

func isUnsupportedDeleteObjectsStatus(status int) bool {
	return status == http.StatusBadRequest ||
		status == http.StatusNotFound ||
		status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

func isUnsupportedMultipartStatus(status int) bool {
	return status == http.StatusBadRequest ||
		status == http.StatusForbidden ||
		status == http.StatusNotFound ||
		status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

// List returns every object key that starts with prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	pages := s3.NewListObjectsV2Paginator(c.client, &s3.ListObjectsV2Input{Bucket: aws.String(c.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("s3 list %s: %w", prefix, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}

func (c *Client) HeadObject(ctx context.Context, key string) (bool, error) {
	_, err := c.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.bucket), Key: aws.String(key)})
	return err == nil, nil
}
