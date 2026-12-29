package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUploadTransportDisablesHTTP2AndTunesBuffers(t *testing.T) {
	c := New("https://example.com", "tok")
	tr, ok := c.UploadHTTP.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected dedicated *http.Transport on UploadHTTP, got %T", c.UploadHTTP.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatalf("ForceAttemptHTTP2 = true, want false")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want non-nil empty map", tr.TLSNextProto)
	}
	if tr.MaxIdleConns < 32 || tr.MaxIdleConnsPerHost < 16 {
		t.Fatalf("idle conn pool too small: MaxIdleConns=%d MaxIdleConnsPerHost=%d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	if tr.WriteBufferSize != 256<<10 || tr.ReadBufferSize != 64<<10 {
		t.Fatalf("unexpected buffers: write=%d read=%d", tr.WriteBufferSize, tr.ReadBufferSize)
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}

	// Verify against a real TLS server with HTTP/2 enabled that parallel PUTs
	// negotiate HTTP/1.1 across multiple independent TCP connections.
	var maxInFlight, inFlight atomic.Int32
	var protos sync.Map
	var remoteAddrs sync.Map
	gate := make(chan struct{})
	var arrived atomic.Int32

	s3Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protos.Store(r.Proto, true)
		remoteAddrs.Store(r.RemoteAddr, true)
		cur := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		if arrived.Add(1) == 4 {
			close(gate)
		}
		select {
		case <-gate:
		case <-time.After(2 * time.Second):
		}
		_, _ = io.Copy(io.Discard, r.Body)
		inFlight.Add(-1)
		w.Header().Set("ETag", `"e1"`)
		w.WriteHeader(http.StatusOK)
	}))
	s3Srv.EnableHTTP2 = true
	s3Srv.StartTLS()
	defer s3Srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(s3Srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}

	pkg := filepath.Join(t.TempDir(), "parts.bin")
	if err := os.WriteFile(pkg, bytes.Repeat([]byte("x"), 4<<16), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(pkg)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	etags, err := c.UploadParts(context.Background(), f, 4<<16, 1<<16, 4, func(i int) string {
		return fmt.Sprintf("%s/part/%d", s3Srv.URL, i+1)
	}, nil)
	if err != nil {
		t.Fatalf("UploadParts failed: %v", err)
	}
	if len(etags) != 4 {
		t.Fatalf("etags = %v, want 4", etags)
	}
	if _, ok := protos.Load("HTTP/1.1"); !ok {
		t.Fatalf("expected HTTP/1.1 negotiation against H2-capable TLS server")
	}
	if _, hasH2 := protos.Load("HTTP/2.0"); hasH2 {
		t.Fatalf("UploadHTTP unexpectedly negotiated HTTP/2.0")
	}
	uniqueAddrs := 0
	remoteAddrs.Range(func(_, _ any) bool {
		uniqueAddrs++
		return true
	})
	if uniqueAddrs < 4 {
		t.Fatalf("expected >=4 independent TCP connections for 4 concurrent parts, got %d", uniqueAddrs)
	}
}

func TestWaitDirectUploadExponentialBackoff(t *testing.T) {
	origInit, origMax := directPollInitialInterval, directPollMaxInterval
	directPollInitialInterval = 20 * time.Millisecond
	directPollMaxInterval = 120 * time.Millisecond
	defer func() {
		directPollInitialInterval = origInit
		directPollMaxInterval = origMax
	}()

	var polls atomic.Int32
	var times []time.Time
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		n := polls.Add(1)
		switch {
		case n == 2:
			// Transient 503 should be retried without aborting wait.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"BUSY","message":"retry"}}`))
		case n < 5:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "upl_1", "status": "processing"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"data": map[string]any{"id": "upl_1", "status": "done", "result": map[string]any{"release": map[string]any{"id": "rel_fast"}}},
			})
		}
	}))
	defer srv.Close()

	start := time.Now()
	c := New(srv.URL, "tok")
	res, err := c.waitDirectUpload(context.Background(), directUploadStatus{ID: "upl_1", Status: "processing"})
	dur := time.Since(start)
	if err != nil || res.Release.ID != "rel_fast" {
		t.Fatalf("waitDirectUpload = %+v, %v", res, err)
	}
	if polls.Load() != 5 {
		t.Fatalf("polls = %d, want 5", polls.Load())
	}
	// Backoff sequence: 20 + 40 + 80 + 120 + 120 = 380ms (well under 1s).
	if dur < 250*time.Millisecond || dur > 2*time.Second {
		t.Fatalf("unexpected total poll duration %v", dur)
	}
	mu.Lock()
	defer mu.Unlock()
	// First poll should happen promptly (<< 3s), and later intervals should grow.
	firstGap := times[0].Sub(start)
	lastGap := times[4].Sub(times[3])
	if firstGap > 100*time.Millisecond {
		t.Fatalf("first poll gap = %v, want fast initial poll", firstGap)
	}
	if lastGap <= firstGap {
		t.Fatalf("expected exponential backoff growth: first=%v last=%v", firstGap, lastGap)
	}
}

func TestCompleteDirectUploadRetriesTransientErrors(t *testing.T) {
	origBase := directCompleteRetryBase
	directCompleteRetryBase = 15 * time.Millisecond
	defer func() { directCompleteRetryBase = origBase }()

	t.Run("retries_network_and_5xx", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch attempts.Add(1) {
			case 1:
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					conn.Close()
				}
			case 2:
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"S3","message":"temporary"}}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "upl_1", "status": "processing"}})
			}
		}))
		defer srv.Close()

		st, err := New(srv.URL, "tok").completeDirectUpload(context.Background(), "upl_1", []map[string]any{{"number": 1, "etag": `"e1"`}})
		if err != nil || st.Status != "processing" {
			t.Fatalf("completeDirectUpload = %+v, %v", st, err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
	})

	t.Run("does_not_retry_4xx", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"BAD_REQUEST","message":"bad parts"}}`))
		}))
		defer srv.Close()

		_, err := New(srv.URL, "tok").completeDirectUpload(context.Background(), "upl_1", nil)
		if err == nil {
			t.Fatal("expected error on 400")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (4xx must not retry)", attempts.Load())
		}
	})
}

type stallingConn struct {
	net.Conn
	limit   int64
	written atomic.Int64
	closed  chan struct{}
	once    sync.Once
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if c.written.Load() >= c.limit {
		<-c.closed
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

func (c *stallingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type pacedConn struct {
	net.Conn
	chunk int
	delay time.Duration
}

func (c *pacedConn) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), c.chunk)
		w, err := c.Conn.Write(p[:n])
		total += w
		if err != nil {
			return total, err
		}
		p = p[w:]
		time.Sleep(c.delay)
	}
	return total, nil
}

func TestPutPartMidDropAndStallWatchdog(t *testing.T) {
	origStall, origRetry := directPartStallTimeout, directPartRetryBase
	directPartStallTimeout = 200 * time.Millisecond
	directPartRetryBase = 20 * time.Millisecond
	defer func() {
		directPartStallTimeout = origStall
		directPartRetryBase = origRetry
	}()

	t.Run("mid_part_drop_retries_and_rolls_back_progress", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				_, _ = io.CopyN(io.Discard, r.Body, 32<<10)
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					conn.Close()
				}
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"etag-recovered"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		const size = 2 << 20
		pkg := filepath.Join(t.TempDir(), "part.bin")
		if err := os.WriteFile(pkg, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(pkg)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		var lastSent atomic.Int64
		etags, err := New(srv.URL, "tok").UploadParts(context.Background(), f, size, size, 1, func(int) string {
			return srv.URL + "/part/1"
		}, func(sent, total int64) {
			lastSent.Store(sent)
		})
		if err != nil || len(etags) != 1 || etags[0] != `"etag-recovered"` {
			t.Fatalf("UploadParts = %v, %v", etags, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if got := lastSent.Load(); got != size {
			t.Fatalf("final progress sent = %d, want %d (rollback failed)", got, size)
		}
	})

	t.Run("stalled_socket_aborts_promptly_and_recovers", func(t *testing.T) {
		var dialCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				return
			}
			w.Header().Set("ETag", `"etag-after-stall"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		tr := c.UploadHTTP.Transport.(*http.Transport)
		baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := baseDial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// Stall mid-body on the first TCP connection regardless of OS socket
			// buffer size, simulating a dead half-open socket with a full window.
			if dialCount.Add(1) == 1 {
				return &stallingConn{Conn: conn, limit: 64 << 10, closed: make(chan struct{})}, nil
			}
			return conn, nil
		}

		const size = 1 << 20
		pkg := filepath.Join(t.TempDir(), "stall.bin")
		if err := os.WriteFile(pkg, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(pkg)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		start := time.Now()
		etags, err := c.UploadParts(context.Background(), f, size, size, 1, func(int) string {
			return srv.URL + "/part/1"
		}, nil)
		dur := time.Since(start)
		if err != nil || etags[0] != `"etag-after-stall"` {
			t.Fatalf("UploadParts = %v, %v", etags, err)
		}
		if dialCount.Load() != 2 {
			t.Fatalf("dials = %d, want 2", dialCount.Load())
		}
		if dur > 2*time.Second {
			t.Fatalf("stall recovery took %v, expected prompt abort around %v", dur, directPartStallTimeout)
		}
	})

	t.Run("permanent_stall_reports_stalled_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		tr := c.UploadHTTP.Transport.(*http.Transport)
		baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := baseDial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &stallingConn{Conn: conn, limit: 64 << 10, closed: make(chan struct{})}, nil
		}

		const size = 1 << 20
		pkg := filepath.Join(t.TempDir(), "perm-stall.bin")
		_ = os.WriteFile(pkg, make([]byte, size), 0o600)
		f, _ := os.Open(pkg)
		defer f.Close()

		start := time.Now()
		_, err := c.UploadParts(context.Background(), f, size, size, 1, func(int) string {
			return srv.URL + "/part/1"
		}, nil)
		dur := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "upload stalled") {
			t.Fatalf("expected upload stalled error, got %v", err)
		}
		if dur > 3*time.Second {
			t.Fatalf("permanent stall took %v, expected fast abort across 3 attempts", dur)
		}
	})

	t.Run("slow_steady_upload_not_falsely_aborted", func(t *testing.T) {
		// Exercise BOTH steady mid-body progress (paced over ~360ms > stallTimeout)
		// AND slow post-EOF server response (280ms > stallTimeout after all body
		// bytes are written to the transport). Neither should trigger a stall.
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(280 * time.Millisecond)
			w.Header().Set("ETag", `"etag-steady"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		tr := c.UploadHTTP.Transport.(*http.Transport)
		baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := baseDial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// 256KB transport buffer flushes every ~60ms (< 200ms stallTimeout).
			return &pacedConn{Conn: conn, chunk: 64 << 10, delay: 15 * time.Millisecond}, nil
		}

		const size = 1536 << 10 // 1.5 MiB: 6 flushes (~360ms before EOF)
		pkg := filepath.Join(t.TempDir(), "steady.bin")
		_ = os.WriteFile(pkg, make([]byte, size), 0o600)
		f, _ := os.Open(pkg)
		defer f.Close()

		etags, err := c.UploadParts(context.Background(), f, size, size, 1, func(int) string {
			return srv.URL + "/part/1"
		}, nil)
		if err != nil || etags[0] != `"etag-steady"` || attempts.Load() != 1 {
			t.Fatalf("steady upload should succeed on attempt 1: etags=%v attempts=%d err=%v", etags, attempts.Load(), err)
		}
	})

	t.Run("post_eof_slow_server_uses_response_header_timeout", func(t *testing.T) {
		// Small body drains into kernel TCP buffer immediately (EOF in <1ms).
		// A healthy server taking longer than stallTimeout must succeed, while a
		// hung server is still caught by Transport.ResponseHeaderTimeout.
		var attempts atomic.Int32
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if attempts.Add(1) == 1 {
				// Hang forever on attempt 1 -> caught by ResponseHeaderTimeout.
				select {
				case <-unblock:
				case <-r.Context().Done():
				}
				return
			}
			// Attempt 2 exceeds stallTimeout (200ms) but stays under
			// ResponseHeaderTimeout (500ms) -> must succeed without stall abort.
			time.Sleep(300 * time.Millisecond)
			w.Header().Set("ETag", `"etag-post-eof"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		defer close(unblock)

		c := New(srv.URL, "tok")
		c.UploadHTTP.Transport.(*http.Transport).ResponseHeaderTimeout = 500 * time.Millisecond

		const size = 64 << 10
		pkg := filepath.Join(t.TempDir(), "post-eof.bin")
		_ = os.WriteFile(pkg, make([]byte, size), 0o600)
		f, _ := os.Open(pkg)
		defer f.Close()

		etags, err := c.UploadParts(context.Background(), f, size, size, 1, func(int) string {
			return srv.URL + "/part/1"
		}, nil)
		if err != nil || etags[0] != `"etag-post-eof"` || attempts.Load() != 2 {
			t.Fatalf("post-EOF test failed: etags=%v attempts=%d err=%v", etags, attempts.Load(), err)
		}
	})
}

func TestDoMultipartExactContentLengthAndMidDropRetry(t *testing.T) {
	origRetry := multipartRetryBase
	multipartRetryBase = 15 * time.Millisecond
	defer func() { multipartRetryBase = origRetry }()

	t.Run("exact_content_length_and_payload_integrity", func(t *testing.T) {
		payload := bytes.Repeat([]byte("multipart-exact-body-"), 4096)
		var gotCL int64
		var gotField, gotFileName string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCL = r.ContentLength
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotField = r.FormValue("variant_id")
			fh := r.MultipartForm.File["app_file"][0]
			gotFileName = fh.Filename
			rc, err := fh.Open()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			gotBody, _ = io.ReadAll(rc)
			rc.Close()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"release": map[string]any{"id": "rel_cl"}}})
		}))
		defer srv.Close()

		pkg := filepath.Join(t.TempDir(), "Orbit.dmg")
		if err := os.WriteFile(pkg, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		var res UploadResult
		err := New(srv.URL, "tok").doMultipart(context.Background(), srv.URL+"/upload", "app_file", pkg, map[string]string{"variant_id": "var_9"}, nil, &res)
		if err != nil || res.Release.ID != "rel_cl" {
			t.Fatalf("doMultipart = %+v, %v", res, err)
		}
		if gotCL <= int64(len(payload)) {
			t.Fatalf("ContentLength = %d, want exact precomputed length > %d (not -1 chunked)", gotCL, len(payload))
		}
		if gotField != "var_9" || gotFileName != "Orbit.dmg" || !bytes.Equal(gotBody, payload) {
			t.Fatalf("multipart payload mismatch: field=%q file=%q bodyLen=%d", gotField, gotFileName, len(gotBody))
		}
	})

	t.Run("retries_mid_upload_drop_when_request_key_set", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				_, _ = io.CopyN(io.Discard, r.Body, 64<<10)
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					conn.Close()
				}
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"release": map[string]any{"id": "rel_retry_ok"}}})
		}))
		defer srv.Close()

		pkg := filepath.Join(t.TempDir(), "big.dmg")
		if err := os.WriteFile(pkg, make([]byte, 8<<20), 0o600); err != nil {
			t.Fatal(err)
		}
		var res UploadResult
		err := New(srv.URL, "tok").doMultipart(context.Background(), srv.URL+"/upload", "app_file", pkg, map[string]string{
			"variant_id": "var_1", "request_key": "rk-mid-drop", "source_sha256": "abc",
		}, nil, &res)
		if err != nil || res.Release.ID != "rel_retry_ok" {
			t.Fatalf("expected clean retry recovery, got res=%+v err=%v", res, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("does_not_retry_without_request_key", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = io.CopyN(io.Discard, r.Body, 64<<10)
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				conn.Close()
			}
		}))
		defer srv.Close()

		pkg := filepath.Join(t.TempDir(), "big-no-key.dmg")
		_ = os.WriteFile(pkg, make([]byte, 8<<20), 0o600)
		var res UploadResult
		err := New(srv.URL, "tok").doMultipart(context.Background(), srv.URL+"/upload", "app_file", pkg, map[string]string{"variant_id": "var_1"}, nil, &res)
		if err == nil {
			t.Fatal("expected network error without request_key")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("does_not_retry_after_full_body_sent", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				conn.Close()
			}
		}))
		defer srv.Close()

		pkg := filepath.Join(t.TempDir(), "small.dmg")
		_ = os.WriteFile(pkg, []byte("small"), 0o600)
		var res UploadResult
		err := New(srv.URL, "tok").doMultipart(context.Background(), srv.URL+"/upload", "app_file", pkg, map[string]string{
			"variant_id": "var_1", "request_key": "rk-post-body",
		}, nil, &res)
		if err == nil {
			t.Fatal("expected error when reply drops after full body transmission")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (must not silently resend after full body delivery)", attempts.Load())
		}
	})
}

func TestUploadConfigAndLANCacheCachingAndTimeouts(t *testing.T) {
	// Verify default LAN probe timeouts are LAN-realistic (<< 10s).
	if lanProbeDialTimeout > time.Second || lanProbeTimeout > 2*time.Second {
		t.Fatalf("LAN probe timeouts too high: dial=%v total=%v", lanProbeDialTimeout, lanProbeTimeout)
	}

	t.Run("single_flight_upload_config_and_error_not_cached", func(t *testing.T) {
		var hits atomic.Int32
		var failFirst atomic.Bool
		failFirst.Store(true)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			time.Sleep(25 * time.Millisecond)
			if failFirst.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"TEMP","message":"try again"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"storage_type": "s3", "upload_receipts": true}})
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		if _, err := c.UploadConfig(context.Background()); err == nil {
			t.Fatal("expected initial 503 error")
		}
		// Now run 8 concurrent callers; all should share 1 single HTTP request.
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cfg, err := c.UploadConfig(context.Background())
				if err != nil {
					errs <- err
					return
				}
				if cfg.StorageType != "s3" || !cfg.UploadReceipts {
					errs <- fmt.Errorf("unexpected cfg: %+v", cfg)
					return
				}
				cfg.StorageType = "mutated-by-caller"
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if hits.Load() != 2 {
			t.Fatalf("upload-config hits = %d, want 2 (1 failed + 1 single-flighted success)", hits.Load())
		}
		cfg, err := c.UploadConfig(context.Background())
		if err != nil || cfg.StorageType != "s3" {
			t.Fatalf("cached config corrupted or failed: %+v, %v", cfg, err)
		}
		if hits.Load() != 2 {
			t.Fatalf("subsequent cached call unexpectedly hit server: hits=%d", hits.Load())
		}
	})

	t.Run("unreachable_lan_cache_cached_and_fast_timeout", func(t *testing.T) {
		origDial, origProbe := lanProbeDialTimeout, lanProbeTimeout
		lanProbeDialTimeout = 100 * time.Millisecond
		lanProbeTimeout = 180 * time.Millisecond
		defer func() {
			lanProbeDialTimeout = origDial
			lanProbeTimeout = origProbe
		}()

		bhLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var probes atomic.Int32
		var bhConns []net.Conn
		var bhMu sync.Mutex
		go func() {
			for {
				conn, err := bhLn.Accept()
				if err != nil {
					return
				}
				probes.Add(1)
				bhMu.Lock()
				bhConns = append(bhConns, conn)
				bhMu.Unlock()
			}
		}()
		defer func() {
			bhLn.Close()
			bhMu.Lock()
			for _, conn := range bhConns {
				conn.Close()
			}
			bhMu.Unlock()
		}()

		var ucHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ucHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"data": map[string]any{"storage_type": "s3", "lan_cache_origin": "http://" + bhLn.Addr().String()},
			})
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		start1 := time.Now()
		origin1, hc1, _, err1 := c.LANCache(context.Background())
		d1 := time.Since(start1)
		if err1 == nil || origin1 == "" || hc1 != nil {
			t.Fatalf("probe 1 = (%q, %v, %v), want unreachable with nil client", origin1, hc1, err1)
		}
		if d1 > time.Second {
			t.Fatalf("probe 1 took %v, expected fast timeout ~%v", d1, lanProbeTimeout)
		}

		// Subsequent probes (including concurrent) must hit cache instantaneously.
		start2 := time.Now()
		origin2, hc2, _, err2 := c.LANCache(context.Background())
		d2 := time.Since(start2)
		if !errors.Is(err2, err1) || origin2 != origin1 || hc2 != nil {
			t.Fatalf("probe 2 = (%q, %v, %v), want cached error %v", origin2, hc2, err2, err1)
		}
		if d2 > 20*time.Millisecond {
			t.Fatalf("cached probe 2 took %v, expected instant return", d2)
		}
		if probes.Load() != 1 || ucHits.Load() != 1 {
			t.Fatalf("expected 1 LAN probe and 1 upload-config call, got probes=%d ucHits=%d", probes.Load(), ucHits.Load())
		}
	})

	t.Run("reachable_lan_cache_reuses_client", func(t *testing.T) {
		var headHits atomic.Int32
		lan := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			headHits.Add(1)
			w.Header().Set("X-AOTA-Upload-Receipts", "1")
			w.WriteHeader(http.StatusOK)
		}))
		defer lan.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"data": map[string]any{"storage_type": "s3", "lan_cache_origin": lan.URL},
			})
		}))
		defer srv.Close()

		c := New(srv.URL, "tok")
		o1, hc1, pk1, err1 := c.LANCache(context.Background())
		o2, hc2, pk2, err2 := c.LANCache(context.Background())
		if err1 != nil || err2 != nil || o1 != lan.URL || o2 != lan.URL || !pk1 || !pk2 || hc1 == nil || hc1 != hc2 {
			t.Fatalf("expected cached identical LAN client: (%q,%p,%v,%v) vs (%q,%p,%v,%v)", o1, hc1, pk1, err1, o2, hc2, pk2, err2)
		}
		if headHits.Load() != 1 {
			t.Fatalf("HEAD hits = %d, want 1", headHits.Load())
		}
	})
}

type harshThrottledConn struct {
	net.Conn
	bytesPerSec float64
	rtt         time.Duration
	mu          sync.Mutex
	start       time.Time
	totalRead   int64
	firstRead   bool
}

func (c *harshThrottledConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if !c.firstRead {
		c.firstRead = true
		if c.rtt > 0 {
			time.Sleep(c.rtt)
		}
		c.start = time.Now()
	}
	c.mu.Unlock()
	n, err := c.Conn.Read(p)
	if n > 0 && c.bytesPerSec > 0 {
		c.mu.Lock()
		c.totalRead += int64(n)
		want := time.Duration(float64(c.totalRead) / c.bytesPerSec * float64(time.Second))
		elapsed := time.Since(c.start)
		c.mu.Unlock()
		if want > elapsed {
			time.Sleep(want - elapsed)
		}
	}
	return n, err
}

type harshThrottledListener struct {
	net.Listener
	bytesPerSec float64
	rtt         time.Duration
	conns       atomic.Int64
}

func (l *harshThrottledListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.conns.Add(1)
	return &harshThrottledConn{Conn: conn, bytesPerSec: l.bytesPerSec, rtt: l.rtt}, nil
}

// TestHarshUploadBenchmarks runs realistic WAN-throttled HTTPS+HTTP/2 S3 direct
// upload (50MB & 150MB) and blackhole LAN-cache benchmarks when
// AOTA_RUN_HARSH_BENCH=1 is set.
func TestHarshUploadBenchmarks(t *testing.T) {
	if os.Getenv("AOTA_RUN_HARSH_BENCH") != "1" {
		t.Skip("set AOTA_RUN_HARSH_BENCH=1 to run harsh upload benchmarks")
	}

	runDirect := func(t *testing.T, sizeMB int) {
		t.Helper()
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tln := &harshThrottledListener{Listener: rawLn, bytesPerSec: 4.5 * 1024 * 1024, rtt: 60 * time.Millisecond}
		var putProto atomic.Value
		s3Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			putProto.Store(r.Proto)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"etag-ok"`)
			w.WriteHeader(http.StatusOK)
		}))
		s3Srv.Listener = tln
		s3Srv.EnableHTTP2 = true
		s3Srv.StartTLS()
		defer s3Srv.Close()

		var completeAt atomic.Int64
		var pollCount atomic.Int32
		const partSize = int64(16 << 20)
		fileSize := int64(sizeMB) << 20
		numParts := int((fileSize + partSize - 1) / partSize)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/admin/api/upload-config":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"storage_type": "s3"}})
			case "/admin/api/uploads":
				parts := make([]map[string]any, numParts)
				for i := range numParts {
					parts[i] = map[string]any{"number": i + 1, "url": fmt.Sprintf("%s/part/%d", s3Srv.URL, i+1)}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"upload": map[string]any{"id": "upl_b", "part_size": partSize, "parts": parts}}})
			case "/admin/api/uploads/upl_b/complete":
				completeAt.Store(time.Now().UnixNano())
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "upl_b", "status": "processing"}})
			case "/admin/api/uploads/upl_b":
				pollCount.Add(1)
				if time.Since(time.Unix(0, completeAt.Load())) >= 150*time.Millisecond {
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "upl_b", "status": "done", "result": map[string]any{"release": map[string]any{"id": "rel_b"}}}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"id": "upl_b", "status": "processing"}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		pkg := filepath.Join(t.TempDir(), fmt.Sprintf("bench-%dmb.ipa", sizeMB))
		f, _ := os.Create(pkg)
		chunk := make([]byte, 1<<20)
		for i := range sizeMB {
			chunk[0] = byte(i)
			_, _ = f.Write(chunk)
		}
		f.Close()

		c := New(apiSrv.URL, "tok")
		pool := x509.NewCertPool()
		pool.AddCert(s3Srv.Certificate())
		c.UploadHTTP.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}

		start := time.Now()
		res, err := c.Upload(context.Background(), UploadRequest{VariantID: "var_1", FilePath: pkg})
		total := time.Since(start)
		if err != nil || res.Release.ID != "rel_b" {
			t.Fatalf("Upload failed: %+v %v", res, err)
		}
		transfer := time.Unix(0, completeAt.Load()).Sub(start)
		t.Logf("[DIRECT_UPLOAD %dMB] proto=%v tcp_conns=%d transfer=%v (%.2f MB/s) poll=%v (polls=%d) total=%v",
			sizeMB, putProto.Load(), tln.conns.Load(), transfer.Round(time.Millisecond), float64(sizeMB)/transfer.Seconds(), (total - transfer).Round(time.Millisecond), pollCount.Load(), total.Round(time.Millisecond))
	}

	t.Run("DirectUpload_50MB", func(t *testing.T) { runDirect(t, 50) })
	t.Run("DirectUpload_150MB", func(t *testing.T) { runDirect(t, 150) })
}
