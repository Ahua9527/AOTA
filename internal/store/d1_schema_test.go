package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestD1MigrationSchemaMatchesAutoMigrate prevents drift between Go GORM models
// and deploy/cloudflare/migrations/0001_init.sql.
func TestD1MigrationSchemaMatchesAutoMigrate(t *testing.T) {
	gormDB, err := OpenDB(filepath.Join(t.TempDir(), "gorm.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(gormDB); err != nil {
		t.Fatal(err)
	}

	sqlPath := filepath.Join("..", "..", "deploy", "cloudflare", "migrations", "0001_init.sql")
	ddlBytes, err := os.ReadFile(sqlPath)
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}
	d1DB, err := OpenDB(filepath.Join(t.TempDir(), "d1.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, rawStmt := range strings.Split(string(ddlBytes), ";") {
		stmt := strings.TrimSpace(rawStmt)
		if stmt == "" {
			continue
		}
		if err := d1DB.Exec(stmt).Error; err != nil {
			t.Fatalf("execute statement from 0001_init.sql failed:\n%s\nerr: %v", stmt, err)
		}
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
}
