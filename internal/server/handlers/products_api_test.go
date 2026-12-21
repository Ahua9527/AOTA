package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func openProductsAPITestDB(t *testing.T) *gorm.DB {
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

func seedProductFixture(t *testing.T, db *gorm.DB) (store.Product, store.Variant, store.Variant) {
	t.Helper()

	product := store.Product{
		ID:        "prd_suite",
		Slug:      "demo-suite",
		Name:      "Demo Suite",
		Published: true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}

	iosVariant := store.Variant{
		ID:            "var_ios",
		ProductID:     product.ID,
		Platform:      "ios",
		Identifier:    "com.example.ios",
		DisplayName:   "Demo iOS",
		InstallerType: "ipa",
		Published:     true,
	}
	if err := db.Create(&iosVariant).Error; err != nil {
		t.Fatalf("create ios variant: %v", err)
	}

	windowsVariant := store.Variant{
		ID:            "var_windows",
		ProductID:     product.ID,
		Platform:      "windows",
		Identifier:    "com.example.windows",
		DisplayName:   "Demo Windows",
		InstallerType: "msi",
		Published:     true,
	}
	if err := db.Create(&windowsVariant).Error; err != nil {
		t.Fatalf("create windows variant: %v", err)
	}

	iosRelease := store.Release{
		ID:          "rel_ios",
		VariantID:   iosVariant.ID,
		Version:     "1.2.0",
		Build:       12,
		Changelog:   "ios changelog",
		StoragePath: "uploads/prd_suite/var_ios/rel_ios/app.ipa",
		CreatedAt:   time.Now(),
	}
	if err := db.Create(&iosRelease).Error; err != nil {
		t.Fatalf("create ios release: %v", err)
	}

	windowsRelease := store.Release{
		ID:          "rel_windows",
		VariantID:   windowsVariant.ID,
		Version:     "2.5.0",
		Build:       25,
		Changelog:   "windows changelog",
		StoragePath: "uploads/prd_suite/var_windows/rel_windows/app.msi",
		FileExt:     ".msi",
		CreatedAt:   time.Now().Add(time.Minute),
	}
	if err := db.Create(&windowsRelease).Error; err != nil {
		t.Fatalf("create windows release: %v", err)
	}

	profile := store.ProvisioningProfile{
		ID:          "prof_ios",
		ReleaseID:   iosRelease.ID,
		UUID:        "uuid-ios",
		Name:        "iOS Profile",
		Platform:    "iOS",
		ProfileType: "ad-hoc",
		CreatedAt:   time.Now(),
	}
	if err := db.Create(&profile).Error; err != nil {
		t.Fatalf("create provisioning profile: %v", err)
	}

	return product, iosVariant, windowsVariant
}

func performJSONRequest(t *testing.T, handler gin.HandlerFunc, method, path string, params gin.Params) map[string]any {
	t.Helper()

	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	c.Request = req
	c.Params = params

	handler(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%s", rr.Code, rr.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return payload
}

func TestProductDetailJSONReturnsMultiPlatformVariants(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, _, _ := seedProductFixture(t, db)
	legacyIOSAppID := "app_legacy_ios"
	if err := db.Model(&store.Variant{}).Where("id = ?", "var_ios").Update("legacy_app_id", legacyIOSAppID).Error; err != nil {
		t.Fatalf("set variant legacy app id: %v", err)
	}

	payload := performJSONRequest(t, ProductDetailJSON(db, cfg), http.MethodGet, "/api/products/"+product.ID, gin.Params{
		{Key: "productID", Value: product.ID},
	})

	data := payload["data"].(map[string]any)
	productData := data["product"].(map[string]any)
	if productData["id"] != product.ID {
		t.Fatalf("expected product id %q, got %v", product.ID, productData["id"])
	}

	variants := data["variants"].([]any)
	if len(variants) != 2 {
		t.Fatalf("expected 2 variants, got %d", len(variants))
	}

	var iosVariant map[string]any
	var windowsVariant map[string]any
	for _, item := range variants {
		variant := item.(map[string]any)
		switch variant["platform"] {
		case "ios":
			iosVariant = variant
		case "windows":
			windowsVariant = variant
		}
	}

	if iosVariant == nil || windowsVariant == nil {
		t.Fatalf("expected ios and windows variants in payload")
	}
	if iosVariant["legacy_app_id"] != legacyIOSAppID {
		t.Fatalf("expected ios legacy_app_id %q, got %v", legacyIOSAppID, iosVariant["legacy_app_id"])
	}

	iosLatest := iosVariant["latest_release"].(map[string]any)
	iosActions := iosLatest["actions"].(map[string]any)
	if iosActions["ios_install"] == "" {
		t.Fatalf("expected ios install action for ios variant")
	}
	if iosLatest["changelog"] != "ios changelog" {
		t.Fatalf("expected ios changelog, got %v", iosLatest["changelog"])
	}

	windowsLatest := windowsVariant["latest_release"].(map[string]any)
	windowsActions := windowsLatest["actions"].(map[string]any)
	if windowsActions["download"] == "" {
		t.Fatalf("expected download action for windows variant")
	}
	if _, ok := windowsActions["ios_install"]; ok {
		t.Fatalf("did not expect ios_install action for windows variant")
	}
	if windowsLatest["changelog"] != "windows changelog" {
		t.Fatalf("expected windows changelog, got %v", windowsLatest["changelog"])
	}
}

func TestProductDetailJSONUsesProductIconRouteWithoutLegacyApp(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, _, _ := seedProductFixture(t, db)
	if err := db.Model(&store.Product{}).Where("id = ?", product.ID).Update("icon_path", "uploads/prd_suite/icon.png").Error; err != nil {
		t.Fatalf("set product icon path: %v", err)
	}

	payload := performJSONRequest(t, ProductDetailJSON(db, cfg), http.MethodGet, "/api/products/"+product.ID, gin.Params{
		{Key: "productID", Value: product.ID},
	})

	data := payload["data"].(map[string]any)
	productData := data["product"].(map[string]any)
	if productData["icon_url"] != "https://download.example.com/icon/products/"+product.ID {
		t.Fatalf("expected product icon url, got %v", productData["icon_url"])
	}
}

func TestLegacyAppDetailJSONUsesMigratedVariantData(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, iosVariant, _ := seedProductFixture(t, db)

	legacyID := "app_legacy_ios"
	legacyApp := store.App{
		ID:        legacyID,
		Platform:  "ios",
		BundleID:  iosVariant.Identifier,
		Name:      product.Name,
		Published: true,
	}
	if err := db.Create(&legacyApp).Error; err != nil {
		t.Fatalf("create legacy app: %v", err)
	}
	if err := db.Model(&store.Product{}).Where("id = ?", product.ID).Update("legacy_app_id", legacyID).Error; err != nil {
		t.Fatalf("link product legacy id: %v", err)
	}
	if err := db.Model(&store.Variant{}).Where("id = ?", iosVariant.ID).Update("legacy_app_id", legacyID).Error; err != nil {
		t.Fatalf("link variant legacy id: %v", err)
	}
	if err := db.Model(&store.Release{}).Where("variant_id = ?", iosVariant.ID).Update("app_id", legacyID).Error; err != nil {
		t.Fatalf("link release app id: %v", err)
	}

	payload := performJSONRequest(t, AppDetailJSON(db, cfg), http.MethodGet, "/api/apps/"+legacyID, gin.Params{
		{Key: "appID", Value: legacyID},
	})

	data := payload["data"].(map[string]any)
	appData := data["app"].(map[string]any)
	if appData["id"] != legacyID {
		t.Fatalf("expected legacy app id %q, got %v", legacyID, appData["id"])
	}

	releases := data["releases"].([]any)
	if len(releases) != 1 {
		t.Fatalf("expected 1 release, got %d", len(releases))
	}

	release := releases[0].(map[string]any)
	if release["changelog"] != "ios changelog" {
		t.Fatalf("expected legacy app changelog from migrated variant, got %v", release["changelog"])
	}
}

func TestLegacyAppRedirectsToProductPage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openProductsAPITestDB(t)
	product, iosVariant, _ := seedProductFixture(t, db)
	legacyID := "app_legacy_redirect"
	if err := db.Model(&store.Variant{}).Where("id = ?", iosVariant.ID).Update("legacy_app_id", legacyID).Error; err != nil {
		t.Fatalf("link variant legacy id: %v", err)
	}

	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = httptest.NewRequest(http.MethodGet, "/apps/"+legacyID+"?r=rel_ios", nil)
	c.Params = gin.Params{{Key: "appID", Value: legacyID}}

	LegacyAppRedirect(db)(c)

	if rr.Code != http.StatusMovedPermanently {
		t.Fatalf("expected status 301, got %d", rr.Code)
	}
	if got := rr.Header().Get("Location"); got != "/products/"+product.Slug+"?r=rel_ios" {
		t.Fatalf("expected redirect to product page, got %q", got)
	}
}

func TestProductLatestReleasePicksHighestBuildAndFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	p := store.Product{ID: "prd_up", Slug: "up", Name: "Up", Published: true}
	v := store.Variant{ID: "var_up", ProductID: p.ID, Platform: "android", Arch: "arm64", Published: true}
	now := time.Now()
	recs := []any{&p, &v,
		&store.Release{ID: "rel_5", VariantID: v.ID, Version: "1.5", Build: 5, Channel: "stable", CreatedAt: now.Add(-time.Hour)},
		&store.Release{ID: "rel_7", VariantID: v.ID, Version: "1.7", Build: 7, Channel: "canary", CreatedAt: now.Add(-2 * time.Hour)},
	}
	for _, rec := range recs {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	g := gin.New()
	g.GET("/api/products/:productID/latest", ProductLatestRelease(db, config.Default()))
	get := func(target string) (int, map[string]any) {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env.Data
	}

	code, d := get("/api/products/up/latest?platform=android&build=5")
	if code != http.StatusOK || d["version"] != "1.7" || d["update_available"] != true || d["download_url"] == nil {
		t.Fatalf("latest: %d %v", code, d)
	}
	if _, d = get("/api/products/prd_up/latest?platform=android&channel=stable&build=5"); d["version"] != "1.5" || d["update_available"] != false {
		t.Fatalf("channel filter: %v", d)
	}
	if _, d = get("/api/products/up/latest?platform=android"); d["update_available"] != nil {
		t.Fatalf("update_available without build: %v", d)
	}
	for target, want := range map[string]int{
		"/api/products/up/latest?platform=ios":              http.StatusNotFound,
		"/api/products/up/latest?platform=android&arch=x64": http.StatusNotFound,
		"/api/products/up/latest?platform=beos":             http.StatusBadRequest,
		"/api/products/up/latest?platform=android&build=x":  http.StatusBadRequest,
	} {
		if code, _ := get(target); code != want {
			t.Errorf("%s: got %d, want %d", target, code, want)
		}
	}
	mode := accessLink
	if err := updateProductFields(db, &p, adminProductInput{AccessMode: &mode}); err != nil {
		t.Fatal(err)
	}
	if code, d = get("/api/products/up/latest?platform=android"); code != http.StatusOK || d["download_url"] != nil || d["page_url"] == nil {
		t.Fatalf("non-public product must omit download_url: %d %v", code, d)
	}
}

func TestProductDetailJSONOfficeLANCacheAndUnpublishedCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrivateS3 = true
	cfg.Server.LANCache.Origin = "https://lan.example.com"
	cfg.Server.LANCache.OfficeNetworks = []string{"203.0.113.10/32", "2001:db8:abcd::/48"}

	pub := store.Product{ID: "prd_lan_pub", Slug: "lan-pub", Name: "LAN Pub", Published: true}
	draft := store.Product{ID: "prd_lan_draft", Slug: "lan-draft", Name: "LAN Draft", Published: false}
	v := store.Variant{ID: "var_lan_ios", ProductID: pub.ID, Platform: "ios", Identifier: "com.example.lan", Published: true}
	rel := store.Release{ID: "rel_lan_1", VariantID: v.ID, Version: "1.0.0", Build: 1, StoragePath: "s3://bucket/app.ipa"}
	for _, rec := range []any{&pub, &draft, &v, &rel} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&draft).Update("published", false).Error; err != nil {
		t.Fatal(err)
	}

	g := gin.New()
	if err := g.SetTrustedProxies([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))

	fetch := func(path, forwarded string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		g.ServeHTTP(w, req)
		var env map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env
	}

	// External client must NOT get lan_cache: true
	code, env := fetch("/api/products/lan-pub", "198.51.100.7")
	if code != http.StatusOK {
		t.Fatalf("external status = %d", code)
	}
	extRel := env["data"].(map[string]any)["variants"].([]any)[0].(map[string]any)["latest_release"].(map[string]any)
	if extRel["lan_cache"] != nil {
		t.Fatalf("external client should omit lan_cache, got %v", extRel["lan_cache"])
	}

	// Office IPv4 and IPv6 clients MUST get lan_cache: true (cache must not cross-contaminate)
	for _, officeIP := range []string{"203.0.113.10", "2001:db8:abcd:1234::5"} {
		code, env = fetch("/api/products/lan-pub", officeIP)
		if code != http.StatusOK {
			t.Fatalf("office %s status = %d", officeIP, code)
		}
		offRel := env["data"].(map[string]any)["variants"].([]any)[0].(map[string]any)["latest_release"].(map[string]any)
		if offRel["lan_cache"] != true {
			t.Fatalf("office %s expected lan_cache=true, got %v", officeIP, offRel["lan_cache"])
		}
	}

	// Unpublished product returns NOT_PUBLISHED
	code, env = fetch("/api/products/lan-draft", "198.51.100.7")
	if code != http.StatusNotFound {
		t.Fatalf("draft status = %d, want 404", code)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "NOT_PUBLISHED" {
		t.Fatalf("draft error code = %v, want NOT_PUBLISHED", errObj["code"])
	}
}
