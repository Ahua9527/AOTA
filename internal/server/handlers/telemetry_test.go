package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestTelemetryEndToEndIOSJourneyFunnelAndTrace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	ipaPath := filepath.Join(t.TempDir(), "app.ipa")
	if err := os.WriteFile(ipaPath, []byte("fake-ipa-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	prod := store.Product{ID: "prd_tel01", Slug: "islate-canary", Name: "iSlate Canary", Published: true}
	variant := store.Variant{ID: "var_tel_ios", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.islate", Published: true}
	rel := store.Release{
		ID: "rel_tel01", VariantID: variant.ID, Version: "0.2.0", Build: 65,
		StoragePath: ipaPath, FileExt: ".ipa", SHA256: strings.Repeat("b", 64),
	}
	for _, rec := range []any{&prod, &variant, &rel} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	g := gin.New()
	g.POST("/events", PostEvent(db))
	g.GET("/udid/profile.mobileconfig", UDIDProfile(db, cfg))
	g.POST("/udid/callback", UDIDCallback(db, cfg))
	g.GET("/products/:productID", ConsumeUDIDClaim(db), func(c *gin.Context) { c.Status(http.StatusOK) })
	g.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	g.GET("/d/:releaseID", Download(db, cfg))
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))
	g.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))

	sid := "ses_ipad_journey_01"
	postEv := func(payload map[string]any, cookies ...*http.Cookie) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Mozilla/5.0 (iPad; CPU OS 18_2 like Mac OS X)")
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /events %v: HTTP %d body=%s", payload["type"], w.Code, w.Body.String())
		}
	}

	// 1-2. Visit & enroll start
	postEv(map[string]any{"type": "visit", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid, "status": "ok"})
	postEv(map[string]any{"type": "bind", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid, "status": "ok"})

	// 3. Download mobileconfig with ?sid=...
	wProf := httptest.NewRecorder()
	reqProf := httptest.NewRequest(http.MethodGet, "/udid/profile.mobileconfig?variant="+variant.ID+"&release="+rel.ID+"&name=QA-iPad&sid="+sid, nil)
	g.ServeHTTP(wProf, reqProf)
	if wProf.Code != http.StatusOK {
		t.Fatalf("UDIDProfile: HTTP %d body=%s", wProf.Code, wProf.Body.String())
	}
	mNonce := regexp.MustCompile(`nonce=([a-f0-9]+)`).FindStringSubmatch(wProf.Body.String())
	if len(mNonce) != 2 {
		t.Fatalf("nonce not found in mobileconfig: %s", wProf.Body.String())
	}
	nonce := mNonce[1]

	// 4. iOS Profile Service callback (no browser cookies!)
	udid := "00008140-0011223344556677"
	cbBody := `<plist><dict><key>UDID</key><string>` + udid + `</string><key>PRODUCT</key><string>iPad14,5</string><key>VERSION</key><string>18.2</string><key>CHALLENGE</key><string>` + nonce + `</string></dict></plist>`
	wCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodPost, "/udid/callback?nonce="+nonce, strings.NewReader(cbBody))
	reqCB.Header.Set("User-Agent", "Profile/1.0")
	g.ServeHTTP(wCB, reqCB)
	if wCB.Code != http.StatusMovedPermanently {
		t.Fatalf("UDIDCallback: HTTP %d body=%s", wCB.Code, wCB.Body.String())
	}
	loc, err := url.Parse(wCB.Header().Get("Location"))
	if err != nil || loc.Query().Get("udid_claim") == "" {
		t.Fatalf("unexpected callback redirect Location: %q", wCB.Header().Get("Location"))
	}

	// 5. Browser consumes udid_claim -> sets persistent aota_udid_device cookie
	wClaim := httptest.NewRecorder()
	reqClaim := httptest.NewRequest(http.MethodGet, loc.RequestURI(), nil)
	reqClaim.AddCookie(&http.Cookie{Name: telemetrySessionCookie, Value: sid})
	g.ServeHTTP(wClaim, reqClaim)
	if wClaim.Code != http.StatusFound {
		t.Fatalf("ConsumeUDIDClaim: HTTP %d", wClaim.Code)
	}
	var devCookie *http.Cookie
	for _, ck := range wClaim.Result().Cookies() {
		if ck.Name == registeredDeviceCookie {
			devCookie = ck
		}
	}
	if devCookie == nil {
		t.Fatal("expected aota_udid_device cookie after claim")
	}

	var dev store.IOSDevice
	if err := db.Where("ud_id = ?", udid).First(&dev).Error; err != nil {
		t.Fatalf("device not persisted: %v", err)
	}

	// 6. Simulate Apple registration & resign telemetry events
	recordTelemetryEvent(db, store.Event{
		Type: "apple.register_ok", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID,
		SessionID: sid, DeviceID: dev.ID, Status: "ok", DurationMs: 45000, Ts: time.Now(),
	})
	recordTelemetryEvent(db, store.Event{
		Type: "resign", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID,
		DeviceID: dev.ID, SessionID: sid, Status: "ok", DurationMs: 12000,
		Extra: encodeExtraJSON(map[string]any{"device_ids": []string{dev.ID}}), Ts: time.Now(),
	})

	// 7. Install click (with registered cookie)
	postEv(map[string]any{"type": "install", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid, "status": "ok"}, devCookie)

	// 8. Cookie-less appstored fetches manifest.plist?sid=...
	wMan := httptest.NewRecorder()
	reqMan := httptest.NewRequest(http.MethodGet, "/ios/"+rel.ID+"/manifest.plist?sid="+sid, nil)
	reqMan.Header.Set("User-Agent", "appstored/1.0 iOS/18.2 model/iPad14,5")
	g.ServeHTTP(wMan, reqMan)
	if wMan.Code != http.StatusOK {
		t.Fatalf("IOSManifest: HTTP %d body=%s", wMan.Code, wMan.Body.String())
	}
	if cc := wMan.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store on manifest.plist, got %q", cc)
	}
	if !strings.Contains(wMan.Body.String(), "/d/"+rel.ID+"?sid="+sid) {
		t.Fatalf("expected manifest download URL to propagate sid, got: %s", wMan.Body.String())
	}

	// 9. Cookie-less appstored downloads IPA via /d/:releaseID?sid=...
	wDL := httptest.NewRecorder()
	reqDL := httptest.NewRequest(http.MethodGet, "/d/"+rel.ID+"?sid="+sid, nil)
	reqDL.Header.Set("User-Agent", "appstored/1.0 iOS/18.2 model/iPad14,5")
	g.ServeHTTP(wDL, reqDL)
	if wDL.Code != http.StatusOK {
		t.Fatalf("Download: HTTP %d body=%s", wDL.Code, wDL.Body.String())
	}
	if cc := wDL.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store on local download, got %q", cc)
	}

	// 10. User taps "Unable to Verify App" feedback in release page
	postEv(map[string]any{
		"type": "install.issue_feedback", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID,
		"session_id": sid, "status": "feedback", "error_code": "unverified_app",
		"extra": map[string]any{"code": "unverified_app", "note": "deleted and reinstalled, then worked", "phase": "done"},
	}, devCookie)

	// 11. Repeat visit after download must not regress last_stage below download_start
	postEv(map[string]any{"type": "visit", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid, "status": "ok"}, devCookie)

	// Second session: blocked in WeChat webview
	sid2 := "ses_wechat_blocked02"
	postEv(map[string]any{"type": "visit", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid2, "status": "ok"})
	postEv(map[string]any{"type": "page.blocked", "product_id": prod.ID, "variant_id": variant.ID, "release_id": rel.ID, "session_id": sid2, "status": "blocked", "error_code": "webview"})

	// Verify Summary API
	wSum := httptest.NewRecorder()
	g.ServeHTTP(wSum, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?product_id=islate-canary&days=7", nil))
	if wSum.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d body=%s", wSum.Code, wSum.Body.String())
	}
	var sumEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Window struct {
				TotalSessions int `json:"total_sessions"`
				TotalEvents   int `json:"total_events"`
			} `json:"window"`
			Funnel []telemetryFunnelStep `json:"funnel"`
			Lat    struct {
				AdminApproval telemetryLatencyStat `json:"admin_approval"`
				Resign        telemetryLatencyStat `json:"resign"`
			} `json:"latencies"`
			Blockers []telemetryBucket `json:"blockers"`
			Feedback struct {
				Total  int                     `json:"total"`
				ByCode []telemetryBucket       `json:"by_code"`
				Recent []telemetryFeedbackItem `json:"recent"`
			} `json:"feedback"`
			RecentSessions []telemetrySessionSummary `json:"recent_sessions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wSum.Body.Bytes(), &sumEnv); err != nil || !sumEnv.OK {
		t.Fatalf("decode summary: err=%v body=%s", err, wSum.Body.String())
	}
	if sumEnv.Data.Window.TotalSessions != 2 {
		t.Fatalf("expected 2 total_sessions, got %d", sumEnv.Data.Window.TotalSessions)
	}
	stepCounts := map[string]int{}
	for _, s := range sumEnv.Data.Funnel {
		stepCounts[s.Key] = s.Sessions
	}
	for k, want := range map[string]int{
		"page_view": 2, "enroll_start": 1, "udid_bound": 1, "apple_registered": 1,
		"resigned": 1, "install_click": 1, "manifest_fetch": 1, "download_start": 1,
	} {
		if stepCounts[k] != want {
			t.Errorf("funnel[%s].sessions = %d, want %d", k, stepCounts[k], want)
		}
	}
	if sumEnv.Data.Lat.AdminApproval.MedianMs != 45000 || sumEnv.Data.Lat.Resign.MedianMs != 12000 {
		t.Fatalf("unexpected latencies: %+v", sumEnv.Data.Lat)
	}
	if len(sumEnv.Data.Blockers) != 1 || sumEnv.Data.Blockers[0].Code != "webview" {
		t.Fatalf("unexpected blockers: %+v", sumEnv.Data.Blockers)
	}
	if sumEnv.Data.Feedback.Total != 1 || len(sumEnv.Data.Feedback.Recent) != 1 || sumEnv.Data.Feedback.Recent[0].DeviceName != "QA-iPad" {
		t.Fatalf("unexpected feedback: %+v", sumEnv.Data.Feedback)
	}
	outcomes := map[string]string{}
	lastStages := map[string]string{}
	for _, rs := range sumEnv.Data.RecentSessions {
		outcomes[rs.SessionID] = rs.Outcome
		lastStages[rs.SessionID] = rs.LastStage
	}
	if outcomes[sid] != "issue" || outcomes[sid2] != "blocked" {
		t.Fatalf("unexpected session outcomes: %+v", outcomes)
	}
	if lastStages[sid] != "download_start" {
		t.Fatalf("repeat visit regressed last_stage: got %q, want download_start", lastStages[sid])
	}

	// Verify Trace API by UDID stitches browser, profile service, cookie-less manifest/download, and feedback together!
	wTrace := httptest.NewRecorder()
	g.ServeHTTP(wTrace, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?udid="+udid, nil))
	if wTrace.Code != http.StatusOK {
		t.Fatalf("trace: HTTP %d body=%s", wTrace.Code, wTrace.Body.String())
	}
	var traceEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Device struct {
				ID   string `json:"id"`
				UDID string `json:"udid"`
			} `json:"device"`
			FeedbackCodes []string `json:"feedback_codes"`
			Events        []struct {
				Type      string `json:"type"`
				DeviceID  string `json:"device_id"`
				SessionID string `json:"session_id"`
			} `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wTrace.Body.Bytes(), &traceEnv); err != nil || !traceEnv.OK {
		t.Fatalf("decode trace: err=%v body=%s", err, wTrace.Body.String())
	}
	if traceEnv.Data.Device.ID != dev.ID {
		t.Fatalf("expected device %s, got %+v", dev.ID, traceEnv.Data.Device)
	}
	seenTypes := map[string]bool{}
	for _, ev := range traceEnv.Data.Events {
		seenTypes[ev.Type] = true
		if (ev.Type == "manifest.fetch" || ev.Type == "download") && ev.DeviceID != dev.ID {
			t.Errorf("cookie-less %s did not correlate to device %s (got %q)", ev.Type, dev.ID, ev.DeviceID)
		}
	}
	for _, wantType := range []string{
		"visit", "bind", "udid.profile_served", "udid.callback_ok", "device.pending",
		"udid.claim_ok", "apple.register_ok", "resign", "install", "manifest.fetch",
		"download", "install.issue_feedback",
	} {
		if !seenTypes[wantType] {
			t.Errorf("trace missing event type %q; got %+v", wantType, seenTypes)
		}
	}
	if len(traceEnv.Data.FeedbackCodes) != 1 || traceEnv.Data.FeedbackCodes[0] != "unverified_app" {
		t.Fatalf("unexpected feedback_codes: %+v", traceEnv.Data.FeedbackCodes)
	}
}

func TestTelemetryNonIOSPlatformAndErrorCapture(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	prod := store.Product{ID: "prd_and01", Slug: "droid", Name: "Droid", Published: true}
	vIOS := store.Variant{ID: "var_ios_err", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.ios", Published: true}
	vAnd := store.Variant{ID: "var_and_01", ProductID: prod.ID, Platform: "android", Identifier: "com.example.and", Published: true}
	rIOS := store.Release{ID: "rel_ios_err", VariantID: vIOS.ID, Version: "1.0", Build: 1, StoragePath: "/nonexistent/missing.ipa", FileExt: ".ipa"}
	for _, rec := range []any{&prod, &vIOS, &vAnd, &rIOS} {
		_ = db.Create(rec).Error
	}

	g := gin.New()
	g.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	g.GET("/d/:releaseID", Download(db, cfg))
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))
	g.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))

	// Non-iOS UA hitting manifest -> 403 + manifest.fetch failed
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/ios/"+rIOS.ID+"/manifest.plist?sid=ses_desktop_err1", nil)
	req1.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)")
	g.ServeHTTP(w1, req1)
	if w1.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w1.Code)
	}

	// Missing local file -> 404 + download.failed (and 0 download events)
	w2 := httptest.NewRecorder()
	g.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/d/"+rIOS.ID+"?sid=ses_desktop_err1", nil))
	if w2.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w2.Code)
	}
	var dlCount int64
	db.Model(&store.Event{}).Where("type = ?", "download").Count(&dlCount)
	if dlCount != 0 {
		t.Fatalf("expected 0 download events for missing file, got %d", dlCount)
	}

	// Trace without identifier -> 400
	w3 := httptest.NewRecorder()
	g.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace", nil))
	if w3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty trace query, got %d", w3.Code)
	}

	// Trace for unknown UDID returns empty events (must not scan entire table)
	wUnknown := httptest.NewRecorder()
	g.ServeHTTP(wUnknown, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?udid=00000000-NONEXISTENT", nil))
	if wUnknown.Code != http.StatusOK {
		t.Fatalf("unknown udid trace: HTTP %d body=%s", wUnknown.Code, wUnknown.Body.String())
	}
	var unknownEnv struct {
		Data struct {
			Total  int   `json:"total"`
			Events []any `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wUnknown.Body.Bytes(), &unknownEnv); err != nil {
		t.Fatalf("decode unknown trace: %v", err)
	}
	if unknownEnv.Data.Total != 0 || len(unknownEnv.Data.Events) != 0 {
		t.Fatalf("unknown UDID leaked unrelated events: total=%d len=%d", unknownEnv.Data.Total, len(unknownEnv.Data.Events))
	}

	// Platform=android omits iOS-only funnel steps
	w4 := httptest.NewRecorder()
	g.ServeHTTP(w4, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?platform=android&days=7", nil))
	if w4.Code != http.StatusOK {
		t.Fatalf("summary android: HTTP %d", w4.Code)
	}
	var env struct {
		Data struct {
			Funnel []telemetryFunnelStep `json:"funnel"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w4.Body.Bytes(), &env)
	if len(env.Data.Funnel) != 3 {
		t.Fatalf("expected 3 non-iOS funnel steps (page_view, install_click, download_start), got %+v", env.Data.Funnel)
	}
}

func TestTelemetryDeliveryUploadChannelsStorageAndDownloadSources(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	cfg.Server.PrivateS3 = true
	cfg.Server.LANCache.Origin = "https://lan.example.com"
	cfg.Server.LANCache.OfficeNetworks = []string{"10.0.0.0/8"}

	// Configure private S3 settings in DB.
	settings := store.SystemSettings{
		ID:          "default",
		StorageType: "s3",
		S3Endpoint:  "https://s3.example.com",
		S3Bucket:    "aota-builds",
		S3AccessKey: "ak",
		S3SecretKey: "sk",
	}
	if err := db.Save(&settings).Error; err != nil {
		t.Fatalf("save settings: %v", err)
	}

	prod := store.Product{ID: "prd_del01", Slug: "del-app", Name: "Delivery App", Published: true}
	vIOS := store.Variant{ID: "var_del_ios", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.del", Published: true}
	vMac := store.Variant{ID: "var_del_mac", ProductID: prod.ID, Platform: "macos", Identifier: "com.example.del.mac", Published: true}
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)
	sha3 := strings.Repeat("c", 64)
	// relSynced: uploaded via lan_cache, already synced to S3 -> downloadable from lan_cache + s3
	relSynced := store.Release{
		ID: "rel_synced", VariantID: vIOS.ID, Version: "1.0.0", Build: 10, SizeBytes: 10 << 20,
		SHA256: sha1, StoragePath: "s3://uploads/prd_del01/var_del_ios/rel_synced/app.ipa", LANOnly: false,
	}
	// relPending: uploaded via lan_cache, still LAN-only -> downloadable from lan_cache ONLY
	relPending := store.Release{
		ID: "rel_pending", VariantID: vIOS.ID, Version: "1.0.1", Build: 11, SizeBytes: 12 << 20,
		SHA256: sha2, StoragePath: "s3://uploads/prd_del01/var_del_ios/rel_pending/app.ipa", LANOnly: true,
	}
	// relDirect: uploaded via direct_s3 straight to S3 -> downloadable from lan_cache + s3
	relDirect := store.Release{
		ID: "rel_direct", VariantID: vMac.ID, Version: "2.0.0", Build: 20, SizeBytes: 50 << 20,
		SHA256: sha3, StoragePath: "s3://uploads/prd_del01/var_del_mac/rel_direct/app.dmg", LANOnly: false,
	}
	// relLocal: stored on primary server local disk -> downloadable from local ONLY
	relLocal := store.Release{
		ID: "rel_local", VariantID: vMac.ID, Version: "1.9.0", Build: 19, SizeBytes: 20 << 20,
		SHA256: strings.Repeat("d", 64), StoragePath: "uploads/prd_del01/var_del_mac/rel_local/app.dmg", LANOnly: false,
	}
	for _, rec := range []any{&prod, &vIOS, &vMac, &relSynced, &relPending, &relDirect, &relLocal} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	now := time.Now()
	events := []store.Event{
		{
			Type: "upload", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relSynced.ID, Status: "ok", DurationMs: 2000, UA: "aota-cli/0.7.0",
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "lan_cache", "upload_source": "cli", "upload_mode": "smart", "storage_target": "lan_cache", "lan_only": true, "transfer_ms": 1500}),
			Ts:    now.Add(-30 * time.Minute),
		},
		{
			Type: "upload.s3_synced", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relSynced.ID, Status: "ok", DurationMs: 18000,
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "lan_cache", "storage_target": "s3", "storage_state": "s3_and_lan_cache"}),
			Ts:    now.Add(-29*time.Minute - 42*time.Second),
		},
		{
			Type: "upload", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relPending.ID, Status: "ok", DurationMs: 4000, UA: "aota-cli/0.7.0",
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "lan_cache", "upload_source": "cli", "upload_mode": "smart", "storage_target": "lan_cache", "lan_only": true}),
			Ts:    now.Add(-15 * time.Minute),
		},
		{
			Type: "upload", ProductID: prod.ID, VariantID: vMac.ID, ReleaseID: relDirect.ID, Status: "ok", DurationMs: 10000, UA: "aota-cli/0.7.0",
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "direct_s3", "upload_source": "cli", "upload_mode": "plain", "storage_target": "s3", "lan_only": false}),
			Ts:    now.Add(-10 * time.Minute),
		},
		{
			Type: "upload", ProductID: prod.ID, VariantID: vMac.ID, ReleaseID: relLocal.ID, Status: "ok", DurationMs: 20000, UA: "Mozilla/5.0 AppleWebKit/537.36",
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "server", "upload_source": "admin_web", "upload_mode": "smart", "storage_target": "local", "lan_only": false}),
			Ts:    now.Add(-8 * time.Minute),
		},
		{
			// Deleted release upload event should report deleted=true and empty download_sources
			Type: "upload", ProductID: prod.ID, VariantID: vMac.ID, ReleaseID: "rel_deleted_gone", Status: "ok", UA: "curl/8.0",
			Extra: encodeExtraJSON(map[string]any{"upload_channel": "server", "upload_source": "api", "storage_target": "s3", "size_bytes": 1024}),
			Ts:    now.Add(-25 * time.Minute),
		},
		// Actual user downloads across channels
		{
			Type: "download", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relSynced.ID, SessionID: "ses_dl_lan_1", Status: "ok",
			Extra: encodeExtraJSON(map[string]any{"channel": "lan"}), Ts: now.Add(-5 * time.Minute),
		},
		{
			Type: "download", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relSynced.ID, SessionID: "ses_dl_lan_2", Status: "ok",
			Extra: encodeExtraJSON(map[string]any{"channel": "lan"}), Ts: now.Add(-4 * time.Minute),
		},
		{
			Type: "download", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: relSynced.ID, SessionID: "ses_dl_s3_1", Status: "ok",
			Extra: encodeExtraJSON(map[string]any{"channel": "s3"}), Ts: now.Add(-3 * time.Minute),
		},
		{
			Type: "download", ProductID: prod.ID, VariantID: vMac.ID, ReleaseID: relLocal.ID, SessionID: "ses_dl_local_1", Status: "ok",
			Extra: encodeExtraJSON(map[string]any{"channel": "local"}), Ts: now.Add(-2 * time.Minute),
		},
	}
	if err := db.Create(&events).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	g := gin.New()
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))

	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?product="+prod.ID+"&days=7", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Window struct {
				TotalEvents   int `json:"total_events"`
				TotalSessions int `json:"total_sessions"`
			} `json:"window"`
			Delivery       telemetryDeliverySummary  `json:"delivery"`
			RecentSessions []telemetrySessionSummary `json:"recent_sessions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode summary: %v", err)
	}

	// Upload / s3_synced events must NOT inflate visitor sessions or funnel event count.
	if resp.Data.Window.TotalEvents != 4 || resp.Data.Window.TotalSessions != 4 {
		t.Fatalf("expected 4 download events / 4 sessions, got %+v", resp.Data.Window)
	}

	del := resp.Data.Delivery
	if del.Config.StorageType != "s3" || !del.Config.PrivateS3 || !del.Config.LANCacheEnabled {
		t.Fatalf("unexpected delivery config: %+v", del.Config)
	}
	if strings.Join(del.Config.DefaultDownloadSources, ",") != "lan_cache,s3" {
		t.Fatalf("expected default download sources [lan_cache, s3], got %v", del.Config.DefaultDownloadSources)
	}
	if del.Uploads.Total != 5 || del.Uploads.S3Synced != 1 || del.Uploads.LANOnlyPending != 1 {
		t.Fatalf("unexpected upload totals: total=%d synced=%d pending=%d", del.Uploads.Total, del.Uploads.S3Synced, del.Uploads.LANOnlyPending)
	}
	if del.Uploads.S3SyncLatency.Samples != 1 || del.Uploads.S3SyncLatency.MedianMs != 18000 {
		t.Fatalf("unexpected S3 sync latency: %+v", del.Uploads.S3SyncLatency)
	}
	if del.Uploads.Duration.Samples != 4 || del.Uploads.Duration.MedianMs != 7000 {
		t.Fatalf("unexpected upload duration stats: %+v", del.Uploads.Duration)
	}
	// Speeds: relSynced = 10 MiB / 2s = 5 MiB/s, relPending = 12 MiB / 4s = 3 MiB/s,
	// relDirect = 50 MiB / 10s = 5 MiB/s, relLocal = 20 MiB / 20s = 1 MiB/s -> median = 4 MiB/s
	if del.Uploads.Speed.Samples != 4 || del.Uploads.Speed.MedianBps != 4<<20 {
		t.Fatalf("unexpected upload speed stats: %+v (want samples=4 median=%d)", del.Uploads.Speed, 4<<20)
	}
	if del.Uploads.S3SyncSpeed.Samples != 1 || del.Uploads.S3SyncSpeed.MedianBps != computeSpeedBps(10<<20, 18000) {
		t.Fatalf("unexpected S3 sync speed stats: %+v", del.Uploads.S3SyncSpeed)
	}
	perfByChan := map[string]telemetryChannelPerf{}
	for _, p := range del.Uploads.ByChannelPerf {
		perfByChan[p.Code] = p
	}
	if p := perfByChan["lan_cache"]; p.Duration.MedianMs != 3000 || p.Speed.MedianBps != 4<<20 {
		t.Fatalf("unexpected lan_cache channel perf: %+v", p)
	}
	if p := perfByChan["direct_s3"]; p.Duration.MedianMs != 10000 || p.Speed.MedianBps != 5<<20 {
		t.Fatalf("unexpected direct_s3 channel perf: %+v", p)
	}
	if del.Downloads.Total != 4 {
		t.Fatalf("expected 4 downloads, got %d", del.Downloads.Total)
	}

	// Verify upload channel buckets
	upCh := map[string]int{}
	for _, b := range del.Uploads.ByChannel {
		upCh[b.Code] = b.Count
	}
	if upCh["lan_cache"] != 2 || upCh["direct_s3"] != 1 || upCh["server"] != 2 {
		t.Fatalf("unexpected upload channels: %+v", upCh)
	}

	// Verify download channel buckets
	dlCh := map[string]int{}
	for _, b := range del.Downloads.ByChannel {
		dlCh[b.Code] = b.Count
	}
	if dlCh["lan"] != 2 || dlCh["s3"] != 1 || dlCh["local"] != 1 {
		t.Fatalf("unexpected download channels: %+v", dlCh)
	}

	// Verify per-release download_sources and storage_state
	byRel := map[string]telemetryUploadRecord{}
	for _, r := range del.Uploads.Recent {
		byRel[r.ReleaseID] = r
	}
	if got := byRel[relSynced.ID]; got.StorageState != "s3_and_lan_cache" || !got.S3Synced || got.S3SyncMs != 18000 ||
		got.DurationMs != 2000 || got.SpeedBps != 5<<20 || got.TransferMs != 1500 || got.S3SyncSpeedBps != computeSpeedBps(10<<20, 18000) ||
		strings.Join(got.DownloadSources, ",") != "lan_cache,s3" || got.DownloadsTotal != 3 ||
		got.DownloadsByChannel["lan"] != 2 || got.DownloadsByChannel["s3"] != 1 {
		t.Fatalf("unexpected synced release record: %+v", got)
	}
	if got := byRel[relPending.ID]; got.StorageState != "lan_cache_only" || got.S3Synced ||
		strings.Join(got.DownloadSources, ",") != "lan_cache" {
		t.Fatalf("unexpected LAN-only release record: %+v", got)
	}
	if got := byRel[relDirect.ID]; got.UploadChannel != "direct_s3" || got.StorageTarget != "s3" ||
		got.StorageState != "s3_and_lan_cache" || strings.Join(got.DownloadSources, ",") != "lan_cache,s3" {
		t.Fatalf("unexpected direct S3 release record: %+v", got)
	}
	if got := byRel[relLocal.ID]; got.UploadChannel != "server" || got.UploadSource != "admin_web" ||
		got.StorageTarget != "local" || got.StorageState != "local" ||
		strings.Join(got.DownloadSources, ",") != "local" || got.DownloadsByChannel["local"] != 1 {
		t.Fatalf("unexpected local release record: %+v", got)
	}
	if got := byRel["rel_deleted_gone"]; !got.Deleted || got.StorageState != "deleted" || len(got.DownloadSources) != 0 {
		t.Fatalf("unexpected deleted release record: %+v", got)
	}

	// Verify recent_sessions carry download_channel
	sessChan := map[string]string{}
	for _, s := range resp.Data.RecentSessions {
		sessChan[s.SessionID] = s.DownloadChannel
	}
	if sessChan["ses_dl_lan_1"] != "lan" || sessChan["ses_dl_s3_1"] != "s3" || sessChan["ses_dl_local_1"] != "local" {
		t.Fatalf("unexpected session download channels: %+v", sessChan)
	}
}

func TestAdminTelemetrySummaryFiltersAutomatedBots(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	cfg := config.Default()

	prod := store.Product{ID: "prd_bot1", Slug: "bot-app", Name: "Bot App", Published: true}
	variant := store.Variant{ID: "var_bot1", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.bot", Published: true}
	rel := store.Release{ID: "rel_bot1", VariantID: variant.ID, Version: "1.0.0", Build: 1, StoragePath: "uploads/a.ipa"}
	for _, rec := range []any{&prod, &variant, &rel} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	now := time.Now()
	seed := []store.Event{
		{Type: "visit", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID, SessionID: "ses_human_01", Status: "ok", UA: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X)", IP: "1.2.3.4", Ts: now.Add(-5 * time.Minute)},
		{Type: "download", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID, SessionID: "ses_human_01", Status: "ok", UA: "com.apple.appstored/1.0 iOS/18.7", IP: "1.2.3.4", Extra: `{"channel":"s3"}`, Ts: now.Add(-4 * time.Minute)},
		{Type: "manifest.fetch", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID, Status: "failed", ErrorCode: "NON_IOS_UA", UA: "curl/8.7.1", IP: "5.6.7.8", Ts: now.Add(-3 * time.Minute)},
		{Type: "download.failed", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID, Status: "failed", ErrorCode: "LAN_ONLY_UPLOADING", UA: "curl/8.7.1", IP: "5.6.7.9", Ts: now.Add(-2 * time.Minute)},
		{Type: "download", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID, Status: "ok", UA: "DingTalkBot-LinkService/1.0", IP: "9.9.9.9", Extra: `{"channel":"s3"}`, Ts: now.Add(-1 * time.Minute)},
	}
	for i := range seed {
		if err := db.Create(&seed[i]).Error; err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	g := gin.New()
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))

	type summaryResp struct {
		OK   bool `json:"ok"`
		Data struct {
			Window struct {
				TotalEvents       int  `json:"total_events"`
				TotalSessions     int  `json:"total_sessions"`
				FilteredBotEvents int  `json:"filtered_bot_events"`
				IncludeBots       bool `json:"include_bots"`
			} `json:"window"`
			Failures []telemetryBucket `json:"failures"`
		} `json:"data"`
	}

	// Default: bots/scripts filtered out
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=7", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("summary status = %d", w.Code)
	}
	var def summaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &def); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if def.Data.Window.FilteredBotEvents != 3 || def.Data.Window.IncludeBots {
		t.Fatalf("expected 3 filtered bot events with include_bots=false, got %+v", def.Data.Window)
	}
	if def.Data.Window.TotalEvents != 2 || def.Data.Window.TotalSessions != 1 || len(def.Data.Failures) != 0 {
		t.Fatalf("expected 2 human events, 1 session, 0 failures; got %+v failures=%+v", def.Data.Window, def.Data.Failures)
	}

	// With include_bots=1: all events included
	w2 := httptest.NewRecorder()
	g.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=7&include_bots=1", nil))
	var inc summaryResp
	if err := json.Unmarshal(w2.Body.Bytes(), &inc); err != nil {
		t.Fatalf("decode include_bots: %v", err)
	}
	if !inc.Data.Window.IncludeBots || inc.Data.Window.FilteredBotEvents != 3 || inc.Data.Window.TotalEvents != 5 || len(inc.Data.Failures) != 2 {
		t.Fatalf("expected all 5 events and 2 failure buckets with include_bots=1, got %+v failures=%+v", inc.Data.Window, inc.Data.Failures)
	}
}

func TestConsumeUDIDClaimIdempotentReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	now := time.Now()

	dev := store.IOSDevice{ID: "dev_replay01", UDID: "00008132-001E05063C03001C", DeviceName: "iPad Test"}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create device: %v", err)
	}
	claimTok := strings.Repeat("a", 64)
	exp := now.Add(10 * time.Minute)
	nonce := store.UDIDNonce{
		Nonce:          "nonce_replay01",
		VariantID:      "var_ios",
		ReleaseID:      "rel_ios",
		SessionID:      "ses_replay01",
		DeviceID:       dev.ID,
		Used:           true,
		ClaimTokenHash: deviceTokenHash(claimTok),
		ClaimUsed:      false,
		ClaimExpiresAt: &exp,
		CreatedAt:      now.Add(-5 * time.Second),
	}
	if err := db.Create(&nonce).Error; err != nil {
		t.Fatalf("create nonce: %v", err)
	}

	g := gin.New()
	g.GET("/products/:productID", ConsumeUDIDClaim(db), func(c *gin.Context) { c.Status(http.StatusOK) })

	// 1. First claim succeeds and sets registeredDeviceCookie.
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/products/demo?udid_claim="+claimTok, nil)
	g.ServeHTTP(w1, req1)
	if w1.Code != http.StatusFound {
		t.Fatalf("first claim status = %d, want 302", w1.Code)
	}
	var devCookie *http.Cookie
	for _, ck := range w1.Result().Cookies() {
		if ck.Name == registeredDeviceCookie && ck.Value != "" {
			devCookie = ck
		}
	}
	if devCookie == nil {
		t.Fatalf("expected %s cookie from first claim", registeredDeviceCookie)
	}

	// 2. Replay from the same bound device (carrying the cookie) must NOT record udid.claim_failed.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/products/demo?udid_claim="+claimTok, nil)
	req2.AddCookie(devCookie)
	g.ServeHTTP(w2, req2)
	if w2.Code != http.StatusFound {
		t.Fatalf("replay claim status = %d, want 302", w2.Code)
	}
	var failCount int64
	db.Model(&store.Event{}).Where("type = ?", "udid.claim_failed").Count(&failCount)
	if failCount != 0 {
		t.Fatalf("expected 0 udid.claim_failed on idempotent replay, got %d", failCount)
	}

	// 3. Replay without the device cookie STILL records udid.claim_failed.
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/products/demo?udid_claim="+claimTok, nil)
	g.ServeHTTP(w3, req3)
	db.Model(&store.Event{}).Where("type = ?", "udid.claim_failed").Count(&failCount)
	if failCount != 1 {
		t.Fatalf("expected 1 udid.claim_failed for unbound replay, got %d", failCount)
	}
}
