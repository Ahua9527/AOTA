package handlers

import (
	"encoding/base64"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestSparkleAppcastPublishesMacOSReleases(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"

	product := store.Product{ID: "prd_sparkle", Slug: "sparkle-app", Name: "Sparkle App", Description: "Desktop releases", Published: true}
	variant := store.Variant{ID: "var_macos_arm64", ProductID: product.ID, Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true}
	otherVariant := store.Variant{ID: "var_windows", ProductID: product.ID, Platform: "windows", Arch: "x64", InstallerType: "msi", Published: true}
	for _, row := range []any{&product, &variant, &otherVariant} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create fixture: %v", err)
		}
	}
	signature := base64.StdEncoding.EncodeToString(make([]byte, 64))
	release := store.Release{
		ID:                 "rel_sparkle",
		VariantID:          variant.ID,
		Version:            "1.2.3",
		Build:              123,
		Changelog:          "Bug fixes",
		MinOS:              "13.0",
		SizeBytes:          456,
		FileName:           "SparkleApp-1.2.3-arm64.dmg",
		MimeType:           "application/x-apple-diskimage",
		SparkleEdSignature: signature,
		Channel:            "stable",
		CreatedAt:          time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC),
	}
	lanOnly := store.Release{ID: "rel_lan", VariantID: variant.ID, Version: "9.9.9", Build: 999, LANOnly: true, CreatedAt: time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)}
	pkgRelease := store.Release{ID: "rel_pkg", VariantID: variant.ID, Version: "1.2.4", Build: 124, FileExt: ".pkg", MimeType: "application/octet-stream", Channel: "stable", CreatedAt: time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)}
	windowsRelease := store.Release{ID: "rel_windows", VariantID: otherVariant.ID, Version: "2.0.0", Build: 200, CreatedAt: time.Now()}
	for _, row := range []any{&release, &lanOnly, &pkgRelease, &windowsRelease} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create release fixture: %v", err)
		}
	}

	handler := SparkleAppcast(db, cfg)
	req := httptest.NewRequest(http.MethodGet, "/sparkle/sparkle-app/appcast.xml?arch=arm64&channel=stable", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = req
	c.Params = gin.Params{{Key: "productID", Value: "sparkle-app"}}
	handler(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	decoder := xml.NewDecoder(strings.NewReader(body))
	for {
		if _, err := decoder.Token(); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("invalid appcast XML: %v", err)
		}
	}
	for _, want := range []string{
		`xmlns:sparkle="http://www.andymatuschak.org/xml-namespaces/sparkle"`,
		`sparkle:edSignature="` + signature + `"`,
		`sparkle:version="123"`,
		`sparkle:shortVersionString="1.2.3"`,
		`sparkle:minimumSystemVersion>13.0</sparkle:minimumSystemVersion>`,
		`sparkle:channel>stable</sparkle:channel>`,
		`https://download.example.com/d/rel_sparkle`,
		`rel_pkg`,
		`sparkle:installationType="package"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("appcast missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "rel_lan") || strings.Contains(body, "rel_windows") {
		t.Fatalf("appcast included an excluded release\n%s", body)
	}

	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag")
	}
	req = httptest.NewRequest(http.MethodGet, "/sparkle/sparkle-appcast.xml?arch=arm64&channel=stable", nil)
	req.Header.Set("If-None-Match", etag)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	rr = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rr)
	c.Request = req
	c.Params = gin.Params{{Key: "productID", Value: product.ID}}
	handler(c)
	if rr.Code != http.StatusNotModified || rr.Body.Len() != 0 {
		t.Fatalf("expected 304 with empty body, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSparkleAppcastRejectsPrivateAndUnpublishedProducts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	products := []store.Product{
		{ID: "prd_private", Slug: "private-app", Name: "Private", Published: true, AccessMode: "password"},
		{ID: "prd_link", Slug: "link-app", Name: "Link Only", Published: true, AccessMode: "link"},
		{ID: "prd_hidden", Slug: "hidden-app", Name: "Hidden", Published: false},
	}
	variants := []store.Variant{
		{ID: "var_private_macos", ProductID: "prd_private", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_link_macos", ProductID: "prd_link", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_hidden_macos", ProductID: "prd_hidden", Platform: "macos", Arch: "arm64", Published: true},
	}
	releases := []store.Release{
		{ID: "rel_private_macos", VariantID: "var_private_macos", Version: "1.0.0", Build: 10, CreatedAt: time.Now()},
		{ID: "rel_link_macos", VariantID: "var_link_macos", Version: "1.0.0", Build: 10, CreatedAt: time.Now()},
		{ID: "rel_hidden_macos", VariantID: "var_hidden_macos", Version: "1.0.0", Build: 10, CreatedAt: time.Now()},
	}
	for i := range products {
		wantPublished := products[i].Published
		if err := db.Create(&products[i]).Error; err != nil {
			t.Fatalf("create product: %v", err)
		}
		if !wantPublished {
			if err := db.Model(&products[i]).Update("published", false).Error; err != nil {
				t.Fatalf("unpublish product %s: %v", products[i].ID, err)
			}
		}
	}
	for i := range variants {
		if err := db.Create(&variants[i]).Error; err != nil {
			t.Fatalf("create variant: %v", err)
		}
	}
	for i := range releases {
		if err := db.Create(&releases[i]).Error; err != nil {
			t.Fatalf("create release: %v", err)
		}
	}
	handler := SparkleAppcast(db, cfg)
	for _, key := range []string{"private-app", "link-app", "hidden-app"} {
		for _, query := range []string{"", "?arch=arm64", "?arch=arm64&limit=100"} {
			req := httptest.NewRequest(http.MethodGet, "/sparkle/"+key+"/appcast.xml"+query, nil)
			rr := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rr)
			c.Request = req
			c.Params = gin.Params{{Key: "productID", Value: key}}
			handler(c)
			if rr.Code != http.StatusNotFound {
				t.Errorf("product %s%s: got %d, want 404 body=%s", key, query, rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "/d/rel_") {
				t.Errorf("product %s%s leaked release download URL: %s", key, query, rr.Body.String())
			}
		}
	}
}

func TestAdminProductSparkleFeedStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openAdminProductsTestDB(t)

	products := []store.Product{
		{ID: "prd_avail", Slug: "mac-avail", Name: "Mac Available", Published: true, AccessMode: ""},
		{ID: "prd_pw", Slug: "mac-pw", Name: "Mac Password", Published: true, AccessMode: accessPassword, PasswordHash: "hash"},
		{ID: "prd_link", Slug: "mac-link", Name: "Mac Link", Published: true, AccessMode: accessLink},
		{ID: "prd_unpub", Slug: "mac-unpub", Name: "Mac Unpublished", Published: false, AccessMode: accessPublic},
		{ID: "prd_ios", Slug: "ios-only", Name: "iOS Only", Published: true, AccessMode: accessPublic},
		{ID: "prd_unpub_var", Slug: "mac-unpub-var", Name: "Mac Unlisted Variant", Published: true, AccessMode: accessPublic},
	}
	for i := range products {
		wantPublished := products[i].Published
		if err := db.Create(&products[i]).Error; err != nil {
			t.Fatalf("create product %s: %v", products[i].ID, err)
		}
		if !wantPublished {
			if err := db.Model(&products[i]).Update("published", false).Error; err != nil {
				t.Fatalf("unpublish product %s: %v", products[i].ID, err)
			}
		}
	}
	variants := []store.Variant{
		{ID: "var_avail", ProductID: "prd_avail", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_pw", ProductID: "prd_pw", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_link", ProductID: "prd_link", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_unpub", ProductID: "prd_unpub", Platform: "macos", Arch: "arm64", Published: true},
		{ID: "var_ios", ProductID: "prd_ios", Platform: "ios", Published: true},
		{ID: "var_unpub_mac", ProductID: "prd_unpub_var", Platform: "macos", Arch: "arm64", Published: false},
	}
	for i := range variants {
		wantPublished := variants[i].Published
		if err := db.Create(&variants[i]).Error; err != nil {
			t.Fatalf("create variant %s: %v", variants[i].ID, err)
		}
		if !wantPublished {
			if err := db.Model(&variants[i]).Update("published", false).Error; err != nil {
				t.Fatalf("unpublish variant %s: %v", variants[i].ID, err)
			}
		}
	}

	type wantCase struct {
		accessMode string
		available  bool
		status     string
		feedURL    string
	}
	cases := map[string]wantCase{
		"prd_avail":     {accessMode: "public", available: true, status: sparkleFeedStatusAvailable, feedURL: "/sparkle/mac-avail/appcast.xml"},
		"prd_pw":        {accessMode: "password", available: false, status: sparkleFeedStatusAccessRestricted},
		"prd_link":      {accessMode: "link", available: false, status: sparkleFeedStatusAccessRestricted},
		"prd_unpub":     {accessMode: "public", available: false, status: sparkleFeedStatusUnpublished},
		"prd_ios":       {accessMode: "public", available: false, status: sparkleFeedStatusNoMacOSVariant},
		"prd_unpub_var": {accessMode: "public", available: false, status: sparkleFeedStatusNoMacOSVariant},
	}

	assertFeed := func(t *testing.T, label string, feed map[string]any, want wantCase) {
		t.Helper()
		if feed["public_available"] != want.available {
			t.Errorf("%s: public_available=%v, want %v", label, feed["public_available"], want.available)
		}
		if feed["status"] != want.status {
			t.Errorf("%s: status=%v, want %q", label, feed["status"], want.status)
		}
		if want.feedURL != "" {
			if feed["feed_url"] != want.feedURL {
				t.Errorf("%s: feed_url=%v, want %q", label, feed["feed_url"], want.feedURL)
			}
			if _, hasReason := feed["reason"]; hasReason {
				t.Errorf("%s: expected empty reason for available feed, got %v", label, feed["reason"])
			}
		} else {
			if _, hasURL := feed["feed_url"]; hasURL {
				t.Errorf("%s: expected no feed_url when unavailable, got %v", label, feed["feed_url"])
			}
			reason, _ := feed["reason"].(string)
			if strings.TrimSpace(reason) == "" {
				t.Errorf("%s: expected non-empty reason when unavailable", label)
			}
		}
	}

	for id, want := range cases {
		payload := performAdminJSONRequest(t, AdminGetProduct(db), http.MethodGet, "/admin/api/products/"+id, gin.Params{{Key: "productID", Value: id}}, nil)
		data := payload["data"].(map[string]any)
		prod := data["product"].(map[string]any)
		if prod["access_mode"] != want.accessMode {
			t.Errorf("AdminGetProduct(%s) access_mode=%v, want %q", id, prod["access_mode"], want.accessMode)
		}
		feed := data["sparkle_feed"].(map[string]any)
		assertFeed(t, "AdminGetProduct("+id+")", feed, want)
	}

	listPayload := performAdminJSONRequest(t, AdminListProducts(db), http.MethodGet, "/admin/api/products", nil, nil)
	items := listPayload["data"].(map[string]any)["items"].([]any)
	if len(items) != len(cases) {
		t.Fatalf("AdminListProducts returned %d items, want %d", len(items), len(cases))
	}
	for _, raw := range items {
		item := raw.(map[string]any)
		id := item["id"].(string)
		want := cases[id]
		if item["access_mode"] != want.accessMode {
			t.Errorf("AdminListProducts(%s) access_mode=%v, want %q", id, item["access_mode"], want.accessMode)
		}
		feed := item["sparkle_feed"].(map[string]any)
		assertFeed(t, "AdminListProducts("+id+")", feed, want)
	}
}

func TestNormalizeSparkleEdSignature(t *testing.T) {
	want := base64.StdEncoding.EncodeToString(make([]byte, 64))
	for _, input := range []string{want, strings.TrimRight(want, "=")} {
		got, err := normalizeSparkleEdSignature(input)
		if err != nil || got != want {
			t.Errorf("normalize %q: got %q, err %v", input, got, err)
		}
	}
	if _, err := normalizeSparkleEdSignature("not-a-signature"); err == nil {
		t.Fatal("expected invalid Sparkle signature to fail")
	}
}
