package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server"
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
		Variants []struct {
			ID       string
			Releases []struct {
				ID, Version string
				Build       int64
				DownloadURL string `json:"download_url"`
			}
		}
	}
	call("aota_inspect_product", product, &info)
	if len(info.Variants) != 1 || info.Variants[0].ID != first.ID || len(info.Variants[0].Releases) != 1 {
		t.Fatalf("wrong variant/release count: %+v", info)
	}
	receipt := info.Variants[0].Releases[0]
	if receipt.ID != release.ID || receipt.Version != release.Version || receipt.Build != release.Build || receipt.DownloadURL != ts.URL+"/d/"+release.ID {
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
