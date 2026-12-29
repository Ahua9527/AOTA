package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

func resetClientCacheForTest(t *testing.T, customClient *http.Client) {
	t.Helper()
	clientCacheMu.Lock()
	origClient := sharedHTTPClient
	origCache := clientCache
	origOrder := clientCacheOrder
	clientCache = make(map[clientCacheKey]*Client, maxClientCacheEntries)
	clientCacheOrder = nil
	if customClient != nil {
		sharedHTTPClient = customClient
	}
	clientCacheMu.Unlock()

	t.Cleanup(func() {
		clientCacheMu.Lock()
		if customClient != nil {
			if tr, ok := customClient.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		}
		sharedHTTPClient = origClient
		clientCache = origCache
		clientCacheOrder = origOrder
		clientCacheMu.Unlock()
	})
}

func TestTargetFollowsSDKRouting(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://s3.example.com", "HTTPS://S3.Example.COM:443/", true},
		{"http://s3.example.com:80", "http://s3.example.com", true},
		{"https://s3.example.com/gateway", "https://s3.example.com/gateway/", true},
		{"https://s3.example.com/gateway//", "https://s3.example.com/gateway/", false},
		{"https://s3.example.com/Gateway", "https://s3.example.com/gateway", false},
		{"http://s3.example.com", "https://s3.example.com", false},
		{"https://s3.example.com:80", "https://s3.example.com", false},
		{"https://s3.example.com:9000", "https://s3.example.com", false},
		{"http://[FE80::1%25LinkA]:9000", "http://[fe80::1%25LinkA]:9000", true},
		{"http://[fe80::1%25LinkA]:9000", "http://[fe80::1%25linka]:9000", false},
	} {
		a, errA := Target(tc.a, "bucket")
		b, errB := Target(tc.b, "bucket")
		if errA != nil || errB != nil || (a == b) != tc.same {
			t.Errorf("%s vs %s: %q %q (%v, %v), want same=%v", tc.a, tc.b, a, b, errA, errB, tc.same)
		}
	}
	a, _ := Target("https://s3.example.com", "bucket")
	if b, _ := Target("https://s3.example.com", "Bucket"); a == b {
		t.Error("buckets differing in case must not match")
	}
}

func TestTargetParityWithSDKResolver(t *testing.T) {
	cases := []struct {
		endpoint string
		bucket   string
	}{
		{"https://s3.example.com", "bucket"},
		{"https://s3.example.com/", "bucket"},
		{"https://s3.example.com///", "bucket"},
		{"HTTPS://S3.Example.COM:443/", "bucket"},
		{"HTTPS://S3.EXAMPLE.COM:9000/Gateway/Prefix", "bucket"},
		{"https://s3.example.com:", "bucket"},
		{"https://s3.example.com:0443", "bucket"},
		{"http://s3.example.com:80", "bucket"},
		{"https://s3.example.com:80", "bucket"},
		{"http://s3.example.com:443", "bucket"},
		{"https://s3.example.com/gateway", "bucket"},
		{"https://s3.example.com/gateway/", "bucket"},
		{"https://s3.example.com/gateway//", "bucket"},
		{"https://s3.example.com/a/b/c", "bucket"},
		{"https://s3.example.com/a/b/c/", "bucket"},
		{"https://s3.example.com/a/b/c//", "bucket"},
		{"https://s3.example.com/a/./b", "bucket"},
		{"https://s3.example.com/a/../b", "bucket"},
		{"https://s3.example.com/Gateway/Sub", "Bucket.Name-1_2~3"},
		{"https://s3.example.com/a%20b", "bucket"},
		{"https://s3.example.com/a%2Fb", "bucket"},
		{"https://s3.example.com/gw%2520", "bucket"},
		{"http:///gw", "bucket"},
		{"https://user:pass@s3.example.com/gw", "bucket"},
		{"https://s3.example.com/gw#frag", "bucket"},
		{"https://s3.example.com/gw?x=1", "bucket"},
		{"https://s3.example.com/gw?", "bucket"},
		{"http://127.0.0.1:9000", "releases"},
		{"http://[::1]:80", "releases"},
		{"https://[::1]:443/gw", "releases"},
		{"http://[FE80::1%25LinkA]:9000", "releases"},
		{"http://[FE80::1%25LinkA]:80", "releases"},
		{"https://s3.example.com", "my bucket"},
		{"https://s3.example.com", "a/b"},
		{"https://s3.example.com", ""},
		{"", "bucket"},
		{"://bad-endpoint", "bucket"},
		{"ftp://s3.example.com", "bucket"},
		{"https://s3.example.com", "arn:aws:s3:::my-bucket"},
		{"https://s3.example.com", "demo--usw2-az1--x-s3"},
	}

	region := s3Region()
	resolver := awss3.NewDefaultEndpointResolverV2()
	for _, tc := range cases {
		got, errGot := Target(tc.endpoint, tc.bucket)
		resolved, errSDK := resolver.ResolveEndpoint(context.Background(), awss3.EndpointParameters{
			Bucket:         aws.String(tc.bucket),
			Region:         aws.String(region),
			Endpoint:       aws.String(tc.endpoint),
			ForcePathStyle: aws.Bool(true),
		})
		var want string
		if errSDK == nil {
			want = normalizeTargetURI(resolved.URI)
		}
		if (errGot != nil) != (errSDK != nil) || got != want {
			t.Errorf("Target(%q, %q) = (%q, %v), SDK = (%q, %v)", tc.endpoint, tc.bucket, got, errGot, want, errSDK)
		}
	}
}

func TestClientCacheIsolationAndEviction(t *testing.T) {
	resetClientCacheForTest(t, nil)

	c1 := NewClient("https://s3.example.com", "bkt", "ak-1", "sk-secret-value-1")
	c2 := NewClient("https://s3.example.com", "bkt", "ak-1", "sk-secret-value-1")
	if c1 != c2 {
		t.Fatal("identical config must return cached *Client")
	}
	if strings.Contains(c1.CacheKey(), "sk-secret-value-1") || strings.Contains(c1.CacheKey(), "ak-1") {
		t.Fatalf("CacheKey must never expose credentials: %q", c1.CacheKey())
	}

	// Changing any single credential/target dimension must isolate the client & cache key.
	variants := []*Client{
		NewClient("https://s3-b.example.com", "bkt", "ak-1", "sk-secret-value-1"),
		NewClient("https://s3.example.com", "bkt-2", "ak-1", "sk-secret-value-1"),
		NewClient("https://s3.example.com", "bkt", "ak-2", "sk-secret-value-1"),
		NewClient("https://s3.example.com", "bkt", "ak-1", "sk-secret-value-2"),
	}
	for i, v := range variants {
		if v == c1 || v.CacheKey() == c1.CacheKey() {
			t.Fatalf("variant %d collided with c1", i)
		}
	}

	// Changing AOTA_S3_REGION must also produce a distinct client.
	t.Setenv("AOTA_S3_REGION", "us-west-2")
	cRegion := NewClient("https://s3.example.com", "bkt", "ak-1", "sk-secret-value-1")
	if cRegion == c1 || cRegion.CacheKey() == c1.CacheKey() {
		t.Fatal("different AOTA_S3_REGION must not reuse cached *Client")
	}

	// Bounded cache size never exceeds maxClientCacheEntries.
	for i := 0; i < maxClientCacheEntries*2; i++ {
		_ = NewClient("https://s3.example.com", fmt.Sprintf("bkt-evict-%d", i), "ak", "sk")
	}
	clientCacheMu.RLock()
	size := len(clientCache)
	clientCacheMu.RUnlock()
	if size > maxClientCacheEntries {
		t.Fatalf("clientCache size = %d, want <= %d", size, maxClientCacheEntries)
	}
}

func TestClientPoolingHTTPAndGoroutineLeak(t *testing.T) {
	tr := newSharedTransport()
	resetClientCacheForTest(t, &http.Client{Transport: tr})

	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	// Warm one connection so baseline goroutine count includes the single pooled conn.
	if ok, err := NewClient(srv.URL, "bucket", "ak", "sk").HeadObject(context.Background(), "warmup"); err != nil || !ok {
		t.Fatalf("warmup HeadObject: ok=%v err=%v", ok, err)
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	gBefore := runtime.NumGoroutine()

	start := time.Now()
	for i := 0; i < 100; i++ {
		c := NewClient(srv.URL, "bucket", "ak", "sk")
		ok, err := c.HeadObject(context.Background(), fmt.Sprintf("k/%d", i))
		if err != nil || !ok {
			t.Fatalf("HeadObject %d: ok=%v err=%v", i, ok, err)
		}
	}
	elapsed := time.Since(start)
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	gAfter := runtime.NumGoroutine()
	delta := gAfter - gBefore
	t.Logf("AFTER_POOL_HTTP: calls=100 tcp_conns=%d goroutine_delta=%+d (before=%d after=%d) elapsed=%s",
		newConns.Load(), delta, gBefore, gAfter, elapsed)

	if newConns.Load() != 1 {
		t.Fatalf("tcp_conns = %d, want 1 (full keep-alive reuse)", newConns.Load())
	}
	if delta > 4 {
		t.Fatalf("goroutine leak detected: delta=%+d (before=%d after=%d)", delta, gBefore, gAfter)
	}
}

func TestClientPoolingTLSHandshakes(t *testing.T) {
	var newConns, tlsHandshakes atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			tlsHandshakes.Add(1)
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	tr := newSharedTransport()
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	resetClientCacheForTest(t, &http.Client{Transport: tr})

	if ok, err := NewClient(srv.URL, "bucket", "ak", "sk").HeadObject(context.Background(), "warmup"); err != nil || !ok {
		t.Fatalf("warmup TLS HeadObject: ok=%v err=%v", ok, err)
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	gBefore := runtime.NumGoroutine()

	start := time.Now()
	for i := 0; i < 50; i++ {
		c := NewClient(srv.URL, "bucket", "ak", "sk")
		ok, err := c.HeadObject(context.Background(), fmt.Sprintf("k/%d", i))
		if err != nil || !ok {
			t.Fatalf("TLS HeadObject %d: ok=%v err=%v", i, ok, err)
		}
	}
	elapsed := time.Since(start)
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	gAfter := runtime.NumGoroutine()
	delta := gAfter - gBefore
	t.Logf("AFTER_POOL_TLS: calls=50 tcp_conns=%d tls_handshakes=%d goroutine_delta=%+d (before=%d after=%d) elapsed=%s",
		newConns.Load(), tlsHandshakes.Load(), delta, gBefore, gAfter, elapsed)

	if newConns.Load() != 1 || tlsHandshakes.Load() != 1 {
		t.Fatalf("tcp_conns=%d tls_handshakes=%d, want 1 and 1", newConns.Load(), tlsHandshakes.Load())
	}
	if delta > 4 {
		t.Fatalf("TLS goroutine leak detected: delta=%+d", delta)
	}
}

type countingFile struct {
	f         *os.File
	bytesRead atomic.Int64
}

func (c *countingFile) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *countingFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.f.ReadAt(p, off)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *countingFile) Seek(offset int64, whence int) (int64, error) {
	return c.f.Seek(offset, whence)
}

func (c *countingFile) Stat() (os.FileInfo, error) {
	return c.f.Stat()
}

func TestUploadParallelMultipartWANAndDiskReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sizeMB int
		useTLS bool
	}{
		{"HTTP_32MB", 32, false},
		{"HTTP_48MB", 48, false},
		{"HTTPS_48MB", 48, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fileSize := int64(tc.sizeMB) << 20
			const streamRate = 16 << 20 // 16 MiB/s per stream
			const rtt = 20 * time.Millisecond

			tmp := filepath.Join(t.TempDir(), "payload.bin")
			data := make([]byte, fileSize)
			if _, err := rand.Read(data); err != nil {
				t.Fatal(err)
			}
			wantSum := sha256.Sum256(data)
			if err := os.WriteFile(tmp, data, 0o600); err != nil {
				t.Fatal(err)
			}

			var (
				mu            sync.Mutex
				parts         = map[int][]byte{}
				finalObj      []byte
				putCount      atomic.Int64
				partCount     atomic.Int64
				completeCount atomic.Int64
				inFlightParts atomic.Int64
				maxInFlight   atomic.Int64
			)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(rtt)
				q := r.URL.Query()
				switch r.Method {
				case http.MethodPost:
					if q.Has("uploads") {
						_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>big.bin</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
						return
					}
					if q.Get("uploadId") != "" {
						completeCount.Add(1)
						_, _ = io.Copy(io.Discard, r.Body)
						mu.Lock()
						var assembled bytes.Buffer
						for i := 1; i <= len(parts); i++ {
							assembled.Write(parts[i])
						}
						finalObj = assembled.Bytes()
						mu.Unlock()
						_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>big.bin</Key><ETag>"final"</ETag></CompleteMultipartUploadResult>`)
						return
					}
				case http.MethodPut:
					if q.Get("partNumber") != "" {
						cur := inFlightParts.Add(1)
						for {
							prev := maxInFlight.Load()
							if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
								break
							}
						}
						defer inFlightParts.Add(-1)
					}
					start := time.Now()
					body, err := io.ReadAll(r.Body)
					if err != nil {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					wantDur := time.Duration(float64(len(body)) / float64(streamRate) * float64(time.Second))
					if rem := wantDur - time.Since(start); rem > 0 {
						time.Sleep(rem)
					}
					if pn := q.Get("partNumber"); pn != "" {
						partCount.Add(1)
						n, _ := strconv.Atoi(pn)
						mu.Lock()
						parts[n] = body
						mu.Unlock()
						w.Header().Set("ETag", fmt.Sprintf(`"p%d"`, n))
					} else {
						putCount.Add(1)
						mu.Lock()
						finalObj = body
						mu.Unlock()
						w.Header().Set("ETag", `"single"`)
					}
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				}
			})

			var srv *httptest.Server
			if tc.useTLS {
				srv = httptest.NewTLSServer(handler)
				tr := newSharedTransport()
				tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				resetClientCacheForTest(t, &http.Client{Transport: tr})
			} else {
				srv = httptest.NewServer(handler)
				tr := newSharedTransport()
				resetClientCacheForTest(t, &http.Client{Transport: tr})
			}
			defer srv.Close()

			f, err := os.Open(tmp)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cf := &countingFile{f: f}

			c := NewClient(srv.URL, "bucket", "ak", "sk")
			start := time.Now()
			if err := c.Upload(context.Background(), "big.bin", cf, "application/octet-stream"); err != nil {
				t.Fatalf("Upload failed: %v", err)
			}
			elapsed := time.Since(start)
			readRatio := float64(cf.bytesRead.Load()) / float64(fileSize)
			t.Logf("AFTER_UPLOAD_%s: elapsed=%s disk_read_bytes=%d ratio=%.2fx puts=%d parts=%d completes=%d max_parallel=%d",
				tc.name, elapsed, cf.bytesRead.Load(), readRatio, putCount.Load(), partCount.Load(), completeCount.Load(), maxInFlight.Load())

			if cf.bytesRead.Load() != fileSize {
				t.Fatalf("disk_read_bytes = %d, want exactly %d (1.00x)", cf.bytesRead.Load(), fileSize)
			}
			if putCount.Load() != 0 || completeCount.Load() != 1 || partCount.Load() != fileSize/multipartPartSize {
				t.Fatalf("puts=%d parts=%d completes=%d, want 0, %d, 1", putCount.Load(), partCount.Load(), completeCount.Load(), fileSize/multipartPartSize)
			}
			if gotSum := sha256.Sum256(finalObj); gotSum != wantSum {
				t.Fatal("reassembled multipart upload SHA-256 mismatch")
			}
			wantMinParallel := int64(min(multipartWorkers, int(fileSize/multipartPartSize)))
			if maxInFlight.Load() < wantMinParallel-1 {
				t.Fatalf("max_parallel = %d, want >= %d", maxInFlight.Load(), wantMinParallel-1)
			}
		})
	}
}

func TestUploadMultipartAbortOnMidUploadDrop(t *testing.T) {
	tr := newSharedTransport()
	resetClientCacheForTest(t, &http.Client{Transport: tr})

	var aborted atomic.Bool
	var abortedID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.Method {
		case http.MethodPost:
			if q.Has("uploads") {
				_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>drop.bin</Key><UploadId>up-drop</UploadId></InitiateMultipartUploadResult>`)
				return
			}
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			if q.Get("partNumber") == "2" {
				// Simulate hard connection drop mid-upload on part 2.
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("ETag", `"ok"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if uid := q.Get("uploadId"); uid != "" {
				abortedID.Store(uid)
				aborted.Store(true)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	payload := bytes.NewReader(make([]byte, 24<<20))
	c := NewClient(srv.URL, "bucket", "ak", "sk")
	err := c.Upload(context.Background(), "drop.bin", payload, "application/octet-stream")
	if err == nil {
		t.Fatal("expected upload error on mid-upload connection drop")
	}
	if !aborted.Load() || abortedID.Load() != "up-drop" {
		t.Fatalf("expected AbortMultipartUpload(up-drop), got aborted=%v id=%v", aborted.Load(), abortedID.Load())
	}
}

func TestUploadMultipartFallbackOnMinimalMock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		createStatus int
		partStatus   int
		useOSFile    bool
	}{
		{"create_403_bytes", http.StatusForbidden, http.StatusOK, false},
		{"create_403_os_file", http.StatusForbidden, http.StatusOK, true},
		{"create_405_os_file", http.StatusMethodNotAllowed, http.StatusOK, true},
		{"create_501_os_file", http.StatusNotImplemented, http.StatusOK, true},
		{"part_501_os_file", http.StatusOK, http.StatusNotImplemented, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newSharedTransport()
			resetClientCacheForTest(t, &http.Client{Transport: tr})

			var (
				putBytes      []byte
				putContentLen int64
				aborted       atomic.Bool
				mu            sync.Mutex
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch r.Method {
				case http.MethodPost:
					if q.Has("uploads") {
						if tc.createStatus != http.StatusOK {
							w.WriteHeader(tc.createStatus)
							return
						}
						_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>fb.bin</Key><UploadId>up-fb</UploadId></InitiateMultipartUploadResult>`)
						return
					}
				case http.MethodPut:
					body, _ := io.ReadAll(r.Body)
					if q.Get("partNumber") != "" {
						w.WriteHeader(tc.partStatus)
						return
					}
					mu.Lock()
					putBytes = body
					putContentLen = r.ContentLength
					mu.Unlock()
					w.Header().Set("ETag", `"put"`)
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					if q.Get("uploadId") != "" {
						aborted.Store(true)
					}
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()

			// Build non-uniform 17 MiB payload so any offset/truncation bug is caught immediately.
			const payloadSize = 17 << 20
			want := make([]byte, payloadSize)
			for i := range want {
				want[i] = byte((i*37 + (i >> 12) + 11) & 0xff)
			}
			wantSum := sha256.Sum256(want)

			var body io.Reader
			if tc.useOSFile {
				path := filepath.Join(t.TempDir(), "payload.bin")
				if err := os.WriteFile(path, want, 0o600); err != nil {
					t.Fatal(err)
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				body = f
			} else {
				body = bytes.NewReader(want)
			}

			c := NewClient(srv.URL, "bucket", "ak", "sk")
			if err := c.Upload(context.Background(), "fb.bin", body, "application/octet-stream"); err != nil {
				t.Fatalf("Upload fallback failed: %v", err)
			}
			mu.Lock()
			got := putBytes
			gotLen := putContentLen
			mu.Unlock()
			if len(got) != payloadSize || gotLen != payloadSize {
				t.Fatalf("fallback PutObject len=%d Content-Length=%d, want %d", len(got), gotLen, payloadSize)
			}
			if gotSum := sha256.Sum256(got); gotSum != wantSum {
				t.Fatal("fallback PutObject SHA-256 mismatch (payload truncated or corrupted)")
			}
			if tc.createStatus == http.StatusOK && !aborted.Load() {
				t.Fatal("expected AbortMultipartUpload before falling back from UploadPart 501")
			}
		})
	}

	t.Run("create_403_and_put_403_returns_error", func(t *testing.T) {
		tr := newSharedTransport()
		resetClientCacheForTest(t, &http.Client{Transport: tr})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "bucket", "ak", "sk")
		err := c.Upload(context.Background(), "denied.bin", bytes.NewReader(make([]byte, 16<<20)), "application/octet-stream")
		if err == nil {
			t.Fatal("expected 403 error when both CreateMultipartUpload and PutObject are denied")
		}
		if s3HTTPStatusCode(err) != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (err=%v)", s3HTTPStatusCode(err), err)
		}
	})
}

func TestUploadSmallAndStreamUsesPutObject(t *testing.T) {
	tr := newSharedTransport()
	resetClientCacheForTest(t, &http.Client{Transport: tr})

	var puts, creates atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			creates.Add(1)
		}
		if r.Method == http.MethodPut {
			puts.Add(1)
			w.Header().Set("ETag", `"ok"`)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "bucket", "ak", "sk")
	// Small ReaderAt (<16 MiB)
	if err := c.Upload(context.Background(), "small.bin", bytes.NewReader([]byte("hello")), "text/plain"); err != nil {
		t.Fatal(err)
	}
	// Pure io.Reader stream (not ReaderAt)
	if err := c.Upload(context.Background(), "stream.bin", io.NopCloser(bytes.NewReader([]byte("stream"))), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if puts.Load() != 2 || creates.Load() != 0 {
		t.Fatalf("puts=%d creates=%d, want 2 and 0", puts.Load(), creates.Load())
	}
}

type deleteObjectsReqXML struct {
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

func TestDeleteObjectsBatchPartialAndFallback(t *testing.T) {
	t.Run("batches 1050 keys into 2 calls and reports partial errors", func(t *testing.T) {
		tr := newSharedTransport()
		resetClientCacheForTest(t, &http.Client{Transport: tr})

		var (
			mu          sync.Mutex
			invocations = make(map[string]int) // Amz-Sdk-Invocation-Id -> object count
			batchSizes  []int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
				body, _ := io.ReadAll(r.Body)
				var req deleteObjectsReqXML
				_ = xml.Unmarshal(body, &req)
				invID := r.Header.Get("Amz-Sdk-Invocation-Id")
				mu.Lock()
				if invID == "" {
					invID = fmt.Sprintf("call-%d", len(invocations)+1)
				}
				if _, seen := invocations[invID]; !seen {
					invocations[invID] = len(req.Objects)
					batchSizes = append(batchSizes, len(req.Objects))
				}
				mu.Unlock()
				var b strings.Builder
				b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult>`)
				for _, obj := range req.Objects {
					if strings.HasSuffix(obj.Key, "/deny") {
						b.WriteString(`<Error><Key>`)
						_ = xml.EscapeText(&b, []byte(obj.Key))
						b.WriteString(`</Key><Code>AccessDenied</Code><Message>denied</Message></Error>`)
						continue
					}
					b.WriteString(`<Deleted><Key>`)
					_ = xml.EscapeText(&b, []byte(obj.Key))
					b.WriteString(`</Key></Deleted>`)
				}
				b.WriteString(`</DeleteResult>`)
				respXML := b.String()
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set("Content-Length", strconv.Itoa(len(respXML)))
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, respXML)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		defer srv.Close()

		keys := make([]string, 1050)
		for i := range keys {
			if i == 10 || i == 1025 {
				keys[i] = fmt.Sprintf("k/%04d/deny", i)
			} else {
				keys[i] = fmt.Sprintf("k/%04d", i)
			}
		}
		// Include duplicate to verify deduplication.
		keys = append(keys, keys[0])

		c := NewClient(srv.URL, "bucket", "ak", "sk")
		deleted, err := c.DeleteObjects(context.Background(), keys)
		if err == nil {
			t.Fatal("expected partial error for denied keys")
		}
		mu.Lock()
		gotBatches := len(invocations)
		gotSizes := append([]int(nil), batchSizes...)
		mu.Unlock()
		if gotBatches != 2 || len(gotSizes) != 2 || gotSizes[0] != 1000 || gotSizes[1] != 50 {
			t.Fatalf("batch calls = %d (sizes=%v), want 2 calls with sizes [1000 50]", gotBatches, gotSizes)
		}
		if len(deleted) != 1048 {
			t.Fatalf("deleted = %d, want 1048", len(deleted))
		}
		for _, k := range deleted {
			if strings.HasSuffix(k, "/deny") {
				t.Fatalf("denied key %q reported as deleted", k)
			}
		}
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusOK} {
		t.Run(fmt.Sprintf("fallback_status_%d", status), func(t *testing.T) {
			tr := newSharedTransport()
			resetClientCacheForTest(t, &http.Client{Transport: tr})

			var singleDeletes atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(status)
					if status == http.StatusOK {
						// Minimal mock returning unrelated XML
						_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>x</UploadId></InitiateMultipartUploadResult>`)
					}
					return
				}
				if r.Method == http.MethodDelete {
					singleDeletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.WriteHeader(http.StatusMethodNotAllowed)
			}))
			defer srv.Close()

			c := NewClient(srv.URL, "bucket", "ak", "sk")
			deleted, err := c.DeleteObjects(context.Background(), []string{"a", "b", "c", "d"})
			if err != nil {
				t.Fatalf("fallback DeleteObjects failed: %v", err)
			}
			if len(deleted) != 4 || singleDeletes.Load() != 4 {
				t.Fatalf("deleted=%d singleDeletes=%d, want 4 and 4", len(deleted), singleDeletes.Load())
			}
		})
	}

	t.Run("http_200_partial_errors_distinguishes_nosuchkey_from_transient", func(t *testing.T) {
		tr := newSharedTransport()
		resetClientCacheForTest(t, &http.Client{Transport: tr})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
				body, _ := io.ReadAll(r.Body)
				var req deleteObjectsReqXML
				_ = xml.Unmarshal(body, &req)
				var b strings.Builder
				b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult>`)
				for _, obj := range req.Objects {
					switch {
					case strings.HasPrefix(obj.Key, "missing/"):
						b.WriteString(`<Error><Key>`)
						_ = xml.EscapeText(&b, []byte(obj.Key))
						b.WriteString(`</Key><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
					case strings.HasPrefix(obj.Key, "transient/"):
						b.WriteString(`<Error><Key>`)
						_ = xml.EscapeText(&b, []byte(obj.Key))
						b.WriteString(`</Key><Code>InternalError</Code><Message>try again</Message></Error>`)
					default:
						b.WriteString(`<Deleted><Key>`)
						_ = xml.EscapeText(&b, []byte(obj.Key))
						b.WriteString(`</Key></Deleted>`)
					}
				}
				b.WriteString(`</DeleteResult>`)
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, b.String())
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "bucket", "ak", "sk")
		// Mix of Deleted + NoSuchKey + transient InternalError:
		deleted, err := c.DeleteObjects(context.Background(), []string{"ok/1", "missing/2", "transient/3", "ok/4"})
		if err == nil {
			t.Fatal("expected error for transient InternalError key")
		}
		got := make(map[string]bool, len(deleted))
		for _, k := range deleted {
			got[k] = true
		}
		if len(deleted) != 3 || !got["ok/1"] || !got["missing/2"] || !got["ok/4"] || got["transient/3"] {
			t.Fatalf("deleted = %v, want ok/1, missing/2, ok/4 only", deleted)
		}

		// When all errors are NoSuchKey, DeleteObjects succeeds cleanly with nil error.
		deletedOnlyMissing, err := c.DeleteObjects(context.Background(), []string{"missing/a", "missing/b"})
		if err != nil {
			t.Fatalf("NoSuchKey-only batch returned error: %v", err)
		}
		if len(deletedOnlyMissing) != 2 {
			t.Fatalf("deletedOnlyMissing = %v, want 2 keys", deletedOnlyMissing)
		}
	})

	t.Run("403_does_not_fallback", func(t *testing.T) {
		tr := newSharedTransport()
		resetClientCacheForTest(t, &http.Client{Transport: tr})

		var singleDeletes atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.Method == http.MethodDelete {
				singleDeletes.Add(1)
			}
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "bucket", "ak", "sk")
		deleted, err := c.DeleteObjects(context.Background(), []string{"a", "b", "c"})
		if err == nil {
			t.Fatal("expected 403 error")
		}
		if len(deleted) != 0 || singleDeletes.Load() != 0 {
			t.Fatalf("403 must not fall back: deleted=%d singleDeletes=%d", len(deleted), singleDeletes.Load())
		}
	})
}

func BenchmarkTarget(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := Target("HTTPS://S3.Example.COM:443/gateway/", "releases")
		if err != nil {
			b.Fatal(err)
		}
	}
}
