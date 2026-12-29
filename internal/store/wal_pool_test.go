package store

import (
	"context"
	"fmt"
	"math"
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
)

func TestIsReadOnlySelect(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"simple select", "SELECT * FROM products WHERE id = ?", true},
		{"lowercase select", "  \n\t select id, name from products limit 10 ", true},
		{"gorm backtick columns with updated_at", "SELECT `products`.`id`,`products`.`updated_at`,`products`.`created_at` FROM `products` WHERE `id` = ? ORDER BY `products`.`id` LIMIT 1", true},
		{"unquoted updated_at created_at deleted_at", "SELECT id, updated_at, created_at, deleted_at FROM products", true},
		{"releases table name", "SELECT id, variant_id, download_count FROM releases WHERE variant_id = ?", true},
		{"pragma table valued function", "SELECT COUNT(*) FROM pragma_table_info('object_cleanups') WHERE name IN ('s3_endpoint', 's3_bucket')", true},
		{"string literals with write words", "SELECT * FROM events WHERE type = 'delete' AND status != 'update' AND extra = 'INSERT; DROP TABLE x'", true},
		{"escaped single quote in literal", "SELECT * FROM events WHERE extra = 'don''t delete' AND type = 'view'", true},
		{"double quoted keyword column", `SELECT "update", "delete", "pragma" FROM events`, true},
		{"bracket quoted keyword column", "SELECT [update], [insert] FROM events", true},
		{"cte select", "WITH recent AS (SELECT id, type FROM events ORDER BY ts DESC LIMIT 100) SELECT type, COUNT(*) FROM recent GROUP BY type", true},
		{"recursive cte select", "WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 10) SELECT x FROM cnt", true},
		{"leading block comment", "/* analytics */ SELECT COUNT(*) FROM events", true},
		{"leading line comment", "-- comment\nSELECT 1", true},
		{"trailing comment with fake block start", "SELECT * FROM products -- unclosed /*", true},
		{"single trailing semicolon", "SELECT 1;", true},
		{"trailing semicolon and whitespace", "SELECT * FROM products ; \n -- ok", true},
		{"sqlite_version", "select sqlite_version()", true},

		// Must route to writeDB:
		{"empty", "", false},
		{"whitespace only", "   \t\n  ", false},
		{"insert", "INSERT INTO products (id, slug, name) VALUES (?, ?, ?)", false},
		{"insert returning", "INSERT INTO events (type) VALUES (?) RETURNING id", false},
		{"update", "UPDATE releases SET download_count = download_count + 1 WHERE id = ?", false},
		{"update returning", "UPDATE products SET name = ? WHERE id = ? RETURNING *", false},
		{"delete", "DELETE FROM events WHERE id = ?", false},
		{"delete returning", "DELETE FROM events WHERE id = ? RETURNING id", false},
		{"replace", "REPLACE INTO server_keys (name, value) VALUES (?, ?)", false},
		{"pragma read", "PRAGMA busy_timeout", false},
		{"pragma write", "PRAGMA temp_store = MEMORY", false},
		{"vacuum into", "VACUUM INTO ?", false},
		{"create table", "CREATE TABLE foo (id INT)", false},
		{"alter table", "ALTER TABLE products ADD COLUMN extra TEXT", false},
		{"drop table", "DROP TABLE foo", false},
		{"attach", "ATTACH DATABASE 'other.db' AS other", false},
		{"detach", "DETACH DATABASE other", false},
		{"begin", "BEGIN IMMEDIATE", false},
		{"commit", "COMMIT", false},
		{"rollback", "ROLLBACK", false},
		{"savepoint", "SAVEPOINT sp1", false},
		{"release savepoint", "RELEASE SAVEPOINT sp1", false},
		{"reindex", "REINDEX", false},
		{"analyze", "ANALYZE", false},
		{"cte with insert", "WITH c AS (INSERT INTO events (type) VALUES ('x') RETURNING *) SELECT * FROM c", false},
		{"cte with update", "WITH c AS (UPDATE products SET name = 'a' RETURNING id) SELECT * FROM c", false},
		{"cte with delete", "WITH c AS (DELETE FROM events RETURNING id) SELECT * FROM c", false},
		{"cte without select", "WITH c AS (VALUES (1)) INSERT INTO t SELECT * FROM c", false},
		{"select for update", "SELECT * FROM products WHERE id = ? FOR UPDATE", false},
		{"multi statement write", "SELECT 1; DELETE FROM products", false},
		{"multi statement select", "SELECT 1; SELECT 2", false},
		{"last_insert_rowid", "SELECT last_insert_rowid()", false},
		{"changes", "SELECT changes()", false},
		{"total_changes", "SELECT total_changes()", false},
		{"unterminated block comment", "SELECT /* oops", false},
		{"unterminated string literal", "SELECT 'oops", false},
		{"unterminated identifier", "SELECT `oops", false},
		{"unterminated bracket", "SELECT [oops", false},
		{"leading paren", "(SELECT 1)", false},
		{"semicolon only", ";", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReadOnlySelect(tc.query); got != tc.want {
				t.Fatalf("isReadOnlySelect(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestOpenDBWALSplitPoolPragmasAndDefenseInDepth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragmas.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })

	pool := walPoolFromDB(db)
	if pool == nil {
		t.Fatalf("expected file-backed OpenDB to use walSplitPool")
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	// db.DB() must return writeDB for backwards compatibility.
	sqlDB, err := db.DB()
	if err != nil || sqlDB != pool.writeDB {
		t.Fatalf("db.DB() = (%p, %v), want writeDB %p", sqlDB, err, pool.writeDB)
	}

	// Verify writeDB PRAGMAs.
	var journalMode string
	var busyTimeout, queryOnly, tempStore, syncMode, cacheSize int
	if err := pool.writeDB.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil || strings.ToLower(journalMode) != "wal" {
		t.Fatalf("writeDB journal_mode = %q, err=%v", journalMode, err)
	}
	if err := pool.writeDB.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
		t.Fatalf("writeDB busy_timeout = %d, err=%v", busyTimeout, err)
	}
	if err := pool.writeDB.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 {
		t.Fatalf("writeDB query_only = %d, err=%v", queryOnly, err)
	}
	if err := pool.writeDB.QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil || tempStore != 2 {
		t.Fatalf("writeDB temp_store = %d, want 2 (MEMORY), err=%v", tempStore, err)
	}
	if err := pool.writeDB.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil || syncMode != 1 {
		t.Fatalf("writeDB synchronous = %d, want 1 (NORMAL), err=%v", syncMode, err)
	}
	if err := pool.writeDB.QueryRow("PRAGMA cache_size").Scan(&cacheSize); err != nil || cacheSize != -64000 {
		t.Fatalf("writeDB cache_size = %d, want -64000, err=%v", cacheSize, err)
	}

	// Verify readDB PRAGMAs.
	var readJournal string
	var readBusy, readQueryOnly, readTempStore, readCacheSize int
	var readMmapSize int64
	if err := pool.readDB.QueryRow("PRAGMA journal_mode").Scan(&readJournal); err != nil || strings.ToLower(readJournal) != "wal" {
		t.Fatalf("readDB journal_mode = %q, err=%v", readJournal, err)
	}
	if err := pool.readDB.QueryRow("PRAGMA busy_timeout").Scan(&readBusy); err != nil || readBusy != 5000 {
		t.Fatalf("readDB busy_timeout = %d, err=%v", readBusy, err)
	}
	if err := pool.readDB.QueryRow("PRAGMA query_only").Scan(&readQueryOnly); err != nil || readQueryOnly != 1 {
		t.Fatalf("readDB query_only = %d, want 1, err=%v", readQueryOnly, err)
	}
	if err := pool.readDB.QueryRow("PRAGMA temp_store").Scan(&readTempStore); err != nil || readTempStore != 2 {
		t.Fatalf("readDB temp_store = %d, want 2 (MEMORY), err=%v", readTempStore, err)
	}
	if err := pool.readDB.QueryRow("PRAGMA cache_size").Scan(&readCacheSize); err != nil || readCacheSize != -64000 {
		t.Fatalf("readDB cache_size = %d, want -64000, err=%v", readCacheSize, err)
	}
	if err := pool.readDB.QueryRow("PRAGMA mmap_size").Scan(&readMmapSize); err != nil || readMmapSize != 268435456 {
		t.Fatalf("readDB mmap_size = %d, want 268435456, err=%v", readMmapSize, err)
	}

	// Defense-in-depth: readDB itself rejects accidental writes at the SQLite layer.
	if _, err := pool.readDB.Exec("INSERT INTO products (id, slug, name) VALUES ('prd_bad', 'bad', 'Bad')"); err == nil {
		t.Fatalf("expected readDB with _query_only=1 to reject INSERT")
	}

	// Opening new reader connections while writeDB holds an active BEGIN IMMEDIATE
	// write transaction must succeed immediately without blocking or SQLITE_BUSY.
	if err := db.Create(&Product{ID: "prd_live", Slug: "live", Name: "Live"}).Error; err != nil {
		t.Fatalf("seed product: %v", err)
	}
	tx, err := pool.writeDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin immediate write tx: %v", err)
	}
	if _, err := tx.Exec("UPDATE products SET name = 'Uncommitted' WHERE id = 'prd_live'"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("tx update: %v", err)
	}

	const readers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var p Product
			if err := db.WithContext(ctx).Where("id = ?", "prd_live").First(&p).Error; err != nil {
				errCh <- err
				return
			}
			if p.Name != "Live" {
				errCh <- fmt.Errorf("saw uncommitted name %q from readDB", p.Name)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		_ = tx.Rollback()
		t.Fatalf("concurrent read during active write tx failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx commit: %v", err)
	}

	// Immediately after commit, readDB must observe the committed update.
	var updated Product
	if err := db.Where("id = ?", "prd_live").First(&updated).Error; err != nil {
		t.Fatalf("post-commit read: %v", err)
	}
	if updated.Name != "Uncommitted" {
		t.Fatalf("post-commit read = %q, want %q", updated.Name, "Uncommitted")
	}
}

func TestOpenDBMemoryFallback(t *testing.T) {
	dsns := []string{
		":memory:",
		"file::memory:?cache=shared",
		"file:wal_pool_mem_fallback?mode=memory&cache=shared",
		"",
	}
	for _, dsn := range dsns {
		t.Run(fmt.Sprintf("dsn=%q", dsn), func(t *testing.T) {
			db, err := OpenDB(dsn)
			if err != nil {
				t.Fatalf("OpenDB(%q): %v", dsn, err)
			}
			t.Cleanup(func() { _ = CloseDB(db) })
			if walPoolFromDB(db) != nil {
				t.Fatalf("memory DSN %q must not use walSplitPool", dsn)
			}
			if err := AutoMigrate(db); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}
			if err := db.Create(&Product{ID: "prd_mem", Slug: "mem", Name: "Mem"}).Error; err != nil {
				t.Fatalf("create: %v", err)
			}
			var got Product
			if err := db.Where("id = ?", "prd_mem").First(&got).Error; err != nil || got.Name != "Mem" {
				t.Fatalf("read back: got=%+v err=%v", got, err)
			}
		})
	}
}

func TestOpenDBTransactionsPreparedSessionsAndDDL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tx_ddl.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	// Warm the exact SELECT statement on readDB first.
	if err := db.Create(&Product{ID: "prd_tx", Slug: "tx-prod", Name: "v1"}).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	var outside Product
	if err := db.Where("id = ?", "prd_tx").First(&outside).Error; err != nil || outside.Name != "v1" {
		t.Fatalf("outside read: %+v err=%v", outside, err)
	}

	// Same SELECT inside a transaction must read uncommitted writes from writeDB
	// and never trigger "sql: Tx.Stmt: statement from different database used".
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Product{}).Where("id = ?", "prd_tx").Update("name", "v2-uncommitted").Error; err != nil {
			return err
		}
		var inside Product
		if err := tx.Where("id = ?", "prd_tx").First(&inside).Error; err != nil {
			return err
		}
		if inside.Name != "v2-uncommitted" {
			return fmt.Errorf("inside tx saw %q, want v2-uncommitted", inside.Name)
		}
		// Nested savepoint rollback must work cleanly on writeDB.
		_ = tx.Transaction(func(nested *gorm.DB) error {
			if err := nested.Model(&Product{}).Where("id = ?", "prd_tx").Update("name", "v3-rolled-back").Error; err != nil {
				return err
			}
			return fmt.Errorf("force savepoint rollback")
		})
		var afterNested Product
		if err := tx.Where("id = ?", "prd_tx").First(&afterNested).Error; err != nil {
			return err
		}
		if afterNested.Name != "v2-uncommitted" {
			return fmt.Errorf("after nested rollback saw %q, want v2-uncommitted", afterNested.Name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction failed: %v", err)
	}

	var committed Product
	if err := db.Where("id = ?", "prd_tx").First(&committed).Error; err != nil || committed.Name != "v2-uncommitted" {
		t.Fatalf("after commit: %+v err=%v", committed, err)
	}

	// Explicit PrepareStmt session reusing the same SELECT outside and inside a tx.
	prepDB := db.Session(&gorm.Session{PrepareStmt: true})
	var pPrep Product
	if err := prepDB.Where("id = ?", "prd_tx").First(&pPrep).Error; err != nil {
		t.Fatalf("prep session outside tx: %v", err)
	}
	if err := prepDB.Transaction(func(tx *gorm.DB) error {
		var pInTx Product
		return tx.Where("id = ?", "prd_tx").First(&pInTx).Error
	}); err != nil {
		t.Fatalf("prep session inside tx failed: %v", err)
	}

	// RETURNING queries and connection-local last_insert_rowid must route to writeDB.
	var retID uint
	if err := db.Raw("INSERT INTO events (type, status) VALUES (?, ?) RETURNING id", "returning.test", "ok").Scan(&retID).Error; err != nil || retID == 0 {
		t.Fatalf("INSERT RETURNING failed: id=%d err=%v", retID, err)
	}
	var lastRowID int64
	if err := db.Raw("SELECT last_insert_rowid()").Scan(&lastRowID).Error; err != nil || lastRowID != int64(retID) {
		t.Fatalf("last_insert_rowid = %d, want %d (err=%v)", lastRowID, retID, err)
	}

	// Schema DDL after cached SELECT * must retire old statements cleanly.
	if err := db.Exec("CREATE TABLE wal_ddl_test (id INTEGER PRIMARY KEY, a TEXT)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := db.Exec("INSERT INTO wal_ddl_test (id, a) VALUES (1, 'hello')").Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	var beforeCols []map[string]any
	if err := db.Raw("SELECT * FROM wal_ddl_test").Scan(&beforeCols).Error; err != nil || len(beforeCols) != 1 {
		t.Fatalf("select before alter: rows=%v err=%v", beforeCols, err)
	}
	if err := db.Exec("ALTER TABLE wal_ddl_test ADD COLUMN b TEXT DEFAULT 'world'").Error; err != nil {
		t.Fatalf("alter table: %v", err)
	}
	var afterCols []map[string]any
	if err := db.Raw("SELECT * FROM wal_ddl_test").Scan(&afterCols).Error; err != nil || len(afterCols) != 1 {
		t.Fatalf("select after alter: rows=%v err=%v", afterCols, err)
	}
	if afterCols[0]["b"] != "world" {
		t.Fatalf("expected new column b='world' after ALTER TABLE, got %+v", afterCols[0])
	}

	// Transactional DDL (mirroring GORM's DropColumn table-rebuild in AutoMigrate)
	// must also invalidate readDB's schema cache on Commit.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec("ALTER TABLE wal_ddl_test ADD COLUMN c INTEGER DEFAULT 42").Error
	}); err != nil {
		t.Fatalf("tx alter table: %v", err)
	}
	var afterTxDDL []map[string]any
	if err := db.Raw("SELECT * FROM wal_ddl_test").Scan(&afterTxDDL).Error; err != nil || len(afterTxDDL) != 1 {
		t.Fatalf("select after tx alter: rows=%v err=%v", afterTxDDL, err)
	}
	if afterTxDDL[0]["c"] != int64(42) {
		t.Fatalf("expected new column c=42 after transactional ALTER TABLE, got %+v", afterTxDDL[0])
	}
}

func TestWALPoolReadYourOwnWritesStress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ryow.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	const (
		goroutines = 32
		itersEach  = 25
	)
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < itersEach; i++ {
				id := fmt.Sprintf("prd_ryow_%02d_%03d", worker, i)
				slug := fmt.Sprintf("ryow-%02d-%03d", worker, i)
				name := fmt.Sprintf("Initial-%d-%d", worker, i)
				if err := db.Create(&Product{
					ID:        id,
					Slug:      slug,
					Name:      name,
					Published: true,
				}).Error; err != nil {
					errCh <- fmt.Errorf("create %s: %w", id, err)
					return
				}

				// Immediately read back through db (routed to readDB).
				var got Product
				if err := db.Where("id = ?", id).First(&got).Error; err != nil {
					errCh <- fmt.Errorf("immediate read after create %s: %w", id, err)
					return
				}
				if got.Name != name || got.Slug != slug {
					errCh <- fmt.Errorf("stale create read %s: got (%q,%q) want (%q,%q)", id, got.Name, got.Slug, name, slug)
					return
				}

				// Update via transaction and immediately verify visibility on readDB.
				updatedName := fmt.Sprintf("Updated-%d-%d", worker, i)
				if err := db.Transaction(func(tx *gorm.DB) error {
					return tx.Model(&Product{}).Where("id = ?", id).Update("name", updatedName).Error
				}); err != nil {
					errCh <- fmt.Errorf("tx update %s: %w", id, err)
					return
				}

				var gotUpdated Product
				if err := db.Where("id = ?", id).First(&gotUpdated).Error; err != nil {
					errCh <- fmt.Errorf("immediate read after update %s: %w", id, err)
					return
				}
				if gotUpdated.Name != updatedName {
					errCh <- fmt.Errorf("stale update read %s: got %q want %q", id, gotUpdated.Name, updatedName)
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	var total int64
	if err := db.Model(&Product{}).Count(&total).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if want := int64(goroutines * itersEach); total != want {
		t.Fatalf("total products = %d, want %d", total, want)
	}
}

func TestWALPoolMixedReadWriteZeroBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	const numProducts = 100
	products := make([]Product, numProducts)
	releases := make([]Release, numProducts)
	for i := 0; i < numProducts; i++ {
		pid := fmt.Sprintf("prd_m_%03d", i)
		vid := fmt.Sprintf("var_m_%03d", i)
		rid := fmt.Sprintf("rel_m_%03d", i)
		products[i] = Product{ID: pid, Slug: fmt.Sprintf("mixed-%03d", i), Name: fmt.Sprintf("Mixed %d", i), Published: true}
		releases[i] = Release{ID: rid, VariantID: vid, Version: "1.0.0", Build: int64(i + 1), StoragePath: "uploads/x/app.ipa"}
	}
	if err := db.CreateInBatches(products, 50).Error; err != nil {
		t.Fatalf("seed products: %v", err)
	}
	if err := db.CreateInBatches(releases, 50).Error; err != nil {
		t.Fatalf("seed releases: %v", err)
	}

	const (
		workers  = 64
		opsPerW  = 80
		writeMod = 20 // 5% writes, 95% reads
	)
	var (
		wg         sync.WaitGroup
		readOps    atomic.Int64
		writeOps   atomic.Int64
		busyErrs   atomic.Int64
		otherErrs  atomic.Int64
		firstErrMu sync.Mutex
		firstErr   error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		if isSQLiteBusyErr(err) {
			busyErrs.Add(1)
		} else {
			otherErrs.Add(1)
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < opsPerW; i++ {
				idx := (id*31 + i) % numProducts
				if (id+i)%writeMod == 0 {
					// Realistic download transaction: UPDATE + INSERT event.
					err := db.Transaction(func(tx *gorm.DB) error {
						if err := tx.Exec("UPDATE releases SET download_count = download_count + 1 WHERE id = ?", releases[idx].ID).Error; err != nil {
							return err
						}
						return tx.Create(&Event{
							Type:      "download",
							ProductID: products[idx].ID,
							ReleaseID: releases[idx].ID,
							Status:    "ok",
						}).Error
					})
					if err != nil {
						recordErr(err)
						continue
					}
					writeOps.Add(1)
				} else {
					var p Product
					if err := db.Where("id = ?", products[idx].ID).First(&p).Error; err != nil {
						recordErr(err)
						continue
					}
					readOps.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()

	if busyErrs.Load() != 0 || otherErrs.Load() != 0 {
		t.Fatalf("mixed 64-way stress failed: busy=%d other=%d firstErr=%v", busyErrs.Load(), otherErrs.Load(), firstErr)
	}
	if readOps.Load() == 0 || writeOps.Load() == 0 {
		t.Fatalf("expected both reads and writes: reads=%d writes=%d", readOps.Load(), writeOps.Load())
	}

	var eventCount int64
	if err := db.Model(&Event{}).Count(&eventCount).Error; err != nil {
		t.Fatalf("count events: %v", err)
	}
	if eventCount != writeOps.Load() {
		t.Fatalf("event count = %d, want %d", eventCount, writeOps.Load())
	}
}

func TestWALPoolBackupWithConcurrentReads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "backup_src.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	const seedProducts = 50
	for i := 0; i < seedProducts; i++ {
		if err := db.Create(&Product{
			ID:        fmt.Sprintf("prd_bk_%03d", i),
			Slug:      fmt.Sprintf("bk-%03d", i),
			Name:      fmt.Sprintf("Backup Product %d", i),
			Published: true,
		}).Error; err != nil {
			t.Fatalf("seed product: %v", err)
		}
	}
	events := make([]Event, 4000)
	for i := range events {
		events[i] = Event{
			Type:      "download",
			ProductID: fmt.Sprintf("prd_bk_%03d", i%seedProducts),
			Status:    "ok",
			Extra:     strings.Repeat("x", 128),
		}
	}
	if err := db.CreateInBatches(events, 500).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	stop := make(chan struct{})
	var (
		wg      sync.WaitGroup
		reads   atomic.Int64
		readErr atomic.Value
	)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				var p Product
				pid := fmt.Sprintf("prd_bk_%03d", (id+i)%seedProducts)
				if err := db.Where("id = ?", pid).First(&p).Error; err != nil {
					readErr.CompareAndSwap(nil, err)
					return
				}
				reads.Add(1)
			}
		}(g)
	}

	backupPath := filepath.Join(dir, "snapshot.db")
	if err := db.Exec("VACUUM INTO ?", backupPath).Error; err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("VACUUM INTO failed: %v", err)
	}
	close(stop)
	wg.Wait()

	if v := readErr.Load(); v != nil {
		t.Fatalf("concurrent read during VACUUM INTO failed: %v", v.(error))
	}
	if reads.Load() == 0 {
		t.Fatalf("expected concurrent reads to complete during VACUUM INTO")
	}

	snapDB, err := OpenDB(backupPath)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(snapDB) })
	var snapProducts, snapEvents int64
	if err := snapDB.Model(&Product{}).Count(&snapProducts).Error; err != nil || snapProducts != seedProducts {
		t.Fatalf("snapshot products = %d (want %d), err=%v", snapProducts, seedProducts, err)
	}
	if err := snapDB.Model(&Event{}).Count(&snapEvents).Error; err != nil || snapEvents != int64(len(events)) {
		t.Fatalf("snapshot events = %d (want %d), err=%v", snapEvents, len(events), err)
	}
}

func TestWALPoolHeadOfLineIsolationAndClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hol.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	if err := AutoMigrate(db); err != nil {
		_ = CloseDB(db)
		t.Fatalf("AutoMigrate: %v", err)
	}
	if err := db.Create(&Product{ID: "prd_hol", Slug: "hol", Name: "HOL", Published: true}).Error; err != nil {
		_ = CloseDB(db)
		t.Fatalf("seed product: %v", err)
	}

	// Open a slow cursor on readDB and hold it open while point reads and
	// /healthz-style sqlDB.Ping() run concurrently.
	rows, err := db.Raw("SELECT id, name FROM products").Rows()
	if err != nil {
		_ = CloseDB(db)
		t.Fatalf("open cursor: %v", err)
	}
	defer rows.Close()

	sqlDB, err := db.DB()
	if err != nil {
		_ = CloseDB(db)
		t.Fatalf("db.DB: %v", err)
	}

	const pointReaders = 8
	var wg sync.WaitGroup
	errCh := make(chan error, pointReaders+1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := sqlDB.PingContext(ctx); err != nil {
			errCh <- fmt.Errorf("healthz ping blocked: %w", err)
		}
	}()
	for i := 0; i < pointReaders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var p Product
			if err := db.WithContext(ctx).Where("id = ?", "prd_hol").First(&p).Error; err != nil {
				errCh <- fmt.Errorf("point read blocked: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	pool := walPoolFromDB(db)
	if stats := pool.readDB.Stats(); stats.OpenConnections < 2 {
		t.Fatalf("expected readDB to open >=2 connections concurrently, got %d", stats.OpenConnections)
	}

	// Close cursor before closing DB, then verify CloseDB is idempotent.
	_ = rows.Close()
	if err := CloseDB(db); err != nil {
		t.Fatalf("CloseDB: %v", err)
	}
	if err := CloseDB(db); err != nil {
		t.Fatalf("second CloseDB: %v", err)
	}
}

// --- Benchmarks & Harsh-Condition BEFORE vs AFTER Comparison ---

// openLegacySingleConnDB opens SQLite with the pre-PR OpenDB configuration
// (WAL mode + MaxOpenConns(1) + GORM PrepareStmt) for apples-to-apples
// BEFORE vs AFTER benchmarking.
func openLegacySingleConnDB(dsn string) (*gorm.DB, error) {
	lg := logger.New(nil, logger.Config{LogLevel: logger.Silent})
	params := "_busy_timeout=5000&_synchronous=NORMAL&_cache_size=-64000&_journal_mode=WAL"
	db, err := gorm.Open(sqlite.Open(appendDSNParams(dsn, params)), &gorm.Config{
		PrepareStmt:            true,
		SkipDefaultTransaction: true,
		Logger:                 lg,
	})
	if err != nil {
		return nil, err
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.Exec("PRAGMA temp_store = MEMORY").Error; err != nil {
		return nil, err
	}
	return db, nil
}

func seedRealisticDiskDB(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench_realistic.db")
	db, err := OpenDB(path)
	if err != nil {
		tb.Fatalf("open seed db: %v", err)
	}
	if err := AutoMigrate(db); err != nil {
		_ = CloseDB(db)
		tb.Fatalf("migrate seed db: %v", err)
	}

	const (
		numProducts = 500
		numVariants = 1000
		numReleases = 10000
		numEvents   = 100000
	)
	base := time.Now().Add(-30 * 24 * time.Hour)

	if err := db.Transaction(func(tx *gorm.DB) error {
		products := make([]Product, numProducts)
		for i := 0; i < numProducts; i++ {
			products[i] = Product{
				ID:        fmt.Sprintf("prd_%04d", i),
				Slug:      fmt.Sprintf("product-%04d", i),
				Name:      fmt.Sprintf("Product %04d", i),
				Published: true,
				CreatedAt: base.Add(time.Duration(i) * time.Minute),
			}
		}
		if err := tx.CreateInBatches(products, 250).Error; err != nil {
			return err
		}

		variants := make([]Variant, numVariants)
		for i := 0; i < numVariants; i++ {
			plat := "ios"
			inst := "ipa"
			if i%2 == 1 {
				plat = "android"
				inst = "apk"
			}
			variants[i] = Variant{
				ID:            fmt.Sprintf("var_%04d", i),
				ProductID:     fmt.Sprintf("prd_%04d", i/2),
				Platform:      plat,
				Identifier:    fmt.Sprintf("com.example.p%04d.%s", i/2, plat),
				DisplayName:   fmt.Sprintf("Variant %04d", i),
				InstallerType: inst,
				Published:     true,
				SortOrder:     i % 2,
				CreatedAt:     base.Add(time.Duration(i) * time.Minute),
			}
		}
		if err := tx.CreateInBatches(variants, 250).Error; err != nil {
			return err
		}

		releases := make([]Release, numReleases)
		for i := 0; i < numReleases; i++ {
			releases[i] = Release{
				ID:          fmt.Sprintf("rel_%05d", i),
				VariantID:   fmt.Sprintf("var_%04d", i%numVariants),
				Version:     fmt.Sprintf("1.%d.%d", (i/100)%100, i%100),
				Build:       int64(i + 1),
				StoragePath: fmt.Sprintf("uploads/r%05d/app.bin", i),
				Channel:     "beta",
				CreatedAt:   base.Add(time.Duration(i) * time.Minute),
			}
		}
		if err := tx.CreateInBatches(releases, 500).Error; err != nil {
			return err
		}

		// Bulk insert 100,000 events directly via raw SQL for fast seeding.
		stmt, err := tx.Statement.ConnPool.PrepareContext(
			context.Background(),
			"INSERT INTO events (ts, type, product_id, variant_id, release_id, status, duration_ms, ip, ua, extra) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		)
		if err != nil {
			return err
		}
		defer stmt.Close()
		types := []string{"download", "page_view", "install", "manifest"}
		for i := 0; i < numEvents; i++ {
			if _, err := stmt.Exec(
				base.Add(time.Duration(i)*time.Second),
				types[i%len(types)],
				fmt.Sprintf("prd_%04d", i%numProducts),
				fmt.Sprintf("var_%04d", i%numVariants),
				fmt.Sprintf("rel_%05d", i%numReleases),
				"ok",
				int64(i%500),
				"192.0.2.1",
				"Mozilla/5.0 AOTA-Bench",
				`{"channel":"local","region":"bench"}`,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		_ = CloseDB(db)
		tb.Fatalf("seed realistic db: %v", err)
	}
	if err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		_ = CloseDB(db)
		tb.Fatalf("checkpoint: %v", err)
	}
	if err := CloseDB(db); err != nil {
		tb.Fatalf("close seed db: %v", err)
	}
	return path
}

type latencySummary struct {
	ops      int64
	writeOps int64
	busyErrs int64
	qps      float64
	writeQPS float64
	p50      time.Duration
	p99      time.Duration
	max      time.Duration
}

func summarizeLatencies(durs []time.Duration, elapsed time.Duration, writes, busy int64) latencySummary {
	res := latencySummary{
		ops:      int64(len(durs)),
		writeOps: writes,
		busyErrs: busy,
	}
	if elapsed > 0 {
		res.qps = float64(len(durs)) / elapsed.Seconds()
		res.writeQPS = float64(writes) / elapsed.Seconds()
	}
	if len(durs) == 0 {
		return res
	}
	slices.Sort(durs)
	p := func(pct float64) time.Duration {
		idx := int(math.Ceil(pct*float64(len(durs)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(durs) {
			idx = len(durs) - 1
		}
		return durs[idx]
	}
	res.p50 = p(0.50)
	res.p99 = p(0.99)
	res.max = durs[len(durs)-1]
	return res
}

func runHeadOfLineScenario(b *testing.B, db *gorm.DB, duration time.Duration) latencySummary {
	b.Helper()
	// Warm up point read.
	var warm Product
	if err := db.Where("id = ?", "prd_0001").First(&warm).Error; err != nil {
		b.Fatalf("warmup: %v", err)
	}

	stop := make(chan struct{})
	var scanWG sync.WaitGroup
	scanStarted := make(chan struct{})
	scanWG.Add(1)
	go func() {
		defer scanWG.Done()
		var once sync.Once
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Realistic AOTA admin telemetry scan (mirrors handlers/telemetry.go):
			// scans 50,000 events ordered by ts desc, id desc into Go structs.
			var rawEvs []Event
			once.Do(func() { close(scanStarted) })
			_ = db.Model(&Event{}).Order("ts desc, id desc").Limit(50000).Find(&rawEvs).Error
		}
	}()
	<-scanStarted
	time.Sleep(5 * time.Millisecond)

	const readers = 16
	perWorker := make([][]time.Duration, readers)
	var busy atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(duration)

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			durs := make([]time.Duration, 0, 4096)
			for i := 0; time.Now().Before(deadline); i++ {
				t0 := time.Now()
				var p Product
				err := db.Where("id = ?", fmt.Sprintf("prd_%04d", (worker*17+i)%500)).First(&p).Error
				durs = append(durs, time.Since(t0))
				if err != nil {
					if isSQLiteBusyErr(err) {
						busy.Add(1)
					} else {
						b.Errorf("point read failed: %v", err)
						return
					}
				}
			}
			perWorker[worker] = durs
		}(r)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(stop)
	scanWG.Wait()

	var all []time.Duration
	for _, s := range perWorker {
		all = append(all, s...)
	}
	return summarizeLatencies(all, elapsed, 0, busy.Load())
}

func runPureReadScenario(b *testing.B, db *gorm.DB, workers int, duration time.Duration) latencySummary {
	b.Helper()
	var warm Product
	if err := db.Where("id = ?", "prd_0001").First(&warm).Error; err != nil {
		b.Fatalf("warmup: %v", err)
	}

	perWorker := make([][]time.Duration, workers)
	var busy atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(duration)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			durs := make([]time.Duration, 0, 4096)
			for i := 0; time.Now().Before(deadline); i++ {
				t0 := time.Now()
				var p Product
				err := db.Where("id = ?", fmt.Sprintf("prd_%04d", (worker*29+i)%500)).First(&p).Error
				durs = append(durs, time.Since(t0))
				if err != nil {
					if isSQLiteBusyErr(err) {
						busy.Add(1)
					} else {
						b.Errorf("read failed: %v", err)
						return
					}
				}
			}
			perWorker[worker] = durs
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	var all []time.Duration
	for _, s := range perWorker {
		all = append(all, s...)
	}
	return summarizeLatencies(all, elapsed, 0, busy.Load())
}

func runMixedReadWriteScenario(b *testing.B, db *gorm.DB, workers int, duration time.Duration) latencySummary {
	b.Helper()
	var warm Product
	if err := db.Where("id = ?", "prd_0001").First(&warm).Error; err != nil {
		b.Fatalf("warmup: %v", err)
	}

	perWorker := make([][]time.Duration, workers)
	var writes atomic.Int64
	var busy atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(duration)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			durs := make([]time.Duration, 0, 4096)
			for i := 0; time.Now().Before(deadline); i++ {
				if (worker+i)%20 == 0 {
					// 5% write: transactional download counter + event insert.
					relID := fmt.Sprintf("rel_%05d", (worker*13+i)%10000)
					prodID := fmt.Sprintf("prd_%04d", (worker*13+i)%500)
					err := db.Transaction(func(tx *gorm.DB) error {
						if err := tx.Exec("UPDATE releases SET download_count = download_count + 1 WHERE id = ?", relID).Error; err != nil {
							return err
						}
						return tx.Create(&Event{
							Type:      "download",
							ProductID: prodID,
							ReleaseID: relID,
							Status:    "ok",
						}).Error
					})
					if err != nil {
						if isSQLiteBusyErr(err) {
							busy.Add(1)
						} else {
							b.Errorf("write failed: %v", err)
							return
						}
						continue
					}
					writes.Add(1)
				} else {
					t0 := time.Now()
					var p Product
					err := db.Where("id = ?", fmt.Sprintf("prd_%04d", (worker*29+i)%500)).First(&p).Error
					durs = append(durs, time.Since(t0))
					if err != nil {
						if isSQLiteBusyErr(err) {
							busy.Add(1)
						} else {
							b.Errorf("read failed: %v", err)
							return
						}
					}
				}
			}
			perWorker[worker] = durs
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	var all []time.Duration
	for _, s := range perWorker {
		all = append(all, s...)
	}
	return summarizeLatencies(all, elapsed, writes.Load(), busy.Load())
}

// BenchmarkWALPoolComparison runs an apples-to-apples BEFORE (single-conn
// MaxOpenConns=1) vs AFTER (walSplitPool) harsh-condition benchmark suite on a
// real disk WAL SQLite DB seeded with 500 products, 1,000 variants, 10,000
// releases, and 100,000 events.
//
// Run with: go test -run=^$ -bench=BenchmarkWALPoolComparison -benchtime=1x -v ./internal/store
func BenchmarkWALPoolComparison(b *testing.B) {
	path := seedRealisticDiskDB(b)
	const window = 1500 * time.Millisecond

	openMode := func(mode string) *gorm.DB {
		if mode == "BEFORE_SingleConn" {
			db, err := openLegacySingleConnDB(path)
			if err != nil {
				b.Fatalf("open legacy: %v", err)
			}
			return db
		}
		db, err := OpenDB(path)
		if err != nil {
			b.Fatalf("open walSplitPool: %v", err)
		}
		// Silence slow-query warning spam during intentional 50k-row analytics scan benchmark.
		db.Logger = logger.New(nil, logger.Config{LogLevel: logger.Silent})
		return db
	}

	b.Logf("CPU=%d readConns=%d dataset=(500 products, 1000 variants, 10000 releases, 100000 events)", runtime.NumCPU(), max(4, runtime.NumCPU()))

	b.Run("HeadOfLine_1Scan50k_16Readers", func(b *testing.B) {
		for _, mode := range []string{"BEFORE_SingleConn", "AFTER_WALSplitPool"} {
			b.Run(mode, func(b *testing.B) {
				db := openMode(mode)
				defer CloseDB(db)
				b.ResetTimer()
				res := runHeadOfLineScenario(b, db, window)
				b.StopTimer()
				b.ReportMetric(res.qps, "req/s")
				b.ReportMetric(float64(res.p50.Nanoseconds())/1e3, "p50_us")
				b.ReportMetric(float64(res.p99.Nanoseconds())/1e3, "p99_us")
				b.ReportMetric(float64(res.max.Nanoseconds())/1e3, "max_us")
				b.Logf("[%s] HoL 1x50k-scan + 16 readers: %.0f req/s | p50=%s | p99=%s | max=%s | busy=%d",
					mode, res.qps, res.p50, res.p99, res.max, res.busyErrs)
				if res.busyErrs != 0 {
					b.Fatalf("%s encountered %d SQLITE_BUSY errors", mode, res.busyErrs)
				}
			})
		}
	})

	for _, conc := range []int{1, 16, 64} {
		b.Run(fmt.Sprintf("PureReads_%dGoroutines", conc), func(b *testing.B) {
			for _, mode := range []string{"BEFORE_SingleConn", "AFTER_WALSplitPool"} {
				b.Run(mode, func(b *testing.B) {
					db := openMode(mode)
					defer CloseDB(db)
					b.ResetTimer()
					res := runPureReadScenario(b, db, conc, window)
					b.StopTimer()
					b.ReportMetric(res.qps, "req/s")
					b.ReportMetric(float64(res.p50.Nanoseconds())/1e3, "p50_us")
					b.ReportMetric(float64(res.p99.Nanoseconds())/1e3, "p99_us")
					b.Logf("[%s] Pure reads (%dG): %.0f req/s | p50=%s | p99=%s | busy=%d",
						mode, conc, res.qps, res.p50, res.p99, res.busyErrs)
				})
			}
		})
	}

	for _, conc := range []int{16, 64} {
		b.Run(fmt.Sprintf("Mixed95R5W_%dGoroutines", conc), func(b *testing.B) {
			for _, mode := range []string{"BEFORE_SingleConn", "AFTER_WALSplitPool"} {
				b.Run(mode, func(b *testing.B) {
					db := openMode(mode)
					defer CloseDB(db)
					b.ResetTimer()
					res := runMixedReadWriteScenario(b, db, conc, window)
					b.StopTimer()
					b.ReportMetric(res.qps, "read_req/s")
					b.ReportMetric(res.writeQPS, "write_tx/s")
					b.ReportMetric(float64(res.p50.Nanoseconds())/1e3, "read_p50_us")
					b.ReportMetric(float64(res.p99.Nanoseconds())/1e3, "read_p99_us")
					b.Logf("[%s] Mixed 95R/5W (%dG): read=%.0f req/s (p50=%s, p99=%s) | write=%.0f tx/s | busy=%d",
						mode, conc, res.qps, res.p50, res.p99, res.writeQPS, res.busyErrs)
					if res.busyErrs != 0 {
						b.Fatalf("%s encountered %d SQLITE_BUSY errors", mode, res.busyErrs)
					}
				})
			}
		})
	}
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}
