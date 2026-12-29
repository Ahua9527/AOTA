package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/store/d1"
)

type mockPGRecord struct {
	connID int64
	query  string
	args   []any
}

type mockPGState struct {
	mu                 sync.Mutex
	nextConnID         atomic.Int64
	records            []mockPGRecord
	existingIndexes    map[string]bool
	fingerprint        []byte
	hasObjectCleanups  bool
	objectCleanupCols  int64
	hasDefaultSettings bool
	failOnSubstring    string
	criticalDelay      time.Duration

	// Real session-level advisory lock simulation keyed by lock key.
	lockMu        sync.Mutex
	lockCond      *sync.Cond
	lockOwners    map[int64]int64 // lockKey -> connID
	lockDepths    map[int64]int
	lockAcquires  int
	lockReleases  int
	wrongUnlocks  int
	activeCrit    atomic.Int32
	maxActiveCrit atomic.Int32
}

func newMockPGState() *mockPGState {
	st := &mockPGState{
		existingIndexes: make(map[string]bool),
		lockOwners:      make(map[int64]int64),
		lockDepths:      make(map[int64]int),
	}
	st.lockCond = sync.NewCond(&st.lockMu)
	return st
}

func (s *mockPGState) record(connID int64, query string, args []driver.NamedValue) {
	copied := make([]any, len(args))
	for i, a := range args {
		copied[i] = a.Value
	}
	s.mu.Lock()
	s.records = append(s.records, mockPGRecord{connID: connID, query: query, args: copied})
	s.mu.Unlock()
}

func (s *mockPGState) snapshotRecords() []mockPGRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]mockPGRecord, len(s.records))
	copy(out, s.records)
	return out
}

func (s *mockPGState) acquireLock(connID, key int64) {
	s.lockMu.Lock()
	for {
		owner, held := s.lockOwners[key]
		if !held || owner == connID {
			s.lockOwners[key] = connID
			s.lockDepths[key]++
			s.lockAcquires++
			break
		}
		s.lockCond.Wait()
	}
	s.lockMu.Unlock()

	cur := s.activeCrit.Add(1)
	for {
		prev := s.maxActiveCrit.Load()
		if cur <= prev || s.maxActiveCrit.CompareAndSwap(prev, cur) {
			break
		}
	}
}

func (s *mockPGState) releaseLock(connID, key int64) {
	s.activeCrit.Add(-1)
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	owner, held := s.lockOwners[key]
	if !held || owner != connID {
		s.wrongUnlocks++
		return
	}
	s.lockReleases++
	s.lockDepths[key]--
	if s.lockDepths[key] <= 0 {
		delete(s.lockOwners, key)
		delete(s.lockDepths, key)
		s.lockCond.Broadcast()
	}
}

func (s *mockPGState) connector() driver.Connector {
	return &mockPGConnector{state: s}
}

type mockPGConnector struct {
	state *mockPGState
}

func (c *mockPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockPGConn{
		id:    c.state.nextConnID.Add(1),
		state: c.state,
	}, nil
}

func (c *mockPGConnector) Driver() driver.Driver { return mockPGDriver{} }

type mockPGDriver struct{}

func (mockPGDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use sql.OpenDB(connector)")
}

type mockPGConn struct {
	id    int64
	state *mockPGState
}

func (c *mockPGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unused")
}
func (c *mockPGConn) Close() error { return nil }
func (c *mockPGConn) Begin() (driver.Tx, error) {
	return mockPGTx{}, nil
}
func (c *mockPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return mockPGTx{}, nil
}
func (c *mockPGConn) Ping(context.Context) error { return nil }

type mockPGTx struct{}

func (mockPGTx) Commit() error   { return nil }
func (mockPGTx) Rollback() error { return nil }

func (c *mockPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.record(c.id, query, args)
	trimmed := strings.TrimSpace(query)
	lower := strings.ToLower(trimmed)

	if strings.Contains(lower, "pg_advisory_lock(") {
		key, _ := args[0].Value.(int64)
		c.state.acquireLock(c.id, key)
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(lower, "pg_advisory_unlock(") {
		key, _ := args[0].Value.(int64)
		c.state.releaseLock(c.id, key)
		return driver.RowsAffected(0), nil
	}

	c.state.mu.Lock()
	failSub := c.state.failOnSubstring
	delay := c.state.criticalDelay
	c.state.mu.Unlock()

	if failSub != "" && strings.Contains(trimmed, failSub) {
		return nil, fmt.Errorf("injected postgres error on %s", failSub)
	}
	if delay > 0 && (strings.HasPrefix(lower, "create table") || strings.HasPrefix(lower, "insert into \"server_keys\"")) {
		time.Sleep(delay)
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if strings.HasPrefix(lower, "drop index if exists ") {
		idx := strings.Trim(strings.TrimSpace(trimmed[len("DROP INDEX IF EXISTS "):]), `"`)
		delete(c.state.existingIndexes, idx)
	} else if strings.HasPrefix(lower, "create index if not exists ") {
		rest := strings.TrimSpace(trimmed[len("CREATE INDEX IF NOT EXISTS "):])
		if sp := strings.IndexByte(rest, ' '); sp > 0 {
			idx := strings.Trim(rest[:sp], `"`)
			c.state.existingIndexes[idx] = true
		}
	} else if strings.HasPrefix(lower, `insert into "system_settings"`) {
		c.state.hasDefaultSettings = true
	} else if strings.HasPrefix(lower, `insert into "server_keys"`) {
		for _, a := range args {
			if b, ok := a.Value.([]byte); ok && strings.HasPrefix(string(b), schemaMigrationVersion+":") {
				c.state.fingerprint = append([]byte(nil), b...)
			}
		}
	}
	return driver.RowsAffected(1), nil
}

func (c *mockPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.record(c.id, query, args)
	trimmed := strings.TrimSpace(query)
	lower := strings.ToLower(trimmed)

	c.state.mu.Lock()
	failSub := c.state.failOnSubstring
	delay := c.state.criticalDelay
	c.state.mu.Unlock()

	if failSub != "" && strings.Contains(trimmed, failSub) {
		return nil, fmt.Errorf("injected postgres query error on %s", failSub)
	}

	// probeSchemaState
	if strings.Contains(lower, "from server_keys") && strings.Contains(lower, "has_cleanups") {
		c.state.mu.Lock()
		fp := append([]byte(nil), c.state.fingerprint...)
		hasCleanups := int64(0)
		if c.state.hasObjectCleanups {
			hasCleanups = 1
		}
		hasSettings := int64(0)
		if c.state.hasDefaultSettings {
			hasSettings = 1
		}
		c.state.mu.Unlock()
		if len(fp) == 0 && hasSettings == 0 {
			return nil, errors.New(`ERROR: relation "server_keys" does not exist (SQLSTATE 42P01)`)
		}
		return &mockPGRows{
			cols: []string{"fp", "has_cleanups", "has_apps", "has_settings"},
			data: [][]driver.Value{{fp, hasCleanups, int64(0), hasSettings}},
		}, nil
	}

	// reconcileSchemaIndexes
	if strings.Contains(lower, "from pg_indexes") {
		c.state.mu.Lock()
		rows := make([][]driver.Value, 0, len(c.state.existingIndexes))
		for name := range c.state.existingIndexes {
			rows = append(rows, []driver.Value{name})
		}
		c.state.mu.Unlock()
		return &mockPGRows{cols: []string{"indexname"}, data: rows}, nil
	}

	// probeLegacyMigrationNeeds
	if strings.Contains(lower, "needs_entities") {
		return &mockPGRows{
			cols: []string{"needs_entities", "needs_releases", "needs_bindings", "needs_nonces"},
			data: [][]driver.Value{{int64(0), int64(0), int64(0), int64(0)}},
		}, nil
	}

	// importObjectCleanups column check
	if strings.Contains(lower, "from information_schema.columns") && strings.Contains(lower, "object_cleanups") {
		c.state.mu.Lock()
		n := c.state.objectCleanupCols
		c.state.mu.Unlock()
		return &mockPGRows{cols: []string{"count"}, data: [][]driver.Value{{n}}}, nil
	}

	// GORM HasTable / HasColumn / CurrentSchema / Count queries
	if strings.Contains(lower, "current_schema()") && strings.Contains(lower, "select current_schema()") {
		return &mockPGRows{cols: []string{"current_schema"}, data: [][]driver.Value{{"public"}}}, nil
	}
	if strings.Contains(lower, "from information_schema.tables") {
		c.state.mu.Lock()
		hasCleanups := c.state.hasObjectCleanups
		c.state.mu.Unlock()
		var cnt int64
		for _, a := range args {
			if s, ok := a.Value.(string); ok && s == "object_cleanups" && hasCleanups {
				cnt = 1
			}
		}
		return &mockPGRows{cols: []string{"count"}, data: [][]driver.Value{{cnt}}}, nil
	}
	if strings.Contains(lower, "from information_schema.columns") {
		return &mockPGRows{cols: []string{"count"}, data: [][]driver.Value{{int64(0)}}}, nil
	}
	if strings.Contains(lower, "from pg_class") || strings.Contains(lower, "from pg_index") {
		return &mockPGRows{cols: []string{"count"}, data: [][]driver.Value{{int64(0)}}}, nil
	}
	if strings.Contains(lower, `from "object_cleanups"`) && strings.Contains(lower, "count(") {
		return &mockPGRows{cols: []string{"count"}, data: [][]driver.Value{{int64(0)}}}, nil
	}
	if strings.Contains(lower, `from "system_settings"`) {
		c.state.mu.Lock()
		hasSettings := c.state.hasDefaultSettings
		c.state.mu.Unlock()
		if !hasSettings {
			return &mockPGRows{cols: []string{"id"}}, nil
		}
		return &mockPGRows{
			cols: []string{"id", "primary_domain", "secondary_domains", "organization"},
			data: [][]driver.Value{{"default", "http://localhost:8000", "[]", "AOTA Distribution"}},
		}, nil
	}
	if strings.HasPrefix(lower, `insert into "server_keys"`) {
		if delay > 0 {
			time.Sleep(delay)
		}
		c.state.mu.Lock()
		for _, a := range args {
			if b, ok := a.Value.([]byte); ok && strings.HasPrefix(string(b), schemaMigrationVersion+":") {
				c.state.fingerprint = append([]byte(nil), b...)
			}
		}
		c.state.mu.Unlock()
		return &mockPGRows{cols: []string{"name"}, data: [][]driver.Value{{schemaFingerprintKey}}}, nil
	}
	if strings.HasPrefix(lower, `insert into "system_settings"`) {
		c.state.mu.Lock()
		c.state.hasDefaultSettings = true
		c.state.mu.Unlock()
		return &mockPGRows{cols: []string{"id"}, data: [][]driver.Value{{"default"}}}, nil
	}
	return &mockPGRows{cols: []string{"ok"}}, nil
}

type mockPGRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *mockPGRows) Columns() []string { return r.cols }
func (r *mockPGRows) Close() error      { return nil }
func (r *mockPGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestPostgresDialectHelpersAndPoolConfig(t *testing.T) {
	// 1. Local SQLite
	sqliteDB, err := OpenDB(filepath.Join(t.TempDir(), "local.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB(sqliteDB) })
	if !IsSQLiteDB(sqliteDB) || IsPostgresDB(sqliteDB) || IsD1DB(sqliteDB) || IsRemoteDB(sqliteDB) {
		t.Fatalf("unexpected local SQLite flags: sqlite=%v pg=%v d1=%v remote=%v",
			IsSQLiteDB(sqliteDB), IsPostgresDB(sqliteDB), IsD1DB(sqliteDB), IsRemoteDB(sqliteDB))
	}

	// 2. Cloudflare D1 (local mock HTTP endpoint; never hits network)
	d1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"result":[{"success":true,"results":[{"sqlite_version()":"3.45.0"}]}]}`)
	}))
	t.Cleanup(d1Srv.Close)
	d1Conn, err := d1.NewConnector(d1.Config{
		AccountID:  "acct",
		DatabaseID: "db",
		APIToken:   "tok",
		APIBaseURL: d1Srv.URL,
		HTTPClient: d1Srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	d1SQL := sql.OpenDB(d1Conn)
	t.Cleanup(func() { _ = d1SQL.Close() })
	d1DB, err := gorm.Open(sqlite.New(sqlite.Config{Conn: d1SQL}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if !IsD1DB(d1DB) || !IsRemoteDB(d1DB) || IsSQLiteDB(d1DB) || IsPostgresDB(d1DB) {
		t.Fatalf("unexpected D1 flags: sqlite=%v pg=%v d1=%v remote=%v",
			IsSQLiteDB(d1DB), IsPostgresDB(d1DB), IsD1DB(d1DB), IsRemoteDB(d1DB))
	}

	// 3. PostgreSQL (mock) — serverless pool limits
	st := newMockPGState()
	pgSQL := sql.OpenDB(st.connector())
	t.Cleanup(func() { _ = pgSQL.Close() })
	pgDB, err := openPostgresDBWithConnPool(pgSQL, true)
	if err != nil {
		t.Fatal(err)
	}
	if !IsPostgresDB(pgDB) || !IsRemoteDB(pgDB) || IsSQLiteDB(pgDB) || IsD1DB(pgDB) {
		t.Fatalf("unexpected Postgres flags: sqlite=%v pg=%v d1=%v remote=%v",
			IsSQLiteDB(pgDB), IsPostgresDB(pgDB), IsD1DB(pgDB), IsRemoteDB(pgDB))
	}
	if got := pgSQL.Stats().MaxOpenConnections; got != postgresServerlessMaxOpenConns {
		t.Fatalf("serverless MaxOpenConnections = %d, want %d", got, postgresServerlessMaxOpenConns)
	}

	// Standard (non-serverless) pool limits
	pgSQLStd := sql.OpenDB(st.connector())
	t.Cleanup(func() { _ = pgSQLStd.Close() })
	if _, err := openPostgresDBWithConnPool(pgSQLStd, false); err != nil {
		t.Fatal(err)
	}
	if got := pgSQLStd.Stats().MaxOpenConnections; got != postgresDefaultMaxOpenConns {
		t.Fatalf("standard MaxOpenConnections = %d, want %d", got, postgresDefaultMaxOpenConns)
	}

	// 4. Empty DSN & credential redaction on open error
	if _, err := OpenPostgresDB("   ", true); err == nil {
		t.Fatal("expected error for empty DSN")
	}
	secretDSN := "postgres://aota:TopSecretPgPass99@127.0.0.1:1/aota?connect_timeout=1"
	if _, err := OpenPostgresDB(secretDSN, true); err == nil {
		t.Fatal("expected connection error for unreachable port")
	} else if strings.Contains(err.Error(), "TopSecretPgPass99") || strings.Contains(err.Error(), secretDSN) {
		t.Fatalf("OpenPostgresDB leaked credentials in error: %v", err)
	}
	redacted := redactPostgresError(errors.New("dial failed for "+secretDSN+" password TopSecretPgPass99"), secretDSN)
	if strings.Contains(redacted.Error(), "TopSecretPgPass99") || strings.Contains(redacted.Error(), secretDSN) {
		t.Fatalf("redactPostgresError leaked secret: %v", redacted)
	}
}

func TestPostgresAutoMigrateAdvisoryLockAndReconcile(t *testing.T) {
	st := newMockPGState()
	st.existingIndexes["idx_releases_lan_only"] = true
	st.hasObjectCleanups = true
	st.objectCleanupCols = 2

	pgSQL := sql.OpenDB(st.connector())
	t.Cleanup(func() { _ = pgSQL.Close() })
	db, err := openPostgresDBWithConnPool(pgSQL, true)
	if err != nil {
		t.Fatal(err)
	}

	// Cold start: probe fails on fresh DB, full AutoMigrate runs under advisory lock.
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("cold AutoMigrate: %v", err)
	}

	recs := st.snapshotRecords()
	var (
		lockConnID        int64
		unlockConnID      int64
		sawPGIndexes      bool
		sawDropLegacy     bool
		sawLowerUDIDIdx   bool
		sawLANOnlyTrueIdx bool
		sawInfoSchemaCols bool
		sawOnConflict     bool
	)
	for _, r := range recs {
		low := strings.ToLower(r.query)
		if strings.Contains(low, "sqlite_master") || strings.Contains(low, "pragma") || strings.Contains(low, "insert or ignore") {
			t.Fatalf("SQLite-only SQL executed on PostgreSQL: %s", r.query)
		}
		if strings.Contains(low, "pg_advisory_lock(") {
			lockConnID = r.connID
			if len(r.args) != 1 || r.args[0] != postgresMigrationAdvisoryLockKey {
				t.Fatalf("unexpected advisory lock args: %v", r.args)
			}
		}
		if strings.Contains(low, "pg_advisory_unlock(") {
			unlockConnID = r.connID
		}
		if strings.Contains(low, "select indexname from pg_indexes where schemaname = current_schema()") {
			sawPGIndexes = true
		}
		if strings.Contains(r.query, `DROP INDEX IF EXISTS "idx_releases_lan_only"`) {
			sawDropLegacy = true
		}
		if strings.Contains(r.query, `idx_ios_devices_ud_id_lower`) && strings.Contains(r.query, `LOWER("ud_id")`) {
			sawLowerUDIDIdx = true
		}
		if strings.Contains(r.query, `idx_releases_lan_only_active`) && strings.Contains(r.query, `WHERE "lan_only" = TRUE`) {
			sawLANOnlyTrueIdx = true
		}
		if strings.Contains(low, "from information_schema.columns") && strings.Contains(low, "object_cleanups") {
			sawInfoSchemaCols = true
		}
		if strings.Contains(low, "insert into object_cleanup_tasks") && strings.Contains(low, "on conflict do nothing") {
			sawOnConflict = true
		}
	}
	if lockConnID == 0 || unlockConnID == 0 || lockConnID != unlockConnID {
		t.Fatalf("advisory lock/unlock must run on the exact same pinned conn: lock=%d unlock=%d", lockConnID, unlockConnID)
	}
	if st.wrongUnlocks != 0 || st.lockAcquires != 1 || st.lockReleases != 1 {
		t.Fatalf("lock accounting mismatch: acquires=%d releases=%d wrong=%d", st.lockAcquires, st.lockReleases, st.wrongUnlocks)
	}
	if !sawPGIndexes || !sawDropLegacy || !sawLowerUDIDIdx || !sawLANOnlyTrueIdx || !sawInfoSchemaCols || !sawOnConflict {
		t.Fatalf("missing expected Postgres migration operations: pgIndexes=%v dropLegacy=%v lowerUDID=%v lanOnlyTrue=%v infoSchemaCols=%v onConflict=%v",
			sawPGIndexes, sawDropLegacy, sawLowerUDIDIdx, sawLANOnlyTrueIdx, sawInfoSchemaCols, sawOnConflict)
	}

	// Warm restart: fast-skip executes only lock -> probe -> unlock (zero DDL).
	st.mu.Lock()
	st.hasObjectCleanups = false
	st.records = nil
	st.mu.Unlock()
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("warm AutoMigrate: %v", err)
	}
	warmRecs := st.snapshotRecords()
	if len(warmRecs) != 3 {
		t.Fatalf("expected 3 statements on warm Postgres fast-skip (lock, probe, unlock), got %d: %+v", len(warmRecs), warmRecs)
	}
	if warmRecs[0].connID != warmRecs[1].connID || warmRecs[1].connID != warmRecs[2].connID {
		t.Fatalf("warm fast-skip left pinned connection: %+v", warmRecs)
	}
}

func TestPostgresAutoMigrateUnlocksOnError(t *testing.T) {
	st := newMockPGState()
	st.failOnSubstring = "pg_indexes"

	pgSQL := sql.OpenDB(st.connector())
	t.Cleanup(func() { _ = pgSQL.Close() })
	db, err := openPostgresDBWithConnPool(pgSQL, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := AutoMigrate(db); err == nil {
		t.Fatal("expected injected error during AutoMigrate")
	}
	if st.lockAcquires != 1 || st.lockReleases != 1 || st.wrongUnlocks != 0 {
		t.Fatalf("advisory lock was not released cleanly on error: acquires=%d releases=%d wrong=%d",
			st.lockAcquires, st.lockReleases, st.wrongUnlocks)
	}
	st.lockMu.Lock()
	remainingLocks := len(st.lockOwners)
	st.lockMu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("lock table still holds %d locks after error", remainingLocks)
	}
}

func TestPostgresConcurrentAutoMigrateSerializedByAdvisoryLock(t *testing.T) {
	t.Run("multi-instance concurrent cold start serializes strictly", func(t *testing.T) {
		st := newMockPGState()
		st.criticalDelay = 25 * time.Millisecond

		pgSQL := sql.OpenDB(st.connector())
		t.Cleanup(func() { _ = pgSQL.Close() })
		db, err := openPostgresDBWithConnPool(pgSQL, false)
		if err != nil {
			t.Fatal(err)
		}

		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- AutoMigrate(db)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent AutoMigrate failed: %v", err)
			}
		}

		if got := st.maxActiveCrit.Load(); got != 1 {
			t.Fatalf("max concurrent migrations inside advisory lock = %d, want 1", got)
		}
		if st.lockAcquires != workers || st.lockReleases != workers || st.wrongUnlocks != 0 {
			t.Fatalf("lock accounting mismatch: acquires=%d releases=%d wrong=%d",
				st.lockAcquires, st.lockReleases, st.wrongUnlocks)
		}
		// Only the first worker should run index reconciliation; followers fast-skip.
		pgIndexQueries := 0
		for _, r := range st.snapshotRecords() {
			if strings.Contains(strings.ToLower(r.query), "from pg_indexes") {
				pgIndexQueries++
			}
		}
		if pgIndexQueries != 1 {
			t.Fatalf("expected exactly 1 leader migration (pg_indexes queries), got %d", pgIndexQueries)
		}
	})

	t.Run("single connection pool never deadlocks", func(t *testing.T) {
		st := newMockPGState()
		pgSQL := sql.OpenDB(st.connector())
		t.Cleanup(func() { _ = pgSQL.Close() })
		db, err := openPostgresDBWithConnPool(pgSQL, true)
		if err != nil {
			t.Fatal(err)
		}
		pgSQL.SetMaxOpenConns(1)

		done := make(chan error, 1)
		go func() {
			done <- AutoMigrate(db)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("AutoMigrate with MaxOpenConns=1 failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("AutoMigrate deadlocked with MaxOpenConns=1")
		}
	})
}

func TestPostgresAll25ModelsGenerateValidDDL(t *testing.T) {
	st := newMockPGState()
	pgSQL := sql.OpenDB(st.connector())
	t.Cleanup(func() { _ = pgSQL.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pgSQL}), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}

	models := migratedModels()
	if len(models) != 25 {
		t.Fatalf("expected 25 migrated models, got %d", len(models))
	}
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatalf("Postgres AutoMigrate over all 25 models failed: %v", err)
	}

	createTables := 0
	createIndexes := 0
	for _, r := range st.snapshotRecords() {
		upper := strings.ToUpper(strings.TrimSpace(r.query))
		if strings.HasPrefix(upper, "CREATE TABLE") {
			createTables++
			if strings.Contains(r.query, "`") || strings.Contains(upper, "AUTOINCREMENT") {
				t.Fatalf("invalid SQLite syntax in Postgres CREATE TABLE: %s", r.query)
			}
		}
		if strings.HasPrefix(upper, "CREATE INDEX") || strings.HasPrefix(upper, "CREATE UNIQUE INDEX") {
			createIndexes++
			if strings.Contains(r.query, "`") {
				t.Fatalf("invalid backtick in Postgres CREATE INDEX: %s", r.query)
			}
		}
	}
	if createTables != len(models) {
		t.Fatalf("expected %d CREATE TABLE statements, got %d", len(models), createTables)
	}
	if createIndexes == 0 {
		t.Fatal("expected CREATE INDEX statements for models")
	}
}

// TestStaticPostgresSQLCompatibilityGuard scans production Go source under
// internal/ to ensure SQLite-only syntax does not creep back in without
// explicit dialect guards.
func TestStaticPostgresSQLCompatibilityGuard(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	reUnaryLanOnly := regexp.MustCompile(`\(\s*\+(?:[a-zA-Z0-9_]+\.)?lan_only`)
	reCoalesceBoolInt := regexp.MustCompile(`(?i)COALESCE\(\s*(?:[a-zA-Z0-9_]+\.)?(?:lan_only|notarized|published|provisions_all_devices|disabled|used|claim_used|apple_registered|icon_custom|backup_enabled|smart|update_icon)\s*,\s*[01]\s*\)`)
	reSQLiteOnly := regexp.MustCompile(`(?i)\b(?:sqlite_master|pragma_table_info|INSERT\s+OR\s+(?:IGNORE|REPLACE)|VACUUM\s+INTO|json_valid\(|json_array_length\()|\bPRAGMA\s+[a-z_]+|\+device_id\b`)

	// Dialect-guarded files explicitly allowed to contain SQLite-specific
	// fallbacks alongside PostgreSQL branches.
	guardedSQLiteAllowlist := map[string]bool{
		"internal/store/migrations.go":          true, // guarded by IsPostgresDB(db)
		"internal/store/wal_pool.go":            true, // SQLite-only WAL split pool
		"internal/server/handlers/apps.go":      true, // guarded by store.IsPostgresDB(db)
		"internal/server/handlers/backup.go":    true, // guarded by store.IsRemoteDB(db)
		"internal/server/handlers/telemetry.go": true, // guarded by store.IsPostgresDB(qdb)
	}

	err = filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "internal/store/d1/") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(data), "\n")
		for idx, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			lineNo := idx + 1
			if reUnaryLanOnly.MatchString(line) {
				t.Errorf("%s:%d contains PostgreSQL-incompatible unary + on boolean lan_only: %s", rel, lineNo, trimmed)
			}
			if reCoalesceBoolInt.MatchString(line) {
				t.Errorf("%s:%d contains PostgreSQL-incompatible COALESCE(<bool>, 0/1): %s", rel, lineNo, trimmed)
			}
			if !guardedSQLiteAllowlist[rel] && reSQLiteOnly.MatchString(line) {
				t.Errorf("%s:%d contains unguarded SQLite-only SQL (must guard with store.IsPostgresDB / store.IsRemoteDB): %s", rel, lineNo, trimmed)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
}

// TestPostgresLiveEndToEnd exercises real PostgreSQL / Cloud SQL connectivity,
// concurrent multi-goroutine advisory-locked AutoMigrate, custom indexes, and
// core model CRUD when AOTA_TEST_POSTGRES_DSN is configured.
func TestPostgresLiveEndToEnd(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("AOTA_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set AOTA_TEST_POSTGRES_DSN to run live PostgreSQL integration tests")
	}

	adminDB, err := OpenPostgresDB(dsn, true)
	if err != nil {
		t.Fatalf("OpenPostgresDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(adminDB) })

	schemaName := "aota_test_" + randHexN(6)
	if err := adminDB.Exec(`CREATE SCHEMA "` + schemaName + `"`).Error; err != nil {
		t.Fatalf("create isolated test schema: %v", err)
	}
	t.Cleanup(func() {
		_ = adminDB.Exec(`DROP SCHEMA IF EXISTS "` + schemaName + `" CASCADE`).Error
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	scopedDSN := dsn + sep + "search_path=" + schemaName
	db, err := OpenPostgresDB(scopedDSN, true)
	if err != nil {
		t.Fatalf("OpenPostgresDB(scoped): %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })

	// Concurrent multi-instance startup migration must succeed with zero DDL races.
	const concurrentStarts = 6
	var wg sync.WaitGroup
	errs := make(chan error, concurrentStarts)
	for range concurrentStarts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- AutoMigrate(db)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent live AutoMigrate failed: %v", err)
		}
	}

	// Verify custom PostgreSQL indexes exist in pg_indexes.
	var idxNames []string
	if err := db.Raw("SELECT indexname FROM pg_indexes WHERE schemaname = current_schema()").Scan(&idxNames).Error; err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	idxSet := make(map[string]bool, len(idxNames))
	for _, n := range idxNames {
		idxSet[n] = true
	}
	for _, want := range []string{"idx_ios_devices_ud_id_lower", "idx_releases_lan_only_active"} {
		if !idxSet[want] {
			t.Fatalf("expected custom PostgreSQL index %q in schema %s", want, schemaName)
		}
	}

	// Exercise core CRUD, upserts, and case-insensitive UDID lookup.
	now := time.Now().UTC().Truncate(time.Microsecond)
	prod := Product{ID: "prd_pg1", Slug: "pg-demo", Name: "PG Demo", Published: true, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(&prod).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	variant := Variant{ID: "var_pg1", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.pg", Published: true, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(&variant).Error; err != nil {
		t.Fatalf("create variant: %v", err)
	}
	rel := Release{ID: "rel_pg1", VariantID: variant.ID, Version: "1.0.0", Build: 1, LANOnly: false, CreatedAt: now}
	if err := db.Create(&rel).Error; err != nil {
		t.Fatalf("create release: %v", err)
	}
	dev := IOSDevice{ID: "dev_pg1", UDID: "00008130-ABCD1234", DeviceName: "QA iPhone", CreatedAt: now}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create ios_device: %v", err)
	}
	var foundDev IOSDevice
	if err := db.Where("LOWER(ud_id) = LOWER(?)", "00008130-abcd1234").First(&foundDev).Error; err != nil || foundDev.ID != dev.ID {
		t.Fatalf("case-insensitive UDID lookup failed: dev=%+v err=%v", foundDev, err)
	}

	// Verify OnConflict UpdateAll and DoNothing work cleanly on PostgreSQL.
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ServerKey{Name: "pg_test_key", Value: []byte("v1")}).Error; err != nil {
		t.Fatalf("ServerKey upsert v1: %v", err)
	}
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ServerKey{Name: "pg_test_key", Value: []byte("v2")}).Error; err != nil {
		t.Fatalf("ServerKey upsert v2: %v", err)
	}
	var gotKey ServerKey
	if err := db.Where("name = ?", "pg_test_key").First(&gotKey).Error; err != nil || string(gotKey.Value) != "v2" {
		t.Fatalf("ServerKey after upsert = %q err=%v", string(gotKey.Value), err)
	}
	receipt := UploadReceipt{VariantID: variant.ID, RequestKey: "req-1", ReleaseID: rel.ID, CreatedAt: now}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt).Error; err != nil {
		t.Fatalf("UploadReceipt first insert: %v", err)
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt).Error; err != nil {
		t.Fatalf("UploadReceipt duplicate DoNothing: %v", err)
	}
}
