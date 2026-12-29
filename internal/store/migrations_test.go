package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm/clause"
)

func TestComputeSchemaFingerprintDeterminismAndSensitivity(t *testing.T) {
	base, err := computeSchemaFingerprint(migratedModels(), schemaMigrationVersion)
	if err != nil {
		t.Fatalf("computeSchemaFingerprint: %v", err)
	}
	if !strings.HasPrefix(base, schemaMigrationVersion+":") || len(base) != len(schemaMigrationVersion)+1+64 {
		t.Fatalf("unexpected fingerprint format: %q", base)
	}

	// Must be 100% deterministic across repeated invocations.
	for i := 0; i < 50; i++ {
		got, err := computeSchemaFingerprint(migratedModels(), schemaMigrationVersion)
		if err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
		if got != base {
			t.Fatalf("non-deterministic fingerprint on iter %d: %q != %q", i, got, base)
		}
	}

	// Reordering model slice must produce the exact same fingerprint.
	reversed := migratedModels()
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	gotRev, err := computeSchemaFingerprint(reversed, schemaMigrationVersion)
	if err != nil || gotRev != base {
		t.Fatalf("reordered models changed fingerprint: got %q want %q err=%v", gotRev, base, err)
	}

	// Changing migration logic version must change fingerprint.
	v2, err := computeSchemaFingerprint(migratedModels(), "v2")
	if err != nil || v2 == base {
		t.Fatalf("version bump did not change fingerprint: v1=%q v2=%q err=%v", base, v2, err)
	}

	// Changing a model column, size, nullability, default, or index must change fingerprint.
	type sampleBase struct {
		ID   string `gorm:"primaryKey;size:64"`
		Name string `gorm:"size:128;index"`
	}
	type sampleAddedCol struct {
		ID    string `gorm:"primaryKey;size:64"`
		Name  string `gorm:"size:128;index"`
		Extra string `gorm:"size:64"`
	}
	type sampleChangedSize struct {
		ID   string `gorm:"primaryKey;size:64"`
		Name string `gorm:"size:255;index"`
	}
	type sampleChangedIndex struct {
		ID   string `gorm:"primaryKey;size:64"`
		Name string `gorm:"size:128;uniqueIndex"`
	}
	type sampleChangedDefault struct {
		ID   string `gorm:"primaryKey;size:64"`
		Name string `gorm:"size:128;index;default:anon"`
	}
	type sampleNotNull struct {
		ID   string `gorm:"primaryKey;size:64"`
		Name string `gorm:"size:128;index;not null"`
	}

	fpBase, err := computeSchemaFingerprint([]any{&sampleBase{}}, "v1")
	if err != nil {
		t.Fatal(err)
	}
	for name, model := range map[string]any{
		"added_col":       &sampleAddedCol{},
		"changed_size":    &sampleChangedSize{},
		"changed_index":   &sampleChangedIndex{},
		"changed_default": &sampleChangedDefault{},
		"not_null":        &sampleNotNull{},
	} {
		fp, err := computeSchemaFingerprint([]any{model}, "v1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fp == fpBase {
			t.Fatalf("%s did not change fingerprint (%q)", name, fp)
		}
	}
}

func TestAutoMigrateFastSkipQueryCountsSQLiteAndD1(t *testing.T) {
	t.Run("SQLite empty migrated DB uses 1 SQL", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fast_empty.db")
		db, counter := openCountingSQLite(t, path)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		counter.Store(0)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if got := counter.Load(); got != 1 {
			t.Fatalf("expected 1 SQL on fast-skip restart, got %d", got)
		}
	})

	t.Run("SQLite migrated legacy DB uses 2 SQL", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fast_legacy.db")
		db, counter := openCountingSQLite(t, path)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		seedHugeLegacyDB(t, db, 50, 5, 20, 100)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		counter.Store(0)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if got := counter.Load(); got != 2 {
			t.Fatalf("expected 2 SQL on migrated legacy restart, got %d", got)
		}
	})

	t.Run("D1 empty migrated DB uses 1 HTTP RTT", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "d1_fast_empty.db")
		mock := newBenchMockD1(t, path)
		db := mock.openGorm(t)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		mock.requests.Store(0)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if got := mock.requests.Load(); got != 1 {
			t.Fatalf("expected 1 HTTP RTT on D1 fast-skip restart, got %d", got)
		}
	})

	t.Run("D1 migrated legacy DB uses 2 HTTP RTTs", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "d1_fast_legacy.db")
		seedDB, _ := openCountingSQLite(t, path)
		if err := AutoMigrate(seedDB); err != nil {
			t.Fatal(err)
		}
		seedHugeLegacyDB(t, seedDB, 30, 5, 10, 50)
		if err := AutoMigrate(seedDB); err != nil {
			t.Fatal(err)
		}
		sqlSeed, _ := seedDB.DB()
		_ = sqlSeed.Close()

		mock := newBenchMockD1(t, path)
		db := mock.openGorm(t)
		mock.requests.Store(0)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if got := mock.requests.Load(); got != 2 {
			t.Fatalf("expected 2 HTTP RTTs on D1 migrated legacy restart, got %d", got)
		}
	})
}

func TestAutoMigrateSchemaDriftTriggersFullMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drift.db")
	db, counter := openCountingSQLite(t, path)
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	wantFP, err := currentSchemaFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	var saved ServerKey
	if err := db.Where("name = ?", schemaFingerprintKey).Take(&saved).Error; err != nil {
		t.Fatalf("expected saved schema_fingerprint: %v", err)
	}
	if string(saved.Value) != wantFP {
		t.Fatalf("saved fingerprint = %q, want %q", string(saved.Value), wantFP)
	}

	// Simulate schema drift: alter stored fingerprint AND drop an index to verify
	// full AutoMigrate actually runs and repairs the schema.
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ServerKey{
		Name:  schemaFingerprintKey,
		Value: []byte("v0:stale-fingerprint"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("DROP INDEX idx_products_published").Error; err != nil {
		t.Fatalf("drop index: %v", err)
	}

	counter.Store(0)
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate after drift: %v", err)
	}
	if counter.Load() < 50 {
		t.Fatalf("expected full AutoMigrate after fingerprint mismatch, only ran %d SQL", counter.Load())
	}

	// Index must be recreated and fingerprint restored.
	var idxCount int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_products_published'").Scan(&idxCount).Error; err != nil || idxCount != 1 {
		t.Fatalf("expected idx_products_published to be restored, count=%d err=%v", idxCount, err)
	}
	if err := db.Where("name = ?", schemaFingerprintKey).Take(&saved).Error; err != nil || string(saved.Value) != wantFP {
		t.Fatalf("fingerprint after repair = %q (err=%v), want %q", string(saved.Value), err, wantFP)
	}

	// Next restart fast-skips again in 1 SQL.
	counter.Store(0)
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	if got := counter.Load(); got != 1 {
		t.Fatalf("expected 1 SQL after repair, got %d", got)
	}
}

func TestAutoMigrateFastSkipRestoresMissingDefaultSettingsAndRollbackCleanups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safety.db")
	db, counter := openCountingSQLite(t, path)
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	// Deleting default SystemSettings must trigger repair even when fingerprint matches.
	if err := db.Exec("DELETE FROM system_settings WHERE id = 'default'").Error; err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	var settings SystemSettings
	if err := db.Where("id = ?", "default").First(&settings).Error; err != nil {
		t.Fatalf("default settings not restored: %v", err)
	}

	// Rollback scenario: legacy object_cleanups table created while fingerprint already matches.
	if err := db.Exec("CREATE TABLE object_cleanups (object_key text PRIMARY KEY, created_at datetime)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO object_cleanups (object_key, created_at) VALUES (?, ?)", "uploads/rollback-obj", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	counter.Store(0)
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	// Must skip full GORM AutoMigrate (<< 155 SQL) while still importing object_cleanups.
	if got := counter.Load(); got > 20 {
		t.Fatalf("expected fast-skip + importObjectCleanups only, got %d SQL", got)
	}
	var count int64
	if err := db.Model(&ObjectCleanup{}).Where("object_key = ?", "uploads/rollback-obj").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("rollback untargeted cleanup not imported: count=%d err=%v", count, err)
	}
}

func TestMigrateLegacyAppsEdgeCasesAndD1ParamLimit(t *testing.T) {
	t.Run("duplicate names, empty slug fix, CE5 unpublished, orphaned releases", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy_edges.db")
		db, counter := openCountingSQLite(t, path)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}

		// Pre-existing modern product taking slug "shared-app" and "shared-app-2".
		if err := db.Create(&Product{ID: "prd_existing_1", Slug: "shared-app", Name: "Shared App"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&Product{ID: "prd_existing_2", Slug: "shared-app-2", Name: "Shared App 2"}).Error; err != nil {
			t.Fatal(err)
		}
		// Pre-existing migrated product with empty slug whose Name was edited by admin.
		emptySlugLegacy := "app_empty_slug"
		if err := db.Create(&App{ID: emptySlugLegacy, Name: "Shared App", Platform: "android", ApplicationID: "com.example.empty", Published: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Select("*").Create(&Product{ID: "prd_empty_slug", Slug: "", Name: "Admin Custom Name", Published: false, LegacyAppID: &emptySlugLegacy}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&Product{}).Where("id = ?", "prd_empty_slug").Update("published", false).Error; err != nil {
			t.Fatal(err)
		}

		// 65 legacy apps (crosses SQLite batch size of 50), half unpublished, all named "Shared App".
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("app_dup_%03d", i)
			pub := i%2 == 0
			app := App{ID: id, Name: "Shared App", Platform: "ios", BundleID: fmt.Sprintf("com.example.dup%03d", i), Published: pub}
			if err := db.Select("*").Create(&app).Error; err != nil {
				t.Fatal(err)
			}
			if !pub {
				if err := db.Model(&app).Update("published", false).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Create(&Release{ID: fmt.Sprintf("rel_dup_%03d", i), AppID: id, Version: "1.0.0", Build: 1}).Error; err != nil {
				t.Fatal(err)
			}
		}

		// Orphaned release/binding/nonce whose app_id does not exist in apps.
		if err := db.Create(&Release{ID: "rel_orphan", AppID: "app_deleted_long_ago", Version: "0.1.0", Build: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&DeviceAppBinding{ID: "bind_orphan", AppID: "app_deleted_long_ago", UDID: "u1"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&UDIDNonce{Nonce: "nonce_orphan", AppID: "app_deleted_long_ago"}).Error; err != nil {
			t.Fatal(err)
		}

		if err := AutoMigrate(db); err != nil {
			t.Fatalf("AutoMigrate legacy batch: %v", err)
		}

		// Verify empty slug product got a non-empty unique slug without losing admin edits.
		var fixed Product
		if err := db.Where("id = ?", "prd_empty_slug").First(&fixed).Error; err != nil {
			t.Fatal(err)
		}
		if fixed.Slug == "" || fixed.Name != "Admin Custom Name" || fixed.Published {
			t.Fatalf("unexpected fixed product: %+v", fixed)
		}

		// Verify all 65 apps got unique slugs, correct Published state, and backfilled releases.
		seenSlugs := map[string]bool{}
		var allProds []Product
		if err := db.Find(&allProds).Error; err != nil {
			t.Fatal(err)
		}
		for _, p := range allProds {
			if p.Slug == "" || seenSlugs[p.Slug] {
				t.Fatalf("invalid or duplicate slug %q on product %s", p.Slug, p.ID)
			}
			seenSlugs[p.Slug] = true
		}
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("app_dup_%03d", i)
			wantPub := i%2 == 0
			var p Product
			var v Variant
			var r Release
			if err := db.Where("legacy_app_id = ?", id).First(&p).Error; err != nil {
				t.Fatalf("missing product for %s: %v", id, err)
			}
			if err := db.Where("legacy_app_id = ?", id).First(&v).Error; err != nil {
				t.Fatalf("missing variant for %s: %v", id, err)
			}
			if p.Published != wantPub || v.Published != wantPub {
				t.Fatalf("CE5 mismatch on %s: want=%v prod=%v var=%v", id, wantPub, p.Published, v.Published)
			}
			if err := db.Where("id = ?", fmt.Sprintf("rel_dup_%03d", i)).First(&r).Error; err != nil {
				t.Fatal(err)
			}
			if r.VariantID != v.ID {
				t.Fatalf("release %s variant_id=%q want %q", r.ID, r.VariantID, v.ID)
			}
		}

		// Orphaned rows must stay untouched AND must NOT prevent fast-skip (2 SQL) on next restart!
		var orphanRel Release
		if err := db.Where("id = ?", "rel_orphan").First(&orphanRel).Error; err != nil || orphanRel.VariantID != "" {
			t.Fatalf("orphan release modified: %+v err=%v", orphanRel, err)
		}
		counter.Store(0)
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if got := counter.Load(); got != 2 {
			t.Fatalf("expected 2 SQL with orphaned rows present, got %d", got)
		}

		// Late-inserted legacy release for an already-migrated app is still backfilled!
		if err := db.Create(&Release{ID: "rel_late", AppID: "app_dup_000", Version: "1.1.0", Build: 2}).Error; err != nil {
			t.Fatal(err)
		}
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		var lateRel Release
		if err := db.Where("id = ?", "rel_late").First(&lateRel).Error; err != nil || lateRel.VariantID == "" {
			t.Fatalf("late legacy release not backfilled: %+v err=%v", lateRel, err)
		}
	})

	t.Run("D1 legacy batch stays within Cloudflare 100 bind-parameter limit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "d1_param_limit.db")
		mock := newBenchMockD1(t, path)
		mock.maxParams = 100

		db := mock.openGorm(t)
		if err := AutoMigrate(db); err != nil {
			t.Fatalf("initial D1 AutoMigrate: %v", err)
		}
		for i := 0; i < 15; i++ {
			id := fmt.Sprintf("d1_app_%02d", i)
			if err := db.Select("*").Create(&App{
				ID: id, Name: fmt.Sprintf("D1 App %02d", i), Platform: "ios",
				BundleID: fmt.Sprintf("com.example.d1.%02d", i), Published: i%2 == 0,
			}).Error; err != nil {
				t.Fatalf("seed app %s: %v", id, err)
			}
		}
		if err := AutoMigrate(db); err != nil {
			t.Fatalf("D1 legacy batch migration exceeded param limit or failed: %v", err)
		}
		var count int64
		if err := db.Model(&Product{}).Count(&count).Error; err != nil || count != 15 {
			t.Fatalf("expected 15 migrated products on D1, got %d err=%v", count, err)
		}
	})
}

func TestAutoMigrateFastSkipWithOpenDBWALSplitPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal_automigrate.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db) })

	if walPoolFromDB(db) == nil {
		t.Fatalf("expected file-backed OpenDB to use walSplitPool")
	}

	// First AutoMigrate on fresh WAL split pool.
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("initial AutoMigrate: %v", err)
	}
	// Second AutoMigrate fast-skips via readDB on the same pool.
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("fast-skip AutoMigrate: %v", err)
	}

	// Simulate schema drift + dropped index; full AutoMigrate must run DDL on
	// writeDB and invalidate readDB so the restored index is immediately visible.
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ServerKey{
		Name:  schemaFingerprintKey,
		Value: []byte("v0:stale"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("DROP INDEX idx_products_published").Error; err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("drift repair AutoMigrate: %v", err)
	}
	var idxCount int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_products_published'").Scan(&idxCount).Error; err != nil || idxCount != 1 {
		t.Fatalf("expected restored index visible on readDB: count=%d err=%v", idxCount, err)
	}

	// Seed a legacy app + release while fingerprint matches; AutoMigrate must
	// detect has_apps=1 via readDB, batch-migrate on writeDB, and immediately
	// expose the migrated product/variant/release on readDB.
	if err := db.Create(&App{ID: "app_wal_1", Platform: "ios", BundleID: "com.example.wal", Name: "WAL App", Published: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Release{ID: "rel_wal_1", AppID: "app_wal_1", Version: "1.0.0", Build: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("legacy migrate on walSplitPool: %v", err)
	}
	var rel Release
	if err := db.Where("id = ?", "rel_wal_1").First(&rel).Error; err != nil || rel.VariantID == "" {
		t.Fatalf("expected backfilled release on readDB: %+v err=%v", rel, err)
	}

	// Rollback object_cleanups created after fast-skip must also be imported
	// cleanly across split read/write pools.
	if err := db.Exec("CREATE TABLE object_cleanups (object_key text PRIMARY KEY, created_at datetime)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO object_cleanups (object_key, created_at) VALUES (?, ?)", "uploads/wal-rollback", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("rollback import on walSplitPool: %v", err)
	}
	var cleanupCount int64
	if err := db.Model(&ObjectCleanup{}).Where("object_key = ?", "uploads/wal-rollback").Count(&cleanupCount).Error; err != nil || cleanupCount != 1 {
		t.Fatalf("expected imported cleanup task visible on readDB: count=%d err=%v", cleanupCount, err)
	}

	// Reopening a fresh OpenDB(path) simulates a full server restart.
	if err := CloseDB(db); err != nil {
		t.Fatalf("CloseDB: %v", err)
	}
	db2, err := OpenDB(path)
	if err != nil {
		t.Fatalf("reopen OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB(db2) })
	if err := AutoMigrate(db2); err != nil {
		t.Fatalf("reopen AutoMigrate: %v", err)
	}
}
