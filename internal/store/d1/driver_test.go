package d1_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ahua9527/AOTA/internal/store"
	"github.com/Ahua9527/AOTA/internal/store/d1"
)

type mockD1Server struct {
	mu       sync.Mutex
	db       *sql.DB
	apiToken string
	server   *httptest.Server
	sqlLog   []string
}

func (m *mockD1Server) resetLog() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sqlLog = nil
}

func (m *mockD1Server) totalSQLStatements() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sqlLog)
}

func (m *mockD1Server) indexDDLStatements() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, s := range m.sqlLog {
		up := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(up, "CREATE INDEX") ||
			strings.HasPrefix(up, "CREATE UNIQUE INDEX") ||
			strings.HasPrefix(up, "DROP INDEX") {
			out = append(out, s)
		}
	}
	return out
}

func newMockD1Server(t *testing.T) *mockD1Server {
	t.Helper()
	rawDB, err := sql.Open("sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open sqlite mock: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = rawDB.Close() })

	m := &mockD1Server{
		db:       rawDB,
		apiToken: "test-cf-api-token",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/accounts/acct-1/d1/database/db-1/query", m.handleRESTQuery)
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func rejectForbiddenD1SQL(query string) string {
	up := strings.ToUpper(strings.TrimSpace(query))
	for _, prefix := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE SAVEPOINT"} {
		if strings.HasPrefix(up, prefix) {
			return "explicit transaction control statement is not authorized in D1: " + prefix
		}
	}
	if strings.Contains(up, "TEMP_STORE") {
		return "PRAGMA temp_store is not supported in D1"
	}
	if strings.Contains(up, "_CF_") {
		return "access to internal _cf_ table is not authorized"
	}
	return ""
}

func decodeMockParam(raw any) any {
	if n, ok := raw.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return raw
}

func encodeMockRESTCell(v any) any {
	if b, ok := v.([]byte); ok {
		nums := make([]int, len(b))
		for i, by := range b {
			nums[i] = int(by)
		}
		return nums
	}
	if t, ok := v.(time.Time); ok {
		return d1.FormatTimestamp(t)
	}
	return v
}

func (m *mockD1Server) runSQL(query string, args []any, mode string) ([]string, [][]any, int64, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sqlLog = append(m.sqlLog, query)
	if mode == "exec" && !strings.Contains(strings.ToUpper(query), "RETURNING") {
		res, err := m.db.Exec(query, args...)
		if err != nil {
			return nil, nil, 0, 0, err
		}
		id, _ := res.LastInsertId()
		aff, _ := res.RowsAffected()
		return nil, nil, id, aff, nil
	}
	rows, err := m.db.Query(query, args...)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, 0, 0, err
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, 0, 0, err
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, 0, err
	}
	return cols, out, 0, int64(len(out)), nil
}

func (m *mockD1Server) handleRESTQuery(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+m.apiToken {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"message": "unauthorized"}}})
		return
	}
	var req struct {
		SQL    string `json:"sql"`
		Params []any  `json:"params"`
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if rej := rejectForbiddenD1SQL(req.SQL); rej != "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"message": rej}}})
		return
	}
	args := make([]any, len(req.Params))
	for i, p := range req.Params {
		args[i] = decodeMockParam(p)
	}
	mode := "exec"
	up := strings.ToUpper(strings.TrimSpace(req.SQL))
	if strings.HasPrefix(up, "SELECT") || strings.HasPrefix(up, "PRAGMA") || strings.Contains(up, "RETURNING") {
		mode = "query"
	}
	cols, rows, lastID, changes, err := m.runSQL(req.SQL, args, mode)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"message": err.Error()}}})
		return
	}
	results := make([]map[string]any, len(rows))
	for i, row := range rows {
		obj := make(map[string]any, len(cols))
		for j, col := range cols {
			obj[col] = encodeMockRESTCell(row[j])
		}
		results[i] = obj
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"result": []map[string]any{{
			"success": true,
			"results": results,
			"meta":    map[string]any{"last_row_id": lastID, "changes": changes},
		}},
	})
}

func openTestGorm(t *testing.T, cfg d1.Config) *gorm.DB {
	t.Helper()
	conn, err := d1.NewConnector(cfg)
	if err != nil {
		t.Fatalf("new connector: %v", err)
	}
	sqlDB := sql.OpenDB(conn)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
		PrepareStmt:              false,
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
	})
	if err != nil {
		t.Fatalf("gorm open: %v", err)
	}
	return db
}

func TestD1DriverConformance(t *testing.T) {
	mock := newMockD1Server(t)
	db := openTestGorm(t, d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   mock.apiToken,
		APIBaseURL: mock.server.URL,
	})

	// Ping
	sqlDB, _ := db.DB()
	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("ping failed: %v", err)
	}

	// AutoMigrate twice (initial + idempotent)
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("first AutoMigrate failed: %v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("second AutoMigrate failed: %v", err)
	}

	// BLOB round-trip including arbitrary bytes and empty slice
	secretBytes := []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, 'a', 'b'}
	secret := store.SigningSecret{Scope: "team", Name: "ios-distribution.p12", Ciphertext: secretBytes, UpdatedAt: time.Now().UTC()}
	if err := db.Create(&secret).Error; err != nil {
		t.Fatalf("create SigningSecret: %v", err)
	}
	var gotSecret store.SigningSecret
	if err := db.Where("scope = ? AND name = ?", "team", "ios-distribution.p12").First(&gotSecret).Error; err != nil {
		t.Fatalf("read SigningSecret: %v", err)
	}
	if !bytes.Equal(gotSecret.Ciphertext, secretBytes) {
		t.Fatalf("blob mismatch: got %x, want %x", gotSecret.Ciphertext, secretBytes)
	}

	// OnConflict UpdateAll + OnConflict DoNothing + RowsAffected
	updatedBytes := []byte{0xde, 0xad, 0xbe, 0xef}
	secret.Ciphertext = updatedBytes
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&secret).Error; err != nil {
		t.Fatalf("upsert SigningSecret: %v", err)
	}
	if err := db.Where("scope = ? AND name = ?", "team", "ios-distribution.p12").First(&gotSecret).Error; err != nil || !bytes.Equal(gotSecret.Ciphertext, updatedBytes) {
		t.Fatalf("upsert mismatch: %x err=%v", gotSecret.Ciphertext, err)
	}

	keyRow := store.ServerKey{Name: "access-grant", Value: []byte{1, 2, 3, 4}}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&keyRow).Error; err != nil {
		t.Fatalf("insert ServerKey: %v", err)
	}
	resDup := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&store.ServerKey{Name: "access-grant", Value: []byte{9, 9, 9, 9}})
	if resDup.Error != nil || resDup.RowsAffected != 0 {
		t.Fatalf("duplicate DoNothing: err=%v rows=%d", resDup.Error, resDup.RowsAffected)
	}

	// Timestamp comparisons & nullable *time.Time & bool
	now := time.Now().UTC().Truncate(time.Millisecond)
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)
	if err := db.Create(&store.DeviceSession{TokenHash: "th_future", DeviceID: "dev_1", CreatedAt: now, ExpiresAt: future}).Error; err != nil {
		t.Fatalf("create future session: %v", err)
	}
	if err := db.Create(&store.DeviceSession{TokenHash: "th_past", DeviceID: "dev_2", CreatedAt: past, ExpiresAt: past}).Error; err != nil {
		t.Fatalf("create past session: %v", err)
	}
	var active []store.DeviceSession
	if err := db.Where("expires_at > ?", now).Find(&active).Error; err != nil || len(active) != 1 || active[0].TokenHash != "th_future" {
		t.Fatalf("timestamp query mismatch: active=%+v err=%v", active, err)
	}

	// Autoincrement Event (INSERT ... RETURNING)
	ev := store.Event{Type: "page_view", ProductID: "prd_1", Status: "ok", Ts: now}
	if err := db.Create(&ev).Error; err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if ev.ID == 0 {
		t.Fatalf("expected autoincrement Event.ID > 0")
	}

	// Transaction wrapper (no-op BeginTx must never send BEGIN/COMMIT)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Create(&store.AccessToken{ID: "tok_1", Name: "Alice", TokenHash: "hash1", TokenPrefix: "ffp_12345678", TokenCiphertext: []byte{}}).Error
	}); err != nil {
		t.Fatalf("transaction failed: %v", err)
	}
	var tok store.AccessToken
	if err := db.Where("id = ?", "tok_1").First(&tok).Error; err != nil || tok.Name != "Alice" {
		t.Fatalf("read AccessToken: %+v err=%v", tok, err)
	}

	// Literal question marks inside strings/comments + blob inlining
	if err := db.Exec("/* keep ? comment */ INSERT INTO signing_secrets (scope, name, ciphertext, updated_at) VALUES ('team', 'q?mark', ?, ?)", []byte{0x42, 0x43}, now).Error; err != nil {
		t.Fatalf("insert with ? in comment/literal: %v", err)
	}
	var qSecret store.SigningSecret
	if err := db.Where("name = ?", "q?mark").First(&qSecret).Error; err != nil || !reflect.DeepEqual(qSecret.Ciphertext, []byte{0x42, 0x43}) {
		t.Fatalf("read q?mark secret: %+v err=%v", qSecret, err)
	}

	// Empty table ColumnTypes introspection fallback
	colTypes, err := db.Migrator().ColumnTypes(&store.ResignJob{})
	if err != nil || len(colTypes) == 0 {
		t.Fatalf("empty table ColumnTypes failed: len=%d err=%v", len(colTypes), err)
	}
}

func TestD1RESTRejectsInvalidToken(t *testing.T) {
	mock := newMockD1Server(t)
	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   "wrong-api-token",
		APIBaseURL: mock.server.URL,
	})
	if err != nil {
		t.Fatalf("new connector: %v", err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()
	if err := sqlDB.Ping(); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("expected unauthorized error, got %v", err)
	}
}

var (
	expectedDroppedLegacyIndexes = []string{
		"idx_releases_lan_only",
		"idx_events_status",
		"idx_events_error_code",
		"idx_releases_app_created",
		"idx_upload_sessions_status",
		"idx_events_variant_id",
		"idx_releases_variant_id",
		"idx_releases_app_id",
		"idx_device_app_bindings_variant_id",
		"idx_ud_id_nonces_browser_token_hash",
		"idx_variants_platform",
		"idx_variants_product_id",
	}
	expectedNewPerfIndexes = []string{
		"idx_events_status_ts",
		"idx_events_error_code_ts",
		"idx_ios_devices_reg_created",
		"idx_ios_devices_ud_id_lower",
		"idx_releases_var_lan_build_created",
		"idx_releases_lan_only_active",
		"idx_releases_var_created",
		"idx_releases_var_dl",
		"idx_releases_app_build_created",
		"idx_upload_sessions_status_created",
		"idx_upload_sessions_status_updated",
		"idx_variants_prod_plat_pub_sort",
	}
)

func mockUserIndexSet(t *testing.T, rawDB *sql.DB) map[string]bool {
	t.Helper()
	rows, err := rawDB.Query("SELECT name FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex_%'")
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
}

func execSQLFileRaw(t *testing.T, rawDB *sql.DB, path string) {
	t.Helper()
	ddlBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cleaned strings.Builder
	for _, line := range strings.Split(string(ddlBytes), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		cleaned.WriteString(line)
		cleaned.WriteByte('\n')
	}
	for _, rawStmt := range strings.Split(cleaned.String(), ";") {
		stmt := strings.TrimSpace(rawStmt)
		if stmt == "" {
			continue
		}
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("exec statement from %s failed:\n%s\nerr: %v", filepath.Base(path), stmt, err)
		}
	}
}

func TestD1DriverAutoMigrateFreshAndWarmRestartIdempotent(t *testing.T) {
	mock := newMockD1Server(t)
	db := openTestGorm(t, d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   mock.apiToken,
		APIBaseURL: mock.server.URL,
	})

	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("fresh D1 AutoMigrate failed: %v", err)
	}
	idxs := mockUserIndexSet(t, mock.db)
	for _, dropped := range expectedDroppedLegacyIndexes {
		if idxs[dropped] {
			t.Fatalf("fresh D1 DB unexpectedly created legacy index %s", dropped)
		}
	}
	for _, want := range expectedNewPerfIndexes {
		if !idxs[want] {
			t.Fatalf("fresh D1 DB missing expected index %s", want)
		}
	}

	// Warm restart must fast-skip via schemaFingerprint in 1 HTTP RTT and 0 index DDL.
	mock.resetLog()
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("warm restart D1 AutoMigrate failed: %v", err)
	}
	if got := mock.totalSQLStatements(); got != 1 {
		t.Fatalf("expected 1 SQL HTTP RTT on warm D1 restart fast-skip, got %d", got)
	}
	if ddls := mock.indexDDLStatements(); len(ddls) != 0 {
		t.Fatalf("expected 0 index DDL statements on warm D1 restart, got %d: %v", len(ddls), ddls)
	}
}

func TestD1DriverAutoMigrateUpgradesLegacy0001SchemaAndPreservesRows(t *testing.T) {
	mock := newMockD1Server(t)

	// Pre-populate the remote D1 backend with the exact legacy 0001_init.sql schema.
	initPath := filepath.Join("..", "..", "..", "deploy", "cloudflare", "migrations", "0001_init.sql")
	execSQLFileRaw(t, mock.db, initPath)

	before := mockUserIndexSet(t, mock.db)
	for _, legacy := range expectedDroppedLegacyIndexes {
		if !before[legacy] {
			t.Fatalf("expected legacy index %s before D1 upgrade", legacy)
		}
	}

	// Seed existing data across every affected table, plus a stale PR #101
	// schema_fingerprint to prove upgrading from PR #101 -> PR #102 invalidates
	// the fast-skip cache and runs full AutoMigrate + reconcileSchemaIndexes.
	now := "2026-06-01T12:00:00.000Z"
	seedStmts := []string{
		`INSERT INTO server_keys (name, value) VALUES ('schema_fingerprint', X'76313a70723130312d7374616c65')`,
		`INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_d1', 'd1-app', 'D1 App', 1, '` + now + `', '` + now + `', 'public', 0)`,
		`INSERT INTO variants (id, product_id, platform, identifier, published, sort_order, created_at, updated_at) VALUES ('var_d1', 'prd_d1', 'ios', 'com.d1.app', 1, 0, '` + now + `', '` + now + `')`,
		`INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_d1_pub', 'app_d1', 'var_d1', '1.0.0', 10, 1024, 'aaa', 's3://a', 'a.ipa', '.ipa', 'application/octet-stream', 15, 0, '` + now + `')`,
		`INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_d1_lan', 'app_d1', 'var_d1', '1.0.1', 11, 2048, 'bbb', 's3://b', 'b.ipa', '.ipa', 'application/octet-stream', 0, 1, '` + now + `')`,
		`INSERT INTO events (ts, type, product_id, variant_id, release_id, status, error_code) VALUES ('` + now + `', 'download', 'prd_d1', 'var_d1', 'rel_d1_pub', 'failed', 'SIGN_TIMEOUT')`,
		`INSERT INTO ios_devices (id, ud_id, device_name, apple_registered, created_at) VALUES ('dev_d1', '00008130-ABCD5678', 'iPhone D1', 0, '` + now + `')`,
		`INSERT INTO device_app_bindings (id, device_id, ud_id, variant_id, created_at) VALUES ('bind_d1', 'dev_d1', '00008130-ABCD5678', 'var_d1', '` + now + `')`,
		`INSERT INTO ud_id_nonces (nonce, variant_id, browser_token_hash, created_at, expires_at, used) VALUES ('nonce_d1', 'var_d1', 'tokhash_d1', '` + now + `', '2026-06-02T12:00:00.000Z', 1)`,
		`INSERT INTO upload_sessions (id, product_id, variant_id, release_id, status, created_at, updated_at) VALUES ('upl_d1', 'prd_d1', 'var_d1', 'rel_d1_up', 'uploading', '` + now + `', '` + now + `')`,
	}
	for _, stmt := range seedStmts {
		if _, err := mock.db.Exec(stmt); err != nil {
			t.Fatalf("seed D1 statement failed: %s: %v", stmt, err)
		}
	}

	db := openTestGorm(t, d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   mock.apiToken,
		APIBaseURL: mock.server.URL,
	})

	// Pass 1: Upgrade existing legacy D1 database via Go D1 HTTP driver.
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("upgrade D1 AutoMigrate pass 1 failed: %v", err)
	}
	after := mockUserIndexSet(t, mock.db)
	for _, dropped := range expectedDroppedLegacyIndexes {
		if after[dropped] {
			t.Fatalf("pass 1: legacy index %s still exists after D1 AutoMigrate", dropped)
		}
	}
	for _, want := range expectedNewPerfIndexes {
		if !after[want] {
			t.Fatalf("pass 1: expected index %s missing after D1 AutoMigrate", want)
		}
	}

	// Pass 2: Warm restart over Go D1 HTTP driver must fast-skip in 1 HTTP RTT with 0 index DDL statements.
	mock.resetLog()
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("upgrade D1 AutoMigrate pass 2 failed: %v", err)
	}
	if got := mock.totalSQLStatements(); got != 1 {
		t.Fatalf("pass 2: expected 1 SQL HTTP RTT on warm D1 restart fast-skip, got %d", got)
	}
	if ddls := mock.indexDDLStatements(); len(ddls) != 0 {
		t.Fatalf("pass 2: expected 0 index DDL statements on warm D1 restart, got %d: %v", len(ddls), ddls)
	}

	// Verify all rows survived intact and new indexed queries work over the D1 driver.
	for tbl, want := range map[string]int64{
		"products":            1,
		"variants":            1,
		"releases":            2,
		"events":              1,
		"ios_devices":         1,
		"device_app_bindings": 1,
		"ud_id_nonces":        1,
		"upload_sessions":     1,
	} {
		var got int64
		if err := db.Table(tbl).Count(&got).Error; err != nil {
			t.Fatalf("count %s over D1: %v", tbl, err)
		}
		if got != want {
			t.Fatalf("table %s count = %d, want %d", tbl, got, want)
		}
	}

	var dev store.IOSDevice
	if err := db.Where("LOWER(ud_id) = LOWER(?)", "00008130-abcd5678").First(&dev).Error; err != nil || dev.ID != "dev_d1" {
		t.Fatalf("case-insensitive UDID lookup over D1 failed: dev=%+v err=%v", dev, err)
	}
	var lanRels []store.Release
	if err := db.Select("id, sha256, size_bytes").Where("lan_only AND id > ?", "").Order("id").Limit(500).Find(&lanRels).Error; err != nil {
		t.Fatalf("LANCacheLANOnly query over D1 failed: %v", err)
	}
	if len(lanRels) != 1 || lanRels[0].ID != "rel_d1_lan" || lanRels[0].SHA256 != "bbb" || lanRels[0].SizeBytes != 2048 {
		t.Fatalf("unexpected LANCacheLANOnly result over D1: %+v", lanRels)
	}
}
