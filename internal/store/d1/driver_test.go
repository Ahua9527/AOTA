package d1_test

import (
	"bytes"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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
	mu          sync.Mutex
	db          *sql.DB
	proxySecret []byte
	apiToken    string
	server      *httptest.Server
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
		db:          rawDB,
		proxySecret: []byte("test-proxy-hmac-secret-123456"),
		apiToken:    "test-cf-api-token",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_internal/d1/query", m.handleProxyQuery)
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

func decodeMockProxyParam(raw any) any {
	if obj, ok := raw.(map[string]any); ok {
		if obj["t"] == "blob" {
			if s, ok := obj["v"].(string); ok {
				b, _ := base64.StdEncoding.DecodeString(s)
				return b
			}
		}
	}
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

func encodeMockProxyCell(v any) any {
	if b, ok := v.([]byte); ok {
		return map[string]any{"t": "blob", "v": base64.StdEncoding.EncodeToString(b)}
	}
	if t, ok := v.(time.Time); ok {
		return d1.FormatTimestamp(t)
	}
	return v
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

func (m *mockD1Server) handleProxyQuery(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	ts := r.Header.Get("X-AOTA-D1-Timestamp")
	sig := r.Header.Get("X-AOTA-D1-Signature")
	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || abs64(time.Now().Unix()-tsInt) > 300 {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "expired timestamp"})
		return
	}
	want := d1.SignProxyRequest(m.proxySecret, ts, r.Method, r.URL.EscapedPath(), body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid signature"})
		return
	}
	var req struct {
		SQL    string `json:"sql"`
		Params []any  `json:"params"`
		Mode   string `json:"mode"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if rej := rejectForbiddenD1SQL(req.SQL); rej != "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": rej})
		return
	}
	args := make([]any, len(req.Params))
	for i, p := range req.Params {
		args[i] = decodeMockProxyParam(p)
	}
	cols, rows, lastID, changes, err := m.runSQL(req.SQL, args, req.Mode)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		return
	}
	encodedRows := make([][]any, len(rows))
	for i, row := range rows {
		er := make([]any, len(row))
		for j, cell := range row {
			er[j] = encodeMockProxyCell(cell)
		}
		encodedRows[i] = er
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"columns": cols,
		"rows":    encodedRows,
		"meta":    map[string]any{"last_row_id": lastID, "changes": changes},
	})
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
		args[i] = decodeMockProxyParam(p)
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

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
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

func TestD1DriverConformanceBothTransports(t *testing.T) {
	transports := []struct {
		name string
		cfg  func(*mockD1Server) d1.Config
	}{
		{
			name: "worker_proxy",
			cfg: func(m *mockD1Server) d1.Config {
				return d1.Config{
					ProxyURL:    m.server.URL + "/_internal/d1",
					ProxySecret: m.proxySecret,
				}
			},
		},
		{
			name: "rest_api",
			cfg: func(m *mockD1Server) d1.Config {
				return d1.Config{
					AccountID:  "acct-1",
					DatabaseID: "db-1",
					APIToken:   m.apiToken,
					APIBaseURL: m.server.URL,
				}
			},
		},
	}

	for _, tc := range transports {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockD1Server(t)
			db := openTestGorm(t, tc.cfg(mock))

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
		})
	}
}

func TestD1ProxyRejectsTamperedOrStaleHMAC(t *testing.T) {
	mock := newMockD1Server(t)
	conn, err := d1.NewConnector(d1.Config{
		ProxyURL:    mock.server.URL + "/_internal/d1",
		ProxySecret: []byte("wrong-secret-key-000000000000"),
	})
	if err != nil {
		t.Fatalf("new connector: %v", err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()
	if err := sqlDB.Ping(); err == nil || !strings.Contains(err.Error(), "invalid signature") {
		t.Fatalf("expected invalid signature error, got %v", err)
	}

	// Direct stale timestamp check against mock server.
	body := []byte(`{"sql":"SELECT 1","mode":"query"}`)
	oldTS := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	sig := d1.SignProxyRequest(mock.proxySecret, oldTS, http.MethodPost, "/_internal/d1/query", body)
	req, _ := http.NewRequest(http.MethodPost, mock.server.URL+"/_internal/d1/query", bytes.NewReader(body))
	req.Header.Set("X-AOTA-D1-Timestamp", oldTS)
	req.Header.Set("X-AOTA-D1-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stale timestamp returned %d, want 401", resp.StatusCode)
	}
}
