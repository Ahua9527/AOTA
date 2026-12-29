package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

// TestPersonalTokensScopeRESTAndMCP checks that a personal token reaches only
// its granted products over REST and MCP, owns products it creates, and cannot
// use admin-only endpoints; and that MCP deletes require an exact confirmation.
func TestPersonalTokensScopeRESTAndMCP(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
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
	cfg.Server.SecondaryDomains = []string{"https://alt.example"}
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	rest := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Auth-Token", token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var env map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		data, _ := env["data"].(map[string]any)
		return w.Code, data
	}
	for _, slug := range []string{"mine", "theirs"} {
		if code, _ := rest(http.MethodPost, "/admin/api/products", "test-admin", `{"name":"`+slug+`","slug":"`+slug+`"}`); code != http.StatusCreated {
			t.Fatalf("create %s: HTTP %d", slug, code)
		}
	}

	// Token management is admin-only; the plaintext is returned once and only its hash is stored.
	if code, _ := rest(http.MethodPost, "/admin/api/tokens", "test-upload", `{"name":"x"}`); code != http.StatusForbidden {
		t.Fatalf("unknown token managed tokens: HTTP %d", code)
	}
	if code, _ := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"Ann","product_ids":["missing"]}`); code != http.StatusBadRequest {
		t.Fatalf("unknown product accepted: HTTP %d", code)
	}
	code, data := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"Ann","product_ids":["mine"]}`)
	tok, _ := data["token"].(map[string]any)
	secret, _ := tok["token"].(string)
	if code != http.StatusCreated || !strings.HasPrefix(secret, "ffp_") {
		t.Fatalf("create token: HTTP %d %v", code, data)
	}
	var stored store.AccessToken
	if err := db.First(&stored).Error; err != nil || stored.TokenHash == secret || strings.Contains(stored.TokenHash, secret) {
		t.Fatalf("token stored in plaintext or missing: %+v err=%v", stored, err)
	}

	// REST: only granted products are visible; others look missing; admin-only routes are closed.
	if code, data := rest(http.MethodGet, "/admin/api/products", secret, ""); code != http.StatusOK || data["total"] != float64(1) {
		t.Fatalf("member product list: HTTP %d %v", code, data)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products/theirs", secret, ""); code != http.StatusNotFound {
		t.Fatalf("member read foreign product: HTTP %d", code)
	}
	if code, _ := rest(http.MethodDelete, "/admin/api/products/theirs", secret, ""); code != http.StatusNotFound {
		t.Fatalf("member deleted foreign product: HTTP %d", code)
	}
	for _, path := range []string{"/admin/api/settings", "/admin/api/ios_devices", "/admin/api/events", "/admin/api/telemetry/summary", "/admin/api/telemetry/trace?session_id=ses_12345678", "/admin/api/tokens"} {
		if code, _ := rest(http.MethodGet, path, secret, ""); code != http.StatusForbidden {
			t.Fatalf("member reached admin-only %s: HTTP %d", path, code)
		}
	}
	if code, data := rest(http.MethodGet, "/api/whoami", secret, ""); code != http.StatusOK || data["scope"] != "member" || data["name"] != "Ann" {
		t.Fatalf("member whoami: HTTP %d %v", code, data)
	}
	if code, _ := rest(http.MethodPost, "/admin/api/products", secret, `{"name":"Fresh","slug":"fresh"}`); code != http.StatusCreated {
		t.Fatalf("member create product: HTTP %d", code)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products/fresh", secret, ""); code != http.StatusOK {
		t.Fatalf("member cannot read the product it created: HTTP %d", code)
	}

	// MCP as the personal token.
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		transport := &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			req := r.Clone(r.Context())
			req.Header.Set("Authorization", "Bearer "+token)
			return ts.Client().Transport.RoundTrip(req)
		})}}
		s, err := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil).Connect(t.Context(), transport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	call := func(s *mcp.ClientSession, name string, args map[string]any) (bool, map[string]any) {
		t.Helper()
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return !res.IsError, out
	}
	member := connect(secret)
	tools, err := member.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if slices.Contains(names, "aota_list_events") || slices.Contains(names, "aota_list_devices") || slices.Contains(names, "aota_update_device") || !slices.Contains(names, "aota_delete_product") {
		t.Fatalf("member tool list: %v", names)
	}
	if ok, out := call(member, "aota_list_products", nil); !ok || out["total"] != float64(2) {
		t.Fatalf("member MCP list: %v", out)
	}
	if ok, _ := call(member, "aota_inspect_product", map[string]any{"product": "theirs"}); ok {
		t.Fatal("member inspected a foreign product over MCP")
	}
	if ok, out := call(member, "aota_create_product", map[string]any{"name": "Draft"}); !ok {
		t.Fatalf("member MCP create: %v", out)
	} else if ok, _ := call(member, "aota_inspect_product", map[string]any{"product": out["slug"]}); !ok {
		t.Fatal("member cannot inspect the product it created over MCP")
	}

	// Publishing needs an installable release; deletes need the exact ID as confirmation.
	if ok, _ := call(member, "aota_publish_product", map[string]any{"product": "mine"}); ok {
		t.Fatal("published a product without releases")
	}
	var mine store.Product
	db.First(&mine, "slug = ?", "mine")
	if ok, out := call(member, "aota_delete_product", map[string]any{"target": "mine", "confirm": "mine"}); ok {
		t.Fatalf("delete accepted a slug as confirmation: %v", out)
	}
	if ok, out := call(member, "aota_delete_product", map[string]any{"target": "mine", "confirm": mine.ID}); !ok || out["deleted"] != mine.ID {
		t.Fatalf("confirmed delete: %v", out)
	}
	var grants int64
	db.Model(&store.AccessTokenProduct{}).Where("product_id = ?", mine.ID).Count(&grants)
	if grants != 0 {
		t.Fatalf("token grants left after product delete: %d", grants)
	}

	// Admin MCP: extra tools, the skill resource, the workflow prompt, and a secondary-domain Host.
	admin := connect("test-admin")
	tools, _ = admin.ListTools(t.Context(), nil)
	names = names[:0]
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "aota_list_events") || !slices.Contains(names, "aota_list_devices") || !slices.Contains(names, "aota_update_device") {
		t.Fatalf("admin tool list: %v", names)
	}
	if res, err := admin.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "aota://skill"}); err != nil || !strings.Contains(res.Contents[0].Text, "name: aota") {
		t.Fatalf("skill resource: %v", err)
	}
	if res, err := admin.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "aota_release_workflow", Arguments: map[string]string{"product": "orbit"}}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("workflow prompt: %v", err)
	}
	for _, tc := range []struct {
		host string
		want int
	}{{"alt.example", http.StatusOK}, {"evil.example", http.StatusForbidden}} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Host = tc.host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer test-admin")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("Host %s: expected HTTP %d, got %d", tc.host, tc.want, w.Code)
		}
	}

	// Revoking the token closes REST and MCP at once.
	if code, _ := rest(http.MethodDelete, "/admin/api/tokens/"+stored.ID, "test-admin", ""); code != http.StatusOK {
		t.Fatalf("revoke: HTTP %d", code)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products", secret, ""); code != http.StatusForbidden {
		t.Fatalf("revoked token still works: HTTP %d", code)
	}
}

func setupAccessTokenTestServer(t *testing.T, l logger.Interface) (*gorm.DB, *gin.Engine, *httptest.Server, *config.Config) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	gormCfg := &gorm.Config{}
	if l != nil {
		gormCfg.Logger = l
	} else {
		gormCfg.Logger = logger.Default.LogMode(logger.Silent)
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota_tokens.db")), gormCfg)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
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
	handlers.ConfigureDBReadCache(db, cfg.ReadCacheTTL())
	server.RegisterRoutes(router, db, cfg)
	ts.Start()
	return db, router, ts, cfg
}

// TestPersonalTokenLifecycleImmediateRevocationAndZeroProducts verifies ironclad
// zero-staleness auth cache invalidation across creation, 0-product tokens, grant
// removal, token rotation (REST 403 + MCP 401), and token deletion.
func TestPersonalTokenLifecycleImmediateRevocationAndZeroProducts(t *testing.T) {
	db, router, ts, _ := setupAccessTokenTestServer(t, nil)

	rest := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Auth-Token", token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var env map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		data, _ := env["data"].(map[string]any)
		return w.Code, data
	}
	mcpStatus := func(token string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Host = ts.Listener.Addr().String()
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}

	// Seed two products with variants and releases.
	pA := store.Product{ID: "prd_a", Slug: "app-a", Name: "App A", Published: true}
	pB := store.Product{ID: "prd_b", Slug: "app-b", Name: "App B", Published: true}
	vA := store.Variant{ID: "var_a", ProductID: pA.ID, Platform: "ios", Identifier: "com.example.a", Published: true}
	vB := store.Variant{ID: "var_b", ProductID: pB.ID, Platform: "ios", Identifier: "com.example.b", Published: true}
	rA := store.Release{ID: "rel_a", VariantID: vA.ID, Version: "1.0.0", Build: 1}
	rB := store.Release{ID: "rel_b", VariantID: vB.ID, Version: "1.0.0", Build: 1}
	for _, rec := range []any{&pA, &pB, &vA, &vB, &rA, &rB} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 1. Token with 0 granted products: LEFT JOIN succeeds auth, denies product/variant/release access.
	code, data := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"ZeroGrants","product_ids":[]}`)
	if code != http.StatusCreated {
		t.Fatalf("create 0-grant token: HTTP %d %v", code, data)
	}
	zeroTok := data["token"].(map[string]any)
	zeroSecret := zeroTok["token"].(string)
	if code, d := rest(http.MethodGet, "/api/whoami", zeroSecret, ""); code != http.StatusOK || d["name"] != "ZeroGrants" {
		t.Fatalf("0-grant whoami: HTTP %d %v", code, d)
	}
	if code, d := rest(http.MethodGet, "/admin/api/products", zeroSecret, ""); code != http.StatusOK || d["total"] != float64(0) {
		t.Fatalf("0-grant list products: HTTP %d %v", code, d)
	}
	for _, reqSpec := range [][2]string{
		{http.MethodGet, "/admin/api/products/prd_a"},
		{http.MethodGet, "/admin/api/variants/var_a/stats"},
		{http.MethodPut, "/admin/api/releases/rel_a"},
	} {
		if code, _ := rest(reqSpec[0], reqSpec[1], zeroSecret, `{"changelog":"nope"}`); code != http.StatusNotFound {
			t.Fatalf("0-grant token accessed %s %s: HTTP %d, want 404", reqSpec[0], reqSpec[1], code)
		}
	}

	// 2. Token creation with grants -> immediate 200 access.
	code, data = rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"Scoped","product_ids":["prd_a","prd_b"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create token: HTTP %d %v", code, data)
	}
	tokObj := data["token"].(map[string]any)
	tokID := tokObj["id"].(string)
	secret1 := tokObj["token"].(string)
	if code, _ := rest(http.MethodGet, "/admin/api/products/prd_a", secret1, ""); code != http.StatusOK {
		t.Fatalf("newly created token prd_a: HTTP %d", code)
	}
	if code, _ := rest(http.MethodPut, "/admin/api/releases/rel_b", secret1, `{"changelog":"ok"}`); code != http.StatusOK {
		t.Fatalf("newly created token rel_b: HTTP %d", code)
	}

	// 3. Remove prd_b from grants -> IMMEDIATE 404 on prd_b and rel_b (zero cache staleness).
	if code, _ := rest(http.MethodPut, "/admin/api/tokens/"+tokID, "test-admin", `{"product_ids":["prd_a"]}`); code != http.StatusOK {
		t.Fatalf("update token grants: HTTP %d", code)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products/prd_b", secret1, ""); code != http.StatusNotFound {
		t.Fatalf("revoked product grant still accessible: HTTP %d, want 404", code)
	}
	if code, _ := rest(http.MethodPut, "/admin/api/releases/rel_b", secret1, `{"changelog":"stale"}`); code != http.StatusNotFound {
		t.Fatalf("revoked release grant still accessible: HTTP %d, want 404", code)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products/prd_a", secret1, ""); code != http.StatusOK {
		t.Fatalf("retained product grant prd_a failed: HTTP %d", code)
	}

	// 4. Rotate token -> old secret IMMEDIATELY rejected (REST 403, MCP 401), new secret IMMEDIATELY 200.
	code, data = rest(http.MethodPost, "/admin/api/tokens/"+tokID+"/rotate", "test-admin", "")
	if code != http.StatusOK {
		t.Fatalf("rotate token: HTTP %d %v", code, data)
	}
	secret2 := data["token"].(map[string]any)["token"].(string)
	if secret2 == secret1 {
		t.Fatal("rotate returned identical secret")
	}
	if code, _ := rest(http.MethodGet, "/api/whoami", secret1, ""); code != http.StatusForbidden {
		t.Fatalf("rotated-out secret still works on REST: HTTP %d, want 403", code)
	}
	if code := mcpStatus(secret1); code != http.StatusUnauthorized {
		t.Fatalf("rotated-out secret still works on MCP: HTTP %d, want 401", code)
	}
	if code, _ := rest(http.MethodGet, "/admin/api/products/prd_a", secret2, ""); code != http.StatusOK {
		t.Fatalf("rotated-in secret failed on REST: HTTP %d, want 200", code)
	}
	if code := mcpStatus(secret2); code != http.StatusOK {
		t.Fatalf("rotated-in secret failed on MCP: HTTP %d, want 200", code)
	}

	// 5. Delete token -> IMMEDIATELY rejected on REST (403) and MCP (401).
	if code, _ := rest(http.MethodDelete, "/admin/api/tokens/"+tokID, "test-admin", ""); code != http.StatusOK {
		t.Fatalf("delete token: HTTP %d", code)
	}
	if code, _ := rest(http.MethodGet, "/api/whoami", secret2, ""); code != http.StatusForbidden {
		t.Fatalf("deleted token still works on REST: HTTP %d, want 403", code)
	}
	if code := mcpStatus(secret2); code != http.StatusUnauthorized {
		t.Fatalf("deleted token still works on MCP: HTTP %d, want 401", code)
	}
}

// TestRequireProductAccessReleaseSingleJoinAndSQLCount verifies that :releaseID
// authorization uses a single JOIN query (1 SQL warm, 2 SQL cold) and preserves
// exact 404 responses for missing, orphaned, and unauthorized releases.
func TestRequireProductAccessReleaseSingleJoinAndSQLCount(t *testing.T) {
	counter := &benchSQLCounter{}
	db, _, _, cfg := setupAccessTokenTestServer(t, counter)

	pOwned := store.Product{ID: "prd_own", Slug: "own", Name: "Owned", Published: true}
	pOther := store.Product{ID: "prd_oth", Slug: "oth", Name: "Other", Published: true}
	vOwned := store.Variant{ID: "var_own", ProductID: pOwned.ID, Platform: "ios", Identifier: "com.example.own", Published: true}
	vOther := store.Variant{ID: "var_oth", ProductID: pOther.ID, Platform: "ios", Identifier: "com.example.oth", Published: true}
	relOwned := store.Release{ID: "rel_own", VariantID: vOwned.ID, Version: "1.0.0", Build: 1}
	relOther := store.Release{ID: "rel_oth", VariantID: vOther.ID, Version: "1.0.0", Build: 1}
	relOrphan := store.Release{ID: "rel_orphan", VariantID: "var_deleted", Version: "1.0.0", Build: 1}
	secret := middleware.PersonalTokenPrefix + "aa11bb22cc33dd44aa11bb22cc33dd44aa11bb22cc33dd44"
	tok := store.AccessToken{ID: "tok_relsql", Name: "SQLCheck", TokenHash: middleware.HashToken(secret), TokenPrefix: secret[:12]}
	for _, rec := range []any{&pOwned, &pOther, &vOwned, &vOther, &relOwned, &relOther, &relOrphan, &tok, &store.AccessTokenProduct{TokenID: tok.ID, ProductID: pOwned.ID}} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := gin.New()
	r.PUT("/admin/api/releases/:releaseID", middleware.RequirePrincipal(cfg, db), handlers.RequireProductAccess(db), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	call := func(relID string) (int, int64) {
		t.Helper()
		counter.count.Store(0)
		req := httptest.NewRequest(http.MethodPut, "/admin/api/releases/"+relID, nil)
		req.Header.Set("X-Auth-Token", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, counter.count.Load()
	}

	// Cold request: 1 auth LEFT JOIN + 1 release->variant JOIN = 2 SQL.
	if code, sqls := call("rel_own"); code != http.StatusOK || sqls != 2 {
		t.Fatalf("cold release access: code=%d sqls=%d, want 200 / 2", code, sqls)
	}
	// Warm request: 0 auth + 1 release->variant JOIN = 1 SQL.
	if code, sqls := call("rel_own"); code != http.StatusOK || sqls != 1 {
		t.Fatalf("warm release access: code=%d sqls=%d, want 200 / 1", code, sqls)
	}
	// Missing, orphaned, and unauthorized releases all answer 404 with 1 SQL (warm auth).
	for _, relID := range []string{"rel_missing", "rel_orphan", "rel_oth"} {
		if code, sqls := call(relID); code != http.StatusNotFound || sqls != 1 {
			t.Fatalf("release %s: code=%d sqls=%d, want 404 / 1", relID, code, sqls)
		}
	}
}

// TestAuthCacheDisabledWhenConfigureDBReadCacheTTLZero proves that disabling
// the shared DB read cache via handlers.ConfigureDBReadCache(db, 0) also
// disables the middleware auth cache (preventing stale tokens in serverless).
func TestAuthCacheDisabledWhenConfigureDBReadCacheTTLZero(t *testing.T) {
	counter := &benchSQLCounter{}
	db, router, ts, _ := setupAccessTokenTestServer(t, counter)

	secret := middleware.PersonalTokenPrefix + "bb22cc33dd44ee55bb22cc33dd44ee55bb22cc33dd44ee55"
	tok := store.AccessToken{ID: "tok_cfgt0", Name: "BeforeRawSQL", TokenHash: middleware.HashToken(secret), TokenPrefix: secret[:12]}
	if err := db.Create(&tok).Error; err != nil {
		t.Fatal(err)
	}

	whoami := func() (int, string, int64) {
		t.Helper()
		counter.count.Store(0)
		req := httptest.NewRequest(http.MethodGet, "/api/whoami", nil)
		req.Header.Set("X-Auth-Token", secret)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var env struct {
			Data struct {
				Name string `json:"name"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env.Data.Name, counter.count.Load()
	}

	// Warm the cache under default TTL: 1st request 1 SQL, 2nd request 0 SQL.
	if code, name, sqls := whoami(); code != http.StatusOK || name != "BeforeRawSQL" || sqls != 1 {
		t.Fatalf("cold whoami: code=%d name=%q sqls=%d", code, name, sqls)
	}
	if code, name, sqls := whoami(); code != http.StatusOK || name != "BeforeRawSQL" || sqls != 0 {
		t.Fatalf("warm whoami: code=%d name=%q sqls=%d", code, name, sqls)
	}

	// Disable read cache via ConfigureDBReadCache(db, 0); raw SQL bypassing GORM hooks must be observed immediately.
	handlers.ConfigureDBReadCache(db, 0)
	if err := db.Exec("UPDATE access_tokens SET name = 'AfterRawSQL' WHERE id = ?", tok.ID).Error; err != nil {
		t.Fatal(err)
	}
	if code, name, sqls := whoami(); code != http.StatusOK || name != "AfterRawSQL" || sqls != 1 {
		t.Fatalf("TTL=0 whoami served stale cache: code=%d name=%q sqls=%d", code, name, sqls)
	}
	// Raw SQL delete must also take effect immediately on both REST and MCP.
	if err := db.Exec("DELETE FROM access_tokens WHERE id = ?", tok.ID).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := whoami(); code != http.StatusForbidden {
		t.Fatalf("TTL=0 deleted token still accepted on REST: HTTP %d, want 403", code)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Host = ts.Listener.Addr().String()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("TTL=0 deleted token still accepted on MCP: HTTP %d, want 401", w.Code)
	}
}

// TestPersonalTokenConcurrentMultiTenantStress runs 32 concurrent goroutines
// interleaving Token A, Token B, admin grant updates, and AdminCreateProduct
// to verify defensive cloning, cache invalidation, and tenant isolation under -race.
func TestPersonalTokenConcurrentMultiTenantStress(t *testing.T) {
	db, router, ts, _ := setupAccessTokenTestServer(t, nil)

	rest := func(method, path, token, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Auth-Token", token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var env map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		data, _ := env["data"].(map[string]any)
		return w.Code, data
	}

	// Connect an MCP client as Token A after creation so aota_create_product
	// (which mutates principal.Products in-place) is exercised concurrently too.
	mcpCreateProduct := func(token, name string) (string, error) {
		transport := &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			req := r.Clone(r.Context())
			req.Header.Set("Authorization", "Bearer "+token)
			return ts.Client().Transport.RoundTrip(req)
		})}}
		s, err := mcp.NewClient(&mcp.Implementation{Name: "aota-stress", Version: "1"}, nil).Connect(t.Context(), transport, nil)
		if err != nil {
			return "", err
		}
		defer s.Close()
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_create_product", Arguments: map[string]any{"name": name}})
		if err != nil {
			return "", err
		}
		if res.IsError {
			return "", fmt.Errorf("aota_create_product returned error: %+v", res.StructuredContent)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		id, _ := out["id"].(string)
		if id == "" {
			return "", fmt.Errorf("aota_create_product missing id: %v", out)
		}
		return id, nil
	}

	pA := store.Product{ID: "prd_mt_a", Slug: "mt-a", Name: "MT A", Published: true}
	pB := store.Product{ID: "prd_mt_b", Slug: "mt-b", Name: "MT B", Published: true}
	pC := store.Product{ID: "prd_mt_c", Slug: "mt-c", Name: "MT C", Published: true}
	pShared := store.Product{ID: "prd_mt_s", Slug: "mt-s", Name: "MT Shared", Published: true}
	for _, p := range []*store.Product{&pA, &pB, &pC, &pShared} {
		if err := db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
	}

	code, dA := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"TenantA","product_ids":["prd_mt_a"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create tokenA: %d %v", code, dA)
	}
	secretA := dA["token"].(map[string]any)["token"].(string)

	code, dB := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"TenantB","product_ids":["prd_mt_b"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create tokenB: %d %v", code, dB)
	}
	secretB := dB["token"].(map[string]any)["token"].(string)

	code, dC := rest(http.MethodPost, "/admin/api/tokens", "test-admin", `{"name":"TenantC","product_ids":["prd_mt_c"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create tokenC: %d %v", code, dC)
	}
	tokC := dC["token"].(map[string]any)
	tokCID, secretC := tokC["id"].(string), tokC["token"].(string)

	const workers = 32
	const iters = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				switch id % 4 {
				case 0:
					// Token A reads its own product and must never see Token B's product.
					if code, _ := rest(http.MethodGet, "/admin/api/products/prd_mt_a", secretA, ""); code != http.StatusOK {
						errCh <- fmt.Errorf("worker %d tokenA lost prd_mt_a: HTTP %d", id, code)
						return
					}
					if code, _ := rest(http.MethodGet, "/admin/api/products/prd_mt_b", secretA, ""); code != http.StatusNotFound {
						errCh <- fmt.Errorf("worker %d tokenA accessed foreign prd_mt_b: HTTP %d", id, code)
						return
					}
				case 1:
					// Token B reads its own product and must never see Token A's product.
					if code, _ := rest(http.MethodGet, "/admin/api/products/prd_mt_b", secretB, ""); code != http.StatusOK {
						errCh <- fmt.Errorf("worker %d tokenB lost prd_mt_b: HTTP %d", id, code)
						return
					}
					if code, _ := rest(http.MethodGet, "/admin/api/products/prd_mt_a", secretB, ""); code != http.StatusNotFound {
						errCh <- fmt.Errorf("worker %d tokenB accessed foreign prd_mt_a: HTTP %d", id, code)
						return
					}
				case 2:
					// Token A creates a new product via REST AdminCreateProduct and MCP aota_create_product
					// (which mutates principal.Products in-place): must immediately be readable by A, never by B or C.
					if i%10 == 0 {
						slug := fmt.Sprintf("mt-created-%d-%d", id, i)
						c, data := rest(http.MethodPost, "/admin/api/products", secretA, fmt.Sprintf(`{"name":"%s","slug":"%s"}`, slug, slug))
						if c != http.StatusCreated {
							errCh <- fmt.Errorf("worker %d create product %s: HTTP %d", id, slug, c)
							return
						}
						createdID := data["product"].(map[string]any)["id"].(string)
						if c, _ := rest(http.MethodGet, "/admin/api/products/"+createdID, secretA, ""); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d tokenA could not read newly created %s: HTTP %d", id, createdID, c)
							return
						}
						if c, _ := rest(http.MethodGet, "/admin/api/products/"+createdID, secretB, ""); c != http.StatusNotFound {
							errCh <- fmt.Errorf("worker %d tokenB leaked newly created %s: HTTP %d", id, createdID, c)
							return
						}
						if c, _ := rest(http.MethodGet, "/admin/api/products/"+createdID, secretC, ""); c != http.StatusNotFound {
							errCh <- fmt.Errorf("worker %d tokenC leaked newly created %s: HTTP %d", id, createdID, c)
							return
						}
					} else if i%10 == 5 {
						createdID, err := mcpCreateProduct(secretA, fmt.Sprintf("mcp-mt-%d-%d", id, i))
						if err != nil {
							errCh <- fmt.Errorf("worker %d mcp aota_create_product: %v", id, err)
							return
						}
						if c, _ := rest(http.MethodGet, "/admin/api/products/"+createdID, secretA, ""); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d tokenA could not read MCP-created %s: HTTP %d", id, createdID, c)
							return
						}
						if c, _ := rest(http.MethodGet, "/admin/api/products/"+createdID, secretB, ""); c != http.StatusNotFound {
							errCh <- fmt.Errorf("worker %d tokenB leaked MCP-created %s: HTTP %d", id, createdID, c)
							return
						}
					} else {
						if c, _ := rest(http.MethodGet, "/api/whoami", secretA, ""); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d tokenA whoami: HTTP %d", id, c)
							return
						}
					}
				case 3:
					// Admin toggles prd_mt_s on Token C (invalidating cache globally while A/B/C traffic flows).
					if i%6 == 0 {
						if c, _ := rest(http.MethodPut, "/admin/api/tokens/"+tokCID, "test-admin", `{"product_ids":["prd_mt_c","prd_mt_s"]}`); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d grant prd_mt_s: HTTP %d", id, c)
							return
						}
					} else if i%6 == 3 {
						if c, _ := rest(http.MethodPut, "/admin/api/tokens/"+tokCID, "test-admin", `{"product_ids":["prd_mt_c"]}`); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d revoke prd_mt_s: HTTP %d", id, c)
							return
						}
					} else {
						if c, _ := rest(http.MethodGet, "/admin/api/products/prd_mt_c", secretC, ""); c != http.StatusOK {
							errCh <- fmt.Errorf("worker %d tokenC lost prd_mt_c: HTTP %d", id, c)
							return
						}
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

type benchSQLCounter struct {
	count atomic.Int64
}

func (l *benchSQLCounter) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *benchSQLCounter) Info(context.Context, string, ...any)     {}
func (l *benchSQLCounter) Warn(context.Context, string, ...any)     {}
func (l *benchSQLCounter) Error(context.Context, string, ...any)    {}
func (l *benchSQLCounter) Trace(context.Context, time.Time, func() (string, int64), error) {
	l.count.Add(1)
}

func benchmarkReleaseProductAccess(b *testing.B, serverless bool) {
	gin.SetMode(gin.ReleaseMode)
	counter := &benchSQLCounter{}
	db, err := gorm.Open(sqlite.Open(filepath.Join(b.TempDir(), "release_access_bench.db")), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, _ := db.DB()
	b.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		b.Fatal(err)
	}

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"bench-admin"}
	cfg.Server.Serverless = serverless
	handlers.ConfigureDBReadCache(db, cfg.ReadCacheTTL())

	p := store.Product{ID: "prd_relbench", Slug: "relbench", Name: "RelBench", Published: true}
	v := store.Variant{ID: "var_relbench", ProductID: p.ID, Platform: "ios", Identifier: "com.example.relbench", Published: true}
	rel := store.Release{ID: "rel_relbench", VariantID: v.ID, Version: "1.0.0", Build: 1}
	secret := middleware.PersonalTokenPrefix + "112233445566778811223344556677881122334455667788"
	tok := store.AccessToken{ID: "tok_relbench", Name: "Bench", TokenHash: middleware.HashToken(secret), TokenPrefix: secret[:12], TokenCiphertext: make([]byte, 96)}
	if err := db.Create(&p).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Create(&v).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Create(&rel).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Create(&tok).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Create(&store.AccessTokenProduct{TokenID: tok.ID, ProductID: p.ID}).Error; err != nil {
		b.Fatal(err)
	}

	r := gin.New()
	r.PUT("/admin/api/releases/:releaseID", middleware.RequirePrincipal(cfg, db), handlers.RequireProductAccess(db), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Warm one request outside timed loop.
	warmReq := httptest.NewRequest(http.MethodPut, "/admin/api/releases/rel_relbench", nil)
	warmReq.Header.Set("X-Auth-Token", secret)
	warmW := httptest.NewRecorder()
	r.ServeHTTP(warmW, warmReq)
	if warmW.Code != http.StatusOK {
		b.Fatalf("warm status=%d", warmW.Code)
	}

	counter.count.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/releases/rel_relbench", nil)
		req.Header.Set("X-Auth-Token", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d", w.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counter.count.Load())/float64(b.N), "sql/op")
}

func BenchmarkRequirePrincipalAndReleaseProductAccessWarm(b *testing.B) {
	benchmarkReleaseProductAccess(b, false)
}

func BenchmarkRequirePrincipalAndReleaseProductAccessNoCache(b *testing.B) {
	benchmarkReleaseProductAccess(b, true)
}
