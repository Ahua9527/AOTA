package lancache

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/Ahua9527/AOTA/internal/client"
)

func TestSyncFilesBoundedConcurrencyAndNoHeadOfLineStall(t *testing.T) {
	origTimeout := stallTimeout
	origWorkers := syncWorkers
	origBudget := syncTimeBudget
	stallTimeout = 350 * time.Millisecond
	syncWorkers = 4
	syncTimeBudget = 10 * time.Second
	t.Cleanup(func() {
		stallTimeout = origTimeout
		syncWorkers = origWorkers
		syncTimeBudget = origBudget
	})

	const numHealthy = 8
	payloads := make([][]byte, numHealthy)
	shas := make([]string, numHealthy)
	for i := range numHealthy {
		payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 32<<10)
		shas[i] = digest(payloads[i])
	}
	hungSHA := digest([]byte("hung-payload"))

	var active, peak atomic.Int64
	var healthyDone atomic.Int64
	var allHealthyAt atomic.Int64
	var hungCanceledAt atomic.Int64
	start := time.Now()

	s3Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hung" {
			<-r.Context().Done()
			hungCanceledAt.Store(time.Since(start).Nanoseconds())
			return
		}
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		defer active.Add(-1)

		var idx int
		if _, err := fmt.Sscanf(r.URL.Path, "/file/%d", &idx); err != nil || idx < 0 || idx >= numHealthy {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		time.Sleep(40 * time.Millisecond)
		_, _ = w.Write(payloads[idx])
		if healthyDone.Add(1) == numHealthy {
			allHealthyAt.Store(time.Since(start).Nanoseconds())
		}
	}))
	defer s3Srv.Close()

	feed := make([]File, 0, numHealthy+1)
	// Place hung URL first to prove healthy builds are not head-of-line blocked.
	feed = append(feed, File{SHA256: hungSHA, Size: 128, URL: s3Srv.URL + "/hung"})
	for i := range numHealthy {
		feed = append(feed, File{SHA256: shas[i], Size: int64(len(payloads[i])), URL: fmt.Sprintf("%s/file/%d", s3Srv.URL, i)})
	}
	f := &fakeServer{feed: feed, lanOnly: []LANOnly{}, parts: map[string][]byte{}}
	origin := f.start(t)
	dir := t.TempDir()

	if err := syncFiles(context.Background(), s3Srv.Client(), dir, origin.URL, []byte("key"), 20); err != nil {
		t.Fatalf("syncFiles failed: %v", err)
	}
	for i, sha := range shas {
		got, err := os.ReadFile(filepath.Join(dir, sha))
		if err != nil || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("healthy file %d missing or corrupt: %v", i, err)
		}
	}
	if exists(dir, hungSHA) {
		t.Fatal("hung file should not exist in cache")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") {
			t.Fatalf("leftover temp download file %s", e.Name())
		}
	}
	if peak.Load() < 2 || peak.Load() > int64(syncWorkers) {
		t.Fatalf("peak concurrency = %d, want in [2, %d]", peak.Load(), syncWorkers)
	}
	if allHealthyAt.Load() == 0 || hungCanceledAt.Load() == 0 {
		t.Fatalf("missing timestamps: allHealthy=%v hungCanceled=%v", allHealthyAt.Load(), hungCanceledAt.Load())
	}
	if allHealthyAt.Load() >= hungCanceledAt.Load() {
		t.Fatalf("healthy files finished at %v, after hung URL timed out at %v (head-of-line blocked)",
			time.Duration(allHealthyAt.Load()), time.Duration(hungCanceledAt.Load()))
	}
}

func TestSyncFilesTimeBudgetStillRunsEviction(t *testing.T) {
	origBudget := syncTimeBudget
	origWorkers := syncWorkers
	syncTimeBudget = 150 * time.Millisecond
	syncWorkers = 2
	t.Cleanup(func() {
		syncTimeBudget = origBudget
		syncWorkers = origWorkers
	})

	slowSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slowSrv.Close()

	unused := []byte("stale release to evict")
	dir := t.TempDir()
	writeOld(t, filepath.Join(dir, digest(unused)), unused)

	f := &fakeServer{
		feed: []File{
			{SHA256: digest([]byte("slow-1")), Size: 1024, URL: slowSrv.URL + "/1"},
			{SHA256: digest([]byte("slow-2")), Size: 1024, URL: slowSrv.URL + "/2"},
		},
		lanOnly: []LANOnly{},
		parts:   map[string][]byte{},
	}
	origin := f.start(t)

	t0 := time.Now()
	if err := syncFiles(context.Background(), slowSrv.Client(), dir, origin.URL, []byte("key"), 10); err != nil {
		t.Fatalf("syncFiles returned error on time budget expiry: %v", err)
	}
	if dur := time.Since(t0); dur > 2*time.Second {
		t.Fatalf("syncFiles took %v, expected near %v time budget", dur, syncTimeBudget)
	}
	if exists(dir, digest(unused)) {
		t.Fatal("stale unused file was not evicted after download time budget expired")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") {
			t.Fatalf("leftover temp download file %s", e.Name())
		}
	}
}

func TestSyncFilesConnectionDropCleanRecovery(t *testing.T) {
	good := []byte("healthy release payload")
	bad := []byte("truncated release payload")
	s3Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(bad)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bad[:len(bad)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Abruptly abort the connection mid-stream.
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(good)
	}))
	defer s3Srv.Close()

	f := &fakeServer{
		feed: []File{
			{SHA256: digest(bad), Size: int64(len(bad)), URL: s3Srv.URL + "/drop"},
			{SHA256: digest(good), Size: int64(len(good)), URL: s3Srv.URL + "/good"},
		},
		lanOnly: []LANOnly{},
		parts:   map[string][]byte{},
	}
	origin := f.start(t)
	dir := t.TempDir()

	if err := syncFiles(context.Background(), s3Srv.Client(), dir, origin.URL, []byte("key"), 10); err != nil {
		t.Fatalf("syncFiles failed: %v", err)
	}
	if exists(dir, digest(bad)) {
		t.Fatal("dropped download left corrupt file in cache")
	}
	if !exists(dir, digest(good)) {
		t.Fatal("healthy sibling download missing")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") {
			t.Fatalf("leftover temp download file %s", e.Name())
		}
	}
}

func TestHoldsFileHashCacheEliminatesRepeatedReadsAndInvalidates(t *testing.T) {
	dir := t.TempDir()
	const fileSize = 512 << 10
	const numMismatch = 4

	var lanOnly []LANOnly
	expectedPayloads := make([][]byte, numMismatch)
	for i := range numMismatch {
		expected := bytes.Repeat([]byte{byte('A' + i)}, fileSize)
		wrong := bytes.Repeat([]byte{byte('a' + i)}, fileSize)
		expectedPayloads[i] = expected
		sha := digest(expected)
		p := filepath.Join(dir, sha)
		if err := os.WriteFile(p, wrong, 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		lanOnly = append(lanOnly, LANOnly{ID: fmt.Sprintf("rel_m%d", i), SHA256: sha, Size: fileSize})
	}
	f := &fakeServer{lanOnly: lanOnly, feed: []File{}, parts: map[string][]byte{}}
	origin := f.start(t)

	beforeSync1 := holdsFileBytesHashed.Load()
	if err := syncFiles(context.Background(), http.DefaultClient, dir, origin.URL, []byte("key"), 10); err != nil {
		t.Fatal(err)
	}
	sync1Bytes := holdsFileBytesHashed.Load() - beforeSync1
	// syncFiles calls queueLANOnly twice, so without caching this would read 2x.
	if sync1Bytes != numMismatch*fileSize {
		t.Fatalf("sync1 hashed %d bytes, want exactly %d (1 pass, not 2)", sync1Bytes, numMismatch*fileSize)
	}

	beforeSync2 := holdsFileBytesHashed.Load()
	if err := syncFiles(context.Background(), http.DefaultClient, dir, origin.URL, []byte("key"), 10); err != nil {
		t.Fatal(err)
	}
	sync2Bytes := holdsFileBytesHashed.Load() - beforeSync2
	if sync2Bytes != 0 {
		t.Fatalf("sync2 hashed %d bytes for unchanged mismatching files, want 0", sync2Bytes)
	}

	// Replace file 0 with the true bytes and updated mtime -> cache must invalidate!
	targetPath := filepath.Join(dir, lanOnly[0].SHA256)
	if err := os.WriteFile(targetPath, expectedPayloads[0], 0o600); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(-time.Hour)
	if err := os.Chtimes(targetPath, newer, newer); err != nil {
		t.Fatal(err)
	}

	beforeSync3 := holdsFileBytesHashed.Load()
	if err := syncFiles(context.Background(), http.DefaultClient, dir, origin.URL, []byte("key"), 10); err != nil {
		t.Fatal(err)
	}
	sync3Bytes := holdsFileBytesHashed.Load() - beforeSync3
	if sync3Bytes != fileSize {
		t.Fatalf("sync3 hashed %d bytes, want %d (only the modified file)", sync3Bytes, fileSize)
	}
	pending, err := ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ReleaseID != "rel_m0" {
		t.Fatalf("pending = %+v, want rel_m0 queued after file repair", pending)
	}
}

func TestPerReleaseLockIsolatesReleasesAndPreventsStaleRequeue(t *testing.T) {
	dir := t.TempDir()
	a := []byte("release-a-bytes")
	b := []byte("release-b-bytes")
	c := []byte("release-c-bytes")
	for _, data := range [][]byte{a, b, c} {
		writeOld(t, filepath.Join(dir, digest(data)), data)
	}

	// Locking rel_a must not block locking rel_b.
	LockRelease("rel_a")
	lockedB := make(chan struct{})
	go func() {
		LockRelease("rel_b")
		close(lockedB)
		UnlockRelease("rel_b")
	}()
	select {
	case <-lockedB:
	case <-time.After(time.Second):
		UnlockRelease("rel_a")
		t.Fatal("LockRelease(rel_b) blocked on LockRelease(rel_a)")
	}

	// While rel_a is locked, queueLANOnly queues rel_b without waiting, and skips rel_a.
	// Also simulate rel_c being locked+unlocked DURING the LANOnlyPath fetch:
	// queueLANOnly must skip rel_c because the server snapshot may be stale.
	var touchDuringFetch atomic.Bool
	touchDuringFetch.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == LANOnlyPath {
			if touchDuringFetch.Swap(false) {
				LockRelease("rel_c")
				UnlockRelease("rel_c")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"releases": []LANOnly{
						{ID: "rel_a", SHA256: digest(a), Size: int64(len(a))},
						{ID: "rel_b", SHA256: digest(b), Size: int64(len(b))},
						{ID: "rel_c", SHA256: digest(c), Size: int64(len(c))},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	keep, err := queueLANOnly(context.Background(), http.DefaultClient, dir, srv.URL, []byte("key"))
	UnlockRelease("rel_a")
	if err != nil {
		t.Fatal(err)
	}
	if !keep[digest(a)] || !keep[digest(b)] || !keep[digest(c)] {
		t.Fatalf("keep = %v, want all three digests preserved", keep)
	}
	pending, err := ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ReleaseID != "rel_b" {
		t.Fatalf("pending = %+v, want only rel_b (rel_a locked, rel_c touched mid-fetch)", pending)
	}
}

func TestRunUploadsBoundedConcurrencyAndConnectionDropRecovery(t *testing.T) {
	origWorkers := uploadWorkers
	uploadWorkers = 4
	t.Cleanup(func() { uploadWorkers = origWorkers })

	dir := t.TempDir()
	const numReleases = 8
	for i := range numReleases {
		data := bytes.Repeat([]byte{byte('0' + i)}, 64<<10)
		sha := digest(data)
		if err := os.WriteFile(filepath.Join(dir, sha), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := AddPending(dir, Pending{ReleaseID: fmt.Sprintf("rel_b%02d", i), SHA256: sha}); err != nil {
			t.Fatal(err)
		}
	}

	var active, peak, aborted atomic.Int64
	var completedMu sync.Mutex
	completed := map[string]bool{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(r.URL.Path, "/part/") {
			id := strings.TrimPrefix(r.URL.Path, "/part/")
			if id == "rel_b03" {
				// Simulate a dropped connection / hard error on one release.
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			cur := active.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			active.Add(-1)
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		var body struct {
			ReleaseID string `json:"release_id"`
		}
		_ = json.Unmarshal(raw, &body)
		reply := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
		}
		switch r.URL.Path {
		case "/internal/lan-cache/uploads/start":
			reply(map[string]any{
				"key":       "k/" + body.ReleaseID,
				"upload_id": "u-" + body.ReleaseID,
				"part_size": 1 << 20,
				"parts":     []map[string]string{{"url": srv.URL + "/part/" + body.ReleaseID}},
			})
		case "/internal/lan-cache/uploads/abort":
			if body.ReleaseID == "rel_b03" {
				aborted.Add(1)
			}
			reply(map[string]any{})
		case "/internal/lan-cache/uploads/complete":
			completedMu.Lock()
			completed[body.ReleaseID] = true
			completedMu.Unlock()
			reply(map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pending, err := ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	parts := &client.Client{UploadHTTP: NewUploadHTTPClient(16)}
	runUploadBatch(context.Background(), &http.Client{Timeout: 30 * time.Second}, parts, dir, srv.URL, []byte("key"), pending)

	if peak.Load() < 2 || peak.Load() > int64(uploadWorkers) {
		t.Fatalf("peak concurrent uploads = %d, want in [2, %d]", peak.Load(), uploadWorkers)
	}
	if len(completed) != numReleases-1 || completed["rel_b03"] {
		t.Fatalf("completed = %v, want all except rel_b03", completed)
	}
	if aborted.Load() != 1 {
		t.Fatalf("abort calls for rel_b03 = %d, want 1", aborted.Load())
	}
	remaining, err := ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].ReleaseID != "rel_b03" {
		t.Fatalf("remaining pending = %+v, want only rel_b03 for retry", remaining)
	}
	if !exists(dir, remaining[0].SHA256) {
		t.Fatal("cached file of failed upload was removed")
	}
}

func TestNewUploadHTTPClientHTTP11MultiConnReuse(t *testing.T) {
	var newConns atomic.Int64
	var protoMajor atomic.Int64
	s3 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protoMajor.Store(int64(r.ProtoMajor))
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("ETag", `"e"`)
		w.WriteHeader(http.StatusOK)
	}))
	s3.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	s3.StartTLS()
	defer s3.Close()

	hc := NewUploadHTTPClient(16)
	tr := hc.Transport.(*http.Transport)
	tr.TLSClientConfig = s3.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	uploader := &client.Client{UploadHTTP: hc}

	fPath := filepath.Join(t.TempDir(), "artifact.ipa")
	const partSize = 64 << 10
	const partCount = 12
	if err := os.WriteFile(fPath, make([]byte, partSize*partCount), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f, err := os.Open(fPath)
		if err != nil {
			t.Fatal(err)
		}
		etags, err := uploader.UploadParts(context.Background(), f, partSize*partCount, partSize, partCount, func(i int) string {
			return fmt.Sprintf("%s/part/%d", s3.URL, i)
		}, nil)
		f.Close()
		if err != nil || len(etags) != partCount {
			t.Fatalf("UploadParts failed: %v (etags=%d)", err, len(etags))
		}
	}
	if protoMajor.Load() != 1 {
		t.Fatalf("HTTP proto major = %d, want 1 (HTTP/1.1 multi-conn)", protoMajor.Load())
	}
	if conns := newConns.Load(); conns > 6 {
		t.Fatalf("TLS connections opened across 36 part uploads = %d, want <= 6", conns)
	}
}

func TestPerReleaseLockMapEvictsToZeroAndBoundsMemory(t *testing.T) {
	// Concurrent churn across 10,000 distinct releases plus contended shared IDs.
	const workers = 16
	const perWorker = 625 // 10,000 distinct release IDs total
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range perWorker {
				id := fmt.Sprintf("rel_churn_%d_%d", worker, i)
				LockRelease(id)
				UnlockRelease(id)
				// Also contend on a small shared set to exercise waiters > 1 -> 0 eviction.
				shared := fmt.Sprintf("rel_shared_%d", i%4)
				LockRelease(shared)
				UnlockRelease(shared)
			}
		}(w)
	}
	wg.Wait()

	activeLen, touchLen := releaseLocks.sizes()
	if activeLen != 0 || touchLen != 0 {
		t.Fatalf("after 10k release lock/unlock cycles: active=%d lastTouch=%d, want 0 and 0", activeLen, touchLen)
	}

	// Mid-scan touch tracking must also stay strictly bounded and clear when scan ends.
	origMax := maxReleaseTouchEntries
	maxReleaseTouchEntries = 32
	t.Cleanup(func() { maxReleaseTouchEntries = origMax })

	_ = releaseLocks.beginScan()
	for i := range 256 {
		id := fmt.Sprintf("rel_midscan_%03d", i)
		LockRelease(id)
		UnlockRelease(id)
		aLen, tLen := releaseLocks.sizes()
		if aLen != 0 {
			releaseLocks.endScan()
			t.Fatalf("iteration %d: active=%d, want 0", i, aLen)
		}
		if tLen > maxReleaseTouchEntries {
			releaseLocks.endScan()
			t.Fatalf("iteration %d: lastTouch=%d exceeded cap %d", i, tLen, maxReleaseTouchEntries)
		}
	}
	releaseLocks.endScan()

	activeLen, touchLen = releaseLocks.sizes()
	if activeLen != 0 || touchLen != 0 {
		t.Fatalf("after endScan: active=%d lastTouch=%d, want 0 and 0", activeLen, touchLen)
	}
}

func TestHoldsFileCacheUpperBoundAndModificationInvalidation(t *testing.T) {
	origMax := maxFileHashCacheEntries
	maxFileHashCacheEntries = 32
	t.Cleanup(func() { maxFileHashCacheEntries = origMax })

	dir := t.TempDir()
	// Verify strict upper bound across 300 distinct files.
	for i := range 300 {
		data := []byte(fmt.Sprintf("bounded-cache-payload-%04d", i))
		sha := digest(data)
		p := filepath.Join(dir, sha)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if !holdsFile(dir, LANOnly{ID: fmt.Sprintf("rel_cap_%04d", i), SHA256: sha, Size: int64(len(data))}) {
			t.Fatalf("holdsFile returned false for valid file %d", i)
		}
		if n := fileHashCacheLen(); n > maxFileHashCacheEntries {
			t.Fatalf("fileHashCacheLen() = %d exceeded upper bound %d", n, maxFileHashCacheEntries)
		}
	}

	// Verify immediate invalidation on truncation, replacement, and size modification.
	good := bytes.Repeat([]byte("G"), 4096)
	badSameSize := bytes.Repeat([]byte("B"), 4096)
	sha := digest(good)
	target := filepath.Join(dir, sha)

	// 1. Write valid file -> cached as valid.
	if err := os.WriteFile(target, good, 0o600); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(target, t1, t1); err != nil {
		t.Fatal(err)
	}
	rel := LANOnly{ID: "rel_mut", SHA256: sha, Size: int64(len(good))}
	if !holdsFile(dir, rel) {
		t.Fatal("holdsFile = false for valid initial file")
	}
	if !hasCachedFileHash(target) {
		t.Fatal("expected valid file to be cached")
	}

	// 2. Truncate file -> must immediately return false and evict stale entry.
	if err := os.Truncate(target, int64(len(good)/2)); err != nil {
		t.Fatal(err)
	}
	if holdsFile(dir, rel) {
		t.Fatal("holdsFile = true after file truncation")
	}
	if hasCachedFileHash(target) {
		t.Fatal("stale hash cache entry survived truncation")
	}

	// 3. Replace with wrong content of original size -> cached as mismatch (false).
	if err := os.WriteFile(target, badSameSize, 0o600); err != nil {
		t.Fatal(err)
	}
	t2 := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(target, t2, t2); err != nil {
		t.Fatal(err)
	}
	if holdsFile(dir, rel) {
		t.Fatal("holdsFile = true for corrupt same-size replacement")
	}
	beforeHit := holdsFileBytesHashed.Load()
	if holdsFile(dir, rel) {
		t.Fatal("cached mismatch should stay false")
	}
	if holdsFileBytesHashed.Load() != beforeHit {
		t.Fatal("unchanged corrupt file was re-hashed instead of hitting cache")
	}

	// 4. Replace again with valid bytes + newer mtime -> immediately invalidates and returns true.
	if err := os.WriteFile(target, good, 0o600); err != nil {
		t.Fatal(err)
	}
	t3 := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(target, t3, t3); err != nil {
		t.Fatal(err)
	}
	if !holdsFile(dir, rel) {
		t.Fatal("holdsFile = false after repairing file with new mtime")
	}
}

func TestSyncFilesMidStreamFailuresLeaveNoTempOrPoisonedHashCache(t *testing.T) {
	origTimeout := stallTimeout
	origWorkers := syncWorkers
	stallTimeout = 200 * time.Millisecond
	syncWorkers = 6
	t.Cleanup(func() {
		stallTimeout = origTimeout
		syncWorkers = origWorkers
	})

	abortPayload := bytes.Repeat([]byte("A"), 16<<10)
	truncPayload := bytes.Repeat([]byte("T"), 16<<10)
	overPayload := bytes.Repeat([]byte("O"), 16<<10)
	corruptPayload := bytes.Repeat([]byte("C"), 16<<10)
	stallPayload := bytes.Repeat([]byte("S"), 16<<10)
	healthy1 := bytes.Repeat([]byte("1"), 16<<10)
	healthy2 := bytes.Repeat([]byte("2"), 16<<10)

	var serveValid atomic.Bool
	s3Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveValid.Load() {
			switch r.URL.Path {
			case "/abort":
				_, _ = w.Write(abortPayload)
			case "/trunc":
				_, _ = w.Write(truncPayload)
			case "/over":
				_, _ = w.Write(overPayload)
			case "/corrupt":
				_, _ = w.Write(corruptPayload)
			case "/stall":
				_, _ = w.Write(stallPayload)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		switch r.URL.Path {
		case "/abort":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(abortPayload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(abortPayload[:len(abortPayload)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			panic(http.ErrAbortHandler)
		case "/trunc":
			// Chunked response that ends cleanly early (truncated body).
			_, _ = w.Write(truncPayload[:len(truncPayload)/2])
		case "/over":
			// Oversized response with extra trailing bytes.
			_, _ = w.Write(overPayload)
			_, _ = w.Write([]byte("extra-bytes"))
		case "/corrupt":
			// Exact expected size, wrong content.
			_, _ = w.Write(bytes.Repeat([]byte("X"), len(corruptPayload)))
		case "/stall":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(stallPayload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(stallPayload[:len(stallPayload)/4])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		case "/healthy1":
			_, _ = w.Write(healthy1)
		case "/healthy2":
			_, _ = w.Write(healthy2)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s3Srv.Close()

	failedFiles := []struct {
		name string
		data []byte
		path string
	}{
		{"abort", abortPayload, "/abort"},
		{"trunc", truncPayload, "/trunc"},
		{"over", overPayload, "/over"},
		{"corrupt", corruptPayload, "/corrupt"},
		{"stall", stallPayload, "/stall"},
	}

	feed := []File{
		{SHA256: digest(healthy1), Size: int64(len(healthy1)), URL: s3Srv.URL + "/healthy1"},
		{SHA256: digest(healthy2), Size: int64(len(healthy2)), URL: s3Srv.URL + "/healthy2"},
	}
	for _, ff := range failedFiles {
		feed = append(feed, File{SHA256: digest(ff.data), Size: int64(len(ff.data)), URL: s3Srv.URL + ff.path})
	}
	f := &fakeServer{feed: feed, lanOnly: []LANOnly{}, parts: map[string][]byte{}}
	origin := f.start(t)
	dir := t.TempDir()

	if err := syncFiles(context.Background(), s3Srv.Client(), dir, origin.URL, []byte("key"), 20); err != nil {
		t.Fatalf("syncFiles failed: %v", err)
	}

	// Healthy siblings succeeded.
	for _, data := range [][]byte{healthy1, healthy2} {
		got, err := os.ReadFile(filepath.Join(dir, digest(data)))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("healthy file missing or corrupt: %v", err)
		}
	}

	// Zero .download-* / .tmp files and zero partial/corrupt cache files remain.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in cache dir: %s", e.Name())
		}
	}
	for _, ff := range failedFiles {
		sha := digest(ff.data)
		fullPath := filepath.Join(dir, sha)
		if exists(dir, sha) {
			t.Fatalf("%s download left corrupt/partial cache file %s", ff.name, sha)
		}
		if hasCachedFileHash(fullPath) {
			t.Fatalf("%s failure poisoned holdsFile hash cache for %s", ff.name, sha)
		}
		if holdsFile(dir, LANOnly{ID: "rel_" + ff.name, SHA256: sha, Size: int64(len(ff.data))}) {
			t.Fatalf("holdsFile returned true for missing failed file %s", ff.name)
		}
		if hasCachedFileHash(fullPath) {
			t.Fatalf("holdsFile check poisoned hash cache for missing file %s", ff.name)
		}
	}

	// Next sync after upstream recovers must download all 5 cleanly and verify via holdsFile.
	serveValid.Store(true)
	if err := syncFiles(context.Background(), s3Srv.Client(), dir, origin.URL, []byte("key"), 20); err != nil {
		t.Fatalf("recovery syncFiles failed: %v", err)
	}
	for _, ff := range failedFiles {
		sha := digest(ff.data)
		if !holdsFile(dir, LANOnly{ID: "rel_" + ff.name, SHA256: sha, Size: int64(len(ff.data))}) {
			t.Fatalf("recovered file %s failed holdsFile verification", ff.name)
		}
	}
}

func TestAfterBenchmarksLancache(t *testing.T) {
	if os.Getenv("RUN_10WH_BENCH") != "1" {
		t.Skip("set RUN_10WH_BENCH=1 to run")
	}

	t.Run("ColdSyncFiles_24x4MB_40msRTT_Plus1Hung", func(t *testing.T) {
		const numFiles = 24
		const fileSize = 4 << 20
		payloads := make([][]byte, numFiles)
		shas := make([]string, numFiles)
		base := make([]byte, fileSize)
		_, _ = rand.Read(base)
		for i := range numFiles {
			buf := make([]byte, fileSize)
			copy(buf, base)
			buf[0] = byte(i)
			buf[1] = byte(i >> 8)
			payloads[i] = buf
			sum := sha256.Sum256(buf)
			shas[i] = hex.EncodeToString(sum[:])
		}
		hungSHA := digest([]byte("hung-release-payload"))

		var firstHealthyAt atomic.Int64
		var healthyDoneCount atomic.Int64
		var allHealthyAt atomic.Int64
		var startTime time.Time

		s3Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hung" {
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					w.WriteHeader(http.StatusGatewayTimeout)
				}
				return
			}
			var idx int
			if _, err := fmt.Sscanf(r.URL.Path, "/file/%d", &idx); err != nil || idx < 0 || idx >= numFiles {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			time.Sleep(40 * time.Millisecond)
			data := payloads[idx]
			const chunk = 512 << 10
			for off := 0; off < len(data); off += chunk {
				end := min(off+chunk, len(data))
				if _, err := w.Write(data[off:end]); err != nil {
					return
				}
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				time.Sleep(40 * time.Millisecond)
			}
			nowNs := time.Since(startTime).Nanoseconds()
			firstHealthyAt.CompareAndSwap(0, nowNs)
			if healthyDoneCount.Add(1) == numFiles {
				allHealthyAt.CompareAndSwap(0, nowNs)
			}
		}))
		defer s3Srv.Close()

		feed := make([]File, 0, numFiles+1)
		feed = append(feed, File{SHA256: hungSHA, Size: 1024, URL: s3Srv.URL + "/hung"})
		for i := range numFiles {
			feed = append(feed, File{SHA256: shas[i], Size: fileSize, URL: fmt.Sprintf("%s/file/%d", s3Srv.URL, i)})
		}
		f := &fakeServer{feed: feed, lanOnly: []LANOnly{}, parts: map[string][]byte{}}
		origin := f.start(t)
		dir := t.TempDir()

		hc := newSyncHTTPClient()
		hc.Transport.(*http.Transport).TLSClientConfig = s3Srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		startTime = time.Now()
		if err := syncFiles(context.Background(), hc, dir, origin.URL, []byte("key"), 50); err != nil {
			t.Fatal(err)
		}
		total := time.Since(startTime)
		t.Logf("BENCH ColdSyncFiles: total=%v first_healthy=%v all_24_healthy=%v",
			total, time.Duration(firstHealthyAt.Load()), time.Duration(allHealthyAt.Load()))
	})

	t.Run("ColdSyncFiles_24x4MB_PureThroughput", func(t *testing.T) {
		const numFiles = 24
		const fileSize = 4 << 20
		payloads := make([][]byte, numFiles)
		shas := make([]string, numFiles)
		base := make([]byte, fileSize)
		_, _ = rand.Read(base)
		for i := range numFiles {
			buf := make([]byte, fileSize)
			copy(buf, base)
			buf[0] = byte(i)
			buf[1] = byte(i >> 8)
			payloads[i] = buf
			sum := sha256.Sum256(buf)
			shas[i] = hex.EncodeToString(sum[:])
		}
		s3Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var idx int
			if _, err := fmt.Sscanf(r.URL.Path, "/file/%d", &idx); err != nil || idx < 0 || idx >= numFiles {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			time.Sleep(40 * time.Millisecond)
			data := payloads[idx]
			const chunk = 512 << 10
			for off := 0; off < len(data); off += chunk {
				end := min(off+chunk, len(data))
				_, _ = w.Write(data[off:end])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				time.Sleep(40 * time.Millisecond)
			}
		}))
		defer s3Srv.Close()

		feed := make([]File, 0, numFiles)
		for i := range numFiles {
			feed = append(feed, File{SHA256: shas[i], Size: fileSize, URL: fmt.Sprintf("%s/file/%d", s3Srv.URL, i)})
		}
		f := &fakeServer{feed: feed, lanOnly: []LANOnly{}, parts: map[string][]byte{}}
		origin := f.start(t)
		dir := t.TempDir()

		hc := newSyncHTTPClient()
		hc.Transport.(*http.Transport).TLSClientConfig = s3Srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		t0 := time.Now()
		if err := syncFiles(context.Background(), hc, dir, origin.URL, []byte("key"), 50); err != nil {
			t.Fatal(err)
		}
		t.Logf("BENCH ColdSyncFiles_Pure24x4MB: total=%v", time.Since(t0))
	})

	t.Run("HoldsFile_10x50MB_Mismatch", func(t *testing.T) {
		const numFiles = 10
		const fileSize = 50 << 20
		dir := t.TempDir()
		chunk := make([]byte, 1<<20)
		_, _ = rand.Read(chunk)
		var lanOnly []LANOnly
		for i := range numFiles {
			expectedSHA := digest([]byte(fmt.Sprintf("expected-%d", i)))
			p := filepath.Join(dir, expectedSHA)
			f, err := os.Create(p)
			if err != nil {
				t.Fatal(err)
			}
			for range 50 {
				if _, err := f.Write(chunk); err != nil {
					t.Fatal(err)
				}
			}
			f.Close()
			lanOnly = append(lanOnly, LANOnly{ID: fmt.Sprintf("rel_mis_%02d", i), SHA256: expectedSHA, Size: fileSize})
		}
		fs := &fakeServer{lanOnly: lanOnly, feed: []File{}, parts: map[string][]byte{}}
		origin := fs.start(t)

		b0 := holdsFileBytesHashed.Load()
		t0 := time.Now()
		if err := syncFiles(context.Background(), http.DefaultClient, dir, origin.URL, []byte("key"), 10); err != nil {
			t.Fatal(err)
		}
		sync1 := time.Since(t0)
		bytes1 := holdsFileBytesHashed.Load() - b0

		b1 := holdsFileBytesHashed.Load()
		t1 := time.Now()
		if err := syncFiles(context.Background(), http.DefaultClient, dir, origin.URL, []byte("key"), 10); err != nil {
			t.Fatal(err)
		}
		sync2 := time.Since(t1)
		bytes2 := holdsFileBytesHashed.Load() - b1
		t.Logf("BENCH HoldsFile_10x50MB: sync1=%v (bytes=%dMB) sync2=%v (bytes=%dMB)", sync1, bytes1>>20, sync2, bytes2>>20)
	})

	t.Run("BurstRunUploads_12x2MB_PlusLockContention", func(t *testing.T) {
		const numReleases = 12
		const fileSize = 2 << 20
		const partSize = 512 << 10
		dir := t.TempDir()
		payload := bytes.Repeat([]byte("A"), fileSize)
		for i := range numReleases {
			b := make([]byte, fileSize)
			copy(b, payload)
			b[0] = byte(i)
			sha := digest(b)
			if err := os.WriteFile(filepath.Join(dir, sha), b, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := AddPending(dir, Pending{ReleaseID: fmt.Sprintf("rel_up_%02d", i), SHA256: sha}); err != nil {
				t.Fatal(err)
			}
		}

		var completed atomic.Int64
		allDone := make(chan struct{})
		var mu sync.Mutex
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if r.Method == http.MethodPut {
				time.Sleep(100 * time.Millisecond)
				w.Header().Set("ETag", `"e"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			time.Sleep(30 * time.Millisecond)
			var body struct {
				ReleaseID string `json:"release_id"`
			}
			_ = json.Unmarshal(raw, &body)
			reply := func(data any) {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
			}
			switch r.URL.Path {
			case "/internal/lan-cache/uploads/start":
				parts := make([]map[string]string, fileSize/partSize)
				for i := range parts {
					parts[i] = map[string]string{"url": fmt.Sprintf("%s/part/%s/%d", srv.URL, body.ReleaseID, i)}
				}
				reply(map[string]any{"key": "k", "upload_id": "u", "part_size": partSize, "parts": parts})
			case "/internal/lan-cache/uploads/complete":
				reply(map[string]any{})
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				mu.Lock()
				if completed.Add(1) == numReleases {
					close(allDone)
				}
				mu.Unlock()
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		wake := make(chan struct{}, 1)
		start := time.Now()
		doneRun := make(chan struct{})
		go func() {
			RunUploads(ctx, dir, srv.URL, []byte("key"), wake)
			close(doneRun)
		}()

		// Wait 120ms so uploads are in flight, then simulate a non-LAN-only resign acquiring its per-release lock
		time.Sleep(120 * time.Millisecond)
		lockStart := time.Now()
		LockRelease("rel_public_resign")
		resignLockWait := time.Since(lockStart)
		UnlockRelease("rel_public_resign")

		<-allDone
		burstDur := time.Since(start)
		cancel()
		<-doneRun
		t.Logf("BENCH BurstRunUploads_12x2MB: total=%v resign_lock_stall=%v", burstDur, resignLockWait)
	})
}
