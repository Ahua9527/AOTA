package d1_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ahua9527/AOTA/internal/store/d1"
)

func TestD1TableColumnsCacheAndDDLInvalidation(t *testing.T) {
	mock := newMockD1Server(t)
	var totalReqs, pragmaReqs atomic.Int64

	countingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalReqs.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var probe struct {
			SQL string `json:"sql"`
		}
		if json.Unmarshal(raw, &probe) == nil &&
			strings.HasPrefix(strings.ToUpper(strings.TrimSpace(probe.SQL)), "PRAGMA TABLE_INFO") {
			pragmaReqs.Add(1)
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		mock.handleRESTQuery(w, r)
	}))
	defer countingSrv.Close()

	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   mock.apiToken,
		APIBaseURL: countingSrv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()

	if _, err := sqlDB.Exec("CREATE TABLE items (id TEXT PRIMARY KEY, name TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// First empty SELECT * fetches PRAGMA table_info once (2 RTTs total).
	totalReqs.Store(0)
	pragmaReqs.Store(0)
	rows, err := sqlDB.Query("SELECT * FROM items WHERE id = ?", "missing-1")
	if err != nil {
		t.Fatal(err)
	}
	cols, err := rows.Columns()
	_ = rows.Close()
	if err != nil || !reflect.DeepEqual(cols, []string{"id", "name"}) {
		t.Fatalf("first cols=%v err=%v", cols, err)
	}
	if totalReqs.Load() != 2 || pragmaReqs.Load() != 1 {
		t.Fatalf("first empty SELECT: total=%d pragma=%d, want 2 and 1", totalReqs.Load(), pragmaReqs.Load())
	}

	// Next 5 empty SELECT * queries (including mixed-case table name) must hit cache (5 RTTs, 0 PRAGMAs).
	totalReqs.Store(0)
	pragmaReqs.Store(0)
	for i := 0; i < 5; i++ {
		q := "SELECT * FROM items WHERE id = ?"
		if i%2 == 1 {
			q = "SELECT * FROM ITEMS WHERE id = ?"
		}
		r, err := sqlDB.Query(q, fmt.Sprintf("missing-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		c, err := r.Columns()
		_ = r.Close()
		if err != nil || !reflect.DeepEqual(c, []string{"id", "name"}) {
			t.Fatalf("cached cols=%v err=%v", c, err)
		}
	}
	if totalReqs.Load() != 5 || pragmaReqs.Load() != 0 {
		t.Fatalf("cached empty SELECTs: total=%d pragma=%d, want 5 and 0", totalReqs.Load(), pragmaReqs.Load())
	}

	// CREATE INDEX must NOT invalidate table columns cache.
	if _, err := sqlDB.Exec("CREATE INDEX idx_items_name ON items(name)"); err != nil {
		t.Fatal(err)
	}
	pragmaReqs.Store(0)
	rows, err = sqlDB.Query("SELECT * FROM items WHERE id = ?", "missing-after-idx")
	if err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if pragmaReqs.Load() != 0 {
		t.Fatalf("CREATE INDEX unexpectedly invalidated tableCols cache")
	}

	// ALTER TABLE MUST invalidate the cache so the new column is visible immediately.
	if _, err := sqlDB.Exec("/* migrate */ ALTER TABLE items ADD COLUMN label TEXT"); err != nil {
		t.Fatal(err)
	}
	pragmaReqs.Store(0)
	rows, err = sqlDB.Query("SELECT * FROM items WHERE id = ?", "missing-after-alter")
	if err != nil {
		t.Fatal(err)
	}
	cols, err = rows.Columns()
	_ = rows.Close()
	if err != nil || !reflect.DeepEqual(cols, []string{"id", "name", "label"}) {
		t.Fatalf("post-ALTER cols=%v err=%v, want [id name label]", cols, err)
	}
	if pragmaReqs.Load() != 1 {
		t.Fatalf("expected 1 PRAGMA after ALTER TABLE, got %d", pragmaReqs.Load())
	}

	// DROP TABLE + recreate with different columns MUST invalidate cache.
	if _, err := sqlDB.Exec("DROP TABLE items"); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec("CREATE TABLE items (id TEXT PRIMARY KEY, score INTEGER)"); err != nil {
		t.Fatal(err)
	}
	rows, err = sqlDB.Query("SELECT * FROM items WHERE id = ?", "missing-after-recreate")
	if err != nil {
		t.Fatal(err)
	}
	cols, err = rows.Columns()
	_ = rows.Close()
	if err != nil || !reflect.DeepEqual(cols, []string{"id", "score"}) {
		t.Fatalf("post-recreate cols=%v err=%v, want [id score]", cols, err)
	}
}

func TestD1ConcurrentBurstConnectionReuse(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"result": []map[string]any{{
				"success": true,
				"results": []map[string]any{{"v": 1}},
				"meta":    map[string]any{},
			}},
		})
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   "tok",
		APIBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(8)
	sqlDB.SetMaxIdleConns(8)

	for wave := 0; wave < 4; wave++ {
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var v int
				if err := sqlDB.QueryRowContext(context.Background(), "SELECT 1 AS v").Scan(&v); err != nil {
					t.Errorf("query failed: %v", err)
				}
			}()
		}
		wg.Wait()
	}

	dials := newConns.Load()
	// With MaxIdleConnsPerHost=16 and keep-alive body draining, 4 waves of 8
	// concurrent requests should open at most ~8 connections (vs 25-26 before).
	if dials > 10 {
		t.Fatalf("excessive TCP connection churn: %d dials for 4x8 burst (want <= 10)", dials)
	}
}

func TestD1StreamingDecodeEdgeCasesAnd5000Rows(t *testing.T) {
	t.Run("wire column order, varied row key order, all types", func(t *testing.T) {
		blobB64 := base64.StdEncoding.EncodeToString([]byte{0xde, 0xad, 0xbe, 0xef})
		// Deliberately non-alphabetical key order in row 0, shuffled order in row 1,
		// extra top-level "messages", and all cell value types.
		rawJSON := fmt.Sprintf(`{
			"messages": [{"code": 1, "message": "ok"}],
			"result": [{
				"meta": {"changes": 2, "last_row_id": 99, "duration": 0.42},
				"results": [
					{
						"z_str": "hello",
						"a_big": 9223372036854775807,
						"m_neg": -9223372036854775808,
						"f_flt": 3.25,
						"b_bool": true,
						"n_nil": null,
						"t_iso": "2026-12-20T10:15:30.123Z",
						"t_sql": "2026-12-20 10:15:30",
						"bin_arr": [0, 127, 255],
						"bin_empty": [],
						"bin_env": {"t": "blob", "v": %q},
						"obj_raw": {"nested": [1, 2]}
					},
					{
						"obj_raw": {"x": "y"},
						"bin_env": {"t": "blob", "v": %q},
						"bin_empty": [],
						"bin_arr": [1, 2],
						"t_sql": "2026-12-21 00:00:00",
						"t_iso": "2026-12-21T00:00:00Z",
						"n_nil": "not-nil",
						"b_bool": false,
						"f_flt": 0.5,
						"m_neg": -1,
						"a_big": 42,
						"z_str": "world",
						"ignored_extra_col": {"skip": [true, false, null]}
					}
				],
				"success": true
			}],
			"errors": [],
			"success": true
		}`, blobB64, blobB64)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(rawJSON))
		}))
		defer srv.Close()

		conn, err := d1.NewConnector(d1.Config{
			AccountID:  "acct-1",
			DatabaseID: "db-1",
			APIToken:   "tok",
			APIBaseURL: srv.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB := sql.OpenDB(conn)
		defer sqlDB.Close()

		rows, err := sqlDB.Query("SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()

		wantCols := []string{"z_str", "a_big", "m_neg", "f_flt", "b_bool", "n_nil", "t_iso", "t_sql", "bin_arr", "bin_empty", "bin_env", "obj_raw"}
		cols, err := rows.Columns()
		if err != nil || !reflect.DeepEqual(cols, wantCols) {
			t.Fatalf("cols = %v, want %v (err=%v)", cols, wantCols, err)
		}

		// Row 0
		if !rows.Next() {
			t.Fatal("missing row 0")
		}
		var (
			zStr             string
			aBig, mNeg       int64
			fFlt             float64
			bBool            bool
			nNil             sql.NullString
			tISO, tSQL       time.Time
			binArr, binEmpty []byte
			binEnv           []byte
			objRaw           string
		)
		if err := rows.Scan(&zStr, &aBig, &mNeg, &fFlt, &bBool, &nNil, &tISO, &tSQL, &binArr, &binEmpty, &binEnv, &objRaw); err != nil {
			t.Fatalf("scan row 0: %v", err)
		}
		if zStr != "hello" || aBig != 9223372036854775807 || mNeg != -9223372036854775808 || fFlt != 3.25 || !bBool || nNil.Valid {
			t.Fatalf("row 0 scalar mismatch: %q %d %d %v %v %+v", zStr, aBig, mNeg, fFlt, bBool, nNil)
		}
		if tISO.Year() != 2026 || tSQL.Year() != 2026 {
			t.Fatalf("row 0 timestamps: iso=%v sql=%v", tISO, tSQL)
		}
		if !reflect.DeepEqual(binArr, []byte{0, 127, 255}) || len(binEmpty) != 0 || !reflect.DeepEqual(binEnv, []byte{0xde, 0xad, 0xbe, 0xef}) {
			t.Fatalf("row 0 blobs: arr=%x empty=%v env=%x", binArr, binEmpty, binEnv)
		}
		if !strings.Contains(objRaw, `"nested"`) {
			t.Fatalf("row 0 obj_raw=%q", objRaw)
		}

		// Row 1 (shuffled key order)
		if !rows.Next() {
			t.Fatal("missing row 1")
		}
		if err := rows.Scan(&zStr, &aBig, &mNeg, &fFlt, &bBool, &nNil, &tISO, &tSQL, &binArr, &binEmpty, &binEnv, &objRaw); err != nil {
			t.Fatalf("scan row 1: %v", err)
		}
		if zStr != "world" || aBig != 42 || mNeg != -1 || fFlt != 0.5 || bBool || !nNil.Valid || nNil.String != "not-nil" {
			t.Fatalf("row 1 scalar mismatch: %q %d %d %v %v %+v", zStr, aBig, mNeg, fFlt, bBool, nNil)
		}
		if !reflect.DeepEqual(binArr, []byte{1, 2}) || !strings.Contains(objRaw, `"x":"y"`) {
			t.Fatalf("row 1 blob/obj mismatch: arr=%x obj=%q", binArr, objRaw)
		}
		if rows.Next() {
			t.Fatal("unexpected row 2")
		}
	})

	t.Run("5000 release rows decode accuracy", func(t *testing.T) {
		payload := build5000ReleasesJSON(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		conn, err := d1.NewConnector(d1.Config{
			AccountID:  "acct-1",
			DatabaseID: "db-1",
			APIToken:   "tok",
			APIBaseURL: srv.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB := sql.OpenDB(conn)
		defer sqlDB.Close()

		rows, err := sqlDB.Query("SELECT * FROM releases LIMIT 5000")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil || len(cols) != 20 || cols[0] != "id" || cols[19] != "created_at" {
			t.Fatalf("unexpected cols: len=%d first=%v last=%v err=%v", len(cols), cols[0], cols[len(cols)-1], err)
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		count := 0
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan row %d: %v", count, err)
			}
			if count == 0 || count == 4999 {
				wantID := fmt.Sprintf("rel_%06d", count)
				if vals[0] != wantID {
					t.Fatalf("row %d id=%v want %s", count, vals[0], wantID)
				}
				if _, ok := vals[19].(time.Time); !ok {
					t.Fatalf("row %d created_at type=%T want time.Time", count, vals[19])
				}
			}
			count++
		}
		if count != 5000 {
			t.Fatalf("got %d rows, want 5000", count)
		}
	})
}

func TestD1TransientNetworkDropAndCacheSafety(t *testing.T) {
	var callNum atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var payload struct {
			SQL string `json:"sql"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)

		// Call 1: abruptly drop TCP connection mid-JSON response.
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			rawConn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"success\":true,\"result\":[{\"results\":[{\"id\":\"trun")
			_ = buf.Flush()
			_ = rawConn.Close()
			return
		}
		// Call 2: empty SELECT * succeeds, triggering Call 3 (PRAGMA table_info).
		// Call 3: PRAGMA table_info fails with HTTP 502 HTML body -> must NOT poison cache!
		if n == 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
			return
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(payload.SQL)), "PRAGMA TABLE_INFO") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result": []map[string]any{{
					"success": true,
					"results": []map[string]any{
						{"cid": 0, "name": "id", "type": "text"},
						{"cid": 1, "name": "slug", "type": "text"},
					},
					"meta": map[string]any{},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"result": []map[string]any{{
				"success": true,
				"results": []any{},
				"meta":    map[string]any{},
			}},
		})
	}))
	defer srv.Close()

	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   "super-secret-token",
		APIBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()

	// Call 1: truncated connection drop must return a clean decode error without leaking token.
	_, err = sqlDB.Query("SELECT * FROM products WHERE id = ?", "p1")
	if err == nil {
		t.Fatal("expected error on truncated mid-stream connection drop")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("API token leaked in error: %v", err)
	}

	// Call 2 + Call 3 (PRAGMA fails with 502): query returns empty cols cleanly and does NOT cache empty/bad cols.
	rows, err := sqlDB.Query("SELECT * FROM products WHERE id = ?", "p2")
	if err != nil {
		t.Fatalf("expected empty query to survive PRAGMA 502: %v", err)
	}
	cols, _ := rows.Columns()
	_ = rows.Close()
	if len(cols) != 0 {
		t.Fatalf("expected 0 cols when PRAGMA failed, got %v", cols)
	}

	// Call 4 + Call 5: retry must re-fetch PRAGMA table_info (proving failure was NOT cached) and populate cache.
	rows, err = sqlDB.Query("SELECT * FROM products WHERE id = ?", "p3")
	if err != nil {
		t.Fatalf("retry query failed: %v", err)
	}
	cols, err = rows.Columns()
	_ = rows.Close()
	if err != nil || !reflect.DeepEqual(cols, []string{"id", "slug"}) {
		t.Fatalf("retry cols=%v err=%v, want [id slug]", cols, err)
	}

	// Call 6: subsequent query now hits the valid cache (only 1 HTTP call).
	before := callNum.Load()
	rows, err = sqlDB.Query("SELECT * FROM products WHERE id = ?", "p4")
	if err != nil {
		t.Fatal(err)
	}
	cols, err = rows.Columns()
	_ = rows.Close()
	if err != nil || !reflect.DeepEqual(cols, []string{"id", "slug"}) {
		t.Fatalf("cached cols=%v err=%v", cols, err)
	}
	if callNum.Load()-before != 1 {
		t.Fatalf("expected 1 HTTP call on cache hit, got %d", callNum.Load()-before)
	}
}

func TestD1ConcurrentSelectAndDDLNoRace(t *testing.T) {
	mock := newMockD1Server(t)
	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   mock.apiToken,
		APIBaseURL: mock.server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(8)

	if _, err := sqlDB.Exec("CREATE TABLE race_tbl (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	// Concurrent readers doing empty SELECT * while writer runs ALTER TABLE.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				rows, err := sqlDB.Query("SELECT * FROM race_tbl WHERE id = ?", fmt.Sprintf("none-%d-%d", id, i))
				if err != nil {
					t.Errorf("reader query: %v", err)
					return
				}
				_, _ = rows.Columns()
				_ = rows.Close()
			}
		}(r)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			if _, err := sqlDB.Exec(fmt.Sprintf("ALTER TABLE race_tbl ADD COLUMN c%d TEXT", i)); err != nil {
				t.Errorf("alter table: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	// Final query after all ALTER TABLEs must see all 4 columns (no stale cached schema).
	rows, err := sqlDB.Query("SELECT * FROM race_tbl WHERE id = ?", "final")
	if err != nil {
		t.Fatal(err)
	}
	cols, err := rows.Columns()
	_ = rows.Close()
	want := []string{"id", "c0", "c1", "c2"}
	if err != nil || !reflect.DeepEqual(cols, want) {
		t.Fatalf("final cols = %v, want %v (err=%v)", cols, want, err)
	}
}

func TestParseTimestampFastGuardCases(t *testing.T) {
	validCases := []struct {
		in   string
		year int
	}{
		{"2026-12-20T10:15:30.123Z", 2026},
		{"2026-12-20T10:15:30.123456789Z", 2026},
		{"2026-12-20T10:15:30Z", 2026},
		{"2026-12-20T10:15:30+08:00", 2026},
		{"2026-12-20T10:15:30", 2026},
		{"2026-12-20 10:15:30", 2026},
		{"2026-12-20 10:15:30.123456", 2026},
		{"2026-12-20 10:15:30.123+08:00", 2026},
		{"2026-12-20 10:15:30.123-0700", 2026},
	}
	for _, tc := range validCases {
		got, ok := d1.ParseTimestamp(tc.in)
		if !ok || got.Year() != tc.year || got.Location() != time.UTC {
			t.Errorf("ParseTimestamp(%q) = (%v, %v), want year=%d UTC", tc.in, got, ok, tc.year)
		}
	}

	invalidCases := []string{
		"",
		"short",
		"2026-12-20",
		"uploads/prd_0001/var_0001/rel_000001/DemoApp.ipa",
		"com.example.demo.ios.enterprise",
		"DemoApp-1.2.34-build123.ipa",
		"application/octet-stream",
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"2026-12-20X10:15:30Z",
		"abcd-ef-ghTij:kl:mnZ",
		"2026-13-45T99:99:99Z",
		"2026-12-20T10:15:30.1234567890123456789012345Z",
	}
	for _, in := range invalidCases {
		if got, ok := d1.ParseTimestamp(in); ok {
			t.Errorf("ParseTimestamp(%q) unexpectedly succeeded: %v", in, got)
		}
	}
}
