package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPProductWorkflow(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin"}
	disabled := gin.New()
	server.RegisterRoutes(disabled, db, cfg)
	w := httptest.NewRecorder()
	disabled.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("MCP disabled by default: got HTTP %d", w.Code)
	}

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	server.RegisterRoutes(router, db, cfg)
	ts.Start()
	ctx := t.Context()
	client := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil)
	bearerTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		req := r.Clone(r.Context())
		req.Header.Set("Authorization", "Bearer test-admin")
		return ts.Client().Transport.RoundTrip(req)
	})
	transport := &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		MaxRetries: -1,
		HTTPClient: &http.Client{Transport: bearerTransport},
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	for _, name := range []string{"aota_create_product", "aota_ensure_variant", "aota_inspect_product", "aota_publish_product"} {
		if !slices.Contains(names, name) {
			t.Fatalf("missing MCP tool %s in %v", name, names)
		}
	}
	call := func(name string, args map[string]any, out any) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.IsError || result.StructuredContent == nil {
			t.Fatalf("%s: unexpected tool result %+v", name, result.Content)
		}
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("%s result: %v", name, err)
		}
	}
	var draft struct {
		ID, Slug  string
		Published bool
	}
	call("aota_create_product", map[string]any{"name": "Orbit", "slug": "orbit"}, &draft)
	if draft.ID == "" || draft.Slug != "orbit" || draft.Published {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	product := map[string]any{"product": draft.Slug}
	variant := map[string]any{"product": draft.ID, "platform": "macos", "arch": "arm64", "installer_type": "dmg"}
	var first, second struct {
		ID        string
		Published bool
	}
	call("aota_ensure_variant", variant, &first)
	call("aota_ensure_variant", variant, &second)
	if first.ID == "" || !first.Published || first != second {
		t.Fatalf("repeat ensure: %v then %v", first, second)
	}
	release := store.Release{ID: "rel_test", VariantID: first.ID, Version: "2.0", Build: 42}
	if err := db.Create(&release).Error; err != nil {
		t.Fatal(err)
	}
	var info struct {
		Product struct {
			PageURL string `json:"page_url"`
		} `json:"product"`
		Variants []struct {
			ID       string
			Releases []struct {
				ID, Version string
				Build       int64
				ReleaseURL  string `json:"release_url"`
			}
		}
	}
	call("aota_inspect_product", product, &info)
	if info.Product.PageURL != ts.URL+"/products/orbit" {
		t.Fatalf("unexpected product page_url: %+v", info.Product)
	}
	if len(info.Variants) != 1 || info.Variants[0].ID != first.ID || len(info.Variants[0].Releases) != 1 {
		t.Fatalf("wrong variant/release count: %+v", info)
	}
	receipt := info.Variants[0].Releases[0]
	if receipt.ID != release.ID || receipt.Version != release.Version || receipt.Build != release.Build || receipt.ReleaseURL != ts.URL+"/products/orbit?r="+release.ID {
		t.Fatalf("incorrect release details: %+v", receipt)
	}

	// An earlier authenticated client session must not authorize later HTTP requests.
	for _, tc := range []struct {
		name, token, origin string
		want                int
	}{
		{"missing token", "", "", http.StatusUnauthorized},
		{"unknown token", "test-upload", "", http.StatusUnauthorized},
		{"foreign origin", "test-admin", "https://other.invalid", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"aota_publish_product","arguments":{"product":"orbit"}}}`
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Host = ts.Listener.Addr().String()
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("expected HTTP %d, got %d", tc.want, w.Code)
			}
		})
	}
	var state store.Product
	if err := db.First(&state, "id = ?", draft.ID).Error; err != nil || state.Published {
		t.Fatalf("draft state after rejected requests: published=%v, err=%v", state.Published, err)
	}
	var published struct {
		Published bool
		PageURL   string `json:"page_url"`
	}
	call("aota_publish_product", product, &published)
	if !published.Published || published.PageURL != ts.URL+"/products/orbit" {
		t.Fatalf("unexpected publication receipt: %+v", published)
	}
	if err := db.First(&state, "id = ?", draft.ID).Error; err != nil || !state.Published {
		t.Fatalf("published state not persisted: published=%v err=%v", state.Published, err)
	}
}

func TestMCPInstallPageOnlyLinksRegression(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	cfg.Server.LANCache.Origin = "http://127.0.0.1:9"
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	// Seed a published product with macOS (local file) and iOS (S3 + signing policy for resign) variants.
	dmgPath := filepath.Join(t.TempDir(), "Orbit.dmg")
	if err := os.WriteFile(dmgPath, []byte("orbit-dmg-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	prod := store.Product{ID: "prd_links", Slug: "orbit-links", Name: "Orbit Links", Published: true}
	vMac := store.Variant{ID: "var_links_mac", ProductID: prod.ID, Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true}
	vIOS := store.Variant{ID: "var_links_ios", ProductID: prod.ID, Platform: "ios", Arch: "arm64", InstallerType: "ipa", Identifier: "com.example.orbit", Published: true}
	relMac := store.Release{ID: "rel_links_mac", VariantID: vMac.ID, Version: "2.1.0", Build: 210, StoragePath: dmgPath, FileName: "Orbit.dmg", FileExt: ".dmg", SizeBytes: int64(len("orbit-dmg-payload"))}
	relIOS := store.Release{ID: "rel_links_ios", VariantID: vIOS.ID, Version: "2.1.0", Build: 210, StoragePath: "s3://uploads/orbit.ipa", FileName: "Orbit.ipa", FileExt: ".ipa", SHA256: strings.Repeat("a", 64), SizeBytes: 2048}
	pol := store.SigningPolicy{VariantID: vIOS.ID, Identifier: "com.example.orbit"}
	for _, rec := range []any{&prod, &vMac, &vIOS, &relMac, &relIOS, &pol} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	ctx := t.Context()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		MaxRetries: -1,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			req := r.Clone(r.Context())
			req.Header.Set("Authorization", "Bearer test-admin")
			return ts.Client().Transport.RoundTrip(req)
		})},
	}
	sess, err := mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	callRaw := func(name string, args map[string]any) string {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError || res.StructuredContent == nil {
			t.Fatalf("%s: unexpected error/empty result: %+v", name, res.Content)
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	assertNoDirectLinks := func(label, raw string) {
		t.Helper()
		for _, forbidden := range []string{"/d/", "download_url", "ios_install_url", "ios_manifest", "manifest.plist", "itms-services://"} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("%s must not contain %q, got: %s", label, forbidden, raw)
			}
		}
	}

	wantPage := ts.URL + "/products/orbit-links"
	wantMacRel := wantPage + "?r=" + relMac.ID
	wantIOSRel := wantPage + "?r=" + relIOS.ID

	// 1. aota_list_products
	listRaw := callRaw("aota_list_products", map[string]any{"q": "orbit-links"})
	assertNoDirectLinks("aota_list_products", listRaw)
	if !strings.Contains(listRaw, wantPage) {
		t.Fatalf("aota_list_products missing page_url %q: %s", wantPage, listRaw)
	}

	// 2. aota_inspect_product (macOS + iOS)
	inspectRaw := callRaw("aota_inspect_product", map[string]any{"product": "orbit-links"})
	assertNoDirectLinks("aota_inspect_product", inspectRaw)
	for _, want := range []string{wantPage, wantMacRel, wantIOSRel} {
		if !strings.Contains(inspectRaw, want) {
			t.Fatalf("aota_inspect_product missing %q: %s", want, inspectRaw)
		}
	}

	// 3. aota_update_release
	updateRaw := callRaw("aota_update_release", map[string]any{"release": relIOS.ID, "changelog": "updated notes"})
	assertNoDirectLinks("aota_update_release", updateRaw)
	for _, want := range []string{wantPage, wantIOSRel} {
		if !strings.Contains(updateRaw, want) {
			t.Fatalf("aota_update_release missing %q: %s", want, updateRaw)
		}
	}

	// 4. aota_resign_release
	resignRaw := callRaw("aota_resign_release", map[string]any{"release": relIOS.ID})
	assertNoDirectLinks("aota_resign_release", resignRaw)
	for _, want := range []string{wantPage, wantIOSRel} {
		if !strings.Contains(resignRaw, want) {
			t.Fatalf("aota_resign_release missing %q: %s", want, resignRaw)
		}
	}

	// 5. aota_publish_product
	pubRaw := callRaw("aota_publish_product", map[string]any{"product": "orbit-links"})
	assertNoDirectLinks("aota_publish_product", pubRaw)
	if !strings.Contains(pubRaw, wantPage) {
		t.Fatalf("aota_publish_product missing %q: %s", wantPage, pubRaw)
	}

	// 6. Prompt & skill resource instruct agents to share only install page links.
	promptRes, err := sess.GetPrompt(ctx, &mcp.GetPromptParams{Name: "aota_release_workflow", Arguments: map[string]string{"product": "orbit-links"}})
	if err != nil || len(promptRes.Messages) == 0 {
		t.Fatalf("get prompt: %v", err)
	}
	promptText := promptRes.Messages[0].Content.(*mcp.TextContent).Text
	if !strings.Contains(promptText, "/products/<slug>") || !strings.Contains(promptText, "never construct or return /d/<release_id>") {
		t.Fatalf("aota_release_workflow prompt missing install-page-only rule: %s", promptText)
	}

	// 7. Internal direct download route GET /d/<release_id> still works normally.
	resp, err := http.Get(ts.URL + "/d/" + relMac.ID)
	if err != nil {
		t.Fatalf("GET /d/%s: %v", relMac.ID, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "orbit-dmg-payload" {
		t.Fatalf("internal /d/%s route broken: status=%d body=%q", relMac.ID, resp.StatusCode, string(body))
	}
}

func TestMCPWebhookTools(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	var receivedPath, receivedQuery, receivedBody string
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		receivedQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		receivedBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(botSrv.Close)
	botHost := func() string {
		u, _ := url.Parse(botSrv.URL)
		return u.Host
	}()

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	connectMCP := func(token string) *mcp.ClientSession {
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

	callOK := func(sess *mcp.ClientSession, name string, args map[string]any, out any) {
		t.Helper()
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError || res.StructuredContent == nil {
			t.Fatalf("%s: unexpected error/empty result: %+v", name, res.Content)
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
	}

	callErr := func(sess *mcp.ClientSession, name string, args map[string]any) {
		t.Helper()
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err == nil && !res.IsError {
			t.Fatalf("%s: expected error, got %+v", name, res.StructuredContent)
		}
	}

	adminSess := connectMCP("test-admin")
	toolsResp, err := adminSess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var adminToolNames []string
	for _, tool := range toolsResp.Tools {
		adminToolNames = append(adminToolNames, tool.Name)
	}
	for _, want := range []string{
		"aota_get_product_webhook", "aota_set_product_webhook", "aota_test_product_webhook", "aota_delete_product_webhook",
		"aota_get_admin_webhook", "aota_set_admin_webhook", "aota_test_admin_webhook", "aota_delete_admin_webhook",
	} {
		if !slices.Contains(adminToolNames, want) {
			t.Fatalf("admin MCP missing tool %s in %v", want, adminToolNames)
		}
	}

	var mine, theirs struct {
		ID, Slug string
	}
	callOK(adminSess, "aota_create_product", map[string]any{"name": "Mine", "slug": "mine"}, &mine)
	callOK(adminSess, "aota_create_product", map[string]any{"name": "Theirs", "slug": "theirs"}, &theirs)

	type whView struct {
		Configured bool   `json:"configured"`
		Kind       string `json:"kind"`
		Host       string `json:"host"`
		SecretSet  bool   `json:"secret_set"`
	}
	type testOut struct {
		Sent bool `json:"sent"`
	}

	// Admin webhook full lifecycle: get (with nil args) -> set DingTalk -> test (with nil args) -> delete (confirm guard).
	var view whView
	callOK(adminSess, "aota_get_admin_webhook", nil, &view)
	if view.Configured {
		t.Fatalf("expected unconfigured admin webhook, got %+v", view)
	}
	callOK(adminSess, "aota_set_admin_webhook", map[string]any{
		"kind":   "dingtalk",
		"url":    botSrv.URL + "/admin-bot?access_token=adm_tok",
		"secret": "SECadmin",
	}, &view)
	if !view.Configured || view.Kind != "dingtalk" || view.Host != botHost || !view.SecretSet {
		t.Fatalf("unexpected admin webhook view: %+v", view)
	}
	var tested testOut
	callOK(adminSess, "aota_test_admin_webhook", nil, &tested)
	if !tested.Sent || receivedPath != "/admin-bot" || !strings.Contains(receivedQuery, "sign=") || !strings.Contains(receivedBody, "去登记") {
		t.Fatalf("unexpected admin test delivery: sent=%v path=%q query=%q body=%q", tested.Sent, receivedPath, receivedQuery, receivedBody)
	}
	callErr(adminSess, "aota_delete_admin_webhook", map[string]any{"confirm": "wrong"})
	callOK(adminSess, "aota_delete_admin_webhook", map[string]any{"confirm": "admin-webhook"}, &view)
	if view.Configured {
		t.Fatalf("expected admin webhook removed, got %+v", view)
	}

	// Create personal token with access only to "mine".
	tokReq := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", strings.NewReader(`{"name":"Bob","product_ids":["`+mine.ID+`"]}`))
	tokReq.Header.Set("X-Auth-Token", "test-admin")
	tokReq.Header.Set("Content-Type", "application/json")
	tokW := httptest.NewRecorder()
	router.ServeHTTP(tokW, tokReq)
	var tokEnv struct {
		Data struct {
			Token struct {
				Token string `json:"token"`
			} `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(tokW.Body.Bytes(), &tokEnv); err != nil || tokEnv.Data.Token.Token == "" {
		t.Fatalf("create personal token failed: HTTP %d body=%s", tokW.Code, tokW.Body.String())
	}

	personalSess := connectMCP(tokEnv.Data.Token.Token)
	pTools, err := personalSess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var personalToolNames []string
	for _, tool := range pTools.Tools {
		personalToolNames = append(personalToolNames, tool.Name)
	}
	if slices.Contains(personalToolNames, "aota_set_admin_webhook") || slices.Contains(personalToolNames, "aota_get_admin_webhook") {
		t.Fatalf("personal token must not expose admin webhook tools: %v", personalToolNames)
	}

	// Personal token can configure, update, test, and delete webhook for granted product.
	callOK(personalSess, "aota_get_product_webhook", map[string]any{"product": "mine"}, &view)
	if view.Configured {
		t.Fatalf("expected unconfigured product webhook, got %+v", view)
	}
	callOK(personalSess, "aota_set_product_webhook", map[string]any{
		"product": "mine",
		"kind":    "dingtalk",
		"url":     botSrv.URL + "/prod-bot?access_token=prod_tok",
		"secret":  "SECprod",
	}, &view)
	if !view.Configured || view.Kind != "dingtalk" || view.Host != botHost || !view.SecretSet {
		t.Fatalf("unexpected product webhook view: %+v", view)
	}
	// Update without URL/secret keeps stored credentials.
	callOK(personalSess, "aota_set_product_webhook", map[string]any{
		"product": mine.ID,
		"kind":    "dingtalk",
	}, &view)
	if !view.Configured || view.Host != botHost || !view.SecretSet {
		t.Fatalf("update should keep stored url/secret: %+v", view)
	}
	callOK(personalSess, "aota_test_product_webhook", map[string]any{"product": "mine"}, &tested)
	if !tested.Sent || receivedPath != "/prod-bot" || !strings.Contains(receivedQuery, "sign=") || !strings.Contains(receivedBody, "[测试]") {
		t.Fatalf("unexpected product test delivery: sent=%v path=%q query=%q body=%q", tested.Sent, receivedPath, receivedQuery, receivedBody)
	}

	// Personal token cannot access ungranted product's webhook.
	callErr(personalSess, "aota_get_product_webhook", map[string]any{"product": "theirs"})
	callErr(personalSess, "aota_set_product_webhook", map[string]any{"product": "theirs", "kind": "dingtalk", "url": botSrv.URL + "/x"})

	// Product webhook delete requires exact product ID confirmation.
	callErr(personalSess, "aota_delete_product_webhook", map[string]any{"product": "mine", "confirm": "mine"})
	callOK(personalSess, "aota_delete_product_webhook", map[string]any{"product": "mine", "confirm": mine.ID}, &view)
	if view.Configured {
		t.Fatalf("expected product webhook removed, got %+v", view)
	}
}

func TestMCPPersonalTokenConcurrentMultiTenantIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mt.db")), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// Serialize SQLite writes smoothly across 32 concurrent goroutines.
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	prodA := store.Product{ID: "prd_tenant_a", Slug: "tenant-a", Name: "Tenant A App", Published: true}
	prodB := store.Product{ID: "prd_tenant_b", Slug: "tenant-b", Name: "Tenant B App", Published: true}
	_ = db.Create(&prodA).Error
	_ = db.Create(&prodB).Error
	now := time.Now().UTC()
	_ = db.Create(&store.DetectedIssue{
		ID: "iss_tenant_a", Fingerprint: "fp_a", Source: "upload", Operation: issuereport.OperationUpload,
		Category: "upload_error", Severity: "high", ErrorMessage: "tenant A error", Summary: "tenant A error",
		SuggestedTitle: "[upload] tenant A error", ProductID: prodA.ID, Status: issuereport.StatusOpen,
		FirstSeenAt: now, LastSeenAt: now,
	}).Error
	_ = db.Create(&store.DetectedIssue{
		ID: "iss_tenant_b", Fingerprint: "fp_b", Source: "upload", Operation: issuereport.OperationUpload,
		Category: "upload_error", Severity: "high", ErrorMessage: "tenant B error", Summary: "tenant B error",
		SuggestedTitle: "[upload] tenant B error", ProductID: prodB.ID, Status: issuereport.StatusOpen,
		FirstSeenAt: now, LastSeenAt: now,
	}).Error

	tokA := "ffp_tenant_a_secret_000001"
	tokB := "ffp_tenant_b_secret_000002"
	_ = db.Create(&store.AccessToken{ID: "tok_a", Name: "Tenant A", TokenHash: middleware.HashToken(tokA), TokenPrefix: "ffp_tena"}).Error
	_ = db.Create(&store.AccessToken{ID: "tok_b", Name: "Tenant B", TokenHash: middleware.HashToken(tokB), TokenPrefix: "ffp_tenb"}).Error
	_ = db.Create(&store.AccessTokenProduct{TokenID: "tok_a", ProductID: prodA.ID}).Error
	_ = db.Create(&store.AccessTokenProduct{TokenID: "tok_b", ProductID: prodB.ID}).Error

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://localhost:8000"

	router := gin.New()
	server.RegisterRoutes(router, db, cfg)

	callMCPHTTP := func(token, body string) (int, struct {
		Result *struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var env struct {
			Result *struct {
				IsError           bool            `json:"isError"`
				StructuredContent json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env
	}

	const workers = 32
	const iters = 6
	errCh := make(chan error, workers*iters*5)
	var wg sync.WaitGroup

	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		isA := wIdx%2 == 0
		go func(idx int, tenantA bool) {
			defer wg.Done()
			tok, ownSlug, ownID, otherSlug, otherID, ownIssueID, otherIssueID := tokA, "tenant-a", prodA.ID, "tenant-b", prodB.ID, "iss_tenant_a", "iss_tenant_b"
			if !tenantA {
				tok, ownSlug, ownID, otherSlug, otherID, ownIssueID, otherIssueID = tokB, "tenant-b", prodB.ID, "tenant-a", prodA.ID, "iss_tenant_b", "iss_tenant_a"
			}
			for it := 0; it < iters; it++ {
				// 1. aota_list_products must ONLY contain caller's own products (never the other tenant's).
				code, listResp := callMCPHTTP(tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aota_list_products","arguments":{}}}`)
				if code != http.StatusOK || listResp.Result == nil || listResp.Result.IsError {
					errCh <- fmt.Errorf("worker %d list failed: code=%d resp=%+v", idx, code, listResp)
					return
				}
				var listOut struct {
					Items []struct {
						ID string `json:"id"`
					} `json:"items"`
				}
				_ = json.Unmarshal(listResp.Result.StructuredContent, &listOut)
				sawOwn := false
				for _, item := range listOut.Items {
					if item.ID == otherID {
						errCh <- fmt.Errorf("CROSS-TENANT LEAK: worker %d (%s) saw other product %s", idx, ownID, otherID)
						return
					}
					if item.ID == ownID {
						sawOwn = true
					}
				}
				if !sawOwn {
					errCh <- fmt.Errorf("worker %d missing own product %s in %+v", idx, ownID, listOut.Items)
					return
				}

				// 2. aota_inspect_product on own product succeeds and sees only own issue.
				code, ownInspect := callMCPHTTP(tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":%q}}}`, ownSlug))
				if code != http.StatusOK || ownInspect.Result == nil || ownInspect.Result.IsError {
					errCh <- fmt.Errorf("worker %d inspect own failed: code=%d resp=%+v", idx, code, ownInspect)
					return
				}
				if strings.Contains(string(ownInspect.Result.StructuredContent), otherIssueID) || !strings.Contains(string(ownInspect.Result.StructuredContent), ownIssueID) {
					errCh <- fmt.Errorf("worker %d inspect issues mismatch: %s", idx, string(ownInspect.Result.StructuredContent))
					return
				}

				// 3. aota_inspect_product on OTHER tenant's product MUST fail!
				code, otherInspect := callMCPHTTP(tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":%q}}}`, otherSlug))
				if code != http.StatusOK || otherInspect.Result == nil || !otherInspect.Result.IsError {
					errCh <- fmt.Errorf("CROSS-TENANT LEAK: worker %d inspected %s without error", idx, otherSlug)
					return
				}

				// 4. aota_list_detected_issues must ONLY return caller's issues.
				code, issResp := callMCPHTTP(tok, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"aota_list_detected_issues","arguments":{}}}`)
				if code != http.StatusOK || issResp.Result == nil || issResp.Result.IsError {
					errCh <- fmt.Errorf("worker %d list issues failed: code=%d", idx, code)
					return
				}
				if strings.Contains(string(issResp.Result.StructuredContent), otherIssueID) {
					errCh <- fmt.Errorf("CROSS-TENANT ISSUE LEAK: worker %d saw %s", idx, otherIssueID)
					return
				}
			}
		}(wIdx, isA)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Verify aota_create_product via shared memberSrv grants only the creating token, never leaking to the other token.
	code, createResp := callMCPHTTP(tokA, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"aota_create_product","arguments":{"name":"Tenant A Private","slug":"tenant-a-private"}}}`)
	if code != http.StatusOK || createResp.Result == nil || createResp.Result.IsError {
		t.Fatalf("create product for tenant A failed: code=%d resp=%+v", code, createResp)
	}
	code, bInspect := callMCPHTTP(tokB, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":"tenant-a-private"}}}`)
	if code != http.StatusOK || bInspect.Result == nil || !bInspect.Result.IsError {
		t.Fatalf("tenant B must not see product created by tenant A: code=%d resp=%+v", code, bInspect)
	}

	// Verify strict fail-closed behavior when invoking shared memberSrv directly without principal in context.
	sharedSrv := handlers.NewMCPServer(db, cfg, nil)
	cTrans, sTrans := mcp.NewInMemoryTransports()
	if _, err := sharedSrv.Connect(t.Context(), sTrans, nil); err != nil {
		t.Fatal(err)
	}
	directClient := mcp.NewClient(&mcp.Implementation{Name: "fail-closed-test", Version: "1"}, nil)
	directSess, err := directClient.Connect(t.Context(), cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer directSess.Close()
	for _, toolCall := range []struct {
		name string
		args map[string]any
	}{
		{"aota_list_products", nil},
		{"aota_inspect_product", map[string]any{"product": "tenant-a"}},
		{"aota_list_detected_issues", nil},
	} {
		res, err := directSess.CallTool(t.Context(), &mcp.CallToolParams{Name: toolCall.name, Arguments: toolCall.args})
		if err == nil && !res.IsError {
			t.Fatalf("shared memberSrv %s without ctx principal MUST fail closed, got %+v", toolCall.name, res.StructuredContent)
		}
	}

	// Verify backward compatibility: NewMCPServer with a non-nil personal principal works without ctx principal.
	directPrincipal := &middleware.Principal{TokenID: "tok_a", Name: "Tenant A", Products: map[string]bool{prodA.ID: true}}
	fixedSrv := handlers.NewMCPServer(db, cfg, directPrincipal)
	fcTrans, fsTrans := mcp.NewInMemoryTransports()
	if _, err := fixedSrv.Connect(t.Context(), fsTrans, nil); err != nil {
		t.Fatal(err)
	}
	fixedClient := mcp.NewClient(&mcp.Implementation{Name: "compat-test", Version: "1"}, nil)
	fixedSess, err := fixedClient.Connect(t.Context(), fcTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fixedSess.Close()
	res, err := fixedSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_inspect_product", Arguments: map[string]any{"product": "tenant-a"}})
	if err != nil || res.IsError {
		t.Fatalf("fixed principal backward compat failed: err=%v res=%+v", err, res)
	}
	deniedRes, err := fixedSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_inspect_product", Arguments: map[string]any{"product": "tenant-b"}})
	if err == nil && !deniedRes.IsError {
		t.Fatalf("fixed principal should not access tenant-b: %+v", deniedRes)
	}
}

type sqlCountingLogger struct {
	queries atomic.Int64
	maxArgs atomic.Int64
	delay   time.Duration
}

func (l *sqlCountingLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCountingLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCountingLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCountingLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCountingLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.queries.Add(1)
	if sqlStr, _ := fc(); sqlStr != "" {
		if idx := strings.Index(sqlStr, "IN ("); idx >= 0 {
			if end := strings.IndexByte(sqlStr[idx:], ')'); end > 0 {
				cnt := int64(strings.Count(sqlStr[idx:idx+end], ",") + 1)
				for {
					cur := l.maxArgs.Load()
					if cnt <= cur || l.maxArgs.CompareAndSwap(cur, cnt) {
						break
					}
				}
			}
		}
	}
	if l.delay > 0 {
		time.Sleep(l.delay)
	}
}

func seedHugeAccountDB(tb testing.TB, lg logger.Interface, cacheTTL time.Duration) (*gorm.DB, *config.Config, *gin.Engine) {
	tb.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(tb.TempDir(), "huge.db")), &gorm.Config{Logger: lg})
	if err != nil {
		tb.Fatal(err)
	}
	sqlDB, _ := db.DB()
	tb.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatal(err)
	}
	handlers.ConfigureDBReadCache(db, cacheTTL)

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"admin-tok"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://localhost:8000"

	prod := store.Product{ID: "prd_huge", Slug: "huge-app", Name: "Huge App", Published: true}
	_ = db.Create(&prod).Error
	now := time.Now().UTC()
	for i := 0; i < 4; i++ {
		v := store.Variant{ID: fmt.Sprintf("var_h%d", i), ProductID: prod.ID, Platform: []string{"ios", "android", "macos", "windows"}[i], Published: true, SortOrder: i}
		_ = db.Create(&v).Error
		rels := make([]store.Release, 100)
		pps := make([]store.ProvisioningProfile, 0, 100)
		for j := 0; j < 100; j++ {
			rid := fmt.Sprintf("rel_h%d_%03d", i, j)
			rels[j] = store.Release{ID: rid, VariantID: v.ID, Version: fmt.Sprintf("1.%d.%d", i, j), Build: int64(j + 1), CreatedAt: now.Add(-time.Duration(j) * time.Minute)}
			pps = append(pps, store.ProvisioningProfile{
				ID: fmt.Sprintf("pp_h%d_%03d", i, j), ReleaseID: rid, BundleID: "com.huge.app", ProfileType: "ad-hoc",
				ProvisionedDevices: `["00008030-0011223344556677","00008030-1122334455667788"]`,
				Certificates:       `[{"name":"Apple Distribution","serial":"1234"}]`,
				Entitlements:       `{"application-identifier":"TEAM.com.huge.app"}`,
			})
		}
		_ = db.CreateInBatches(rels, 100).Error
		_ = db.CreateInBatches(pps, 100).Error
	}
	sessions := make([]store.UploadSession, 200)
	issues := make([]store.DetectedIssue, 200)
	for i := 0; i < 200; i++ {
		sid := fmt.Sprintf("upl_fail_%03d", i)
		ts := now.Add(-time.Duration(i) * time.Minute)
		sessions[i] = store.UploadSession{
			ID: sid, ProductID: prod.ID, VariantID: "var_h0", FileName: "App.ipa",
			Status: "failed", ErrorStatus: 422, ErrorCode: "SIGNING_FAILED",
			ErrorMessage: fmt.Sprintf("signing failed #%d", i), CreatedAt: ts, UpdatedAt: ts,
		}
		issues[i] = store.DetectedIssue{
			ID: fmt.Sprintf("iss_huge_%03d", i), Fingerprint: fmt.Sprintf("fp_%03d", i),
			Source: "upload", Operation: issuereport.OperationUpload, Category: "signing_error", Severity: "high",
			ErrorCode: "SIGNING_FAILED", ErrorMessage: fmt.Sprintf("signing failed #%d", i),
			Summary: fmt.Sprintf("signing failed #%d", i), SuggestedTitle: fmt.Sprintf("[upload] SIGNING_FAILED: signing failed #%d", i),
			Labels: "bug,auto-detected,area/upload,area/signing", ProductID: prod.ID, VariantID: "var_h0",
			ContextJSON: fmt.Sprintf(`{"file_ext":".ipa","smart_upload":"false","upload_session_id":"%s"}`, sid),
			Occurrences: 1, Status: issuereport.StatusOpen, FirstSeenAt: ts, LastSeenAt: ts,
		}
	}
	_ = db.CreateInBatches(sessions, 100).Error
	_ = db.CreateInBatches(issues, 100).Error

	g := gin.New()
	server.RegisterRoutes(g, db, cfg)
	return db, cfg, g
}

func TestHugeAccountSQLBudgetAndD1SafeParams(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	for _, cacheTTL := range []time.Duration{30 * time.Second, 0} {
		cl := &sqlCountingLogger{}
		_, _, g := seedHugeAccountDB(t, cl, cacheTTL)

		// Warm up sync cache once.
		w0 := httptest.NewRecorder()
		req0 := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
		req0.Header.Set("X-Auth-Token", "admin-tok")
		g.ServeHTTP(w0, req0)
		if w0.Code != http.StatusOK {
			t.Fatalf("warmup detected-issues: %d", w0.Code)
		}
		mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":"huge-app"}}}`
		mw0 := httptest.NewRecorder()
		mreq0 := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", strings.NewReader(mcpBody))
		mreq0.Header.Set("Authorization", "Bearer admin-tok")
		mreq0.Header.Set("Content-Type", "application/json")
		mreq0.Header.Set("Accept", "application/json, text/event-stream")
		g.ServeHTTP(mw0, mreq0)
		if mw0.Code != http.StatusOK {
			t.Fatalf("warmup inspect: %d", mw0.Code)
		}

		// Measure steady-state queries with rtt=0 (fast unit test).
		cl.queries.Store(0)
		cl.maxArgs.Store(0)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
		req.Header.Set("X-Auth-Token", "admin-tok")
		g.ServeHTTP(w, req)
		qIssues := cl.queries.Load()
		if w.Code != http.StatusOK || qIssues > 3 {
			t.Fatalf("cacheTTL=%v AdminListDetectedIssues: status=%d queries=%d want <= 3", cacheTTL, w.Code, qIssues)
		}

		cl.queries.Store(0)
		cl.maxArgs.Store(0)
		mw := httptest.NewRecorder()
		mreq := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", strings.NewReader(mcpBody))
		mreq.Header.Set("Authorization", "Bearer admin-tok")
		mreq.Header.Set("Content-Type", "application/json")
		mreq.Header.Set("Accept", "application/json, text/event-stream")
		g.ServeHTTP(mw, mreq)
		qInspect := cl.queries.Load()
		maxIN := cl.maxArgs.Load()
		if mw.Code != http.StatusOK || qInspect > 6 {
			t.Fatalf("cacheTTL=%v aota_inspect_product: status=%d queries=%d want <= 6", cacheTTL, mw.Code, qInspect)
		}
		if maxIN > 10 {
			t.Fatalf("cacheTTL=%v aota_inspect_product max IN params = %d (must not query 400 provisioning_profiles)", cacheTTL, maxIN)
		}
		t.Logf("AFTER Huge (cacheTTL=%v): AdminListDetectedIssues queries=%d | aota_inspect_product queries=%d maxINParams=%d",
			cacheTTL, qIssues, qInspect, maxIN)
	}
}

func BenchmarkMCPPersonalToken(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(b.TempDir(), "mcp_bench.db")), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, _ := db.DB()
	b.Cleanup(func() { sqlDB.Close() })
	_ = store.AutoMigrate(db)

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"admin-tok"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://localhost:8000"

	prodA := store.Product{ID: "prd_a", Slug: "app-a", Name: "App A", Published: true}
	prodB := store.Product{ID: "prd_b", Slug: "app-b", Name: "App B", Published: true}
	_ = db.Create(&prodA).Error
	_ = db.Create(&prodB).Error
	tokA := "ffp_bench_token_a_1234567890"
	tokB := "ffp_bench_token_b_1234567890"
	_ = db.Create(&store.AccessToken{ID: "tok_a", Name: "A", TokenHash: middleware.HashToken(tokA), TokenPrefix: "ffp_benc"}).Error
	_ = db.Create(&store.AccessToken{ID: "tok_b", Name: "B", TokenHash: middleware.HashToken(tokB), TokenPrefix: "ffp_benc"}).Error
	_ = db.Create(&store.AccessTokenProduct{TokenID: "tok_a", ProductID: prodA.ID}).Error
	_ = db.Create(&store.AccessTokenProduct{TokenID: "tok_b", ProductID: prodB.ID}).Error

	g := gin.New()
	server.RegisterRoutes(g, db, cfg)
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aota_list_products","arguments":{}}}`)

	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+tokA)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			g.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatalf("code=%d body=%s", w.Code, w.Body.String())
			}
		}
	})

	b.Run("concurrent_32", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var wg sync.WaitGroup
		perWorker := b.N / 32
		if perWorker < 1 {
			perWorker = 1
		}
		for gIdx := 0; gIdx < 32; gIdx++ {
			wg.Add(1)
			tok := tokA
			if gIdx%2 == 1 {
				tok = tokB
			}
			go func(token string) {
				defer wg.Done()
				for j := 0; j < perWorker; j++ {
					w := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(payload))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json, text/event-stream")
					g.ServeHTTP(w, req)
					if w.Code != http.StatusOK {
						b.Errorf("code=%d", w.Code)
					}
				}
			}(tok)
		}
		wg.Wait()
	})
}

func BenchmarkHugeAccount(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	_, _, g := seedHugeAccountDB(b, logger.Discard, 30*time.Second)

	// Warm once so steady-state sync cache is populated.
	w0 := httptest.NewRecorder()
	r0 := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
	r0.Header.Set("X-Auth-Token", "admin-tok")
	g.ServeHTTP(w0, r0)

	b.Run("AdminListDetectedIssues", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
			req.Header.Set("X-Auth-Token", "admin-tok")
			g.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})

	b.Run("MCPInspectProduct_Admin", func(b *testing.B) {
		payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":"huge-app"}}}`)
		// Warm once
		mw0 := httptest.NewRecorder()
		mr0 := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(payload))
		mr0.Header.Set("Authorization", "Bearer admin-tok")
		mr0.Header.Set("Content-Type", "application/json")
		mr0.Header.Set("Accept", "application/json, text/event-stream")
		g.ServeHTTP(mw0, mr0)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer admin-tok")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			g.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})
}

func BenchmarkHugeAccountSimulatedD1RTT(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	for _, cacheTTL := range []time.Duration{30 * time.Second, 0} {
		cl := &sqlCountingLogger{}
		_, _, g := seedHugeAccountDB(b, cl, cacheTTL)

		// Warm steady-state cache once before injecting 30ms simulated D1 RTT.
		w0 := httptest.NewRecorder()
		r0 := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
		r0.Header.Set("X-Auth-Token", "admin-tok")
		g.ServeHTTP(w0, r0)
		mcpBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aota_inspect_product","arguments":{"product":"huge-app"}}}`)
		mw0 := httptest.NewRecorder()
		mr0 := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(mcpBody))
		mr0.Header.Set("Authorization", "Bearer admin-tok")
		mr0.Header.Set("Content-Type", "application/json")
		mr0.Header.Set("Accept", "application/json, text/event-stream")
		g.ServeHTTP(mw0, mr0)

		cl.delay = 30 * time.Millisecond

		b.Run(fmt.Sprintf("AdminListDetectedIssues_cacheTTL=%v", cacheTTL), func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cl.queries.Store(0)
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil)
				req.Header.Set("X-Auth-Token", "admin-tok")
				g.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("code=%d", w.Code)
				}
				b.ReportMetric(float64(cl.queries.Load()), "sql/op")
			}
		})

		b.Run(fmt.Sprintf("MCPInspectProduct_cacheTTL=%v", cacheTTL), func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cl.queries.Store(0)
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/mcp", bytes.NewReader(mcpBody))
				req.Header.Set("Authorization", "Bearer admin-tok")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				g.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("code=%d", w.Code)
				}
				b.ReportMetric(float64(cl.queries.Load()), "sql/op")
			}
		})
	}
}

func TestMCPSparkleFeedVisibilityAndAccessModes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	ctx := t.Context()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		MaxRetries: -1,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			req := r.Clone(r.Context())
			req.Header.Set("Authorization", "Bearer test-admin")
			return ts.Client().Transport.RoundTrip(req)
		})},
	}
	session, err := mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(name string, args map[string]any, out any) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError || res.StructuredContent == nil {
			t.Fatalf("%s: unexpected error/empty result: %+v", name, res.Content)
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
	}

	// 1. Draft product with no macOS variant -> no_macos_variant
	var prod struct {
		ID         string `json:"id"`
		Slug       string `json:"slug"`
		Published  bool   `json:"published"`
		AccessMode string `json:"access_mode"`
	}
	call("aota_create_product", map[string]any{"name": "Sparkle MCP", "slug": "sparkle-mcp"}, &prod)
	if prod.AccessMode != "public" || prod.Published {
		t.Fatalf("unexpected created product receipt: %+v", prod)
	}

	type inspectResp struct {
		Product struct {
			ID         string `json:"id"`
			Slug       string `json:"slug"`
			Published  bool   `json:"published"`
			AccessMode string `json:"access_mode"`
		} `json:"product"`
		SparkleFeed struct {
			PublicAvailable bool   `json:"public_available"`
			Status          string `json:"status"`
			FeedURL         string `json:"feed_url"`
			Reason          string `json:"reason"`
		} `json:"sparkle_feed"`
		Variants []struct {
			ID       string `json:"id"`
			Releases []struct {
				ID                 string `json:"id"`
				Version            string `json:"version"`
				Build              int64  `json:"build"`
				ReleaseURL         string `json:"release_url"`
				SparkleEdSignature string `json:"sparkle_ed_signature"`
			} `json:"releases"`
		} `json:"variants"`
	}

	var ins inspectResp
	call("aota_inspect_product", map[string]any{"product": prod.Slug}, &ins)
	if ins.Product.AccessMode != "public" || ins.SparkleFeed.Status != "no_macos_variant" || ins.SparkleFeed.PublicAvailable || ins.SparkleFeed.FeedURL != "" {
		t.Fatalf("expected no_macos_variant before adding macOS variant: %+v", ins)
	}

	// 2. Add macOS variant + signed release while still unpublished -> unpublished
	var macVar struct {
		ID string `json:"id"`
	}
	call("aota_ensure_variant", map[string]any{"product": prod.Slug, "platform": "macos", "arch": "arm64", "installer_type": "dmg"}, &macVar)
	if err := db.Create(&store.Release{
		ID:                 "rel_mac_sig",
		VariantID:          macVar.ID,
		Version:            "1.4.0",
		Build:              140,
		SparkleEdSignature: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA==",
	}).Error; err != nil {
		t.Fatal(err)
	}

	ins = inspectResp{}
	call("aota_inspect_product", map[string]any{"product": prod.Slug}, &ins)
	if ins.SparkleFeed.Status != "unpublished" || ins.SparkleFeed.PublicAvailable || ins.SparkleFeed.FeedURL != "" {
		t.Fatalf("expected unpublished sparkle_feed: %+v", ins.SparkleFeed)
	}

	// 3. Publish product (public) -> available with full feed_url & 200 on appcast.xml
	var pubReceipt struct {
		Published  bool   `json:"published"`
		AccessMode string `json:"access_mode"`
	}
	call("aota_publish_product", map[string]any{"product": prod.Slug}, &pubReceipt)
	if !pubReceipt.Published || pubReceipt.AccessMode != "public" {
		t.Fatalf("unexpected publish receipt: %+v", pubReceipt)
	}

	ins = inspectResp{}
	call("aota_inspect_product", map[string]any{"product": prod.Slug}, &ins)
	wantFeedURL := ts.URL + "/sparkle/" + prod.Slug + "/appcast.xml"
	if !ins.SparkleFeed.PublicAvailable || ins.SparkleFeed.Status != "available" || ins.SparkleFeed.FeedURL != wantFeedURL {
		t.Fatalf("expected available sparkle_feed (%s), got %+v", wantFeedURL, ins.SparkleFeed)
	}

	resp, err := ts.Client().Get(wantFeedURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public appcast expected 200, got %d", resp.StatusCode)
	}

	// 4. Enable password and share-link access protection -> access_restricted in MCP + 404 on public appcast
	for _, mode := range []string{"password", "link"} {
		if err := db.Model(&store.Product{}).Where("id = ?", prod.ID).Updates(map[string]any{
			"access_mode":   mode,
			"password_hash": "pbkdf2-sha256$600000$salt$hash",
		}).Error; err != nil {
			t.Fatal(err)
		}

		ins = inspectResp{}
		call("aota_inspect_product", map[string]any{"product": prod.Slug}, &ins)
		if ins.Product.AccessMode != mode {
			t.Fatalf("mode %s: product.access_mode = %q", mode, ins.Product.AccessMode)
		}
		if ins.SparkleFeed.PublicAvailable || ins.SparkleFeed.Status != "access_restricted" || ins.SparkleFeed.FeedURL != "" {
			t.Fatalf("mode %s: unexpected sparkle_feed: %+v", mode, ins.SparkleFeed)
		}
		if !strings.Contains(ins.SparkleFeed.Reason, "404") || !strings.Contains(ins.SparkleFeed.Reason, "aota_inspect_product") {
			t.Fatalf("mode %s: expected actionable reason mentioning 404 and aota_inspect_product, got %q", mode, ins.SparkleFeed.Reason)
		}
		if len(ins.Variants) != 1 || len(ins.Variants[0].Releases) != 1 || ins.Variants[0].Releases[0].SparkleEdSignature == "" {
			t.Fatalf("mode %s: authenticated inspect should still expose macOS release and signature: %+v", mode, ins.Variants)
		}
		if wantRelURL := ts.URL + "/products/" + prod.Slug + "?r=rel_mac_sig"; ins.Variants[0].Releases[0].ReleaseURL != wantRelURL {
			t.Fatalf("mode %s: release_url=%q, want %q", mode, ins.Variants[0].Releases[0].ReleaseURL, wantRelURL)
		}

		// Verify aota_list_products also surfaces access_mode & sparkle_feed summary.
		var listed struct {
			Items []struct {
				Slug        string `json:"slug"`
				AccessMode  string `json:"access_mode"`
				SparkleFeed struct {
					PublicAvailable bool   `json:"public_available"`
					Status          string `json:"status"`
				} `json:"sparkle_feed"`
			} `json:"items"`
		}
		call("aota_list_products", map[string]any{"q": prod.Slug}, &listed)
		if len(listed.Items) != 1 || listed.Items[0].AccessMode != mode || listed.Items[0].SparkleFeed.Status != "access_restricted" || listed.Items[0].SparkleFeed.PublicAvailable {
			t.Fatalf("mode %s: unexpected aota_list_products summary: %+v", mode, listed)
		}

		// Public appcast MUST continue returning 404 without leaking protected artifacts!
		for _, q := range []string{"", "?arch=arm64", "?arch=arm64&limit=100"} {
			r, err := ts.Client().Get(wantFeedURL + q)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode != http.StatusNotFound {
				t.Fatalf("mode %s GET %s%s: got %d, want 404 body=%s", mode, wantFeedURL, q, r.StatusCode, string(body))
			}
			if strings.Contains(string(body), "rel_mac_sig") {
				t.Fatalf("mode %s leaked release ID in 404 response: %s", mode, string(body))
			}
		}
	}
}
