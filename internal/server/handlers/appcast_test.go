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
	variant := store.Variant{ID: "var_private_macos", ProductID: "prd_private", Platform: "macos", Published: true}
	products := []store.Product{
		{ID: "prd_private", Slug: "private-app", Name: "Private", Published: true, AccessMode: "password"},
		{ID: "prd_hidden", Slug: "hidden-app", Name: "Hidden", Published: false},
	}
	for i := range products {
		if err := db.Create(&products[i]).Error; err != nil {
			t.Fatalf("create product: %v", err)
		}
	}
	if err := db.Create(&variant).Error; err != nil {
		t.Fatalf("create variant: %v", err)
	}
	handler := SparkleAppcast(db, cfg)
	for _, key := range []string{"private-app", "hidden-app"} {
		req := httptest.NewRequest(http.MethodGet, "/sparkle/"+key+"/appcast.xml", nil)
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = req
		c.Params = gin.Params{{Key: "productID", Value: key}}
		handler(c)
		if rr.Code != http.StatusNotFound {
			t.Errorf("product %s: got %d, want 404", key, rr.Code)
		}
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
