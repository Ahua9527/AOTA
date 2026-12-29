package handlers

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/store"
	"github.com/Ahua9527/AOTA/internal/store/d1"
)

func seedBackupScaleDB(t testing.TB, db *gorm.DB, numEvents, numReleases int) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	products := make([]store.Product, 20)
	variants := make([]store.Variant, 40)
	for i := range products {
		products[i] = store.Product{
			ID:          fmt.Sprintf("prd_%04d", i),
			Slug:        fmt.Sprintf("product-%04d", i),
			Name:        fmt.Sprintf("Product %04d", i),
			Description: strings.Repeat("Release distribution metadata. ", 6),
			Published:   true,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
	}
	if err := db.CreateInBatches(products, 20).Error; err != nil {
		t.Fatalf("seed products: %v", err)
	}
	for i := range variants {
		variants[i] = store.Variant{
			ID:            fmt.Sprintf("var_%04d", i),
			ProductID:     products[i%len(products)].ID,
			Platform:      "ios",
			Identifier:    fmt.Sprintf("com.example.app%04d", i),
			DisplayName:   fmt.Sprintf("Variant %04d", i),
			InstallerType: "ipa",
			Published:     true,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
	}
	if err := db.CreateInBatches(variants, 40).Error; err != nil {
		t.Fatalf("seed variants: %v", err)
	}

	changelog := strings.Repeat("- Improved reliability and performance across install flows.\n", 12)
	const batch = 500
	releases := make([]store.Release, 0, batch)
	for i := 0; i < numReleases; i++ {
		releases = append(releases, store.Release{
			ID:          fmt.Sprintf("rel_%06d", i),
			VariantID:   variants[i%len(variants)].ID,
			Version:     fmt.Sprintf("1.%d.%d", i/100, i%100),
			Build:       int64(i + 1),
			Changelog:   changelog,
			MinOS:       "15.0",
			SizeBytes:   int64(42_000_000 + i),
			SHA256:      fmt.Sprintf("%064x", i+1),
			StoragePath: fmt.Sprintf("releases/var_%04d/rel_%06d/app.ipa", i%len(variants), i),
			FileName:    "app.ipa",
			FileExt:     ".ipa",
			MimeType:    "application/octet-stream",
			Channel:     "beta",
			CreatedAt:   now.Add(time.Duration(i) * time.Second),
		})
		if len(releases) == batch || i == numReleases-1 {
			if err := db.CreateInBatches(releases, batch).Error; err != nil {
				t.Fatalf("seed releases: %v", err)
			}
			releases = releases[:0]
		}
	}

	extraPayload := `{"region":"us-west","network":"wifi","client":"ios-safari","notes":"` + strings.Repeat("telemetry-payload-", 32) + `"}`
	events := make([]store.Event, 0, batch)
	for i := 0; i < numEvents; i++ {
		events = append(events, store.Event{
			Ts:         now.Add(time.Duration(i) * time.Millisecond),
			Type:       "download",
			ProductID:  products[i%len(products)].ID,
			VariantID:  variants[i%len(variants)].ID,
			ReleaseID:  fmt.Sprintf("rel_%06d", i%max(1, numReleases)),
			SessionID:  fmt.Sprintf("sess_%08d", i),
			DeviceID:   fmt.Sprintf("dev_%06d", i%5000),
			Status:     "ok",
			DurationMs: int64(50 + (i % 500)),
			IP:         fmt.Sprintf("198.51.100.%d", i%250+1),
			UA:         "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1",
			Extra:      extraPayload,
		})
		if len(events) == batch || i == numEvents-1 {
			if err := db.CreateInBatches(events, batch).Error; err != nil {
				t.Fatalf("seed events: %v", err)
			}
			events = events[:0]
		}
	}
}

func percentileDuration(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := slices.Clone(samples)
	slices.Sort(cp)
	idx := int(math.Ceil(p/100.0*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func verifySQLiteArchiveIntegrity(t testing.TB, archive string, wantEvents int64, wantReleases int64) {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()

	restored := filepath.Join(t.TempDir(), "restored.db")
	out, err := os.Create(restored)
	if err != nil {
		t.Fatalf("create restored: %v", err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		out.Close()
		t.Fatalf("gunzip: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close restored: %v", err)
	}

	rawDB, err := sql.Open(sqlite.DriverName, restored)
	if err != nil {
		t.Fatalf("open restored sqlite: %v", err)
	}
	defer rawDB.Close()

	var integrity string
	if err := rawDB.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, want ok", integrity)
	}
	var gotEvents, gotReleases int64
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM events").Scan(&gotEvents); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM releases").Scan(&gotReleases); err != nil {
		t.Fatalf("count releases: %v", err)
	}
	if gotEvents < wantEvents {
		t.Fatalf("restored events = %d, want >= %d", gotEvents, wantEvents)
	}
	if gotReleases != wantReleases {
		t.Fatalf("restored releases = %d, want %d", gotReleases, wantReleases)
	}
}

func TestHarsh10WH_SQLiteConcurrencyDuringBackup(t *testing.T) {
	if os.Getenv("AOTA_BENCH_10WH") == "" {
		t.Skip("set AOTA_BENCH_10WH=1 to run harsh 10WH benchmarks")
	}

	cases := []struct {
		name        string
		numEvents   int
		numReleases int
		iterations  int
	}{
		{"normal_10k_events", 10_000, 500, 3},
		{"harsh_80k_events_4k_releases", 80_000, 4_000, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbFile := filepath.Join(dir, "live.db")
			db, err := store.OpenDB(dbFile)
			if err != nil {
				t.Fatalf("OpenDB: %v", err)
			}
			db = db.Session(&gorm.Session{Logger: logger.Discard})
			if err := store.AutoMigrate(db); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}
			seedBackupScaleDB(t, db, tc.numEvents, tc.numReleases)

			// Force WAL checkpoint via raw *sql.DB (draining rows so we don't leave a
			// PrepareStmt row-returning PRAGMA open on GORM's statement cache).
			if rawSQL, err := db.DB(); err == nil {
				if rows, err := rawSQL.Query("PRAGMA wal_checkpoint(TRUNCATE)"); err == nil {
					for rows.Next() {
					}
					_ = rows.Close()
				}
			}
			st, err := os.Stat(dbFile)
			if err != nil {
				t.Fatalf("stat db: %v", err)
			}

			var (
				readLatMu  sync.Mutex
				readLats   []time.Duration
				writeLatMu sync.Mutex
				writeLats  []time.Duration
				readErrs   atomic.Int64
				writeErrs  atomic.Int64
				active     atomic.Bool
				lastReadNs atomic.Int64
				maxStallNs atomic.Int64
			)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var wg sync.WaitGroup
			// 16 concurrent reader goroutines (realistic paced concurrent load)
			for r := 0; r < 16; r++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					local := make([]time.Duration, 0, 2048)
					for ctx.Err() == nil {
						if !active.Load() {
							time.Sleep(100 * time.Microsecond)
							continue
						}
						start := time.Now()
						var rel store.Release
						err := db.Where("id = ?", fmt.Sprintf("rel_%06d", id%tc.numReleases)).First(&rel).Error
						done := time.Now()
						dur := done.Sub(start)
						if err != nil {
							readErrs.Add(1)
						} else if active.Load() {
							local = append(local, dur)
							prev := lastReadNs.Swap(done.UnixNano())
							if prev > 0 {
								gap := done.UnixNano() - prev
								for {
									cur := maxStallNs.Load()
									if gap <= cur || maxStallNs.CompareAndSwap(cur, gap) {
										break
									}
								}
							}
						}
						time.Sleep(1 * time.Millisecond)
					}
					readLatMu.Lock()
					readLats = append(readLats, local...)
					readLatMu.Unlock()
				}(r)
			}

			// 2 concurrent writer goroutines
			var writeSeq atomic.Int64
			for w := 0; w < 2; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					local := make([]time.Duration, 0, 512)
					for ctx.Err() == nil {
						if !active.Load() {
							time.Sleep(200 * time.Microsecond)
							continue
						}
						seq := writeSeq.Add(1)
						start := time.Now()
						err := db.Create(&store.Event{
							Ts:        time.Now().UTC(),
							Type:      "live_write",
							ProductID: "prd_0000",
							VariantID: "var_0000",
							ReleaseID: "rel_000000",
							SessionID: fmt.Sprintf("live_%d_%d", id, seq),
							Status:    "ok",
						}).Error
						dur := time.Since(start)
						if err != nil {
							writeErrs.Add(1)
						} else if active.Load() {
							local = append(local, dur)
						}
						time.Sleep(2 * time.Millisecond)
					}
					writeLatMu.Lock()
					writeLats = append(writeLats, local...)
					writeLatMu.Unlock()
				}(w)
			}

			var snapDurs []time.Duration
			var lastArchive string
			var lastArchiveSize int64
			for iter := 0; iter < tc.iterations; iter++ {
				outDir := t.TempDir()
				rawSnap := filepath.Join(outDir, "aota.db")
				archive := filepath.Join(outDir, "aota.db.gz")
				lastReadNs.Store(time.Now().UnixNano())
				active.Store(true)
				time.Sleep(2 * time.Millisecond)
				start := time.Now()
				err := snapshotDatabase(db, rawSnap, archive)
				dur := time.Since(start)
				active.Store(false)
				lastReadNs.Store(0)
				if err != nil {
					cancel()
					wg.Wait()
					t.Fatalf("snapshotDatabase iter %d: %v", iter, err)
				}
				snapDurs = append(snapDurs, dur)
				info, err := os.Stat(archive)
				if err != nil {
					t.Fatalf("stat archive: %v", err)
				}
				lastArchive = archive
				lastArchiveSize = info.Size()
			}

			cancel()
			wg.Wait()

			verifySQLiteArchiveIntegrity(t, lastArchive, int64(tc.numEvents), int64(tc.numReleases))

			readP50 := percentileDuration(readLats, 50)
			readP95 := percentileDuration(readLats, 95)
			readP99 := percentileDuration(readLats, 99)
			readMax := percentileDuration(readLats, 100)
			writeP50 := percentileDuration(writeLats, 50)
			writeP99 := percentileDuration(writeLats, 99)
			writeMax := percentileDuration(writeLats, 100)
			snapMed := percentileDuration(snapDurs, 50)

			t.Logf("[10WH SQLite %s] db_size=%.2fMB archive_size=%.2fMB snap_median=%v reads=%d (errs=%d) read_p50=%v read_p95=%v read_p99=%v read_max=%v read_max_stall_gap=%v writes=%d (errs=%d) write_p50=%v write_p99=%v write_max=%v",
				tc.name,
				float64(st.Size())/(1024*1024),
				float64(lastArchiveSize)/(1024*1024),
				snapMed,
				len(readLats), readErrs.Load(), readP50, readP95, readP99, readMax, time.Duration(maxStallNs.Load()),
				len(writeLats), writeErrs.Load(), writeP50, writeP99, writeMax,
			)
			if readErrs.Load() > 0 || writeErrs.Load() > 0 {
				t.Fatalf("unexpected concurrent errors: readErrs=%d writeErrs=%d", readErrs.Load(), writeErrs.Load())
			}
		})
	}
}

func TestHarsh10WH_LogicalJSONMemoryAndPayload(t *testing.T) {
	if os.Getenv("AOTA_BENCH_10WH") == "" {
		t.Skip("set AOTA_BENCH_10WH=1 to run harsh 10WH benchmarks")
	}

	cases := []struct {
		name        string
		numEvents   int
		numReleases int
	}{
		{"normal_10k_events", 10_000, 500},
		{"harsh_80k_events_4k_releases", 80_000, 4_000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbFile := filepath.Join(t.TempDir(), "logical.db")
			db, err := store.OpenDB(dbFile)
			if err != nil {
				t.Fatalf("OpenDB: %v", err)
			}
			db = db.Session(&gorm.Session{Logger: logger.Discard})
			if err := store.AutoMigrate(db); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}
			seedBackupScaleDB(t, db, tc.numEvents, tc.numReleases)

			// Settle GC before measuring.
			runtime.GC()
			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			var peakHeapAlloc, peakHeapInuse atomic.Uint64
			peakHeapAlloc.Store(before.HeapAlloc)
			peakHeapInuse.Store(before.HeapInuse)

			stopSample := make(chan struct{})
			var samplerWG sync.WaitGroup
			samplerWG.Add(1)
			go func() {
				defer samplerWG.Done()
				ticker := time.NewTicker(1 * time.Millisecond)
				defer ticker.Stop()
				var m runtime.MemStats
				for {
					select {
					case <-stopSample:
						return
					case <-ticker.C:
						runtime.ReadMemStats(&m)
						for {
							cur := peakHeapAlloc.Load()
							if m.HeapAlloc <= cur || peakHeapAlloc.CompareAndSwap(cur, m.HeapAlloc) {
								break
							}
						}
						for {
							cur := peakHeapInuse.Load()
							if m.HeapInuse <= cur || peakHeapInuse.CompareAndSwap(cur, m.HeapInuse) {
								break
							}
						}
					}
				}
			}()

			archive := filepath.Join(t.TempDir(), "aota.json.gz")
			start := time.Now()
			err = snapshotLogicalJSON(db, archive)
			elapsed := time.Since(start)
			close(stopSample)
			samplerWG.Wait()
			if err != nil {
				t.Fatalf("snapshotLogicalJSON: %v", err)
			}

			var after runtime.MemStats
			runtime.ReadMemStats(&after)

			totalAlloc := after.TotalAlloc - before.TotalAlloc
			peakAllocDelta := uint64(0)
			if p := peakHeapAlloc.Load(); p > before.HeapAlloc {
				peakAllocDelta = p - before.HeapAlloc
			}
			peakInuseDelta := uint64(0)
			if p := peakHeapInuse.Load(); p > before.HeapInuse {
				peakInuseDelta = p - before.HeapInuse
			}

			info, err := os.Stat(archive)
			if err != nil {
				t.Fatalf("stat archive: %v", err)
			}

			// Verify round-trip JSON parsing and count rows via streaming decoder.
			counts := countLogicalJSONRows(t, archive)
			if counts["events"] != tc.numEvents {
				t.Fatalf("events count = %d, want %d", counts["events"], tc.numEvents)
			}
			if counts["releases"] != tc.numReleases {
				t.Fatalf("releases count = %d, want %d", counts["releases"], tc.numReleases)
			}
			if len(counts) != 24 {
				t.Fatalf("table count = %d, want 24", len(counts))
			}

			t.Logf("[10WH LogicalJSON %s] elapsed=%v archive_size=%.2fMB peak_heap_alloc_delta=%.2fMB peak_heap_inuse_delta=%.2fMB total_alloc=%.2fMB gc_runs=%d tables=%d events=%d releases=%d",
				tc.name,
				elapsed,
				float64(info.Size())/(1024*1024),
				float64(peakAllocDelta)/(1024*1024),
				float64(peakInuseDelta)/(1024*1024),
				float64(totalAlloc)/(1024*1024),
				after.NumGC-before.NumGC,
				len(counts),
				counts["events"],
				counts["releases"],
			)
		})
	}
}

func countLogicalJSONRows(t testing.TB, archive string) map[string]int {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()

	dec := json.NewDecoder(bufio.NewReaderSize(zr, 256*1024))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("expected root object, got %v %v", tok, err)
	}
	counts := make(map[string]int, 24)
	var version float64
	var exportedAt string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			t.Fatalf("root key: %v", err)
		}
		switch keyTok.(string) {
		case "version":
			if err := dec.Decode(&version); err != nil {
				t.Fatalf("decode version: %v", err)
			}
		case "exported_at":
			if err := dec.Decode(&exportedAt); err != nil {
				t.Fatalf("decode exported_at: %v", err)
			}
		case "tables":
			tok, err := dec.Token()
			if err != nil || tok != json.Delim('{') {
				t.Fatalf("expected tables object, got %v %v", tok, err)
			}
			for dec.More() {
				tblTok, err := dec.Token()
				if err != nil {
					t.Fatalf("table key: %v", err)
				}
				tblName := tblTok.(string)
				arrTok, err := dec.Token()
				if err != nil || arrTok != json.Delim('[') {
					t.Fatalf("table %s: expected array, got %v %v", tblName, arrTok, err)
				}
				n := 0
				for dec.More() {
					var raw json.RawMessage
					if err := dec.Decode(&raw); err != nil {
						t.Fatalf("table %s row %d: %v", tblName, n, err)
					}
					n++
				}
				endArr, err := dec.Token()
				if err != nil || endArr != json.Delim(']') {
					t.Fatalf("table %s end array: %v %v", tblName, endArr, err)
				}
				counts[tblName] = n
			}
			endTables, err := dec.Token()
			if err != nil || endTables != json.Delim('}') {
				t.Fatalf("end tables: %v %v", endTables, err)
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				t.Fatalf("skip key %v: %v", keyTok, err)
			}
		}
	}
	if version != 1 {
		t.Fatalf("version = %v, want 1", version)
	}
	if exportedAt == "" {
		t.Fatalf("exported_at empty")
	}
	return counts
}

type mockD1Stats struct {
	queries          atomic.Int64
	maxResponseBytes atomic.Int64
	totalRespBytes   atomic.Int64
}

// openMockD1OverSQLite exposes a real local SQLite DB behind a Cloudflare D1
// REST API httptest.Server and opens a GORM handle through the real d1 driver.
func openMockD1OverSQLite(t testing.TB, backingFile string) (*gorm.DB, *mockD1Stats) {
	t.Helper()
	rawSQL, err := sql.Open(sqlite.DriverName, backingFile)
	if err != nil {
		t.Fatalf("open backing sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawSQL.Close() })

	stats := &mockD1Stats{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SQL    string `json:"sql"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stats.queries.Add(1)
		rows, err := rawSQL.QueryContext(r.Context(), req.SQL, req.Params...)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 1, "message": err.Error()}},
			})
			return
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var outRows []map[string]any
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			m := make(map[string]any, len(cols))
			for i, col := range cols {
				v := vals[i]
				if b, ok := v.([]byte); ok {
					arr := make([]int, len(b))
					for j, by := range b {
						arr[j] = int(by)
					}
					m[col] = arr
				} else if tm, ok := v.(time.Time); ok {
					m[col] = d1.FormatTimestamp(tm)
				} else {
					m[col] = v
				}
			}
			outRows = append(outRows, m)
		}
		respBytes, err := json.Marshal(map[string]any{
			"success": true,
			"result": []map[string]any{{
				"success": true,
				"results": outRows,
				"meta":    map[string]any{"changes": 0, "last_row_id": 0},
			}},
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n := int64(len(respBytes))
		stats.totalRespBytes.Add(n)
		for {
			cur := stats.maxResponseBytes.Load()
			if n <= cur || stats.maxResponseBytes.CompareAndSwap(cur, n) {
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	t.Cleanup(srv.Close)

	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-test",
		DatabaseID: "db-test",
		APIToken:   "tok-test",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("d1.NewConnector: %v", err)
	}
	sqlDB := sql.OpenDB(conn)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
		PrepareStmt:              false,
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
		Logger:                   logger.Discard,
	})
	if err != nil {
		t.Fatalf("gorm.Open d1: %v", err)
	}
	return db, stats
}

func TestHarsh10WH_D1PayloadLimit(t *testing.T) {
	if os.Getenv("AOTA_BENCH_10WH") == "" {
		t.Skip("set AOTA_BENCH_10WH=1 to run harsh 10WH benchmarks")
	}

	dbFile := filepath.Join(t.TempDir(), "d1-backing.db")
	seedDB, err := store.OpenDB(dbFile)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	seedDB = seedDB.Session(&gorm.Session{Logger: logger.Discard})
	if err := store.AutoMigrate(seedDB); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	seedBackupScaleDB(t, seedDB, 50_000, 2_000)
	if rawSQL, err := seedDB.DB(); err == nil {
		_ = rawSQL.Close()
	}

	d1DB, stats := openMockD1OverSQLite(t, dbFile)
	archive := filepath.Join(t.TempDir(), "d1-backup.json.gz")
	start := time.Now()
	err = snapshotLogicalJSON(d1DB, archive)
	elapsed := time.Since(start)

	maxMB := float64(stats.maxResponseBytes.Load()) / (1024 * 1024)
	totalMB := float64(stats.totalRespBytes.Load()) / (1024 * 1024)
	t.Logf("[10WH D1 50k events] err=%v elapsed=%v queries=%d max_single_query_resp=%.2fMB total_resp=%.2fMB (D1_limit=32.00MB)",
		err, elapsed, stats.queries.Load(), maxMB, totalMB)
	if err != nil {
		t.Fatalf("snapshotLogicalJSON over D1 failed: %v", err)
	}
	if stats.maxResponseBytes.Load() >= 32<<20 {
		t.Fatalf("max single D1 query response = %.2fMB >= 32MB limit", maxMB)
	}
	counts := countLogicalJSONRows(t, archive)
	if counts["events"] != 50_000 || counts["releases"] != 2_000 {
		t.Fatalf("unexpected counts: events=%d releases=%d", counts["events"], counts["releases"])
	}
}

func TestHarsh10WH_VacuumAndGzipBreakdown(t *testing.T) {
	if os.Getenv("AOTA_BENCH_10WH") == "" {
		t.Skip("set AOTA_BENCH_10WH=1 to run harsh 10WH benchmarks")
	}

	dir := t.TempDir()
	dbFile := filepath.Join(dir, "breakdown.db")
	db, err := store.OpenDB(dbFile)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	db = db.Session(&gorm.Session{Logger: logger.Discard})
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	seedBackupScaleDB(t, db, 80_000, 4_000)
	if rawSQL, err := db.DB(); err == nil {
		if rows, err := rawSQL.Query("PRAGMA wal_checkpoint(TRUNCATE)"); err == nil {
			for rows.Next() {
			}
			_ = rows.Close()
		}
	}

	measureVacuum := func(label string, fn func(out string) error) (time.Duration, time.Duration, time.Duration, time.Duration, time.Duration, string) {
		var (
			readMu, writeMu sync.Mutex
			reads, writes   []time.Duration
			errs            atomic.Int64
			active          atomic.Bool
		)
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for r := 0; r < 16; r++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var local []time.Duration
				for ctx.Err() == nil {
					if !active.Load() {
						time.Sleep(100 * time.Microsecond)
						continue
					}
					start := time.Now()
					var rel store.Release
					if err := db.Where("id = ?", fmt.Sprintf("rel_%06d", id%4000)).First(&rel).Error; err != nil {
						errs.Add(1)
					} else if active.Load() {
						local = append(local, time.Since(start))
					}
					time.Sleep(1 * time.Millisecond)
				}
				readMu.Lock()
				reads = append(reads, local...)
				readMu.Unlock()
			}(r)
		}
		var wSeq atomic.Int64
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var local []time.Duration
				for ctx.Err() == nil {
					if !active.Load() {
						time.Sleep(200 * time.Microsecond)
						continue
					}
					seq := wSeq.Add(1)
					start := time.Now()
					if err := db.Create(&store.Event{
						Ts: time.Now().UTC(), Type: "live_write", ProductID: "prd_0000",
						VariantID: "var_0000", ReleaseID: "rel_000000",
						SessionID: fmt.Sprintf("bd_%s_%d_%d", label, id, seq), Status: "ok",
					}).Error; err != nil {
						errs.Add(1)
					} else if active.Load() {
						local = append(local, time.Since(start))
					}
					time.Sleep(2 * time.Millisecond)
				}
				writeMu.Lock()
				writes = append(writes, local...)
				writeMu.Unlock()
			}(w)
		}

		var durs []time.Duration
		var lastOut string
		for i := 0; i < 3; i++ {
			out := filepath.Join(t.TempDir(), "snap.db")
			active.Store(true)
			time.Sleep(2 * time.Millisecond)
			s := time.Now()
			err := fn(out)
			d := time.Since(s)
			active.Store(false)
			if err != nil {
				cancel()
				wg.Wait()
				t.Fatalf("%s vacuum iter %d: %v", label, i, err)
			}
			durs = append(durs, d)
			lastOut = out
		}
		cancel()
		wg.Wait()
		if errs.Load() > 0 {
			t.Fatalf("%s concurrent errs=%d", label, errs.Load())
		}
		rP99 := percentileDuration(reads, 99)
		rMax := percentileDuration(reads, 100)
		wP99 := percentileDuration(writes, 99)
		wMax := percentileDuration(writes, 100)
		med := percentileDuration(durs, 50)
		t.Logf("[10WH VACUUM-ONLY %s] vacuum_med=%v reads=%d read_p99=%v read_max=%v writes=%d write_p99=%v write_max=%v",
			label, med, len(reads), rP99, rMax, len(writes), wP99, wMax)
		return med, rP99, rMax, wP99, wMax, lastOut
	}

	_, beforeRP99, beforeRMax, _, _, sampleDB := measureVacuum("BEFORE_main_pool", func(out string) error {
		return db.Exec("VACUUM INTO ?", out).Error
	})
	_, afterRP99, afterRMax, _, _, _ := measureVacuum("AFTER_dedicated_wal_conn", func(out string) error {
		return vacuumDatabaseInto(context.Background(), db, out)
	})
	t.Logf("[10WH VACUUM-ONLY SPEEDUP] read_p99=%.1fx (%v -> %v) read_max=%.1fx (%v -> %v)",
		float64(beforeRP99)/float64(max(1, afterRP99)), beforeRP99, afterRP99,
		float64(beforeRMax)/float64(max(1, afterRMax)), beforeRMax, afterRMax)

	// Compare gzip DefaultCompression + io.Copy vs gzip BestSpeed + 256KB io.CopyBuffer.
	runGzip := func(level int, bufSize int) (time.Duration, int64) {
		var durs []time.Duration
		var size int64
		for i := 0; i < 3; i++ {
			src, err := os.Open(sampleDB)
			if err != nil {
				t.Fatal(err)
			}
			outPath := filepath.Join(t.TempDir(), "out.db.gz")
			dst, err := os.Create(outPath)
			if err != nil {
				src.Close()
				t.Fatal(err)
			}
			start := time.Now()
			zw, err := gzip.NewWriterLevel(dst, level)
			if err != nil {
				t.Fatal(err)
			}
			if bufSize > 0 {
				_, err = io.CopyBuffer(zw, src, make([]byte, bufSize))
			} else {
				_, err = io.Copy(zw, src)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := dst.Close(); err != nil {
				t.Fatal(err)
			}
			durs = append(durs, time.Since(start))
			src.Close()
			info, err := os.Stat(outPath)
			if err != nil {
				t.Fatal(err)
			}
			size = info.Size()
		}
		return percentileDuration(durs, 50), size
	}
	defDur, defSize := runGzip(gzip.DefaultCompression, 0)
	fastDur, fastSize := runGzip(gzip.BestSpeed, backupCopyBufSize)
	t.Logf("[10WH GZIP 132MB DB] BEFORE_default=%v (%.2fMB) AFTER_best_speed_256k=%v (%.2fMB) speedup=%.2fx size_delta=+%.1f%%",
		defDur, float64(defSize)/(1024*1024),
		fastDur, float64(fastSize)/(1024*1024),
		float64(defDur)/float64(max(1, fastDur)),
		(float64(fastSize)-float64(defSize))*100.0/float64(defSize),
	)
}
