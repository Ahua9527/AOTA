package server_test

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
	"github.com/Ahua9527/AOTA/internal/store"
)

func makeNoisy512PNG(tb testing.TB) []byte {
	tb.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	for y := 0; y < 512; y++ {
		for x := 0; x < 512; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*37 + y*17) ^ (x >> 1)),
				G: uint8((x*13 + y*53) ^ (y >> 1)),
				B: uint8((x*29 + y*41) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		tb.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func openRouterBenchDB(tb testing.TB) *gorm.DB {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "router10wh.db")
	db, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=5000&_synchronous=NORMAL&_journal_mode=WAL"), &gorm.Config{
		PrepareStmt:            true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Discard,
	})
	if err != nil {
		tb.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("migrate: %v", err)
	}
	return db
}

func countRouterSQL(db *gorm.DB) *atomic.Int64 {
	var cnt atomic.Int64
	inc := func(*gorm.DB) { cnt.Add(1) }
	_ = db.Callback().Query().Before("gorm:query").Register("rbench:q", inc)
	_ = db.Callback().Create().Before("gorm:create").Register("rbench:c", inc)
	_ = db.Callback().Update().Before("gorm:update").Register("rbench:u", inc)
	_ = db.Callback().Delete().Before("gorm:delete").Register("rbench:d", inc)
	return &cnt
}

func TestIsAllowedUploadOriginUsesCachedSettings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRouterBenchDB(t)
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"primary_domain": "https://ota.example.com",
		"upload_domain":  "https://upload.example.com",
	}).Error; err != nil {
		t.Fatalf("update settings: %v", err)
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	g := gin.New()
	server.RegisterRoutes(g, db, cfg)
	sqlCnt := countRouterSQL(db)

	preflight := func(origin string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "https://api.example.com/upload", nil)
		req.Header.Set("Origin", origin)
		g.ServeHTTP(w, req)
		return w
	}

	// Warm once -> caches system_settings.
	if w := preflight("https://upload.example.com"); w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://upload.example.com" {
		t.Fatalf("initial preflight failed: %d acao=%q", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}

	// Next 100 CORS preflights must execute 0 SQL queries.
	sqlCnt.Store(0)
	for i := 0; i < 100; i++ {
		if w := preflight("https://upload.example.com"); w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://upload.example.com" {
			t.Fatalf("cached preflight %d failed: %d", i, w.Code)
		}
	}
	if got := sqlCnt.Load(); got != 0 {
		t.Fatalf("expected 0 SQL on warm CORS preflights, got %d", got)
	}

	// Updating system_settings invalidates settings domain immediately.
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("upload_domain", "https://upload2.example.com").Error; err != nil {
		t.Fatal(err)
	}
	if w := preflight("https://upload.example.com"); w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("old upload origin still allowed after settings update")
	}
	if w := preflight("https://upload2.example.com"); w.Header().Get("Access-Control-Allow-Origin") != "https://upload2.example.com" {
		t.Fatalf("new upload origin not allowed after settings update")
	}
}

func TestRouterSingleflightIconStampedeAnd404And304(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRouterBenchDB(t)
	iconPath := filepath.Join(t.TempDir(), "icon512.png")
	if err := os.WriteFile(iconPath, makeNoisy512PNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	p := store.Product{ID: "prd_sf_icon", Slug: "sf-icon", Name: "SF Icon", IconPath: iconPath, Published: true}
	a := store.App{ID: "app_sf_icon", Platform: "ios", Name: "Legacy Icon", IconPath: iconPath, Published: true}
	for _, rec := range []any{&p, &a} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	g := gin.New()
	server.RegisterRoutes(g, db, cfg)
	sqlCnt := countRouterSQL(db)

	// 32 concurrent cold requests to ProductIcon (512px PNG -> downscaled to 256px) must execute exactly 1 SQL.
	sqlCnt.Store(0)
	start := make(chan struct{})
	var ready, wg sync.WaitGroup
	etags := make([]string, 32)
	for i := 0; i < 32; i++ {
		ready.Add(1)
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ready.Done()
			<-start
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/products/prd_sf_icon", nil))
			if w.Code != http.StatusOK || w.Body.Len() == 0 {
				t.Errorf("product icon %d: status=%d len=%d", idx, w.Code, w.Body.Len())
				return
			}
			etags[idx] = w.Header().Get("ETag")
		}(i)
	}
	ready.Wait()
	close(start)
	wg.Wait()
	if got := sqlCnt.Load(); got != 1 {
		t.Fatalf("32-way cold ProductIcon ran %d SQL, want 1", got)
	}
	for i := 1; i < len(etags); i++ {
		if etags[i] == "" || etags[i] != etags[0] {
			t.Fatalf("inconsistent ETag across stampede: %q vs %q", etags[i], etags[0])
		}
	}

	// Subsequent 304 must run 0 SQL.
	sqlCnt.Store(0)
	w304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/icon/products/prd_sf_icon", nil)
	req304.Header.Set("If-None-Match", etags[0])
	g.ServeHTTP(w304, req304)
	if w304.Code != http.StatusNotModified || sqlCnt.Load() != 0 {
		t.Fatalf("warm icon 304: status=%d sql=%d", w304.Code, sqlCnt.Load())
	}

	// 32 concurrent cold requests to AppIcon must execute exactly 1 SQL.
	sqlCnt.Store(0)
	start = make(chan struct{})
	for i := 0; i < 32; i++ {
		ready.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/app_sf_icon", nil))
			if w.Code != http.StatusOK || w.Body.Len() == 0 {
				t.Errorf("app icon status=%d len=%d", w.Code, w.Body.Len())
			}
		}()
	}
	ready.Wait()
	close(start)
	wg.Wait()
	if got := sqlCnt.Load(); got != 1 {
		t.Fatalf("32-way cold AppIcon ran %d SQL, want 1", got)
	}

	// 32 concurrent 404 requests coalesce + negatively cache to strictly 1 SQL even when staggered.
	sqlCnt.Store(0)
	start = make(chan struct{})
	for i := 0; i < 32; i++ {
		ready.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/products/prd_future_icon", nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("missing icon status=%d, want 404", w.Code)
			}
		}()
	}
	ready.Wait()
	close(start)
	wg.Wait()
	if got := sqlCnt.Load(); got != 1 {
		t.Fatalf("32-way missing ProductIcon ran %d SQL, want 1", got)
	}
	// Follow-up sequential 404 hits the negative cache with 0 SQL.
	sqlCnt.Store(0)
	wNext := httptest.NewRecorder()
	g.ServeHTTP(wNext, httptest.NewRequest(http.MethodGet, "/icon/products/prd_future_icon", nil))
	if wNext.Code != http.StatusNotFound || sqlCnt.Load() != 0 {
		t.Fatalf("negative-cached 404: status=%d sql=%d, want 404/0", wNext.Code, sqlCnt.Load())
	}

	// Creating the product invalidates the icons domain, evicting the negative 404 cache immediately.
	futureProd := store.Product{ID: "prd_future_icon", Slug: "future-icon", Name: "Future Icon", IconPath: iconPath, Published: true}
	if err := db.Create(&futureProd).Error; err != nil {
		t.Fatal(err)
	}
	wCreated := httptest.NewRecorder()
	g.ServeHTTP(wCreated, httptest.NewRequest(http.MethodGet, "/icon/products/prd_future_icon", nil))
	if wCreated.Code != http.StatusOK || wCreated.Body.Len() == 0 {
		t.Fatalf("after product creation, expected 200 OK icon, got status=%d len=%d", wCreated.Code, wCreated.Body.Len())
	}
}

func TestRouter10WHReport(t *testing.T) {
	if os.Getenv("RUN_10WH_REPORT") == "" {
		t.Skip("set RUN_10WH_REPORT=1 to print router 10WH measurement report")
	}
	gin.SetMode(gin.ReleaseMode)
	db := openRouterBenchDB(t)
	sqlCnt := countRouterSQL(db)

	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"primary_domain": "https://ota.example.com",
		"upload_domain":  "https://upload.example.com",
	}).Error; err != nil {
		t.Fatalf("update settings: %v", err)
	}

	iconPath := filepath.Join(t.TempDir(), "icon512.png")
	if err := os.WriteFile(iconPath, makeNoisy512PNG(t), 0o644); err != nil {
		t.Fatalf("write icon: %v", err)
	}
	p := store.Product{
		ID:        "prd_icon512",
		Slug:      "icon-512",
		Name:      "Icon 512",
		IconPath:  iconPath,
		Published: true,
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	g := gin.New()
	server.RegisterRoutes(g, db, cfg)

	// 1. CORS preflight OPTIONS /upload (200 reqs after warmup)
	{
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "https://api.example.com/upload", nil)
		req.Header.Set("Origin", "https://upload.example.com")
		g.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://upload.example.com" {
			t.Fatalf("cors preflight failed: %d acao=%q", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
		}
	}
	sqlCnt.Store(0)
	t0 := time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "https://api.example.com/upload", nil)
		req.Header.Set("Origin", "https://upload.example.com")
		g.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://upload.example.com" {
			t.Fatalf("cors iter %d failed: %d", i, w.Code)
		}
	}
	t.Logf("METRIC isAllowedUploadOrigin CORS OPTIONS x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, sqlCnt.Load(), float64(sqlCnt.Load())/200)

	// 2. 32-way concurrent cold stampede on /icon/products/prd_icon512 (512px PNG -> downscale to 256px)
	handlers.ConfigureDBReadCache(db, 0)
	handlers.ConfigureDBReadCache(db, 30*time.Second)
	sqlCnt.Store(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	t0 = time.Now()
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/products/prd_icon512", nil))
			if w.Code != http.StatusOK || w.Body.Len() == 0 {
				t.Errorf("icon stampede failed: status=%d len=%d", w.Code, w.Body.Len())
			}
		}()
	}
	close(start)
	wg.Wait()
	t.Logf("METRIC Stampede ProductIcon (512px PNG) 32-way cold: %v, sql=%d", time.Since(t0), sqlCnt.Load())
}
