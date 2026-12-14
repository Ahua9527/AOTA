package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestAddIOSDeviceValidationAndNoOrphanOnAppleFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()

	if err := db.Create(&store.Product{ID: "prd_1", Slug: "app", Name: "App", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.Variant{ID: "var_ios", ProductID: "prd_1", Platform: "ios", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.Variant{ID: "var_and", ProductID: "prd_1", Platform: "android", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.IOSDevice{ID: "dev_exist", UDID: "00008140-001122334455AABB", DeviceName: "Existing"}).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.POST("/admin/api/ios_devices", AddIOSDevice(db, cfg))

	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/ios_devices", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}

	if w := post(`{"udid":"bad","device_name":"Test"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid udid: got %d %s", w.Code, w.Body.String())
	}
	if w := post(`{"udid":"00008140-0011223344556677","device_name":"   "}`); w.Code != http.StatusBadRequest {
		t.Fatalf("blank name: got %d %s", w.Code, w.Body.String())
	}
	// Case-insensitive duplicate UDID check.
	if w := post(`{"udid":"00008140-001122334455aabb","device_name":"Dup"}`); w.Code != http.StatusConflict {
		t.Fatalf("duplicate udid: got %d %s", w.Code, w.Body.String())
	}
	// Non-iOS variant rejected.
	if w := post(`{"udid":"00008140-0011223344556677","device_name":"Test","variant_id":"var_and"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("non-ios variant: got %d %s", w.Code, w.Body.String())
	}
	// Apple API not configured must fail cleanly without leaving orphan DB rows.
	if w := post(`{"udid":"00008140-0011223344556677","device_name":"QA iPhone","variant_id":"var_ios"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "APPLE_NOT_CONFIGURED") {
		t.Fatalf("unconfigured apple: got %d %s", w.Code, w.Body.String())
	}

	var devCount, bindCount int64
	db.Model(&store.IOSDevice{}).Where("ud_id = ?", "00008140-0011223344556677").Count(&devCount)
	db.Model(&store.DeviceAppBinding{}).Where("ud_id = ?", "00008140-0011223344556677").Count(&bindCount)
	if devCount != 0 || bindCount != 0 {
		t.Fatalf("expected no orphan rows after Apple failure, got devices=%d bindings=%d", devCount, bindCount)
	}
}

func TestAdminListIOSDevicesUnregisteredFilterAndModelName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&store.IOSDevice{ID: "dev_reg", UDID: "00008140-1111111111111111", DeviceName: "Reg", Model: "iPhone17,1", AppleRegistered: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.IOSDevice{ID: "dev_pend", UDID: "00008140-2222222222222222", DeviceName: "Pend", Model: "iPhone17,1", AppleRegistered: false}).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/admin/api/ios_devices", AdminListIOSDevices(db))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/ios_devices?unregistered=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Total int64 `json:"total"`
			Items []struct {
				ID        string `json:"id"`
				ModelName string `json:"model_name"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Data.Total != 1 || len(resp.Data.Items) != 1 || resp.Data.Items[0].ID != "dev_pend" || resp.Data.Items[0].ModelName != "iPhone 16 Pro" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestUDIDProfileRequiresNameAndRecordsPendingEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	if err := db.Create(&store.Product{ID: "prd_1", Slug: "islate", Name: "iSlate", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.Variant{ID: "var_1", ProductID: "prd_1", Platform: "ios", Published: true}).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
	r.POST("/udid/callback", UDIDCallback(db, cfg))

	// Missing name is rejected with 400.
	wMissing := httptest.NewRecorder()
	r.ServeHTTP(wMissing, httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant=var_1", nil))
	if wMissing.Code != http.StatusBadRequest {
		t.Fatalf("missing name: expected 400, got %d", wMissing.Code)
	}

	// Valid name issues profile and callback records device.pending event.
	wProf := httptest.NewRecorder()
	r.ServeHTTP(wProf, httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant=var_1&name=QA%20iPhone", nil))
	if wProf.Code != http.StatusOK {
		t.Fatalf("profile failed: %d %s", wProf.Code, wProf.Body.String())
	}
	var nonce store.UDIDNonce
	if err := db.First(&nonce).Error; err != nil {
		t.Fatal(err)
	}

	plist := `<?xml version="1.0"?><plist><dict><key>UDID</key><string>00008140-3333333333333333</string><key>PRODUCT</key><string>iPhone17,1</string><key>VERSION</key><string>18.2</string></dict></plist>`
	wCb := httptest.NewRecorder()
	r.ServeHTTP(wCb, httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+nonce.Nonce, strings.NewReader(plist)))
	if wCb.Code != http.StatusMovedPermanently {
		t.Fatalf("callback failed: %d %s", wCb.Code, wCb.Body.String())
	}

	var ev store.Event
	if err := db.Where("type = ?", "device.pending").First(&ev).Error; err != nil {
		t.Fatalf("expected device.pending event: %v", err)
	}
	if ev.VariantID != "var_1" || !strings.Contains(ev.Extra, `"device_name":"QA iPhone"`) || !strings.Contains(ev.Extra, `"udid":"00008140-3333333333333333"`) {
		t.Fatalf("unexpected device.pending event: %+v", ev)
	}
}
