package s3

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testGCSBucket    = "aota-gcs-releases"
	testGCSAccessKey = "GOOG1ETESTHMACACCESSKEY12345"
	testGCSSecretKey = "test-gcs-hmac-secret-key-not-real-0123456789"
)

type strictGCSObject struct {
	data        []byte
	contentType string
	etag        string
}

type strictGCSMultipart struct {
	key         string
	contentType string
	parts       map[int]strictGCSPart
}

type strictGCSPart struct {
	data []byte
	etag string
}

// strictGCSMockServer emulates Google Cloud Storage's S3-compatible XML API
// with strict enforcement of known GCS interoperability rules:
//   - Rejects aws-chunked, STREAMING-* payload hashes, x-amz-checksum-*,
//     x-amz-sdk-checksum-algorithm, and x-amz-checksum-mode headers/query params.
//   - Rejects SigV4 Authorization headers that sign Accept-Encoding (emulating
//     Google Front End rewriting Accept-Encoding before GCS verifies SigV4).
//   - Verifies SigV4 signatures on both Authorization headers and presigned URLs.
//   - Rejects S3 multi-object DeleteObjects (POST /<bucket>?delete) with 501.
//   - Returns 404 NoSuchKey on single DELETE of a missing object (GCS behavior).
//   - Requires double-quoted ETags in CompleteMultipartUpload XML.
//   - Emits x-goog-hash headers (no x-amz-checksum-* headers) on GET/HEAD/PUT.
type strictGCSMockServer struct {
	srv       *httptest.Server
	bucket    string
	accessKey string
	secretKey string

	mu        sync.Mutex
	objects   map[string]strictGCSObject
	uploads   map[string]*strictGCSMultipart
	nextUpID  int
	rejectErr []string

	batchDeleteAttempts atomic.Int64
	singleDeleteCalls   atomic.Int64
	putObjectCalls      atomic.Int64
	uploadPartCalls     atomic.Int64
	rangeGetCalls       atomic.Int64
	seenAcceptEncoding  atomic.Int64
}

func newStrictGCSMockServer(t *testing.T, useTLS bool) *strictGCSMockServer {
	t.Helper()
	m := &strictGCSMockServer{
		bucket:    testGCSBucket,
		accessKey: testGCSAccessKey,
		secretKey: testGCSSecretKey,
		objects:   make(map[string]strictGCSObject),
		uploads:   make(map[string]*strictGCSMultipart),
	}
	handler := http.HandlerFunc(m.handle)
	if useTLS {
		m.srv = httptest.NewTLSServer(handler)
	} else {
		m.srv = httptest.NewServer(handler)
	}
	t.Cleanup(m.srv.Close)
	return m
}

func (m *strictGCSMockServer) recordReject(msg string) {
	m.mu.Lock()
	m.rejectErr = append(m.rejectErr, msg)
	m.mu.Unlock()
}

func (m *strictGCSMockServer) writeXMLError(w http.ResponseWriter, status int, code, msg string) {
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

func gcsHashHeader(data []byte) string {
	crc := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	crcBytes := []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)}
	md5Sum := md5.Sum(data)
	return fmt.Sprintf("crc32c=%s, md5=%s",
		base64.StdEncoding.EncodeToString(crcBytes),
		base64.StdEncoding.EncodeToString(md5Sum[:]))
}

func (m *strictGCSMockServer) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	isBatchDelete := r.Method == http.MethodPost && q.Has("delete")

	// Reject S3 multi-object DeleteObjects before checksum checks so the server
	// faithfully models GCS returning 501 NotImplemented on POST /<bucket>?delete.
	if isBatchDelete {
		m.batchDeleteAttempts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		m.writeXMLError(w, http.StatusNotImplemented, "NotImplemented", "Multi-object DeleteObjects is not implemented")
		return
	}

	// Enforce GCS XML API header and query restrictions.
	if errMsg := validateGCSRequestHeadersAndQuery(r); errMsg != "" {
		m.recordReject(errMsg)
		_, _ = io.Copy(io.Discard, r.Body)
		m.writeXMLError(w, http.StatusBadRequest, "InvalidArgument", errMsg)
		return
	}

	// Verify SigV4 (either Authorization header or presigned query params).
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeXMLError(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	if authErr := verifyGCSSigV4(r, body, m.accessKey, m.secretKey); authErr != "" {
		m.recordReject(authErr)
		m.writeXMLError(w, http.StatusForbidden, "SignatureDoesNotMatch", authErr)
		return
	}
	if r.Header.Get("Authorization") != "" && strings.EqualFold(r.Header.Get("Accept-Encoding"), "identity") {
		m.seenAcceptEncoding.Add(1)
	}

	// Parse path-style /<bucket>[/<key>] using decoded path.
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasSlash := strings.Cut(trimmed, "/")
	if bucket != m.bucket {
		m.writeXMLError(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.")
		return
	}

	// Bucket-level ListObjectsV2.
	if r.Method == http.MethodGet && (!hasSlash || key == "") && q.Get("list-type") == "2" {
		m.handleListV2(w, q.Get("prefix"))
		return
	}

	switch r.Method {
	case http.MethodPost:
		if q.Has("uploads") {
			m.handleCreateMultipart(w, r, key)
			return
		}
		if uploadID := q.Get("uploadId"); uploadID != "" {
			m.handleCompleteMultipart(w, key, uploadID, body)
			return
		}
		m.writeXMLError(w, http.StatusBadRequest, "InvalidRequest", "unsupported POST operation")
	case http.MethodPut:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			m.handleUploadPart(w, r, key, uploadID, q.Get("partNumber"), body)
			return
		}
		m.handlePutObject(w, r, key, body)
	case http.MethodGet:
		m.handleGetObject(w, r, key)
	case http.MethodHead:
		m.handleHeadObject(w, key)
	case http.MethodDelete:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			m.handleAbortMultipart(w, uploadID)
			return
		}
		m.handleDeleteObject(w, key)
	default:
		m.writeXMLError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func validateGCSRequestHeadersAndQuery(r *http.Request) string {
	for _, h := range []string{"Content-Encoding", "Transfer-Encoding"} {
		for _, v := range r.Header.Values(h) {
			if strings.Contains(strings.ToLower(v), "aws-chunked") {
				return fmt.Sprintf("forbidden %s header value %q", h, v)
			}
		}
	}
	if sha := strings.ToUpper(r.Header.Get("X-Amz-Content-Sha256")); strings.Contains(sha, "TRAILER") || strings.HasPrefix(sha, "STREAMING-") {
		return fmt.Sprintf("forbidden streaming payload hash %q", sha)
	}
	for k := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-checksum-") || lk == "x-amz-sdk-checksum-algorithm" {
			return fmt.Sprintf("forbidden checksum header %q", k)
		}
	}
	for k := range r.URL.Query() {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-checksum-") || lk == "x-amz-sdk-checksum-algorithm" {
			return fmt.Sprintf("forbidden checksum query param %q", k)
		}
	}
	return ""
}

func verifyGCSSigV4(r *http.Request, body []byte, wantAccessKey, secretKey string) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		return verifyGCSSigV4Header(r, body, auth, wantAccessKey, secretKey)
	}
	if r.URL.Query().Get("X-Amz-Algorithm") == "AWS4-HMAC-SHA256" {
		return verifyGCSSigV4Presigned(r, wantAccessKey, secretKey)
	}
	return "missing AWS SigV4 authentication"
}

func verifyGCSSigV4Header(r *http.Request, body []byte, auth, wantAccessKey, secretKey string) string {
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return "unsupported authorization scheme"
	}
	var cred, signedHeaders, sig string
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "Credential":
			cred = v
		case "SignedHeaders":
			signedHeaders = v
		case "Signature":
			sig = v
		}
	}
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[0] != wantAccessKey || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return fmt.Sprintf("invalid credential scope %q", cred)
	}
	dateStamp, region := credParts[1], credParts[2]
	amzDate := r.Header.Get("X-Amz-Date")
	if len(amzDate) < 8 || amzDate[:8] != dateStamp {
		return "X-Amz-Date mismatch"
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		return "missing X-Amz-Content-Sha256"
	}
	if payloadHash != "UNSIGNED-PAYLOAD" {
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != payloadHash {
			return "X-Amz-Content-Sha256 mismatch"
		}
	}

	hdrNames := strings.Split(signedHeaders, ";")
	var canonHeaders strings.Builder
	for _, name := range hdrNames {
		if name == "accept-encoding" {
			return "SignedHeaders must not include accept-encoding (GFE rewrites Accept-Encoding)"
		}
		var vals []string
		if name == "host" {
			vals = []string{r.Host}
		} else {
			vals = r.Header.Values(name)
		}
		trimmed := make([]string, len(vals))
		for i, v := range vals {
			trimmed[i] = strings.TrimSpace(v)
		}
		canonHeaders.WriteString(name)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.Join(trimmed, ","))
		canonHeaders.WriteByte('\n')
	}

	canonReq := strings.Join([]string{
		r.Method,
		canonicalURI(r.URL),
		canonicalQuery(r.URL.Query(), ""),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	wantSig := computeSigV4Hex(secretKey, dateStamp, region, amzDate, canonReq)
	if !hmac.Equal([]byte(sig), []byte(wantSig)) {
		return fmt.Sprintf("header signature mismatch (got %s, want %s)", sig, wantSig)
	}
	return ""
}

func verifyGCSSigV4Presigned(r *http.Request, wantAccessKey, secretKey string) string {
	q := r.URL.Query()
	cred := q.Get("X-Amz-Credential")
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[0] != wantAccessKey || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return fmt.Sprintf("invalid presigned credential scope %q", cred)
	}
	dateStamp, region := credParts[1], credParts[2]
	amzDate := q.Get("X-Amz-Date")
	signedHeaders := q.Get("X-Amz-SignedHeaders")
	sig := q.Get("X-Amz-Signature")
	if len(amzDate) < 8 || amzDate[:8] != dateStamp || signedHeaders == "" || sig == "" {
		return "incomplete presigned SigV4 parameters"
	}
	var canonHeaders strings.Builder
	for _, name := range strings.Split(signedHeaders, ";") {
		if name == "accept-encoding" {
			return "presigned SignedHeaders must not include accept-encoding"
		}
		if name == "host" {
			canonHeaders.WriteString("host:")
			canonHeaders.WriteString(r.Host)
			canonHeaders.WriteByte('\n')
		} else {
			vals := r.Header.Values(name)
			trimmed := make([]string, len(vals))
			for i, v := range vals {
				trimmed[i] = strings.TrimSpace(v)
			}
			canonHeaders.WriteString(name)
			canonHeaders.WriteByte(':')
			canonHeaders.WriteString(strings.Join(trimmed, ","))
			canonHeaders.WriteByte('\n')
		}
	}
	canonReq := strings.Join([]string{
		r.Method,
		canonicalURI(r.URL),
		canonicalQuery(q, "X-Amz-Signature"),
		canonHeaders.String(),
		signedHeaders,
		"UNSIGNED-PAYLOAD",
	}, "\n")
	wantSig := computeSigV4Hex(secretKey, dateStamp, region, amzDate, canonReq)
	if !hmac.Equal([]byte(sig), []byte(wantSig)) {
		return fmt.Sprintf("presigned signature mismatch (got %s, want %s)", sig, wantSig)
	}
	return ""
}

func canonicalURI(u *url.URL) string {
	if u.RawPath != "" {
		return u.RawPath
	}
	p := u.Path
	if p == "" {
		return "/"
	}
	var b strings.Builder
	for _, c := range []byte(p) {
		if isRFC3986Unreserved(c) || c == '/' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values, exclude string) string {
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		if k == exclude {
			continue
		}
		ek := uriEncodeRFC3986(k)
		if len(vals) == 0 {
			pairs = append(pairs, kv{ek, ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{ek, uriEncodeRFC3986(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func computeSigV4Hex(secretKey, dateStamp, region, amzDate, canonicalRequest string) string {
	sum := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	sts := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s", amzDate, scope, hex.EncodeToString(sum[:]))
	mac := func(key []byte, data string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = io.WriteString(h, data)
		return h.Sum(nil)
	}
	kDate := mac([]byte("AWS4"+secretKey), dateStamp)
	kRegion := mac(kDate, region)
	kService := mac(kRegion, "s3")
	kSigning := mac(kService, "aws4_request")
	return hex.EncodeToString(mac(kSigning, sts))
}

func (m *strictGCSMockServer) handlePutObject(w http.ResponseWriter, r *http.Request, key string, body []byte) {
	m.putObjectCalls.Add(1)
	md5Sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(md5Sum[:]) + `"`
	m.mu.Lock()
	m.objects[key] = strictGCSObject{
		data:        append([]byte(nil), body...),
		contentType: r.Header.Get("Content-Type"),
		etag:        etag,
	}
	m.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.Header().Set("x-goog-hash", gcsHashHeader(body))
	w.Header().Set("x-goog-generation", "1")
	w.WriteHeader(http.StatusOK)
}

func (m *strictGCSMockServer) handleCreateMultipart(w http.ResponseWriter, r *http.Request, key string) {
	m.mu.Lock()
	m.nextUpID++
	id := fmt.Sprintf("gcs-up-%d", m.nextUpID)
	m.uploads[id] = &strictGCSMultipart{
		key:         key,
		contentType: r.Header.Get("Content-Type"),
		parts:       make(map[int]strictGCSPart),
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`,
		m.bucket, key, id)
}

func (m *strictGCSMockServer) handleUploadPart(w http.ResponseWriter, r *http.Request, key, uploadID, partNumRaw string, body []byte) {
	if r.ContentLength < 0 {
		m.recordReject("UploadPart missing Content-Length")
		m.writeXMLError(w, http.StatusLengthRequired, "MissingContentLength", "Content-Length is required for UploadPart")
		return
	}
	pn, err := strconv.Atoi(partNumRaw)
	if err != nil || pn < 1 || pn > 10000 {
		m.writeXMLError(w, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
		return
	}
	m.uploadPartCalls.Add(1)
	md5Sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(md5Sum[:]) + `"`
	m.mu.Lock()
	up, ok := m.uploads[uploadID]
	if !ok || up.key != key {
		m.mu.Unlock()
		m.writeXMLError(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	up.parts[pn] = strictGCSPart{data: append([]byte(nil), body...), etag: etag}
	m.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.Header().Set("x-goog-hash", gcsHashHeader(body))
	w.WriteHeader(http.StatusOK)
}

func (m *strictGCSMockServer) handleCompleteMultipart(w http.ResponseWriter, key, uploadID string, body []byte) {
	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
		m.writeXMLError(w, http.StatusBadRequest, "MalformedXML", "invalid CompleteMultipartUpload XML")
		return
	}
	m.mu.Lock()
	up, ok := m.uploads[uploadID]
	if !ok || up.key != key {
		m.mu.Unlock()
		m.writeXMLError(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	var assembled bytes.Buffer
	prev := 0
	for _, p := range req.Parts {
		if p.PartNumber <= prev {
			m.mu.Unlock()
			m.writeXMLError(w, http.StatusBadRequest, "InvalidPartOrder", "parts must be in ascending order")
			return
		}
		prev = p.PartNumber
		// Strict GCS XML API check: ETag must be double-quoted and match UploadPart ETag.
		if len(p.ETag) < 2 || p.ETag[0] != '"' || p.ETag[len(p.ETag)-1] != '"' {
			m.mu.Unlock()
			m.recordReject(fmt.Sprintf("CompleteMultipartUpload part %d unquoted ETag %q", p.PartNumber, p.ETag))
			m.writeXMLError(w, http.StatusBadRequest, "InvalidPart", "ETag must be enclosed in double quotes")
			return
		}
		stored, exists := up.parts[p.PartNumber]
		if !exists || stored.etag != p.ETag {
			m.mu.Unlock()
			m.writeXMLError(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("part %d ETag mismatch", p.PartNumber))
			return
		}
		assembled.Write(stored.data)
	}
	finalBytes := assembled.Bytes()
	md5Sum := md5.Sum(finalBytes)
	finalETag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(md5Sum[:]), len(req.Parts))
	m.objects[key] = strictGCSObject{data: finalBytes, contentType: up.contentType, etag: finalETag}
	delete(m.uploads, uploadID)
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-goog-hash", gcsHashHeader(finalBytes))
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Bucket>%s</Bucket><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>`,
		m.bucket, key, finalETag)
}

func (m *strictGCSMockServer) handleAbortMultipart(w http.ResponseWriter, uploadID string) {
	m.mu.Lock()
	_, ok := m.uploads[uploadID]
	delete(m.uploads, uploadID)
	m.mu.Unlock()
	if !ok {
		m.writeXMLError(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *strictGCSMockServer) handleGetObject(w http.ResponseWriter, r *http.Request, key string) {
	m.mu.Lock()
	obj, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		m.writeXMLError(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	if ct := obj.contentType; ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if disp := r.URL.Query().Get("response-content-disposition"); disp != "" {
		w.Header().Set("Content-Disposition", disp)
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("x-goog-hash", gcsHashHeader(obj.data))
	w.Header().Set("x-goog-generation", "1")

	if rng := r.Header.Get("Range"); rng != "" {
		m.rangeGetCalls.Add(1)
		if !strings.HasPrefix(rng, "bytes=") {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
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
}

func (m *strictGCSMockServer) handleHeadObject(w http.ResponseWriter, key string) {
	m.mu.Lock()
	obj, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if obj.contentType != "" {
		w.Header().Set("Content-Type", obj.contentType)
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("x-goog-hash", gcsHashHeader(obj.data))
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.WriteHeader(http.StatusOK)
}

func (m *strictGCSMockServer) handleDeleteObject(w http.ResponseWriter, key string) {
	m.singleDeleteCalls.Add(1)
	m.mu.Lock()
	_, ok := m.objects[key]
	delete(m.objects, key)
	m.mu.Unlock()
	if !ok {
		// Real GCS XML API returns 404 NoSuchKey when deleting a non-existent object.
		m.writeXMLError(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *strictGCSMockServer) handleListV2(w http.ResponseWriter, prefix string) {
	m.mu.Lock()
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	m.mu.Unlock()

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>`)
	_ = xml.EscapeText(&b, []byte(m.bucket))
	b.WriteString(`</Name><Prefix>`)
	_ = xml.EscapeText(&b, []byte(prefix))
	b.WriteString(`</Prefix><IsTruncated>false</IsTruncated>`)
	for _, k := range keys {
		b.WriteString(`<Contents><Key>`)
		_ = xml.EscapeText(&b, []byte(k))
		b.WriteString(`</Key></Contents>`)
	}
	b.WriteString(`</ListBucketResult>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, b.String())
}

func (m *strictGCSMockServer) hasObject(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok
}

func (m *strictGCSMockServer) assertNoRejects(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	errs := append([]string(nil), m.rejectErr...)
	m.mu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("strict GCS mock recorded protocol violations: %v", errs)
	}
}

func newGCSRedirectingHTTPClient(srv *httptest.Server) *http.Client {
	tr := newSharedTransport()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	addr := srv.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: tr}
}

func TestGCSCompatEndpointDetectionAndTarget(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		wantGCS  bool
	}{
		{"https://storage.googleapis.com", true},
		{"https://storage.googleapis.com/", true},
		{"HTTPS://STORAGE.GOOGLEAPIS.COM:443/", true},
		{"https://storage.mtls.googleapis.com", true},
		{"https://my-bucket.storage.googleapis.com", true},
		{"https://123456.r2.cloudflarestorage.com", false},
		{"https://s3.us-east-1.amazonaws.com", false},
		{"http://127.0.0.1:9000", false},
		{"", false},
	} {
		if got := isGCSEndpoint(tc.endpoint); got != tc.wantGCS {
			t.Errorf("isGCSEndpoint(%q) = %v, want %v", tc.endpoint, got, tc.wantGCS)
		}
	}

	t1, err1 := Target("https://storage.googleapis.com", testGCSBucket)
	t2, err2 := Target("https://storage.googleapis.com/", testGCSBucket)
	if err1 != nil || err2 != nil || t1 != t2 || t1 != "https://storage.googleapis.com/"+testGCSBucket {
		t.Fatalf("GCS Target normalization mismatch: %q (%v) vs %q (%v)", t1, err1, t2, err2)
	}
}

func TestGCSCompatFullLifecycleOverStorageGoogleapisCom(t *testing.T) {
	gcs := newStrictGCSMockServer(t, true)
	hc := newGCSRedirectingHTTPClient(gcs.srv)
	resetClientCacheForTest(t, hc)
	t.Setenv("AOTA_S3_REGION", "auto")

	ctx := context.Background()
	c := NewClient("https://storage.googleapis.com", testGCSBucket, testGCSAccessKey, testGCSSecretKey)

	// 1. Small seekable & non-seekable stream PutObject uploads (no aws-chunked, no x-amz-checksum-*).
	smallKey := "uploads/prd_1/var_1/rel_small/app.apk"
	smallData := []byte("small-gcs-android-package-payload")
	if err := c.Upload(ctx, smallKey, bytes.NewReader(smallData), "application/vnd.android.package-archive"); err != nil {
		t.Fatalf("small Upload failed: %v", err)
	}
	streamKey := "uploads/prd_1/var_1/rel_stream/icon.png"
	streamData := []byte("non-seekable-stream-icon-payload")
	if err := c.Upload(ctx, streamKey, io.NopCloser(bytes.NewReader(streamData)), "image/png"); err != nil {
		t.Fatalf("stream Upload failed: %v", err)
	}
	if ok, err := c.HeadObject(ctx, smallKey); err != nil || !ok {
		t.Fatalf("HeadObject: ok=%v err=%v", ok, err)
	}
	if sz, err := c.Size(ctx, smallKey); err != nil || sz != int64(len(smallData)) {
		t.Fatalf("Size = %d (%v), want %d", sz, err, len(smallData))
	}

	// Verify Download handles x-goog-hash without x-amz-checksum-* headers cleanly.
	rc, err := c.Download(ctx, smallKey)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	gotSmall, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(gotSmall, smallData) {
		t.Fatalf("Download mismatch: err=%v len=%d", err, len(gotSmall))
	}

	// 2. Large (>16 MiB) multipart upload over HTTPS to storage.googleapis.com.
	bigKey := "uploads/prd_1/var_1/rel_big/app.ipa"
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	pw, err := zw.Create("Payload/Demo.app/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = pw.Write([]byte("<plist>gcs-range-ok</plist>"))
	bigBlob := makePatternData(17 << 20)
	bw, err := zw.CreateHeader(&zip.FileHeader{Name: "Payload/Demo.app/Demo", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bw.Write(bigBlob)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	bigIPA := zipBuf.Bytes()
	wantSum := sha256.Sum256(bigIPA)

	if err := c.Upload(ctx, bigKey, bytes.NewReader(bigIPA), "application/octet-stream"); err != nil {
		t.Fatalf("multipart Upload failed: %v", err)
	}
	if gcs.uploadPartCalls.Load() < 3 {
		t.Fatalf("expected >= 3 UploadPart calls for >16 MiB IPA, got %d", gcs.uploadPartCalls.Load())
	}

	// 3. RangeReaderAt random-access ZIP inspection against GCS 206 Partial Content.
	ra, err := NewRangeReaderAt(ctx, c, bigKey, int64(len(bigIPA)))
	if err != nil {
		t.Fatalf("NewRangeReaderAt: %v", err)
	}
	zr, err := zip.NewReader(ra, ra.Size())
	if err != nil {
		t.Fatalf("zip.NewReader over GCS RangeReaderAt: %v", err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "Payload/Demo.app/Info.plist" {
		t.Fatalf("unexpected ZIP entries: %d", len(zr.File))
	}
	zrc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	plistBytes, err := io.ReadAll(zrc)
	_ = zrc.Close()
	if err != nil || string(plistBytes) != "<plist>gcs-range-ok</plist>" {
		t.Fatalf("RangeReaderAt ZIP read = %q (%v)", plistBytes, err)
	}
	if gcs.rangeGetCalls.Load() == 0 {
		t.Fatal("expected HTTP Range GET requests")
	}

	// Verify full Download SHA-256 of the multipart object.
	rcBig, err := c.Download(ctx, bigKey)
	if err != nil {
		t.Fatalf("Download big object: %v", err)
	}
	gotBig, err := io.ReadAll(rcBig)
	_ = rcBig.Close()
	if err != nil || sha256.Sum256(gotBig) != wantSum {
		t.Fatalf("big object SHA-256 mismatch (err=%v len=%d)", err, len(gotBig))
	}

	// 4. Direct multipart upload flow: CreateMultipartUpload -> PresignUploadPart ->
	//    PUT with Content-Length -> CompleteMultipartUpload (including unquoted ETag normalization!).
	directKey := "uploads/prd_1/var_1/rel_direct/app.dmg"
	uploadID, err := c.CreateMultipartUpload(ctx, directKey, "application/x-apple-diskimage")
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	partURL, err := c.PresignUploadPart(ctx, directKey, uploadID, 1, 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignUploadPart: %v", err)
	}
	parsedPartURL, err := url.Parse(partURL)
	if err != nil {
		t.Fatalf("parse PresignUploadPart URL: %v", err)
	}
	if parsedPartURL.Host != "storage.googleapis.com" || parsedPartURL.Path != "/"+testGCSBucket+"/"+directKey {
		t.Fatalf("unexpected path-style presigned upload URL: %s", partURL)
	}
	for k := range parsedPartURL.Query() {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-checksum-") || lk == "x-amz-sdk-checksum-algorithm" {
			t.Fatalf("PresignUploadPart emitted GCS-incompatible query param %q in %s", k, partURL)
		}
	}
	directPayload := []byte("direct-multipart-payload-for-gcs")
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, bytes.NewReader(directPayload))
	if err != nil {
		t.Fatal(err)
	}
	putReq.ContentLength = int64(len(directPayload))
	putResp, err := hc.Do(putReq)
	if err != nil {
		t.Fatalf("PUT presigned part failed: %v", err)
	}
	putRespBody, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT presigned part HTTP %d: %s", putResp.StatusCode, putRespBody)
	}
	rawETag := putResp.Header.Get("ETag")
	// Pass UNQUOTED ETag to verify normalizePartETag quotes it for strict GCS CompleteMultipartUpload.
	unquotedETag := strings.Trim(rawETag, `"`)
	if err := c.CompleteMultipartUpload(ctx, directKey, uploadID, []string{unquotedETag}); err != nil {
		t.Fatalf("CompleteMultipartUpload with unquoted ETag failed: %v", err)
	}
	if sz, err := c.Size(ctx, directKey); err != nil || sz != int64(len(directPayload)) {
		t.Fatalf("direct object size = %d (%v), want %d", sz, err, len(directPayload))
	}

	// AbortMultipartUpload also works cleanly.
	abortID, err := c.CreateMultipartUpload(ctx, "uploads/aborted.bin", "application/octet-stream")
	if err != nil {
		t.Fatalf("CreateMultipartUpload for abort: %v", err)
	}
	if err := c.AbortMultipartUpload(ctx, "uploads/aborted.bin", abortID); err != nil {
		t.Fatalf("AbortMultipartUpload: %v", err)
	}

	// 5. PresignDownload with response-content-disposition + actual HTTP GET via GCS mock.
	disp := `attachment; filename="Demo-1.0.0(42)-macOS-arm64.dmg"`
	dlURL, err := c.PresignDownload(ctx, directKey, disp, 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignDownload: %v", err)
	}
	dlResp, err := hc.Get(dlURL)
	if err != nil {
		t.Fatalf("GET PresignDownload URL: %v", err)
	}
	gotDirect, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET PresignDownload HTTP %d: %s", dlResp.StatusCode, gotDirect)
	}
	if gotDisp := dlResp.Header.Get("Content-Disposition"); gotDisp != disp {
		t.Fatalf("Content-Disposition = %q, want %q", gotDisp, disp)
	}
	if !bytes.Equal(gotDirect, directPayload) {
		t.Fatal("PresignDownload payload mismatch")
	}

	// 6. ListObjectsV2.
	keys, err := c.List(ctx, "uploads/prd_1/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(keys) != 4 {
		t.Fatalf("List returned %d keys (%v), want 4", len(keys), keys)
	}

	// 7. DeleteObjects against storage.googleapis.com MUST send ZERO POST /?delete calls
	//    and handle both existing objects (204) and already-missing objects (GCS 404 NoSuchKey).
	deleted, err := c.DeleteObjects(ctx, []string{smallKey, streamKey, bigKey, directKey, "uploads/already-missing.ipa"})
	if err != nil {
		t.Fatalf("DeleteObjects on GCS failed: %v", err)
	}
	if len(deleted) != 5 {
		t.Fatalf("DeleteObjects deleted %d keys, want 5", len(deleted))
	}
	if gcs.batchDeleteAttempts.Load() != 0 {
		t.Fatalf("storage.googleapis.com client must never send doomed POST /?delete, got %d", gcs.batchDeleteAttempts.Load())
	}
	for _, k := range []string{smallKey, streamKey, bigKey, directKey} {
		if gcs.hasObject(k) {
			t.Fatalf("object %s still present after DeleteObjects", k)
		}
	}

	// Single Delete on already-deleted key (GCS returns 404 NoSuchKey) is idempotent.
	if err := c.Delete(ctx, smallKey); err != nil {
		t.Fatalf("idempotent Delete on GCS 404 NoSuchKey failed: %v", err)
	}

	// Single Delete on a wrong bucket (GCS returns 404 NoSuchBucket) MUST still return an error.
	wrongBucketClient := NewClient("https://storage.googleapis.com", "nonexistent-bucket", testGCSAccessKey, testGCSSecretKey)
	if err := wrongBucketClient.Delete(ctx, smallKey); err == nil {
		t.Fatal("Delete on nonexistent bucket (NoSuchBucket) must return an error")
	}

	// Verify Accept-Encoding: identity was still sent on the wire while omitted from SignedHeaders.
	if gcs.seenAcceptEncoding.Load() == 0 {
		t.Fatal("expected Accept-Encoding: identity to remain on wire after being excluded from SignedHeaders")
	}
	gcs.assertNoRejects(t)
}

func TestGCSCompatDeleteObjectsCachesUnsupportedAcrossCalls(t *testing.T) {
	// Simulate a custom domain / local proxy fronting GCS where the hostname is
	// not storage.googleapis.com, so batchDeleteUnsupported starts false.
	gcs := newStrictGCSMockServer(t, false)
	tr := newSharedTransport()
	resetClientCacheForTest(t, &http.Client{Transport: tr})
	t.Setenv("AOTA_S3_REGION", "us-central1")

	ctx := context.Background()
	c := NewClient(gcs.srv.URL, testGCSBucket, testGCSAccessKey, testGCSSecretKey)

	for _, k := range []string{"k/1", "k/2", "k/3", "k/4"} {
		if err := c.Upload(ctx, k, bytes.NewReader([]byte(k)), "application/octet-stream"); err != nil {
			t.Fatalf("upload %s: %v", k, err)
		}
	}

	// First multi-key call probes POST /?delete once -> gets 501 -> falls back to single DELETE
	// and caches batchDeleteUnsupported=true on the client.
	del1, err := c.DeleteObjects(ctx, []string{"k/1", "k/2"})
	if err != nil || len(del1) != 2 {
		t.Fatalf("first DeleteObjects: deleted=%v err=%v", del1, err)
	}
	if gcs.batchDeleteAttempts.Load() != 1 {
		t.Fatalf("batchDeleteAttempts after call 1 = %d, want 1", gcs.batchDeleteAttempts.Load())
	}

	// Second multi-key call must NOT issue another doomed POST /?delete.
	del2, err := c.DeleteObjects(ctx, []string{"k/3", "k/4", "k/missing"})
	if err != nil || len(del2) != 3 {
		t.Fatalf("second DeleteObjects: deleted=%v err=%v", del2, err)
	}
	if gcs.batchDeleteAttempts.Load() != 1 {
		t.Fatalf("batchDeleteAttempts after call 2 = %d, want 1 (cached fallback)", gcs.batchDeleteAttempts.Load())
	}
	gcs.assertNoRejects(t)
}

// TestGCSLiveSmoke is an opt-in end-to-end smoke test against a real Google
// Cloud Storage bucket using S3 HMAC credentials. It skips automatically unless
// AOTA_TEST_GCS_BUCKET, AOTA_TEST_GCS_ACCESS_KEY, and AOTA_TEST_GCS_SECRET_KEY
// are provided in the environment.
func TestGCSLiveSmoke(t *testing.T) {
	bucket := strings.TrimSpace(os.Getenv("AOTA_TEST_GCS_BUCKET"))
	accessKey := strings.TrimSpace(os.Getenv("AOTA_TEST_GCS_ACCESS_KEY"))
	secretKey := strings.TrimSpace(os.Getenv("AOTA_TEST_GCS_SECRET_KEY"))
	if bucket == "" || accessKey == "" || secretKey == "" {
		t.Skip("skipping live GCS smoke test: set AOTA_TEST_GCS_BUCKET, AOTA_TEST_GCS_ACCESS_KEY, and AOTA_TEST_GCS_SECRET_KEY to run")
	}
	endpoint := strings.TrimSpace(os.Getenv("AOTA_TEST_GCS_ENDPOINT"))
	if endpoint == "" {
		endpoint = "https://storage.googleapis.com"
	}
	if region := strings.TrimSpace(os.Getenv("AOTA_TEST_GCS_REGION")); region != "" {
		t.Setenv("AOTA_S3_REGION", region)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	prefix := fmt.Sprintf("aota-smoke-%d/", time.Now().UnixNano())
	smallKey := prefix + "small.bin"
	multipartKey := prefix + "multipart.bin"
	c := NewClient(endpoint, bucket, accessKey, secretKey)

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = c.DeleteObjects(cleanCtx, []string{smallKey, multipartKey})
	})

	// 1. Small PutObject + Head + Download + Range + PresignDownload
	smallPayload := makePatternData(64 << 10)
	if err := c.Upload(ctx, smallKey, bytes.NewReader(smallPayload), "application/octet-stream"); err != nil {
		t.Fatalf("live GCS small Upload: %v", err)
	}
	if sz, err := c.Size(ctx, smallKey); err != nil || sz != int64(len(smallPayload)) {
		t.Fatalf("live GCS Size = %d (%v), want %d", sz, err, len(smallPayload))
	}
	ra, err := NewRangeReaderAt(ctx, c, smallKey, int64(len(smallPayload)))
	if err != nil {
		t.Fatalf("live GCS RangeReaderAt: %v", err)
	}
	buf := make([]byte, 4096)
	if n, err := ra.ReadAt(buf, 1024); err != nil || n != len(buf) || !bytes.Equal(buf, smallPayload[1024:1024+len(buf)]) {
		t.Fatalf("live GCS RangeReaderAt.ReadAt: n=%d err=%v", n, err)
	}
	dlURL, err := c.PresignDownload(ctx, smallKey, `attachment; filename="smoke.bin"`, 5*time.Minute)
	if err != nil {
		t.Fatalf("live GCS PresignDownload: %v", err)
	}
	resp, err := http.Get(dlURL) //nolint:gosec // URL generated by PresignDownload for configured test bucket
	if err != nil {
		t.Fatalf("live GCS GET presigned URL: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotBody, smallPayload) {
		t.Fatalf("live GCS GET presigned status=%d len=%d", resp.StatusCode, len(gotBody))
	}

	// 2. Explicit direct multipart flow (Create -> PresignUploadPart -> PUT -> Complete)
	upID, err := c.CreateMultipartUpload(ctx, multipartKey, "application/octet-stream")
	if err != nil {
		t.Fatalf("live GCS CreateMultipartUpload: %v", err)
	}
	partURL, err := c.PresignUploadPart(ctx, multipartKey, upID, 1, 5*time.Minute)
	if err != nil {
		_ = c.AbortMultipartUpload(ctx, multipartKey, upID)
		t.Fatalf("live GCS PresignUploadPart: %v", err)
	}
	mpPayload := makePatternData(32 << 10)
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, bytes.NewReader(mpPayload))
	if err != nil {
		t.Fatal(err)
	}
	putReq.ContentLength = int64(len(mpPayload))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		_ = c.AbortMultipartUpload(ctx, multipartKey, upID)
		t.Fatalf("live GCS PUT part: %v", err)
	}
	_, _ = io.Copy(io.Discard, putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK || putResp.Header.Get("ETag") == "" {
		_ = c.AbortMultipartUpload(ctx, multipartKey, upID)
		t.Fatalf("live GCS PUT part status=%d etag=%q", putResp.StatusCode, putResp.Header.Get("ETag"))
	}
	if err := c.CompleteMultipartUpload(ctx, multipartKey, upID, []string{putResp.Header.Get("ETag")}); err != nil {
		t.Fatalf("live GCS CompleteMultipartUpload: %v", err)
	}

	// 3. List + DeleteObjects + idempotent Delete on already-deleted key
	listed, err := c.List(ctx, prefix)
	if err != nil || len(listed) != 2 {
		t.Fatalf("live GCS List = %v (err=%v), want 2 objects", listed, err)
	}
	deleted, err := c.DeleteObjects(ctx, []string{smallKey, multipartKey})
	if err != nil || len(deleted) != 2 {
		t.Fatalf("live GCS DeleteObjects = %v (err=%v), want 2", deleted, err)
	}
	if err := c.Delete(ctx, smallKey); err != nil {
		t.Fatalf("live GCS idempotent Delete on 404 NoSuchKey: %v", err)
	}
}

func TestStrictGCSMockEnforcesRealRules(t *testing.T) {
	gcs := newStrictGCSMockServer(t, false)
	ctx := context.Background()

	// 1. Forbidden checksum header is rejected with 400 InvalidArgument.
	req1, _ := http.NewRequestWithContext(ctx, http.MethodPut, gcs.srv.URL+"/"+testGCSBucket+"/a", bytes.NewReader([]byte("x")))
	req1.Header.Set("X-Amz-Checksum-Crc32", "AAAAAA==")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusBadRequest {
		t.Fatalf("checksum header status = %d, want 400", resp1.StatusCode)
	}

	// 2. aws-chunked Content-Encoding is rejected with 400 InvalidArgument.
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPut, gcs.srv.URL+"/"+testGCSBucket+"/a", bytes.NewReader([]byte("x")))
	req2.Header.Set("Content-Encoding", "aws-chunked")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("aws-chunked status = %d, want 400", resp2.StatusCode)
	}

	// 3. Signed Accept-Encoding header is rejected with 403 SignatureDoesNotMatch.
	req3, _ := http.NewRequestWithContext(ctx, http.MethodGet, gcs.srv.URL+"/"+testGCSBucket+"/a", nil)
	req3.Header.Set("X-Amz-Date", "20260719T000000Z")
	req3.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	req3.Header.Set("Accept-Encoding", "identity")
	req3.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testGCSAccessKey+"/20260719/auto/s3/aws4_request, SignedHeaders=accept-encoding;host;x-amz-content-sha256;x-amz-date, Signature=00")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("signed accept-encoding status = %d, want 403", resp3.StatusCode)
	}
}
