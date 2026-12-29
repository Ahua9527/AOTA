package s3

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type mockRangeServer struct {
	srv       *httptest.Server
	data      []byte
	headCount atomic.Int64
	getCount  atomic.Int64
	rangeReqs atomic.Int64
	bytesSent atomic.Int64

	mu         sync.Mutex
	mode       string // "ok", "reject405", "full200", "drop_after"
	dropOnReq  int64
	dropOffset int
}

func newMockRangeServer(t testing.TB, data []byte) *mockRangeServer {
	t.Helper()
	m := &mockRangeServer{data: data, mode: "ok"}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			m.headCount.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(m.data)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		reqNum := m.getCount.Add(1)
		m.mu.Lock()
		mode := m.mode
		dropOn := m.dropOnReq
		dropOffset := m.dropOffset
		m.mu.Unlock()

		rng := r.Header.Get("Range")
		if rng != "" {
			m.rangeReqs.Add(1)
		}

		switch mode {
		case "reject405":
			if rng != "" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
		case "full200":
			// Ignore Range header and send HTTP 200 without Content-Range.
			w.Header().Set("Content-Length", strconv.Itoa(len(m.data)))
			w.WriteHeader(http.StatusOK)
			// Write in chunks so client close stops transfer immediately.
			for off := 0; off < len(m.data); off += 32 << 10 {
				end := min(off+(32<<10), len(m.data))
				n, err := w.Write(m.data[off:end])
				m.bytesSent.Add(int64(n))
				if err != nil {
					return
				}
			}
			return
		}

		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(m.data)))
			w.WriteHeader(http.StatusOK)
			n, _ := w.Write(m.data)
			m.bytesSent.Add(int64(n))
			return
		}

		if !strings.HasPrefix(rng, "bytes=") {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
		start, err1 := strconv.Atoi(parts[0])
		end, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || start < 0 || start >= len(m.data) || end < start {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(m.data)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= len(m.data) {
			end = len(m.data) - 1
		}
		slice := m.data[start : end+1]

		if mode == "drop_after" && reqNum == dropOn {
			// Send valid 206 headers, write a truncated prefix, then forcefully drop TCP.
			if hj, ok := w.(http.Hijacker); ok {
				conn, buf, err := hj.Hijack()
				if err == nil {
					cut := min(dropOffset, len(slice)-1)
					if cut < 1 {
						cut = 1
					}
					_, _ = fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
						start, end, len(m.data), len(slice))
					n, _ := buf.Write(slice[:cut])
					_ = buf.Flush()
					m.bytesSent.Add(int64(n))
					_ = conn.Close()
					return
				}
			}
		}

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(m.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		n, _ := w.Write(slice)
		m.bytesSent.Add(int64(n))
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func makePatternData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*131 + i>>8 + 7) & 0xff)
	}
	return b
}

func TestParseContentRange(t *testing.T) {
	for _, tc := range []struct {
		in              string
		start, end, tot int64
		ok              bool
	}{
		{"bytes 0-99/1000", 0, 99, 1000, true},
		{"BYTES 500-999/1000", 500, 999, 1000, true},
		{"bytes 0-10/*", 0, 10, -1, true},
		{"bytes 10-5/100", 0, 0, 0, false},
		{"bytes 0-100/100", 0, 0, 0, false},
		{"items 0-10/100", 0, 0, 0, false},
		{"", 0, 0, 0, false},
	} {
		s, e, tot, ok := parseContentRange(tc.in)
		if ok != tc.ok || (ok && (s != tc.start || e != tc.end || tot != tc.tot)) {
			t.Errorf("parseContentRange(%q) = (%d,%d,%d,%v), want (%d,%d,%d,%v)",
				tc.in, s, e, tot, ok, tc.start, tc.end, tc.tot, tc.ok)
		}
	}
}

func TestDownloadRangeBasicAndValidation(t *testing.T) {
	data := makePatternData(1 << 20)
	srv := newMockRangeServer(t, data)
	c := NewClient(srv.srv.URL, "bucket", "ak", "sk")
	ctx := context.Background()

	got, err := c.DownloadRange(ctx, "obj.bin", 1234, 5678)
	if err != nil {
		t.Fatalf("DownloadRange: %v", err)
	}
	if !bytes.Equal(got, data[1234:5679]) {
		t.Fatal("DownloadRange bytes mismatch")
	}

	// End past EOF is clamped by server to len-1.
	tail, err := c.DownloadRange(ctx, "obj.bin", int64(len(data)-100), int64(len(data)+500))
	if err != nil {
		t.Fatalf("DownloadRange clamped tail: %v", err)
	}
	if !bytes.Equal(tail, data[len(data)-100:]) {
		t.Fatal("DownloadRange clamped tail mismatch")
	}

	if _, err := c.DownloadRange(ctx, "obj.bin", -1, 10); err == nil {
		t.Fatal("expected error for negative start")
	}
	if _, err := c.DownloadRange(ctx, "obj.bin", 20, 10); err == nil {
		t.Fatal("expected error for end < start")
	}
}

func TestRangeReaderAtTailPrefetchLRUBoundAndConcurrency(t *testing.T) {
	const objSize = 2 << 20 // 2 MiB
	const blockSize = 64 << 10
	const maxCache = 256 << 10 // 4 blocks max

	data := makePatternData(objSize)
	srv := newMockRangeServer(t, data)
	c := NewClient(srv.srv.URL, "bucket", "ak", "sk")

	// Resolve size via HeadObject (knownSize=0) and prefetch tail 64 KiB.
	ra, err := NewRangeReaderAtWithOptions(context.Background(), c, "big.bin", RangeReaderOptions{
		Size:          0,
		BlockSize:     blockSize,
		MaxCacheBytes: maxCache,
	})
	if err != nil {
		t.Fatalf("NewRangeReaderAtWithOptions: %v", err)
	}
	if ra.Size() != objSize {
		t.Fatalf("Size=%d, want %d", ra.Size(), objSize)
	}
	if srv.headCount.Load() != 1 || ra.Requests() != 1 || ra.BytesFetched() != blockSize {
		t.Fatalf("after open: head=%d reqs=%d bytes=%d", srv.headCount.Load(), ra.Requests(), ra.BytesFetched())
	}

	// Reads inside tail window issue ZERO additional HTTP requests.
	buf := make([]byte, 4096)
	n, err := ra.ReadAt(buf, objSize-4096)
	if err != nil || n != len(buf) || !bytes.Equal(buf, data[objSize-4096:]) {
		t.Fatalf("tail ReadAt: n=%d err=%v", n, err)
	}
	if ra.Requests() != 1 {
		t.Fatalf("tail read should not trigger extra HTTP requests, got %d", ra.Requests())
	}

	// Cross-block read spanning blocks 0, 1, 2.
	span := make([]byte, blockSize*2+1234)
	n, err = ra.ReadAt(span, 500)
	if err != nil || n != len(span) || !bytes.Equal(span, data[500:500+len(span)]) {
		t.Fatalf("span ReadAt: n=%d err=%v", n, err)
	}

	// Walk across 16 distinct blocks and verify LRU stays bounded to maxCache/blockSize = 4 blocks.
	var probe [256]byte
	for blk := 0; blk < 16; blk++ {
		off := int64(blk)*blockSize + 17
		n, err := ra.ReadAt(probe[:], off)
		if err != nil || n != len(probe) || !bytes.Equal(probe[:], data[off:off+int64(len(probe))]) {
			t.Fatalf("block %d ReadAt failed: n=%d err=%v", blk, n, err)
		}
		if cached := ra.CachedBlocks(); cached > 4 {
			t.Fatalf("LRU cache exceeded bound: got %d blocks, max 4", cached)
		}
	}

	// Concurrent reads (including overlapping identical block 20) must be race-free and exact.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			off := int64(20+(id%4))*blockSize + int64(id*13)
			out := make([]byte, 1024)
			rn, rerr := ra.ReadAt(out, off)
			if rerr != nil || rn != len(out) || !bytes.Equal(out, data[off:off+int64(len(out))]) {
				t.Errorf("goroutine %d ReadAt(%d): n=%d err=%v", id, off, rn, rerr)
			}
		}(g)
	}
	wg.Wait()

	// Partial read at EOF returns io.EOF with exact remaining bytes.
	tailOver := make([]byte, 128)
	n, err = ra.ReadAt(tailOver, objSize-32)
	if !errors.Is(err, io.EOF) || n != 32 || !bytes.Equal(tailOver[:32], data[objSize-32:]) {
		t.Fatalf("EOF boundary ReadAt: n=%d err=%v", n, err)
	}
}

func TestRangeReaderAtReconcilesStaleSizeHint(t *testing.T) {
	data := makePatternData(600 << 10)
	srv := newMockRangeServer(t, data)
	c := NewClient(srv.srv.URL, "bucket", "ak", "sk")

	// Case 1: smaller stale hint -> reconciled via Content-Range total.
	raSmall, err := NewRangeReaderAt(context.Background(), c, "obj.bin", 300<<10)
	if err != nil {
		t.Fatalf("smaller hint open: %v", err)
	}
	if raSmall.Size() != int64(len(data)) {
		t.Fatalf("reconciled size=%d, want %d", raSmall.Size(), len(data))
	}
	var tail [64]byte
	if _, err := raSmall.ReadAt(tail[:], int64(len(data)-64)); err != nil || !bytes.Equal(tail[:], data[len(data)-64:]) {
		t.Fatalf("tail read after smaller hint reconcile failed: %v", err)
	}

	// Case 2: larger stale hint -> 416 triggers HeadObject + retry.
	raLarge, err := NewRangeReaderAt(context.Background(), c, "obj.bin", 2<<20)
	if err != nil {
		t.Fatalf("larger hint open: %v", err)
	}
	if raLarge.Size() != int64(len(data)) {
		t.Fatalf("reconciled size=%d, want %d", raLarge.Size(), len(data))
	}
	if _, err := raLarge.ReadAt(tail[:], int64(len(data)-64)); err != nil || !bytes.Equal(tail[:], data[len(data)-64:]) {
		t.Fatalf("tail read after larger hint reconcile failed: %v", err)
	}
}

func TestRangeReaderAtHarshConditions(t *testing.T) {
	t.Run("server rejects Range with 405", func(t *testing.T) {
		data := makePatternData(512 << 10)
		srv := newMockRangeServer(t, data)
		srv.mode = "reject405"
		c := NewClient(srv.srv.URL, "bucket", "ak", "sk")

		_, err := NewRangeReaderAt(context.Background(), c, "obj.bin", int64(len(data)))
		if !errors.Is(err, ErrRangeNotSupported) {
			t.Fatalf("expected ErrRangeNotSupported on 405, got %v", err)
		}
	})

	t.Run("server ignores Range and returns HTTP 200 full body", func(t *testing.T) {
		data := makePatternData(8 << 20) // 8 MiB
		srv := newMockRangeServer(t, data)
		srv.mode = "full200"
		c := NewClient(srv.srv.URL, "bucket", "ak", "sk")

		_, err := NewRangeReaderAt(context.Background(), c, "obj.bin", int64(len(data)))
		if !errors.Is(err, ErrRangeNotSupported) {
			t.Fatalf("expected ErrRangeNotSupported on 200 full body, got %v", err)
		}
		// Must abort early instead of draining the whole 8 MiB object.
		if sent := srv.bytesSent.Load(); sent >= int64(len(data))/2 {
			t.Fatalf("expected early close on 200 full body, but server sent %d / %d bytes", sent, len(data))
		}
	})

	t.Run("mid-Range connection drop surfaces error and does not cache corrupt block", func(t *testing.T) {
		data := makePatternData(1 << 20)
		srv := newMockRangeServer(t, data)
		// Req 1 = tail prefetch (succeeds), Req 2 = block 0 (drops after 4 KiB).
		srv.mode = "drop_after"
		srv.dropOnReq = 2
		srv.dropOffset = 4096
		c := NewClient(srv.srv.URL, "bucket", "ak", "sk")

		ra, err := NewRangeReaderAtWithOptions(context.Background(), c, "obj.bin", RangeReaderOptions{
			Size:      int64(len(data)),
			BlockSize: 128 << 10,
		})
		if err != nil {
			t.Fatalf("tail open should succeed: %v", err)
		}

		buf := make([]byte, 8192)
		if _, err := ra.ReadAt(buf, 0); err == nil {
			t.Fatal("expected error on mid-Range connection drop, got nil")
		}
		if ra.Err() == nil {
			t.Fatal("expected ra.Err() to record mid-Range I/O error")
		}
		if ra.CachedBlocks() != 0 {
			t.Fatalf("partial dropped block must not be cached, got %d cached blocks", ra.CachedBlocks())
		}

		// Once network recovers (req 3), retrying block 0 succeeds with exact bytes.
		if n, err := ra.ReadAt(buf, 0); err != nil || n != len(buf) || !bytes.Equal(buf, data[:len(buf)]) {
			t.Fatalf("retry after recovery failed: n=%d err=%v", n, err)
		}
	})
}

func BenchmarkRangeReaderAtZip16MB(b *testing.B) {
	var raw bytes.Buffer
	zw := zip.NewWriter(&raw)
	w, _ := zw.Create("Payload/App.app/Info.plist")
	_, _ = w.Write([]byte("<plist>ok</plist>"))
	blob := makePatternData(16 << 20)
	hw, _ := zw.CreateHeader(&zip.FileHeader{Name: "Payload/App.app/App", Method: zip.Store})
	_, _ = hw.Write(blob)
	_ = zw.Close()
	zipBytes := raw.Bytes()

	srv := newMockRangeServer(b, zipBytes)
	c := NewClient(srv.srv.URL, "bucket", "ak", "sk")
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ra, err := NewRangeReaderAt(ctx, c, "app.ipa", int64(len(zipBytes)))
		if err != nil {
			b.Fatal(err)
		}
		zr, err := zip.NewReader(ra, ra.Size())
		if err != nil {
			b.Fatal(err)
		}
		rc, err := zr.File[0].Open()
		if err != nil {
			b.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(got) != "<plist>ok</plist>" {
			b.Fatalf("unexpected plist: %q err=%v", got, err)
		}
	}
}
