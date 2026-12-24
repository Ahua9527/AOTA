package handlers

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/store"
)

func TestSnapshotDatabaseWritesGzippedCopy(t *testing.T) {
	db := openAdminProductsTestDB(t)
	if err := db.Create(&store.Product{ID: "prd_snap", Slug: "snap", Name: "Snap"}).Error; err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "aota.db.gz")
	if err := snapshotDatabase(db, filepath.Join(dir, "aota.db"), archive); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("archive is not gzip: %v", err)
	}
	restored := filepath.Join(dir, "restored.db")
	out, err := os.Create(restored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	out.Close()

	copyDB, err := gorm.Open(sqlite.Open(restored), &gorm.Config{})
	if err != nil {
		t.Fatalf("open restored copy: %v", err)
	}
	var p store.Product
	if err := copyDB.Where("id = ?", "prd_snap").First(&p).Error; err != nil || p.Name != "Snap" {
		t.Fatalf("restored copy lacks the product: %+v %v", p, err)
	}
}

func TestBackupKeysToDeleteKeepsNewest(t *testing.T) {
	keys := []string{
		"backups/aota-20261203T000000Z.db.gz",
		"backups/aota-20261201T000000Z.db.gz",
		"backups/aota-20261200T000000Z.json.gz",
		"backups/aota-notes.txt",
		"backups/aota-20261202T000000Z.json.gz",
		"uploads/aota-20261101T000000Z.db.gz",
	}
	got := backupKeysToDelete(keys, 2)
	if want := []string{"backups/aota-20261200T000000Z.json.gz", "backups/aota-20261201T000000Z.db.gz"}; !slices.Equal(got, want) {
		t.Fatalf("delete = %v, want %v", got, want)
	}
	if got := backupKeysToDelete(keys, 4); got != nil {
		t.Fatalf("keep 4 of 4 deleted %v", got)
	}
}

func TestSnapshotLogicalJSONWritesGzippedSnapshot(t *testing.T) {
	db := openAdminProductsTestDB(t)
	if err := db.Create(&store.Product{ID: "prd_json", Slug: "json-app", Name: "JSON App"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.ResignJob{ID: "rsj_json", ReleaseID: "rel_1", VariantID: "var_1", Status: "pending"}).Error; err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "aota.json.gz")
	if err := snapshotLogicalJSON(db, archive); err != nil {
		t.Fatalf("snapshotLogicalJSON: %v", err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	defer zr.Close()
	var doc struct {
		Version int `json:"version"`
		Tables  struct {
			Products   []store.Product   `json:"products"`
			ResignJobs []store.ResignJob `json:"resign_jobs"`
		} `json:"tables"`
	}
	if err := json.NewDecoder(zr).Decode(&doc); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if doc.Version != 1 || len(doc.Tables.Products) != 1 || doc.Tables.Products[0].ID != "prd_json" || len(doc.Tables.ResignJobs) != 1 {
		t.Fatalf("unexpected logical snapshot: %+v", doc)
	}
}
