package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func postCompleteDirectUpload(t *testing.T, db *gorm.DB, cfg *config.Config, uploadID string, parts []gin.H) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(gin.H{"parts": parts})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	return serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "uploadID", Value: uploadID}}
		CompleteDirectUpload(db, cfg)(c)
	}, req, nil)
}

func updateS3Target(db *gorm.DB, endpoint, bucket string) error {
	return db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": endpoint, "s3_bucket": bucket, "s3_access_key": "ak", "s3_secret_key": "sk",
	}).Error
}

func seedTargetedDirectUpload(t *testing.T, db *gorm.DB, s3 *fakeS3, v store.Variant, id, fileName string, content []byte) store.UploadSession {
	t.Helper()
	s := store.UploadSession{
		ID: id, ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_" + strings.TrimPrefix(id, "upl_"),
		FileName: fileName, SizeBytes: int64(len(content)), PartSize: directPartSize,
		S3Endpoint: s3.url, S3Bucket: "bucket", Status: directProcessing,
	}
	s.ObjectKey = releaseS3Key(s.ProductID, s.VariantID, s.ReleaseID, s.FileName)
	s3.mu.Lock()
	s3.objects[s.ObjectKey] = append([]byte(nil), content...)
	s3.mu.Unlock()
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSameS3Target(t *testing.T) {
	if !sameS3Target("https://s3.example.com", "bucket", "HTTPS://S3.Example.COM:443/", "bucket") {
		t.Error("normalized equivalent targets should match")
	}
	if !sameS3Target("http://S3.EXAMPLE.COM:80/gateway", "bucket", "http://s3.example.com/gateway/", "bucket") {
		t.Error("default port, uppercase host, and single trailing slash on path prefix should match")
	}
	if !sameS3Target("https://S3.EXAMPLE.COM:9000/prefix/gw", "bucket", "https://s3.example.com:9000/prefix/gw/", "bucket") {
		t.Error("custom port with uppercase host and normalized path prefix should match")
	}
	if sameS3Target("https://s3.example.com:9000/gw", "bucket", "https://s3.example.com/gw", "bucket") {
		t.Error("custom port must not match default port")
	}
	if sameS3Target("https://s3.example.com:80", "bucket", "https://s3.example.com", "bucket") {
		t.Error("non-default port 80 on https must not match default 443")
	}
	if sameS3Target("http://s3.example.com", "bucket", "https://s3.example.com", "bucket") {
		t.Error("distinct schemes must not match")
	}
	if sameS3Target("https://s3.example.com/gw//", "bucket", "https://s3.example.com/gw/", "bucket") {
		t.Error("distinct gateway slash paths must not match")
	}
	if sameS3Target("https://s3.example.com/Gateway", "bucket", "https://s3.example.com/gateway", "bucket") {
		t.Error("path prefix case differences must not match")
	}
	if sameS3Target("https://s3.example.com", "bucket", "https://s3.example.com", "Bucket") {
		t.Error("distinct bucket case must not match")
	}
	if sameS3Target("", "bucket", "https://s3.example.com", "bucket") || sameS3Target("https://s3.example.com", "", "https://s3.example.com", "bucket") {
		t.Error("empty endpoint or bucket must not match")
	}
	if sameS3Target("://bad-endpoint", "bucket", "://bad-endpoint", "bucket") {
		t.Error("invalid endpoints must not match")
	}
}

// Item 5: Storage switched S3 A -> S3 B mid-processing (unsigned).
// Release succeeds, Store B gets the exact bytes, and Store A's original object
// is deleted (or queued for Store A when Store A denies DELETE).
func TestDirectUploadMidProcessingSwitchS3AToS3B(t *testing.T) {
	t.Run("deletes original from store A", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		withUploadWorkdir(t)
		db := openHandlerTestDB(t)
		cfg := config.Default()
		v := seedVariant(t, db, "linux", "com.example.linux")
		s3B := newFakeS3(t, db)
		s3A := newFakeS3(t, db)
		s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m5_ok", "app.tar.gz", receiptPackage)

		s3A.mu.Lock()
		s3A.onGet = func(string) {
			if err := updateS3Target(db, s3B.url, "bucket"); err != nil {
				t.Errorf("switch to store B: %v", err)
			}
		}
		s3A.mu.Unlock()

		processDirectUpload(db, cfg, s.ID)

		var got store.UploadSession
		if err := db.First(&got, "id = ?", s.ID).Error; err != nil {
			t.Fatal(err)
		}
		if got.Status != directDone {
			t.Fatalf("session = %s (%s %s), want done", got.Status, got.ErrorCode, got.ErrorMessage)
		}
		var rel store.Release
		if err := db.First(&rel, "id = ?", s.ReleaseID).Error; err != nil {
			t.Fatalf("release not recorded: %v", err)
		}
		if rel.StoragePath != "s3://"+s.ObjectKey || rel.SHA256 != receiptSHA(receiptPackage) {
			t.Fatalf("release = %+v, want s3://%s sha=%s", rel, s.ObjectKey, receiptSHA(receiptPackage))
		}
		gotBytes, ok := s3B.get(s.ObjectKey)
		if !ok || !bytes.Equal(gotBytes, receiptPackage) {
			t.Fatalf("store B object ok=%v bytes=%q, want %q", ok, gotBytes, receiptPackage)
		}
		if s3A.has(s.ObjectKey) {
			t.Fatal("store A object should have been deleted after switching to store B")
		}
		if n := countRows(t, db, &store.ObjectCleanup{}, "1 = 1"); n != 0 {
			t.Fatalf("cleanup tasks = %d, want 0", n)
		}
	})

	t.Run("queues cleanup for store A when store A denies delete", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		withUploadWorkdir(t)
		db := openHandlerTestDB(t)
		cfg := config.Default()
		v := seedVariant(t, db, "linux", "com.example.linux")
		s3B := newFakeS3(t, db)
		s3A := newFakeS3(t, db)
		s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m5_deny", "app.tar.gz", receiptPackage)

		s3A.mu.Lock()
		s3A.denyDelete = true
		s3A.onGet = func(string) {
			if err := updateS3Target(db, s3B.url, "bucket"); err != nil {
				t.Errorf("switch to store B: %v", err)
			}
		}
		s3A.mu.Unlock()

		processDirectUpload(db, cfg, s.ID)

		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directDone {
			t.Fatalf("session = %s (%s %s), want done", got.Status, got.ErrorCode, got.ErrorMessage)
		}
		gotBytes, ok := s3B.get(s.ObjectKey)
		if !ok || !bytes.Equal(gotBytes, receiptPackage) {
			t.Fatalf("store B object ok=%v bytes=%q, want %q", ok, gotBytes, receiptPackage)
		}
		if !s3A.has(s.ObjectKey) {
			t.Fatal("store A object should remain while DELETE is denied")
		}
		var task store.ObjectCleanup
		if err := db.First(&task, "object_key = ?", s.ObjectKey).Error; err != nil {
			t.Fatalf("expected queued cleanup task for store A: %v", err)
		}
		if task.S3Endpoint != s3A.url || task.S3Bucket != "bucket" {
			t.Fatalf("cleanup task target = %s/%s, want %s/bucket", task.S3Endpoint, task.S3Bucket, s3A.url)
		}

		// Retrying while store B is active must leave store B's live release intact.
		s3B.resetRequests()
		retryObjectCleanups(db, cfg)
		if !s3B.has(s.ObjectKey) || len(s3B.requests()) != 0 {
			t.Fatalf("retry on store B touched store B: has=%v reqs=%+v", s3B.has(s.ObjectKey), s3B.requests())
		}
		if countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 1 {
			t.Fatal("store A cleanup task should stay queued while on store B")
		}

		// Switching back to store A cleans store A's orphan without touching store B.
		setS3Target(t, db, s3A.url, "bucket")
		s3A.mu.Lock()
		s3A.denyDelete = false
		s3A.mu.Unlock()
		retryObjectCleanups(db, cfg)
		if s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
			t.Fatal("store A orphan was not cleaned when store A became active again")
		}
		if gotB, ok := s3B.get(s.ObjectKey); !ok || !bytes.Equal(gotB, receiptPackage) {
			t.Fatal("store B's live release object was disturbed")
		}
	})
}

// Same-store macOS uploads preserve the original bytes and must NOT delete the
// live release object in Store A.
func TestDirectUploadSameStoreMacOSPreservesLiveObject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "macos", "com.example.mac")
	s3A := newFakeS3(t, db)

	origBytes := []byte("unsigned-macos-dmg-bytes")
	wantBytes := append([]byte(nil), origBytes...)

	s := seedTargetedDirectUpload(t, db, s3A, v, "upl_resign1", "app.dmg", origBytes)
	// Also normalize-vary the active settings URL mid-processing to verify
	// sameS3Target recognizes it as the same store.
	s3A.mu.Lock()
	s3A.onGet = func(string) {
		if err := updateS3Target(db, strings.ToUpper(s3A.url)+"/", "bucket"); err != nil {
			t.Errorf("update normalized store A URL: %v", err)
		}
	}
	s3A.mu.Unlock()
	s3A.resetRequests()

	processDirectUpload(db, cfg, s.ID)

	var got store.UploadSession
	db.First(&got, "id = ?", s.ID)
	if got.Status != directDone {
		t.Fatalf("session = %s (%s %s), want done", got.Status, got.ErrorCode, got.ErrorMessage)
	}
	var rel store.Release
	if err := db.First(&rel, "id = ?", s.ReleaseID).Error; err != nil {
		t.Fatalf("release not recorded: %v", err)
	}
	if rel.StoragePath != "s3://"+s.ObjectKey || rel.SHA256 != receiptSHA(wantBytes) {
		t.Fatalf("release = %+v, want pass-through sha %s", rel, receiptSHA(wantBytes))
	}
	stored, ok := s3A.get(s.ObjectKey)
	if !ok || !bytes.Equal(stored, wantBytes) {
		t.Fatalf("store A object ok=%v bytes=%q, want %q", ok, stored, wantBytes)
	}
	var sawPut, sawDelete bool
	for _, r := range s3A.requests() {
		if r.method == http.MethodPut && r.key == s.ObjectKey {
			sawPut = true
		}
		if r.method == http.MethodDelete {
			sawDelete = true
		}
	}
	if sawPut {
		t.Fatalf("unchanged same-store upload must not PUT over the live object, reqs=%+v", s3A.requests())
	}
	if sawDelete {
		t.Fatalf("same-store overwrite must not DELETE live object in store A, reqs=%+v", s3A.requests())
	}
	if n := countRows(t, db, &store.ObjectCleanup{}, "1 = 1"); n != 0 {
		t.Fatalf("cleanup tasks = %d, want 0", n)
	}
}

// Item 6: Storage switched S3 A -> local mid-processing when Store A denies DELETE.
// Release succeeds locally, Store A task is queued in object_cleanup_tasks, and
// cleaned once Store A is reachable.
func TestDirectUploadMidProcessingSwitchS3AToLocalQueuesCleanup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3A := newFakeS3(t, db)
	s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m6_local", "app.tar.gz", receiptPackage)

	s3A.mu.Lock()
	s3A.denyDelete = true
	s3A.onGet = func(string) {
		if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local").Error; err != nil {
			t.Errorf("switch to local: %v", err)
		}
	}
	s3A.mu.Unlock()

	processDirectUpload(db, cfg, s.ID)

	var got store.UploadSession
	db.First(&got, "id = ?", s.ID)
	if got.Status != directDone {
		t.Fatalf("session = %s (%s %s), want done", got.Status, got.ErrorCode, got.ErrorMessage)
	}
	var rel store.Release
	if err := db.First(&rel, "id = ?", s.ReleaseID).Error; err != nil {
		t.Fatalf("release not recorded: %v", err)
	}
	if strings.HasPrefix(rel.StoragePath, "s3://") {
		t.Fatalf("storage_path = %q, want local path", rel.StoragePath)
	}
	localBytes, err := os.ReadFile(filepath.FromSlash(rel.StoragePath))
	if err != nil || !bytes.Equal(localBytes, receiptPackage) {
		t.Fatalf("local release file err=%v bytes=%q, want %q", err, localBytes, receiptPackage)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.FromSlash(rel.StoragePath)), "meta.json")); err != nil {
		t.Fatalf("expected meta.json for local release: %v", err)
	}
	if !s3A.has(s.ObjectKey) {
		t.Fatal("store A object should remain while DELETE is denied")
	}
	var task store.ObjectCleanup
	if err := db.First(&task, "object_key = ?", s.ObjectKey).Error; err != nil {
		t.Fatalf("expected queued cleanup task for store A: %v", err)
	}
	if task.S3Endpoint != s3A.url || task.S3Bucket != "bucket" {
		t.Fatalf("cleanup task target = %s/%s, want %s/bucket", task.S3Endpoint, task.S3Bucket, s3A.url)
	}

	// Still denied: task stays queued.
	retryObjectCleanups(db, cfg)
	if !s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 1 {
		t.Fatal("cleanup task should stay queued while store A still denies delete")
	}

	// Once Store A is reachable (even while storage_type remains local with A's creds),
	// retryObjectCleanups deletes the orphan from Store A.
	s3A.mu.Lock()
	s3A.denyDelete = false
	s3A.mu.Unlock()
	retryObjectCleanups(db, cfg)
	if s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
		t.Fatal("store A orphan was not cleaned once store A became reachable")
	}
	if _, err := os.Stat(filepath.FromSlash(rel.StoragePath)); err != nil {
		t.Fatalf("local release file should still exist: %v", err)
	}
}

// Item 4a: Storage switched S3 A -> S3 B (or local) before CompleteDirectUpload
// returns 409 STORAGE_CHANGED, marks session failed, and sends no requests to Store B.
func TestCompleteDirectUploadRejectsStorageChanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3B := newFakeS3(t, db)
	s3A := newFakeS3(t, db)

	startUpload := func() store.UploadSession {
		setS3Target(t, db, s3A.url, "bucket")
		rr := postReceiptJSON(t, StartDirectUpload(db, cfg), gin.H{
			"variant_id": v.ID, "file_name": "app.tar.gz", "size": len(receiptPackage),
		})
		if rr.Code != http.StatusCreated {
			t.Fatalf("StartDirectUpload: %d %s", rr.Code, rr.Body)
		}
		data := decodeJSON(t, rr)["data"].(map[string]any)
		upID := data["upload"].(map[string]any)["id"].(string)
		var s store.UploadSession
		if err := db.First(&s, "id = ?", upID).Error; err != nil {
			t.Fatal(err)
		}
		if s.S3Endpoint != s3A.url || s.S3Bucket != "bucket" {
			t.Fatalf("recorded session target = %s/%s, want %s/bucket", s.S3Endpoint, s.S3Bucket, s3A.url)
		}
		return s
	}

	t.Run("S3 A to S3 B", func(t *testing.T) {
		s := startUpload()
		setS3Target(t, db, s3B.url, "bucket")
		s3B.resetRequests()

		rr := postCompleteDirectUpload(t, db, cfg, s.ID, []gin.H{{"number": 1, "etag": `"e1"`}})
		if rr.Code != http.StatusConflict || errorCode(t, rr) != "STORAGE_CHANGED" {
			t.Fatalf("CompleteDirectUpload = %d %s, want 409 STORAGE_CHANGED", rr.Code, rr.Body)
		}
		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
			t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
		}
		if reqs := s3B.requests(); len(reqs) != 0 {
			t.Fatalf("store B received requests after storage switch: %+v", reqs)
		}
	})

	t.Run("S3 A to local", func(t *testing.T) {
		s := startUpload()
		if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local").Error; err != nil {
			t.Fatal(err)
		}
		s3A.resetRequests()

		rr := postCompleteDirectUpload(t, db, cfg, s.ID, []gin.H{{"number": 1, "etag": `"e1"`}})
		if rr.Code != http.StatusConflict || errorCode(t, rr) != "STORAGE_CHANGED" {
			t.Fatalf("CompleteDirectUpload = %d %s, want 409 STORAGE_CHANGED", rr.Code, rr.Body)
		}
		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
			t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
		}
		if reqs := s3A.requests(); len(reqs) != 0 {
			t.Fatalf("store A should not receive requests after switching to local: %+v", reqs)
		}
	})
}

// Item 4b: Storage switched S3 A -> S3 B before processDirectUpload.
// Session fails with STORAGE_CHANGED, Store B receives no GET/DELETE, Store A's
// object is queued in object_cleanup_tasks, and switching back to A +
// retryObjectCleanups deletes it from A.
func TestProcessDirectUploadSwitchS3AToS3BBeforeProcessing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3A := newFakeS3(t, db)
	s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m4b", "app.tar.gz", receiptPackage)

	s3B := newFakeS3(t, db)
	storeBData := []byte("unrelated object in store B")
	s3B.mu.Lock()
	s3B.objects[s.ObjectKey] = storeBData
	s3B.mu.Unlock()
	s3B.resetRequests()

	processDirectUpload(db, cfg, s.ID)

	var got store.UploadSession
	db.First(&got, "id = ?", s.ID)
	if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
		t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
	}
	if n := countRows(t, db, &store.Release{}, "id = ?", s.ReleaseID); n != 0 {
		t.Fatal("release should not be recorded after STORAGE_CHANGED")
	}
	if reqs := s3B.requests(); len(reqs) != 0 {
		t.Fatalf("store B should receive no GET/DELETE requests, got %+v", reqs)
	}
	if b, ok := s3B.get(s.ObjectKey); !ok || !bytes.Equal(b, storeBData) {
		t.Fatal("store B object must remain untouched")
	}
	var task store.ObjectCleanup
	if err := db.First(&task, "object_key = ?", s.ObjectKey).Error; err != nil {
		t.Fatalf("expected queued cleanup for store A: %v", err)
	}
	if task.S3Endpoint != s3A.url || task.S3Bucket != "bucket" {
		t.Fatalf("cleanup task target = %s/%s, want %s/bucket", task.S3Endpoint, task.S3Bucket, s3A.url)
	}
	if !s3A.has(s.ObjectKey) {
		t.Fatal("store A object should still exist until store A is active again")
	}

	// Switch back to store A and retry cleanups.
	setS3Target(t, db, s3A.url, "bucket")
	retryObjectCleanups(db, cfg)
	if s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
		t.Fatal("retryObjectCleanups did not delete store A's object after switching back")
	}
	if b, ok := s3B.get(s.ObjectKey); !ok || !bytes.Equal(b, storeBData) {
		t.Fatal("store B object was modified")
	}
}

// Item 4c: Storage switched S3 A -> local (with Store A creds still configured)
// before processDirectUpload fails with STORAGE_CHANGED and deletes Store A's
// object (or queues it if denied).
func TestProcessDirectUploadSwitchS3AToLocalBeforeProcessing(t *testing.T) {
	t.Run("deletes store A object immediately when allowed", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		withUploadWorkdir(t)
		db := openHandlerTestDB(t)
		cfg := config.Default()
		v := seedVariant(t, db, "linux", "com.example.linux")
		s3A := newFakeS3(t, db)
		s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m4c_del", "app.tar.gz", receiptPackage)

		if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local").Error; err != nil {
			t.Fatal(err)
		}
		processDirectUpload(db, cfg, s.ID)

		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
			t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
		}
		if s3A.has(s.ObjectKey) {
			t.Fatal("store A object should have been deleted immediately")
		}
		if n := countRows(t, db, &store.ObjectCleanup{}, "1 = 1"); n != 0 {
			t.Fatalf("cleanup tasks = %d, want 0", n)
		}
	})

	t.Run("queues store A object when delete is denied", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		withUploadWorkdir(t)
		db := openHandlerTestDB(t)
		cfg := config.Default()
		v := seedVariant(t, db, "linux", "com.example.linux")
		s3A := newFakeS3(t, db)
		s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m4c_deny", "app.tar.gz", receiptPackage)

		s3A.mu.Lock()
		s3A.denyDelete = true
		s3A.mu.Unlock()
		if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local").Error; err != nil {
			t.Fatal(err)
		}
		processDirectUpload(db, cfg, s.ID)

		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
			t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
		}
		if !s3A.has(s.ObjectKey) {
			t.Fatal("store A object should remain while DELETE is denied")
		}
		if countRows(t, db, &store.ObjectCleanup{}, "object_key = ? AND s3_endpoint = ? AND s3_bucket = ?", s.ObjectKey, s3A.url, "bucket") != 1 {
			t.Fatal("expected cleanup task queued for store A")
		}

		s3A.mu.Lock()
		s3A.denyDelete = false
		s3A.mu.Unlock()
		retryObjectCleanups(db, cfg)
		if s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
			t.Fatal("retryObjectCleanups did not delete store A's object once reachable")
		}
	})

	t.Run("queues store A object when S3 credentials are cleared", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		withUploadWorkdir(t)
		db := openHandlerTestDB(t)
		cfg := config.Default()
		v := seedVariant(t, db, "linux", "com.example.linux")
		s3A := newFakeS3(t, db)
		s := seedTargetedDirectUpload(t, db, s3A, v, "upl_m4c_cleared", "app.tar.gz", receiptPackage)

		if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
			"storage_type": "local", "s3_endpoint": "", "s3_bucket": "", "s3_access_key": "", "s3_secret_key": "",
		}).Error; err != nil {
			t.Fatal(err)
		}
		processDirectUpload(db, cfg, s.ID)

		var got store.UploadSession
		db.First(&got, "id = ?", s.ID)
		if got.Status != directFailed || got.ErrorStatus != http.StatusConflict || got.ErrorCode != "STORAGE_CHANGED" {
			t.Fatalf("session = %+v, want failed 409 STORAGE_CHANGED", got)
		}
		if !s3A.has(s.ObjectKey) {
			t.Fatal("store A object should remain until store A credentials return")
		}
		if countRows(t, db, &store.ObjectCleanup{}, "object_key = ? AND s3_endpoint = ? AND s3_bucket = ?", s.ObjectKey, s3A.url, "bucket") != 1 {
			t.Fatal("expected cleanup task queued for store A")
		}

		setS3Target(t, db, s3A.url, "bucket")
		retryObjectCleanups(db, cfg)
		if s3A.has(s.ObjectKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
			t.Fatal("retryObjectCleanups did not delete store A's object once credentials returned")
		}
	})
}

// Item 4d: expireDirectUploads must not send AbortMultipartUpload to Store B
// for a Store A session.
func TestExpireDirectUploadsSkipsAbortForDifferentStore(t *testing.T) {
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3A := newFakeS3(t, db)
	s3B := newFakeS3(t, db)

	expiredAt := time.Now().Add(-directURLTTL - time.Hour)
	sA := store.UploadSession{
		ID: "upl_exp_a", ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_exp_a",
		FileName: "app.tar.gz", SizeBytes: 100, PartSize: directPartSize,
		ObjectKey: releaseS3Key(v.ProductID, v.ID, "rel_exp_a", "app.tar.gz"), MultipartID: "up-a",
		S3Endpoint: s3A.url, S3Bucket: "bucket", Status: directUploading, CreatedAt: expiredAt,
	}
	sB := store.UploadSession{
		ID: "upl_exp_b", ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_exp_b",
		FileName: "app.tar.gz", SizeBytes: 100, PartSize: directPartSize,
		ObjectKey: releaseS3Key(v.ProductID, v.ID, "rel_exp_b", "app.tar.gz"), MultipartID: "up-b",
		S3Endpoint: s3B.url, S3Bucket: "bucket", Status: directUploading, CreatedAt: expiredAt,
	}
	for _, s := range []store.UploadSession{sA, sB} {
		if err := db.Create(&s).Error; err != nil {
			t.Fatal(err)
		}
	}

	setS3Target(t, db, s3B.url, "bucket")
	s3A.resetRequests()
	s3B.resetRequests()

	expireDirectUploads(db, cfg)

	for _, id := range []string{sA.ID, sB.ID} {
		var got store.UploadSession
		db.First(&got, "id = ?", id)
		if got.Status != directFailed || got.ErrorStatus != http.StatusGone || got.ErrorCode != "UPLOAD_EXPIRED" {
			t.Fatalf("session %s = %+v, want failed 410 UPLOAD_EXPIRED", id, got)
		}
	}
	if reqs := s3A.requests(); len(reqs) != 0 {
		t.Fatalf("store A should not receive requests while store B is active: %+v", reqs)
	}
	reqsB := s3B.requests()
	if len(reqsB) != 1 || reqsB[0].method != http.MethodDelete || reqsB[0].key != sB.ObjectKey || reqsB[0].uploadID != "up-b" {
		t.Fatalf("store B requests = %+v, want only abort for %s (up-b)", reqsB, sB.ObjectKey)
	}
}

// Legacy UploadSession rows created before S3Endpoint/S3Bucket were recorded
// keep their fallback behavior across complete, process, and expire.
func TestDirectUploadLegacySessionWithoutRecordedTarget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3A := newFakeS3(t, db)

	legacyKey := releaseS3Key(v.ProductID, v.ID, "rel_legacy1", "app.tar.gz")
	legacy := store.UploadSession{
		ID: "upl_legacy1", ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_legacy1",
		FileName: "app.tar.gz", SizeBytes: int64(len(receiptPackage)), PartSize: directPartSize,
		ObjectKey: legacyKey, MultipartID: "up-legacy1", Status: directUploading,
	}
	s3A.mu.Lock()
	s3A.objects[legacyKey] = append([]byte(nil), receiptPackage...)
	s3A.mu.Unlock()
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}

	// Drain any leftover wake signal from earlier tests before completing.
	select {
	case <-directUploadWake:
	default:
	}

	// Legacy complete + process succeeds on current S3.
	rr := postCompleteDirectUpload(t, db, cfg, legacy.ID, []gin.H{{"number": 1, "etag": `"e1"`}})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("legacy CompleteDirectUpload = %d %s, want 202", rr.Code, rr.Body)
	}
	select {
	case <-directUploadWake:
	case <-time.After(time.Second):
		t.Fatal("expected directUploadWake signal after CompleteDirectUpload")
	}
	var queued store.UploadSession
	if err := db.First(&queued, "id = ?", legacy.ID).Error; err != nil || queued.Status != directProcessing {
		t.Fatalf("queued session = %+v (err=%v), want status=%s", queued, err, directProcessing)
	}
	processDirectUpload(db, cfg, legacy.ID)

	var got store.UploadSession
	db.First(&got, "id = ?", legacy.ID)
	if got.Status != directDone {
		t.Fatalf("legacy session = %+v, want done", got)
	}
	var rel store.Release
	if err := db.First(&rel, "id = ?", legacy.ReleaseID).Error; err != nil || rel.StoragePath != "s3://"+legacyKey {
		t.Fatalf("legacy release = %+v err=%v", rel, err)
	}

	// Legacy expire still aborts on current S3.
	expired := store.UploadSession{
		ID: "upl_legacy_exp", ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_legacy_exp",
		FileName: "app.tar.gz", SizeBytes: 100, PartSize: directPartSize,
		ObjectKey: releaseS3Key(v.ProductID, v.ID, "rel_legacy_exp", "app.tar.gz"), MultipartID: "up-legacy-exp",
		Status: directUploading, CreatedAt: time.Now().Add(-directURLTTL - time.Hour),
	}
	if err := db.Create(&expired).Error; err != nil {
		t.Fatal(err)
	}
	s3A.resetRequests()
	expireDirectUploads(db, cfg)
	reqs := s3A.requests()
	if len(reqs) != 1 || reqs[0].method != http.MethodDelete || reqs[0].uploadID != "up-legacy-exp" {
		t.Fatalf("legacy expire requests = %+v, want abort up-legacy-exp", reqs)
	}

	// Legacy complete when S3 is unavailable preserves DIRECT_UPLOAD_UNAVAILABLE.
	unavail := store.UploadSession{
		ID: "upl_legacy_local", ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_legacy_local",
		FileName: "app.tar.gz", SizeBytes: int64(len(receiptPackage)), PartSize: directPartSize,
		ObjectKey: releaseS3Key(v.ProductID, v.ID, "rel_legacy_local", "app.tar.gz"), MultipartID: "up-legacy-local",
		Status: directUploading,
	}
	if err := db.Create(&unavail).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local").Error; err != nil {
		t.Fatal(err)
	}
	rr = postCompleteDirectUpload(t, db, cfg, unavail.ID, []gin.H{{"number": 1, "etag": `"e1"`}})
	if rr.Code != http.StatusConflict || errorCode(t, rr) != "DIRECT_UPLOAD_UNAVAILABLE" {
		t.Fatalf("legacy complete on local = %d %s, want 409 DIRECT_UPLOAD_UNAVAILABLE", rr.Code, rr.Body)
	}
}
