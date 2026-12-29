package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestGrantKeyCachesAndNeverWipesPublicCaches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	iconPath := filepath.Join(t.TempDir(), "icon.png")
	if err := os.WriteFile(iconPath, makePNGBytes(64, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	p := store.Product{ID: "prd_gk_pub", Slug: "gk-pub", Name: "Public", IconPath: iconPath, Published: true}
	v := store.Variant{ID: "var_gk_mac", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	r := store.Release{ID: "rel_gk_1", VariantID: v.ID, Version: "1.0.0", Build: 1, Channel: "stable", CreatedAt: time.Now()}
	for _, rec := range []any{&p, &v, &r} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	eng := gin.New()
	eng.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	eng.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	eng.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	eng.GET("/icon/products/:productID", ProductIcon(db))

	// Warm all public caches before grantKey has ever been created.
	for _, target := range []string{
		"/api/products/gk-pub",
		"/sparkle/gk-pub/appcast.xml",
		"/api/products/gk-pub/latest?platform=macos",
		"/icon/products/prd_gk_pub",
	} {
		w := httptest.NewRecorder()
		eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("warm %s: status=%d", target, w.Code)
		}
	}

	dc := cacheFor(db)
	dc.mu.RLock()
	genCatalogBefore := dc.domains[cacheDomainCatalog].gen
	genIconsBefore := dc.domains[cacheDomainIcons].gen
	genSettingsBefore := dc.domains[cacheDomainSettings].gen
	dc.mu.RUnlock()

	sqlCnt := attachSQLCounter(db)

	// First-ever call creates server_keys row, must NOT wipe public domains, and must cache itself.
	key1, err := grantKey(db)
	if err != nil || len(key1) != 32 {
		t.Fatalf("first grantKey: len=%d err=%v", len(key1), err)
	}

	dc.mu.RLock()
	if dc.domains[cacheDomainCatalog].gen != genCatalogBefore ||
		dc.domains[cacheDomainIcons].gen != genIconsBefore ||
		dc.domains[cacheDomainSettings].gen != genSettingsBefore {
		dc.mu.RUnlock()
		t.Fatalf("grantKey creation unexpectedly invalidated public cache domains")
	}
	dc.mu.RUnlock()

	// Next 100 calls must hit cache with 0 SQL.
	sqlCnt.Store(0)
	for i := 0; i < 100; i++ {
		k, err := grantKey(db)
		if err != nil || string(k) != string(key1) {
			t.Fatalf("grantKey iter %d mismatch: err=%v", i, err)
		}
	}
	if got := sqlCnt.Load(); got != 0 {
		t.Fatalf("expected 0 SQL on warm grantKey x100, got %d", got)
	}

	// Simulate cold process on warm DB: key already exists in DB -> read-first SELECT only (no INSERT),
	// 64 concurrent callers coalesce to 1 SELECT, then 0 SQL afterwards.
	ConfigureDBReadCache(db, 0)
	ConfigureDBReadCache(db, cacheTTL)
	sqlCnt.Store(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	keys := make([][]byte, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			k, err := grantKey(db)
			if err != nil {
				t.Errorf("concurrent grantKey %d: %v", idx, err)
				return
			}
			keys[idx] = k
		}(i)
	}
	close(start)
	wg.Wait()
	for i, k := range keys {
		if string(k) != string(key1) {
			t.Fatalf("concurrent grantKey %d returned different key", i)
		}
	}
	if got := sqlCnt.Load(); got != 1 {
		t.Fatalf("expected 1 SQL for 64 concurrent cold grantKey calls on existing key, got %d", got)
	}

	// Disabled cache (ttl=0) must bypass cache and read DB each call.
	ConfigureDBReadCache(db, 0)
	defer ConfigureDBReadCache(db, cacheTTL)
	sqlCnt.Store(0)
	if _, err := grantKey(db); err != nil {
		t.Fatal(err)
	}
	if _, err := grantKey(db); err != nil {
		t.Fatal(err)
	}
	if got := sqlCnt.Load(); got != 2 {
		t.Fatalf("expected 2 SQL with ttl=0, got %d", got)
	}
}

func TestCacheDomainScopedInvalidationWhitelist(t *testing.T) {
	db := openSilentBenchDB(t)

	seedAllDomains := func() {
		for _, k := range []string{
			"prod:k", "appcast:k", "latest:k", "app:k", "mmeta:k", "mxml:k",
			"aprod:k", "settings", "dom:k", "icon:p:k", "elig:k", "key:access-grant",
		} {
			_, gen, _ := cacheGet[string](db, k)
			cachePut(db, k, gen, "v")
		}
	}
	hasKey := func(k string) bool {
		_, _, ok := cacheGet[string](db, k)
		return ok
	}

	seedAllDomains()
	// Writes to non-catalog/operational tables MUST NOT invalidate any domain.
	now := time.Now()
	nonInvalidatingWrites := []any{
		&store.Event{Type: "click", VariantID: "v1", Ts: now},
		&store.UDIDNonce{Nonce: "n1", VariantID: "v1", ExpiresAt: now.Add(time.Hour)},
		&store.DeviceSession{TokenHash: "th1", DeviceID: "d1", ExpiresAt: now.Add(time.Hour)},
		&store.IOSDevice{ID: "dev1", UDID: "00008120-1111222233334444", DeviceName: "iPhone"},
		&store.DeviceAppBinding{ID: "b1", DeviceID: "dev1", UDID: "00008120-1111222233334444", VariantID: "v1"},
		&store.UploadSession{ID: "u1", Status: "uploading"},
		&store.UploadReceipt{VariantID: "v1", RequestKey: "rk1", ReleaseID: "r1"},
		&store.ResignJob{ID: "rj1", ReleaseID: "r1", VariantID: "v1", Status: "pending"},
		&store.DetectedIssue{ID: "di1", Fingerprint: "fp1", Status: "open"},
		&store.ObjectCleanup{ObjectKey: "k1", S3Endpoint: "https://s3.example.com", S3Bucket: "b"},
		&store.ProductWebhook{ProductID: "p1", Kind: "json", URL: "https://hook.example.com"},
		&store.AdminWebhook{ID: "default", Kind: "json", URL: "https://hook.example.com"},
		&store.SigningPolicy{VariantID: "v1", Identifier: "com.example.app"},
		&store.SigningSecret{Scope: "team", Name: "cert.p12", Ciphertext: []byte("enc")},
		&store.AuthToken{Token: "tok1", Label: "ci"},
	}
	for _, rec := range nonInvalidatingWrites {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("create %T: %v", rec, err)
		}
	}
	for _, k := range []string{"prod:k", "appcast:k", "latest:k", "app:k", "aprod:k", "settings", "dom:k", "icon:p:k", "elig:k", "key:access-grant"} {
		if !hasKey(k) {
			t.Fatalf("non-catalog write unexpectedly evicted key %q", k)
		}
	}

	// Mutating system_settings invalidates ONLY settings/dom, NOT icons/catalog/elig/admin/keys.
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("organization", "Org2").Error; err != nil {
		t.Fatal(err)
	}
	if hasKey("settings") || hasKey("dom:k") {
		t.Fatal("system_settings update did not invalidate settings domain")
	}
	for _, k := range []string{"prod:k", "appcast:k", "latest:k", "icon:p:k", "elig:k", "aprod:k", "key:access-grant"} {
		if !hasKey(k) {
			t.Fatalf("system_settings update unexpectedly evicted %q", k)
		}
	}

	// Mutating server_keys invalidates ONLY keys domain.
	seedAllDomains()
	if err := db.Create(&store.ServerKey{Name: "other-key", Value: []byte("abc")}).Error; err != nil {
		t.Fatal(err)
	}
	if hasKey("key:access-grant") {
		t.Fatal("server_keys write did not invalidate keys domain")
	}
	for _, k := range []string{"prod:k", "appcast:k", "latest:k", "icon:p:k", "settings", "elig:k", "aprod:k"} {
		if !hasKey(k) {
			t.Fatalf("server_keys write unexpectedly evicted %q", k)
		}
	}

	// Mutating access_tokens invalidates ONLY admin domain.
	seedAllDomains()
	if err := db.Create(&store.AccessToken{ID: "tok_1", Name: "t1", TokenHash: "hash1"}).Error; err != nil {
		t.Fatal(err)
	}
	if hasKey("aprod:k") {
		t.Fatal("access_tokens write did not invalidate admin domain")
	}
	for _, k := range []string{"prod:k", "icon:p:k", "settings", "elig:k", "key:access-grant"} {
		if !hasKey(k) {
			t.Fatalf("access_tokens write unexpectedly evicted %q", k)
		}
	}

	// Mutating releases invalidates catalog, admin, elig — NOT icons, settings, keys.
	seedAllDomains()
	if err := db.Create(&store.Release{ID: "rel_dom_1", VariantID: "v1", Version: "1.0", Build: 1}).Error; err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"prod:k", "appcast:k", "latest:k", "app:k", "aprod:k", "elig:k"} {
		if hasKey(k) {
			t.Fatalf("releases write did not invalidate %q", k)
		}
	}
	for _, k := range []string{"icon:p:k", "settings", "dom:k", "key:access-grant"} {
		if !hasKey(k) {
			t.Fatalf("releases write unexpectedly evicted %q", k)
		}
	}

	// Mutating products invalidates catalog, admin, icons, elig — NOT settings or keys.
	seedAllDomains()
	if err := db.Create(&store.Product{ID: "prd_dom_1", Slug: "dom-1", Name: "Dom1", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"prod:k", "aprod:k", "icon:p:k", "elig:k"} {
		if hasKey(k) {
			t.Fatalf("products write did not invalidate %q", k)
		}
	}
	for _, k := range []string{"settings", "dom:k", "key:access-grant"} {
		if !hasKey(k) {
			t.Fatalf("products write unexpectedly evicted %q", k)
		}
	}

	// Empty or unknown table name must fail safe by invalidating all domains.
	if got := invalidationMaskForTable(""); got != cacheDomainAllMask {
		t.Fatalf("empty table mask = %#x, want %#x", got, cacheDomainAllMask)
	}
	if got := invalidationMaskForTable("unknown_future_table"); got != cacheDomainAllMask {
		t.Fatalf("unknown table mask = %#x, want %#x", got, cacheDomainAllMask)
	}
}

func TestCachePerEntryTTLNoSharedCliff(t *testing.T) {
	db := openSilentBenchDB(t)
	ConfigureDBReadCache(db, 120*time.Millisecond)
	defer ConfigureDBReadCache(db, cacheTTL)

	_, gen, _ := cacheGet[string](db, "prod:a")
	cachePut(db, "prod:a", gen, "A")

	time.Sleep(70 * time.Millisecond)
	_, genB, _ := cacheGet[string](db, "prod:b")
	cachePut(db, "prod:b", genB, "B")

	time.Sleep(70 * time.Millisecond)
	// At ~140ms: A has expired (>120ms), B is ~70ms old and MUST still be cached.
	if _, _, ok := cacheGet[string](db, "prod:a"); ok {
		t.Fatal("entry A should have expired after per-entry TTL")
	}
	if val, _, ok := cacheGet[string](db, "prod:b"); !ok || val != "B" {
		t.Fatalf("entry B should still be cached (no shared cliff), got ok=%v val=%q", ok, val)
	}

	time.Sleep(70 * time.Millisecond)
	if _, _, ok := cacheGet[string](db, "prod:b"); ok {
		t.Fatal("entry B should have expired after its own TTL")
	}
}

func TestExplainQueryPlanNoLanOnlyIndexAndNoFindProductTempBTree(t *testing.T) {
	db := openSilentBenchDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var targetProd store.Product
	var targetVariantIDs []string
	for i := 0; i < 40; i++ {
		p := store.Product{ID: fmt.Sprintf("prd_qp_%02d", i), Slug: fmt.Sprintf("qp-%02d", i), Name: fmt.Sprintf("QP %d", i), Published: true}
		_ = db.Create(&p).Error
		if i == 39 {
			targetProd = p
		}
		for j := 0; j < 4; j++ {
			v := store.Variant{
				ID: fmt.Sprintf("var_qp_%02d_%d", i, j), ProductID: p.ID, Platform: "macos",
				Arch: []string{"arm64", "x64"}[j%2], Published: true, SortOrder: j,
			}
			_ = db.Create(&v).Error
			if i == 39 {
				targetVariantIDs = append(targetVariantIDs, v.ID)
			}
			rels := make([]store.Release, 25)
			for k := range rels {
				rels[k] = store.Release{
					ID: fmt.Sprintf("rel_qp_%02d_%d_%02d", i, j, k), VariantID: v.ID,
					Version: fmt.Sprintf("1.0.%d", k), Build: int64(k + 1), Channel: "stable",
					LANOnly: false, CreatedAt: base.Add(time.Duration(k) * time.Minute),
				}
			}
			_ = db.CreateInBatches(rels, 25).Error
		}
	}

	checkPlans := func(phase string) {
		t.Helper()
		// 1. SparkleAppcast multi-variant and single-variant queries must NOT touch idx_releases_lan_only.
		pMulti := explainPlan(t, db,
			"SELECT * FROM releases WHERE variant_id IN (?, ?, ?, ?) AND (+lan_only = 0) ORDER BY build desc, created_at desc, id desc LIMIT 20",
			targetVariantIDs[0], targetVariantIDs[1], targetVariantIDs[2], targetVariantIDs[3])
		if strings.Contains(pMulti, "idx_releases_lan_only") {
			t.Fatalf("%s: appcast multi-variant plan used idx_releases_lan_only: %s", phase, pMulti)
		}
		pSingle := explainPlan(t, db,
			"SELECT * FROM releases WHERE variant_id IN (?) AND (+lan_only = 0) ORDER BY build desc, created_at desc, id desc LIMIT 20",
			targetVariantIDs[0])
		if strings.Contains(pSingle, "idx_releases_lan_only") {
			t.Fatalf("%s: appcast single-variant plan used idx_releases_lan_only: %s", phase, pSingle)
		}
		if !strings.Contains(pSingle, "idx_releases_var_build_created") && !strings.Contains(pSingle, "idx_releases_variant_id") {
			t.Fatalf("%s: appcast single-variant did not index by variant_id: %s", phase, pSingle)
		}

		// 2. ProductLatestRelease JOIN query must NOT touch idx_releases_lan_only.
		pLatest := explainPlan(t, db,
			"SELECT releases.*, variants.arch AS variant_arch FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published AND variants.platform = ? AND (+releases.lan_only = 0) ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
			targetProd.ID, "macos")
		if strings.Contains(pLatest, "idx_releases_lan_only") {
			t.Fatalf("%s: latest release plan used idx_releases_lan_only: %s", phase, pLatest)
		}

		// 3. findProductForKey (.Take) must NOT use TEMP B-TREE.
		pFind := explainPlan(t, db,
			"SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1",
			targetProd.Slug, targetProd.Slug)
		if strings.Contains(pFind, "TEMP B-TREE") {
			t.Fatalf("%s: findProductForKey used TEMP B-TREE: %s", phase, pFind)
		}
	}

	checkPlans("before-ANALYZE")
	if err := db.Exec("ANALYZE").Error; err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	checkPlans("after-ANALYZE")
}

func TestSparkleAppcastCacheETag304AndInvalidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	p := store.Product{ID: "prd_ac", Slug: "ac-app", Name: "AC App", Published: true}
	v := store.Variant{ID: "var_ac", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	r1 := store.Release{ID: "rel_ac_1", VariantID: v.ID, Version: "1.0.0", Build: 1, Channel: "stable", CreatedAt: time.Now()}
	for _, rec := range []any{&p, &v, &r1} {
		_ = db.Create(rec).Error
	}

	eng := gin.New()
	eng.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	sqlCnt := attachSQLCounter(db)

	// Cold miss populates cache.
	w1 := httptest.NewRecorder()
	eng.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/sparkle/ac-app/appcast.xml", nil))
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), "rel_ac_1") {
		t.Fatalf("cold appcast: status=%d body=%s", w1.Code, w1.Body.String())
	}
	etag1 := w1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatal("missing ETag")
	}

	// Warm 304 must hit cache with 0 SQL queries.
	sqlCnt.Store(0)
	w304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/sparkle/ac-app/appcast.xml", nil)
	req304.Header.Set("If-None-Match", etag1)
	eng.ServeHTTP(w304, req304)
	if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
		t.Fatalf("warm 304: status=%d len=%d", w304.Code, w304.Body.Len())
	}
	if got := sqlCnt.Load(); got != 0 {
		t.Fatalf("warm appcast 304 ran %d SQL, want 0", got)
	}

	// Adding a new release invalidates catalog cache -> old ETag now yields 200 with new release & ETag.
	r2 := store.Release{ID: "rel_ac_2", VariantID: v.ID, Version: "1.1.0", Build: 2, Channel: "stable", CreatedAt: time.Now().Add(time.Minute)}
	if err := db.Create(&r2).Error; err != nil {
		t.Fatal(err)
	}
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/sparkle/ac-app/appcast.xml", nil)
	req2.Header.Set("If-None-Match", etag1)
	eng.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "rel_ac_2") || w2.Header().Get("ETag") == etag1 {
		t.Fatalf("post-release appcast did not refresh: status=%d etag=%s", w2.Code, w2.Header().Get("ETag"))
	}

	// Updating system_settings primary_domain immediately updates appcast URLs.
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("primary_domain", "https://cdn2.example.com").Error; err != nil {
		t.Fatal(err)
	}
	w3 := httptest.NewRecorder()
	eng.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/sparkle/ac-app/appcast.xml", nil))
	if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), "https://cdn2.example.com/d/rel_ac_2") {
		t.Fatalf("settings primary_domain change not reflected in appcast: status=%d body=%s", w3.Code, w3.Body.String())
	}
}

func TestProductLatestReleaseCacheArchAndDynamicUpdateAvailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	cfg.Server.LANCache.Origin = "https://lan.example.com"
	cfg.Server.LANCache.OfficeNetworks = []string{"203.0.113.10/32"}

	p := store.Product{ID: "prd_lat", Slug: "lat-app", Name: "Latest App", Published: true}
	v := store.Variant{ID: "var_lat", ProductID: p.ID, Platform: "macos", Arch: "arm64", Published: true}
	rPub := store.Release{ID: "rel_lat_10", VariantID: v.ID, Version: "1.10", Build: 10, Channel: "stable", LANOnly: false, CreatedAt: time.Now()}
	rLan := store.Release{ID: "rel_lat_11", VariantID: v.ID, Version: "1.11", Build: 11, Channel: "stable", LANOnly: true, CreatedAt: time.Now().Add(time.Minute)}
	for _, rec := range []any{&p, &v, &rPub, &rLan} {
		_ = db.Create(rec).Error
	}

	eng := gin.New()
	if err := eng.SetTrustedProxies([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	eng.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	sqlCnt := attachSQLCounter(db)

	fetch := func(target, forwarded string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", forwarded)
		eng.ServeHTTP(w, req)
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env.Data
	}

	// Cold external miss: must run at most 3 SQL (settings + findProductForKey + single JOIN; no 3rd variant query).
	sqlCnt.Store(0)
	code, d := fetch("/api/products/lat-app/latest?platform=macos&build=9", "198.51.100.2")
	if code != http.StatusOK || d["arch"] != "arm64" || d["version"] != "1.10" || d["update_available"] != true || d["download_url"] == nil {
		t.Fatalf("cold external latest: code=%d data=%v", code, d)
	}
	if got := sqlCnt.Load(); got > 3 {
		t.Fatalf("cold latest ran %d SQL, expected <= 3 (no redundant variant SELECT)", got)
	}

	// Warm external requests with varying ?build= params must all run 0 SQL and compute update_available dynamically.
	sqlCnt.Store(0)
	for _, tc := range []struct {
		query string
		want  any
	}{
		{"platform=macos", nil},
		{"platform=macos&build=9", true},
		{"platform=macos&build=10", false},
		{"platform=macos&build=99", false},
	} {
		code, d = fetch("/api/products/lat-app/latest?"+tc.query, "198.51.100.2")
		if code != http.StatusOK || d["arch"] != "arm64" || d["update_available"] != tc.want {
			t.Fatalf("query %q: code=%d arch=%v update_available=%v want=%v", tc.query, code, d["arch"], d["update_available"], tc.want)
		}
	}
	if got := sqlCnt.Load(); got != 0 {
		t.Fatalf("warm latest variants ran %d SQL, want 0", got)
	}

	// Office client sees lan_only release (build 11), no cross-contamination with external cache.
	code, d = fetch("/api/products/lat-app/latest?platform=macos&build=10", "203.0.113.10")
	if code != http.StatusOK || d["version"] != "1.11" || d["update_available"] != true {
		t.Fatalf("office latest: code=%d data=%v", code, d)
	}
}

func TestAppDetailJSONCacheAndReleaseSelection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	appID := "app_c1"
	a := store.App{ID: appID, Platform: "ios", BundleID: "com.example.c1", Name: "Legacy C1", Published: true}
	p := store.Product{ID: "prd_c1", Slug: "c1", Name: "Legacy C1", LegacyAppID: &appID, Published: true}
	r1 := store.Release{ID: "rel_c1_1", AppID: appID, Version: "1.0", Build: 1, CreatedAt: time.Now()}
	r2 := store.Release{ID: "rel_c1_2", AppID: appID, Version: "2.0", Build: 2, CreatedAt: time.Now().Add(time.Minute)}
	for _, rec := range []any{&a, &p, &r1, &r2} {
		_ = db.Create(rec).Error
	}

	eng := gin.New()
	eng.GET("/api/apps/:appID", AppDetailJSON(db, cfg))
	sqlCnt := attachSQLCounter(db)

	get := func(target string) (int, map[string]any) {
		w := httptest.NewRecorder()
		eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env.Data
	}

	code, d := get("/api/apps/app_c1")
	if code != http.StatusOK || !strings.Contains(d["urls"].(map[string]any)["download"].(string), "rel_c1_2") {
		t.Fatalf("cold app detail: code=%d data=%v", code, d)
	}

	// Warm requests for default, specific ?r=rel_c1_1, and unknown ?r=missing must all run 0 SQL.
	sqlCnt.Store(0)
	code, d = get("/api/apps/app_c1")
	if code != http.StatusOK || !strings.Contains(d["urls"].(map[string]any)["download"].(string), "rel_c1_2") {
		t.Fatalf("warm default app detail: %d %v", code, d)
	}
	code, d = get("/api/apps/app_c1?r=rel_c1_1")
	if code != http.StatusOK || !strings.Contains(d["urls"].(map[string]any)["download"].(string), "rel_c1_1") {
		t.Fatalf("warm selected ?r=rel_c1_1: %d %v", code, d)
	}
	code, d = get("/api/apps/app_c1?r=does-not-exist")
	if code != http.StatusOK || !strings.Contains(d["urls"].(map[string]any)["download"].(string), "rel_c1_2") {
		t.Fatalf("warm unknown ?r=: %d %v", code, d)
	}
	if got := sqlCnt.Load(); got != 0 {
		t.Fatalf("warm AppDetailJSON ran %d SQL, want 0", got)
	}

	// Locking the product invalidates cache and returns 403 immediately.
	if err := db.Model(&store.Product{}).Where("id = ?", p.ID).Update("access_mode", accessPassword).Error; err != nil {
		t.Fatal(err)
	}
	code, _ = get("/api/apps/app_c1")
	if code != http.StatusForbidden {
		t.Fatalf("locked legacy app after update: got %d, want 403", code)
	}
}

func TestSingleflightColdCoalescingAndProtectedProductIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	pub := store.Product{ID: "prd_sf_pub", Slug: "sf-pub", Name: "SF Pub", Published: true}
	priv := store.Product{ID: "prd_sf_priv", Slug: "sf-priv", Name: "SF Priv", Published: true, AccessMode: accessPassword, AccessVersion: 1}
	vPub := store.Variant{ID: "var_sf_pub", ProductID: pub.ID, Platform: "macos", Arch: "arm64", Published: true}
	vPriv := store.Variant{ID: "var_sf_priv", ProductID: priv.ID, Platform: "macos", Arch: "arm64", Published: true}
	rPub := store.Release{ID: "rel_sf_pub", VariantID: vPub.ID, Version: "1.0", Build: 10, Channel: "stable", CreatedAt: time.Now()}
	rPriv := store.Release{ID: "rel_sf_priv", VariantID: vPriv.ID, Version: "2.0", Build: 20, Channel: "stable", CreatedAt: time.Now()}
	for _, rec := range []any{&pub, &priv, &vPub, &vPriv, &rPub, &rPriv} {
		_ = db.Create(rec).Error
	}
	key, err := grantKey(db)
	if err != nil {
		t.Fatal(err)
	}
	validCookie := accessCookiePref + priv.ID + "=" + signGrant(key, accessGrant{
		ProductID: priv.ID, Source: "p", Version: 1, Expires: time.Now().Add(time.Hour),
	})

	eng := gin.New()
	eng.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	eng.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	eng.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	sqlCnt := attachSQLCounter(db)

	// 64 concurrent cold requests to ProductDetailJSON coalesce to 1 load (<= 6 SQL).
	ConfigureDBReadCache(db, 0)
	ConfigureDBReadCache(db, cacheTTL)
	sqlCnt.Store(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/sf-pub", nil))
			if w.Code != http.StatusOK {
				t.Errorf("sf product detail status=%d", w.Code)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := sqlCnt.Load(); got > 6 {
		t.Fatalf("64-way cold ProductDetailJSON ran %d SQL, expected <= 6 (coalesced)", got)
	}

	// 64 concurrent cold requests to SparkleAppcast coalesce to 1 load (<= 5 SQL).
	ConfigureDBReadCache(db, 0)
	ConfigureDBReadCache(db, cacheTTL)
	sqlCnt.Store(0)
	start = make(chan struct{})
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sparkle/sf-pub/appcast.xml", nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "rel_sf_pub") {
				t.Errorf("sf appcast status=%d", w.Code)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := sqlCnt.Load(); got > 5 {
		t.Fatalf("64-way cold SparkleAppcast ran %d SQL, expected <= 5 (coalesced)", got)
	}

	// 32 concurrent requests to a protected product: 16 authorized + 16 unauthorized -> zero cross-visitor leakage.
	start = make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		authorized := i%2 == 0
		go func(auth bool) {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/products/sf-priv", nil)
			if auth {
				req.Header.Set("Cookie", validCookie)
			}
			eng.ServeHTTP(w, req)
			if auth {
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "?a=") {
					t.Errorf("authorized protected request failed: status=%d body=%s", w.Code, w.Body.String())
				}
			} else {
				if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "ACCESS_REQUIRED") {
					t.Errorf("unauthorized protected request leaked: status=%d body=%s", w.Code, w.Body.String())
				}
			}
		}(authorized)
	}
	close(start)
	wg.Wait()
}

func TestMixedProtectedAndPublicTrafficZeroCacheWipes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openSilentBenchDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	iconPath := filepath.Join(t.TempDir(), "icon.png")
	if err := os.WriteFile(iconPath, makePNGBytes(64, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	pub := store.Product{ID: "prd_mix_pub", Slug: "mix-pub", Name: "Mix Pub", IconPath: iconPath, Published: true}
	priv := store.Product{ID: "prd_mix_priv", Slug: "mix-priv", Name: "Mix Priv", Published: true, AccessMode: accessPassword, AccessVersion: 1}
	vPub := store.Variant{ID: "var_mix_pub", ProductID: pub.ID, Platform: "macos", Arch: "arm64", Published: true}
	vPriv := store.Variant{ID: "var_mix_priv", ProductID: priv.ID, Platform: "macos", Arch: "arm64", Published: true}
	rPub := store.Release{ID: "rel_mix_pub", VariantID: vPub.ID, Version: "1.0", Build: 1, Channel: "stable", CreatedAt: time.Now()}
	rPriv := store.Release{ID: "rel_mix_priv", VariantID: vPriv.ID, Version: "1.0", Build: 1, Channel: "stable", CreatedAt: time.Now()}
	for _, rec := range []any{&pub, &priv, &vPub, &vPriv, &rPub, &rPriv} {
		_ = db.Create(rec).Error
	}
	key, err := grantKey(db)
	if err != nil {
		t.Fatal(err)
	}
	privCookie := accessCookiePref + priv.ID + "=" + signGrant(key, accessGrant{
		ProductID: priv.ID, Source: "p", Version: 1, Expires: time.Now().Add(time.Hour),
	})

	eng := gin.New()
	eng.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	eng.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	eng.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	eng.GET("/icon/products/:productID", ProductIcon(db))

	// Warm all public caches + grantKey.
	var appcastETag string
	for _, path := range []string{
		"/api/products/mix-pub",
		"/sparkle/mix-pub/appcast.xml",
		"/api/products/mix-pub/latest?platform=macos&build=1",
		"/icon/products/prd_mix_pub",
	} {
		w := httptest.NewRecorder()
		eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("warm %s: %d", path, w.Code)
		}
		if strings.HasPrefix(path, "/sparkle/") {
			appcastETag = w.Header().Get("ETag")
		}
	}

	dc := cacheFor(db)
	dc.mu.RLock()
	genCat := dc.domains[cacheDomainCatalog].gen
	genIcons := dc.domains[cacheDomainIcons].gen
	genSettings := dc.domains[cacheDomainSettings].gen
	dc.mu.RUnlock()

	sqlCnt := attachSQLCounter(db)
	var publicSQL int64
	for i := 0; i < 400; i++ {
		if i%20 == 0 {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/products/mix-priv", nil)
			req.Header.Set("Cookie", privCookie)
			eng.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("protected req %d failed: %d", i, w.Code)
			}
			continue
		}
		before := sqlCnt.Load()
		w := httptest.NewRecorder()
		switch i % 4 {
		case 0:
			eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/mix-pub", nil))
		case 1:
			req := httptest.NewRequest(http.MethodGet, "/sparkle/mix-pub/appcast.xml", nil)
			req.Header.Set("If-None-Match", appcastETag)
			eng.ServeHTTP(w, req)
		case 2:
			eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/products/mix-pub/latest?platform=macos&build=1", nil))
		case 3:
			eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/icon/products/prd_mix_pub", nil))
		}
		publicSQL += sqlCnt.Load() - before
		if w.Code != http.StatusOK && w.Code != http.StatusNotModified {
			t.Fatalf("public req %d failed: %d", i, w.Code)
		}
	}

	dc.mu.RLock()
	if dc.domains[cacheDomainCatalog].gen != genCat ||
		dc.domains[cacheDomainIcons].gen != genIcons ||
		dc.domains[cacheDomainSettings].gen != genSettings {
		dc.mu.RUnlock()
		t.Fatal("5% protected traffic wiped public cache domains")
	}
	dc.mu.RUnlock()
	if publicSQL != 0 {
		t.Fatalf("expected 0 SQL across 380 public requests during mixed traffic, got %d", publicSQL)
	}
}

func TestSingleflightGenerationSeparatesPreAndPostWriteFlights(t *testing.T) {
	db := openSilentBenchDB(t)
	p := store.Product{ID: "prd_lin", Slug: "lin", Name: "V1", Published: true}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}

	const key = "prod:lin"
	_, genBefore, _ := cacheGet[string](db, key)

	started := make(chan struct{})
	release := make(chan struct{})
	var preResult string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		val, _ := cacheDo(db, key, genBefore, func() (string, error) {
			close(started)
			<-release
			cachePut(db, key, genBefore, "stale-V1")
			return "stale-V1", nil
		})
		preResult = val
	}()

	<-started
	// Commit a DB write while the pre-write flight is still in progress.
	if err := db.Model(&store.Product{}).Where("id = ?", p.ID).Update("name", "V2").Error; err != nil {
		t.Fatal(err)
	}

	// Post-write caller obtains a higher generation and MUST NOT join the pre-write flight.
	_, genAfter, _ := cacheGet[string](db, key)
	if genAfter == genBefore {
		t.Fatal("expected product update to advance catalog generation")
	}
	postResult, err := cacheDo(db, key, genAfter, func() (string, error) {
		cachePut(db, key, genAfter, "fresh-V2")
		return "fresh-V2", nil
	})
	if err != nil || postResult != "fresh-V2" {
		t.Fatalf("post-write caller got %q (err=%v), want fresh-V2", postResult, err)
	}

	close(release)
	wg.Wait()
	if preResult != "stale-V1" {
		t.Fatalf("pre-write caller got %q", preResult)
	}
	// Stale cachePut from pre-write flight must NOT overwrite fresh-V2.
	if got, _, ok := cacheGet[string](db, key); !ok || got != "fresh-V2" {
		t.Fatalf("cache corrupted after pre-write flight finished: ok=%v got=%q", ok, got)
	}
}
