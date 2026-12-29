package store

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func listD1MigrationFiles(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "..", "deploy", "cloudflare", "migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(files)
	if len(files) == 0 {
		t.Fatalf("no .sql migrations found in %s", dir)
	}
	return files
}

func execSQLFile(t *testing.T, db *gorm.DB, path string) {
	t.Helper()
	ddlBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cleaned strings.Builder
	for _, line := range strings.Split(string(ddlBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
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
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("execute statement from %s failed:\n%s\nerr: %v", filepath.Base(path), stmt, err)
		}
	}
}

var multiSpaceRe = regexp.MustCompile(`\s+`)

func normalizeIndexSQL(raw string) string {
	s := strings.ReplaceAll(raw, "`", "")
	s = strings.ReplaceAll(s, `"`, "")
	s = strings.ReplaceAll(s, " ,", ",")
	s = strings.ReplaceAll(s, ", ", ",")
	s = strings.ReplaceAll(s, "( ", "(")
	s = strings.ReplaceAll(s, " )", ")")
	s = multiSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
	return strings.ToLower(s)
}

type sqliteIndexMeta struct {
	Name    string
	TblName string
	SQL     string
}

func loadUserIndexes(t *testing.T, db *gorm.DB) map[string]sqliteIndexMeta {
	t.Helper()
	var rows []sqliteIndexMeta
	const q = "SELECT name, tbl_name, COALESCE(sql, '') AS sql FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex_%' ORDER BY name"
	if err := db.Raw(q).Scan(&rows).Error; err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	out := make(map[string]sqliteIndexMeta, len(rows))
	for _, r := range rows {
		out[r.Name] = r
	}
	return out
}

// TestD1MigrationSchemaMatchesAutoMigrate prevents drift between Go GORM models
// (plus reconcileSchemaIndexes) and deploy/cloudflare/migrations/*.sql across
// tables, columns, and index definitions.
func TestD1MigrationSchemaMatchesAutoMigrate(t *testing.T) {
	gormDB, err := OpenDB(filepath.Join(t.TempDir(), "gorm.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(gormDB); err != nil {
		t.Fatal(err)
	}

	d1DB, err := OpenDB(filepath.Join(t.TempDir(), "d1.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range listD1MigrationFiles(t) {
		execSQLFile(t, d1DB, f)
	}

	var gormTables, d1Tables []string
	const tableSQL = "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name"
	if err := gormDB.Raw(tableSQL).Scan(&gormTables).Error; err != nil {
		t.Fatal(err)
	}
	if err := d1DB.Raw(tableSQL).Scan(&d1Tables).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gormTables, d1Tables) {
		t.Fatalf("tables mismatch:\n  gorm: %v\n  d1:   %v", gormTables, d1Tables)
	}
	for _, tbl := range gormTables {
		var gormCols, d1Cols []string
		q := "SELECT name FROM pragma_table_info('" + strings.ReplaceAll(tbl, "'", "''") + "') ORDER BY name"
		if err := gormDB.Raw(q).Scan(&gormCols).Error; err != nil {
			t.Fatal(err)
		}
		if err := d1DB.Raw(q).Scan(&d1Cols).Error; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(gormCols, d1Cols) {
			t.Errorf("table %s columns mismatch:\n  gorm: %v\n  d1:   %v", tbl, gormCols, d1Cols)
		}
	}

	gormIdxs := loadUserIndexes(t, gormDB)
	d1Idxs := loadUserIndexes(t, d1DB)

	var gormNames, d1Names []string
	for k := range gormIdxs {
		gormNames = append(gormNames, k)
	}
	for k := range d1Idxs {
		d1Names = append(d1Names, k)
	}
	slices.Sort(gormNames)
	slices.Sort(d1Names)
	if !slices.Equal(gormNames, d1Names) {
		var onlyGorm, onlyD1 []string
		for _, k := range gormNames {
			if _, ok := d1Idxs[k]; !ok {
				onlyGorm = append(onlyGorm, k)
			}
		}
		for _, k := range d1Names {
			if _, ok := gormIdxs[k]; !ok {
				onlyD1 = append(onlyD1, k)
			}
		}
		t.Fatalf("indexes mismatch:\n  only in gorm: %v\n  only in d1:   %v", onlyGorm, onlyD1)
	}
	for _, name := range gormNames {
		g := gormIdxs[name]
		d := d1Idxs[name]
		if g.TblName != d.TblName || normalizeIndexSQL(g.SQL) != normalizeIndexSQL(d.SQL) {
			t.Errorf("index %s definition mismatch:\n  gorm: %s\n  d1:   %s", name, g.SQL, d.SQL)
		}
	}
}

// TestAutoMigrateUpgradesLegacySchemaAndIsIdempotent seeds a database from the
// pre-upgrade v0.11.0 DDL (0001_init.sql), inserts rows across every affected
// table, runs AutoMigrate twice, and verifies zero row loss, all legacy
// poisoned/superseded/redundant indexes dropped, and all new indexes present.
func TestAutoMigrateUpgradesLegacySchemaAndIsIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	initSQL := filepath.Join("..", "..", "deploy", "cloudflare", "migrations", "0001_init.sql")
	execSQLFile(t, db, initSQL)

	beforeIdxs := loadUserIndexes(t, db)
	for _, legacy := range legacyDroppedIndexes {
		if _, ok := beforeIdxs[legacy]; !ok {
			t.Fatalf("expected legacy index %s in 0001_init.sql", legacy)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := db.Create(&Product{ID: "prd_u1", Slug: "upgrade-app", Name: "Upgrade App", Published: true, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Variant{ID: "var_u1", ProductID: "prd_u1", Platform: "ios", Identifier: "com.upgrade.ios", Published: true, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Release{ID: "rel_u1", AppID: "app_u1", VariantID: "var_u1", Version: "1.0.0", Build: 10, DownloadCount: 42, LANOnly: false, CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Release{ID: "rel_u2", AppID: "app_u1", VariantID: "var_u1", Version: "1.0.1", Build: 11, DownloadCount: 7, LANOnly: true, SHA256: "abc", SizeBytes: 1234, CreatedAt: now.Add(time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Event{Ts: now, Type: "download", ProductID: "prd_u1", VariantID: "var_u1", ReleaseID: "rel_u1", Status: "failed", ErrorCode: "SIGN_TIMEOUT"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&IOSDevice{ID: "dev_u1", UDID: "00008130-ABCD1234", DeviceName: "iPhone", AppleRegistered: false, CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&DeviceAppBinding{ID: "bind_u1", DeviceID: "dev_u1", UDID: "00008130-ABCD1234", VariantID: "var_u1", CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&UDIDNonce{Nonce: "nonce_u1", VariantID: "var_u1", BrowserTokenHash: "tokhash", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&UploadSession{ID: "upl_u1", ProductID: "prd_u1", VariantID: "var_u1", ReleaseID: "rel_u3", Status: "uploading", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}

	// Run AutoMigrate twice (upgrade + idempotent restart).
	for pass := 1; pass <= 2; pass++ {
		if err := AutoMigrate(db); err != nil {
			t.Fatalf("AutoMigrate pass %d: %v", pass, err)
		}
		afterIdxs := loadUserIndexes(t, db)
		for _, dropped := range legacyDroppedIndexes {
			if _, ok := afterIdxs[dropped]; ok {
				t.Fatalf("pass %d: legacy index %s should have been dropped", pass, dropped)
			}
		}
		wantNew := []string{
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
		for _, want := range wantNew {
			if _, ok := afterIdxs[want]; !ok {
				t.Fatalf("pass %d: expected index %s to exist", pass, want)
			}
		}
	}

	// Verify all rows survived intact.
	checkCount := func(table string, want int64) {
		t.Helper()
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("table %s count = %d, want %d", table, got, want)
		}
	}
	checkCount("products", 1)
	checkCount("variants", 1)
	checkCount("releases", 2)
	checkCount("events", 1)
	checkCount("ios_devices", 1)
	checkCount("device_app_bindings", 1)
	checkCount("ud_id_nonces", 1)
	checkCount("upload_sessions", 1)

	var dev IOSDevice
	if err := db.Where("LOWER(ud_id) = LOWER(?)", "00008130-abcd1234").First(&dev).Error; err != nil {
		t.Fatalf("case-insensitive UDID lookup after upgrade failed: %v", err)
	}
	if dev.ID != "dev_u1" {
		t.Fatalf("got device %s, want dev_u1", dev.ID)
	}
}

// TestSchemaIndexQueryPlans asserts EXPLAIN QUERY PLAN for every target query
// after AutoMigrate to guard against query-plan regressions (such as temp
// B-tree sorts, full table scans, or poisoned low-cardinality index selection).
func TestSchemaIndexQueryPlans(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "plans.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	explain := func(sql string, args ...any) string {
		t.Helper()
		rows, err := sqlDB.Query("EXPLAIN QUERY PLAN "+sql, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed for %s: %v", sql, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, " | ")
	}

	cases := []struct {
		name      string
		sql       string
		args      []any
		mustHave  []string
		forbidAny []string
	}{
		{
			name:      "ProductLatest (lan_only=0)",
			sql:       "SELECT releases.* FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published = 1 AND variants.platform = ? AND releases.lan_only = 0 ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
			args:      []any{"prd_1", "macos"},
			mustHave:  []string{"idx_variants_prod_plat_pub_sort", "idx_releases_var_lan_build_created"},
			forbidAny: []string{"idx_releases_lan_only", "idx_variants_plat_created"},
		},
		{
			name:      "ProductLatest (Go NOT lan_only)",
			sql:       "SELECT releases.* FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published AND variants.platform = ? AND NOT releases.lan_only ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
			args:      []any{"prd_1", "macos"},
			mustHave:  []string{"idx_variants_prod_plat_pub_sort", "(variant_id=?)"},
			forbidAny: []string{"idx_releases_lan_only", "idx_variants_plat_created"},
		},
		{
			name:      "SparkleAppcast variants lookup",
			sql:       "SELECT * FROM variants WHERE product_id = ? AND platform = ? AND published = ? ORDER BY sort_order asc, created_at asc",
			args:      []any{"prd_1", "macos", true},
			mustHave:  []string{"idx_variants_prod_plat_pub_sort"},
			forbidAny: []string{"USE TEMP B-TREE", "idx_variants_plat_created"},
		},
		{
			name:      "SparkleAppcast (single variant)",
			sql:       "SELECT * FROM releases WHERE variant_id IN (?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
			args:      []any{"var_1", false},
			mustHave:  []string{"idx_releases_var_lan_build_created"},
			forbidAny: []string{"idx_releases_lan_only", "USE TEMP B-TREE"},
		},
		{
			name:      "SparkleAppcast (multi variant)",
			sql:       "SELECT * FROM releases WHERE variant_id IN (?, ?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
			args:      []any{"var_1", "var_2", false},
			mustHave:  []string{"idx_releases_var_lan_build_created"},
			forbidAny: []string{"idx_releases_lan_only"},
		},
		{
			name:      "LANCacheLANOnly partial covering index",
			sql:       "SELECT id, sha256, size_bytes FROM releases WHERE lan_only AND id > ? ORDER BY id LIMIT 500",
			args:      []any{""},
			mustHave:  []string{"COVERING INDEX idx_releases_lan_only_active"},
			forbidAny: []string{"USE TEMP B-TREE", "sqlite_autoindex_releases_1"},
		},
		{
			name:      "AdminListEvents?status=failed",
			sql:       "SELECT * FROM events WHERE status = ? ORDER BY ts desc LIMIT 100 OFFSET 0",
			args:      []any{"failed"},
			mustHave:  []string{"idx_events_status_ts"},
			forbidAny: []string{"USE TEMP B-TREE"},
		},
		{
			name:      "AdminListEvents?error_code=SIGN_TIMEOUT",
			sql:       "SELECT * FROM events WHERE error_code = ? ORDER BY ts desc LIMIT 100 OFFSET 0",
			args:      []any{"SIGN_TIMEOUT"},
			mustHave:  []string{"idx_events_error_code_ts"},
			forbidAny: []string{"USE TEMP B-TREE"},
		},
		{
			name:      "AdminListIOSDevices?unregistered=true",
			sql:       "SELECT * FROM ios_devices WHERE ios_devices.apple_registered = ? ORDER BY ios_devices.created_at desc LIMIT 100 OFFSET 0",
			args:      []any{false},
			mustHave:  []string{"idx_ios_devices_reg_created"},
			forbidAny: []string{"USE TEMP B-TREE", "SCAN ios_devices"},
		},
		{
			name:      "UDIDCallback LOWER(ud_id) lookup",
			sql:       "SELECT * FROM ios_devices WHERE LOWER(ud_id) = LOWER(?) LIMIT 1",
			args:      []any{"00008130-abcd"},
			mustHave:  []string{"idx_ios_devices_ud_id_lower"},
			forbidAny: []string{"SCAN ios_devices"},
		},
		{
			name:      "releasesMissingDevices",
			sql:       "SELECT * FROM releases WHERE variant_id = ? ORDER BY created_at DESC LIMIT 1",
			args:      []any{"var_1"},
			mustHave:  []string{"idx_releases_var_created"},
			forbidAny: []string{"USE TEMP B-TREE"},
		},
		{
			name:      "Webhook pending releases",
			sql:       "SELECT * FROM releases WHERE variant_id IN (?, ?) AND created_at > ? ORDER BY created_at",
			args:      []any{"var_1", "var_2", time.Now()},
			mustHave:  []string{"idx_releases_var_created"},
			forbidAny: []string{"idx_releases_variant_id"},
		},
		{
			name:      "AdminListProducts SUM(download_count) covering",
			sql:       "SELECT variant_id, SUM(download_count) FROM releases WHERE variant_id IN (?, ?) GROUP BY variant_id",
			args:      []any{"var_1", "var_2"},
			mustHave:  []string{"COVERING INDEX idx_releases_var_dl"},
			forbidAny: []string{"USE TEMP B-TREE"},
		},
		{
			name:      "AppDetailJSON",
			sql:       "SELECT * FROM releases WHERE app_id = ? ORDER BY build desc, created_at desc LIMIT 10",
			args:      []any{"app_1"},
			mustHave:  []string{"idx_releases_app_build_created"},
			forbidAny: []string{"USE TEMP B-TREE"},
		},
		{
			name:      "expireDirectUploads stale uploading",
			sql:       "SELECT * FROM upload_sessions WHERE status = ? AND created_at < ?",
			args:      []any{"uploading", time.Now()},
			mustHave:  []string{"idx_upload_sessions_status_created"},
			forbidAny: []string{"SCAN upload_sessions"},
		},
		{
			name:      "expireDirectUploads prune finished",
			sql:       "DELETE FROM upload_sessions WHERE status IN (?, ?) AND updated_at < ?",
			args:      []any{"done", "failed", time.Now()},
			mustHave:  []string{"idx_upload_sessions_status_updated"},
			forbidAny: []string{"SCAN upload_sessions"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explain(tc.sql, tc.args...)
			for _, want := range tc.mustHave {
				if !strings.Contains(plan, want) {
					t.Errorf("plan %q missing %q", plan, want)
				}
			}
			for _, bad := range tc.forbidAny {
				if strings.Contains(plan, bad) {
					t.Errorf("plan %q unexpectedly contains %q", plan, bad)
				}
			}
		})
	}
}
