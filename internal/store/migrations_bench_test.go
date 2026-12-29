package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/store/d1"
)

// countingConnector wraps a sqlite3 DSN and counts every SQL Exec/Query hitting SQLite.
type countingConnector struct {
	dsn   string
	count atomic.Int64
}

func (c *countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: raw, count: &c.count}, nil
}

func (c *countingConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

type countingConn struct {
	driver.Conn
	count *atomic.Int64
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: st, count: c.count}, nil
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err := pc.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &countingStmt{Stmt: st, count: c.count}, nil
	}
	return c.Prepare(query)
}

func (c *countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.count.Add(1)
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.count.Add(1)
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

type countingStmt struct {
	driver.Stmt
	count *atomic.Int64
}

func (s *countingStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.count.Add(1)
	return s.Stmt.Exec(args)
}

func (s *countingStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.count.Add(1)
	return s.Stmt.Query(args)
}

func (s *countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.count.Add(1)
	if ec, ok := s.Stmt.(driver.StmtExecContext); ok {
		return ec.ExecContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (s *countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.count.Add(1)
	if qc, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return qc.QueryContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func openCountingSQLite(tb testing.TB, path string) (*gorm.DB, *atomic.Int64) {
	tb.Helper()
	cc := &countingConnector{dsn: path + "?_busy_timeout=5000&_synchronous=NORMAL&_journal_mode=WAL"}
	sqlDB := sql.OpenDB(cc)
	sqlDB.SetMaxOpenConns(1)
	tb.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
		PrepareStmt:            true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Discard,
	})
	if err != nil {
		tb.Fatalf("open counting sqlite: %v", err)
	}
	return db, &cc.count
}

type benchMockD1 struct {
	mu        sync.Mutex
	db        *sql.DB
	rtt       atomic.Int64 // nanoseconds
	requests  atomic.Int64
	maxParams int // if > 0, rejects queries with more bound parameters than maxParams
	server    *httptest.Server
}

func newBenchMockD1(tb testing.TB, dsn string) *benchMockD1 {
	tb.Helper()
	rawDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		tb.Fatalf("open mock d1 backing sqlite: %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	tb.Cleanup(func() { _ = rawDB.Close() })

	m := &benchMockD1{db: rawDB}
	mux := http.NewServeMux()
	mux.HandleFunc("/accounts/acct-1/d1/database/db-1/query", m.handleQuery)
	m.server = httptest.NewServer(mux)
	tb.Cleanup(m.server.Close)
	return m
}

func (m *benchMockD1) openGorm(tb testing.TB) *gorm.DB {
	tb.Helper()
	conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct-1",
		DatabaseID: "db-1",
		APIToken:   "bench-token",
		APIBaseURL: m.server.URL,
	})
	if err != nil {
		tb.Fatalf("new d1 connector: %v", err)
	}
	sqlDB := sql.OpenDB(conn)
	sqlDB.SetMaxOpenConns(8)
	tb.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
		PrepareStmt:              false,
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
		Logger:                   logger.Discard,
	})
	if err != nil {
		tb.Fatalf("open gorm over mock d1: %v", err)
	}
	remoteDBs.Store(sqlDB, true)
	tb.Cleanup(func() { remoteDBs.Delete(sqlDB) })
	return db
}

func (m *benchMockD1) handleQuery(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	if d := time.Duration(m.rtt.Load()); d > 0 {
		time.Sleep(d)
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
	if m.maxParams > 0 && len(req.Params) > m.maxParams {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"errors":  []map[string]any{{"message": fmt.Sprintf("D1_ERROR: too many SQL variables (%d > %d)", len(req.Params), m.maxParams)}},
		})
		return
	}
	args := make([]any, len(req.Params))
	for i, p := range req.Params {
		if n, ok := p.(json.Number); ok {
			if iv, err := n.Int64(); err == nil {
				args[i] = iv
			} else if fv, err := n.Float64(); err == nil {
				args[i] = fv
			} else {
				args[i] = n.String()
			}
		} else {
			args[i] = p
		}
	}
	up := strings.ToUpper(strings.TrimSpace(req.SQL))
	isQuery := strings.HasPrefix(up, "SELECT") || strings.HasPrefix(up, "PRAGMA") || strings.Contains(up, "RETURNING")

	m.mu.Lock()
	defer m.mu.Unlock()

	if !isQuery {
		res, err := m.db.Exec(req.SQL, args...)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"message": err.Error()}}})
			return
		}
		lastID, _ := res.LastInsertId()
		changes, _ := res.RowsAffected()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"result": []map[string]any{{
				"success": true,
				"results": []any{},
				"meta":    map[string]any{"last_row_id": lastID, "changes": changes},
			}},
		})
		return
	}

	rows, err := m.db.Query(req.SQL, args...)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"message": err.Error()}}})
		return
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var results []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		obj := make(map[string]any, len(cols))
		for j, col := range cols {
			switch v := vals[j].(type) {
			case []byte:
				nums := make([]int, len(v))
				for k, b := range v {
					nums[k] = int(b)
				}
				obj[col] = nums
			case time.Time:
				obj[col] = d1.FormatTimestamp(v)
			default:
				obj[col] = v
			}
		}
		results = append(results, obj)
	}
	if results == nil {
		results = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"result": []map[string]any{{
			"success": true,
			"results": results,
			"meta":    map[string]any{"last_row_id": 0, "changes": len(results)},
		}},
	})
}

func seedHugeLegacyDB(tb testing.TB, db *gorm.DB, numLegacyApps, releasesPerLegacyApp, numModernProducts, modernReleases int) {
	tb.Helper()
	now := time.Now().UTC()
	err := db.Transaction(func(tx *gorm.DB) error {
		apps := make([]App, 0, numLegacyApps)
		for i := 0; i < numLegacyApps; i++ {
			apps = append(apps, App{
				ID:        fmt.Sprintf("app_legacy_%04d", i),
				Platform:  "ios",
				BundleID:  fmt.Sprintf("com.example.legacy%04d", i),
				Name:      fmt.Sprintf("Legacy App %04d", i),
				Published: i%3 != 0,
				CreatedAt: now,
			})
		}
		if len(apps) > 0 {
			if err := tx.Select("*").CreateInBatches(&apps, 100).Error; err != nil {
				return err
			}
		}
		legacyRels := make([]Release, 0, numLegacyApps*releasesPerLegacyApp)
		for i := 0; i < numLegacyApps; i++ {
			appID := fmt.Sprintf("app_legacy_%04d", i)
			for j := 0; j < releasesPerLegacyApp; j++ {
				legacyRels = append(legacyRels, Release{
					ID:        fmt.Sprintf("rel_leg_%04d_%03d", i, j),
					AppID:     appID,
					Version:   fmt.Sprintf("1.0.%d", j),
					Build:     int64(j + 1),
					CreatedAt: now,
				})
			}
		}
		if len(legacyRels) > 0 {
			if err := tx.CreateInBatches(&legacyRels, 200).Error; err != nil {
				return err
			}
		}
		prods := make([]Product, 0, numModernProducts)
		vars := make([]Variant, 0, numModernProducts)
		for i := 0; i < numModernProducts; i++ {
			pid := fmt.Sprintf("prd_mod_%04d", i)
			vid := fmt.Sprintf("var_mod_%04d", i)
			prods = append(prods, Product{
				ID:        pid,
				Slug:      fmt.Sprintf("modern-app-%04d", i),
				Name:      fmt.Sprintf("Modern App %04d", i),
				Published: true,
				CreatedAt: now,
				UpdatedAt: now,
			})
			vars = append(vars, Variant{
				ID:            vid,
				ProductID:     pid,
				Platform:      "ios",
				Identifier:    fmt.Sprintf("com.example.modern%04d", i),
				DisplayName:   fmt.Sprintf("Modern App %04d", i),
				InstallerType: "ipa",
				Published:     true,
				CreatedAt:     now,
				UpdatedAt:     now,
			})
		}
		if len(prods) > 0 {
			if err := tx.CreateInBatches(&prods, 100).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(&vars, 100).Error; err != nil {
				return err
			}
		}
		modRels := make([]Release, 0, modernReleases)
		for i := 0; i < modernReleases; i++ {
			vid := fmt.Sprintf("var_mod_%04d", i%numModernProducts)
			modRels = append(modRels, Release{
				ID:        fmt.Sprintf("rel_mod_%06d", i),
				VariantID: vid,
				Version:   "2.0.0",
				Build:     int64(i + 1),
				CreatedAt: now,
			})
		}
		if len(modRels) > 0 {
			if err := tx.CreateInBatches(&modRels, 200).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("seed huge legacy db: %v", err)
	}
}

func BenchmarkAutoMigrateColdStartSQLiteEmpty(b *testing.B) {
	path := filepath.Join(b.TempDir(), "empty.db")
	db, counter := openCountingSQLite(b, path)
	if err := AutoMigrate(db); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	var totalSQL int64
	for i := 0; i < b.N; i++ {
		counter.Store(0)
		if err := AutoMigrate(db); err != nil {
			b.Fatal(err)
		}
		totalSQL += counter.Load()
	}
	b.ReportMetric(float64(totalSQL)/float64(b.N), "sql/op")
}

func BenchmarkAutoMigrateColdStartSQLiteHugeLegacy(b *testing.B) {
	path := filepath.Join(b.TempDir(), "huge_legacy.db")
	db, counter := openCountingSQLite(b, path)
	if err := AutoMigrate(db); err != nil {
		b.Fatal(err)
	}
	seedHugeLegacyDB(b, db, 500, 10, 500, 10000)
	// First pass completes legacy migration
	if err := AutoMigrate(db); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	var totalSQL int64
	for i := 0; i < b.N; i++ {
		counter.Store(0)
		if err := AutoMigrate(db); err != nil {
			b.Fatal(err)
		}
		totalSQL += counter.Load()
	}
	b.ReportMetric(float64(totalSQL)/float64(b.N), "sql/op")
}

func BenchmarkAutoMigrateFirstLegacyUpgrade500Apps(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		path := filepath.Join(b.TempDir(), fmt.Sprintf("upgrade_%d.db", i))
		db, counter := openCountingSQLite(b, path)
		if err := AutoMigrate(db); err != nil {
			b.Fatal(err)
		}
		seedHugeLegacyDB(b, db, 500, 10, 0, 0)
		counter.Store(0)
		b.StartTimer()
		if err := AutoMigrate(db); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		b.ReportMetric(float64(counter.Load()), "sql/op")
	}
}

func BenchmarkAutoMigrateColdStartD1Empty(b *testing.B) {
	for _, rtt := range []time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond} {
		b.Run(fmt.Sprintf("rtt_%dms", rtt.Milliseconds()), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "d1_empty.db")
			mock := newBenchMockD1(b, path)
			db := mock.openGorm(b)
			if err := AutoMigrate(db); err != nil {
				b.Fatal(err)
			}
			mock.rtt.Store(int64(rtt))
			b.ResetTimer()
			var totalRTTs int64
			for i := 0; i < b.N; i++ {
				mock.requests.Store(0)
				if err := AutoMigrate(db); err != nil {
					b.Fatal(err)
				}
				totalRTTs += mock.requests.Load()
			}
			b.ReportMetric(float64(totalRTTs)/float64(b.N), "http_rtts/op")
		})
	}
}

func BenchmarkAutoMigrateColdStartD1HugeLegacy(b *testing.B) {
	path := filepath.Join(b.TempDir(), "d1_huge_legacy.db")
	// Seed directly via SQLite for fast setup, then open via mock D1
	seedDB, _ := openCountingSQLite(b, path)
	if err := AutoMigrate(seedDB); err != nil {
		b.Fatal(err)
	}
	seedHugeLegacyDB(b, seedDB, 500, 10, 500, 10000)
	if err := AutoMigrate(seedDB); err != nil {
		b.Fatal(err)
	}
	sqlSeed, _ := seedDB.DB()
	_ = sqlSeed.Close()

	for _, rtt := range []time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond} {
		b.Run(fmt.Sprintf("rtt_%dms", rtt.Milliseconds()), func(b *testing.B) {
			mock := newBenchMockD1(b, path)
			db := mock.openGorm(b)
			mock.rtt.Store(int64(rtt))
			b.ResetTimer()
			var totalRTTs int64
			for i := 0; i < b.N; i++ {
				mock.requests.Store(0)
				if err := AutoMigrate(db); err != nil {
					b.Fatal(err)
				}
				totalRTTs += mock.requests.Load()
			}
			b.ReportMetric(float64(totalRTTs)/float64(b.N), "http_rtts/op")
		})
	}
}
