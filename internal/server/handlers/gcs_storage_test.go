package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	aotaclient "github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	handlerGCSBucket    = "aota-gcs-bucket"
	handlerGCSAccessKey = "GOOG1EHANDLERTESTKEY987654"
	handlerGCSSecretKey = "handler-gcs-hmac-secret-test-key-0123456789"
)

type gcsHandlerMockObj struct {
	data        []byte
	contentType string
	etag        string
}

type gcsHandlerMockPart struct {
	data []byte
	etag string
}

type gcsHandlerMockUpload struct {
	key         string
	contentType string
	parts       map[int]gcsHandlerMockPart
}

// strictHandlerGCSServer enforces GCS XML API rules for end-to-end handler tests:
//   - Rejects POST /<bucket>?delete with 501 NotImplemented
//   - Rejects aws-chunked, STREAMING-*, x-amz-checksum-*, x-amz-sdk-checksum-algorithm
//   - Rejects SignedHeaders containing accept-encoding (GFE rewrite simulation)
//   - Verifies SigV4 on both Authorization header and presigned URLs
//   - Requires quoted ETags in CompleteMultipartUpload
//   - Returns 404 NoSuchKey on DELETE of a missing object
//   - Supports response-content-disposition, HTTP Range (206), ListObjectsV2, and x-goog-hash
type strictHandlerGCSServer struct {
	srv       *httptest.Server
	bucket    string
	accessKey string
	secretKey string

	mu        sync.Mutex
	objects   map[string]gcsHandlerMockObj
	uploads   map[string]*gcsHandlerMockUpload
	nextUpID  int
	rejectErr []string

	batchDeleteCalls  atomic.Int64
	singleDeleteCalls atomic.Int64
	rangeCalls        atomic.Int64
}

func newStrictHandlerGCSServer(t *testing.T) *strictHandlerGCSServer {
	t.Helper()
	m := &strictHandlerGCSServer{
		bucket:    handlerGCSBucket,
		accessKey: handlerGCSAccessKey,
		secretKey: handlerGCSSecretKey,
		objects:   make(map[string]gcsHandlerMockObj),
		uploads:   make(map[string]*gcsHandlerMockUpload),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *strictHandlerGCSServer) url() string { return m.srv.URL }

func (m *strictHandlerGCSServer) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok
}

func (m *strictHandlerGCSServer) get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), obj.data...), true
}

func (m *strictHandlerGCSServer) put(key string, data []byte, contentType string) {
	md5Sum := md5.Sum(data)
	m.mu.Lock()
	m.objects[key] = gcsHandlerMockObj{
		data:        append([]byte(nil), data...),
		contentType: contentType,
		etag:        `"` + hex.EncodeToString(md5Sum[:]) + `"`,
	}
	m.mu.Unlock()
}

func (m *strictHandlerGCSServer) assertNoRejects(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	errs := append([]string(nil), m.rejectErr...)
	m.mu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("strict GCS handler mock recorded protocol violations: %v", errs)
	}
}

func (m *strictHandlerGCSServer) recordReject(msg string) {
	m.mu.Lock()
	m.rejectErr = append(m.rejectErr, msg)
	m.mu.Unlock()
}

func (m *strictHandlerGCSServer) writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>`)
	_ = xml.EscapeText(&b, []byte(code))
	b.WriteString(`</Code><Message>`)
	_ = xml.EscapeText(&b, []byte(msg))
	b.WriteString(`</Message></Error>`)
	_, _ = io.WriteString(w, b.String())
}

func handlerGCSHashHeader(data []byte) string {
	crc := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	crcBytes := []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)}
	md5Sum := md5.Sum(data)
	return fmt.Sprintf("crc32c=%s, md5=%s",
		base64.StdEncoding.EncodeToString(crcBytes),
		base64.StdEncoding.EncodeToString(md5Sum[:]))
}

func (m *strictHandlerGCSServer) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if r.Method == http.MethodPost && q.Has("delete") {
		m.batchDeleteCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		m.writeErr(w, http.StatusNotImplemented, "NotImplemented", "DeleteObjects not implemented on GCS XML API")
		return
	}

	for _, h := range []string{"Content-Encoding", "Transfer-Encoding"} {
		for _, v := range r.Header.Values(h) {
			if strings.Contains(strings.ToLower(v), "aws-chunked") {
				msg := fmt.Sprintf("forbidden %s=%q", h, v)
				m.recordReject(msg)
				_, _ = io.Copy(io.Discard, r.Body)
				m.writeErr(w, http.StatusBadRequest, "InvalidArgument", msg)
				return
			}
		}
	}
	if sha := strings.ToUpper(r.Header.Get("X-Amz-Content-Sha256")); strings.Contains(sha, "TRAILER") || strings.HasPrefix(sha, "STREAMING-") {
		msg := fmt.Sprintf("forbidden streaming payload hash %q", sha)
		m.recordReject(msg)
		_, _ = io.Copy(io.Discard, r.Body)
		m.writeErr(w, http.StatusBadRequest, "InvalidArgument", msg)
		return
	}
	for k := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-checksum-") || lk == "x-amz-sdk-checksum-algorithm" {
			msg := fmt.Sprintf("forbidden checksum header %q", k)
			m.recordReject(msg)
			_, _ = io.Copy(io.Discard, r.Body)
			m.writeErr(w, http.StatusBadRequest, "InvalidArgument", msg)
			return
		}
	}
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-checksum-") || lk == "x-amz-sdk-checksum-algorithm" {
			msg := fmt.Sprintf("forbidden checksum query %q", k)
			m.recordReject(msg)
			_, _ = io.Copy(io.Discard, r.Body)
			m.writeErr(w, http.StatusBadRequest, "InvalidArgument", msg)
			return
		}
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	if authErr := verifyHandlerGCSSigV4(r, body, m.accessKey, m.secretKey); authErr != "" {
		m.recordReject(authErr)
		m.writeErr(w, http.StatusForbidden, "SignatureDoesNotMatch", authErr)
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasSlash := strings.Cut(trimmed, "/")
	if bucket != m.bucket {
		m.writeErr(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}

	if r.Method == http.MethodGet && (!hasSlash || key == "") && q.Get("list-type") == "2" {
		m.mu.Lock()
		var keys []string
		prefix := q.Get("prefix")
		for k := range m.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		m.mu.Unlock()
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>`)
		_ = xml.EscapeText(&b, []byte(m.bucket))
		b.WriteString(`</Name><IsTruncated>false</IsTruncated>`)
		for _, k := range keys {
			b.WriteString(`<Contents><Key>`)
			_ = xml.EscapeText(&b, []byte(k))
			b.WriteString(`</Key></Contents>`)
		}
		b.WriteString(`</ListBucketResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, b.String())
		return
	}

	switch r.Method {
	case http.MethodPost:
		if q.Has("uploads") {
			m.mu.Lock()
			m.nextUpID++
			id := fmt.Sprintf("gcs-h-up-%d", m.nextUpID)
			m.uploads[id] = &gcsHandlerMockUpload{key: key, contentType: r.Header.Get("Content-Type"), parts: map[int]gcsHandlerMockPart{}}
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, m.bucket, key, id)
			return
		}
		if upID := q.Get("uploadId"); upID != "" {
			var req struct {
				Parts []struct {
					PartNumber int    `xml:"PartNumber"`
					ETag       string `xml:"ETag"`
				} `xml:"Part"`
			}
			if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
				m.writeErr(w, http.StatusBadRequest, "MalformedXML", "invalid CompleteMultipartUpload")
				return
			}
			m.mu.Lock()
			up, ok := m.uploads[upID]
			if !ok || up.key != key {
				m.mu.Unlock()
				m.writeErr(w, http.StatusNotFound, "NoSuchUpload", "no such upload")
				return
			}
			var out bytes.Buffer
			prev := 0
			for _, p := range req.Parts {
				if p.PartNumber <= prev {
					m.mu.Unlock()
					m.writeErr(w, http.StatusBadRequest, "InvalidPartOrder", "bad part order")
					return
				}
				prev = p.PartNumber
				if len(p.ETag) < 2 || p.ETag[0] != '"' || p.ETag[len(p.ETag)-1] != '"' {
					m.mu.Unlock()
					m.recordReject(fmt.Sprintf("unquoted ETag %q in CompleteMultipartUpload", p.ETag))
					m.writeErr(w, http.StatusBadRequest, "InvalidPart", "ETag must be quoted")
					return
				}
				part, exists := up.parts[p.PartNumber]
				if !exists || part.etag != p.ETag {
					m.mu.Unlock()
					m.writeErr(w, http.StatusBadRequest, "InvalidPart", "part mismatch")
					return
				}
				out.Write(part.data)
			}
			assembled := out.Bytes()
			sum := md5.Sum(assembled)
			finalETag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(sum[:]), len(req.Parts))
			m.objects[key] = gcsHandlerMockObj{data: assembled, contentType: up.contentType, etag: finalETag}
			delete(m.uploads, upID)
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.Header().Set("x-goog-hash", handlerGCSHashHeader(assembled))
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>`, m.bucket, key, finalETag)
			return
		}
		m.writeErr(w, http.StatusBadRequest, "InvalidRequest", "unsupported POST")
	case http.MethodPut:
		if upID := q.Get("uploadId"); upID != "" {
			if r.ContentLength < 0 {
				m.recordReject("UploadPart missing Content-Length")
				m.writeErr(w, http.StatusLengthRequired, "MissingContentLength", "Content-Length required")
				return
			}
			pn, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil || pn < 1 {
				m.writeErr(w, http.StatusBadRequest, "InvalidArgument", "bad partNumber")
				return
			}
			sum := md5.Sum(body)
			etag := `"` + hex.EncodeToString(sum[:]) + `"`
			m.mu.Lock()
			up, ok := m.uploads[upID]
			if !ok || up.key != key {
				m.mu.Unlock()
				m.writeErr(w, http.StatusNotFound, "NoSuchUpload", "no such upload")
				return
			}
			up.parts[pn] = gcsHandlerMockPart{data: append([]byte(nil), body...), etag: etag}
			m.mu.Unlock()
			w.Header().Set("ETag", etag)
			w.Header().Set("x-goog-hash", handlerGCSHashHeader(body))
			w.WriteHeader(http.StatusOK)
			return
		}
		m.put(key, body, r.Header.Get("Content-Type"))
		m.mu.Lock()
		etag := m.objects[key].etag
		m.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.Header().Set("x-goog-hash", handlerGCSHashHeader(body))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		m.mu.Lock()
		obj, ok := m.objects[key]
		m.mu.Unlock()
		if !ok {
			m.writeErr(w, http.StatusNotFound, "NoSuchKey", "key not found")
			return
		}
		if obj.contentType != "" {
			w.Header().Set("Content-Type", obj.contentType)
		}
		if disp := q.Get("response-content-disposition"); disp != "" {
			w.Header().Set("Content-Disposition", disp)
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("x-goog-hash", handlerGCSHashHeader(obj.data))
		if rng := r.Header.Get("Range"); rng != "" {
			m.rangeCalls.Add(1)
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			start, err1 := strconv.Atoi(parts[0])
			end, err2 := strconv.Atoi(parts[1])
			if err1 != nil || err2 != nil || start < 0 || start >= len(obj.data) || end < start {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(obj.data)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			if end >= len(obj.data) {
				end = len(obj.data) - 1
			}
			slice := obj.data[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj.data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	case http.MethodHead:
		m.mu.Lock()
		obj, ok := m.objects[key]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("x-goog-hash", handlerGCSHashHeader(obj.data))
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if upID := q.Get("uploadId"); upID != "" {
			m.mu.Lock()
			delete(m.uploads, upID)
			m.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		m.singleDeleteCalls.Add(1)
		m.mu.Lock()
		_, ok := m.objects[key]
		delete(m.objects, key)
		m.mu.Unlock()
		if !ok {
			m.writeErr(w, http.StatusNotFound, "NoSuchKey", "key not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		m.writeErr(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func verifyHandlerGCSSigV4(r *http.Request, body []byte, wantAK, secret string) string {
	esc := func(s string, slash bool) string {
		return string(appendAWSEscaped(make([]byte, 0, len(s)), s, slash))
	}
	canonURI := r.URL.RawPath
	if canonURI == "" {
		canonURI = esc(r.URL.Path, false)
		if canonURI == "" {
			canonURI = "/"
		}
	}
	canonQ := func(q url.Values, skip string) string {
		type kv struct{ k, v string }
		var ps []kv
		for k, vs := range q {
			if k == skip {
				continue
			}
			ek := esc(k, true)
			for _, v := range vs {
				ps = append(ps, kv{ek, esc(v, true)})
			}
		}
		sort.Slice(ps, func(i, j int) bool {
			if ps[i].k != ps[j].k {
				return ps[i].k < ps[j].k
			}
			return ps[i].v < ps[j].v
		})
		var b strings.Builder
		for i, p := range ps {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(p.k)
			b.WriteByte('=')
			b.WriteString(p.v)
		}
		return b.String()
	}
	sign := func(dateStamp, region, amzDate, canonReq string) string {
		sum := sha256.Sum256([]byte(canonReq))
		scope := dateStamp + "/" + region + "/s3/aws4_request"
		sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
		mac := func(k []byte, d string) []byte {
			h := hmac.New(sha256.New, k)
			_, _ = io.WriteString(h, d)
			return h.Sum(nil)
		}
		kSigning := mac(mac(mac(mac([]byte("AWS4"+secret), dateStamp), region), "s3"), "aws4_request")
		return hex.EncodeToString(mac(kSigning, sts))
	}

	if auth := r.Header.Get("Authorization"); auth != "" {
		var cred, sh, sig string
		for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			switch k {
			case "Credential":
				cred = v
			case "SignedHeaders":
				sh = v
			case "Signature":
				sig = v
			}
		}
		cp := strings.Split(cred, "/")
		if len(cp) != 5 || cp[0] != wantAK || cp[3] != "s3" || cp[4] != "aws4_request" {
			return "bad credential " + cred
		}
		ph := r.Header.Get("X-Amz-Content-Sha256")
		if ph != "UNSIGNED-PAYLOAD" {
			sum := sha256.Sum256(body)
			if hex.EncodeToString(sum[:]) != ph {
				return "payload hash mismatch"
			}
		}
		var ch strings.Builder
		for _, name := range strings.Split(sh, ";") {
			if name == "accept-encoding" {
				return "accept-encoding must not be signed"
			}
			vals := r.Header.Values(name)
			if name == "host" {
				vals = []string{r.Host}
			}
			for i := range vals {
				vals[i] = strings.TrimSpace(vals[i])
			}
			ch.WriteString(name + ":" + strings.Join(vals, ",") + "\n")
		}
		cr := strings.Join([]string{r.Method, canonURI, canonQ(r.URL.Query(), ""), ch.String(), sh, ph}, "\n")
		if want := sign(cp[1], cp[2], r.Header.Get("X-Amz-Date"), cr); !hmac.Equal([]byte(sig), []byte(want)) {
			return "header sig mismatch"
		}
		return ""
	}

	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") == "AWS4-HMAC-SHA256" {
		cp := strings.Split(q.Get("X-Amz-Credential"), "/")
		if len(cp) != 5 || cp[0] != wantAK || cp[3] != "s3" || cp[4] != "aws4_request" {
			return "bad presigned credential"
		}
		sh := q.Get("X-Amz-SignedHeaders")
		var ch strings.Builder
		for _, name := range strings.Split(sh, ";") {
			if name == "accept-encoding" {
				return "presigned accept-encoding must not be signed"
			}
			if name == "host" {
				ch.WriteString("host:" + r.Host + "\n")
			} else {
				ch.WriteString(name + ":" + strings.TrimSpace(strings.Join(r.Header.Values(name), ",")) + "\n")
			}
		}
		cr := strings.Join([]string{r.Method, canonURI, canonQ(q, "X-Amz-Signature"), ch.String(), sh, "UNSIGNED-PAYLOAD"}, "\n")
		if want := sign(cp[1], cp[2], q.Get("X-Amz-Date"), cr); !hmac.Equal([]byte(q.Get("X-Amz-Signature")), []byte(want)) {
			return "presigned sig mismatch"
		}
		return ""
	}
	return "missing SigV4 auth"
}

func makeSmallTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 32, G: 128, B: 224, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGCSPresignS3GetURLParityAndPublicPrivateRedirects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()

	// 1. Byte-for-byte parity between pure-Go presignS3GetURL and AWS SDK PresignDownload
	//    for https://storage.googleapis.com (with and without trailing slash) and GCP regions.
	for _, tc := range []struct {
		name     string
		endpoint string
		region   string
		key      string
		disp     string
	}{
		{
			name:     "gcs_default_auto_region",
			endpoint: "https://storage.googleapis.com",
			region:   "auto",
			key:      "uploads/prd_1/var_1/rel_1/App_1.0.ipa",
			disp:     safeContentDisposition("Demo-1.0.0(12)-iOS-arm64.ipa"),
		},
		{
			name:     "gcs_trailing_slash_us_central1",
			endpoint: "https://storage.googleapis.com/",
			region:   "us-central1",
			key:      "uploads/prd_1/var_1/rel_2/My App #1 (beta).dmg",
			disp:     safeContentDisposition("Demo-1.0.1(13)-macOS-arm64.dmg"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AOTA_S3_REGION", tc.region)
			sigV4KeyCache.Store(nil)
			settings := store.SystemSettings{
				S3Endpoint:  tc.endpoint,
				S3Bucket:    handlerGCSBucket,
				S3AccessKey: handlerGCSAccessKey,
				S3SecretKey: handlerGCSSecretKey,
			}
			sdkClient := s3client.NewClient(tc.endpoint, handlerGCSBucket, handlerGCSAccessKey, handlerGCSSecretKey)
			wantURL, err := sdkClient.PresignDownload(ctx, tc.key, tc.disp, s3DownloadTTL)
			if err != nil {
				t.Fatalf("SDK PresignDownload: %v", err)
			}
			uWant, _ := url.Parse(wantURL)
			signedAt, err := time.Parse("20060102T150405Z", uWant.Query().Get("X-Amz-Date"))
			if err != nil {
				t.Fatalf("parse X-Amz-Date: %v", err)
			}
			gotURL, ok := presignS3GetURL(settings, tc.key, tc.disp, s3DownloadTTL, signedAt)
			if !ok {
				t.Fatal("presignS3GetURL returned ok=false for GCS endpoint")
			}
			if gotURL != wantURL {
				t.Fatalf("GCS presign mismatch:\n got: %s\nwant: %s", gotURL, wantURL)
			}
			if uWant.Host != "storage.googleapis.com" || !strings.HasPrefix(uWant.EscapedPath(), "/"+handlerGCSBucket+"/") {
				t.Fatalf("expected path-style storage.googleapis.com/<bucket>/<key>, got %s", wantURL)
			}
		})
	}

	// 2. Public bucket mode redirect (https://storage.googleapis.com/<bucket> with special chars escaped).
	db := openHandlerTestDB(t)
	p := store.Product{ID: "prd_gcs_pub", Slug: "gcs-pub", Name: "GCS Demo", Published: true}
	v := store.Variant{ID: "var_gcs_pub", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	rel := store.Release{
		ID: "rel_gcs_pub", VariantID: v.ID, Version: "1.2.3", Build: 42,
		StoragePath: "s3://uploads/prd_gcs_pub/var_gcs_pub/rel_gcs_pub/My App #1.dmg",
		FileExt:     ".dmg", SHA256: strings.Repeat("a", 64),
	}
	for _, m := range []any{&p, &v, &rel} {
		if err := db.Create(m).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   "https://storage.googleapis.com",
		"s3_bucket":     handlerGCSBucket,
		"s3_access_key": handlerGCSAccessKey,
		"s3_secret_key": handlerGCSSecretKey,
		"s3_public_url": "https://storage.googleapis.com/" + handlerGCSBucket + "/",
	}).Error; err != nil {
		t.Fatal(err)
	}

	pubCfg := config.Default()
	pubCfg.Server.PrivateS3 = false
	pubReq := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil)
	pubRR := serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "releaseID", Value: rel.ID}}
		Download(db, pubCfg)(c)
	}, pubReq, nil)
	if pubRR.Code != http.StatusFound {
		t.Fatalf("public GCS download status = %d, want 302 (%s)", pubRR.Code, pubRR.Body)
	}
	wantPubLoc := "https://storage.googleapis.com/" + handlerGCSBucket + "/uploads/prd_gcs_pub/var_gcs_pub/rel_gcs_pub/My%20App%20%231.dmg"
	if gotLoc := pubRR.Header().Get("Location"); gotLoc != wantPubLoc {
		t.Fatalf("public GCS Location = %q, want %q", gotLoc, wantPubLoc)
	}

	// 3. Private bucket mode redirect -> follow 302 Location to strict GCS mock and verify SigV4 + Content-Disposition!
	gcs := newStrictHandlerGCSServer(t)
	objKey := "uploads/prd_gcs_pub/var_gcs_pub/rel_gcs_priv/app.dmg"
	objBytes := []byte("private-gcs-dmg-contents")
	gcs.put(objKey, objBytes, "application/x-apple-diskimage")
	privRel := store.Release{
		ID: "rel_gcs_priv", VariantID: v.ID, Version: "2.0.0", Build: 99,
		StoragePath: "s3://" + objKey, FileExt: ".dmg", SHA256: strings.Repeat("b", 64),
	}
	if err := db.Create(&privRel).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"s3_endpoint":   gcs.url(),
		"s3_public_url": "",
	}).Error; err != nil {
		t.Fatal(err)
	}
	origPrivate := privateS3Client
	privateS3Client = func(s store.SystemSettings) (*s3client.Client, error) {
		return s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey), nil
	}
	t.Cleanup(func() { privateS3Client = origPrivate })

	privCfg := config.Default()
	privCfg.Server.PrivateS3 = true
	privReq := httptest.NewRequest(http.MethodGet, "/d/"+privRel.ID, nil)
	privRR := serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "releaseID", Value: privRel.ID}}
		Download(db, privCfg)(c)
	}, privReq, nil)
	if privRR.Code != http.StatusFound {
		t.Fatalf("private GCS download status = %d, want 302 (%s)", privRR.Code, privRR.Body)
	}
	signedLoc := privRR.Header().Get("Location")
	resp, err := http.Get(signedLoc) //nolint:gosec // local httptest mock GCS URL
	if err != nil {
		t.Fatalf("GET presigned GCS URL failed: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotBody, objBytes) {
		t.Fatalf("private GCS presigned GET status=%d body=%q", resp.StatusCode, gotBody)
	}
	if disp := resp.Header.Get("Content-Disposition"); !strings.Contains(disp, "GCS-Demo-2.0.0(99)-macOS-arm64.dmg") {
		t.Fatalf("unexpected Content-Disposition: %q", disp)
	}
	gcs.assertNoRejects(t)
}

func TestGCSDirectUploadEndToEndWithCLIClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.gcs")
	gcs := newStrictHandlerGCSServer(t)

	// Also verify UpdateSystemSettings accepts GCS endpoint & HMAC credentials cleanly (trimming whitespace).
	settingsBody, err := json.Marshal(map[string]any{
		"primary_domain": "https://ota.example.com",
		"organization":   "GCS Test Org",
		"storage_type":   " s3 ",
		"s3_endpoint":    " " + gcs.url() + " ",
		"s3_bucket":      " " + handlerGCSBucket + " ",
		"s3_access_key":  " " + handlerGCSAccessKey + " ",
		"s3_secret_key":  " " + handlerGCSSecretKey + " ",
		"s3_public_url":  "https://storage.googleapis.com/" + handlerGCSBucket + "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	setReq := httptest.NewRequest(http.MethodPut, "/admin/api/settings", bytes.NewReader(settingsBody))
	setReq.Header.Set("Content-Type", "application/json")
	setRR := serveTest(UpdateSystemSettings(db), setReq, nil)
	if setRR.Code != http.StatusOK {
		t.Fatalf("UpdateSystemSettings for GCS = %d %s", setRR.Code, setRR.Body)
	}
	savedSettings, ok := getCachedSettings(db)
	if !ok || savedSettings.S3Endpoint != gcs.url() || savedSettings.S3Bucket != handlerGCSBucket || savedSettings.S3PublicURL != "https://storage.googleapis.com/"+handlerGCSBucket {
		t.Fatalf("saved GCS settings = %+v", savedSettings)
	}

	// Spin up an HTTP router exposing direct upload endpoints and run a real CLI client upload.
	r := gin.New()
	r.GET("/admin/api/upload-config", GetUploadConfig(db, cfg))
	r.POST("/admin/api/uploads", StartDirectUpload(db, cfg))
	r.POST("/admin/api/uploads/:uploadID/complete", func(c *gin.Context) {
		CompleteDirectUpload(db, cfg)(c)
		// Synchronously process the queued direct upload so the CLI poll completes cleanly.
		processDirectUpload(db, cfg, c.Param("uploadID"))
	})
	r.GET("/admin/api/uploads/:uploadID", GetDirectUpload(db, cfg))
	apiSrv := httptest.NewServer(r)
	defer apiSrv.Close()

	pkgPath := filepath.Join(t.TempDir(), "gcs-release.tar.gz")
	pkgBytes := bytes.Repeat([]byte("gcs-direct-upload-package-content-"), 2048)
	if err := os.WriteFile(pkgPath, pkgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cli := aotaclient.New(apiSrv.URL, "admin-token")
	res, err := cli.Upload(context.Background(), aotaclient.UploadRequest{
		VariantID: v.ID,
		FilePath:  pkgPath,
		Version:   "3.1.0",
		Build:     310,
	})
	if err != nil {
		t.Fatalf("CLI direct upload to strict GCS failed: %v", err)
	}
	if res.Release.ID == "" || res.Release.Version != "3.1.0" || res.Release.Build != 310 {
		t.Fatalf("unexpected upload result: %+v", res)
	}

	var rel store.Release
	if err := db.First(&rel, "id = ?", res.Release.ID).Error; err != nil {
		t.Fatalf("release not saved: %v", err)
	}
	key, ok := strings.CutPrefix(rel.StoragePath, "s3://")
	if !ok {
		t.Fatalf("expected s3:// storage path, got %q", rel.StoragePath)
	}
	stored, exists := gcs.get(key)
	if !exists || !bytes.Equal(stored, pkgBytes) {
		t.Fatalf("GCS stored bytes mismatch: exists=%v len=%d want=%d", exists, len(stored), len(pkgBytes))
	}

	// Verify CompleteDirectUpload also succeeds when a client strips quotes from the part ETag.
	startRR := postReceiptJSON(t, StartDirectUpload(db, cfg), gin.H{
		"variant_id": v.ID, "file_name": "unquoted-etag.tar.gz", "size": len(pkgBytes), "version": "3.1.1", "build": 311,
	})
	if startRR.Code != http.StatusCreated {
		t.Fatalf("StartDirectUpload (unquoted ETag case): %d %s", startRR.Code, startRR.Body)
	}
	upObj := decodeJSON(t, startRR)["data"].(map[string]any)["upload"].(map[string]any)
	upID := upObj["id"].(string)
	partURL := upObj["parts"].([]any)[0].(map[string]any)["url"].(string)
	putReq, err := http.NewRequest(http.MethodPut, partURL, bytes.NewReader(pkgBytes))
	if err != nil {
		t.Fatal(err)
	}
	putReq.ContentLength = int64(len(pkgBytes))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT presigned part: %v", err)
	}
	_, _ = io.Copy(io.Discard, putResp.Body)
	_ = putResp.Body.Close()
	unquoted := strings.Trim(putResp.Header.Get("ETag"), `"`)
	compRR := postCompleteDirectUpload(t, db, cfg, upID, []gin.H{{"number": 1, "etag": unquoted}})
	if compRR.Code != http.StatusAccepted {
		t.Fatalf("CompleteDirectUpload with unquoted ETag = %d %s, want 202", compRR.Code, compRR.Body)
	}
	processDirectUpload(db, cfg, upID)
	var sess store.UploadSession
	if err := db.First(&sess, "id = ?", upID).Error; err != nil || sess.Status != directDone {
		t.Fatalf("unquoted ETag session = %+v (err=%v), want done", sess, err)
	}
	gcs.assertNoRejects(t)
}

func TestGCSRetainReleasesPruningObjectCleanupAndProductDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	gcs := newStrictHandlerGCSServer(t)

	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   gcs.url(),
		"s3_bucket":     handlerGCSBucket,
		"s3_access_key": handlerGCSAccessKey,
		"s3_secret_key": handlerGCSSecretKey,
	}).Error; err != nil {
		t.Fatal(err)
	}

	p := store.Product{ID: "prd_gcs_ret", Slug: "gcs-ret", Name: "GCS Retain", Published: true, RetainReleases: 2}
	v := store.Variant{ID: "var_gcs_ret", ProductID: p.ID, Platform: "android", Published: true}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&v).Error; err != nil {
		t.Fatal(err)
	}

	base := time.Now().Add(-time.Hour)
	for i := 1; i <= 5; i++ {
		rid := fmt.Sprintf("rel_gcs_%02d", i)
		key := fmt.Sprintf("uploads/%s/%s/%s/app.apk", p.ID, v.ID, rid)
		gcs.put(key, []byte(rid), "application/vnd.android.package-archive")
		if err := db.Create(&store.Release{
			ID: rid, VariantID: v.ID, Version: fmt.Sprintf("1.0.%d", i), Build: int64(i),
			StoragePath: "s3://" + key, CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 1. retain_releases pruning deletes 3 oldest releases even though GCS rejects POST /?delete with 501.
	if err := pruneVariantReleases(db, v.ID, "rel_gcs_05", 2); err != nil {
		t.Fatalf("pruneVariantReleases on GCS failed: %v", err)
	}
	var keptIDs []string
	db.Model(&store.Release{}).Where("variant_id = ?", v.ID).Order("id").Pluck("id", &keptIDs)
	if len(keptIDs) != 2 || keptIDs[0] != "rel_gcs_04" || keptIDs[1] != "rel_gcs_05" {
		t.Fatalf("kept releases = %v, want [rel_gcs_04 rel_gcs_05]", keptIDs)
	}
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("uploads/%s/%s/rel_gcs_%02d/app.apk", p.ID, v.ID, i)
		if gcs.has(key) {
			t.Fatalf("pruned object %s still present in GCS", key)
		}
	}
	if !gcs.has(fmt.Sprintf("uploads/%s/%s/rel_gcs_04/app.apk", p.ID, v.ID)) ||
		!gcs.has(fmt.Sprintf("uploads/%s/%s/rel_gcs_05/app.apk", p.ID, v.ID)) {
		t.Fatal("retained objects were unexpectedly deleted")
	}

	// 2. object_cleanup_tasks retry (including an already-deleted object returning GCS 404 NoSuchKey)
	//    must NOT issue a second POST /?delete because fallback is cached on the client, and must purge all rows!
	batchCallsAfterPrune := gcs.batchDeleteCalls.Load()
	gcs.put("uploads/orphan/live1.ipa", []byte("o1"), "application/octet-stream")
	gcs.put("uploads/orphan/live2.ipa", []byte("o2"), "application/octet-stream")
	for _, k := range []string{"uploads/orphan/live1.ipa", "uploads/orphan/live2.ipa", "uploads/orphan/already-gone.ipa"} {
		if err := db.Create(&store.ObjectCleanup{
			ObjectKey: k, S3Endpoint: gcs.url(), S3Bucket: handlerGCSBucket, CreatedAt: time.Now(),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	retryObjectCleanups(db, cfg)
	if rem := countRows(t, db, &store.ObjectCleanup{}, "1 = 1"); rem != 0 {
		t.Fatalf("object_cleanup_tasks remaining = %d, want 0", rem)
	}
	if gcs.has("uploads/orphan/live1.ipa") || gcs.has("uploads/orphan/live2.ipa") {
		t.Fatal("orphan objects still present in GCS after retryObjectCleanups")
	}
	if gcs.batchDeleteCalls.Load() != batchCallsAfterPrune {
		t.Fatalf("retryObjectCleanups sent redundant POST /?delete (%d -> %d)", batchCallsAfterPrune, gcs.batchDeleteCalls.Load())
	}

	// 3. Product cascade delete removes remaining releases + S3 icon from GCS.
	iconKey := "uploads/" + p.ID + "/icon.png"
	gcs.put(iconKey, makeSmallTestPNG(t), "image/png")
	p.IconPath = "s3://" + iconKey
	if err := db.Model(&p).Update("icon_path", p.IconPath).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteProductCascade(db, p); err != nil {
		t.Fatalf("deleteProductCascade on GCS failed: %v", err)
	}
	if gcs.has(iconKey) ||
		gcs.has(fmt.Sprintf("uploads/%s/%s/rel_gcs_04/app.apk", p.ID, v.ID)) ||
		gcs.has(fmt.Sprintf("uploads/%s/%s/rel_gcs_05/app.apk", p.ID, v.ID)) {
		t.Fatal("product cascade delete left objects behind in GCS")
	}
	gcs.assertNoRejects(t)
}

func TestGCSRangeIconRefreshAndDatabaseBackup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	gcs := newStrictHandlerGCSServer(t)

	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   gcs.url(),
		"s3_bucket":     handlerGCSBucket,
		"s3_access_key": handlerGCSAccessKey,
		"s3_secret_key": handlerGCSSecretKey,
		"backup_keep":   1,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. AdminRefreshProductIcon over GCS HTTP Range requests + icon upload back to GCS + icon serve.
	pngBytes := makeSmallTestPNG(t)
	ipaBytes := makeTestIPA(t, map[string]any{
		"CFBundleIdentifier":         "com.example.gcsicon",
		"CFBundleShortVersionString": "1.0.0",
		"CFBundleVersion":            "1",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{
				"CFBundleIconFiles": []any{"AppIcon60x60"},
			},
		},
	}, map[string][]byte{
		"AppIcon60x60@2x.png": pngBytes,
	})
	p := store.Product{ID: "prd_gcs_ico", Slug: "gcs-ico", Name: "GCS Icon", Published: true}
	v := store.Variant{ID: "var_gcs_ico", ProductID: p.ID, Platform: "ios", Published: true}
	ipaKey := "uploads/prd_gcs_ico/var_gcs_ico/rel_gcs_ico/app.ipa"
	gcs.put(ipaKey, ipaBytes, "application/octet-stream")
	rel := store.Release{
		ID: "rel_gcs_ico", VariantID: v.ID, Version: "1.0.0", Build: 1,
		FileName: "app.ipa", FileExt: ".ipa", SizeBytes: int64(len(ipaBytes)),
		StoragePath: "s3://" + ipaKey,
	}
	for _, m := range []any{&p, &v, &rel} {
		if err := db.Create(m).Error; err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/api/products/"+p.ID+"/icon/refresh", nil)
	rr := serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "productID", Value: p.ID}}
		AdminRefreshProductIcon(db, cfg)(c)
	}, req, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("AdminRefreshProductIcon on GCS = %d %s", rr.Code, rr.Body)
	}
	if gcs.rangeCalls.Load() == 0 {
		t.Fatal("expected AdminRefreshProductIcon to read IPA from GCS via HTTP Range")
	}
	if !gcs.has("uploads/" + p.ID + "/icon.png") {
		t.Fatal("expected refreshed icon to be stored in GCS")
	}

	// Serve icon back from GCS.
	iconReq := httptest.NewRequest(http.MethodGet, "/icon/products/"+p.ID, nil)
	iconRR := serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "productID", Value: p.ID}}
		ProductIcon(db)(c)
	}, iconReq, nil)
	if iconRR.Code != http.StatusOK || iconRR.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("ProductIcon from GCS = %d ct=%q", iconRR.Code, iconRR.Header().Get("Content-Type"))
	}

	// 2. Database backup to GCS (Upload + List + Delete older backup copies).
	gcs.put("backups/aota-20200101T000000Z.db.gz", []byte("old-backup"), "application/gzip")
	res, err := runBackup(context.Background(), db)
	if err != nil {
		t.Fatalf("runBackup to GCS failed: %v", err)
	}
	if !gcs.has(res.Key) {
		t.Fatalf("backup %s not found in GCS", res.Key)
	}
	if gcs.has("backups/aota-20200101T000000Z.db.gz") || res.Deleted != 1 {
		t.Fatalf("old GCS backup was not pruned: deleted=%d", res.Deleted)
	}
	gcs.assertNoRejects(t)
}
