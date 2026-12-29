package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	defer zr.Close()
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

func TestBackupSnapshotDatabaseFileBackedWALAndConcurrency(t *testing.T) {
	// Include spaces and '#' in the path to verify URI DSN escaping.
	baseDir := filepath.Join(t.TempDir(), "dir with spaces #1")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(baseDir, "live.db")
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

	if mainPath := sqliteMainFilePath(context.Background(), db); mainPath == "" {
		t.Fatalf("expected non-empty main file path for file-backed SQLite DB")
	}

	// Seed checkpointed data.
	if err := db.Create(&store.Product{ID: "prd_ckpt", Slug: "ckpt", Name: "Checkpointed"}).Error; err != nil {
		t.Fatal(err)
	}
	if rawSQL, err := db.DB(); err == nil {
		if rows, err := rawSQL.Query("PRAGMA wal_checkpoint(TRUNCATE)"); err == nil {
			for rows.Next() {
			}
			_ = rows.Close()
		}
	}
	// Seed uncheckpointed WAL-only rows right before snapshot.
	if err := db.Create(&store.Product{ID: "prd_wal", Slug: "wal-only", Name: "In WAL Only"}).Error; err != nil {
		t.Fatal(err)
	}
	events := make([]store.Event, 500)
	for i := range events {
		events[i] = store.Event{Type: "download", ProductID: "prd_wal", Status: "ok", Extra: strings.Repeat("x", 256)}
	}
	if err := db.CreateInBatches(events, 100).Error; err != nil {
		t.Fatal(err)
	}

	// Run concurrent readers and writers while taking the snapshot.
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var readCount, writeCount, errCount atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				var p store.Product
				if err := db.Where("id = ?", "prd_wal").First(&p).Error; err != nil {
					errCount.Add(1)
					return
				}
				readCount.Add(1)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			if err := db.Create(&store.Event{Type: "concurrent", ProductID: "prd_wal", Status: "ok"}).Error; err != nil {
				errCount.Add(1)
				return
			}
			writeCount.Add(1)
			time.Sleep(time.Millisecond)
		}
	}()

	outDir := t.TempDir()
	archive := filepath.Join(outDir, "aota.db.gz")
	err = snapshotDatabase(db, filepath.Join(outDir, "aota.db"), archive)
	cancel()
	wg.Wait()
	if err != nil {
		t.Fatalf("snapshotDatabase: %v", err)
	}
	if errCount.Load() > 0 {
		t.Fatalf("concurrent reader/writer errors: %d", errCount.Load())
	}
	if readCount.Load() == 0 {
		t.Fatalf("expected concurrent reads to complete during snapshot")
	}

	// Decompress and verify PRAGMA integrity_check + both checkpointed & WAL rows.
	restored := gunzipToTempFile(t, archive)
	rawDB, err := sql.Open(sqlite.DriverName, restored)
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	defer rawDB.Close()

	var integrity string
	if err := rawDB.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, err = %v", integrity, err)
	}
	var walName string
	if err := rawDB.QueryRow("SELECT name FROM products WHERE id = ?", "prd_wal").Scan(&walName); err != nil || walName != "In WAL Only" {
		t.Fatalf("WAL-only row missing from restored snapshot: name=%q err=%v", walName, err)
	}
	var ckptName string
	if err := rawDB.QueryRow("SELECT name FROM products WHERE id = ?", "prd_ckpt").Scan(&ckptName); err != nil || ckptName != "Checkpointed" {
		t.Fatalf("checkpointed row missing from restored snapshot: name=%q err=%v", ckptName, err)
	}
	var evCount int
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM events").Scan(&evCount); err != nil || evCount < 500 {
		t.Fatalf("events count = %d (err=%v), want >= 500", evCount, err)
	}
}

func TestBackupSnapshotDatabaseMemoryFallbackAndCancel(t *testing.T) {
	memDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open :memory:: %v", err)
	}
	if err := store.AutoMigrate(memDB); err != nil {
		t.Fatal(err)
	}
	if got := sqliteMainFilePath(context.Background(), memDB); got != "" {
		t.Fatalf("sqliteMainFilePath(:memory:) = %q, want empty", got)
	}
	if err := memDB.Create(&store.Product{ID: "prd_mem", Slug: "mem", Name: "Mem"}).Error; err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "mem.db.gz")
	if err := snapshotDatabase(memDB, filepath.Join(dir, "mem.db"), archive); err != nil {
		t.Fatalf("snapshot :memory:: %v", err)
	}
	restored := gunzipToTempFile(t, archive)
	rawDB, err := sql.Open(sqlite.DriverName, restored)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var integrity string
	if err := rawDB.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, err = %v", integrity, err)
	}

	// Verify canceled context aborts cleanly without leaving a partial archive.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledArchive := filepath.Join(dir, "canceled.db.gz")
	if err := snapshotDatabaseContext(canceledCtx, memDB, filepath.Join(dir, "canceled.db"), canceledArchive); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled snapshot err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(canceledArchive); !os.IsNotExist(err) {
		t.Fatalf("expected no archive on canceled snapshot, stat err = %v", err)
	}
}

func seedAll24BackupTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	legacy1 := "leg_1"
	legacy3 := "leg_3"

	// 1. products (5 rows, including empty-string PK, HTML chars, alternating pointer fields)
	products := []store.Product{
		{ID: "", Slug: "empty-id", Name: `Empty <script>&"ID"`, Published: true, CreatedAt: now, UpdatedAt: now},
		{ID: "prd_1", Slug: "p1", Name: "One", LegacyAppID: &legacy1, Published: true, CreatedAt: now, UpdatedAt: now},
		{ID: "prd_2", Slug: "p2", Name: "Two", Published: false, CreatedAt: now, UpdatedAt: now},
		{ID: "prd_3", Slug: "p3", Name: "Three", LegacyAppID: &legacy3, Published: true, CreatedAt: now, UpdatedAt: now},
		{ID: "prd_4", Slug: "p4", Name: "Four", Published: true, CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&products).Error; err != nil {
		t.Fatalf("products: %v", err)
	}

	// 2. variants (4 rows — exact multiple of chunkSize=2)
	variants := []store.Variant{
		{ID: "var_1", ProductID: "prd_1", Platform: "ios", Identifier: "com.a.1", DisplayName: "V1", CreatedAt: now, UpdatedAt: now},
		{ID: "var_2", ProductID: "prd_1", Platform: "android", Identifier: "com.a.2", DisplayName: "V2", CreatedAt: now, UpdatedAt: now},
		{ID: "var_3", ProductID: "prd_2", Platform: "macos", Identifier: "com.a.3", DisplayName: "V3", CreatedAt: now, UpdatedAt: now},
		{ID: "var_4", ProductID: "prd_3", Platform: "windows", Identifier: "com.a.4", DisplayName: "V4", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&variants).Error; err != nil {
		t.Fatalf("variants: %v", err)
	}

	// 3. apps (empty table — verify JSON encodes as [] not null)

	// 4. releases (3 rows)
	releases := []store.Release{
		{ID: "rel_1", VariantID: "var_1", Version: "1.0.0", Build: 1, Changelog: "A < B & C", CreatedAt: now},
		{ID: "rel_2", VariantID: "var_1", Version: "1.0.1", Build: 2, Changelog: "Second", CreatedAt: now},
		{ID: "rel_3", VariantID: "var_2", Version: "2.0.0", Build: 3, Changelog: "Third", CreatedAt: now},
	}
	if err := db.Create(&releases).Error; err != nil {
		t.Fatalf("releases: %v", err)
	}

	// 5. share_links (3 rows)
	if err := db.Create([]store.ShareLink{
		{ID: "shr_1", ProductID: "prd_1", Token: "t1", Label: "L1", ExpiresAt: later, CreatedAt: now},
		{ID: "shr_2", ProductID: "prd_1", Token: "t2", Label: "L2", ExpiresAt: later, CreatedAt: now},
		{ID: "shr_3", ProductID: "prd_2", Token: "t3", Label: "L3", ExpiresAt: later, CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("share_links: %v", err)
	}

	// 6. server_keys (3 rows with binary Value)
	if err := db.Create([]store.ServerKey{
		{Name: "k1", Value: []byte{0, 1, 2, 255}},
		{Name: "k2", Value: []byte("secret-bytes")},
		{Name: "k3", Value: []byte{42}},
	}).Error; err != nil {
		t.Fatalf("server_keys: %v", err)
	}

	// 7. upload_receipts (5 rows, 2-col composite PK with shared VariantID + empty RequestKey)
	if err := db.Create([]store.UploadReceipt{
		{VariantID: "var_1", RequestKey: "", SourceSHA256: "a", Fingerprint: "f0", ReleaseID: "rel_1", CreatedAt: now},
		{VariantID: "var_1", RequestKey: "rk_1", SourceSHA256: "b", Fingerprint: "f1", ReleaseID: "rel_1", CreatedAt: now},
		{VariantID: "var_1", RequestKey: "rk_2", SourceSHA256: "c", Fingerprint: "f2", ReleaseID: "rel_2", CreatedAt: now},
		{VariantID: "var_2", RequestKey: "rk_1", SourceSHA256: "d", Fingerprint: "f3", ReleaseID: "rel_3", CreatedAt: now},
		{VariantID: "var_2", RequestKey: "rk_3", SourceSHA256: "e", Fingerprint: "f4", ReleaseID: "rel_3", CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("upload_receipts: %v", err)
	}

	// 8. object_cleanup_tasks (6 rows, 3-col composite PK including empty S3Endpoint/S3Bucket!)
	if err := db.Create([]store.ObjectCleanup{
		{ObjectKey: "obj/a", S3Endpoint: "", S3Bucket: "", CreatedAt: now},
		{ObjectKey: "obj/a", S3Endpoint: "", S3Bucket: "bkt1", CreatedAt: now},
		{ObjectKey: "obj/a", S3Endpoint: "https://s3.a.test", S3Bucket: "bkt1", CreatedAt: now},
		{ObjectKey: "obj/a", S3Endpoint: "https://s3.a.test", S3Bucket: "bkt2", CreatedAt: now},
		{ObjectKey: "obj/b", S3Endpoint: "", S3Bucket: "", CreatedAt: now},
		{ObjectKey: "obj/c", S3Endpoint: "https://s3.b.test", S3Bucket: "bkt1", CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("object_cleanup_tasks: %v", err)
	}

	// 9. upload_sessions (3 rows, alternating LeaseUntil pointer)
	if err := db.Create([]store.UploadSession{
		{ID: "ups_1", ProductID: "prd_1", VariantID: "var_1", Status: "done", LeaseUntil: &later, CreatedAt: now, UpdatedAt: now},
		{ID: "ups_2", ProductID: "prd_1", VariantID: "var_1", Status: "uploading", CreatedAt: now, UpdatedAt: now},
		{ID: "ups_3", ProductID: "prd_2", VariantID: "var_2", Status: "failed", LeaseUntil: &later, CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("upload_sessions: %v", err)
	}

	// 10. resign_jobs (3 rows)
	if err := db.Create([]store.ResignJob{
		{ID: "rsj_1", ReleaseID: "rel_1", VariantID: "var_1", Status: "pending", CreatedAt: now, UpdatedAt: now},
		{ID: "rsj_2", ReleaseID: "rel_2", VariantID: "var_1", Status: "done", LeaseUntil: &later, CreatedAt: now, UpdatedAt: now},
		{ID: "rsj_3", ReleaseID: "rel_3", VariantID: "var_2", Status: "failed", LastError: "boom", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("resign_jobs: %v", err)
	}

	// 11. access_tokens (3 rows)
	if err := db.Create([]store.AccessToken{
		{ID: "tok_1", Name: "T1", TokenHash: "h1", TokenPrefix: "aota_1", TokenCiphertext: []byte{1, 2}, CreatedAt: now, UpdatedAt: now},
		{ID: "tok_2", Name: "T2", TokenHash: "h2", TokenPrefix: "aota_2", CreatedAt: now, UpdatedAt: now},
		{ID: "tok_3", Name: "T3", TokenHash: "h3", TokenPrefix: "aota_3", TokenCiphertext: []byte{3, 4}, CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("access_tokens: %v", err)
	}

	// 12. access_token_products (5 rows, 2-col composite PK)
	if err := db.Create([]store.AccessTokenProduct{
		{TokenID: "tok_1", ProductID: "prd_1"},
		{TokenID: "tok_1", ProductID: "prd_2"},
		{TokenID: "tok_1", ProductID: "prd_3"},
		{TokenID: "tok_2", ProductID: "prd_1"},
		{TokenID: "tok_3", ProductID: "prd_4"},
	}).Error; err != nil {
		t.Fatalf("access_token_products: %v", err)
	}

	// 13. events (5 rows, uint autoincrement PK)
	for i := 0; i < 5; i++ {
		if err := db.Create(&store.Event{
			Ts:        now.Add(time.Duration(i) * time.Second),
			Type:      "download",
			ProductID: "prd_1",
			Status:    "ok",
			Extra:     fmt.Sprintf(`{"n":%d}`, i),
		}).Error; err != nil {
			t.Fatalf("events %d: %v", i, err)
		}
	}

	// 14. ios_devices (3 rows)
	if err := db.Create([]store.IOSDevice{
		{ID: "dev_1", UDID: "udid-1", DeviceName: "Phone 1", CreatedAt: now, VerifiedAt: &now},
		{ID: "dev_2", UDID: "udid-2", DeviceName: "Phone 2", CreatedAt: now},
		{ID: "dev_3", UDID: "udid-3", DeviceName: "Phone 3", CreatedAt: now, AppleRegistered: true, AppleRegisteredAt: &now},
	}).Error; err != nil {
		t.Fatalf("ios_devices: %v", err)
	}

	// 15. device_app_bindings (3 rows)
	if err := db.Create([]store.DeviceAppBinding{
		{ID: "dab_1", DeviceID: "dev_1", UDID: "udid-1", VariantID: "var_1", CreatedAt: now},
		{ID: "dab_2", DeviceID: "dev_2", UDID: "udid-2", VariantID: "var_1", CreatedAt: now},
		{ID: "dab_3", DeviceID: "dev_3", UDID: "udid-3", VariantID: "var_2", CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("device_app_bindings: %v", err)
	}

	// 16. system_settings (already seeded with "default" by AutoMigrate)

	// 17. ud_id_nonces (3 rows, PK=nonce)
	if err := db.Create([]store.UDIDNonce{
		{Nonce: "n_1", VariantID: "var_1", CreatedAt: now, ExpiresAt: later},
		{Nonce: "n_2", VariantID: "var_1", ClaimExpiresAt: &later, CreatedAt: now, ExpiresAt: later},
		{Nonce: "n_3", VariantID: "var_2", Used: true, CreatedAt: now, ExpiresAt: later},
	}).Error; err != nil {
		t.Fatalf("ud_id_nonces: %v", err)
	}

	// 18. device_sessions (3 rows, PK=token_hash)
	if err := db.Create([]store.DeviceSession{
		{TokenHash: "ds_1", DeviceID: "dev_1", CreatedAt: now, ExpiresAt: later},
		{TokenHash: "ds_2", DeviceID: "dev_2", CreatedAt: now, ExpiresAt: later},
		{TokenHash: "ds_3", DeviceID: "dev_3", CreatedAt: now, ExpiresAt: later},
	}).Error; err != nil {
		t.Fatalf("device_sessions: %v", err)
	}

	// 19. provisioning_profiles (3 rows)
	if err := db.Create([]store.ProvisioningProfile{
		{ID: "pp_1", ReleaseID: "rel_1", UUID: "u1", Name: "P1", CreationDate: now, ExpirationDate: later, CreatedAt: now},
		{ID: "pp_2", ReleaseID: "rel_2", UUID: "u2", Name: "P2", CreationDate: now, ExpirationDate: later, CreatedAt: now},
		{ID: "pp_3", ReleaseID: "rel_3", UUID: "u3", Name: "P3", CreationDate: now, ExpirationDate: later, CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("provisioning_profiles: %v", err)
	}

	// 20. signing_policies (3 rows, PK=variant_id)
	if err := db.Create([]store.SigningPolicy{
		{VariantID: "var_1", Identifier: "com.a.1", UpdatedAt: now},
		{VariantID: "var_2", Identifier: "com.a.2", KeyAlias: "k", UpdatedAt: now},
		{VariantID: "var_3", Identifier: "com.a.3", Disabled: true, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("signing_policies: %v", err)
	}

	// 21. signing_secrets (5 rows, 2-col composite PK with binary Ciphertext)
	if err := db.Create([]store.SigningSecret{
		{Scope: "team", Name: "cert.p12", Ciphertext: []byte{9, 8, 7}, UpdatedAt: now},
		{Scope: "team", Name: "meta.json", Ciphertext: []byte("{}"), UpdatedAt: now},
		{Scope: "var_1", Name: "cert.p12", Ciphertext: []byte{1, 2, 3}, UpdatedAt: now},
		{Scope: "var_1", Name: "key.pem", Ciphertext: []byte{4, 5, 6}, UpdatedAt: now},
		{Scope: "var_2", Name: "keystore.jks", Ciphertext: []byte{7, 8, 9}, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("signing_secrets: %v", err)
	}

	// 22. product_webhooks (3 rows, PK=product_id)
	if err := db.Create([]store.ProductWebhook{
		{ProductID: "prd_1", Kind: "json", URL: "https://hooks.example.test/1", NotifiedAt: now, UpdatedAt: now},
		{ProductID: "prd_2", Kind: "dingtalk", URL: "https://hooks.example.test/2", NotifiedAt: now, UpdatedAt: now},
		{ProductID: "prd_3", Kind: "json", URL: "https://hooks.example.test/3", NotifiedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("product_webhooks: %v", err)
	}

	// 23. admin_webhooks (3 rows)
	if err := db.Create([]store.AdminWebhook{
		{ID: "awh_1", Kind: "json", URL: "https://admin.example.test/1", UpdatedAt: now},
		{ID: "awh_2", Kind: "dingtalk", URL: "https://admin.example.test/2", UpdatedAt: now},
		{ID: "awh_3", Kind: "json", URL: "https://admin.example.test/3", UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("admin_webhooks: %v", err)
	}

	// 24. detected_issues (3 rows)
	if err := db.Create([]store.DetectedIssue{
		{ID: "iss_1", Fingerprint: "fp1", Source: "server", Operation: "upload", Summary: "S1", FirstSeenAt: now, LastSeenAt: now},
		{ID: "iss_2", Fingerprint: "fp2", Source: "cli", Operation: "publish", Summary: "S2", FirstSeenAt: now, LastSeenAt: now},
		{ID: "iss_3", Fingerprint: "fp3", Source: "server", Operation: "resign", Summary: "S3", FirstSeenAt: now, LastSeenAt: now},
	}).Error; err != nil {
		t.Fatalf("detected_issues: %v", err)
	}
}

func loadAllTablesReferenceJSON(t *testing.T, db *gorm.DB) map[string]json.RawMessage {
	t.Helper()
	var (
		products       []store.Product
		variants       []store.Variant
		apps           []store.App
		releases       []store.Release
		shareLinks     []store.ShareLink
		serverKeys     []store.ServerKey
		uploadReceipts []store.UploadReceipt
		objectCleanups []store.ObjectCleanup
		uploadSessions []store.UploadSession
		resignJobs     []store.ResignJob
		accessTokens   []store.AccessToken
		tokenProducts  []store.AccessTokenProduct
		events         []store.Event
		devices        []store.IOSDevice
		bindings       []store.DeviceAppBinding
		settings       []store.SystemSettings
		nonces         []store.UDIDNonce
		devSessions    []store.DeviceSession
		profiles       []store.ProvisioningProfile
		signingPols    []store.SigningPolicy
		signingSecrets []store.SigningSecret
		prodWebhooks   []store.ProductWebhook
		adminWebhooks  []store.AdminWebhook
		detectedIssues []store.DetectedIssue
	)
	must := func(err error) {
		if err != nil {
			t.Fatalf("reference load: %v", err)
		}
	}
	must(db.Order("id ASC").Find(&products).Error)
	must(db.Order("id ASC").Find(&variants).Error)
	must(db.Order("id ASC").Find(&apps).Error)
	must(db.Order("id ASC").Find(&releases).Error)
	must(db.Order("id ASC").Find(&shareLinks).Error)
	must(db.Order("name ASC").Find(&serverKeys).Error)
	must(db.Order("variant_id ASC, request_key ASC").Find(&uploadReceipts).Error)
	must(db.Order("object_key ASC, s3_endpoint ASC, s3_bucket ASC").Find(&objectCleanups).Error)
	must(db.Order("id ASC").Find(&uploadSessions).Error)
	must(db.Order("id ASC").Find(&resignJobs).Error)
	must(db.Order("id ASC").Find(&accessTokens).Error)
	must(db.Order("token_id ASC, product_id ASC").Find(&tokenProducts).Error)
	must(db.Order("id ASC").Find(&events).Error)
	must(db.Order("id ASC").Find(&devices).Error)
	must(db.Order("id ASC").Find(&bindings).Error)
	must(db.Order("id ASC").Find(&settings).Error)
	must(db.Order("nonce ASC").Find(&nonces).Error)
	must(db.Order("token_hash ASC").Find(&devSessions).Error)
	must(db.Order("id ASC").Find(&profiles).Error)
	must(db.Order("variant_id ASC").Find(&signingPols).Error)
	must(db.Order("scope ASC, name ASC").Find(&signingSecrets).Error)
	must(db.Order("product_id ASC").Find(&prodWebhooks).Error)
	must(db.Order("id ASC").Find(&adminWebhooks).Error)
	must(db.Order("id ASC").Find(&detectedIssues).Error)

	raw, err := json.Marshal(map[string]any{
		"products":              products,
		"variants":              variants,
		"apps":                  apps,
		"releases":              releases,
		"share_links":           shareLinks,
		"server_keys":           serverKeys,
		"upload_receipts":       uploadReceipts,
		"object_cleanup_tasks":  objectCleanups,
		"upload_sessions":       uploadSessions,
		"resign_jobs":           resignJobs,
		"access_tokens":         accessTokens,
		"access_token_products": tokenProducts,
		"events":                events,
		"ios_devices":           devices,
		"device_app_bindings":   bindings,
		"system_settings":       settings,
		"ud_id_nonces":          nonces,
		"device_sessions":       devSessions,
		"provisioning_profiles": profiles,
		"signing_policies":      signingPols,
		"signing_secrets":       signingSecrets,
		"product_webhooks":      prodWebhooks,
		"admin_webhooks":        adminWebhooks,
		"detected_issues":       detectedIssues,
	})
	if err != nil {
		t.Fatalf("marshal reference: %v", err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal reference: %v", err)
	}
	return out
}

func TestBackupSnapshotLogicalJSONStreamingEquivalenceAll24Tables(t *testing.T) {
	db := openAdminProductsTestDB(t)
	seedAll24BackupTables(t, db)

	archive := filepath.Join(t.TempDir(), "all24.json.gz")
	// Use tiny chunkSize=2 so every single-PK and composite-PK table exercises
	// multi-chunk keyset pagination, exact-multiple termination, and empty tables.
	if err := snapshotLogicalJSONChunked(context.Background(), db, archive, 2, 2); err != nil {
		t.Fatalf("snapshotLogicalJSONChunked: %v", err)
	}

	rawJSON := gunzipToBytes(t, archive)
	var doc struct {
		Version    int                        `json:"version"`
		ExportedAt string                     `json:"exported_at"`
		Tables     map[string]json.RawMessage `json:"tables"`
	}
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatalf("unmarshal logical JSON: %v", err)
	}
	if doc.Version != 1 {
		t.Fatalf("version = %d, want 1", doc.Version)
	}
	if _, err := time.Parse(time.RFC3339, doc.ExportedAt); err != nil {
		t.Fatalf("invalid exported_at %q: %v", doc.ExportedAt, err)
	}
	if string(doc.Tables["apps"]) != "[]" {
		t.Fatalf("empty table apps encoded as %s, want []", string(doc.Tables["apps"]))
	}

	want := loadAllTablesReferenceJSON(t, db)
	if len(doc.Tables) != len(want) {
		t.Fatalf("table count = %d, want %d", len(doc.Tables), len(want))
	}
	for tbl, wantBytes := range want {
		gotBytes, ok := doc.Tables[tbl]
		if !ok {
			t.Fatalf("missing table %q", tbl)
		}
		var gotAny, wantAny any
		if err := json.Unmarshal(gotBytes, &gotAny); err != nil {
			t.Fatalf("unmarshal got %s: %v", tbl, err)
		}
		if err := json.Unmarshal(wantBytes, &wantAny); err != nil {
			t.Fatalf("unmarshal want %s: %v", tbl, err)
		}
		if !reflect.DeepEqual(gotAny, wantAny) {
			t.Fatalf("table %s mismatch:\n got: %s\nwant: %s", tbl, string(gotBytes), string(wantBytes))
		}
	}

	// Verify multi-chunk default chunk size (500) with >1,100 rows.
	moreEvents := make([]store.Event, 1150)
	for i := range moreEvents {
		moreEvents[i] = store.Event{Type: "bulk", ProductID: "prd_1", Status: "ok"}
	}
	if err := db.CreateInBatches(moreEvents, 200).Error; err != nil {
		t.Fatal(err)
	}
	bulkArchive := filepath.Join(t.TempDir(), "bulk.json.gz")
	if err := snapshotLogicalJSON(db, bulkArchive); err != nil {
		t.Fatalf("snapshotLogicalJSON bulk: %v", err)
	}
	counts := countLogicalJSONRows(t, bulkArchive)
	if counts["events"] != 1155 {
		t.Fatalf("bulk events count = %d, want 1155", counts["events"])
	}
}

func TestBackupSnapshotLogicalJSONOverD1AndCancel(t *testing.T) {
	dbFile := filepath.Join(t.TempDir(), "d1-unit.db")
	seedDB, err := store.OpenDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	seedDB = seedDB.Session(&gorm.Session{Logger: logger.Discard})
	if err := store.AutoMigrate(seedDB); err != nil {
		t.Fatal(err)
	}
	seedAll24BackupTables(t, seedDB)
	want := loadAllTablesReferenceJSON(t, seedDB)
	if rawSQL, err := seedDB.DB(); err == nil {
		_ = rawSQL.Close()
	}

	d1DB, stats := openMockD1OverSQLite(t, dbFile)
	archive := filepath.Join(t.TempDir(), "d1-all24.json.gz")
	if err := snapshotLogicalJSONChunked(context.Background(), d1DB, archive, 2, 2); err != nil {
		t.Fatalf("snapshotLogicalJSONChunked over D1: %v", err)
	}
	if stats.maxResponseBytes.Load() >= 32<<20 {
		t.Fatalf("D1 max response exceeded 32MB: %d", stats.maxResponseBytes.Load())
	}

	var doc struct {
		Version int                        `json:"version"`
		Tables  map[string]json.RawMessage `json:"tables"`
	}
	if err := json.Unmarshal(gunzipToBytes(t, archive), &doc); err != nil {
		t.Fatalf("unmarshal D1 archive: %v", err)
	}
	if doc.Version != 1 || len(doc.Tables) != 24 {
		t.Fatalf("unexpected D1 doc header: version=%d tables=%d", doc.Version, len(doc.Tables))
	}
	for tbl, wantBytes := range want {
		var gotSlice, wantSlice []any
		if err := json.Unmarshal(doc.Tables[tbl], &gotSlice); err != nil {
			t.Fatalf("unmarshal D1 got %s: %v", tbl, err)
		}
		if err := json.Unmarshal(wantBytes, &wantSlice); err != nil {
			t.Fatalf("unmarshal want %s: %v", tbl, err)
		}
		if len(gotSlice) != len(wantSlice) {
			t.Fatalf("D1 table %s row count = %d, want %d", tbl, len(gotSlice), len(wantSlice))
		}
	}

	// Verify canceled context aborts cleanly and leaves no partial file.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledArchive := filepath.Join(t.TempDir(), "canceled.json.gz")
	if err := snapshotLogicalJSONContext(canceledCtx, d1DB, canceledArchive); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled logical backup err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(canceledArchive); !os.IsNotExist(err) {
		t.Fatalf("expected canceled archive removed, stat err = %v", err)
	}
}

func TestBackupHungS3TimeoutReleasesLockAndTempFiles(t *testing.T) {
	// Isolate os.MkdirTemp("", "aota-backup-") so we can assert zero leaked files.
	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	dbFile := filepath.Join(t.TempDir(), "sched.db")
	db, err := store.OpenDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	db = db.Session(&gorm.Session{Logger: logger.Discard})
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.Product{ID: "prd_s3", Slug: "s3-app", Name: "S3 App"}).Error; err != nil {
		t.Fatal(err)
	}

	var (
		hangMode    atomic.Bool
		putStarted  = make(chan struct{}, 4)
		releaseHung = make(chan struct{})
		mu          sync.Mutex
		uploaded    = map[string][]byte{}
	)
	hangMode.Store(true)

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			select {
			case putStarted <- struct{}{}:
			default:
			}
			if hangMode.Load() {
				select {
				case <-r.Context().Done():
				case <-releaseHung:
				}
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
			mu.Lock()
			uploaded[key] = body
			mu.Unlock()
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated>`)
			for k := range uploaded {
				b.WriteString(`<Contents><Key>` + k + `</Key></Contents>`)
			}
			b.WriteString(`</ListBucketResult>`)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(b.String()))
		case http.MethodDelete:
			key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
			mu.Lock()
			delete(uploaded, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer func() {
		close(releaseHung)
		s3Srv.Close()
	}()

	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"s3_endpoint":    s3Srv.URL,
		"s3_bucket":      "test-bucket",
		"s3_access_key":  "ak",
		"s3_secret_key":  "sk",
		"backup_enabled": true,
		"backup_keep":    3,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Run scheduled backup against hung S3 with short timeout; while it is
	// blocked in S3 PUT, verify a concurrent manual runBackup gets errBackupRunning.
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := runScheduledBackup(db, 150*time.Millisecond)
		done <- err
	}()

	select {
	case <-putStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hung S3 PUT to start")
	}
	if _, err := runBackup(context.Background(), db); !errors.Is(err, errBackupRunning) {
		t.Fatalf("concurrent runBackup during active backup = %v, want errBackupRunning", err)
	}

	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runScheduledBackup deadlocked on hung S3")
	}
	if err == nil {
		t.Fatal("expected timeout error against hung S3")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("hung S3 backup took too long to abort: %v", elapsed)
	}

	// Confirm error recorded and zero temp dirs leaked.
	var s store.SystemSettings
	if err := db.Where("id = ?", "default").First(&s).Error; err != nil {
		t.Fatal(err)
	}
	if s.LastBackupError == "" {
		t.Fatal("expected last_backup_error to be recorded after hung S3 timeout")
	}
	assertNoBackupTempDirs(t, isolatedTmp)

	// 2. Switch S3 back to healthy; backupMu MUST be released so the next run succeeds!
	hangMode.Store(false)
	res, err := runScheduledBackup(db, 5*time.Second)
	if err != nil {
		t.Fatalf("recovery backup after timeout failed (backupMu stuck?): %v", err)
	}
	if res.Key == "" || res.SizeBytes <= 0 {
		t.Fatalf("unexpected recovery backup result: %+v", res)
	}
	assertNoBackupTempDirs(t, isolatedTmp)

	mu.Lock()
	data := uploaded[res.Key]
	mu.Unlock()
	if len(data) == 0 {
		t.Fatalf("uploaded object %q missing from mock S3", res.Key)
	}
	restoredArchive := filepath.Join(t.TempDir(), "downloaded.db.gz")
	if err := os.WriteFile(restoredArchive, data, 0o600); err != nil {
		t.Fatal(err)
	}
	restoredDB := gunzipToTempFile(t, restoredArchive)
	rawDB, err := sql.Open(sqlite.DriverName, restoredDB)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var integrity string
	if err := rawDB.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("uploaded backup PRAGMA integrity_check = %q, err = %v", integrity, err)
	}
	var prodName string
	if err := rawDB.QueryRow("SELECT name FROM products WHERE id = ?", "prd_s3").Scan(&prodName); err != nil || prodName != "S3 App" {
		t.Fatalf("uploaded backup missing product: %q %v", prodName, err)
	}
}

func assertNoBackupTempDirs(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "aota-backup-") {
			t.Fatalf("leaked backup temp entry: %s", e.Name())
		}
	}
}

func gunzipToBytes(t *testing.T, archive string) []byte {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, zr); err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return buf.Bytes()
}

func gunzipToTempFile(t *testing.T, archive string) string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	outPath := filepath.Join(t.TempDir(), "restored.db")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		out.Close()
		t.Fatalf("gunzip: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return outPath
}
