package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func openSilentBenchDB(tb testing.TB) *gorm.DB {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench10wh.db")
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

// attachSQLCounter registers GORM callbacks to count all SQL statements executed on db.
func attachSQLCounter(db *gorm.DB) *atomic.Int64 {
	var count atomic.Int64
	inc := func(*gorm.DB) { count.Add(1) }
	_ = db.Callback().Query().Before("gorm:query").Register("bench:cnt_q", inc)
	_ = db.Callback().Create().Before("gorm:create").Register("bench:cnt_c", inc)
	_ = db.Callback().Update().Before("gorm:update").Register("bench:cnt_u", inc)
	_ = db.Callback().Delete().Before("gorm:delete").Register("bench:cnt_d", inc)
	_ = db.Callback().Row().Before("gorm:row").Register("bench:cnt_row", inc)
	_ = db.Callback().Raw().Before("gorm:raw").Register("bench:cnt_raw", inc)
	return &count
}

type hugeFixture struct {
	db              *gorm.DB
	cfg             *config.Config
	publicProduct   store.Product
	protectedProd   store.Product
	protectedCookie string
	legacyAppID     string
	iconPath        string
}

// seedHugeAccount creates 200 products, 20 variants/product (4,000 variants), and 50,000 releases.
func seedHugeAccount(tb testing.TB) hugeFixture {
	tb.Helper()
	db := openSilentBenchDB(tb)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	iconPath := filepath.Join(tb.TempDir(), "icon512.png")
	if err := os.WriteFile(iconPath, makePNGBytes(512, 512), 0o644); err != nil {
		tb.Fatalf("write 512px icon: %v", err)
	}

	const numProducts = 200
	const variantsPerProduct = 20
	const totalReleases = 50000
	// 50,000 releases / 4,000 variants = 12.5 releases/variant -> give first 2000 variants 13, rest 12.
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	products := make([]store.Product, numProducts)
	variants := make([]store.Variant, 0, numProducts*variantsPerProduct)
	platforms := []string{"macos", "ios", "android", "windows", "linux"}
	arches := []string{"arm64", "x64", "universal", "arm64"}

	legacyID := "app_huge_legacy"
	for i := 0; i < numProducts; i++ {
		p := store.Product{
			ID:        fmt.Sprintf("prd_huge_%03d", i),
			Slug:      fmt.Sprintf("huge-app-%03d", i),
			Name:      fmt.Sprintf("Huge App %03d", i),
			Published: true,
			IconPath:  iconPath,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Hour),
		}
		if i == 0 {
			p.LegacyAppID = &legacyID
		}
		if i == 1 {
			p.AccessMode = accessPassword
			p.AccessVersion = 1
			p.PasswordHash = "pbkdf2-sha256$1$c2FsdA$aGFzaA"
		}
		products[i] = p
		for j := 0; j < variantsPerProduct; j++ {
			plat := platforms[j%len(platforms)]
			v := store.Variant{
				ID:            fmt.Sprintf("var_huge_%03d_%02d", i, j),
				ProductID:     p.ID,
				Platform:      plat,
				Identifier:    fmt.Sprintf("com.huge.p%03d.v%02d", i, j),
				DisplayName:   fmt.Sprintf("%s-%d", plat, j),
				Arch:          arches[j%len(arches)],
				InstallerType: "dmg",
				Published:     true,
				SortOrder:     j,
				CreatedAt:     baseTime.Add(time.Duration(i*100+j) * time.Minute),
			}
			variants = append(variants, v)
		}
	}
	if err := db.CreateInBatches(products, 200).Error; err != nil {
		tb.Fatalf("seed products: %v", err)
	}
	if err := db.CreateInBatches(variants, 500).Error; err != nil {
		tb.Fatalf("seed variants: %v", err)
	}

	legacyApp := store.App{
		ID:        legacyID,
		Platform:  "ios",
		BundleID:  "com.huge.legacy",
		Name:      "Huge Legacy App",
		IconPath:  iconPath,
		Published: true,
		CreatedAt: baseTime,
	}
	if err := db.Create(&legacyApp).Error; err != nil {
		tb.Fatalf("seed legacy app: %v", err)
	}

	// Bulk insert 50,000 releases in a single transaction for fast setup.
	releases := make([]store.Release, 0, 1000)
	relIdx := 0
	if err := db.Transaction(func(tx *gorm.DB) error {
		for vi, v := range variants {
			n := totalReleases / len(variants)
			if vi < totalReleases%len(variants) {
				n++
			}
			for k := 0; k < n; k++ {
				relIdx++
				appID := ""
				if vi == 1 && k < 10 {
					appID = legacyID
				}
				releases = append(releases, store.Release{
					ID:          fmt.Sprintf("rel_h_%06d", relIdx),
					AppID:       appID,
					VariantID:   v.ID,
					Version:     fmt.Sprintf("1.%d.%d", k/10, k%10),
					Build:       int64(k + 1),
					Channel:     "stable",
					MinOS:       "14.0",
					SizeBytes:   1024 * 1024,
					SHA256:      "deadbeef",
					StoragePath: "uploads/huge/app.bin",
					FileExt:     ".dmg",
					MimeType:    "application/octet-stream",
					LANOnly:     false,
					CreatedAt:   baseTime.Add(time.Duration(relIdx) * time.Second),
				})
				if len(releases) == 1000 {
					if err := tx.CreateInBatches(releases, 500).Error; err != nil {
						return err
					}
					releases = releases[:0]
				}
			}
		}
		if len(releases) > 0 {
			return tx.CreateInBatches(releases, 500).Error
		}
		return nil
	}); err != nil {
		tb.Fatalf("seed releases: %v", err)
	}

	key, err := grantKey(db)
	if err != nil {
		tb.Fatalf("grantKey: %v", err)
	}
	tok := signGrant(key, accessGrant{
		ProductID: products[1].ID,
		Source:    "p",
		Version:   1,
		Expires:   time.Now().Add(time.Hour),
	})

	return hugeFixture{
		db:              db,
		cfg:             cfg,
		publicProduct:   products[199], // last product in table!
		protectedProd:   products[1],
		protectedCookie: accessCookiePref + products[1].ID + "=" + tok,
		legacyAppID:     legacyID,
		iconPath:        iconPath,
	}
}

func explainPlan(tb testing.TB, db *gorm.DB, query string, args ...any) string {
	tb.Helper()
	type planRow struct {
		ID     int
		Parent int
		Notuse int
		Detail string
	}
	var rows []planRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error; err != nil {
		tb.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	parts := make([]string, len(rows))
	for i, r := range rows {
		parts[i] = r.Detail
	}
	return strings.Join(parts, " | ")
}

func TestBaseline10WHReport(t *testing.T) {
	if os.Getenv("RUN_10WH_REPORT") == "" {
		t.Skip("set RUN_10WH_REPORT=1 to print 10WH measurement report")
	}
	gin.SetMode(gin.ReleaseMode)
	fx := seedHugeAccount(t)
	db, cfg := fx.db, fx.cfg
	sqlCnt := attachSQLCounter(db)

	// 1. EXPLAIN QUERY PLAN checks (current queries vs huge 50k releases table)
	var macVariants []store.Variant
	_ = db.Where("product_id = ? AND platform = ? AND published = ?", fx.publicProduct.ID, "macos", true).Find(&macVariants).Error
	vids := make([]string, len(macVariants))
	for i, v := range macVariants {
		vids[i] = v.ID
	}
	t.Logf("PLAN appcast old (4 variants, lan_only = 0): %s", explainPlan(t, db,
		"SELECT * FROM releases WHERE variant_id IN (?, ?, ?, ?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
		vids[0], vids[1], vids[2], vids[3], false))
	t.Logf("PLAN appcast new (4 variants, +lan_only = 0): %s", explainPlan(t, db,
		"SELECT * FROM releases WHERE variant_id IN (?, ?, ?, ?) AND (+lan_only = 0) ORDER BY build desc, created_at desc, id desc LIMIT 20",
		vids[0], vids[1], vids[2], vids[3]))
	t.Logf("PLAN appcast old (1 variant, lan_only = 0): %s", explainPlan(t, db,
		"SELECT * FROM releases WHERE variant_id IN (?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
		vids[0], false))
	t.Logf("PLAN appcast new (1 variant, +lan_only = 0): %s", explainPlan(t, db,
		"SELECT * FROM releases WHERE variant_id IN (?) AND (+lan_only = 0) ORDER BY build desc, created_at desc, id desc LIMIT 20",
		vids[0]))
	t.Logf("PLAN latest old (NOT lan_only): %s", explainPlan(t, db,
		"SELECT releases.* FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published AND variants.platform = ? AND NOT releases.lan_only ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
		fx.publicProduct.ID, "macos"))
	t.Logf("PLAN latest new (+lan_only = 0): %s", explainPlan(t, db,
		"SELECT releases.*, variants.arch AS variant_arch FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published AND variants.platform = ? AND (+releases.lan_only = 0) ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
		fx.publicProduct.ID, "macos"))
	t.Logf("PLAN findProductForKey First: %s", explainPlan(t, db,
		"SELECT * FROM products WHERE id = ? OR slug = ? ORDER BY products.id LIMIT 1",
		fx.publicProduct.Slug, fx.publicProduct.Slug))
	t.Logf("PLAN findProductForKey Take: %s", explainPlan(t, db,
		"SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1",
		fx.publicProduct.Slug, fx.publicProduct.Slug))

	// 2. grantKey: 100 calls after key already exists
	sqlCnt.Store(0)
	t0 := time.Now()
	for i := 0; i < 100; i++ {
		if _, err := grantKey(db); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("METRIC grantKey x100: %v, sql=%d (%.2f sql/req)", time.Since(t0), sqlCnt.Load(), float64(sqlCnt.Load())/100)

	// 3. SparkleAppcast cold (ttl=0) on 50k releases
	appcastHandler := SparkleAppcast(db, cfg)
	g := gin.New()
	g.GET("/sparkle/:productID/appcast.xml", appcastHandler)
	g.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	g.GET("/api/apps/:appID", AppDetailJSON(db, cfg))
	g.GET("/icon/products/:productID", ProductIcon(db))

	ConfigureDBReadCache(db, 0)
	sqlCnt.Store(0)
	t0 = time.Now()
	var appcastETag string
	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sparkle/"+fx.publicProduct.Slug+"/appcast.xml", nil)
		g.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("appcast status=%d", w.Code)
		}
		appcastETag = w.Header().Get("ETag")
	}
	t.Logf("METRIC SparkleAppcast cold (50k rels, ttl=0) x20: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/20, sqlCnt.Load(), float64(sqlCnt.Load())/20)

	// 4. SparkleAppcast 304 warm (ttl=30s) x200
	ConfigureDBReadCache(db, cacheTTL)
	{
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sparkle/"+fx.publicProduct.Slug+"/appcast.xml", nil))
		appcastETag = w.Header().Get("ETag")
	}
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sparkle/"+fx.publicProduct.Slug+"/appcast.xml", nil)
		req.Header.Set("If-None-Match", appcastETag)
		g.ServeHTTP(w, req)
		if w.Code != http.StatusNotModified {
			t.Fatalf("appcast 304 status=%d", w.Code)
		}
	}
	t.Logf("METRIC SparkleAppcast 304 warm (50k rels) x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, sqlCnt.Load(), float64(sqlCnt.Load())/200)

	// 5. ProductLatestRelease cold (ttl=0) x20 and warm (ttl=30s) x200
	ConfigureDBReadCache(db, 0)
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug+"/latest?platform=macos&build=5", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("latest status=%d", w.Code)
		}
	}
	t.Logf("METRIC ProductLatestRelease cold (50k rels, ttl=0) x20: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/20, sqlCnt.Load(), float64(sqlCnt.Load())/20)

	ConfigureDBReadCache(db, cacheTTL)
	{
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug+"/latest?platform=macos&build=5", nil))
	}
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/products/%s/latest?platform=macos&build=%d", fx.publicProduct.Slug, i%20), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("latest warm status=%d", w.Code)
		}
	}
	t.Logf("METRIC ProductLatestRelease warm (50k rels) x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, sqlCnt.Load(), float64(sqlCnt.Load())/200)

	// 6. AppDetailJSON warm x200
	{
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/apps/"+fx.legacyAppID, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("app detail status=%d body=%s", w.Code, w.Body.String())
		}
	}
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/apps/"+fx.legacyAppID, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("app detail warm status=%d", w.Code)
		}
	}
	t.Logf("METRIC AppDetailJSON warm x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, sqlCnt.Load(), float64(sqlCnt.Load())/200)

	// 7. Harsh Stampede: 64 concurrent cold requests to ProductDetailJSON
	ConfigureDBReadCache(db, 0)
	ConfigureDBReadCache(db, cacheTTL)
	sqlCnt.Store(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	t0 = time.Now()
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug, nil))
			if w.Code != http.StatusOK {
				t.Errorf("stampede product status=%d", w.Code)
			}
		}()
	}
	close(start)
	wg.Wait()
	t.Logf("METRIC Stampede ProductDetailJSON 64-way cold: %v, sql=%d", time.Since(t0), sqlCnt.Load())

	// 8. Harsh Mixed Traffic: 5% protected + 95% public (400 requests)
	// Warm public caches first
	for _, path := range []string{
		"/api/products/" + fx.publicProduct.Slug,
		"/sparkle/" + fx.publicProduct.Slug + "/appcast.xml",
		"/api/products/" + fx.publicProduct.Slug + "/latest?platform=macos&build=5",
		"/icon/products/" + fx.publicProduct.ID,
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("warm %s: %d", path, w.Code)
		}
	}
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 400; i++ {
		w := httptest.NewRecorder()
		if i%20 == 0 {
			req := httptest.NewRequest(http.MethodGet, "/api/products/"+fx.protectedProd.Slug, nil)
			req.Header.Set("Cookie", fx.protectedCookie)
			g.ServeHTTP(w, req)
		} else {
			switch i % 4 {
			case 0:
				g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug, nil))
			case 1:
				req := httptest.NewRequest(http.MethodGet, "/sparkle/"+fx.publicProduct.Slug+"/appcast.xml", nil)
				req.Header.Set("If-None-Match", appcastETag)
				g.ServeHTTP(w, req)
			case 2:
				g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug+"/latest?platform=macos&build=5", nil))
			case 3:
				g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/products/"+fx.publicProduct.ID, nil))
			}
		}
		if w.Code != http.StatusOK && w.Code != http.StatusNotModified {
			t.Fatalf("mixed req %d status=%d", i, w.Code)
		}
	}
	t.Logf("METRIC Mixed 5%% protected / 95%% public (400 reqs): %v, sql=%d (%.2f sql/req)",
		time.Since(t0), sqlCnt.Load(), float64(sqlCnt.Load())/400)

	// 9. Harsh Non-Catalog Write Storm: 100 public reads interleaved with 20 non-catalog writes
	// (ud_id_nonces, ios_devices, upload_sessions, detected_issues, resign_jobs)
	{
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug, nil))
	}
	sqlCnt.Store(0)
	t0 = time.Now()
	for i := 0; i < 100; i++ {
		if i%5 == 0 {
			nonce := store.UDIDNonce{
				Nonce:     fmt.Sprintf("nonce_storm_%d", i),
				VariantID: vids[0],
				ExpiresAt: time.Now().Add(time.Hour),
			}
			if err := db.Create(&nonce).Error; err != nil {
				t.Fatalf("create nonce: %v", err)
			}
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/"+fx.publicProduct.Slug, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("storm read %d status=%d", i, w.Code)
		}
	}
	// Subtract the 20 intentional nonce INSERTs to measure read SQL caused by cache wipes.
	readSQL := sqlCnt.Load() - 20
	t.Logf("METRIC Non-catalog write storm (100 public reads + 20 nonce writes): %v, read_sql=%d (total_sql=%d)",
		time.Since(t0), readSQL, sqlCnt.Load())

	// 10. Normal-scale comparison (2 products, 4 variants, 20 releases)
	smallDB := openSilentBenchDB(t)
	smallSQL := attachSQLCounter(smallDB)
	sp := store.Product{ID: "prd_sm", Slug: "small-app", Name: "Small App", Published: true}
	sv := store.Variant{ID: "var_sm_mac", ProductID: sp.ID, Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true}
	_ = smallDB.Create(&sp).Error
	_ = smallDB.Create(&sv).Error
	for k := 0; k < 20; k++ {
		_ = smallDB.Create(&store.Release{
			ID: fmt.Sprintf("rel_sm_%02d", k), VariantID: sv.ID, Version: fmt.Sprintf("1.0.%d", k),
			Build: int64(k + 1), Channel: "stable", FileExt: ".dmg", MimeType: "application/octet-stream",
			CreatedAt: time.Now().Add(time.Duration(k) * time.Minute),
		}).Error
	}
	sg := gin.New()
	sg.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(smallDB, cfg))
	sg.GET("/api/products/:productID/latest", ProductLatestRelease(smallDB, cfg))
	wWarm := httptest.NewRecorder()
	sg.ServeHTTP(wWarm, httptest.NewRequest(http.MethodGet, "/sparkle/small-app/appcast.xml", nil))
	smETag := wWarm.Header().Get("ETag")
	sg.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/products/small-app/latest?platform=macos&build=5", nil))

	smallSQL.Store(0)
	t0 = time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sparkle/small-app/appcast.xml", nil)
		req.Header.Set("If-None-Match", smETag)
		sg.ServeHTTP(w, req)
		if w.Code != http.StatusNotModified {
			t.Fatalf("small appcast 304: %d", w.Code)
		}
	}
	t.Logf("METRIC Normal-scale SparkleAppcast 304 x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, smallSQL.Load(), float64(smallSQL.Load())/200)

	smallSQL.Store(0)
	t0 = time.Now()
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		sg.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/small-app/latest?platform=macos&build=5", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("small latest: %d", w.Code)
		}
	}
	t.Logf("METRIC Normal-scale ProductLatestRelease warm x200: %v (avg %v), sql=%d (%.2f sql/req)",
		time.Since(t0), time.Since(t0)/200, smallSQL.Load(), float64(smallSQL.Load())/200)
}

func BenchmarkGrantKeyWarm(b *testing.B) {
	db := openSilentBenchDB(b)
	if _, err := grantKey(db); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := grantKey(db); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSparkleAppcast304Warm(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openSilentBenchDB(b)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	p := store.Product{ID: "prd_ba", Slug: "ba", Name: "Bench Appcast", Published: true}
	v := store.Variant{ID: "var_ba", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	for k := 0; k < 20; k++ {
		_ = db.Create(&store.Release{
			ID: fmt.Sprintf("rel_ba_%02d", k), VariantID: v.ID, Version: fmt.Sprintf("1.0.%d", k),
			Build: int64(k + 1), Channel: "stable", CreatedAt: time.Now().Add(time.Duration(k) * time.Minute),
		}).Error
	}
	g := gin.New()
	g.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	warm := httptest.NewRecorder()
	g.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/sparkle/ba/appcast.xml", nil))
	etag := warm.Header().Get("ETag")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sparkle/ba/appcast.xml", nil)
		req.Header.Set("If-None-Match", etag)
		g.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotModified {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkProductLatestReleaseWarm(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openSilentBenchDB(b)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	p := store.Product{ID: "prd_bl", Slug: "bl", Name: "Bench Latest", Published: true}
	v := store.Variant{ID: "var_bl", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	r := store.Release{ID: "rel_bl_1", VariantID: v.ID, Version: "1.0.0", Build: 10, Channel: "stable", CreatedAt: time.Now()}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	_ = db.Create(&r).Error

	g := gin.New()
	g.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/products/bl/latest?platform=macos&build=5", nil))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/products/bl/latest?platform=macos&build=5", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkAppDetailJSONWarm(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openSilentBenchDB(b)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	appID := "app_bd"
	a := store.App{ID: appID, Platform: "ios", BundleID: "com.example.bd", Name: "Bench App", Published: true}
	r := store.Release{ID: "rel_bd_1", AppID: appID, Version: "1.0.0", Build: 1, CreatedAt: time.Now()}
	_ = db.Create(&a).Error
	_ = db.Create(&r).Error

	g := gin.New()
	g.GET("/api/apps/:appID", AppDetailJSON(db, cfg))
	g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/apps/app_bd", nil))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/apps/app_bd", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}
