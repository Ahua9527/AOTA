package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestAppleClientCacheReuseRotationAndBound(t *testing.T) {
	resetAppleClientCache()
	t.Cleanup(resetAppleClientCache)

	pemA := makeTestApplePEM(t)
	pemB := makeTestApplePEM(t)

	c1, err := getCachedAppleClient("KEY1", "ISS1", pemA, "TEAM1")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := getCachedAppleClient("KEY1", "ISS1", pemA, "TEAM1")
	if err != nil {
		t.Fatal(err)
	}
	if c1 != c2 {
		t.Fatal("expected identical credentials to reuse cached *apple.Client")
	}

	// Rotating any credential field immediately produces a fresh client.
	cKeyChanged, err := getCachedAppleClient("KEY2", "ISS1", pemA, "TEAM1")
	if err != nil || cKeyChanged == c1 {
		t.Fatalf("expected fresh client on keyID change: same=%v err=%v", cKeyChanged == c1, err)
	}
	cPEMChanged, err := getCachedAppleClient("KEY1", "ISS1", pemB, "TEAM1")
	if err != nil || cPEMChanged == c1 {
		t.Fatalf("expected fresh client on privateKey change: same=%v err=%v", cPEMChanged == c1, err)
	}

	// Inserting more than maxAppleClientCacheEntries keeps the cache bounded.
	for i := 0; i < maxAppleClientCacheEntries+6; i++ {
		if _, err := getCachedAppleClient(fmt.Sprintf("KEY_%d", i), "ISS", pemA, "TEAM"); err != nil {
			t.Fatal(err)
		}
	}
	appleClientCache.mu.Lock()
	cacheLen := len(appleClientCache.entries)
	appleClientCache.mu.Unlock()
	if cacheLen > maxAppleClientCacheEntries {
		t.Fatalf("cache exceeded bound: got %d, max %d", cacheLen, maxAppleClientCacheEntries)
	}
}

func TestBatchRegisterDevicesToAppleBatchLookupConcurrencyFallbackAnd429(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origBackoff := appleRateLimitBaseBackoff
	appleRateLimitBaseBackoff = 15 * time.Millisecond
	t.Cleanup(func() {
		appleRateLimitBaseBackoff = origBackoff
		resetAppleClientCache()
	})

	setupDB := func(t *testing.T, pemKey string) *store.SystemSettings {
		t.Helper()
		return &store.SystemSettings{
			AppleKeyID:      "KEY_BATCH",
			AppleIssuerID:   "ISS_BATCH",
			ApplePrivateKey: pemKey,
			AppleTeamID:     "TEAM_BATCH",
		}
	}

	t.Run("batch ListDevices lookup and bounded concurrency", func(t *testing.T) {
		resetAppleClientCache()
		var listCalls, findCalls, postCalls atomic.Int64
		var activePosts, maxActivePosts atomic.Int64
		appleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/devices" {
				if r.URL.Query().Get("filter[udid]") != "" {
					findCalls.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
					return
				}
				listCalls.Add(1)
				// Pre-populate 3 existing devices on Apple.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{"id": "APPLE_EXIST_0", "attributes": map[string]string{"udid": "00008140-0000000000000000"}},
						{"id": "APPLE_EXIST_1", "attributes": map[string]string{"udid": "00008140-0000000000000001"}},
						{"id": "APPLE_EXIST_2", "attributes": map[string]string{"udid": "00008140-0000000000000002"}},
					},
				})
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1/devices" {
				cur := activePosts.Add(1)
				for {
					prev := maxActivePosts.Load()
					if cur <= prev || maxActivePosts.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer activePosts.Add(-1)
				postCalls.Add(1)
				time.Sleep(25 * time.Millisecond)

				var body struct {
					Data struct {
						Attributes struct {
							UDID string `json:"udid"`
						} `json:"attributes"`
					} `json:"data"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"id":         "APPLE_NEW_" + body.Data.Attributes.UDID,
						"attributes": map[string]string{"udid": body.Data.Attributes.UDID},
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer appleSrv.Close()

		u, _ := url.Parse(appleSrv.URL)
		origTr := http.DefaultTransport
		http.DefaultTransport = &testAppleTransport{target: u, base: appleSrv.Client().Transport}
		defer func() { http.DefaultTransport = origTr }()

		db := openHandlerTestDB(t)
		s := setupDB(t, makeTestApplePEM(t))
		_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
			"apple_key_id": s.AppleKeyID, "apple_issuer_id": s.AppleIssuerID,
			"apple_private_key": s.ApplePrivateKey, "apple_team_id": s.AppleTeamID,
		}).Error

		var reqIDs []string
		// 10 unregistered devices (0..2 already on Apple, 3..9 new) + 1 already registered in DB + 1 missing ID.
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("dev_%02d", i)
			reqIDs = append(reqIDs, id)
			_ = db.Create(&store.IOSDevice{ID: id, UDID: fmt.Sprintf("00008140-%016d", i), DeviceName: fmt.Sprintf("Dev %d", i)}).Error
		}
		_ = db.Create(&store.IOSDevice{ID: "dev_already", UDID: "00008140-9999999999999999", DeviceName: "Already", AppleRegistered: true, AppleDeviceID: "APPLE_PRE"}).Error
		reqIDs = append(reqIDs, "dev_already", "dev_missing")

		r := gin.New()
		r.POST("/admin/api/apple/devices/batch-register", BatchRegisterDevicesToApple(db, config.Default()))
		payload, _ := json.Marshal(map[string]any{"device_ids": reqIDs})
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/apple/devices/batch-register", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}

		var resp struct {
			OK   bool `json:"ok"`
			Data struct {
				SuccessCount int              `json:"success_count"`
				FailCount    int              `json:"fail_count"`
				Results      []map[string]any `json:"results"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Data.SuccessCount != 11 || resp.Data.FailCount != 1 || len(resp.Data.Results) != 12 {
			t.Fatalf("unexpected counts: %+v", resp.Data)
		}
		// Exact request ordering preserved.
		for i, wantID := range reqIDs {
			if resp.Data.Results[i]["device_id"] != wantID {
				t.Fatalf("result[%d] device_id=%v, want %s", i, resp.Data.Results[i]["device_id"], wantID)
			}
		}
		if resp.Data.Results[0]["apple_device_id"] != "APPLE_EXIST_0" {
			t.Fatalf("expected existing Apple ID for dev_00, got %+v", resp.Data.Results[0])
		}
		if resp.Data.Results[10]["message"] != "Device already registered" {
			t.Fatalf("expected already-registered message for dev_already, got %+v", resp.Data.Results[10])
		}
		if resp.Data.Results[11]["success"] != false || resp.Data.Results[11]["error"] != "Device not found" {
			t.Fatalf("expected missing device error, got %+v", resp.Data.Results[11])
		}
		if listCalls.Load() != 1 || findCalls.Load() != 0 || postCalls.Load() != 7 {
			t.Fatalf("HTTP calls: list=%d find=%d post=%d (want 1, 0, 7)", listCalls.Load(), findCalls.Load(), postCalls.Load())
		}
		if maxActivePosts.Load() < 2 || maxActivePosts.Load() > batchAppleRegisterWorkers {
			t.Fatalf("expected bounded concurrency in [2,%d], got peak=%d", batchAppleRegisterWorkers, maxActivePosts.Load())
		}
	})

	t.Run("ListDevices failure falls back to FindDeviceByUDID", func(t *testing.T) {
		resetAppleClientCache()
		var findCalls, postCalls atomic.Int64
		appleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/devices" {
				if udid := r.URL.Query().Get("filter[udid]"); udid != "" {
					findCalls.Add(1)
					if strings.HasSuffix(udid, "0000") {
						_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "FOUND_0", "attributes": map[string]string{"udid": udid}}}})
					} else {
						_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
					}
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"status":"500","code":"INTERNAL","detail":"list unavailable"}]}`))
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1/devices" {
				postCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "CREATED_FB"}})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer appleSrv.Close()

		u, _ := url.Parse(appleSrv.URL)
		origTr := http.DefaultTransport
		http.DefaultTransport = &testAppleTransport{target: u, base: appleSrv.Client().Transport}
		defer func() { http.DefaultTransport = origTr }()

		db := openHandlerTestDB(t)
		s := setupDB(t, makeTestApplePEM(t))
		_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
			"apple_key_id": s.AppleKeyID, "apple_issuer_id": s.AppleIssuerID,
			"apple_private_key": s.ApplePrivateKey, "apple_team_id": s.AppleTeamID,
		}).Error

		var reqIDs []string
		for i := 0; i < 4; i++ {
			id := fmt.Sprintf("dev_fb_%d", i)
			reqIDs = append(reqIDs, id)
			_ = db.Create(&store.IOSDevice{ID: id, UDID: fmt.Sprintf("00008140-%016d", i), DeviceName: "FB"}).Error
		}
		r := gin.New()
		r.POST("/admin/api/apple/devices/batch-register", BatchRegisterDevicesToApple(db, config.Default()))
		payload, _ := json.Marshal(map[string]any{"device_ids": reqIDs})
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/apple/devices/batch-register", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if findCalls.Load() != 4 || postCalls.Load() != 3 {
			t.Fatalf("expected fallback find=4 post=3, got find=%d post=%d", findCalls.Load(), postCalls.Load())
		}
	})

	t.Run("Apple HTTP 429 throttle recovers cleanly and preserves partial successes", func(t *testing.T) {
		resetAppleClientCache()
		var rateLimitedCount atomic.Int64
		var activePosts atomic.Int64
		var mu sync.Mutex
		attemptsByUDID := map[string]int{}

		appleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/devices" {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1/devices" {
				cur := activePosts.Add(1)
				defer activePosts.Add(-1)
				time.Sleep(15 * time.Millisecond)

				var body struct {
					Data struct {
						Attributes struct {
							UDID string `json:"udid"`
						} `json:"attributes"`
					} `json:"data"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				udid := body.Data.Attributes.UDID

				mu.Lock()
				attemptsByUDID[udid]++
				att := attemptsByUDID[udid]
				mu.Unlock()

				// Device 9 permanently returns 429; concurrent burst (cur > 1) or first attempt on devices 2..4 returns transient 429.
				if strings.HasSuffix(udid, "0009") || cur > 1 || (att == 1 && (strings.HasSuffix(udid, "0002") || strings.HasSuffix(udid, "0003"))) {
					rateLimitedCount.Add(1)
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"errors":[{"status":"429","code":"RATE_LIMIT_EXCEEDED","detail":"Too many requests"}]}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "APPLE_OK_" + udid}})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer appleSrv.Close()

		u, _ := url.Parse(appleSrv.URL)
		origTr := http.DefaultTransport
		http.DefaultTransport = &testAppleTransport{target: u, base: appleSrv.Client().Transport}
		defer func() { http.DefaultTransport = origTr }()

		db := openHandlerTestDB(t)
		s := setupDB(t, makeTestApplePEM(t))
		_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
			"apple_key_id": s.AppleKeyID, "apple_issuer_id": s.AppleIssuerID,
			"apple_private_key": s.ApplePrivateKey, "apple_team_id": s.AppleTeamID,
		}).Error

		var reqIDs []string
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("dev_429_%d", i)
			reqIDs = append(reqIDs, id)
			_ = db.Create(&store.IOSDevice{ID: id, UDID: fmt.Sprintf("00008140-%016d", i), DeviceName: "Dev"}).Error
		}
		r := gin.New()
		r.POST("/admin/api/apple/devices/batch-register", BatchRegisterDevicesToApple(db, config.Default()))
		payload, _ := json.Marshal(map[string]any{"device_ids": reqIDs})
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/apple/devices/batch-register", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Data struct {
				SuccessCount int              `json:"success_count"`
				FailCount    int              `json:"fail_count"`
				Results      []map[string]any `json:"results"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rateLimitedCount.Load() == 0 {
			t.Fatal("expected test to exercise HTTP 429 throttle path")
		}
		if resp.Data.SuccessCount != 9 || resp.Data.FailCount != 1 {
			t.Fatalf("expected 9 recovered successes + 1 permanent 429 failure, got ok=%d fail=%d results=%+v",
				resp.Data.SuccessCount, resp.Data.FailCount, resp.Data.Results)
		}
		if resp.Data.Results[9]["success"] != false {
			t.Fatalf("expected permanently throttled dev_429_9 to fail, got %+v", resp.Data.Results[9])
		}
		var persistedCount int64
		db.Model(&store.IOSDevice{}).Where("apple_registered = ?", true).Count(&persistedCount)
		if persistedCount != 9 {
			t.Fatalf("expected 9 succeeded devices persisted in DB, got %d", persistedCount)
		}
	})
}
