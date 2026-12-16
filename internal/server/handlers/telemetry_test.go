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
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db))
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
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db))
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
