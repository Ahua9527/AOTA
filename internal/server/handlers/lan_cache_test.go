package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestSharedLANCacheDownloadKeepsAuthorizationAndFallsBackToS3(t *testing.T) {
	db := openProductsAPITestDB(t)
	data := []byte("signed IPA")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	p := store.Product{ID: "prd_cache", Name: "App", Slug: "app", Published: true, AccessMode: accessPassword, AccessVersion: 1}
	v := store.Variant{ID: "var_cache", ProductID: p.ID, Published: true, Platform: "ios", Identifier: "com.example.app"}
	r := store.Release{ID: "rel_cache", VariantID: v.ID, FileExt: ".ipa", StoragePath: "s3://" + v.ID + "/signed.ipa", SHA256: digest, SizeBytes: int64(len(data))}
	for _, item := range []any{&p, &v, &r} {
		if err := db.Create(item).Error; err != nil {
			t.Fatal(err)
		}
	}
	settings := map[string]any{"s3_endpoint": "https://s3.example", "s3_bucket": "releases", "s3_access_key": "test", "s3_secret_key": "test"}
	if err := db.Model(&store.SystemSettings{}).Where("id = 'default'").Updates(settings).Error; err != nil {
		t.Fatal(err)
	}
	grantSecret, err := grantKey(db)
	if err != nil {
		t.Fatal(err)
	}
	grant := signGrant(grantSecret, accessGrant{ProductID: p.ID, Source: "p", Version: 1, Expires: time.Now().Add(time.Hour)})
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://aota.example"
	cfg.Server.PrivateS3 = true
	cfg.Server.LANCache = config.LANCache{
		Origin: "https://cache.example", OfficeNetworks: []string{"192.0.2.10/32", "198.51.100.20/32"},
		Key: make([]byte, 32),
	}
	g := gin.New()
	if err := g.SetTrustedProxies([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	g.GET("/d/:releaseID", Download(db, cfg))
	g.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	g.GET(lancache.FeedPath, RequireLANCache(cfg), LANCacheReleases(db))
	request := func(target, ip, forwarded, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, cfg.GetPrimaryDomain()+target, nil)
		req.RemoteAddr = ip + ":1234"
		req.Header.Set("X-Forwarded-For", forwarded)
		req.Header.Set("Authorization", auth)
		req.Header.Set("User-Agent", "iPhone")
		resp := httptest.NewRecorder()
		g.ServeHTTP(resp, req)
		return resp
	}
	const download = "/d/rel_cache"
	if resp := request(download+"?lan=probe", "127.0.0.1", "198.51.100.20", ""); resp.Code != http.StatusForbidden {
		t.Fatalf("probe without a grant returned %d", resp.Code)
	}
	if resp := request(withGrantParam(download+"?lan=probe", grant), "203.0.113.15", "198.51.100.20", ""); resp.Code != http.StatusNoContent {
		t.Fatalf("untrusted forwarded IP returned %d", resp.Code)
	}
	if resp := request(lancache.FeedPath, "127.0.0.1", "", ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated release list returned %d", resp.Code)
	}
	if resp := request(lancache.FeedPath, "127.0.0.1", "", "Bearer "+lancache.FeedToken(cfg.Server.LANCache.Key)); resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), digest) || !strings.Contains(resp.Body.String(), "X-Amz-Signature") {
		t.Fatalf("release list didn't contain the signed package: HTTP %d", resp.Code)
	}

	var candidate struct {
		Data struct {
			URL    string `json:"url"`
			Ticket string `json:"ticket"`
		} `json:"data"`
	}
	for _, ip := range []string{"192.0.2.10", "198.51.100.20"} {
		resp := request(withGrantParam(download+"?lan=probe", grant), "127.0.0.1", ip, "")
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &candidate) != nil || !strings.HasPrefix(candidate.Data.URL, cfg.Server.LANCache.Origin+"/files/"+digest) {
			t.Fatalf("office %s didn't receive the shared cache address: HTTP %d", ip, resp.Code)
		}
	}
	dir := t.TempDir()
	cache := lancache.Handler(dir, cfg.GetPrimaryDomain(), cfg.Server.LANCache.Key)
	probe := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodHead, candidate.Data.URL, nil)
		req.Header.Set("Origin", cfg.GetPrimaryDomain())
		resp := httptest.NewRecorder()
		cache.ServeHTTP(resp, req)
		return resp
	}
	if resp := probe(); resp.Code != http.StatusNotFound {
		t.Fatalf("a cache miss returned %d", resp.Code)
	}
	if err := os.WriteFile(filepath.Join(dir, digest), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if resp := probe(); resp.Code != http.StatusOK || resp.Header().Get("X-AOTA-SHA256") != digest || resp.Header().Get("Access-Control-Allow-Origin") != cfg.GetPrimaryDomain() || resp.Body.Len() != 0 {
		t.Fatalf("unexpected cache probe: HTTP %d", resp.Code)
	}
	manifest := request(withGrantParam("/ios/rel_cache/manifest.plist?lan="+candidate.Data.Ticket, grant), "127.0.0.1", "198.51.100.20", "")
	if manifest.Code != http.StatusOK || !strings.Contains(manifest.Body.String(), download+"?lan="+candidate.Data.Ticket+"&amp;a=") {
		t.Fatalf("manifest did not pass the download choice and grant: HTTP %d", manifest.Code)
	}
	lanDownload := withGrantParam(download+"?lan="+candidate.Data.Ticket, grant)
	if resp := request(lanDownload, "127.0.0.1", "198.51.100.20", ""); resp.Code != http.StatusFound || resp.Header().Get("Location") != candidate.Data.URL {
		t.Fatalf("authorized iOS download missed the cache: HTTP %d", resp.Code)
	}
	get := httptest.NewRequest(http.MethodGet, candidate.Data.URL, nil)
	get.Header.Set("Range", "bytes=0-5")
	partial := httptest.NewRecorder()
	cache.ServeHTTP(partial, get)
	if partial.Code != http.StatusPartialContent || partial.Body.String() != "signed" {
		t.Fatalf("unexpected cached range: HTTP %d", partial.Code)
	}
	if err := db.Model(&r).Updates(map[string]any{"sha256": strings.Repeat("a", 64), "storage_path": "s3://" + v.ID + "/resigned.ipa"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{withGrantParam(download, grant), lanDownload} {
		resp := request(target, "127.0.0.1", "198.51.100.20", "")
		location, err := url.Parse(resp.Header().Get("Location"))
		if resp.Code != http.StatusFound || err != nil || location.Host != "s3.example" || location.Path != "/releases/var_cache/resigned.ipa" || location.Query().Get("X-Amz-Signature") == "" {
			t.Fatalf("public fallback or stale ticket did not use the latest S3 object: HTTP %d", resp.Code)
		}
	}
}

func TestLANCacheReleasesPresignCacheIsolationAndEviction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("cached-ipa")))
	p := store.Product{ID: "prd_lc_cache", Name: "CacheApp", Slug: "cache-app", Published: true}
	v := store.Variant{ID: "var_lc_cache", ProductID: p.ID, Published: true, Platform: "ios", Identifier: "com.example.cache"}
	r := store.Release{ID: "rel_lc_cache", VariantID: v.ID, FileExt: ".ipa", StoragePath: "s3://uploads/var_lc_cache/v1.ipa", SHA256: digest, SizeBytes: 1234}
	for _, item := range []any{&p, &v, &r} {
		if err := db.Create(item).Error; err != nil {
			t.Fatal(err)
		}
	}
	updateSettings := func(ep, bucket, ak, sk string) {
		t.Helper()
		if err := db.Model(&store.SystemSettings{}).Where("id = 'default'").Updates(map[string]any{
			"storage_type": "s3", "s3_endpoint": ep, "s3_bucket": bucket, "s3_access_key": ak, "s3_secret_key": sk,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	updateSettings("https://s3-a.example", "releases-a", "ak-1", "sk-1")

	g := gin.New()
	g.GET(lancache.FeedPath, LANCacheReleases(db))
	fetchURL := func() string {
		t.Helper()
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, lancache.FeedPath, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("LANCacheReleases status = %d", rr.Code)
		}
		var out struct {
			Data struct {
				Files []lancache.File `json:"files"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || len(out.Data.Files) != 1 {
			t.Fatalf("unexpected feed body: %s (err=%v)", rr.Body.String(), err)
		}
		return out.Data.Files[0].URL
	}

	u1 := fetchURL()
	u2 := fetchURL()
	if u1 == "" || u1 != u2 {
		t.Fatalf("expected identical cached presigned URL on repeat call: u1=%q u2=%q", u1, u2)
	}
	parsed1, err := url.Parse(u1)
	if err != nil {
		t.Fatal(err)
	}

	// Rotating S3SecretKey must immediately miss and produce a distinct signature.
	updateSettings("https://s3-a.example", "releases-a", "ak-1", "sk-2")
	uSecret := fetchURL()
	parsedSecret, err := url.Parse(uSecret)
	if err != nil || uSecret == u1 || parsedSecret.Query().Get("X-Amz-Signature") == parsed1.Query().Get("X-Amz-Signature") {
		t.Fatalf("S3SecretKey rotation must invalidate cached presigned URL: u1=%q uSecret=%q", u1, uSecret)
	}

	// Rotating S3AccessKey must immediately miss and embed the new access key.
	updateSettings("https://s3-a.example", "releases-a", "ak-2", "sk-2")
	uAccess := fetchURL()
	parsedAccess, err := url.Parse(uAccess)
	if err != nil || uAccess == uSecret || !strings.HasPrefix(parsedAccess.Query().Get("X-Amz-Credential"), "ak-2/") {
		t.Fatalf("S3AccessKey rotation must invalidate cached presigned URL: %q", uAccess)
	}

	// Switching S3Bucket alone (same endpoint & creds) must immediately miss.
	updateSettings("https://s3-a.example", "releases-b", "ak-2", "sk-2")
	uBucket := fetchURL()
	parsedBucket, err := url.Parse(uBucket)
	if err != nil || parsedBucket.Host != "s3-a.example" || !strings.HasPrefix(parsedBucket.Path, "/releases-b/") {
		t.Fatalf("S3Bucket switch must invalidate cached presigned URL: got %q", uBucket)
	}

	// Switching S3Endpoint alone (same bucket & creds) must immediately miss.
	updateSettings("https://s3-b.example", "releases-b", "ak-2", "sk-2")
	uEndpoint := fetchURL()
	parsedEndpoint, err := url.Parse(uEndpoint)
	if err != nil || parsedEndpoint.Host != "s3-b.example" || !strings.HasPrefix(parsedEndpoint.Path, "/releases-b/") {
		t.Fatalf("S3Endpoint switch must invalidate cached presigned URL: got %q", uEndpoint)
	}

	// Changing a release's storage_path (e.g. after re-signing) must immediately miss.
	if err := db.Model(&r).Update("storage_path", "s3://uploads/var_lc_cache/v2.ipa").Error; err != nil {
		t.Fatal(err)
	}
	uPath := fetchURL()
	if !strings.Contains(uPath, "/v2.ipa") {
		t.Fatalf("expected presigned URL for v2.ipa, got %q", uPath)
	}

	// Verify expired cache entry misses and re-signs cleanly.
	lanPresignCache.mu.Lock()
	for k, e := range lanPresignCache.entries {
		if k.storagePath == "s3://uploads/var_lc_cache/v2.ipa" {
			e.url = "https://stale.invalid/expired"
			e.expiresAt = time.Now().Add(-time.Second)
			lanPresignCache.entries[k] = e
		}
	}
	lanPresignCache.mu.Unlock()
	if uRefreshed := fetchURL(); uRefreshed == "https://stale.invalid/expired" || !strings.Contains(uRefreshed, "/v2.ipa") {
		t.Fatalf("expired cache entry was not refreshed: got %q", uRefreshed)
	}

	// Verify production 4,096-entry cap stays strictly bounded when inserting >4,096 keys,
	// and evicts expired entries before live entries.
	bounded := newLANPresignURLCache(lanCachePresignCacheMax)
	now := time.Now()
	expiredBatch := make([]lanPresignStoreItem, 2000)
	for i := range expiredBatch {
		expiredBatch[i] = lanPresignStoreItem{storagePath: fmt.Sprintf("s3://expired/%05d", i), url: fmt.Sprintf("https://u/exp/%d", i)}
	}
	bounded.putBatch("ck1", expiredBatch, now.Add(-time.Minute), now)

	for batch := 0; batch < 12; batch++ {
		items := make([]lanPresignStoreItem, 500)
		for i := range items {
			idx := batch*500 + i
			items[i] = lanPresignStoreItem{storagePath: fmt.Sprintf("s3://live/%05d", idx), url: fmt.Sprintf("https://u/live/%d", idx)}
		}
		bounded.putBatch("ck1", items, now.Add(lanCachePresignCacheTTL), now)
		if len(bounded.entries) > lanCachePresignCacheMax {
			t.Fatalf("batch %d: cache size %d exceeded max %d", batch, len(bounded.entries), lanCachePresignCacheMax)
		}
	}
	for k := range bounded.entries {
		if strings.HasPrefix(k.storagePath, "s3://expired/") {
			t.Fatalf("expired entry %q should have been evicted once cache hit cap", k.storagePath)
		}
	}
}

func BenchmarkLANCacheReleases500(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openBenchDB(b)
	p := store.Product{ID: "prd_lan", Slug: "lan-app", Name: "LAN App", Published: true}
	v := store.Variant{ID: "var_lan", ProductID: p.ID, Platform: "ios", Identifier: "com.example.lan", Published: true}
	if err := db.Create(&p).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Create(&v).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Model(&store.SystemSettings{}).Where("id = 'default'").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   "https://s3.example.com",
		"s3_bucket":     "releases",
		"s3_access_key": "ak-bench",
		"s3_secret_key": "sk-bench",
	}).Error; err != nil {
		b.Fatal(err)
	}
	base := time.Now().Add(-6000 * time.Minute)
	rels := make([]store.Release, 6000)
	for i := range rels {
		h := sha256.Sum256([]byte(fmt.Sprintf("rel-%d", i)))
		rels[i] = store.Release{
			ID:          fmt.Sprintf("rel_lc_%05d", i),
			VariantID:   v.ID,
			Version:     fmt.Sprintf("1.0.%d", i),
			Build:       int64(i + 1),
			SizeBytes:   10 << 20,
			SHA256:      fmt.Sprintf("%x", h),
			StoragePath: fmt.Sprintf("s3://uploads/prd_lan/var_lan/rel_lc_%05d/app.ipa", i),
			FileExt:     ".ipa",
			CreatedAt:   base.Add(time.Duration(i) * time.Minute),
		}
	}
	if err := db.CreateInBatches(rels, 500).Error; err != nil {
		b.Fatal(err)
	}

	r := gin.New()
	r.GET(lancache.FeedPath, LANCacheReleases(db))

	// Warm DB read cache and presigned URL cache once (steady-state polling).
	rr0 := httptest.NewRecorder()
	r.ServeHTTP(rr0, httptest.NewRequest(http.MethodGet, lancache.FeedPath+"?limit=500", nil))
	if rr0.Code != http.StatusOK {
		b.Fatalf("warmup status = %d", rr0.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, lancache.FeedPath+"?limit=500", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("status = %d", rr.Code)
		}
	}
}
