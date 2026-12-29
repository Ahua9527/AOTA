package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

// sqlCounterLogger records every SQL statement issued through GORM.
type sqlCounterLogger struct {
	mu      sync.Mutex
	enabled bool
	reads   int
	writes  int
	queries []string
}

func (l *sqlCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCounterLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.enabled {
		return
	}
	sql, _ := fc()
	trimmed := strings.TrimSpace(sql)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH") {
		l.reads++
	} else {
		l.writes++
	}
	l.queries = append(l.queries, trimmed)
}

func (l *sqlCounterLogger) reset(enable bool) {
	l.mu.Lock()
	l.enabled = enable
	l.reads = 0
	l.writes = 0
	l.queries = l.queries[:0]
	l.mu.Unlock()
}

func (l *sqlCounterLogger) snapshot() (reads, writes int, queries []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := append([]string(nil), l.queries...)
	return l.reads, l.writes, cp
}

func open10WHBenchDB(tb testing.TB, counter *sqlCounterLogger) *gorm.DB {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench10wh.db")
	db, err := store.OpenDB(path)
	if err != nil {
		tb.Fatalf("open bench db: %v", err)
	}
	db.Logger = logger.Discard
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("auto migrate: %v", err)
	}
	if counter != nil {
		db.Logger = counter
	}
	return db
}

func makeNoisyPNG10WH(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*37 + y*17) ^ (x >> 1)),
				G: uint8((x*13 + y*53) ^ (y >> 1)),
				B: uint8((x*29 + y*41) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func seedPrivateS3Fixture(tb testing.TB, db *gorm.DB, extraReleases int) (*config.Config, store.Product, store.Variant, store.Release, string) {
	tb.Helper()
	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":   "s3",
		"primary_domain": "https://aota.example.com",
		"s3_endpoint":    "https://account-id.r2.cloudflarestorage.com",
		"s3_bucket":      "aota-releases",
		"s3_access_key":  "AKIAIOSFODNN7EXAMPLE",
		"s3_secret_key":  "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}).Error

	p := store.Product{ID: "prd_s3dl01", Slug: "islate-canary", Name: "iSlate Canary", Published: true}
	v := store.Variant{ID: "var_s3dl01", ProductID: p.ID, Platform: "ios", Arch: "arm64", Identifier: "com.example.islate", Published: true}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("payload-bytes")))
	targetRel := store.Release{
		ID: "rel_s3dl_target", VariantID: v.ID, Version: "1.2.3", Build: 99,
		StoragePath: "s3://uploads/prd_s3dl01/var_s3dl01/rel_s3dl_target/app.ipa",
		FileExt:     ".ipa", SHA256: digest, SizeBytes: 42 << 20, CreatedAt: time.Now(),
	}
	for _, rec := range []any{&p, &v, &targetRel} {
		if err := db.Create(rec).Error; err != nil {
			tb.Fatalf("seed %T: %v", rec, err)
		}
	}
	if extraReleases > 0 {
		batch := make([]store.Release, 0, 1000)
		base := time.Now().Add(-time.Duration(extraReleases) * time.Second)
		for i := 0; i < extraReleases; i++ {
			batch = append(batch, store.Release{
				ID:          fmt.Sprintf("rel_bulk_%06d", i),
				VariantID:   v.ID,
				Version:     "1.0.0",
				Build:       int64(i + 1),
				StoragePath: fmt.Sprintf("s3://uploads/prd_s3dl01/var_s3dl01/rel_bulk_%06d/app.ipa", i),
				FileExt:     ".ipa",
				SHA256:      digest,
				SizeBytes:   10 << 20,
				CreatedAt:   base.Add(time.Duration(i) * time.Second),
			})
			if len(batch) == 1000 {
				if err := db.Create(&batch).Error; err != nil {
					tb.Fatalf("seed bulk releases: %v", err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if err := db.Create(&batch).Error; err != nil {
				tb.Fatalf("seed bulk releases tail: %v", err)
			}
		}
	}

	sid := "ses_bench_download_01"
	dev := store.IOSDevice{ID: "dev_s3dl01", UDID: "00008140-0011223344556677", DeviceName: "Bench iPhone"}
	nonce := store.UDIDNonce{
		Nonce: "nonce_s3dl01", VariantID: v.ID, ReleaseID: targetRel.ID,
		DeviceID: dev.ID, SessionID: sid, Used: true,
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}
	_ = db.Create(&dev).Error
	_ = db.Create(&nonce).Error

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://aota.example.com"
	cfg.Server.PrivateS3 = true
	cfg.Server.LANCache = config.LANCache{
		Origin:         "https://cache.example.com",
		OfficeNetworks: []string{"192.0.2.0/24"},
		Key:            make([]byte, 32),
	}
	return cfg, p, v, targetRel, sid
}

func seedUDIDHarshFixture(tb testing.TB, db *gorm.DB, numDevices, profileUDIDs int) (*config.Config, store.Product, store.Variant, store.Release, string, string) {
	tb.Helper()
	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"primary_domain": "https://aota.example.com",
		"organization":   "Bench Org",
	}).Error

	p := store.Product{ID: "prd_udid_harsh", Slug: "udid-harsh", Name: "UDID Harsh", Published: true}
	v := store.Variant{ID: "var_udid_harsh", ProductID: p.ID, Platform: "ios", Identifier: "com.example.udid", Published: true}
	rel := store.Release{ID: "rel_udid_harsh", VariantID: v.ID, Version: "2.0.0", Build: 10, StoragePath: "s3://x/app.ipa", FileExt: ".ipa"}
	for _, rec := range []any{&p, &v, &rel} {
		if err := db.Create(rec).Error; err != nil {
			tb.Fatalf("seed %T: %v", rec, err)
		}
	}

	devices := make([]store.IOSDevice, 0, 500)
	now := time.Now()
	targetDevID := ""
	targetUDID := ""
	udidList := make([]string, 0, profileUDIDs)
	for i := 0; i < numDevices; i++ {
		id := fmt.Sprintf("dev_h_%05d", i)
		udid := fmt.Sprintf("00008140-%016X", i+1)
		if i == numDevices/2 {
			targetDevID = id
			targetUDID = udid
		}
		if len(udidList) < profileUDIDs-1 && i != numDevices/2 {
			udidList = append(udidList, udid)
		}
		devices = append(devices, store.IOSDevice{
			ID: id, UDID: udid, DeviceName: fmt.Sprintf("Phone %d", i),
			Model: "iPhone16,2", OSVersion: "18.2", CreatedAt: now, AppleRegistered: true,
		})
		if len(devices) == 500 {
			if err := db.Create(&devices).Error; err != nil {
				tb.Fatalf("seed devices: %v", err)
			}
			devices = devices[:0]
		}
	}
	if len(devices) > 0 {
		if err := db.Create(&devices).Error; err != nil {
			tb.Fatalf("seed devices tail: %v", err)
		}
	}
	udidList = append(udidList, targetUDID)
	udidsJSON, _ := json.Marshal(udidList)
	pp := store.ProvisioningProfile{
		ID:                 "pp_udid_harsh",
		ReleaseID:          rel.ID,
		BundleID:           "com.example.udid",
		ProfileType:        "ad-hoc",
		ExpirationDate:     now.Add(180 * 24 * time.Hour),
		ProvisionedDevices: string(udidsJSON),
	}
	if err := db.Create(&pp).Error; err != nil {
		tb.Fatalf("seed profile: %v", err)
	}

	cookieToken := strings.Repeat("b", 64)
	sess := store.DeviceSession{
		TokenHash: deviceTokenHash(cookieToken),
		DeviceID:  targetDevID,
		CreatedAt: now,
		ExpiresAt: now.Add(deviceRegistrationTTL),
	}
	if err := db.Create(&sess).Error; err != nil {
		tb.Fatalf("seed session: %v", err)
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://aota.example.com"
	return cfg, p, v, rel, cookieToken, targetUDID
}

// ---------- Benchmarks ----------

func BenchmarkPresignS3DownloadAWSSDK(b *testing.B) {
	settings := store.SystemSettings{
		S3Endpoint:  "https://account-id.r2.cloudflarestorage.com",
		S3Bucket:    "aota-releases",
		S3AccessKey: "AKIAIOSFODNN7EXAMPLE",
		S3SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	key := "uploads/prd_s3dl01/var_s3dl01/rel_s3dl_target/app.ipa"
	disp := safeContentDisposition("iSlate-Canary-1.2.3(99)-iOS-arm64.ipa")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cl := s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
		u, err := cl.PresignDownload(ctx, key, disp, s3DownloadTTL)
		if err != nil || u == "" {
			b.Fatalf("presign failed: %v", err)
		}
	}
}

func BenchmarkPresignS3DownloadPureGo(b *testing.B) {
	settings := store.SystemSettings{
		S3Endpoint:  "https://account-id.r2.cloudflarestorage.com",
		S3Bucket:    "aota-releases",
		S3AccessKey: "AKIAIOSFODNN7EXAMPLE",
		S3SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	key := "uploads/prd_s3dl01/var_s3dl01/rel_s3dl_target/app.ipa"
	disp := safeContentDisposition("iSlate-Canary-1.2.3(99)-iOS-arm64.ipa")
	fixedNow := time.Date(2026, 5, 15, 12, 34, 56, 0, time.UTC)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		u, ok := presignS3GetURL(settings, key, disp, s3DownloadTTL, fixedNow)
		if !ok || u == "" {
			b.Fatalf("presignS3GetURL failed")
		}
	}
}

func BenchmarkDownloadPrivateS3Plain(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, _ := seedPrivateS3Fixture(b, db, 0)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	// Warm caches
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	if w.Code != http.StatusFound {
		b.Fatalf("warmup status=%d body=%s", w.Code, w.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		if rr.Code != http.StatusFound {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkDownloadPrivateS3WithSID(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, sid := seedPrivateS3Fixture(b, db, 0)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?sid="+sid, nil))
	if w.Code != http.StatusFound {
		b.Fatalf("warmup status=%d", w.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?sid="+sid, nil))
		if rr.Code != http.StatusFound {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkDownloadPrivateS3ColdServerless(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, _ := seedPrivateS3Fixture(b, db, 0)
	ConfigureDBReadCache(db, 0)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		if rr.Code != http.StatusFound {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkDownloadPrivateS3Huge50k(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, _ := seedPrivateS3Fixture(b, db, 50000)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	if w.Code != http.StatusFound {
		b.Fatalf("warmup status=%d", w.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		if rr.Code != http.StatusFound {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkDownloadPrivateS3Huge50kParallel12(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, _ := seedPrivateS3Fixture(b, db, 50000)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	if w.Code != http.StatusFound {
		b.Fatalf("warmup status=%d", w.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
			if rr.Code != http.StatusFound {
				b.Fatalf("status=%d", rr.Code)
			}
		}
	})
}

func BenchmarkDownloadLANProbeParallel12(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, _, rel, sid := seedPrivateS3Fixture(b, db, 50000)

	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	req0 := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?lan=probe&sid="+sid, nil)
	req0.RemoteAddr = "192.0.2.42:1234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req0)
	if w.Code != http.StatusOK {
		b.Fatalf("warmup probe status=%d body=%s", w.Code, w.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?lan=probe&sid="+sid, nil)
			req.RemoteAddr = "192.0.2.42:1234"
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				b.Fatalf("status=%d", rr.Code)
			}
		}
	})
}

func BenchmarkIOSManifestWithSID(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	p := store.Product{ID: "prd_msid", Slug: "man-sid", Name: "Manifest SID", Published: true}
	v := store.Variant{ID: "var_msid", ProductID: p.ID, Platform: "ios", Identifier: "com.bench.sid", Published: true}
	rel := store.Release{ID: "rel_msid", VariantID: v.ID, Version: "2.3.4", Build: 42, StoragePath: "uploads/a/b/c/app.ipa"}
	dev := store.IOSDevice{ID: "dev_msid", UDID: "00008140-MANSID0001", DeviceName: "Bench iPhone"}
	nonce := store.UDIDNonce{
		Nonce: "nonce_msid", VariantID: v.ID, ReleaseID: rel.ID,
		DeviceID: dev.ID, SessionID: "ses_manifest_01", Used: true,
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	_ = db.Create(&rel).Error
	_ = db.Create(&dev).Error
	_ = db.Create(&nonce).Error

	r := gin.New()
	r.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))

	// Warm cache
	req0 := httptest.NewRequest(http.MethodGet, "/ios/rel_msid/manifest.plist?sid=ses_manifest_01", nil)
	req0.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, req0)
	if w0.Code != http.StatusOK {
		b.Fatalf("warmup status=%d", w0.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ios/rel_msid/manifest.plist?sid=ses_manifest_01", nil)
		req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkIOSManifestLockedWithSID(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	p := store.Product{ID: "prd_mlock", Slug: "man-lock", Name: "Manifest Locked", Published: true, AccessMode: accessPassword, AccessVersion: 3}
	v := store.Variant{ID: "var_mlock", ProductID: p.ID, Platform: "ios", Identifier: "com.bench.lock", Published: true}
	rel := store.Release{ID: "rel_mlock", VariantID: v.ID, Version: "2.3.4", Build: 42, StoragePath: "uploads/a/b/c/app.ipa"}
	dev := store.IOSDevice{ID: "dev_mlock", UDID: "00008140-MANLOCK001", DeviceName: "Bench Locked iPhone"}
	nonce := store.UDIDNonce{
		Nonce: "nonce_mlock", VariantID: v.ID, ReleaseID: rel.ID,
		DeviceID: dev.ID, SessionID: "ses_locked_01", Used: true,
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	_ = db.Create(&rel).Error
	_ = db.Create(&dev).Error
	_ = db.Create(&nonce).Error

	key, err := grantKey(db)
	if err != nil {
		b.Fatal(err)
	}
	grant := signGrant(key, accessGrant{ProductID: p.ID, Source: "p", Version: 3, Expires: time.Now().Add(time.Hour)})

	r := gin.New()
	r.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	target := withGrantParam("/ios/rel_mlock/manifest.plist", grant) + "&sid=ses_locked_01"

	req0 := httptest.NewRequest(http.MethodGet, target, nil)
	req0.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, req0)
	if w0.Code != http.StatusOK {
		b.Fatalf("warmup status=%d body=%s", w0.Code, w0.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkIOSManifestLockedPlain(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	p := store.Product{ID: "prd_mlockp", Slug: "man-lock-p", Name: "Manifest Locked Plain", Published: true, AccessMode: accessPassword, AccessVersion: 3}
	v := store.Variant{ID: "var_mlockp", ProductID: p.ID, Platform: "ios", Identifier: "com.bench.lockp", Published: true}
	rel := store.Release{ID: "rel_mlockp", VariantID: v.ID, Version: "2.3.4", Build: 42, StoragePath: "uploads/a/b/c/app.ipa"}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	_ = db.Create(&rel).Error

	key, err := grantKey(db)
	if err != nil {
		b.Fatal(err)
	}
	grant := signGrant(key, accessGrant{ProductID: p.ID, Source: "p", Version: 3, Expires: time.Now().Add(time.Hour)})

	r := gin.New()
	r.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	target := withGrantParam("/ios/rel_mlockp/manifest.plist", grant)

	req0 := httptest.NewRequest(http.MethodGet, target, nil)
	req0.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, req0)
	if w0.Code != http.StatusOK {
		b.Fatalf("warmup status=%d body=%s", w0.Code, w0.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("User-Agent", "appstored/1.0 iOS/18.0 Darwin/24.0.0")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkProductIconLegacy1024ColdMiss(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	dir := b.TempDir()
	iconPath := filepath.Join(dir, "icon.png")
	large := makeNoisyPNG10WH(1024, 1024)
	if err := os.WriteFile(iconPath, large, 0o644); err != nil {
		b.Fatal(err)
	}
	p := store.Product{ID: "prd_icon1024", Slug: "icon-1024", Name: "Icon 1024", IconPath: iconPath, Published: true}
	if err := db.Create(&p).Error; err != nil {
		b.Fatal(err)
	}

	r := gin.New()
	r.GET("/icon/products/:productID", ProductIcon(db))

	// Simulate 1st cold read (after our optimization, this atomically writes back 256px PNG!)
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/icon/products/prd_icon1024", nil))
	if w0.Code != http.StatusOK {
		b.Fatalf("first cold read status=%d", w0.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		cacheFor(db).invalidate()
		b.StartTimer()
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/prd_icon1024", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkProductIcon404Miss(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	r := gin.New()
	r.GET("/icon/products/:productID", ProductIcon(db))

	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/icon/products/prd_nonexistent", nil))
	if w0.Code != http.StatusNotFound {
		b.Fatalf("expected 404, got %d", w0.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/prd_nonexistent", nil))
		if rr.Code != http.StatusNotFound {
			b.Fatalf("expected 404, got %d", rr.Code)
		}
	}
}

func BenchmarkUDIDStatus5000Devices1000Profile(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	_, _, v, rel, cookieToken, _ := seedUDIDHarshFixture(b, db, 5000, 1000)

	r := gin.New()
	r.GET("/udid/status", UDIDStatus(db))
	target := "/udid/status?variant=" + v.ID + "&release=" + rel.ID

	// Warm eligibility cache
	req0 := httptest.NewRequest(http.MethodGet, target, nil)
	req0.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, req0)
	if w0.Code != http.StatusOK || !strings.Contains(w0.Body.String(), `"eligibility":"eligible"`) {
		b.Fatalf("warmup status=%d body=%s", w0.Code, w0.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkUDIDCallback5000Devices(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := open10WHBenchDB(b, nil)
	cfg, _, v, rel, _, targetUDID := seedUDIDHarshFixture(b, db, 5000, 1000)

	r := gin.New()
	r.POST("/udid/callback", UDIDCallback(db, cfg))

	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		n := seq.Add(1)
		nonce := fmt.Sprintf("bench_nonce_%08d", n)
		now := time.Now()
		_ = db.Create(&store.UDIDNonce{
			Nonce: nonce, VariantID: v.ID, ReleaseID: rel.ID,
			SessionID: "ses_cb_bench01", CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
		}).Error
		body := `<plist><dict><key>UDID</key><string>` + targetUDID + `</string><key>PRODUCT</key><string>iPhone16,2</string><key>VERSION</key><string>18.2</string><key>CHALLENGE</key><string>` + nonce + `</string></dict></plist>`
		b.StartTimer()

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+nonce, strings.NewReader(body))
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusMovedPermanently {
			b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
}

// ---------- SQL Query Count Report ----------

func TestSQLCounts10WH(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)

	t.Run("DownloadPrivateS3", func(t *testing.T) {
		counter := &sqlCounterLogger{}
		db := open10WHBenchDB(t, counter)
		cfg, _, _, rel, sid := seedPrivateS3Fixture(t, db, 0)
		r := gin.New()
		r.GET("/d/:releaseID", Download(db, cfg))

		// Warm request
		w0 := httptest.NewRecorder()
		r.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		if w0.Code != http.StatusFound {
			t.Fatalf("warmup status=%d", w0.Code)
		}

		counter.reset(true)
		w1 := httptest.NewRecorder()
		r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		reads, writes, qs := counter.snapshot()
		t.Logf("Download PrivateS3 plain (warm): reads=%d writes=%d total=%d", reads, writes, reads+writes)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}

		counter.reset(true)
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?sid="+sid, nil))
		reads, writes, _ = counter.snapshot()
		t.Logf("Download PrivateS3 ?sid= (warm): reads=%d writes=%d total=%d", reads, writes, reads+writes)

		counter.reset(true)
		reqProbe := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?lan=probe&sid="+sid, nil)
		reqProbe.RemoteAddr = "192.0.2.42:1234"
		wProbe := httptest.NewRecorder()
		r.ServeHTTP(wProbe, reqProbe)
		reads, writes, _ = counter.snapshot()
		t.Logf("Download PrivateS3 ?lan=probe&sid= (warm): reads=%d writes=%d total=%d", reads, writes, reads+writes)

		// Cold / Serverless (TTL=0)
		ConfigureDBReadCache(db, 0)
		counter.reset(true)
		wCold := httptest.NewRecorder()
		r.ServeHTTP(wCold, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
		reads, writes, qs = counter.snapshot()
		t.Logf("Download PrivateS3 plain (cold/serverless): reads=%d writes=%d total=%d", reads, writes, reads+writes)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}
	})

	t.Run("IOSManifest", func(t *testing.T) {
		counter := &sqlCounterLogger{}
		db := open10WHBenchDB(t, counter)
		cfg := config.Default()
		cfg.Server.PrimaryDomain = "https://dl.example.com"

		p := store.Product{ID: "prd_ml", Slug: "man-l", Name: "Locked App", Published: true, AccessMode: accessPassword, AccessVersion: 1}
		v := store.Variant{ID: "var_ml", ProductID: p.ID, Platform: "ios", Identifier: "com.bench.locked", Published: true}
		rel := store.Release{ID: "rel_ml", VariantID: v.ID, Version: "1.0.0", Build: 1, StoragePath: "uploads/a/app.ipa"}
		_ = db.Create(&p).Error
		_ = db.Create(&v).Error
		_ = db.Create(&rel).Error
		key, _ := grantKey(db)
		grant := signGrant(key, accessGrant{ProductID: p.ID, Source: "p", Version: 1, Expires: time.Now().Add(time.Hour)})

		r := gin.New()
		r.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
		target := withGrantParam("/ios/rel_ml/manifest.plist", grant) + "&sid=ses_man_cnt01"

		// Warm
		req0 := httptest.NewRequest(http.MethodGet, target, nil)
		req0.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
		r.ServeHTTP(httptest.NewRecorder(), req0)

		counter.reset(true)
		req1 := httptest.NewRequest(http.MethodGet, target, nil)
		req1.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
		r.ServeHTTP(httptest.NewRecorder(), req1)
		reads, writes, qs := counter.snapshot()
		t.Logf("IOSManifest locked+?sid= (warm): reads=%d writes=%d total=%d", reads, writes, reads+writes)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}

		// Cold / Serverless
		ConfigureDBReadCache(db, 0)
		counter.reset(true)
		req2 := httptest.NewRequest(http.MethodGet, withGrantParam("/ios/rel_ml/manifest.plist", grant), nil)
		req2.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
		r.ServeHTTP(httptest.NewRecorder(), req2)
		reads, writes, qs = counter.snapshot()
		t.Logf("IOSManifest locked plain (cold/serverless): reads=%d writes=%d total=%d", reads, writes, reads+writes)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}
	})

	t.Run("ProductIcon404", func(t *testing.T) {
		counter := &sqlCounterLogger{}
		db := open10WHBenchDB(t, counter)
		r := gin.New()
		r.GET("/icon/products/:productID", ProductIcon(db))

		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/icon/products/prd_missing", nil))
		counter.reset(true)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/icon/products/prd_missing", nil))
		reads, writes, _ := counter.snapshot()
		t.Logf("ProductIcon 404 (2nd req): reads=%d writes=%d total=%d", reads, writes, reads+writes)
	})

	t.Run("UDIDFlows", func(t *testing.T) {
		counter := &sqlCounterLogger{}
		db := open10WHBenchDB(t, counter)
		cfg, _, v, rel, cookieToken, targetUDID := seedUDIDHarshFixture(t, db, 5000, 1000)

		r := gin.New()
		r.GET("/udid/status", UDIDStatus(db))
		r.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
		r.POST("/udid/callback", UDIDCallback(db, cfg))
		r.GET("/products/:productID", ConsumeUDIDClaim(db), func(c *gin.Context) { c.Status(http.StatusOK) })

		// 1. UDIDStatus (warm elig cache)
		reqSt0 := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+v.ID+"&release="+rel.ID, nil)
		reqSt0.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
		r.ServeHTTP(httptest.NewRecorder(), reqSt0)

		counter.reset(true)
		reqSt1 := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+v.ID+"&release="+rel.ID, nil)
		reqSt1.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
		r.ServeHTTP(httptest.NewRecorder(), reqSt1)
		reads, writes, qs := counter.snapshot()
		t.Logf("UDIDStatus (5000 devs, warm elig): reads=%d writes=%d total=%d", reads, writes, reads+writes)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}

		// 2. UDIDProfile
		// Warm settings cache first
		_, _ = getCachedSettings(db)
		counter.reset(true)
		wProf := httptest.NewRecorder()
		r.ServeHTTP(wProf, httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant="+v.ID+"&release="+rel.ID+"&name=QA-Phone&sid=ses_udid_cnt01", nil))
		reads, writes, qs = counter.snapshot()
		t.Logf("UDIDProfile: reads=%d writes=%d total=%d (status=%d)", reads, writes, reads+writes, wProf.Code)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}

		// Extract nonce from profile
		var createdNonce store.UDIDNonce
		counter.reset(false)
		_ = db.Where("session_id = ?", "ses_udid_cnt01").Take(&createdNonce).Error

		// 3. UDIDCallback (new device -> device.pending; set Serverless=true to avoid async notifyPendingDevice leaking into subsequent sub-steps, then count only handler SQL by disabling notify or using separate DB)
		_, _ = getCachedSettings(db)
		cbBodyNew := `<plist><dict><key>UDID</key><string>00008140-FFFFFFFF99999999</string><key>PRODUCT</key><string>iPhone17,1</string><key>VERSION</key><string>18.2</string><key>CHALLENGE</key><string>` + createdNonce.Nonce + `</string></dict></plist>`
		counter.reset(true)
		wCB := httptest.NewRecorder()
		r.ServeHTTP(wCB, httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+createdNonce.Nonce, strings.NewReader(cbBodyNew)))
		reads, writes, qs = counter.snapshot()
		t.Logf("UDIDCallback (new device): reads=%d writes=%d total=%d (status=%d)", reads, writes, reads+writes, wCB.Code)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}
		// Let any async notifyPendingDevice goroutine finish before measuring ConsumeUDIDClaim
		time.Sleep(30 * time.Millisecond)

		// 4. ConsumeUDIDClaim
		loc := wCB.Header().Get("Location")
		idx := strings.Index(loc, "/products/")
		claimURI := loc[idx:]
		counter.reset(true)
		wClaim := httptest.NewRecorder()
		r.ServeHTTP(wClaim, httptest.NewRequest(http.MethodGet, claimURI, nil))
		reads, writes, qs = counter.snapshot()
		t.Logf("ConsumeUDIDClaim: reads=%d writes=%d total=%d (status=%d)", reads, writes, reads+writes, wClaim.Code)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}

		// 5. UDIDCallback (existing registered device among 5000)
		counter.reset(false)
		nonce2 := "nonce_existing_dev_01"
		_ = db.Create(&store.UDIDNonce{
			Nonce: nonce2, VariantID: v.ID, ReleaseID: rel.ID,
			SessionID: "ses_udid_cnt02", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(10 * time.Minute),
		}).Error
		_, _ = getCachedSettings(db)
		cbBodyExist := `<plist><dict><key>UDID</key><string>` + targetUDID + `</string><key>PRODUCT</key><string>iPhone16,2</string><key>VERSION</key><string>18.2</string><key>CHALLENGE</key><string>` + nonce2 + `</string></dict></plist>`
		counter.reset(true)
		wCB2 := httptest.NewRecorder()
		r.ServeHTTP(wCB2, httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+nonce2, strings.NewReader(cbBodyExist)))
		reads, writes, qs = counter.snapshot()
		t.Logf("UDIDCallback (existing device): reads=%d writes=%d total=%d (status=%d)", reads, writes, reads+writes, wCB2.Code)
		for _, q := range qs {
			t.Logf("  SQL: %s", q)
		}
	})
}

// ---------- Strict Parity & Regression Tests ----------

func TestPresignS3GetURLByteForByteParity(t *testing.T) {
	cases := []struct {
		name        string
		endpoint    string
		bucket      string
		accessKey   string
		secretKey   string
		region      string
		key         string
		disposition string
		ttl         time.Duration
	}{
		{
			name:        "cloudflare_r2_standard",
			endpoint:    "https://account123.r2.cloudflarestorage.com",
			bucket:      "aota-releases",
			accessKey:   "AKIAIOSFODNN7EXAMPLE",
			secretKey:   "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			region:      "",
			key:         "uploads/prd_1/var_1/rel_1/app.ipa",
			disposition: safeContentDisposition("iSlate-Canary-1.2.3(99)-iOS-arm64.ipa"),
			ttl:         15 * time.Minute,
		},
		{
			name:        "aws_s3_regional_no_disposition",
			endpoint:    "https://s3.us-east-1.amazonaws.com",
			bucket:      "my.dotted-bucket_01",
			accessKey:   "AKIA1234567890ABCDEF",
			secretKey:   "secret+key/with=chars~1234567890",
			region:      "us-east-1",
			key:         "releases/2026/app.dmg",
			disposition: "",
			ttl:         time.Hour,
		},
		{
			name:        "minio_custom_port_http",
			endpoint:    "http://127.0.0.1:9000",
			bucket:      "builds",
			accessKey:   "minioadmin",
			secretKey:   "minioadmin123",
			region:      "ap-southeast-1",
			key:         "dir with spaces/file (1)+v2@beta~ok,test!.ipa",
			disposition: `attachment; filename="App (Beta) + 1.0_test~v2.ipa"`,
			ttl:         5 * time.Minute,
		},
		{
			name:        "https_explicit_default_port_443",
			endpoint:    "https://s3.example.com:443",
			bucket:      "releases",
			accessKey:   "ak/with+special=chars",
			secretKey:   "sk/with+special=chars",
			region:      "eu-central-1",
			key:         "var_1/signed.ipa",
			disposition: safeContentDisposition("Demo App 2.0(42).ipa"),
			ttl:         15 * time.Minute,
		},
		{
			name:        "http_explicit_default_port_80",
			endpoint:    "http://minio.local:80",
			bucket:      "releases",
			accessKey:   "ak_http80",
			secretKey:   "sk_http80",
			region:      "auto",
			key:         "var_1/app.apk",
			disposition: safeContentDisposition("Demo-1.0.apk"),
			ttl:         10 * time.Minute,
		},
		{
			name:        "endpoint_path_prefix_no_trailing_slash",
			endpoint:    "https://storage.example.com/s3/gateway",
			bucket:      "ota-bin",
			accessKey:   "ak_prefix",
			secretKey:   "sk_prefix",
			region:      "us-west-2",
			key:         "nested/path/file's*name:v1.zip",
			disposition: `attachment; filename="file's_name.zip"`,
			ttl:         30 * time.Minute,
		},
		{
			name:        "endpoint_path_prefix_with_trailing_slash",
			endpoint:    "https://storage.example.com/s3/gateway/",
			bucket:      "ota-bin",
			accessKey:   "ak_prefix2",
			secretKey:   "sk_prefix2",
			region:      "us-west-2",
			key:         "uploads/unicode-测试-🚀/app.ipa",
			disposition: safeContentDisposition("app-测试.ipa"),
			ttl:         15 * time.Minute,
		},
		{
			name:        "key_with_leading_slash_and_custom_https_port",
			endpoint:    "https://minio.example.com:9443/prefix",
			bucket:      "ota-releases",
			accessKey:   "ak_port",
			secretKey:   "sk_port",
			region:      "auto",
			key:         "/leading/slash/app.exe",
			disposition: safeContentDisposition("Installer-1.0.0.exe"),
			ttl:         60 * time.Second,
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AOTA_S3_REGION", tc.region)
			sigV4KeyCache.Store(nil)

			// 1. Compare byte-for-byte against real s3client.Client.PresignDownload
			//    using the exact X-Amz-Date timestamp emitted by the SDK.
			sdkClient := s3client.NewClient(tc.endpoint, tc.bucket, tc.accessKey, tc.secretKey)
			wantURL, err := sdkClient.PresignDownload(ctx, tc.key, tc.disposition, tc.ttl)
			if err != nil {
				t.Fatalf("SDK PresignDownload failed: %v", err)
			}
			parsedWant, err := url.Parse(wantURL)
			if err != nil {
				t.Fatalf("parse SDK URL: %v", err)
			}
			amzDate := parsedWant.Query().Get("X-Amz-Date")
			signedAt, err := time.Parse("20060102T150405Z", amzDate)
			if err != nil {
				t.Fatalf("parse X-Amz-Date %q: %v", amzDate, err)
			}

			settings := store.SystemSettings{
				S3Endpoint:  tc.endpoint,
				S3Bucket:    tc.bucket,
				S3AccessKey: tc.accessKey,
				S3SecretKey: tc.secretKey,
			}
			gotURL, ok := presignS3GetURL(settings, tc.key, tc.disposition, tc.ttl, signedAt)
			if !ok {
				t.Fatalf("presignS3GetURL returned ok=false")
			}
			if gotURL != wantURL {
				t.Fatalf("presigned URL mismatch:\n got: %s\nwant: %s", gotURL, wantURL)
			}

			// 2. Also verify at a fixed deterministic clock against aws-sdk-go-v2 v4.Signer directly.
			fixedTime := time.Date(2026, 7, 19, 8, 9, 10, 0, time.UTC)
			gotFixed, ok := presignS3GetURL(settings, tc.key, tc.disposition, tc.ttl, fixedTime)
			if !ok {
				t.Fatalf("presignS3GetURL(fixedTime) returned ok=false")
			}
			// Re-sign the same base URL (without X-Amz-* params) via AWS SDK v4.Signer at fixedTime.
			region := tc.region
			if region == "" {
				region = "auto"
			}
			uFixed, _ := url.Parse(gotFixed)
			rawReq := &http.Request{
				Method: http.MethodGet,
				URL: &url.URL{
					Scheme:  uFixed.Scheme,
					Host:    uFixed.Host,
					Path:    uFixed.Path,
					RawPath: uFixed.RawPath,
				},
				Header: make(http.Header),
			}
			q := url.Values{}
			q.Set("X-Amz-Expires", fmt.Sprintf("%d", int64(tc.ttl/time.Second)))
			q.Set("x-id", "GetObject")
			if tc.disposition != "" {
				q.Set("response-content-disposition", tc.disposition)
			}
			rawReq.URL.RawQuery = q.Encode()
			signer := v4.NewSigner(func(o *v4.SignerOptions) {
				o.DisableURIPathEscaping = true
			})
			wantFixed, _, err := signer.PresignHTTP(
				ctx,
				aws.Credentials{AccessKeyID: tc.accessKey, SecretAccessKey: tc.secretKey},
				rawReq,
				"UNSIGNED-PAYLOAD",
				"s3",
				region,
				fixedTime,
			)
			if err != nil {
				t.Fatalf("v4.Signer.PresignHTTP failed: %v", err)
			}
			if gotFixed != wantFixed {
				t.Fatalf("fixed-clock SigV4 mismatch:\n got: %s\nwant: %s", gotFixed, wantFixed)
			}

			// 3. Re-calling hits derived-key cache and produces identical output.
			gotFixed2, ok := presignS3GetURL(settings, tc.key, tc.disposition, tc.ttl, fixedTime)
			if !ok || gotFixed2 != gotFixed {
				t.Fatalf("cached signing key produced different URL:\n got: %s\nwant: %s", gotFixed2, gotFixed)
			}
		})
	}
}

func TestPresignS3GetURLExoticFallbackAndHasConfig(t *testing.T) {
	now := time.Date(2026, 5, 15, 12, 0, 0, 0, time.UTC)
	base := store.SystemSettings{
		S3Endpoint:  "https://s3.example.com",
		S3Bucket:    "releases",
		S3AccessKey: "ak",
		S3SecretKey: "sk",
	}

	// Exotic configs must return ok=false so callers cleanly fall back to AWS SDK.
	exotic := []struct {
		name   string
		mutate func(s *store.SystemSettings)
		region string
		key    string
		ttl    time.Duration
	}{
		{name: "arn_bucket", mutate: func(s *store.SystemSettings) { s.S3Bucket = "arn:aws:s3:us-east-1:123456789012:accesspoint/ap" }, key: "a/b"},
		{name: "s3express_bucket", mutate: func(s *store.SystemSettings) { s.S3Bucket = "mybucket--usw2-az1--x-s3" }, key: "a/b"},
		{name: "fips_region", region: "us-east-1-fips", key: "a/b"},
		{name: "aws_global_region", region: "aws-global", key: "a/b"},
		{name: "endpoint_with_query", mutate: func(s *store.SystemSettings) { s.S3Endpoint = "https://s3.example.com?foo=bar" }, key: "a/b"},
		{name: "endpoint_with_userinfo", mutate: func(s *store.SystemSettings) { s.S3Endpoint = "https://user:pass@s3.example.com" }, key: "a/b"},
		{name: "empty_key", key: ""},
		{name: "negative_ttl", key: "a/b", ttl: -time.Second},
	}
	for _, tc := range exotic {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AOTA_S3_REGION", tc.region)
			s := base
			if tc.mutate != nil {
				tc.mutate(&s)
			}
			ttl := tc.ttl
			if ttl == 0 {
				ttl = s3DownloadTTL
			}
			if _, ok := presignS3GetURL(s, tc.key, "", ttl, now); ok {
				t.Fatalf("expected ok=false for exotic case %s", tc.name)
			}
		})
	}

	// hasPrivateS3Config must match privateS3Client validation.
	for _, s := range []store.SystemSettings{
		base,
		{S3Endpoint: "http://s3.example.com", S3Bucket: "b", S3AccessKey: "a", S3SecretKey: "s"},
		{S3Endpoint: "https://user@s3.example.com", S3Bucket: "b", S3AccessKey: "a", S3SecretKey: "s"},
		{S3Endpoint: "https://s3.example.com", S3Bucket: "", S3AccessKey: "a", S3SecretKey: "s"},
		{S3Endpoint: "://bad", S3Bucket: "b", S3AccessKey: "a", S3SecretKey: "s"},
	} {
		_, sdkErr := privateS3Client(s)
		if got, want := hasPrivateS3Config(s), sdkErr == nil; got != want {
			t.Fatalf("hasPrivateS3Config(%+v) = %v, want %v", s, got, want)
		}
	}
}

func TestIOSManifestRenderParityAndLockedCacheInvalidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := open10WHBenchDB(t, nil)
	cm := cachedManifestMeta{
		cachedManifest: cachedManifest{
			status:   http.StatusOK,
			relID:    "rel_xml_parity",
			bundleID: "com.example.app&beta",
			version:  "1.0 <rc1>",
			title:    `App "Title" & 'More'`,
		},
	}
	baseDL := "https://dl.example.com/d/rel_xml_parity"
	cx := loadManifestXML(db, cm, baseDL)

	combos := []struct{ lan, grant, sid string }{
		{"", "", ""},
		{"", "", "ses_12345678"},
		{"tkt+abc/123=", "", ""},
		{"", "prd_1.p.2.9999999.abc_def-123", ""},
		{"tkt_01", "prd_1.p.2.9999999.sig", "ses_12345678"},
		{"tkt_01", "", "ses_12345678"},
		{"", "prd_1.p.2.9999999.sig", "ses_12345678"},
	}
	for _, cb := range combos {
		dl := baseDL
		if cb.lan != "" {
			dl += "?lan=" + url.QueryEscape(cb.lan)
		}
		if cb.grant != "" {
			dl = withGrantParam(dl, cb.grant)
		}
		if cb.sid != "" {
			dl = withQueryParam(dl, "sid", cb.sid)
		}
		want := plistTemplate(dl, cm.bundleID, cm.version, cm.title)
		got := string(renderManifestXML(cx, false, cb.lan, cb.grant, cb.sid))
		if got != want {
			t.Fatalf("manifest XML mismatch for %+v:\n got: %s\nwant: %s", cb, got, want)
		}
	}

	// Verify locked manifest uses cached access version and immediately rejects after password bump.
	counter := &sqlCounterLogger{}
	db2 := open10WHBenchDB(t, counter)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"
	p := store.Product{ID: "prd_ml2", Slug: "ml2", Name: "Locked 2", Published: true, AccessMode: accessPassword, AccessVersion: 1}
	v := store.Variant{ID: "var_ml2", ProductID: p.ID, Platform: "ios", Identifier: "com.example.ml2", Published: true}
	rel := store.Release{ID: "rel_ml2", VariantID: v.ID, Version: "1.0", Build: 1, StoragePath: "uploads/a/app.ipa"}
	for _, rec := range []any{&p, &v, &rel} {
		if err := db2.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	key, err := grantKey(db2)
	if err != nil {
		t.Fatal(err)
	}
	grant := signGrant(key, accessGrant{ProductID: p.ID, Source: "p", Version: 1, Expires: time.Now().Add(time.Hour)})

	r := gin.New()
	r.GET("/ios/:releaseID/manifest.plist", IOSManifest(db2, cfg))
	reqTarget := withGrantParam("/ios/rel_ml2/manifest.plist", grant)

	// Warm caches
	req0 := httptest.NewRequest(http.MethodGet, reqTarget, nil)
	req0.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, req0)
	if w0.Code != http.StatusOK {
		t.Fatalf("warmup status=%d", w0.Code)
	}

	// Warm locked manifest without ?sid= must execute 0 SELECT queries!
	counter.reset(true)
	req1 := httptest.NewRequest(http.MethodGet, reqTarget, nil)
	req1.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)
	reads, writes, qs := counter.snapshot()
	if w1.Code != http.StatusOK || reads != 0 || writes != 1 {
		t.Fatalf("warm locked manifest: status=%d reads=%d writes=%d queries=%v", w1.Code, reads, writes, qs)
	}

	// Bumping access_version invalidates mmeta: cache and denies old grant.
	counter.reset(false)
	if err := db2.Model(&store.Product{}).Where("id = ?", p.ID).Update("access_version", 2).Error; err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, reqTarget, nil)
	req2.Header.Set("User-Agent", "appstored/1.0 iOS/18.0")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after access_version bump, got %d", w2.Code)
	}
}

func TestProductIconWriteBackReadOnlyAndNegativeCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	counter := &sqlCounterLogger{}
	db := open10WHBenchDB(t, counter)

	r := gin.New()
	r.GET("/icon/products/:productID", ProductIcon(db))
	r.GET("/icon/:appID", AppIcon(db))

	// 1. Writable dir: 1024x1024 icon is atomically written back as 256x256 PNG.
	writableDir := t.TempDir()
	iconPath := filepath.Join(writableDir, "icon.png")
	large := makeNoisyPNG10WH(1024, 1024)
	if err := os.WriteFile(iconPath, large, 0o644); err != nil {
		t.Fatal(err)
	}
	p := store.Product{ID: "prd_wb", Slug: "wb", Name: "WB", IconPath: iconPath, Published: true}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/icon/products/prd_wb", nil))
	if w1.Code != http.StatusOK {
		t.Fatalf("first serve status=%d", w1.Code)
	}
	onDisk, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatal(err)
	}
	imgCfg, format, err := image.DecodeConfig(bytes.NewReader(onDisk))
	if err != nil || format != "png" || imgCfg.Width != maxProductIconDim || imgCfg.Height != maxProductIconDim {
		t.Fatalf("expected 256x256 PNG written back to disk, got format=%s cfg=%+v err=%v", format, imgCfg, err)
	}
	if !bytes.Equal(onDisk, w1.Body.Bytes()) {
		t.Fatalf("disk icon bytes differ from HTTP response")
	}
	// Ensure no leftover temp files.
	entries, _ := os.ReadDir(writableDir)
	if len(entries) != 1 || entries[0].Name() != "icon.png" {
		t.Fatalf("unexpected files left in icon dir: %v", entries)
	}

	// After cache invalidation, second cold read returns identical ETag & bytes.
	cacheFor(db).invalidate()
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/icon/products/prd_wb", nil))
	if w2.Code != http.StatusOK || w2.Header().Get("ETag") != w1.Header().Get("ETag") || !bytes.Equal(w2.Body.Bytes(), w1.Body.Bytes()) {
		t.Fatalf("second cold read mismatch: status=%d etag=%s", w2.Code, w2.Header().Get("ETag"))
	}

	// 2. Read-only directory fallback: still returns 200 OK with downscaled 256x256 PNG.
	roDir := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roIconPath := filepath.Join(roDir, "icon.png")
	if err := os.WriteFile(roIconPath, large, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	pRO := store.Product{ID: "prd_ro", Slug: "ro", Name: "RO", IconPath: roIconPath, Published: true}
	if err := db.Create(&pRO).Error; err != nil {
		t.Fatal(err)
	}
	wRO := httptest.NewRecorder()
	r.ServeHTTP(wRO, httptest.NewRequest(http.MethodGet, "/icon/products/prd_ro", nil))
	if wRO.Code != http.StatusOK {
		t.Fatalf("read-only dir icon serve failed: status=%d", wRO.Code)
	}
	roCfg, _, err := image.DecodeConfig(bytes.NewReader(wRO.Body.Bytes()))
	if err != nil || roCfg.Width != maxProductIconDim || roCfg.Height != maxProductIconDim {
		t.Fatalf("expected 256x256 response from read-only dir, got %+v err=%v", roCfg, err)
	}

	// 3. 404 negative caching & automatic invalidation on product update.
	wMiss1 := httptest.NewRecorder()
	r.ServeHTTP(wMiss1, httptest.NewRequest(http.MethodGet, "/icon/products/prd_later", nil))
	if wMiss1.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", wMiss1.Code)
	}
	counter.reset(true)
	wMiss2 := httptest.NewRecorder()
	r.ServeHTTP(wMiss2, httptest.NewRequest(http.MethodGet, "/icon/products/prd_later", nil))
	reads, writes, _ := counter.snapshot()
	if wMiss2.Code != http.StatusNotFound || reads != 0 || writes != 0 {
		t.Fatalf("expected cached 404 with 0 SQL, got status=%d reads=%d writes=%d", wMiss2.Code, reads, writes)
	}
	// Creating the product automatically invalidates the negative cache.
	counter.reset(false)
	pLater := store.Product{ID: "prd_later", Slug: "later", Name: "Later", IconPath: iconPath, Published: true}
	if err := db.Create(&pLater).Error; err != nil {
		t.Fatal(err)
	}
	wHit := httptest.NewRecorder()
	r.ServeHTTP(wHit, httptest.NewRequest(http.MethodGet, "/icon/products/prd_later", nil))
	if wHit.Code != http.StatusOK {
		t.Fatalf("expected 200 after product created, got %d", wHit.Code)
	}

	// 4. AppIcon 404 negative caching.
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/icon/app_missing", nil))
	counter.reset(true)
	wAppMiss := httptest.NewRecorder()
	r.ServeHTTP(wAppMiss, httptest.NewRequest(http.MethodGet, "/icon/app_missing", nil))
	reads, writes, _ = counter.snapshot()
	if wAppMiss.Code != http.StatusNotFound || reads != 0 || writes != 0 {
		t.Fatalf("expected cached AppIcon 404 with 0 SQL, got status=%d reads=%d writes=%d", wAppMiss.Code, reads, writes)
	}
}

func TestDownloadCacheAndUDIDSQLInvariants(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. Download SQL invariants + cache invalidation + ?lan=probe early exit.
	counter := &sqlCounterLogger{}
	db := open10WHBenchDB(t, counter)
	cfg, p, _, rel, sid := seedPrivateS3Fixture(t, db, 0)
	r := gin.New()
	r.GET("/d/:releaseID", Download(db, cfg))

	// Warm cache
	w0 := httptest.NewRecorder()
	r.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	if w0.Code != http.StatusFound || !strings.Contains(w0.Header().Get("Location"), "X-Amz-Signature=") {
		t.Fatalf("download failed: status=%d loc=%s", w0.Code, w0.Header().Get("Location"))
	}

	// Warm plain download: 0 SELECTs!
	counter.reset(true)
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	reads, writes, qs := counter.snapshot()
	if w1.Code != http.StatusFound || reads != 0 || writes != 2 {
		t.Fatalf("warm download SQL: reads=%d writes=%d qs=%v", reads, writes, qs)
	}

	// Warm ?lan=probe&sid=: 0 SELECTs, 0 writes!
	counter.reset(true)
	reqProbe := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?lan=probe&sid="+sid, nil)
	reqProbe.RemoteAddr = "192.0.2.42:1234"
	wProbe := httptest.NewRecorder()
	r.ServeHTTP(wProbe, reqProbe)
	reads, writes, qs = counter.snapshot()
	if wProbe.Code != http.StatusOK || reads != 0 || writes != 0 {
		t.Fatalf("warm lan=probe SQL: status=%d reads=%d writes=%d qs=%v", wProbe.Code, reads, writes, qs)
	}

	// Unpublishing product immediately evicts dlmeta cache.
	counter.reset(false)
	if err := db.Model(&store.Product{}).Where("id = ?", p.ID).Update("published", false).Error; err != nil {
		t.Fatal(err)
	}
	wUnpub := httptest.NewRecorder()
	r.ServeHTTP(wUnpub, httptest.NewRequest(http.MethodGet, "/d/"+rel.ID, nil))
	if wUnpub.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after unpublish, got %d", wUnpub.Code)
	}

	// 2. UDID SQL count assertions & concurrent callback race safety.
	uCounter := &sqlCounterLogger{}
	udb := open10WHBenchDB(t, uCounter)
	ucfg, _, uv, urel, cookieToken, _ := seedUDIDHarshFixture(t, udb, 500, 100)
	ur := gin.New()
	ur.GET("/udid/status", UDIDStatus(udb))
	ur.GET("/udid/profile.mobileconfig", UDIDProfile(udb, ucfg))
	ur.POST("/udid/callback", UDIDCallback(udb, ucfg))
	ur.GET("/products/:productID", ConsumeUDIDClaim(udb), func(c *gin.Context) { c.Status(http.StatusOK) })

	// Warm elig cache
	reqSt0 := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+uv.ID+"&release="+urel.ID, nil)
	reqSt0.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
	ur.ServeHTTP(httptest.NewRecorder(), reqSt0)

	// UDIDStatus: exactly 1 SELECT!
	uCounter.reset(true)
	reqSt1 := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+uv.ID+"&release="+urel.ID, nil)
	reqSt1.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: cookieToken})
	wSt1 := httptest.NewRecorder()
	ur.ServeHTTP(wSt1, reqSt1)
	reads, writes, qs = uCounter.snapshot()
	if wSt1.Code != http.StatusOK || !strings.Contains(wSt1.Body.String(), `"eligibility":"eligible"`) || reads != 1 || writes != 0 {
		t.Fatalf("UDIDStatus: status=%d body=%s reads=%d writes=%d qs=%v", wSt1.Code, wSt1.Body.String(), reads, writes, qs)
	}

	// UDIDProfile: 1 SELECT + 2 writes (no redundant variant product_id query).
	uCounter.reset(false)
	_, _ = getCachedSettings(udb)
	uCounter.reset(true)
	wProf := httptest.NewRecorder()
	ur.ServeHTTP(wProf, httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant="+uv.ID+"&release="+urel.ID+"&name=RacePhone&sid=ses_race_01", nil))
	reads, writes, qs = uCounter.snapshot()
	if wProf.Code != http.StatusOK || reads != 1 || writes != 2 {
		t.Fatalf("UDIDProfile: status=%d reads=%d writes=%d qs=%v", wProf.Code, reads, writes, qs)
	}

	// Concurrent double-POST to UDIDCallback with the same nonce:
	// exactly ONE request must win and emit udid_claim; no duplicate events!
	uCounter.reset(false)
	var nonceRec store.UDIDNonce
	if err := udb.Where("session_id = ?", "ses_race_01").Take(&nonceRec).Error; err != nil {
		t.Fatal(err)
	}
	cbBody := `<plist><dict><key>UDID</key><string>00008140-FACE000000000001</string><key>PRODUCT</key><string>iPhone17,1</string><key>VERSION</key><string>18.2</string><key>CHALLENGE</key><string>` + nonceRec.Nonce + `</string></dict></plist>`
	var wg sync.WaitGroup
	var claims atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			ur.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+nonceRec.Nonce, strings.NewReader(cbBody)))
			if w.Code == http.StatusMovedPermanently {
				if u, err := url.Parse(w.Header().Get("Location")); err == nil && u.Query().Get(udidClaimParam) != "" {
					claims.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := claims.Load(); got != 1 {
		t.Fatalf("expected exactly 1 udid_claim under concurrent callbacks, got %d", got)
	}
	var okEvents, pendingEvents int64
	udb.Model(&store.Event{}).Where("type = ? AND session_id = ?", "udid.callback_ok", "ses_race_01").Count(&okEvents)
	udb.Model(&store.Event{}).Where("type = ? AND session_id = ?", "device.pending", "ses_race_01").Count(&pendingEvents)
	if okEvents != 1 || pendingEvents != 1 {
		t.Fatalf("expected 1 callback_ok and 1 device.pending event, got ok=%d pending=%d", okEvents, pendingEvents)
	}
}
