package store

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// objectCleanupV1 is object_cleanups before #43, objectCleanupV2 from #43.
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

// Upgrading, rolling back to an earlier version and upgrading again keeps
// every task: untargeted ones move to the new queue, ones #43 recorded a
// trimmed target for stay in object_cleanups, and the earlier version's worker
// cannot drop tasks of the new queue.
func TestObjectCleanupsSurviveUpgradeAndRollback(t *testing.T) {
	for name, old := range map[string]any{"before #43": &objectCleanupV1{}, "#43": &objectCleanupV2{}} {
		t.Run(name, func(t *testing.T) {
			_, is43 := old.(*objectCleanupV2)
			path := filepath.Join(t.TempDir(), "fenfa.db")
			open := func() *gorm.DB {
				db, err := OpenDB(path)
				if err != nil {
					t.Fatal(err)
				}
				sqlDB, _ := db.DB()
				t.Cleanup(func() { sqlDB.Close() })
				return db
			}
			upgrade := func() *gorm.DB {
				db := open()
				if err := AutoMigrate(db); err != nil {
					t.Fatalf("migrate: %v", err)
				}
				return db
			}
			// oldVersion starts the earlier version, runs its queue of tasks
			// whose deletion succeeds, and queues one more task.
			oldVersion := func(add any) {
				db := open()
				if err := db.AutoMigrate(old); err != nil {
					t.Fatal(err)
				}
				var keys []string
				if err := db.Table("object_cleanups").Pluck("object_key", &keys).Error; err != nil {
					t.Fatal(err)
				}
				for _, k := range keys {
					if err := db.Exec("DELETE FROM object_cleanups WHERE object_key = ?", k).Error; err != nil {
						t.Fatal(err)
					}
				}
				if add != nil {
					if err := db.Create(add).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			newTasks := func(db *gorm.DB) string {
				var tasks []ObjectCleanup
				if err := db.Find(&tasks).Error; err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, c := range tasks {
					if c.CreatedAt.IsZero() {
						t.Fatalf("task %s lost its time", c.ObjectKey)
					}
					got = append(got, c.ObjectKey+"@"+c.S3Endpoint+"/"+c.S3Bucket)
				}
				sort.Strings(got)
				return strings.Join(got, " ")
			}
			oldKeys := func(db *gorm.DB) string {
				var keys []string
				if err := db.Table("object_cleanups").Order("object_key").Pluck("object_key", &keys).Error; err != nil {
					t.Fatal(err)
				}
				return strings.Join(keys, " ")
			}

			// The earlier version queued an untargeted task and, from #43, a
			// task whose endpoint it stored trimmed.
			db := open()
			if err := db.AutoMigrate(old); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("INSERT INTO object_cleanups (object_key, created_at) VALUES (?, ?)", "a", time.Now()).Error; err != nil {
				t.Fatal(err)
			}
			want43 := ""
			if is43 {
				if err := db.Create(&objectCleanupV2{ObjectKey: "b", S3Endpoint: "https://s3.example.com/gateway", S3Bucket: "bucket", CreatedAt: time.Now()}).Error; err != nil {
					t.Fatal(err)
				}
				want43 = "b"
			}

			db = upgrade()
			if got := newTasks(db); got != "a@/" {
				t.Fatalf("queue after upgrade = %q", got)
			}
			if got := oldKeys(db); got != want43 {
				t.Fatalf("object_cleanups after upgrade = %q, want %q", got, want43)
			}
			for _, endpoint := range []string{"https://a.example.com", "https://b.example.com"} {
				if err := db.Create(&ObjectCleanup{ObjectKey: "c", S3Endpoint: endpoint, S3Bucket: "bucket", CreatedAt: time.Now()}).Error; err != nil {
					t.Fatal(err)
				}
			}

			// Roll back: the earlier version cleans its own queue and adds a task.
			add := any(&objectCleanupV1{ObjectKey: "d", CreatedAt: time.Now()})
			if is43 {
				add = &objectCleanupV2{ObjectKey: "d", S3Endpoint: "https://s3.example.com", S3Bucket: "bucket", CreatedAt: time.Now()}
			}
			oldVersion(add)

			want, wantOld := "a@/ c@https://a.example.com/bucket c@https://b.example.com/bucket", "d"
			if !is43 {
				want, wantOld = "a@/ c@https://a.example.com/bucket c@https://b.example.com/bucket d@/", ""
			}
			for range 2 { // upgrade again, then a restart
				db = upgrade()
				if got := newTasks(db); got != want {
					t.Fatalf("queue after rollback and upgrade = %q, want %q", got, want)
				}
				if got := oldKeys(db); got != wantOld {
					t.Fatalf("object_cleanups after rollback and upgrade = %q, want %q", got, wantOld)
				}
			}
		})
	}
}
