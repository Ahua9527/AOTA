package handlers

import (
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
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func openRuntimeTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	return db
}

func seedRuntimeVariantFixture(t *testing.T, db *gorm.DB, platform string) (store.Product, store.Variant, store.Release) {
	t.Helper()

	product := store.Product{
		ID:        "prd_runtime_" + platform,
		Slug:      "runtime-" + platform,
		Name:      "Runtime " + strings.ToUpper(platform),
		Published: true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}

	variant := store.Variant{
		ID:            "var_runtime_" + platform,
		ProductID:     product.ID,
		Platform:      platform,
		Identifier:    "com.example." + platform,
		DisplayName:   product.Name,
		InstallerType: map[string]string{"ios": "ipa", "windows": "msi"}[platform],
		Published:     true,
	}
	if err := db.Create(&variant).Error; err != nil {
		t.Fatalf("create variant: %v", err)
	}

	ext := ".bin"
	switch platform {
	case "ios":
		ext = ".ipa"
	case "windows":
		ext = ".msi"
	}

	release := store.Release{
		ID:          "rel_runtime_" + platform,
		VariantID:   variant.ID,
		Version:     "1.0.0",
		Build:       1,
		FileExt:     ext,
		StoragePath: filepath.ToSlash(filepath.Join("uploads", product.ID, variant.ID, "rel_runtime_"+platform, "app"+ext)),
		CreatedAt:   time.Now(),
	}
	if err := db.Create(&release).Error; err != nil {
		t.Fatalf("create release: %v", err)
	}

	return product, variant, release
}

func TestDownloadUsesVariantProductWhenLegacyAppIDIsEmpty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	_, _, release := seedRuntimeVariantFixture(t, db, "windows")

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	fullPath := filepath.Join(tmp, release.StoragePath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir all: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte("runtime"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = httptest.NewRequest(http.MethodGet, "/d/"+release.ID, nil)
	c.Params = gin.Params{{Key: "releaseID", Value: release.ID}}

	Download(db, config.Default())(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var event store.Event
	if err := db.Where("type = ? AND release_id = ?", "download", release.ID).Take(&event).Error; err != nil {
		t.Fatalf("load download event: %v", err)
	}
	if event.VariantID != release.VariantID {
		t.Fatalf("expected download event variant_id %q, got %q", release.VariantID, event.VariantID)
	}
}

func TestDownloadDoesNotCountMissingFileAsDownload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	_, _, release := seedRuntimeVariantFixture(t, db, "windows")

	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = httptest.NewRequest(http.MethodGet, "/d/"+release.ID, nil)
	c.Params = gin.Params{{Key: "releaseID", Value: release.ID}}

	Download(db, config.Default())(c)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d body=%s", rr.Code, rr.Body.String())
	}

	var refreshed store.Release
	if err := db.Where("id = ?", release.ID).First(&refreshed).Error; err != nil {
		t.Fatalf("reload release: %v", err)
	}
	if refreshed.DownloadCount != 0 {
		t.Fatalf("expected download_count to remain 0, got %d", refreshed.DownloadCount)
	}

	var count int64
	if err := db.Model(&store.Event{}).Where("type = ? AND release_id = ?", "download", release.ID).Count(&count).Error; err != nil {
		t.Fatalf("count download events: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected no download events for missing file, got %d", count)
	}
}

func TestIOSManifestUsesVariantIdentifierAndProductName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, variant, release := seedRuntimeVariantFixture(t, db, "ios")

	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	req := httptest.NewRequest(http.MethodGet, "/ios/"+release.ID+"/manifest.plist", nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X)")
	c.Request = req
	c.Params = gin.Params{{Key: "releaseID", Value: release.ID}}

	IOSManifest(db, cfg)(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), variant.Identifier) {
		t.Fatalf("expected manifest to include variant identifier, body=%s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), product.Name) {
		t.Fatalf("expected manifest to include product name, body=%s", rr.Body.String())
	}
}

func TestUDIDRegistrationReusesDeviceAcrossProducts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, variant, release := seedRuntimeVariantFixture(t, db, "ios")
	secondProduct, secondVariant, secondRelease := seedRuntimeVariantFixture(t, db, "windows")
	if err := db.Model(&secondVariant).Update("platform", "ios").Error; err != nil {
		t.Fatal(err)
	}
	for _, profile := range []store.ProvisioningProfile{
		{ID: "profile_first", ReleaseID: release.ID, ProvisionedDevices: `["ABC-123"]`},
		{ID: "profile_second", ReleaseID: secondRelease.ID, ProvisionedDevices: `["ABC-456"]`},
	} {
		if err := db.Create(&profile).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := gin.New()
	r.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
	r.POST("/udid/callback", UDIDCallback(db, cfg))
	r.GET("/udid/status", UDIDStatus(db))
	r.PATCH("/devices/:id", AdminRenameIOSDevice(db))

	request := func(method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}

	body := `<?xml version="1.0"?><plist><dict><key>UDID</key><string>ABC-123</string><key>PRODUCT</key><string>iPhone15,3</string><key>VERSION</key><string>17.4</string><key>DEVICE_NAME</key><string>Test iPhone</string></dict></plist>`
	enroll := func(target store.Variant, build store.Release, slug string) (*http.Cookie, string) {
		t.Helper()
		rr := request(http.MethodGet, "/udid/profile.mobileconfig?variant="+target.ID+"&release="+build.ID+"&name=Test%20iPhone", "")
		cookies := rr.Result().Cookies()
		if rr.Code != 200 || len(cookies) != 1 || cookies[0].Name != pendingDeviceCookie || !cookies[0].Secure || !cookies[0].HttpOnly {
			t.Fatalf("invalid registration response: %d", rr.Code)
		}
		var registration store.UDIDNonce
		if err := db.Take(&registration, "browser_token_hash = ?", deviceTokenHash(cookies[0].Value)).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rr.Body.String(), cfg.GetBundleIDPrefix()+".profile-service") || strings.Contains(rr.Body.String(), cookies[0].Value) {
			t.Fatal("profile must use the site identifier and exclude the browser token")
		}
		rr = request(http.MethodPost, "/udid/callback?nonce="+registration.Nonce+"&variant=ignored", body)
		location := rr.Header().Get("Location")
		if rr.Code != 301 || !strings.Contains(location, "/products/"+slug) || !strings.Contains(location, "variant="+target.ID) {
			t.Fatalf("invalid callback redirect: %d %s", rr.Code, location)
		}
		return cookies[0], registration.Nonce
	}

	pending, nonce := enroll(variant, release, product.Slug)
	var binding store.DeviceAppBinding
	if err := db.Where("variant_id = ?", variant.ID).Take(&binding).Error; err != nil {
		t.Fatalf("expected variant binding: %v", err)
	}
	firstStatus := "/udid/status?variant=" + variant.ID + "&release=" + release.ID
	secondStatus := "/udid/status?variant=" + secondVariant.ID + "&release=" + secondRelease.ID
	checkStatus := func(rr *httptest.ResponseRecorder, bound bool, eligibility string) {
		t.Helper()
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), fmt.Sprintf(`"bound":%t`, bound)) ||
			!strings.Contains(rr.Body.String(), `"eligibility":"`+eligibility+`"`) {
			t.Fatalf("unexpected status %d: %s", rr.Code, rr.Body.String())
		}
	}
	checkStatus(request(http.MethodGet, firstStatus+"&nonce="+nonce, ""), false, "unknown")
	rr := request(http.MethodGet, firstStatus, "", pending)
	checkStatus(rr, true, "eligible")
	cookies := rr.Result().Cookies()
	if len(cookies) != 2 || cookies[0].Name != registeredDeviceCookie || cookies[0].MaxAge < 86400 {
		t.Fatal("completed registration must issue a lasting site cookie")
	}
	checkStatus(request(http.MethodGet, secondStatus, "", cookies[0]), true, "unavailable")
	if err := db.Model(&store.ProvisioningProfile{}).Where("release_id = ?", secondRelease.ID).
		Update("provisioned_devices", `["ABC-123"]`).Error; err != nil {
		t.Fatal(err)
	}
	checkStatus(request(http.MethodGet, secondStatus, "", cookies[0]), true, "eligible")
	if err := db.Model(&store.ProvisioningProfile{}).Where("release_id = ?", secondRelease.ID).
		Update("provisions_all_devices", true).Error; err != nil {
		t.Fatal(err)
	}
	checkStatus(request(http.MethodGet, secondStatus, ""), false, "eligible")

	if err := db.Model(&store.IOSDevice{}).Where("id = ?", binding.DeviceID).Update("apple_registered", true).Error; err != nil {
		t.Fatal(err)
	}
	renamePath := "/devices/" + binding.DeviceID
	if rr := request(http.MethodPatch, renamePath, `{"device_name":"   "}`); rr.Code != 400 {
		t.Fatalf("empty name: got %d", rr.Code)
	}
	if rr := request(http.MethodPatch, renamePath, `{"device_name":" QA iPad "}`); rr.Code != 200 {
		t.Fatalf("rename: got %d %s", rr.Code, rr.Body.String())
	}
	enroll(secondVariant, secondRelease, secondProduct.Slug)
	var device store.IOSDevice
	if err := db.First(&device, "id = ?", binding.DeviceID).Error; err != nil || device.DeviceName != "QA iPad" || !device.AppleRegistered {
		t.Fatalf("registration must preserve the local name and Apple status: %v", err)
	}
}

func TestUDIDStatusScopesUsedNonceToVariant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	_, variant, _ := seedRuntimeVariantFixture(t, db, "ios")
	_, otherVariant, _ := seedRuntimeVariantFixture(t, db, "windows")
	otherVariant.ID = "var_runtime_ios_other"
	otherVariant.Platform = "ios"
	otherVariant.Identifier = "com.example.ios.other"
	otherVariant.ProductID = variant.ProductID
	otherVariant.InstallerType = "ipa"
	if err := db.Create(&otherVariant).Error; err != nil {
		t.Fatalf("create other variant: %v", err)
	}

	nonce := store.UDIDNonce{
		Nonce:     "nonce_scope",
		VariantID: variant.ID,
		Used:      true,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	if err := db.Create(&nonce).Error; err != nil {
		t.Fatalf("create nonce: %v", err)
	}

	assertStatus := func(targetVariantID string, expected bool) {
		t.Helper()
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = httptest.NewRequest(http.MethodGet, "/udid/status?nonce="+nonce.Nonce+"&variant="+targetVariantID, nil)

		UDIDStatus(db)(c)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d body=%s", rr.Code, rr.Body.String())
		}
		if expected && !strings.Contains(rr.Body.String(), `"bound":true`) {
			t.Fatalf("expected bound=true for variant %q, body=%s", targetVariantID, rr.Body.String())
		}
		if !expected && !strings.Contains(rr.Body.String(), `"bound":false`) {
			t.Fatalf("expected bound=false for variant %q, body=%s", targetVariantID, rr.Body.String())
		}
	}

	assertStatus(variant.ID, true)
	assertStatus(otherVariant.ID, false)
}

func TestUDIDClaimPersistsAcrossContainersAndProductDeletion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	product, variant, release := seedRuntimeVariantFixture(t, db, "ios")
	secondProduct := store.Product{ID: "prd_runtime_second_claim", Slug: "second-claim", Name: "Second Claim", Published: true}
	secondVariant := store.Variant{ID: "var_runtime_second_claim", ProductID: secondProduct.ID, Platform: "ios", Identifier: "com.example.second.claim", InstallerType: "ipa", Published: true}
	secondRelease := store.Release{ID: "rel_runtime_second_claim", VariantID: secondVariant.ID, Version: "2.0.0", Build: 1, StoragePath: release.StoragePath, FileExt: ".ipa"}
	for _, rec := range []any{&secondProduct, &secondVariant, &secondRelease} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, profile := range []store.ProvisioningProfile{
		{ID: "prof_claim_1", ReleaseID: release.ID, ProfileType: "ad-hoc", ProvisionedDevices: `["ABC-123"]`, ExpirationDate: time.Now().Add(24 * time.Hour)},
		{ID: "prof_claim_2", ReleaseID: secondRelease.ID, ProfileType: "ad-hoc", ProvisionedDevices: `["ABC-123"]`, ExpirationDate: time.Now().Add(24 * time.Hour)},
	} {
		if err := db.Create(&profile).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := gin.New()
	r.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
	r.POST("/udid/callback", UDIDCallback(db, cfg))
	r.GET("/udid/status", UDIDStatus(db))
	r.GET("/products/:productID", ConsumeUDIDClaim(db), func(c *gin.Context) { c.String(http.StatusOK, "spa") })

	doReq := func(method, target, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("X-Forwarded-Proto", "https")
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}

	// 1. Start enrollment (cookie left in an isolated container and NOT sent to Safari).
	rr := doReq(http.MethodGet, "/udid/profile.mobileconfig?variant="+variant.ID+"&release="+release.ID+"&name=My%20iPhone", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("profile status=%d", rr.Code)
	}
	var reg store.UDIDNonce
	if err := db.Where("variant_id = ?", variant.ID).Take(&reg).Error; err != nil {
		t.Fatal(err)
	}

	// 2. iOS Settings posts UDID to /udid/callback -> 301 carries a single-use udid_claim.
	body := `<?xml version="1.0"?><plist><dict><key>UDID</key><string>ABC-123</string><key>PRODUCT</key><string>iPhone17,1</string><key>VERSION</key><string>18.2</string></dict></plist>`
	cb := doReq(http.MethodPost, "/udid/callback?nonce="+reg.Nonce, body)
	if cb.Code != http.StatusMovedPermanently {
		t.Fatalf("callback status=%d", cb.Code)
	}
	loc, err := url.Parse(cb.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	claim := loc.Query().Get(udidClaimParam)
	if len(claim) != 64 || claim == reg.Nonce {
		t.Fatalf("expected independent 64-hex udid_claim in redirect, got %q", claim)
	}

	// 3. Replaying /udid/callback MUST NOT emit udid_claim.
	replay := doReq(http.MethodPost, "/udid/callback?nonce="+reg.Nonce, body)
	if replay.Code != http.StatusMovedPermanently {
		t.Fatalf("replay status=%d", replay.Code)
	}
	if rloc, err := url.Parse(replay.Header().Get("Location")); err != nil || rloc.Query().Get(udidClaimParam) != "" {
		t.Fatalf("replayed callback must not emit udid_claim: %s", replay.Header().Get("Location"))
	}

	// 4. Safari opens the 301 URL with NO prior cookies -> receives lasting aota_udid_device cookie and strips udid_claim.
	claimRR := doReq(http.MethodGet, loc.RequestURI(), "")
	if claimRR.Code != http.StatusFound {
		t.Fatalf("claim status=%d, want 302", claimRR.Code)
	}
	cleanLoc, err := url.Parse(claimRR.Header().Get("Location"))
	if err != nil || cleanLoc.Path != "/products/"+product.Slug || cleanLoc.Query().Get(udidClaimParam) != "" || cleanLoc.Query().Get("r") != release.ID {
		t.Fatalf("unexpected clean redirect: %q", claimRR.Header().Get("Location"))
	}
	if claimRR.Header().Get("Referrer-Policy") != "no-referrer" || claimRR.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing privacy headers on claim redirect: %v", claimRR.Header())
	}
	var deviceCookie *http.Cookie
	for _, ck := range claimRR.Result().Cookies() {
		if ck.Name == registeredDeviceCookie {
			deviceCookie = ck
		}
	}
	if deviceCookie == nil || len(deviceCookie.Value) != 64 || !deviceCookie.HttpOnly || !deviceCookie.Secure || deviceCookie.MaxAge < 364*86400 || deviceCookie.Expires.IsZero() {
		t.Fatalf("expected lasting site cookie with Max-Age and Expires, got %+v", deviceCookie)
	}

	// 5. Reusing udid_claim a second time MUST NOT issue a cookie.
	reuseRR := doReq(http.MethodGet, loc.RequestURI(), "")
	if reuseRR.Code != http.StatusFound || len(reuseRR.Result().Cookies()) != 0 {
		t.Fatalf("reused claim must not issue cookies: status=%d cookies=%v", reuseRR.Code, reuseRR.Result().Cookies())
	}

	// 6. New product recognizes the phone via aota_udid_device.
	st1 := doReq(http.MethodGet, "/udid/status?variant="+secondVariant.ID+"&release="+secondRelease.ID, "", deviceCookie)
	if st1.Code != http.StatusOK || !strings.Contains(st1.Body.String(), `"bound":true`) || !strings.Contains(st1.Body.String(), `"eligibility":"eligible"`) {
		t.Fatalf("second product status before delete: %d %s", st1.Code, st1.Body.String())
	}

	// 7. Deleting the original product deletes its udid_nonces, yet DeviceSession keeps aota_udid_device valid.
	if err := deleteProductCascade(db, product); err != nil {
		t.Fatalf("delete original product: %v", err)
	}
	var nonceCount int64
	db.Model(&store.UDIDNonce{}).Where("variant_id = ?", variant.ID).Count(&nonceCount)
	if nonceCount != 0 {
		t.Fatalf("expected original variant nonces deleted, got %d", nonceCount)
	}
	st2 := doReq(http.MethodGet, "/udid/status?variant="+secondVariant.ID+"&release="+secondRelease.ID, "", deviceCookie)
	if st2.Code != http.StatusOK || !strings.Contains(st2.Body.String(), `"bound":true`) || !strings.Contains(st2.Body.String(), `"eligibility":"eligible"`) {
		t.Fatalf("second product status after deleting original product: %d %s", st2.Code, st2.Body.String())
	}
}

func TestUDIDLegacyCookieBackfillsSessionAndRenews(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	product, variant, release := seedRuntimeVariantFixture(t, db, "ios")
	secondProduct := store.Product{ID: "prd_legacy_second", Slug: "legacy-second", Name: "Legacy Second", Published: true}
	secondVariant := store.Variant{ID: "var_legacy_second", ProductID: secondProduct.ID, Platform: "ios", Identifier: "com.example.legacy.second", InstallerType: "ipa", Published: true}
	secondRelease := store.Release{ID: "rel_legacy_second", VariantID: secondVariant.ID, Version: "1.0.0", Build: 1, StoragePath: release.StoragePath, FileExt: ".ipa"}
	dev := store.IOSDevice{ID: "dev_legacy", UDID: "00008140-LEGACY0001", DeviceName: "Legacy Phone", AppleRegistered: true}
	token := strings.Repeat("a", 64)
	oldTime := time.Now().Add(-60 * 24 * time.Hour)
	legacyNonce := store.UDIDNonce{
		Nonce:            "nonce_legacy",
		VariantID:        variant.ID,
		DeviceID:         dev.ID,
		BrowserTokenHash: deviceTokenHash(token),
		Used:             true,
		CreatedAt:        oldTime,
		ExpiresAt:        oldTime.Add(10 * time.Minute),
	}
	for _, rec := range []any{
		&secondProduct, &secondVariant, &secondRelease, &dev, &legacyNonce,
		&store.ProvisioningProfile{ID: "prof_legacy_2", ReleaseID: secondRelease.ID, ProfileType: "ad-hoc", ProvisionedDevices: `["00008140-LEGACY0001"]`, ExpirationDate: time.Now().Add(24 * time.Hour)},
	} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := gin.New()
	r.GET("/udid/status", UDIDStatus(db))
	req := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+secondVariant.ID+"&release="+secondRelease.ID, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: token})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"bound":true`) || !strings.Contains(rr.Body.String(), `"eligibility":"eligible"`) {
		t.Fatalf("legacy status: %d %s", rr.Code, rr.Body.String())
	}
	// Backfilled cookie (>30 days old) must be refreshed and persisted in device_sessions.
	if cookies := rr.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != registeredDeviceCookie || cookies[0].MaxAge < 364*86400 {
		t.Fatalf("expected refreshed cookie on backfill, got %v", cookies)
	}
	var sess store.DeviceSession
	if err := db.Where("token_hash = ?", deviceTokenHash(token)).Take(&sess).Error; err != nil || sess.DeviceID != dev.ID {
		t.Fatalf("expected backfilled device session: %v %+v", err, sess)
	}

	// Deleting the original product must not invalidate the backfilled session.
	if err := deleteProductCascade(db, product); err != nil {
		t.Fatal(err)
	}
	// Backdate session expiry past refresh threshold to exercise sliding renewal.
	if err := db.Model(&store.DeviceSession{}).Where("token_hash = ?", sess.TokenHash).Update("expires_at", time.Now().Add(300*24*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/udid/status?variant="+secondVariant.ID+"&release="+secondRelease.ID, nil)
	req2.Header.Set("X-Forwarded-Proto", "https")
	req2.AddCookie(&http.Cookie{Name: registeredDeviceCookie, Value: token})
	rr2 := httptest.NewRecorder()
	r.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK || !strings.Contains(rr2.Body.String(), `"bound":true`) || !strings.Contains(rr2.Body.String(), `"eligibility":"eligible"`) {
		t.Fatalf("status after delete: %d %s", rr2.Code, rr2.Body.String())
	}
	if cookies := rr2.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != registeredDeviceCookie || cookies[0].MaxAge < 364*86400 {
		t.Fatalf("expected sliding cookie refresh, got %v", cookies)
	}
}

func TestUDIDCallbackMatchesCaseInsensitiveExistingDevice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openRuntimeTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	_, variant, release := seedRuntimeVariantFixture(t, db, "ios")
	existing := store.IOSDevice{ID: "dev_lower", UDID: "00008140-001122334455aabb", DeviceName: "Manual Phone", AppleRegistered: true, AppleDeviceID: "APPLE123"}
	if err := db.Create(&existing).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
	r.POST("/udid/callback", UDIDCallback(db, cfg))

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant="+variant.ID+"&release="+release.ID+"&name=NewName", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("profile status=%d", rr.Code)
	}
	var reg store.UDIDNonce
	if err := db.Where("variant_id = ?", variant.ID).Take(&reg).Error; err != nil {
		t.Fatal(err)
	}
	body := `<plist><dict><key>UDID</key><string>00008140-001122334455AABB</string><key>PRODUCT</key><string>iPhone17,1</string><key>VERSION</key><string>18.2</string></dict></plist>`
	cb := httptest.NewRecorder()
	r.ServeHTTP(cb, httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+reg.Nonce, strings.NewReader(body)))
	if cb.Code != http.StatusMovedPermanently {
		t.Fatalf("callback status=%d", cb.Code)
	}
	var count int64
	db.Model(&store.IOSDevice{}).Count(&count)
	if count != 1 {
		t.Fatalf("expected 1 device (case-insensitive match), got %d", count)
	}
	var updated store.IOSDevice
	if err := db.First(&updated, "id = ?", existing.ID).Error; err != nil || !updated.AppleRegistered || updated.DeviceName != "Manual Phone" {
		t.Fatalf("existing device altered unexpectedly: %+v %v", updated, err)
	}
}
