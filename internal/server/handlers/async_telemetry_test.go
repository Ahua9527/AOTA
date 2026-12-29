package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

type asyncTelemetryFixture struct {
	dbPath  string
	db      *gorm.DB
	cfg     *config.Config
	product store.Product
	variant store.Variant
	relLoc  store.Release
	relS3   store.Release
	ipaPath string
}

func openAsyncTelemetryWALFixture(tb testing.TB) *asyncTelemetryFixture {
	tb.Helper()
	dir := tb.TempDir()
	dbPath := filepath.Join(dir, "aota.db")
	db, err := store.OpenDB(dbPath)
	if err != nil {
		tb.Fatalf("open WAL db: %v", err)
	}
	tb.Cleanup(func() { _ = store.CloseDB(db) })

	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("auto migrate: %v", err)
	}
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"primary_domain": "https://dl.example.com",
		"s3_public_url":  "https://cdn.example.com",
		"storage_type":   "local",
	}).Error; err != nil {
		tb.Fatalf("update settings: %v", err)
	}

	ipaPath := filepath.Join(dir, "app.ipa")
	if err := os.WriteFile(ipaPath, []byte("fake-ipa-payload"), 0o600); err != nil {
		tb.Fatalf("write ipa: %v", err)
	}

	prod := store.Product{ID: "prd_async01", Slug: "async-suite", Name: "Async Suite", Published: true}
	variant := store.Variant{
		ID: "var_async_ios", ProductID: prod.ID, Platform: "ios",
		Identifier: "com.example.async", DisplayName: "iOS", Published: true,
	}
	relLoc := store.Release{
		ID: "rel_async_local", VariantID: variant.ID, Version: "2.3.4", Build: 42,
		StoragePath: ipaPath, FileExt: ".ipa", SHA256: strings.Repeat("a", 64),
	}
	relS3 := store.Release{
		ID: "rel_async_s3", VariantID: variant.ID, Version: "2.3.5", Build: 43,
		StoragePath: "s3://releases/async/app.ipa", FileExt: ".ipa", SHA256: strings.Repeat("b", 64),
	}
	for _, rec := range []any{&prod, &variant, &relLoc, &relS3} {
		if err := db.Create(rec).Error; err != nil {
			tb.Fatalf("seed %T: %v", rec, err)
		}
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	return &asyncTelemetryFixture{
		dbPath:  dbPath,
		db:      db,
		cfg:     cfg,
		product: prod,
		variant: variant,
		relLoc:  relLoc,
		relS3:   relS3,
		ipaPath: ipaPath,
	}
}

func newAsyncTelemetryRouter(f *asyncTelemetryFixture) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.GET("/ios/:releaseID/manifest.plist", IOSManifest(f.db, f.cfg))
	r.GET("/d/:releaseID", Download(f.db, f.cfg))
	r.POST("/events", PostEvent(f.db))
	r.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(f.db))
	return r
}

func TestAsyncTelemetryDefaultOffRemainsSynchronous(t *testing.T) {
	f := openAsyncTelemetryWALFixture(t)
	r := newAsyncTelemetryRouter(f)

	if isAsyncTelemetryActive(f.db) {
		t.Fatal("expected async telemetry writer to be OFF by default")
	}

	// Manifest fetch writes synchronously.
	reqMan := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
	reqMan.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
	wMan := httptest.NewRecorder()
	r.ServeHTTP(wMan, reqMan)
	if wMan.Code != http.StatusOK {
		t.Fatalf("manifest HTTP %d", wMan.Code)
	}

	// Download writes event and increments download_count synchronously.
	wDL := httptest.NewRecorder()
	r.ServeHTTP(wDL, httptest.NewRequest(http.MethodGet, "/d/"+f.relS3.ID, nil))
	if wDL.Code != http.StatusFound {
		t.Fatalf("download HTTP %d body=%s", wDL.Code, wDL.Body.String())
	}

	var rel store.Release
	if err := f.db.Where("id = ?", f.relS3.ID).First(&rel).Error; err != nil {
		t.Fatal(err)
	}
	if rel.DownloadCount != 1 {
		t.Fatalf("expected sync download_count=1, got %d", rel.DownloadCount)
	}
	var evCount int64
	if err := f.db.Model(&store.Event{}).Count(&evCount).Error; err != nil {
		t.Fatal(err)
	}
	if evCount != 2 {
		t.Fatalf("expected 2 synchronous events, got %d", evCount)
	}
}

func TestConfigureAsyncTelemetryRespectsServerlessFlag(t *testing.T) {
	f := openAsyncTelemetryWALFixture(t)

	serverlessCfg := config.Default()
	serverlessCfg.Server.Serverless = true
	if flush := ConfigureAsyncTelemetry(f.db, serverlessCfg); flush != nil {
		t.Fatal("expected nil flush handle when Serverless=true")
	}
	if isAsyncTelemetryActive(f.db) {
		t.Fatal("async telemetry writer must NOT start in serverless mode")
	}

	// Verify writes remain synchronous in serverless mode.
	recordTelemetryEvent(f.db, store.Event{Type: "visit", ProductID: f.product.ID, ReleaseID: f.relLoc.ID})
	var n int64
	_ = f.db.Model(&store.Event{}).Where("type = ?", "visit").Count(&n)
	if n != 1 {
		t.Fatalf("expected immediate sync write in serverless mode, got %d", n)
	}

	// Non-serverless mode starts the writer and flushes cleanly.
	serverCfg := config.Default()
	serverCfg.Server.Serverless = false
	flush := ConfigureAsyncTelemetry(f.db, serverCfg, AsyncTelemetryOptions{FlushInterval: 10 * time.Second})
	if flush == nil {
		t.Fatal("expected non-nil flush handle when Serverless=false")
	}
	if !isAsyncTelemetryActive(f.db) {
		t.Fatal("expected async telemetry writer active when Serverless=false")
	}
	recordTelemetryEvent(f.db, store.Event{Type: "install", ProductID: f.product.ID, ReleaseID: f.relLoc.ID})
	if err := flush(context.Background()); err != nil {
		t.Fatalf("shutdown flush failed: %v", err)
	}
	// Idempotent second call must be a safe no-op.
	if err := flush(context.Background()); err != nil {
		t.Fatalf("second shutdown flush failed: %v", err)
	}
	if isAsyncTelemetryActive(f.db) {
		t.Fatal("expected writer inactive after shutdown flush")
	}
	_ = f.db.Model(&store.Event{}).Where("type = ?", "install").Count(&n)
	if n != 1 {
		t.Fatalf("expected flushed install event, got %d", n)
	}
}

func TestAsyncTelemetryBatchesEventsCoalescesDownloadsAndPreservesCache(t *testing.T) {
	f := openAsyncTelemetryWALFixture(t)
	r := newAsyncTelemetryRouter(f)

	// Warm dbReadCache before enabling async writer.
	warmReq := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
	warmReq.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
	warmRR := httptest.NewRecorder()
	r.ServeHTTP(warmRR, warmReq)
	if warmRR.Code != http.StatusOK {
		t.Fatalf("warm manifest HTTP %d", warmRR.Code)
	}
	dc := cacheFor(f.db)
	if dc == nil {
		t.Fatal("expected dbReadCache")
	}
	dc.mu.RLock()
	genBefore := dc.gen
	var gensBefore [cacheDomainCount]uint64
	for d := cacheDomain(0); d < cacheDomainCount; d++ {
		gensBefore[d] = dc.domains[d].gen
	}
	dc.mu.RUnlock()

	flush := StartAsyncTelemetryWriter(f.db, AsyncTelemetryOptions{
		BufferSize:    4096,
		BatchSize:     64,
		FlushInterval: 10 * time.Second,
	})
	defer func() { _ = flush(context.Background()) }()

	for i := 0; i < 50; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+f.relLoc.ID, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("local download %d: HTTP %d", i, w.Code)
		}
	}
	for i := 0; i < 30; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+f.relS3.ID, nil))
		if w.Code != http.StatusFound {
			t.Fatalf("s3 download %d: HTTP %d", i, w.Code)
		}
	}
	evPayload := []byte(`{"type":"visit","release_id":"rel_async_local"}`)
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(evPayload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("event %d: HTTP %d", i, w.Code)
		}
	}

	if err := FlushAsyncTelemetry(context.Background(), f.db); err != nil {
		t.Fatalf("FlushAsyncTelemetry: %v", err)
	}
	stats := AsyncTelemetrySnapshot(f.db)
	if stats.FlushedEvents != 100 || stats.DroppedEvents != 0 {
		t.Fatalf("unexpected event stats: %+v", stats)
	}
	if stats.FlushedDownloads != 80 || stats.CoalescedDownloads != 80 {
		t.Fatalf("unexpected download stats: %+v", stats)
	}
	if stats.Flushes > 3 {
		t.Fatalf("expected batched flushes (<=3 for 100 events at batch 64), got %d", stats.Flushes)
	}

	var relLoc, relS3 store.Release
	_ = f.db.Where("id = ?", f.relLoc.ID).First(&relLoc)
	_ = f.db.Where("id = ?", f.relS3.ID).First(&relS3)
	if relLoc.DownloadCount != 50 || relS3.DownloadCount != 30 {
		t.Fatalf("download counts mismatch: local=%d s3=%d", relLoc.DownloadCount, relS3.DownloadCount)
	}

	// Neither event inserts nor coalesced raw-SQL download_count updates may invalidate dbReadCache.
	dc.mu.RLock()
	if dc.gen != genBefore {
		got := dc.gen
		dc.mu.RUnlock()
		t.Fatalf("dbReadCache gen was invalidated by async telemetry flush: gen %d -> %d", genBefore, got)
	}
	for d := cacheDomain(0); d < cacheDomainCount; d++ {
		if dc.domains[d].gen != gensBefore[d] {
			dc.mu.RUnlock()
			t.Fatalf("dbReadCache domain %d was invalidated by async telemetry flush: gen %d -> %d", d, gensBefore[d], dc.domains[d].gen)
		}
	}
	dc.mu.RUnlock()
}

func TestAsyncTelemetryDeferredResolutionMatchesSync(t *testing.T) {
	runScenario := func(t *testing.T, async bool) []store.Event {
		t.Helper()
		f := openAsyncTelemetryWALFixture(t)
		r := newAsyncTelemetryRouter(f)

		// Seed a UDIDNonce linking ses_nonce_01 -> dev_nonce_01.
		nonce := store.UDIDNonce{
			Nonce: "nonce_01", VariantID: f.variant.ID, ReleaseID: f.relLoc.ID,
			DeviceID: "dev_nonce_01", SessionID: "ses_nonce_01",
			CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Used: true,
		}
		dev := store.IOSDevice{ID: "dev_nonce_01", UDID: "00008140-ASYNC0001", DeviceName: "Test iPhone"}
		if err := f.db.Create(&dev).Error; err != nil {
			t.Fatal(err)
		}
		if err := f.db.Create(&nonce).Error; err != nil {
			t.Fatal(err)
		}

		var shutdown func(context.Context) error
		if async {
			shutdown = StartAsyncTelemetryWriter(f.db, AsyncTelemetryOptions{
				BatchSize:     64,
				FlushInterval: 10 * time.Second,
			})
			defer func() { _ = shutdown(context.Background()) }()
		}

		// 1. Cookie-less IOSManifest with ?sid=ses_nonce_01 -> resolves device_id via UDIDNonce.
		reqMan := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist?sid=ses_nonce_01", nil)
		reqMan.Header.Set("User-Agent", "appstored/1.0 iOS/18.2 Darwin/24.0.0")
		wMan := httptest.NewRecorder()
		r.ServeHTTP(wMan, reqMan)
		if wMan.Code != http.StatusOK {
			t.Fatalf("manifest HTTP %d", wMan.Code)
		}

		// 2. Cookie-less Download with ?sid=ses_nonce_01 -> resolves device_id via UDIDNonce.
		wDL := httptest.NewRecorder()
		r.ServeHTTP(wDL, httptest.NewRequest(http.MethodGet, "/d/"+f.relS3.ID+"?sid=ses_nonce_01", nil))
		if wDL.Code != http.StatusFound {
			t.Fatalf("download HTTP %d", wDL.Code)
		}

		// 3. Intra-batch session->device correlation (no UDIDNonce for ses_batch_01).
		recordTelemetryEvent(f.db, store.Event{
			Type: "udid.claim_ok", VariantID: f.variant.ID, ReleaseID: f.relLoc.ID,
			SessionID: "ses_batch_01", DeviceID: "dev_batch_01", Status: "ok",
		})
		postBody := []byte(`{"type":"install","release_id":"rel_async_local","session_id":"ses_batch_01","status":"ok"}`)
		reqPost := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(postBody))
		reqPost.Header.Set("Content-Type", "application/json")
		wPost := httptest.NewRecorder()
		r.ServeHTTP(wPost, reqPost)
		if wPost.Code != http.StatusCreated {
			t.Fatalf("post event HTTP %d", wPost.Code)
		}

		// 4. Direct recordTelemetryEvent without resolveDeviceIDBySession (like udid.profile_served):
		// must leave DeviceID empty even when SessionID matches a UDIDNonce.
		recordTelemetryEvent(f.db, store.Event{
			Type: "udid.profile_served", VariantID: f.variant.ID, ReleaseID: f.relLoc.ID,
			SessionID: "ses_nonce_01", Status: "ok",
		})

		if async {
			// Also verify cloned *gorm.DB with an already-canceled request context
			// still routes through the *sql.DB-keyed async writer and flushes cleanly.
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			recordTelemetryEvent(f.db.WithContext(canceledCtx), store.Event{
				Type: "udid.canceled_ctx_ok", VariantID: f.variant.ID, ReleaseID: f.relLoc.ID,
				SessionID: "ses_nonce_01", Status: "ok",
			})

			// Verify AdminTelemetryTrace resolves session_id synchronously even while async writer is active!
			if err := FlushAsyncTelemetry(context.Background(), f.db); err != nil {
				t.Fatalf("flush: %v", err)
			}
			var canceledCount int64
			if err := f.db.Model(&store.Event{}).Where("type = ? AND product_id = ?", "udid.canceled_ctx_ok", f.product.ID).Count(&canceledCount).Error; err != nil {
				t.Fatal(err)
			}
			if canceledCount != 1 {
				t.Fatalf("expected event from canceled request ctx to flush via background writer, got %d", canceledCount)
			}
			// Remove the async-only extra event before comparing exact row-by-row parity with sync.
			_ = f.db.Where("type = ?", "udid.canceled_ctx_ok").Delete(&store.Event{}).Error

			wTrace := httptest.NewRecorder()
			r.ServeHTTP(wTrace, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?session_id=ses_nonce_01", nil))
			if wTrace.Code != http.StatusOK {
				t.Fatalf("trace HTTP %d body=%s", wTrace.Code, wTrace.Body.String())
			}
			if !strings.Contains(wTrace.Body.String(), `"dev_nonce_01"`) {
				t.Fatalf("trace did not resolve device_id synchronously: %s", wTrace.Body.String())
			}
		}

		var evs []store.Event
		if err := f.db.Order("id asc").Find(&evs).Error; err != nil {
			t.Fatal(err)
		}
		return evs
	}

	syncEvs := runScenario(t, false)
	asyncEvs := runScenario(t, true)
	if len(syncEvs) != len(asyncEvs) || len(syncEvs) != 5 {
		t.Fatalf("event count mismatch: sync=%d async=%d", len(syncEvs), len(asyncEvs))
	}
	for i := range syncEvs {
		s, a := syncEvs[i], asyncEvs[i]
		if a.DeviceID == deferredDeviceIDSentinel {
			t.Fatalf("event %d leaked deferred sentinel into DB!", i)
		}
		if s.Type != a.Type || s.ProductID != a.ProductID || s.VariantID != a.VariantID ||
			s.ReleaseID != a.ReleaseID || s.SessionID != a.SessionID || s.DeviceID != a.DeviceID ||
			s.Status != a.Status || s.ErrorCode != a.ErrorCode || s.Extra != a.Extra {
			t.Fatalf("event %d mismatch:\nsync =%+v\nasync=%+v", i, s, a)
		}
	}
}

func TestAsyncTelemetryGracefulShutdownUnderLoadZeroLoss(t *testing.T) {
	f := openAsyncTelemetryWALFixture(t)
	r := newAsyncTelemetryRouter(f)
	flush := StartAsyncTelemetryWriter(f.db, AsyncTelemetryOptions{
		BufferSize:    4096,
		BatchSize:     64,
		FlushInterval: 150 * time.Millisecond,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: r}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ln)
	}()

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
		},
	}
	defer client.CloseIdleConnections()

	const totalReqs = 500
	const workers = 12

	var (
		acceptedManifest atomic.Int64
		acceptedLocalDL  atomic.Int64
		acceptedS3DL     atomic.Int64
		acceptedEvents   atomic.Int64
		dispatched       atomic.Int64
		shutdownStarted  atomic.Bool
		shutdownDone     = make(chan error, 1)
		wg               sync.WaitGroup
	)

	triggerShutdown := func() {
		if !shutdownStarted.CompareAndSwap(false, true) {
			return
		}
		go func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				shutdownDone <- fmt.Errorf("srv.Shutdown: %w", err)
				return
			}
			flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer flushCancel()
			shutdownDone <- flush(flushCtx)
		}()
	}

	idxCh := make(chan int, totalReqs)
	for i := 0; i < totalReqs; i++ {
		idxCh <- i
	}
	close(idxCh)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evBody := []byte(`{"type":"install","release_id":"rel_async_local","session_id":"ses_shutdown01"}`)
			for i := range idxCh {
				if dispatched.Add(1) == 300 {
					triggerShutdown()
				}
				var req *http.Request
				switch i % 4 {
				case 0:
					req, _ = http.NewRequest(http.MethodGet, baseURL+"/ios/"+f.relLoc.ID+"/manifest.plist", nil)
					req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
				case 1:
					req, _ = http.NewRequest(http.MethodGet, baseURL+"/d/"+f.relLoc.ID, nil)
				case 2:
					req, _ = http.NewRequest(http.MethodGet, baseURL+"/d/"+f.relS3.ID, nil)
				default:
					req, _ = http.NewRequest(http.MethodPost, baseURL+"/events", bytes.NewReader(evBody))
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := client.Do(req)
				if err != nil {
					continue
				}
				_ = resp.Body.Close()
				switch i % 4 {
				case 0:
					if resp.StatusCode == http.StatusOK {
						acceptedManifest.Add(1)
					}
				case 1:
					if resp.StatusCode == http.StatusOK {
						acceptedLocalDL.Add(1)
					}
				case 2:
					if resp.StatusCode == http.StatusFound {
						acceptedS3DL.Add(1)
					}
				default:
					if resp.StatusCode == http.StatusCreated {
						acceptedEvents.Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()
	triggerShutdown()

	if err := <-shutdownDone; err != nil {
		t.Fatalf("graceful shutdown + flush failed: %v", err)
	}
	if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("serve error: %v", err)
	}

	wantTotal := acceptedManifest.Load() + acceptedLocalDL.Load() + acceptedS3DL.Load() + acceptedEvents.Load()
	if wantTotal < 200 {
		t.Fatalf("expected at least 200 accepted requests before shutdown, got %d", wantTotal)
	}

	var gotEvents int64
	if err := f.db.Model(&store.Event{}).Count(&gotEvents).Error; err != nil {
		t.Fatal(err)
	}
	if gotEvents != wantTotal {
		t.Fatalf("ZERO-LOSS VIOLATION: persisted events=%d want=%d (manifest=%d localDL=%d s3DL=%d post=%d)",
			gotEvents, wantTotal, acceptedManifest.Load(), acceptedLocalDL.Load(), acceptedS3DL.Load(), acceptedEvents.Load())
	}

	var relLoc, relS3 store.Release
	_ = f.db.Where("id = ?", f.relLoc.ID).First(&relLoc)
	_ = f.db.Where("id = ?", f.relS3.ID).First(&relS3)
	if relLoc.DownloadCount != acceptedLocalDL.Load() {
		t.Fatalf("local download_count=%d want=%d", relLoc.DownloadCount, acceptedLocalDL.Load())
	}
	if relS3.DownloadCount != acceptedS3DL.Load() {
		t.Fatalf("s3 download_count=%d want=%d", relS3.DownloadCount, acceptedS3DL.Load())
	}
	t.Logf("graceful shutdown under load: accepted=%d persisted_events=%d local_dl=%d s3_dl=%d (0 lost)",
		wantTotal, gotEvents, relLoc.DownloadCount, relS3.DownloadCount)
}

// holdSQLiteWriteLock opens a second connection to dbPath and acquires SQLite's
// single WAL writer lock until the returned release func rolls back the tx.
func holdSQLiteWriteLock(t *testing.T, dbPath string) func() {
	t.Helper()
	raw, err := sql.Open("sqlite3", dbPath+"?_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		t.Fatalf("open blocker sqlite: %v", err)
	}
	conn, err := raw.Conn(context.Background())
	if err != nil {
		_ = raw.Close()
		t.Fatalf("blocker conn: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		_ = raw.Close()
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "UPDATE system_settings SET organization = organization WHERE id = 'default'"); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		_ = raw.Close()
		t.Fatalf("acquire write lock: %v", err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			_ = conn.Close()
			_ = raw.Close()
		})
	}
}

func TestAsyncTelemetryOverflowAndStalledDBBackpressure(t *testing.T) {
	t.Run("BufferOverflowNeverBlocksOrDropsDownloads", func(t *testing.T) {
		f := openAsyncTelemetryWALFixture(t)
		r := newAsyncTelemetryRouter(f)

		// Warm IOSManifest cache so manifest requests stay completely DB-free
		// even while the SQLite writer connection is stalled.
		warmReq := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
		warmReq.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
		r.ServeHTTP(httptest.NewRecorder(), warmReq)

		// Use a tiny buffer (cap=32) with batchSize=32 and long FlushInterval.
		flush := StartAsyncTelemetryWriter(f.db, AsyncTelemetryOptions{
			BufferSize:    32,
			BatchSize:     32,
			FlushInterval: 10 * time.Second,
		})
		defer func() { _ = flush(context.Background()) }()

		// Hold SQLite's writer lock so the background flusher blocks inside SQLite
		// once triggered, forcing subsequent enqueues to hit the 32-event cap.
		releaseLock := holdSQLiteWriteLock(t, f.dbPath)
		defer releaseLock()

		start := time.Now()
		const dlCount = 250
		const postCount = 250
		// Enqueue 250 downloads + 250 PostEvent + 100 IOSManifest while DB writer is stalled.
		// Because store.OpenDB uses MaxOpenConns(1), invoke recordDownloadTelemetry directly
		// alongside HTTP PostEvent & cached IOSManifest to prove zero handler blocking and
		// zero lost download_count deltas even under extreme buffer overflow.
		for i := 0; i < dlCount; i++ {
			recordDownloadTelemetry(f.db, f.relS3.ID, store.Event{
				Type: "download", ProductID: f.product.ID, VariantID: f.variant.ID, ReleaseID: f.relS3.ID, Status: "ok",
			})
		}
		evBody := []byte(`{"type":"visit","release_id":"rel_async_s3"}`)
		for i := 0; i < postCount; i++ {
			req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(evBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("post %d: HTTP %d", i, w.Code)
			}
		}
		for i := 0; i < 100; i++ {
			req := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
			req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("manifest %d: HTTP %d", i, w.Code)
			}
		}
		elapsed := time.Since(start)
		if elapsed > 500*time.Millisecond {
			t.Fatalf("handlers blocked while DB writer was stalled: elapsed=%v", elapsed)
		}

		stats := AsyncTelemetrySnapshot(f.db)
		if stats.DroppedEvents == 0 {
			t.Fatalf("expected dropped events under buffer overflow (cap=32, sent=600), got %+v", stats)
		}
		if stats.CoalescedDownloads != dlCount {
			t.Fatalf("expected all %d downloads coalesced, got %d", dlCount, stats.CoalescedDownloads)
		}

		// Release writer lock and flush: every single download_count must survive!
		releaseLock()
		flushCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := flush(flushCtx); err != nil {
			t.Fatalf("flush after lock release: %v", err)
		}

		var rel store.Release
		_ = f.db.Where("id = ?", f.relS3.ID).First(&rel)
		if rel.DownloadCount != dlCount {
			t.Fatalf("download_count lost under overflow: got=%d want=%d", rel.DownloadCount, dlCount)
		}
	})

	t.Run("ShutdownTimeoutWithStalledDBNoGoroutineLeak", func(t *testing.T) {
		f := openAsyncTelemetryWALFixture(t)
		r := newAsyncTelemetryRouter(f)

		runtime.GC()
		goroutinesBefore := runtime.NumGoroutine()

		flush := StartAsyncTelemetryWriter(f.db, AsyncTelemetryOptions{
			BufferSize:    128,
			BatchSize:     8,
			FlushInterval: 10 * time.Millisecond,
		})
		writer := asyncTelemetryFor(f.db)

		releaseLock := holdSQLiteWriteLock(t, f.dbPath)
		defer releaseLock()

		// Enqueue events with product_id already set so flushBatch performs no prior
		// SELECT inside BEGIN and genuinely blocks on SQLite's 5s busy_timeout.
		start := time.Now()
		evBody := []byte(`{"type":"visit","product_id":"prd_async01","release_id":"rel_async_local"}`)
		for i := 0; i < 64; i++ {
			req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(evBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("post %d: HTTP %d", i, w.Code)
			}
		}
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("PostEvent blocked while DB writer was stalled: %v", time.Since(start))
		}
		time.Sleep(40 * time.Millisecond)

		// Shutdown with tight deadline while DB is still locked must return promptly.
		shutStart := time.Now()
		shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := flush(shortCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded during stalled shutdown, got %v", err)
		}
		if time.Since(shutStart) > time.Second {
			t.Fatalf("shutdown ignored deadline: took %v", time.Since(shutStart))
		}

		// Release DB lock and ensure the background goroutine exits cleanly with zero leak.
		releaseLock()
		select {
		case <-writer.doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("background flusher goroutine leaked after stalled shutdown")
		}
		runtime.GC()
		if after := runtime.NumGoroutine(); after > goroutinesBefore+4 {
			t.Fatalf("unexpected goroutine growth: before=%d after=%d", goroutinesBefore, after)
		}
	})

	t.Run("TransientDBErrorRetriesCoalescedDownloads", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "retry.db")
		lg := logger.New(nil, logger.Config{LogLevel: logger.Silent})
		db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=50&_synchronous=NORMAL&_journal_mode=WAL"), &gorm.Config{
			SkipDefaultTransaction: true,
			Logger:                 lg,
		})
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
		if err := store.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		prod := store.Product{ID: "prd_r", Slug: "retry", Name: "Retry", Published: true}
		vr := store.Variant{ID: "var_r", ProductID: prod.ID, Platform: "ios", Published: true}
		rel := store.Release{ID: "rel_r", VariantID: vr.ID, Version: "1.0", StoragePath: "s3://b/a.ipa"}
		for _, rec := range []any{&prod, &vr, &rel} {
			_ = db.Create(rec).Error
		}

		flush := StartAsyncTelemetryWriter(db, AsyncTelemetryOptions{
			BufferSize:    256,
			BatchSize:     16,
			FlushInterval: 20 * time.Millisecond,
		})
		defer func() { _ = flush(context.Background()) }()

		releaseLock := holdSQLiteWriteLock(t, dbPath)
		for i := 0; i < 40; i++ {
			recordDownloadTelemetry(db, rel.ID, store.Event{Type: "download", ProductID: prod.ID, VariantID: vr.ID, ReleaseID: rel.ID, Status: "ok"})
		}

		// Wait until at least one flush attempt fails due to busy lock.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if AsyncTelemetrySnapshot(db).FlushErrors > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if AsyncTelemetrySnapshot(db).FlushErrors == 0 {
			releaseLock()
			t.Fatal("expected at least one transient flush error while DB lock was held")
		}

		// Release lock; re-queued downloads must persist cleanly on shutdown flush!
		releaseLock()
		if err := flush(context.Background()); err != nil {
			t.Fatalf("flush after recovery: %v", err)
		}
		var refreshed store.Release
		_ = db.Where("id = ?", rel.ID).First(&refreshed)
		if refreshed.DownloadCount != 40 {
			t.Fatalf("expected all 40 downloads recovered after transient DB error, got %d", refreshed.DownloadCount)
		}
	})
}

func TestAsyncTelemetryPostEventBurst2000Parallel(t *testing.T) {
	runBurst := func(t *testing.T, async bool) (time.Duration, time.Duration) {
		t.Helper()
		f := openAsyncTelemetryWALFixture(t)
		r := newAsyncTelemetryRouter(f)

		var flush func(context.Context) error
		if async {
			flush = StartAsyncTelemetryWriter(f.db)
			defer func() { _ = flush(context.Background()) }()
		}

		const total = 2000
		const workers = 12
		latencies := make([]time.Duration, total)
		var next atomic.Int64
		var wg sync.WaitGroup

		start := time.Now()
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body := []byte(`{"type":"visit","release_id":"rel_async_local","session_id":"ses_burst2000","status":"ok"}`)
				for {
					idx := int(next.Add(1) - 1)
					if idx >= total {
						return
					}
					t0 := time.Now()
					req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					rr := httptest.NewRecorder()
					r.ServeHTTP(rr, req)
					latencies[idx] = time.Since(t0)
					if rr.Code != http.StatusCreated {
						t.Errorf("idx=%d status=%d", idx, rr.Code)
						return
					}
				}
			}()
		}
		wg.Wait()
		elapsed := time.Since(start)

		if async {
			if err := FlushAsyncTelemetry(context.Background(), f.db); err != nil {
				t.Fatalf("flush: %v", err)
			}
			stats := AsyncTelemetrySnapshot(f.db)
			if stats.DroppedEvents != 0 {
				t.Fatalf("expected 0 dropped events for 2000 burst (cap 4096), got %d", stats.DroppedEvents)
			}
		}

		var persisted int64
		if err := f.db.Model(&store.Event{}).Where("type = ? AND product_id = ?", "visit", f.product.ID).Count(&persisted).Error; err != nil {
			t.Fatal(err)
		}
		if persisted != total {
			t.Fatalf("async=%v persisted=%d want=%d", async, persisted, total)
		}

		slices.Sort(latencies)
		p99 := latencies[((total-1)*99)/100]
		return elapsed, p99
	}

	syncTotal, syncP99 := runBurst(t, false)
	asyncTotal, asyncP99 := runBurst(t, true)
	t.Logf("PostEvent 2000-burst (12 goroutines, WAL disk SQLite): sync=%v (%.0f req/s, p99=%v) | async=%v (%.0f req/s, p99=%v) | speedup=%.1fx",
		syncTotal, 2000/syncTotal.Seconds(), syncP99,
		asyncTotal, 2000/asyncTotal.Seconds(), asyncP99,
		float64(syncTotal)/float64(asyncTotal))
}

func BenchmarkAsyncTelemetry_IOSManifest_Serial(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			// Warm read cache.
			warmReq := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
			warmReq.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
			r.ServeHTTP(httptest.NewRecorder(), warmReq)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
				req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
				r.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					b.Fatalf("status=%d", rr.Code)
				}
			}
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
		})
	}
}

func BenchmarkAsyncTelemetry_IOSManifest_Parallel(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			warmReq := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
			warmReq.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
			r.ServeHTTP(httptest.NewRecorder(), warmReq)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					rr := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/ios/"+f.relLoc.ID+"/manifest.plist", nil)
					req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
					r.ServeHTTP(rr, req)
					if rr.Code != http.StatusOK {
						b.Fatalf("status=%d", rr.Code)
					}
				}
			})
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
		})
	}
}

func BenchmarkAsyncTelemetry_DownloadLocal_Serial(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/d/"+f.relLoc.ID, nil)
				r.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					b.Fatalf("status=%d", rr.Code)
				}
			}
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
			var rel store.Release
			if err := f.db.Where("id = ?", f.relLoc.ID).First(&rel).Error; err != nil {
				b.Fatal(err)
			}
			if rel.DownloadCount != int64(b.N) {
				b.Fatalf("download_count=%d want=%d", rel.DownloadCount, b.N)
			}
		})
	}
}

func BenchmarkAsyncTelemetry_DownloadLocal_Parallel(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					rr := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/d/"+f.relLoc.ID, nil)
					r.ServeHTTP(rr, req)
					if rr.Code != http.StatusOK {
						b.Fatalf("status=%d", rr.Code)
					}
				}
			})
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
			var rel store.Release
			if err := f.db.Where("id = ?", f.relLoc.ID).First(&rel).Error; err != nil {
				b.Fatal(err)
			}
			if rel.DownloadCount != int64(b.N) {
				b.Fatalf("download_count=%d want=%d", rel.DownloadCount, b.N)
			}
		})
	}
}

func BenchmarkAsyncTelemetry_DownloadS3Redirect_Serial(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/d/"+f.relS3.ID, nil)
				r.ServeHTTP(rr, req)
				if rr.Code != http.StatusFound {
					b.Fatalf("status=%d", rr.Code)
				}
			}
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
			var rel store.Release
			if err := f.db.Where("id = ?", f.relS3.ID).First(&rel).Error; err != nil {
				b.Fatal(err)
			}
			if rel.DownloadCount != int64(b.N) {
				b.Fatalf("download_count=%d want=%d", rel.DownloadCount, b.N)
			}
		})
	}
}

func BenchmarkAsyncTelemetry_DownloadS3Redirect_Parallel(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					rr := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/d/"+f.relS3.ID, nil)
					r.ServeHTTP(rr, req)
					if rr.Code != http.StatusFound {
						b.Fatalf("status=%d", rr.Code)
					}
				}
			})
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
			var rel store.Release
			if err := f.db.Where("id = ?", f.relS3.ID).First(&rel).Error; err != nil {
				b.Fatal(err)
			}
			if rel.DownloadCount != int64(b.N) {
				b.Fatalf("download_count=%d want=%d", rel.DownloadCount, b.N)
			}
		})
	}
}

func BenchmarkAsyncTelemetry_PostEvent_Serial(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}
			body := []byte(`{"type":"visit","release_id":"rel_async_local","session_id":"ses_bench001","status":"ok"}`)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				r.ServeHTTP(rr, req)
				if rr.Code != http.StatusCreated {
					b.Fatalf("status=%d", rr.Code)
				}
			}
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
		})
	}
}

func BenchmarkAsyncTelemetry_PostEvent_Parallel(b *testing.B) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		b.Run(name, func(b *testing.B) {
			f := openAsyncTelemetryWALFixture(b)
			r := newAsyncTelemetryRouter(f)
			var flush func(context.Context) error
			if async {
				flush = StartAsyncTelemetryWriter(f.db)
			}
			body := []byte(`{"type":"visit","release_id":"rel_async_local","session_id":"ses_bench001","status":"ok"}`)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					rr := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					r.ServeHTTP(rr, req)
					if rr.Code != http.StatusCreated {
						b.Fatalf("status=%d", rr.Code)
					}
				}
			})
			b.StopTimer()
			if flush != nil {
				if err := flush(context.Background()); err != nil {
					b.Fatalf("flush: %v", err)
				}
			}
		})
	}
}
