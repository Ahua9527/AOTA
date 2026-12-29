package handlers

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

type testBatchDeleteReq struct {
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

func newLatencyBatchS3Server(t testing.TB, rtt time.Duration, denySuffix string) (*httptest.Server, *atomic.Int64, *atomic.Int64, *sync.Map) {
	t.Helper()
	var reqCount, inFlight, maxInFlight atomic.Int64
	var objects sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if rtt > 0 {
			time.Sleep(rtt)
		}
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		_, key, _ := strings.Cut(trimmed, "/")
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			body, _ := io.ReadAll(r.Body)
			var req testBatchDeleteReq
			_ = xml.Unmarshal(body, &req)
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult>`)
			for _, obj := range req.Objects {
				if denySuffix != "" && strings.HasSuffix(obj.Key, denySuffix) {
					b.WriteString(`<Error><Key>`)
					_ = xml.EscapeText(&b, []byte(obj.Key))
					b.WriteString(`</Key><Code>AccessDenied</Code><Message>denied</Message></Error>`)
					continue
				}
				objects.Delete(obj.Key)
				b.WriteString(`<Deleted><Key>`)
				_ = xml.EscapeText(&b, []byte(obj.Key))
				b.WriteString(`</Key></Deleted>`)
			}
			b.WriteString(`</DeleteResult>`)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, b.String())
			return
		}
		if r.Method == http.MethodDelete {
			objects.Delete(key)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqCount, &maxInFlight, &objects
}

func TestRetryObjectCleanupsBatch200LatencyAndTargetIsolation(t *testing.T) {
	db := openHandlerTestDB(t)
	cfg := config.Default()
	srvA, reqA, _, objectsA := newLatencyBatchS3Server(t, 20*time.Millisecond, "")
	srvB, reqB, _, objectsB := newLatencyBatchS3Server(t, 20*time.Millisecond, "")
	setS3Target(t, db, srvB.URL, "bucket")

	now := time.Now()
	tasks := make([]store.ObjectCleanup, 0, 260)
	for i := 0; i < 200; i++ {
		key := fmt.Sprintf("uploads/p/v/rel_%04d/app.ipa", i)
		objectsB.Store(key, true)
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey:  key,
			S3Endpoint: srvB.URL,
			S3Bucket:   "bucket",
			CreatedAt:  now,
		})
	}
	// Include 60 tasks for Store A (20 sharing keys with Store B) to prove target isolation.
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("uploads/p/v/rel_%04d/app.ipa", i)
		objectsA.Store(key, true)
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey:  key,
			S3Endpoint: srvA.URL,
			S3Bucket:   "bucket",
			CreatedAt:  now,
		})
	}
	if err := db.CreateInBatches(tasks, 100).Error; err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	retryObjectCleanups(db, cfg)
	elapsed := time.Since(start)
	t.Logf("AFTER_CLEANUP_200: elapsed=%s s3B_reqs=%d s3A_reqs=%d", elapsed, reqB.Load(), reqA.Load())

	if reqB.Load() != 1 {
		t.Fatalf("s3B_reqs = %d, want 1 batch DeleteObjects request", reqB.Load())
	}
	if reqA.Load() != 0 {
		t.Fatalf("s3A_reqs = %d, want 0 (other store must never be touched)", reqA.Load())
	}
	if remB := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvB.URL); remB != 0 {
		t.Fatalf("remaining store B tasks = %d, want 0", remB)
	}
	if remA := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvA.URL); remA != 60 {
		t.Fatalf("remaining store A tasks = %d, want 60", remA)
	}
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("uploads/p/v/rel_%04d/app.ipa", i)
		if _, ok := objectsA.Load(key); !ok {
			t.Fatalf("store A object %s was unexpectedly deleted", key)
		}
	}
}

func TestRetryObjectCleanupsPaginationOver500AndPartialFailure(t *testing.T) {
	db := openHandlerTestDB(t)
	cfg := config.Default()
	srvA, reqA, _, _ := newLatencyBatchS3Server(t, 0, "")
	srvB, reqB, _, _ := newLatencyBatchS3Server(t, 0, "/deny.ipa")
	setS3Target(t, db, srvB.URL, "bucket")

	now := time.Now()
	tasks := make([]store.ObjectCleanup, 0, 680)
	// 560 non-matching rows sorting BEFORE store B's rows so keyset cursor must advance past LIMIT 500.
	for i := 0; i < 560; i++ {
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey:  fmt.Sprintf("a_other/rel_%04d/app.ipa", i),
			S3Endpoint: srvA.URL,
			S3Bucket:   "bucket",
			CreatedAt:  now,
		})
	}
	for i := 0; i < 120; i++ {
		name := "app.ipa"
		if i < 5 {
			name = "deny.ipa"
		}
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey:  fmt.Sprintf("z_curr/rel_%04d/%s", i, name),
			S3Endpoint: srvB.URL,
			S3Bucket:   "bucket",
			CreatedAt:  now,
		})
	}
	if err := db.CreateInBatches(tasks, 100).Error; err != nil {
		t.Fatal(err)
	}

	retryObjectCleanups(db, cfg)

	if reqA.Load() != 0 {
		t.Fatalf("store A received %d requests, want 0", reqA.Load())
	}
	if reqB.Load() != 1 {
		t.Fatalf("store B received %d requests, want 1", reqB.Load())
	}
	if remA := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvA.URL); remA != 560 {
		t.Fatalf("store A rows = %d, want 560", remA)
	}
	if remB := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvB.URL); remB != 5 {
		t.Fatalf("store B rows = %d, want only the 5 denied keys kept for retry", remB)
	}
}

func TestRetryObjectCleanupsHTTP200PartialErrorsNoSuchKeyVsTransient(t *testing.T) {
	db := openHandlerTestDB(t)
	cfg := config.Default()

	var transientFail atomic.Bool
	transientFail.Store(true)
	var batchCalls atomic.Int64

	srvCurr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			batchCalls.Add(1)
			body, _ := io.ReadAll(r.Body)
			var req testBatchDeleteReq
			_ = xml.Unmarshal(body, &req)
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult>`)
			for _, obj := range req.Objects {
				switch {
				case strings.Contains(obj.Key, "/missing/"):
					b.WriteString(`<Error><Key>`)
					_ = xml.EscapeText(&b, []byte(obj.Key))
					b.WriteString(`</Key><Code>NoSuchKey</Code><Message>object already gone</Message></Error>`)
				case strings.Contains(obj.Key, "/transient/") && transientFail.Load():
					b.WriteString(`<Error><Key>`)
					_ = xml.EscapeText(&b, []byte(obj.Key))
					b.WriteString(`</Key><Code>InternalError</Code><Message>temporary error</Message></Error>`)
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
	t.Cleanup(srvCurr.Close)

	srvOther, reqOther, _, _ := newLatencyBatchS3Server(t, 0, "")
	setS3Target(t, db, srvCurr.URL, "bucket")

	now := time.Now()
	var tasks []store.ObjectCleanup
	for i := 0; i < 10; i++ {
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey: fmt.Sprintf("uploads/ok/rel_%02d.ipa", i), S3Endpoint: srvCurr.URL, S3Bucket: "bucket", CreatedAt: now,
		})
	}
	for i := 0; i < 5; i++ {
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey: fmt.Sprintf("uploads/missing/rel_%02d.ipa", i), S3Endpoint: srvCurr.URL, S3Bucket: "bucket", CreatedAt: now,
		})
	}
	for i := 0; i < 4; i++ {
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey: fmt.Sprintf("uploads/transient/rel_%02d.ipa", i), S3Endpoint: srvCurr.URL, S3Bucket: "bucket", CreatedAt: now,
		})
	}
	for i := 0; i < 3; i++ {
		tasks = append(tasks, store.ObjectCleanup{
			ObjectKey: fmt.Sprintf("uploads/ok/rel_%02d.ipa", i), S3Endpoint: srvOther.URL, S3Bucket: "bucket", CreatedAt: now,
		})
	}
	if err := db.CreateInBatches(tasks, 100).Error; err != nil {
		t.Fatal(err)
	}

	// Pass 1: HTTP 200 partial error response — Deleted (10) + NoSuchKey (5) are purged from DB,
	// transient InternalError (4) remain queued for retry, and other store (3) stays untouched.
	retryObjectCleanups(db, cfg)

	if batchCalls.Load() != 1 {
		t.Fatalf("batchCalls = %d, want 1", batchCalls.Load())
	}
	if reqOther.Load() != 0 {
		t.Fatalf("other store received %d requests, want 0", reqOther.Load())
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ? AND object_key LIKE 'uploads/ok/%'", srvCurr.URL); n != 0 {
		t.Fatalf("confirmed Deleted rows remaining = %d, want 0", n)
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ? AND object_key LIKE 'uploads/missing/%'", srvCurr.URL); n != 0 {
		t.Fatalf("NoSuchKey rows remaining = %d, want 0", n)
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ? AND object_key LIKE 'uploads/transient/%'", srvCurr.URL); n != 4 {
		t.Fatalf("transient InternalError rows remaining = %d, want 4", n)
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvOther.URL); n != 3 {
		t.Fatalf("other store rows remaining = %d, want 3", n)
	}

	// Pass 2: once transient error clears, the 4 remaining rows are cleanly deleted.
	transientFail.Store(false)
	retryObjectCleanups(db, cfg)

	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvCurr.URL); n != 0 {
		t.Fatalf("current store rows after recovery = %d, want 0", n)
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "s3_endpoint = ?", srvOther.URL); n != 3 {
		t.Fatalf("other store rows after recovery = %d, want 3", n)
	}
}

func TestExpireDirectUploadsBatch150ConcurrentAndTargetIsolation(t *testing.T) {
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	srvA, reqA, _, _ := newLatencyBatchS3Server(t, 20*time.Millisecond, "")
	srvB, reqB, maxInFlightB, _ := newLatencyBatchS3Server(t, 20*time.Millisecond, "")
	setS3Target(t, db, srvB.URL, "bucket")

	expiredAt := time.Now().Add(-directURLTTL - time.Hour)
	sessions := make([]store.UploadSession, 0, 170)
	for i := 0; i < 150; i++ {
		relID := fmt.Sprintf("rel_exp_b_%04d", i)
		sessions = append(sessions, store.UploadSession{
			ID:          fmt.Sprintf("upl_exp_b_%04d", i),
			ProductID:   v.ProductID,
			VariantID:   v.ID,
			ReleaseID:   relID,
			FileName:    "app.tar.gz",
			SizeBytes:   1024,
			PartSize:    directPartSize,
			ObjectKey:   releaseS3Key(v.ProductID, v.ID, relID, "app.tar.gz"),
			MultipartID: fmt.Sprintf("up-b-%04d", i),
			S3Endpoint:  srvB.URL,
			S3Bucket:    "bucket",
			Status:      directUploading,
			CreatedAt:   expiredAt,
		})
	}
	for i := 0; i < 20; i++ {
		relID := fmt.Sprintf("rel_exp_a_%04d", i)
		sessions = append(sessions, store.UploadSession{
			ID:          fmt.Sprintf("upl_exp_a_%04d", i),
			ProductID:   v.ProductID,
			VariantID:   v.ID,
			ReleaseID:   relID,
			FileName:    "app.tar.gz",
			SizeBytes:   1024,
			PartSize:    directPartSize,
			ObjectKey:   releaseS3Key(v.ProductID, v.ID, relID, "app.tar.gz"),
			MultipartID: fmt.Sprintf("up-a-%04d", i),
			S3Endpoint:  srvA.URL,
			S3Bucket:    "bucket",
			Status:      directUploading,
			CreatedAt:   expiredAt,
		})
	}
	if err := db.CreateInBatches(sessions, 100).Error; err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	expireDirectUploads(db, cfg)
	elapsed := time.Since(start)
	t.Logf("AFTER_EXPIRE_150: elapsed=%s s3B_reqs=%d max_parallel=%d s3A_reqs=%d", elapsed, reqB.Load(), maxInFlightB.Load(), reqA.Load())

	if reqA.Load() != 0 {
		t.Fatalf("s3A_reqs = %d, want 0", reqA.Load())
	}
	if reqB.Load() != 150 {
		t.Fatalf("s3B_reqs = %d, want 150", reqB.Load())
	}
	if maxInFlightB.Load() < 8 || maxInFlightB.Load() > expireUploadAbortWorkers {
		t.Fatalf("max_parallel = %d, want between 8 and %d", maxInFlightB.Load(), expireUploadAbortWorkers)
	}
	if uploading := countRows(t, db, &store.UploadSession{}, "status = ?", directUploading); uploading != 0 {
		t.Fatalf("remaining uploading sessions = %d, want 0", uploading)
	}
	if failed := countRows(t, db, &store.UploadSession{}, "status = ? AND error_code = ?", directFailed, "UPLOAD_EXPIRED"); failed != 170 {
		t.Fatalf("expired failed sessions = %d, want 170", failed)
	}
}

func TestRunDirectUploadsNonBlockingWakeAndCleanupNotStarved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3A := newFakeS3(t, db)

	// 1. Bursting 200 wake signals with no running worker must never block or leak goroutines.
	runtime.GC()
	gBefore := runtime.NumGoroutine()
	for i := 0; i < 200; i++ {
		wakeDirectUploadWorker()
	}
	gAfter := runtime.NumGoroutine()
	if gAfter-gBefore > 2 {
		t.Fatalf("wakeDirectUploadWorker leaked goroutines: delta=%+d", gAfter-gBefore)
	}
	// Drain the wake channel so step 2 proves startup DB drain runs independently.
	select {
	case <-directUploadWake:
	default:
	}

	// 2. While a slow upload is blocked downloading from S3, the dedicated cleanup
	// goroutine must still run and clean queued orphans without being starved.
	slowSession := seedTargetedDirectUpload(t, db, s3A, v, "upl_slow1", "app.tar.gz", receiptPackage)
	secondSession := seedTargetedDirectUpload(t, db, s3A, v, "upl_slow2", "app2.tar.gz", receiptPackage)

	orphanKey := "uploads/orphan/blocked-test.ipa"
	s3A.mu.Lock()
	s3A.objects[orphanKey] = []byte("orphan")
	uploadStarted := make(chan struct{})
	releaseUpload := make(chan struct{})
	var startOnce sync.Once
	s3A.onGet = func(key string) {
		if key == slowSession.ObjectKey {
			startOnce.Do(func() { close(uploadStarted) })
			<-releaseUpload
		}
	}
	s3A.mu.Unlock()

	if err := db.Create(&store.ObjectCleanup{
		ObjectKey:  orphanKey,
		S3Endpoint: s3A.url,
		S3Bucket:   "bucket",
		CreatedAt:  time.Now(),
	}).Error; err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDirectUploadsLoop(ctx, db, cfg, 20*time.Millisecond)
	}()

	// Wait until the slow upload is actively blocked in S3 GET.
	select {
	case <-uploadStarted:
	case <-time.After(2 * time.Second):
		cancel()
		close(releaseUpload)
		t.Fatal("timed out waiting for slow upload to start")
	}

	// While slowSession is STILL blocked, orphan cleanup must complete via the separate cleanup goroutine.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !s3A.has(orphanKey) && countRows(t, db, &store.ObjectCleanup{}, "object_key = ?", orphanKey) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if s3A.has(orphanKey) || countRows(t, db, &store.ObjectCleanup{}, "object_key = ?", orphanKey) != 0 {
		close(releaseUpload)
		cancel()
		<-done
		t.Fatal("orphan cleanup was starved while a slow upload was in progress")
	}

	// Release slow upload and verify both queued sessions finish cleanly.
	close(releaseUpload)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if countRows(t, db, &store.UploadSession{}, "id IN ? AND status = ?", []string{slowSession.ID, secondSession.ID}, directDone) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done

	if n := countRows(t, db, &store.UploadSession{}, "id IN ? AND status = ?", []string{slowSession.ID, secondSession.ID}, directDone); n != 2 {
		t.Fatalf("completed sessions = %d, want 2", n)
	}
}
