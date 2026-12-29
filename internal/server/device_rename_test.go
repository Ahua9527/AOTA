package server_test

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestAdminRenameDeviceHTTPAndPropagation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	// Enable read/telemetry caching so we explicitly verify GORM update invalidation.
	handlers.ConfigureDBReadCache(db, 30*time.Second)

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	cfg.Auth.AdminTokens = []string{"admin-secret"}

	g := gin.New()
	server.RegisterRoutes(g, db, cfg)

	now := time.Now().UTC().Truncate(time.Second)
	prod := store.Product{ID: "prd_devrename", Slug: "dev-rename-app", Name: "Dev Rename App", Published: true}
	variant := store.Variant{ID: "var_devrename", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.devrename", Published: true}
	rel := store.Release{ID: "rel_devrename", VariantID: variant.ID, Version: "1.0.0", Build: 1}
	devPending := store.IOSDevice{
		ID:         "dev_pending1",
		UDID:       "00008140-0011223344556677",
		DeviceName: "原始名称iPhone",
		Model:      "iPhone16,1",
		OSVersion:  "18.2",
		CreatedAt:  now,
		VerifiedAt: &now,
	}
	devApple := store.IOSDevice{
		ID:                "dev_apple1",
		UDID:              "00008140-AABBCCDDEEFF0011",
		DeviceName:        "Old Portal iPhone",
		Model:             "iPhone17,1",
		OSVersion:         "18.3",
		CreatedAt:         now,
		VerifiedAt:        &now,
		AppleRegistered:   true,
		AppleRegisteredAt: &now,
		AppleDeviceID:     "APPLEDEV999",
	}
	sid := "ses_devrename01"
	evs := []store.Event{
		{
			Type: "udid.callback_ok", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID,
			SessionID: sid, DeviceID: devPending.ID, Status: "ok", IP: "10.0.0.2",
			UA: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X)", Extra: `{"device_name":"原始名称iPhone"}`, Ts: now.Add(-2 * time.Minute),
		},
		{
			Type: "install.issue_feedback", ProductID: prod.ID, VariantID: variant.ID, ReleaseID: rel.ID,
			SessionID: sid, DeviceID: devPending.ID, Status: "feedback", ErrorCode: "unverified_app", IP: "10.0.0.2",
			UA: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X)", Extra: `{"code":"unverified_app","note":"need trust"}`, Ts: now.Add(-1 * time.Minute),
		},
	}
	for _, rec := range []any{&prod, &variant, &rel, &devPending, &devApple} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}
	if err := db.Create(&evs).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	reqJSON := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("X-Auth-Token", token)
		}
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, req)
		return rr
	}

	// Create a non-admin personal token to verify 403 boundary.
	tokRR := reqJSON(http.MethodPost, "/admin/api/tokens", "admin-secret", `{"name":"Member","product_ids":["prd_devrename"]}`)
	if tokRR.Code != http.StatusCreated {
		t.Fatalf("create personal token: %d %s", tokRR.Code, tokRR.Body.String())
	}
	var tokResp struct {
		Data struct {
			Token struct {
				Token string `json:"token"`
			} `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(tokRR.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}
	memberToken := tokResp.Data.Token.Token

	// 1. Auth checks: unauthenticated -> 401, personal token -> 403 on PATCH/PUT /admin/api/devices/:id & /admin/api/ios_devices/:id.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPatch, "/admin/api/devices/" + devPending.ID},
		{http.MethodPut, "/admin/api/devices/" + devPending.ID},
		{http.MethodPatch, "/admin/api/ios_devices/" + devPending.ID},
		{http.MethodPut, "/admin/api/ios_devices/" + devPending.ID},
	} {
		if w := reqJSON(tc.method, tc.path, "", `{"device_name":"Nope"}`); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without token: got %d, want 401", tc.method, tc.path, w.Code)
		}
		if w := reqJSON(tc.method, tc.path, memberToken, `{"device_name":"Nope"}`); w.Code != http.StatusForbidden {
			t.Errorf("%s %s with personal token: got %d, want 403 body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 2. Validation checks (400 BAD_REQUEST) and missing device (404 NOT_FOUND).
	for name, body := range map[string]string{
		"empty device_name":      `{"device_name":""}`,
		"whitespace device_name": `{"device_name":"   \t  "}`,
		"empty name alias":       `{"name":"   "}`,
		"missing fields":         `{}`,
		"explicit empty ignores": `{"device_name":"","name":"Fallback"}`,
		"too long":               `{"device_name":"` + strings.Repeat("名", 129) + `"}`,
		"control char":           `{"device_name":"Alice\nPhone"}`,
		"invalid json":           `{bad`,
	} {
		w := reqJSON(http.MethodPatch, "/admin/api/devices/"+devPending.ID, "admin-secret", body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 body=%s", name, w.Code, w.Body.String())
		} else {
			assertErrorEnvelope(t, w.Body.Bytes(), "BAD_REQUEST")
		}
	}
	wMissing := reqJSON(http.MethodPatch, "/admin/api/devices/dev_does_not_exist", "admin-secret", `{"device_name":"Ghost"}`)
	if wMissing.Code != http.StatusNotFound {
		t.Fatalf("missing device: got %d, want 404 body=%s", wMissing.Code, wMissing.Body.String())
	}
	assertErrorEnvelope(t, wMissing.Body.Bytes(), "NOT_FOUND")

	// 3. Warm telemetry summary cache BEFORE rename and confirm old name is present.
	wSumBefore := reqJSON(http.MethodGet, "/admin/api/telemetry/summary?product_id="+prod.ID+"&days=7", "admin-secret", "")
	if wSumBefore.Code != http.StatusOK || !strings.Contains(wSumBefore.Body.String(), "原始名称iPhone") {
		t.Fatalf("expected old device_name in pre-rename telemetry summary: %d %s", wSumBefore.Code, wSumBefore.Body.String())
	}

	// 4. Rename unregistered device via PATCH /admin/api/devices/:id.
	wPatch := reqJSON(http.MethodPatch, "/admin/api/devices/"+devPending.ID, "admin-secret", `{"device_name":"  测试成员的 iPhone  "}`)
	if wPatch.Code != http.StatusOK {
		t.Fatalf("PATCH rename failed: %d %s", wPatch.Code, wPatch.Body.String())
	}
	var patchEnv struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(wPatch.Body.Bytes(), &patchEnv); err != nil || !patchEnv.OK {
		t.Fatalf("decode PATCH response: err=%v body=%s", err, wPatch.Body.String())
	}
	if patchEnv.Data["id"] != devPending.ID || patchEnv.Data["udid"] != devPending.UDID || patchEnv.Data["device_name"] != "测试成员的 iPhone" {
		t.Fatalf("unexpected PATCH device payload: %+v", patchEnv.Data)
	}
	if _, hasNote := patchEnv.Data["note"]; hasNote {
		t.Fatalf("unregistered device should not include Apple portal note: %+v", patchEnv.Data)
	}

	// 5. Rename Apple-registered device via PUT /admin/api/devices/:id using "name" fallback alias.
	wPut := reqJSON(http.MethodPut, "/admin/api/devices/"+devApple.ID, "admin-secret", `{"name":"Alice Team iPhone"}`)
	if wPut.Code != http.StatusOK {
		t.Fatalf("PUT rename failed: %d %s", wPut.Code, wPut.Body.String())
	}
	var putEnv struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(wPut.Body.Bytes(), &putEnv); err != nil || !putEnv.OK {
		t.Fatalf("decode PUT response: err=%v body=%s", err, wPut.Body.String())
	}
	if putEnv.Data["id"] != devApple.ID || putEnv.Data["device_name"] != "Alice Team iPhone" || putEnv.Data["apple_device_id"] != "APPLEDEV999" {
		t.Fatalf("unexpected PUT device payload: %+v", putEnv.Data)
	}
	if putEnv.Data["apple_portal_synced"] != false || !strings.Contains(putEnv.Data["note"].(string), "Apple Developer Portal") {
		t.Fatalf("expected apple_portal_synced=false and portal note: %+v", putEnv.Data)
	}

	// 6. Verify device list + search (?q=...) reflect the new name.
	wList := reqJSON(http.MethodGet, "/admin/api/ios_devices?q="+`测试成员`, "admin-secret", "")
	if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), `"device_name":"测试成员的 iPhone"`) {
		t.Fatalf("device list did not return renamed device: %d %s", wList.Code, wList.Body.String())
	}

	// 7. Verify AdminListEvents returns live renamed device_name.
	wEvs := reqJSON(http.MethodGet, "/admin/api/events?device_id="+devPending.ID, "admin-secret", "")
	if wEvs.Code != http.StatusOK {
		t.Fatalf("list events: %d %s", wEvs.Code, wEvs.Body.String())
	}
	var evsEnv struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wEvs.Body.Bytes(), &evsEnv); err != nil || len(evsEnv.Data.Items) != 2 {
		t.Fatalf("unexpected events payload: err=%v body=%s", err, wEvs.Body.String())
	}
	for _, it := range evsEnv.Data.Items {
		if it["device_name"] != "测试成员的 iPhone" {
			t.Fatalf("event item missing updated device_name: %+v", it)
		}
	}

	// 8. Verify AdminTelemetrySummary cache invalidated and shows new device_name in sessions & feedback.
	wSumAfter := reqJSON(http.MethodGet, "/admin/api/telemetry/summary?product_id="+prod.ID+"&days=7", "admin-secret", "")
	if wSumAfter.Code != http.StatusOK {
		t.Fatalf("post-rename telemetry summary: %d %s", wSumAfter.Code, wSumAfter.Body.String())
	}
	var sumEnv struct {
		Data struct {
			Feedback struct {
				Recent []struct {
					DeviceName string `json:"device_name"`
				} `json:"recent"`
			} `json:"feedback"`
			RecentSessions []struct {
				DeviceName string `json:"device_name"`
			} `json:"recent_sessions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wSumAfter.Body.Bytes(), &sumEnv); err != nil {
		t.Fatal(err)
	}
	if len(sumEnv.Data.RecentSessions) == 0 || sumEnv.Data.RecentSessions[0].DeviceName != "测试成员的 iPhone" {
		t.Fatalf("telemetry summary recent_sessions did not update: %+v", sumEnv.Data.RecentSessions)
	}
	if len(sumEnv.Data.Feedback.Recent) == 0 || sumEnv.Data.Feedback.Recent[0].DeviceName != "测试成员的 iPhone" {
		t.Fatalf("telemetry summary feedback did not update: %+v", sumEnv.Data.Feedback.Recent)
	}

	// 9. Verify AdminTelemetryTrace shows new device_name on both device and events.
	wTrace := reqJSON(http.MethodGet, "/admin/api/telemetry/trace?device_id="+devPending.ID, "admin-secret", "")
	if wTrace.Code != http.StatusOK {
		t.Fatalf("trace: %d %s", wTrace.Code, wTrace.Body.String())
	}
	var traceEnv struct {
		Data struct {
			Device struct {
				DeviceName string `json:"device_name"`
			} `json:"device"`
			Events []map[string]any `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wTrace.Body.Bytes(), &traceEnv); err != nil {
		t.Fatal(err)
	}
	if traceEnv.Data.Device.DeviceName != "测试成员的 iPhone" {
		t.Fatalf("trace device.device_name = %q, want 测试成员的 iPhone", traceEnv.Data.Device.DeviceName)
	}
	for _, ev := range traceEnv.Data.Events {
		if ev["device_name"] != "测试成员的 iPhone" {
			t.Fatalf("trace event missing updated device_name: %+v", ev)
		}
	}

	// 10. Verify ExportIOSDevices CSV contains renamed names.
	wCSV := reqJSON(http.MethodGet, "/admin/exports/ios_devices.csv", "admin-secret", "")
	if wCSV.Code != http.StatusOK {
		t.Fatalf("export devices csv: %d", wCSV.Code)
	}
	rows, err := csv.NewReader(strings.NewReader(wCSV.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	foundNames := map[string]bool{}
	for _, r := range rows[1:] {
		foundNames[r[1]] = true
	}
	if !foundNames["测试成员的 iPhone"] || !foundNames["Alice Team iPhone"] {
		t.Fatalf("exported CSV missing renamed names: %+v", rows)
	}
}

func TestMCPUpdateDeviceTool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	dev := store.IOSDevice{
		ID:              "dev_mcp1",
		UDID:            "00008140-1234567890ABCDEF",
		DeviceName:      "小帅的iPhone",
		Model:           "iPhone16,2",
		OSVersion:       "18.1",
		CreatedAt:       now,
		AppleRegistered: true,
		AppleDeviceID:   "APP_MCP_1",
	}
	ev := store.Event{Type: "device.pending", DeviceID: dev.ID, Status: "pending", Ts: now}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ev).Error; err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"mcp-admin-secret"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	// Create a personal token to verify non-admin blocking.
	reqTok, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/api/tokens", strings.NewReader(`{"name":"Member","product_ids":[]}`))
	reqTok.Header.Set("Content-Type", "application/json")
	reqTok.Header.Set("X-Auth-Token", "mcp-admin-secret")
	respTok, err := ts.Client().Do(reqTok)
	if err != nil || respTok.StatusCode != http.StatusCreated {
		t.Fatalf("create token: err=%v resp=%v", err, respTok)
	}
	var tokPayload struct {
		Data struct {
			Token struct {
				Token string `json:"token"`
			} `json:"token"`
		} `json:"data"`
	}
	_ = json.NewDecoder(respTok.Body).Decode(&tokPayload)
	_ = respTok.Body.Close()

	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		c := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil)
		tr := &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			MaxRetries: -1,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				req := r.Clone(r.Context())
				req.Header.Set("Authorization", "Bearer "+token)
				return ts.Client().Transport.RoundTrip(req)
			})},
		}
		sess, err := c.Connect(t.Context(), tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		return sess
	}

	// Non-admin member cannot see or invoke aota_update_device.
	member := connect(tokPayload.Data.Token.Token)
	mTools, err := member.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var memberNames []string
	for _, tool := range mTools.Tools {
		memberNames = append(memberNames, tool.Name)
	}
	if slices.Contains(memberNames, "aota_update_device") {
		t.Fatalf("member should not see aota_update_device: %v", memberNames)
	}
	mRes, mErr := member.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "aota_update_device",
		Arguments: map[string]any{"device_id": dev.ID, "device_name": "Hacked"},
	})
	if mErr == nil && (mRes == nil || !mRes.IsError) {
		t.Fatalf("expected member call to aota_update_device to fail, got %+v", mRes)
	}

	// Admin sees aota_update_device with IdempotentHint and description noting Apple Developer Portal boundary.
	admin := connect("mcp-admin-secret")
	aTools, err := admin.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var foundTool *mcp.Tool
	for _, tool := range aTools.Tools {
		if tool.Name == "aota_update_device" {
			foundTool = tool
			break
		}
	}
	if foundTool == nil {
		t.Fatal("admin tool list missing aota_update_device")
	}
	if foundTool.Annotations == nil || !foundTool.Annotations.IdempotentHint {
		t.Fatalf("aota_update_device should declare IdempotentHint=true: %+v", foundTool.Annotations)
	}
	if !strings.Contains(foundTool.Description, "Apple Developer Portal") {
		t.Fatalf("aota_update_device description should note Apple Developer Portal: %q", foundTool.Description)
	}

	// Validation errors & missing device fail cleanly.
	for name, args := range map[string]map[string]any{
		"empty name":   {"device_id": dev.ID, "device_name": "   "},
		"too long":     {"device_id": dev.ID, "device_name": strings.Repeat("x", 129)},
		"control char": {"device_id": dev.ID, "device_name": "bad\x00name"},
		"missing id":   {"device_id": "dev_missing", "device_name": "Valid Name"},
	} {
		res, err := admin.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_update_device", Arguments: args})
		if err == nil && (res == nil || !res.IsError) {
			t.Errorf("case %s: expected tool error, got %+v", name, res)
		}
	}

	// Admin rename succeeds and returns updated record with Apple portal note.
	res, err := admin.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "aota_update_device",
		Arguments: map[string]any{"device_id": dev.ID, "device_name": "测试成员的 iPhone"},
	})
	if err != nil || res.IsError || res.StructuredContent == nil {
		t.Fatalf("aota_update_device failed: err=%v res=%+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out["id"] != dev.ID || out["udid"] != dev.UDID || out["device_name"] != "测试成员的 iPhone" || out["apple_portal_synced"] != false {
		t.Fatalf("unexpected aota_update_device output: %+v", out)
	}
	if !strings.Contains(out["note"].(string), "Apple Developer Portal") {
		t.Fatalf("expected Apple Developer Portal note in output: %+v", out)
	}

	// Subsequent aota_list_devices and aota_list_events reflect the new device_name.
	listRes, err := admin.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_list_devices", Arguments: map[string]any{"q": "测试成员"}})
	if err != nil || listRes.IsError {
		t.Fatalf("aota_list_devices failed: %v %+v", err, listRes)
	}
	listRaw, _ := json.Marshal(listRes.StructuredContent)
	if !strings.Contains(string(listRaw), `"device_name":"测试成员的 iPhone"`) {
		t.Fatalf("aota_list_devices missing renamed device: %s", string(listRaw))
	}

	evRes, err := admin.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_list_events", Arguments: map[string]any{"type": "device.pending"}})
	if err != nil || evRes.IsError {
		t.Fatalf("aota_list_events failed: %v %+v", err, evRes)
	}
	evRaw, _ := json.Marshal(evRes.StructuredContent)
	if !strings.Contains(string(evRaw), `"device_name":"测试成员的 iPhone"`) {
		t.Fatalf("aota_list_events missing renamed device_name: %s", string(evRaw))
	}
}
