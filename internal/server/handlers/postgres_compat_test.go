package handlers

import (
	"compress/gzip"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestCountPublicProfileDevices(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"empty", "", -1},
		{"whitespace", "   \n\t ", -1},
		{"null", "null", -1},
		{"object", `{"a":1}`, -1},
		{"malformed array", `["udid1", broken`, -1},
		{"empty array", `[]`, 0},
		{"leading whitespace array", " \t\n [\"u1\", \"u2\"] ", 2},
		{"non-string JSON array", `[1, 2, 3]`, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countPublicProfileDevices(tc.raw); got != tc.want {
				t.Fatalf("countPublicProfileDevices(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestServerRedactionHintsRedactsPostgresCredentials(t *testing.T) {
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "redact.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.CloseDB(db) })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.internal.example.com"
	cfg.Auth.AdminTokens = []string{"admin-tok-secret-999"}
	cfg.Server.Database.Driver = "postgres"
	cfg.Server.Database.DSN = "postgres://aota:CloudSQLSuperPass%21@/aota?host=/cloudsql/proj:us-central1:pg&sslmode=disable"
	cfg.Server.ServerlessSecret = []byte("serverless-shared-secret-999")

	rec, recorded := recordServerDetectedIssue(db, cfg, detectedIssueInput{
		Source:     "api",
		Operation:  issuereport.OperationUpload,
		Code:       "DB",
		Message:    "failed to query " + cfg.Server.Database.DSN + " with CloudSQLSuperPass! and serverless-shared-secret-999",
		StatusCode: http.StatusInternalServerError,
	})
	if !recorded {
		t.Fatal("expected server DB error to be recorded as a detected issue")
	}
	for _, secret := range []string{"CloudSQLSuperPass!", "CloudSQLSuperPass%21", "/cloudsql/proj:us-central1:pg", "serverless-shared-secret-999"} {
		if strings.Contains(rec.ErrorMessage, secret) {
			t.Fatalf("detected issue leaked secret %q in %q", secret, rec.ErrorMessage)
		}
	}
}

type mockHandlerPGConnector struct {
	mu      sync.Mutex
	queries []string
	onQuery func(query string, args []driver.NamedValue) (driver.Rows, error)
}

func (c *mockHandlerPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockHandlerPGConn{c: c}, nil
}
func (c *mockHandlerPGConnector) Driver() driver.Driver { return mockHandlerPGDriver{} }

type mockHandlerPGDriver struct{}

func (mockHandlerPGDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }

type mockHandlerPGConn struct{ c *mockHandlerPGConnector }

func (*mockHandlerPGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*mockHandlerPGConn) Close() error                        { return nil }
func (*mockHandlerPGConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (h *mockHandlerPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	h.c.mu.Lock()
	h.c.queries = append(h.c.queries, query)
	cb := h.c.onQuery
	h.c.mu.Unlock()
	if cb != nil {
		return cb(query, args)
	}
	return &mockHandlerRows{cols: []string{"ok"}}, nil
}

type mockHandlerRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *mockHandlerRows) Columns() []string { return r.cols }
func (r *mockHandlerRows) Close() error      { return nil }
func (r *mockHandlerRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openMockPostgresHandlerDB(t *testing.T, onQuery func(string, []driver.NamedValue) (driver.Rows, error)) (*gorm.DB, *mockHandlerPGConnector) {
	t.Helper()
	conn := &mockHandlerPGConnector{onQuery: onQuery}
	sqlDB := sql.OpenDB(conn)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatalf("open mock postgres gorm db: %v", err)
	}
	return db, conn
}

func TestPostgresHandlerDialectBranches(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("loadPublicProfilesByIDs avoids SQLite json functions on Postgres", func(t *testing.T) {
		db, conn := openMockPostgresHandlerDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			return &mockHandlerRows{
				cols: []string{
					"release_id", "uuid", "name", "team_id", "team_name",
					"app_id_name", "app_id_prefix", "bundle_id", "platform", "profile_type",
					"provisions_all_devices", "creation_date", "expiration_date", "provisioned_devices",
				},
				data: [][]driver.Value{
					{"rel_1", "u1", "AdHoc", "T1", "Team", "App", "T1", "com.example", "iOS", "ad-hoc", false, now, now.Add(time.Hour), `["UDID-1","UDID-2"]`},
					{"rel_2", "u2", "Broken", "T1", "Team", "App", "T1", "com.example", "iOS", "ad-hoc", false, now, now.Add(time.Hour), `[malformed`},
				},
			}, nil
		})

		got, err := loadPublicProfilesByIDs(db, []string{"rel_1", "rel_2"})
		if err != nil {
			t.Fatalf("loadPublicProfilesByIDs: %v", err)
		}
		if got["rel_1"].DeviceCount != 2 {
			t.Fatalf("rel_1 DeviceCount = %d, want 2", got["rel_1"].DeviceCount)
		}
		if got["rel_2"].DeviceCount != -1 {
			t.Fatalf("rel_2 DeviceCount = %d, want -1 for malformed JSON", got["rel_2"].DeviceCount)
		}
		if len(conn.queries) != 1 {
			t.Fatalf("expected 1 query, got %d", len(conn.queries))
		}
		q := conn.queries[0]
		if strings.Contains(q, "json_valid") || strings.Contains(q, "json_array_length") || strings.Contains(q, "char(") {
			t.Fatalf("Postgres query contained SQLite-only function: %s", q)
		}
		if !strings.Contains(q, "COALESCE(provisions_all_devices,FALSE)") {
			t.Fatalf("expected boolean COALESCE(...,FALSE), got: %s", q)
		}
	})

	t.Run("webhook deliverPending uses timestamptz -infinity on Postgres", func(t *testing.T) {
		db, conn := openMockPostgresHandlerDB(t, func(string, []driver.NamedValue) (driver.Rows, error) {
			return &mockHandlerRows{cols: []string{"product_id", "kind", "url", "secret", "notified_at", "updated_at"}}, nil
		})
		n := &webhookNotifier{db: db, cfg: config.Default(), retry: map[string]webhookRetry{}}
		n.deliverPending(context.Background(), now)
		if len(conn.queries) != 1 {
			t.Fatalf("expected 1 query, got %d", len(conn.queries))
		}
		q := conn.queries[0]
		if !strings.Contains(q, "'-infinity'::timestamptz") || strings.Contains(q, "COALESCE(notified_at, '')") {
			t.Fatalf("unexpected Postgres webhook query: %s", q)
		}
	})

	t.Run("AdminTelemetryTrace omits SQLite unary +device_id on Postgres", func(t *testing.T) {
		db, conn := openMockPostgresHandlerDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			return &mockHandlerRows{cols: []string{"id"}}, nil
		})
		gin.SetMode(gin.TestMode)
		g := gin.New()
		g.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?device_id=dev_pg_1", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("AdminTelemetryTrace status=%d body=%s", w.Code, w.Body.String())
		}
		sawResignQuery := false
		for _, q := range conn.queries {
			if strings.Contains(q, "+device_id") {
				t.Fatalf("Postgres trace query used SQLite unary +device_id: %s", q)
			}
			if strings.Contains(q, "device_id = ''") && strings.Contains(q, "extra LIKE") {
				sawResignQuery = true
			}
		}
		if !sawResignQuery {
			t.Fatalf("expected Postgres batch resign query with device_id = '', saw queries: %v", conn.queries)
		}
	})

	t.Run("telemetryInChunkSize and async telemetry chunking use full batch sizes on Postgres", func(t *testing.T) {
		db, _ := openMockPostgresHandlerDB(t, nil)
		if got := telemetryInChunkSize(db); got != 400 {
			t.Fatalf("telemetryInChunkSize(postgres) = %d, want 400", got)
		}
		stop := ConfigureAsyncTelemetry(db, config.Default())
		t.Cleanup(func() {
			if stop != nil {
				_ = stop(context.Background())
			}
		})
		w := asyncTelemetryFor(db)
		if w == nil || w.insertChunkSize != DefaultAsyncTelemetryInsertChunkSize {
			t.Fatalf("asyncTelemetry insertChunkSize(postgres) = %v, want %d", w, DefaultAsyncTelemetryInsertChunkSize)
		}
	})
}

// TestPostgresLiveHandlersEndToEnd verifies full HTTP handlers, fixed dialect
// SQL queries, and streaming JSON logical backup against a live PostgreSQL
// instance when AOTA_TEST_POSTGRES_DSN is set.
func TestPostgresLiveHandlersEndToEnd(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("AOTA_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set AOTA_TEST_POSTGRES_DSN to run live PostgreSQL handler integration tests")
	}

	adminDB, err := store.OpenPostgresDB(dsn, true)
	if err != nil {
		t.Fatalf("OpenPostgresDB: %v", err)
	}
	t.Cleanup(func() { _ = store.CloseDB(adminDB) })

	schemaName := "aota_hdl_" + randHexN(6)
	if err := adminDB.Exec(`CREATE SCHEMA "` + schemaName + `"`).Error; err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_ = adminDB.Exec(`DROP SCHEMA IF EXISTS "` + schemaName + `" CASCADE`).Error
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := store.OpenPostgresDB(dsn+sep+"search_path="+schemaName, true)
	if err != nil {
		t.Fatalf("OpenPostgresDB(scoped): %v", err)
	}
	t.Cleanup(func() { _ = store.CloseDB(db) })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	cfg.Server.Serverless = true
	ConfigureDBReadCache(db, 0)

	now := time.Now().UTC().Truncate(time.Microsecond)
	prod := store.Product{ID: "prd_live1", Slug: "live-app", Name: "Live App", Published: true, CreatedAt: now, UpdatedAt: now}
	varIOS := store.Variant{ID: "var_live_ios", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.live", Published: true, CreatedAt: now, UpdatedAt: now}
	varMac := store.Variant{ID: "var_live_mac", ProductID: prod.ID, Platform: "macos", Arch: "arm64", Identifier: "com.example.live.mac", Published: true, CreatedAt: now, UpdatedAt: now}
	relIOS := store.Release{ID: "rel_live_ios", VariantID: varIOS.ID, Version: "1.0.0", Build: 10, DownloadCount: 7, SizeBytes: 1024, Channel: "stable", LANOnly: false, CreatedAt: now}
	relMac := store.Release{ID: "rel_live_mac", VariantID: varMac.ID, Version: "1.0.0", Build: 10, DownloadCount: 3, SizeBytes: 2048, Channel: "stable", LANOnly: false, CreatedAt: now}
	prof := store.ProvisioningProfile{
		ID: "pp_live1", ReleaseID: relIOS.ID, UUID: "uuid-1", Name: "AdHoc", BundleID: "com.example.live",
		Platform: "iOS", ProfileType: "ad-hoc", ProvisionsAllDevices: false,
		ProvisionedDevices: `["00008130-AAAA"]`, CreationDate: now, ExpirationDate: now.Add(24 * time.Hour), CreatedAt: now,
	}
	dev := store.IOSDevice{ID: "dev_live1", UDID: "00008130-AAAA", DeviceName: "QA iPhone", CreatedAt: now}
	ev := store.Event{Type: "resign", DeviceID: "", ProductID: prod.ID, VariantID: varIOS.ID, ReleaseID: relIOS.ID, Status: "ok", Extra: `{"device_ids":["dev_live1"]}`, Ts: now}
	hook := store.ProductWebhook{ProductID: prod.ID, Kind: "json", URL: "https://example.invalid/hook", NotifiedAt: now.Add(-time.Hour), UpdatedAt: now}

	for _, rec := range []any{&prod, &varIOS, &varMac, &relIOS, &relMac, &prof, &dev, &ev, &hook} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	gin.SetMode(gin.TestMode)
	g := gin.New()
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	g.GET("/api/products/:productID/latest", ProductLatestRelease(db, cfg))
	g.GET("/sparkle/:productID/appcast.xml", SparkleAppcast(db, cfg))
	g.GET("/ios/:releaseID/manifest.plist", IOSManifest(db, cfg))
	g.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))

	req := func(target, ua string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if ua != "" {
			r.Header.Set("User-Agent", ua)
		}
		g.ServeHTTP(w, r)
		return w
	}

	if w := req("/api/products/live-app?limit=5", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"device_count":1`) {
		t.Fatalf("ProductDetailJSON failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := req("/api/products/live-app/latest?platform=macos", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version":"1.0.0"`) {
		t.Fatalf("ProductLatestRelease failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := req("/sparkle/live-app/appcast.xml", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "rel_live_mac") {
		t.Fatalf("SparkleAppcast failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := req("/ios/rel_live_ios/manifest.plist", "iPhone/18.0"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "com.example.live") {
		t.Fatalf("IOSManifest failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := req("/admin/api/telemetry/trace?device_id=dev_live1", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"type":"resign"`) {
		t.Fatalf("AdminTelemetryTrace failed: status=%d body=%s", w.Code, w.Body.String())
	}

	// Admin product list CTE (with CAST(COALESCE(SUM(...), 0) AS BIGINT))
	items, total, err := listAdminProducts(db, &middleware.Principal{Admin: true}, productListFilter{Limit: 20})
	if err != nil || total != 1 || len(items) != 1 || items[0]["downloads"] != int64(10) {
		t.Fatalf("listAdminProducts failed: total=%d items=%+v err=%v", total, items, err)
	}

	// releasesMissingDevices CTE (COALESCE(pp.provisions_all_devices, FALSE) = FALSE)
	if _, err := releasesMissingDevices(db, []string{"00008130-BBBB"}); err != nil {
		t.Fatalf("releasesMissingDevices: %v", err)
	}

	// Streaming logical JSON backup round-trip
	archive := filepath.Join(t.TempDir(), "pg-backup.json.gz")
	if err := snapshotLogicalJSONContext(context.Background(), db, archive); err != nil {
		t.Fatalf("snapshotLogicalJSONContext: %v", err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var snap struct {
		Version int                        `json:"version"`
		Tables  map[string]json.RawMessage `json:"tables"`
	}
	if err := json.NewDecoder(zr).Decode(&snap); err != nil {
		t.Fatalf("decode backup snapshot: %v", err)
	}
	if snap.Version != 1 || len(snap.Tables) < 20 || !strings.Contains(string(snap.Tables["products"]), "prd_live1") {
		t.Fatalf("unexpected logical backup snapshot: version=%d tables=%d", snap.Version, len(snap.Tables))
	}
}
