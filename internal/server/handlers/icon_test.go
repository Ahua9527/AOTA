package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"howett.net/plist"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func makeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeTestIPA(t *testing.T, plistObj map[string]any, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	plistBytes, err := plist.Marshal(plistObj, plist.XMLFormat)
	if err != nil {
		t.Fatalf("marshal plist: %v", err)
	}
	pw, err := zw.Create("Payload/Demo.app/Info.plist")
	if err != nil {
		t.Fatalf("create Info.plist: %v", err)
	}
	if _, err := pw.Write(plistBytes); err != nil {
		t.Fatalf("write Info.plist: %v", err)
	}
	for name, content := range files {
		fw, err := zw.Create("Payload/Demo.app/" + name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestProductIconServesStoredFile(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)

	db := openHandlerTestDB(t)
	product := store.Product{
		ID:        "prd_icon",
		Slug:      "icon-suite",
		Name:      "Icon Suite",
		IconPath:  filepath.ToSlash(filepath.Join("uploads", "prd_icon", "icon.png")),
		Published: true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(product.IconPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	want := makeTestPNG(t, 64, 64, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	if err := os.WriteFile(product.IconPath, want, 0o644); err != nil {
		t.Fatalf("write icon: %v", err)
	}

	r := gin.New()
	r.GET("/icon/products/:productID", ProductIcon(db))

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/"+product.ID, nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected Access-Control-Allow-Origin *, got %q", got)
	}
	if got := rr.Header().Get("Cache-Control"); got != "public, no-cache" {
		t.Fatalf("expected Cache-Control public, no-cache, got %q", got)
	}
	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag header")
	}
	if !bytes.Equal(rr.Body.Bytes(), want) {
		t.Fatalf("icon body mismatch: got %d bytes, want %d bytes", rr.Body.Len(), len(want))
	}

	rr304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/icon/products/"+product.ID, nil)
	req304.Header.Set("If-None-Match", etag)
	r.ServeHTTP(rr304, req304)
	if rr304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified for matching ETag, got %d", rr304.Code)
	}
}

func TestExtractIPAIconPrefersHighestResolutionIncludingIPad(t *testing.T) {
	smallIcon := makeTestPNG(t, 120, 120, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	largeIPadIcon := makeTestPNG(t, 152, 152, color.RGBA{R: 0, G: 200, B: 80, A: 255})

	ipa := makeTestIPA(t, map[string]any{
		"CFBundleDisplayName":        "Demo",
		"CFBundleIdentifier":         "com.example.demo",
		"CFBundleShortVersionString": "1.0.0",
		"CFBundleVersion":            "10",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{
				"CFBundleIconFiles": []string{"AppIcon60x60"},
			},
		},
		"CFBundleIcons~ipad": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{
				"CFBundleIconFiles": []string{"AppIcon76x76"},
			},
		},
	}, map[string][]byte{
		"AppIcon60x60@2x.png":      smallIcon,
		"AppIcon76x76@2x~ipad.png": largeIPadIcon,
	})

	zr, err := zip.NewReader(bytes.NewReader(ipa), int64(len(ipa)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	parsed, err := parseIPAFromZip(zr, "Demo.ipa", int64(len(ipa)))
	if err != nil {
		t.Fatalf("parseIPAFromZip: %v", err)
	}
	dataURL, _ := parsed["icon_base64"].(string)
	if dataURL == "" {
		t.Fatal("expected icon_base64 from IPA")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode icon_base64: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode png config: %v", err)
	}
	if cfg.Width != 152 || cfg.Height != 152 {
		t.Fatalf("expected highest-res 152x152 iPad icon, got %dx%d", cfg.Width, cfg.Height)
	}
}

func TestSmartUploadIconPolicyAndEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)

	db := openHandlerTestDB(t)
	cfg := &config.Config{}
	cfg.Server.DataDir = t.TempDir()

	product := store.Product{
		ID:        "prd_policy",
		Slug:      "policy-app",
		Name:      "Policy App",
		Published: true,
	}
	vIOS := store.Variant{ID: "var_ios", ProductID: product.ID, Platform: "ios", Identifier: "com.example.policy", Published: true}
	vAndroid := store.Variant{ID: "var_and", ProductID: product.ID, Platform: "android", Identifier: "com.example.policy", Published: true}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	if err := db.Create(&vIOS).Error; err != nil {
		t.Fatalf("create ios variant: %v", err)
	}
	if err := db.Create(&vAndroid).Error; err != nil {
		t.Fatalf("create android variant: %v", err)
	}

	r := gin.New()
	r.POST("/upload", Upload(db, cfg))
	r.PUT("/admin/api/products/:productID/icon", AdminUploadProductIcon(db))
	r.POST("/admin/api/products/:productID/icon/refresh", AdminRefreshProductIcon(db, cfg))
	r.GET("/icon/products/:productID", ProductIcon(db))

	iconRed := makeTestPNG(t, 64, 64, color.RGBA{R: 220, G: 30, B: 30, A: 255})
	iconBlue := makeTestPNG(t, 128, 128, color.RGBA{R: 30, G: 90, B: 220, A: 255})
	iconGreen := makeTestPNG(t, 96, 96, color.RGBA{R: 30, G: 180, B: 60, A: 255})
	iconCustomJPEG := makeTestJPEG(t, 80, 80, color.RGBA{R: 240, G: 190, B: 20, A: 255})

	uploadPkg := func(variantID, filename string, pkgBytes []byte, extraFields map[string]string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("variant_id", variantID)
		_ = mw.WriteField("version", "1.0.0")
		for k, v := range extraFields {
			_ = mw.WriteField(k, v)
		}
		fw, err := mw.CreateFormFile("app_file", filename)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		_, _ = fw.Write(pkgBytes)
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("upload %s (%s): status=%d body=%s", variantID, filename, rr.Code, rr.Body.String())
		}
	}

	readCurrentIcon := func() ([]byte, string, store.Product) {
		t.Helper()
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/"+product.ID, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET icon: status=%d", rr.Code)
		}
		var p store.Product
		if err := db.Where("id = ?", product.ID).First(&p).Error; err != nil {
			t.Fatalf("load product: %v", err)
		}
		return rr.Body.Bytes(), rr.Header().Get("ETag"), p
	}

	ipaRed := makeTestIPA(t, map[string]any{
		"CFBundleDisplayName":        "Policy",
		"CFBundleIdentifier":         "com.example.policy",
		"CFBundleShortVersionString": "1.0.0",
		"CFBundleVersion":            "1",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{"CFBundleIconFiles": []string{"AppIcon60x60"}},
		},
	}, map[string][]byte{"AppIcon60x60@2x.png": iconRed})

	ipaBlue := makeTestIPA(t, map[string]any{
		"CFBundleDisplayName":        "Policy",
		"CFBundleIdentifier":         "com.example.policy",
		"CFBundleShortVersionString": "1.0.1",
		"CFBundleVersion":            "2",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{"CFBundleIconFiles": []string{"AppIcon60x60"}},
		},
	}, map[string][]byte{"AppIcon60x60@2x.png": iconBlue})

	// 1. First upload on iOS variant establishes icon & ownership.
	uploadPkg(vIOS.ID, "app-1.ipa", ipaRed, map[string]string{
		"build":       "1",
		"icon_base64": base64.StdEncoding.EncodeToString(iconRed),
	})
	gotBytes, etag1, p := readCurrentIcon()
	if !bytes.Equal(gotBytes, iconRed) || p.IconVariantID != vIOS.ID || p.IconCustom {
		t.Fatalf("after upload 1: expected red icon owned by %s (custom=false), got len=%d owner=%q custom=%v", vIOS.ID, len(gotBytes), p.IconVariantID, p.IconCustom)
	}

	// 2. Subsequent upload on the SAME owning variant auto-refreshes icon via ParsedIcon / smart-upload or extractUploadIcon.
	p2 := plainUploadParams(uploadTarget{Product: p, Variant: vIOS}, uploadFields{})
	p2.ParsedIcon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconBlue)
	if extracted := extractUploadIcon(t.Context(), p2, "", ".ipa"); !bytes.Equal(extracted, iconBlue) {
		t.Fatalf("same-variant upload should auto-refresh icon, got len=%d", len(extracted))
	}
	// Apply via actual upload so DB + cache reflect Build 2 IPA.
	uploadPkg(vIOS.ID, "app-2.ipa", ipaBlue, map[string]string{
		"build":       "2",
		"icon_base64": base64.StdEncoding.EncodeToString(iconBlue),
	})
	gotBytes, etag2, p := readCurrentIcon()
	if !bytes.Equal(gotBytes, iconBlue) || etag2 == etag1 {
		t.Fatalf("after upload 2: expected blue icon with new ETag, got len=%d etag1=%s etag2=%s", len(gotBytes), etag1, etag2)
	}

	// 3. Upload on a DIFFERENT variant preserves owning variant's icon unless update_icon=true.
	pOther := plainUploadParams(uploadTarget{Product: p, Variant: vAndroid}, uploadFields{})
	pOther.ParsedIcon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconGreen)
	if extracted := extractUploadIcon(t.Context(), pOther, "", ".apk"); len(extracted) != 0 {
		t.Fatalf("non-owning variant upload without update_icon must preserve current icon, got %d bytes", len(extracted))
	}
	pOtherForce := plainUploadParams(uploadTarget{Product: p, Variant: vAndroid}, uploadFields{UpdateIcon: true})
	pOtherForce.ParsedIcon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconGreen)
	if extracted := extractUploadIcon(t.Context(), pOtherForce, "", ".apk"); !bytes.Equal(extracted, iconGreen) {
		t.Fatalf("non-owning variant upload with update_icon=true should replace icon, got %d bytes", len(extracted))
	}

	// 4. Reject invalid icon upload.
	{
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("icon", "bad.html")
		_, _ = fw.Write([]byte("<html>not an image</html>"))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPut, "/admin/api/products/"+product.ID+"/icon", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "INVALID_ICON") {
			t.Fatalf("expected 400 INVALID_ICON, got %d %s", rr.Code, rr.Body.String())
		}
	}

	// 5. Upload custom JPEG icon -> normalized to PNG, sets IconCustom=true, invalidates cache.
	{
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("icon", "custom.jpg")
		_, _ = fw.Write(iconCustomJPEG)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPut, "/admin/api/products/"+product.ID+"/icon", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT custom icon: status=%d body=%s", rr.Code, rr.Body.String())
		}
		var env struct {
			OK   bool `json:"ok"`
			Data struct {
				IconCustom bool `json:"icon_custom"`
				Width      int  `json:"width"`
				Height     int  `json:"height"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil || !env.OK || !env.Data.IconCustom || env.Data.Width != 80 || env.Data.Height != 80 {
			t.Fatalf("unexpected custom icon response: %s", rr.Body.String())
		}
	}
	gotBytes, etagCustom, p := readCurrentIcon()
	if cfgImg, format, err := image.DecodeConfig(bytes.NewReader(gotBytes)); err != nil || format != "png" || cfgImg.Width != 80 {
		t.Fatalf("expected normalized 80x80 PNG, got format=%s cfg=%+v err=%v", format, cfgImg, err)
	}
	if !p.IconCustom || p.IconVariantID != "" || etagCustom == etag2 {
		t.Fatalf("expected IconCustom=true, empty IconVariantID, new ETag; got custom=%v owner=%q etag=%s", p.IconCustom, p.IconVariantID, etagCustom)
	}

	// 6. Same-variant upload must NOT overwrite custom icon unless update_icon=true.
	pCustomGuard := plainUploadParams(uploadTarget{Product: p, Variant: vIOS}, uploadFields{})
	pCustomGuard.ParsedIcon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconRed)
	if extracted := extractUploadIcon(t.Context(), pCustomGuard, "", ".ipa"); len(extracted) != 0 {
		t.Fatalf("normal upload must not overwrite custom icon, got %d bytes", len(extracted))
	}
	pCustomOverride := plainUploadParams(uploadTarget{Product: p, Variant: vIOS}, uploadFields{UpdateIcon: true})
	pCustomOverride.ParsedIcon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconRed)
	if extracted := extractUploadIcon(t.Context(), pCustomOverride, "", ".ipa"); !bytes.Equal(extracted, iconRed) {
		t.Fatalf("update_icon=true must override custom icon, got %d bytes", len(extracted))
	}

	// 7. Refresh from latest release re-extracts Build 2 (128x128 blue PNG), clears IconCustom, and invalidates HTTP cache.
	{
		req := httptest.NewRequest(http.MethodPost, "/admin/api/products/"+product.ID+"/icon/refresh", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("POST refresh icon: status=%d body=%s", rr.Code, rr.Body.String())
		}
		var env struct {
			OK   bool `json:"ok"`
			Data struct {
				IconCustom bool   `json:"icon_custom"`
				Platform   string `json:"platform"`
				Build      int64  `json:"build"`
				Width      int    `json:"width"`
				Height     int    `json:"height"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil || !env.OK || env.Data.IconCustom || env.Data.Build != 2 || env.Data.Width != 128 || env.Data.Height != 128 {
			t.Fatalf("unexpected refresh response: %s", rr.Body.String())
		}
	}
	gotBytes, etagRefreshed, p := readCurrentIcon()
	if !bytes.Equal(gotBytes, iconBlue) || p.IconCustom || p.IconVariantID != vIOS.ID || etagRefreshed == etagCustom {
		t.Fatalf("after refresh: expected 128x128 blue icon, custom=false, owner=%s, new ETag; got len=%d custom=%v owner=%q", vIOS.ID, len(gotBytes), p.IconCustom, p.IconVariantID)
	}
}

func makeNoisyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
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
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode noisy png: %v", err)
	}
	return buf.Bytes()
}

func TestOversizedIconDownscaledOnWriteAndServe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)

	// 1. Direct normalization downscales 1024x1024 -> 256x256 and 1024x512 -> 256x128.
	large := makeNoisyPNG(t, 1024, 1024)
	out, w, h, ok := normalizeRasterIconPNG(large)
	if !ok || w != maxProductIconDim || h != maxProductIconDim {
		t.Fatalf("expected 256x256 normalized icon, got ok=%v %dx%d", ok, w, h)
	}
	if len(out) >= len(large)/4 {
		t.Fatalf("expected downscaled icon to be much smaller than %d bytes, got %d", len(large), len(out))
	}
	rect := makeNoisyPNG(t, 1024, 512)
	_, rw, rh, rok := normalizeRasterIconPNG(rect)
	if !rok || rw != maxProductIconDim || rh != maxProductIconDim/2 {
		t.Fatalf("expected 256x128 aspect-preserved icon, got ok=%v %dx%d", rok, rw, rh)
	}

	// 2. Legacy oversized icon already stored on disk is downscaled on serve.
	db := openHandlerTestDB(t)
	product := store.Product{
		ID:        "prd_bigicon",
		Slug:      "big-icon",
		Name:      "Big Icon",
		IconPath:  filepath.ToSlash(filepath.Join("uploads", "prd_bigicon", "icon.png")),
		Published: true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(product.IconPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(product.IconPath, large, 0o644); err != nil {
		t.Fatalf("write legacy icon: %v", err)
	}

	r := gin.New()
	r.GET("/icon/products/:productID", ProductIcon(db))

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/"+product.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(rr.Body.Bytes()))
	if err != nil || format != "png" || cfg.Width != maxProductIconDim || cfg.Height != maxProductIconDim {
		t.Fatalf("expected served icon to be 256x256 png, got format=%s cfg=%+v err=%v", format, cfg, err)
	}
	if rr.Body.Len() >= len(large)/4 {
		t.Fatalf("expected served icon to be much smaller than %d bytes, got %d", len(large), rr.Body.Len())
	}
}

func TestProductIconS3RoundTripAndDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)

	var mu sync.Mutex
	objects := map[string][]byte{}
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/icons-bucket/")
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[key] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(data)
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   s3Srv.URL,
		"s3_bucket":     "icons-bucket",
		"s3_access_key": "ak",
		"s3_secret_key": "sk",
	}).Error

	p := store.Product{ID: "prd_s3icon", Slug: "s3-icon", Name: "S3 Icon", Published: true}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	want := makeTestPNG(t, 48, 48, color.RGBA{R: 12, G: 160, B: 90, A: 255})
	iconPath, w, h, size, err := writeProductIcon(db, p.ID, "", "", true, want)
	if err != nil {
		t.Fatalf("writeProductIcon S3: %v", err)
	}
	if iconPath != "s3://uploads/prd_s3icon/icon.png" || w != 48 || h != 48 || size != int64(len(want)) {
		t.Fatalf("unexpected writeProductIcon result: path=%q %dx%d size=%d", iconPath, w, h, size)
	}

	router := gin.New()
	router.GET("/icon/products/:productID", ProductIcon(db))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/icon/products/"+p.ID, nil))
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), want) {
		t.Fatalf("GET S3 icon failed: status=%d len=%d", rr.Code, rr.Body.Len())
	}

	p.IconPath = iconPath
	if err := deleteProductCascade(db, p); err != nil {
		t.Fatalf("deleteProductCascade: %v", err)
	}
	mu.Lock()
	_, stillThere := objects["uploads/prd_s3icon/icon.png"]
	mu.Unlock()
	if stillThere {
		t.Fatal("expected S3 icon object to be deleted with product")
	}
}

func makePaddedTestIPA(t *testing.T, payloadMB int, icon []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	plistBytes, err := plist.Marshal(map[string]any{
		"CFBundleDisplayName":        "RangeApp",
		"CFBundleIdentifier":         "com.example.rangeapp",
		"CFBundleShortVersionString": "1.0.0",
		"CFBundleVersion":            "7",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{
				"CFBundleIconFiles": []string{"AppIcon60x60"},
			},
		},
	}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	pw, err := zw.Create("Payload/RangeApp.app/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = pw.Write(plistBytes)

	iw, err := zw.Create("Payload/RangeApp.app/AppIcon60x60@2x.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = iw.Write(icon)

	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte((i*37 + 13) & 0xff)
	}
	bw, err := zw.CreateHeader(&zip.FileHeader{Name: "Payload/RangeApp.app/RangeApp", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < payloadMB; i++ {
		_, _ = bw.Write(chunk)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAdminRefreshProductIconS3RangeZeroDisk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	wantIcon := makeTestPNG(t, 120, 120, color.RGBA{R: 35, G: 140, B: 235, A: 255})
	ipa := makePaddedTestIPA(t, 12, wantIcon)

	var rangeReqs, fullGets, bytesSent atomic.Int64
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(ipa)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		if strings.HasPrefix(rng, "bytes=") {
			rangeReqs.Add(1)
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			s, _ := strconv.Atoi(parts[0])
			e, _ := strconv.Atoi(parts[1])
			if e >= len(ipa) {
				e = len(ipa) - 1
			}
			slice := ipa[s : e+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(ipa)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			n, _ := w.Write(slice)
			bytesSent.Add(int64(n))
			return
		}
		fullGets.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(ipa)))
		n, _ := w.Write(ipa)
		bytesSent.Add(int64(n))
	}))
	defer s3Srv.Close()

	db := openHandlerTestDB(t)
	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "local",
		"s3_endpoint":   s3Srv.URL,
		"s3_bucket":     "bucket",
		"s3_access_key": "ak",
		"s3_secret_key": "sk",
	}).Error

	p := store.Product{ID: "prd_s3range", Slug: "s3-range", Name: "S3 Range", Published: true}
	v := store.Variant{ID: "var_s3range", ProductID: p.ID, Platform: "ios", Identifier: "com.example.rangeapp", Published: true}
	rel := store.Release{
		ID: "rel_s3range", VariantID: v.ID, Version: "1.0.0", Build: 7,
		FileName: "RangeApp.ipa", FileExt: ".ipa",
		StoragePath: "s3://uploads/rangeapp.ipa", SizeBytes: int64(len(ipa)),
	}
	for _, rec := range []any{&p, &v, &rel} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := gin.New()
	r.POST("/admin/api/products/:productID/icon/refresh", AdminRefreshProductIcon(db, config.Default()))
	r.GET("/icon/products/:productID", ProductIcon(db))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/products/"+p.ID+"/icon/refresh", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("refresh status=%d body=%s", rr.Code, rr.Body.String())
	}
	if fullGets.Load() != 0 {
		t.Fatalf("expected 0 full S3 GETs, got %d", fullGets.Load())
	}
	if rangeReqs.Load() < 1 || rangeReqs.Load() > 4 {
		t.Fatalf("expected 1-4 Range GETs, got %d", rangeReqs.Load())
	}
	if bytesSent.Load() >= 2<<20 {
		t.Fatalf("expected < 2 MiB transferred for 12 MiB IPA, got %d bytes", bytesSent.Load())
	}
	if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected 0 temp files written to disk, got %d (err=%v)", len(entries), err)
	}

	// Verify extracted icon matches exact PNG dimensions.
	iconRR := httptest.NewRecorder()
	r.ServeHTTP(iconRR, httptest.NewRequest(http.MethodGet, "/icon/products/"+p.ID, nil))
	if iconRR.Code != http.StatusOK || !bytes.Equal(iconRR.Body.Bytes(), wantIcon) {
		t.Fatalf("served icon mismatch: status=%d len=%d want=%d", iconRR.Code, iconRR.Body.Len(), len(wantIcon))
	}
}

func TestAdminRefreshProductIconS3RangeFallbacks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wantIcon := makeTestPNG(t, 96, 96, color.RGBA{R: 200, G: 70, B: 40, A: 255})
	ipa := makePaddedTestIPA(t, 2, wantIcon)

	for _, mode := range []string{"reject405", "full200", "mid_range_drop"} {
		t.Run(mode, func(t *testing.T) {
			withUploadWorkdir(t)
			var rangeAttempts, fallbackGets atomic.Int64
			s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", strconv.Itoa(len(ipa)))
					w.WriteHeader(http.StatusOK)
					return
				}
				rng := r.Header.Get("Range")
				if rng != "" {
					n := rangeAttempts.Add(1)
					switch mode {
					case "reject405":
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					case "full200":
						w.Header().Set("Content-Length", strconv.Itoa(len(ipa)))
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(ipa)
						return
					case "mid_range_drop":
						parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
						s, _ := strconv.Atoi(parts[0])
						e, _ := strconv.Atoi(parts[1])
						if e >= len(ipa) {
							e = len(ipa) - 1
						}
						slice := ipa[s : e+1]
						if n == 2 {
							if hj, ok := w.(http.Hijacker); ok {
								if conn, buf, err := hj.Hijack(); err == nil {
									_, _ = fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
										s, e, len(ipa), len(slice))
									_, _ = buf.Write(slice[:min(512, len(slice))])
									_ = buf.Flush()
									_ = conn.Close()
									return
								}
							}
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(ipa)))
						w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(slice)
						return
					}
				}
				fallbackGets.Add(1)
				w.Header().Set("Content-Length", strconv.Itoa(len(ipa)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(ipa)
			}))
			defer s3Srv.Close()

			db := openHandlerTestDB(t)
			_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
				"storage_type":  "local",
				"s3_endpoint":   s3Srv.URL,
				"s3_bucket":     "bucket",
				"s3_access_key": "ak",
				"s3_secret_key": "sk",
			}).Error

			p := store.Product{ID: "prd_fb_" + mode, Slug: "fb-" + mode, Name: "FB", Published: true}
			v := store.Variant{ID: "var_fb_" + mode, ProductID: p.ID, Platform: "ios", Identifier: "com.example.rangeapp", Published: true}
			rel := store.Release{
				ID: "rel_fb_" + mode, VariantID: v.ID, Version: "1.0.0", Build: 7,
				FileName: "RangeApp.ipa", FileExt: ".ipa",
				StoragePath: "s3://uploads/rangeapp.ipa", SizeBytes: int64(len(ipa)),
			}
			for _, rec := range []any{&p, &v, &rel} {
				if err := db.Create(rec).Error; err != nil {
					t.Fatal(err)
				}
			}

			r := gin.New()
			r.POST("/admin/api/products/:productID/icon/refresh", AdminRefreshProductIcon(db, config.Default()))
			r.GET("/icon/products/:productID", ProductIcon(db))

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/admin/api/products/"+p.ID+"/icon/refresh", bytes.NewBufferString(`{}`))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: expected fallback to succeed with 200, got %d %s", mode, rr.Code, rr.Body.String())
			}
			if fallbackGets.Load() != 1 {
				t.Fatalf("%s: expected 1 fallback full GET, got %d", mode, fallbackGets.Load())
			}
			iconRR := httptest.NewRecorder()
			r.ServeHTTP(iconRR, httptest.NewRequest(http.MethodGet, "/icon/products/"+p.ID, nil))
			if iconRR.Code != http.StatusOK || !bytes.Equal(iconRR.Body.Bytes(), wantIcon) {
				t.Fatalf("%s: icon mismatch after fallback: status=%d len=%d", mode, iconRR.Code, iconRR.Body.Len())
			}
		})
	}
}
