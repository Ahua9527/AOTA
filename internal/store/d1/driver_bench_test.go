package d1_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ahua9527/AOTA/internal/store/d1"
)

func BenchmarkD1EmptySelectStarRTT(b *testing.B) {
	for _, rtt := range []time.Duration{0, 50 * time.Millisecond} {
		b.Run(fmt.Sprintf("rtt_%dms", rtt.Milliseconds()), func(b *testing.B) {
			var reqs atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqs.Add(1)
				if rtt > 0 {
					time.Sleep(rtt)
				}
				var payload struct {
					SQL string `json:"sql"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				if len(payload.SQL) >= 6 && (payload.SQL[:6] == "PRAGMA" || payload.SQL[:6] == "pragma") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": true,
						"result": []map[string]any{{
							"success": true,
							"results": []map[string]any{
								{"cid": 0, "name": "id", "type": "text"},
								{"cid": 1, "name": "slug", "type": "text"},
								{"cid": 2, "name": "name", "type": "text"},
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
				APIToken:   "tok",
				APIBaseURL: srv.URL,
			})
			if err != nil {
				b.Fatal(err)
			}
			sqlDB := sql.OpenDB(conn)
			defer sqlDB.Close()

			// Warm up once so steady-state cache hit is measured across 5 empty SELECT * queries.
			rows, err := sqlDB.Query("SELECT * FROM products WHERE slug = ?", "missing-warmup")
			if err != nil {
				b.Fatal(err)
			}
			_ = rows.Close()

			b.ResetTimer()
			var totalReqs int64
			for i := 0; i < b.N; i++ {
				reqs.Store(0)
				for q := 0; q < 5; q++ {
					rows, err := sqlDB.Query("SELECT * FROM products WHERE slug = ?", fmt.Sprintf("missing-%d", q))
					if err != nil {
						b.Fatal(err)
					}
					cols, err := rows.Columns()
					if err != nil || len(cols) != 3 {
						b.Fatalf("expected 3 cols, got %v err=%v", cols, err)
					}
					_ = rows.Close()
				}
				totalReqs += reqs.Load()
			}
			b.ReportMetric(float64(totalReqs)/float64(b.N), "http_rtts/5queries")
		})
	}
}

func BenchmarkD1ConcurrentBurst4x8ConnectionReuse(b *testing.B) {
	var totalNewConns int64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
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

		conn, err := d1.NewConnector(d1.Config{
			AccountID:  "acct-1",
			DatabaseID: "db-1",
			APIToken:   "tok",
			APIBaseURL: srv.URL,
		})
		if err != nil {
			srv.Close()
			b.Fatal(err)
		}
		sqlDB := sql.OpenDB(conn)
		sqlDB.SetMaxOpenConns(8)
		sqlDB.SetMaxIdleConns(8)

		b.StartTimer()
		for wave := 0; wave < 4; wave++ {
			var wg sync.WaitGroup
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var v int
					if err := sqlDB.QueryRowContext(context.Background(), "SELECT 1 AS v").Scan(&v); err != nil {
						b.Errorf("query failed: %v", err)
					}
				}()
			}
			wg.Wait()
		}
		b.StopTimer()
		totalNewConns += newConns.Load()
		_ = sqlDB.Close()
		srv.Close()
	}
	b.ReportMetric(float64(totalNewConns)/float64(b.N), "tcp_dials/32reqs")
}

func build5000ReleasesJSON(tb testing.TB) []byte {
	tb.Helper()
	var buf bytes.Buffer
	buf.Grow(2 << 20)
	buf.WriteString(`{"success":true,"errors":[],"result":[{"success":true,"results":[`)
	for i := 0; i < 5000; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf,
			`{"id":"rel_%06d","app_id":"","variant_id":"var_%04d","version":"1.2.%d","build":%d,"changelog":"Bug fixes and performance improvements for build %d","min_os":"15.0","size_bytes":%d,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","storage_path":"uploads/prd_0001/var_%04d/rel_%06d/DemoApp-1.2.%d.ipa","file_name":"DemoApp-1.2.%d.ipa","file_ext":".ipa","mime_type":"application/octet-stream","notarized":0,"sparkle_ed_signature":"","download_count":%d,"channel":"beta","device_family":"iphone,ipad","lan_only":0,"created_at":"2026-12-20T10:15:30.123Z"}`,
			i, i%50, i%100, i+1, i+1, 45_000_000+i*1024, i%50, i, i%100, i%100, i*3,
		)
	}
	buf.WriteString(`],"meta":{"changes":0,"last_row_id":0}}]}`)
	return buf.Bytes()
}

func BenchmarkD1Decode5000Releases(b *testing.B) {
	payload := build5000ReleasesJSON(b)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
		b.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := sqlDB.Query("SELECT * FROM releases LIMIT 5000")
		if err != nil {
			b.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil || len(cols) != 20 {
			b.Fatalf("cols len=%d err=%v", len(cols), err)
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for j := range vals {
			ptrs[j] = &vals[j]
		}
		n := 0
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				b.Fatal(err)
			}
			n++
		}
		if err := rows.Close(); err != nil {
			b.Fatal(err)
		}
		if n != 5000 {
			b.Fatalf("got %d rows, want 5000", n)
		}
	}
}

func BenchmarkParseTimestampMixed(b *testing.B) {
	inputs := []string{
		"uploads/prd_0001/var_0001/rel_000001/DemoApp.ipa",
		"com.example.demo.ios.enterprise",
		"DemoApp-1.2.34-build123.ipa",
		"application/octet-stream",
		"e3b0c44298fc1c149afbf4c8996fb924",
		"iphone,ipad,universal-build",
		"Bug fixes and stability",
		"2026-12-20T10:15:30.123Z",
		"2026-12-20 10:15:30",
		"2026-12-20T10:15:30+08:00",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var hits int
	for i := 0; i < b.N; i++ {
		for _, s := range inputs {
			if _, ok := d1.ParseTimestamp(s); ok {
				hits++
			}
		}
	}
	if hits != b.N*3 {
		b.Fatalf("got %d hits, want %d", hits, b.N*3)
	}
}

func BenchmarkParseTimestampNonTimestamps(b *testing.B) {
	inputs := []string{
		"uploads/prd_0001/var_0001/app.ipa",
		"com.example.demo.ios.enterprise",
		"DemoApp-1.2.34-build123.ipa",
		"application/octet-stream",
		"e3b0c44298fc1c149afbf4c8996fb924",
		"rel_0000000000000000001",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var hits int
	for i := 0; i < b.N; i++ {
		if _, ok := d1.ParseTimestamp(inputs[i%len(inputs)]); ok {
			hits++
		}
	}
	if hits != 0 {
		b.Fatalf("expected 0 hits, got %d", hits)
	}
}
