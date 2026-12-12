package store

import (
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"
)

// objectCleanupV1 is object_cleanups before #43, objectCleanupV2 after it.
type objectCleanupV1 struct {
	ObjectKey string `gorm:"primaryKey;size:512"`
	CreatedAt time.Time
}

func (objectCleanupV1) TableName() string { return "object_cleanups" }

type objectCleanupV2 struct {
	ObjectKey  string `gorm:"primaryKey;size:512"`
	S3Endpoint string `gorm:"size:512"`
	S3Bucket   string `gorm:"size:255"`
	CreatedAt  time.Time
}

func (objectCleanupV2) TableName() string { return "object_cleanups" }

// Upgrading keeps every queued cleanup, including #43 rows whose target is
// NULL, and lets one key wait in two stores.
func TestAutoMigrateKeepsObjectCleanupsWhenAddingTargetToKey(t *testing.T) {
	for name, old := range map[string]any{"before #43": &objectCleanupV1{}, "after #43": &objectCleanupV2{}} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fenfa.db")
			reopen := func() *gorm.DB {
				db, err := OpenDB(path)
				if err != nil {
					t.Fatal(err)
				}
				sqlDB, _ := db.DB()
				t.Cleanup(func() { sqlDB.Close() })
				return db
			}
			db := reopen()
			if err := db.AutoMigrate(old); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("INSERT INTO object_cleanups (object_key, created_at) VALUES (?, ?)", "uploads/a.ipa", time.Now()).Error; err != nil {
				t.Fatal(err)
			}
			want := map[string]ObjectCleanup{"uploads/a.ipa": {ObjectKey: "uploads/a.ipa"}}
			if _, ok := old.(*objectCleanupV2); ok {
				if err := db.Create(&objectCleanupV2{ObjectKey: "uploads/b.ipa", S3Endpoint: "https://s3.example.com", S3Bucket: "bucket", CreatedAt: time.Now()}).Error; err != nil {
					t.Fatal(err)
				}
				want["uploads/b.ipa"] = ObjectCleanup{ObjectKey: "uploads/b.ipa", S3Endpoint: "https://s3.example.com", S3Bucket: "bucket"}
			}

			for range 2 { // upgrade, then a restart
				db = reopen()
				if err := AutoMigrate(db); err != nil {
					t.Fatalf("migrate: %v", err)
				}
				var got []ObjectCleanup
				if err := db.Find(&got).Error; err != nil || len(got) != len(want) {
					t.Fatalf("tasks after upgrade = %+v (%v), want %d", got, err, len(want))
				}
				for _, g := range got {
					w := want[g.ObjectKey]
					if g.S3Endpoint != w.S3Endpoint || g.S3Bucket != w.S3Bucket || g.CreatedAt.IsZero() {
						t.Fatalf("task %+v, want %+v", g, w)
					}
				}
			}
			if err := db.Create(&ObjectCleanup{ObjectKey: "uploads/a.ipa", S3Endpoint: "https://other.example.com", S3Bucket: "bucket", CreatedAt: time.Now()}).Error; err != nil {
				t.Fatalf("second store for one key: %v", err)
			}
			if err := db.Where("object_key = ? AND s3_endpoint = '' AND s3_bucket = ''", "uploads/a.ipa").Delete(&ObjectCleanup{}).Error; err != nil {
				t.Fatal(err)
			}
			var n int64
			db.Model(&ObjectCleanup{}).Where("object_key = ?", "uploads/a.ipa").Count(&n)
			if n != 1 {
				t.Fatalf("tasks for the key after deleting the untargeted one = %d, want 1", n)
			}
		})
	}
}
