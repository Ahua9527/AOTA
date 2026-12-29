package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestServerlessSecretAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.ServerlessSecret = []byte("serverless-test-secret-key")

	r := gin.New()
	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	grp := r.Group("/internal/serverless", RequireServerlessSecret(cfg))
	grp.POST("/tick", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/healthz unexpected status: %d", w.Code)
	}

	// /internal/serverless/tick rejects missing or invalid credentials.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/serverless/tick", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("tick without secret: got %d, want 401", w.Code)
	}

	// Shared secret header succeeds.
	req := httptest.NewRequest(http.MethodPost, "/internal/serverless/tick", nil)
	req.Header.Set(serverlessSecretHeader, string(cfg.Server.ServerlessSecret))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tick with secret header: got %d, want 200", w.Code)
	}

	// Valid HMAC header succeeds; expired timestamp fails.
	body := []byte(`{"ping":true}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := signServerlessRequest(cfg.Server.ServerlessSecret, ts, http.MethodPost, "/internal/serverless/tick", body)
	req = httptest.NewRequest(http.MethodPost, "/internal/serverless/tick", bytes.NewReader(body))
	req.Header.Set(serverlessTSHeader, ts)
	req.Header.Set(serverlessSigHeader, sig)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tick with HMAC: got %d, want 200", w.Code)
	}

	oldTS := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	oldSig := signServerlessRequest(cfg.Server.ServerlessSecret, oldTS, http.MethodPost, "/internal/serverless/tick", body)
	req = httptest.NewRequest(http.MethodPost, "/internal/serverless/tick", bytes.NewReader(body))
	req.Header.Set(serverlessTSHeader, oldTS)
	req.Header.Set(serverlessSigHeader, oldSig)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("tick with stale HMAC: got %d, want 401", w.Code)
	}
}

func TestReadCacheDisabledWhenTTLZero(t *testing.T) {
	db := openAdminProductsTestDB(t)
	ConfigureDBReadCache(db, 0)
	defer ConfigureDBReadCache(db, cacheTTL)

	if err := db.Create(&store.SystemSettings{ID: "default", PrimaryDomain: "https://one.example.com", Organization: "One"}).Error; err != nil {
		// Row may already exist from AutoMigrate.
		_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("primary_domain", "https://one.example.com").Error
	}
	s1, ok := getCachedSettings(db)
	if !ok || s1.PrimaryDomain != "https://one.example.com" {
		t.Fatalf("unexpected settings: %+v ok=%v", s1, ok)
	}
	// Bypass GORM callbacks via raw SQL; disabled cache must still observe the new value.
	if err := db.Exec("UPDATE system_settings SET primary_domain = 'https://two.example.com' WHERE id = 'default'").Error; err != nil {
		t.Fatal(err)
	}
	s2, ok := getCachedSettings(db)
	if !ok || s2.PrimaryDomain != "https://two.example.com" {
		t.Fatalf("cache served stale value with ttl=0: got %q", s2.PrimaryDomain)
	}
}

func TestServerlessResignJobQueueDeduplicatesAndDispatchesCloudTasks(t *testing.T) {
	db := openAdminProductsTestDB(t)
	var mu sync.Mutex
	var createdTasks []map[string]any

	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gcp-tok-123"})
	}))
	defer metaSrv.Close()

	tasksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gcp-tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		createdTasks = append(createdTasks, body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "task-1"})
	}))
	defer tasksSrv.Close()

	oldMeta, oldTasks := gcpMetadataTokenURL, gcpCloudTasksBaseURL
	gcpMetadataTokenURL, gcpCloudTasksBaseURL = metaSrv.URL, tasksSrv.URL
	defer func() { gcpMetadataTokenURL, gcpCloudTasksBaseURL = oldMeta, oldTasks }()

	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.ServerlessSecret = []byte("serverless-secret-123456")
	cfg.Server.CloudTasks.Queue = "projects/p1/locations/us-central1/queues/aota"
	cfg.Server.CloudTasks.TargetOrigin = "https://aota.run.app"
	cfg.Server.CloudTasks.ServiceAccount = "runner@p1.iam.gserviceaccount.com"

	rel := store.Release{ID: "rel_srv1", VariantID: "var_srv1", Version: "1.0.0", Build: 1}
	job1, err := enqueueServerlessResignJob(db, cfg, rel, []store.IOSDevice{{ID: "dev_a"}, {ID: "dev_b"}})
	if err != nil {
		t.Fatalf("enqueue job1: %v", err)
	}
	job2, err := enqueueServerlessResignJob(db, cfg, rel, []store.IOSDevice{{ID: "dev_b"}, {ID: "dev_c"}})
	if err != nil {
		t.Fatalf("enqueue job2: %v", err)
	}
	if job1 != job2 {
		t.Fatalf("expected pending resign job reuse, got %s vs %s", job1, job2)
	}
	var row store.ResignJob
	if err := db.Where("id = ?", job1).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	var devIDs []string
	_ = json.Unmarshal([]byte(row.DeviceIDsJSON), &devIDs)
	if len(devIDs) != 3 || !strings.Contains(row.DeviceIDsJSON, "dev_c") {
		t.Fatalf("expected merged 3 devices, got %v", devIDs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(createdTasks) != 2 {
		t.Fatalf("expected 2 Cloud Tasks dispatches, got %d", len(createdTasks))
	}
}

func TestServerlessTickDeliversWebhooksAndProcessesEmptyQueue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openAdminProductsTestDB(t)
	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.ServerlessSecret = []byte("serverless-secret-123456")

	var delivered bool
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered = true
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	p := store.Product{ID: "prd_tick", Slug: "tick-app", Name: "Tick App", Published: true}
	v := store.Variant{ID: "var_tick", ProductID: p.ID, Platform: "macos", Published: true}
	oldTime := time.Now().Add(-10 * time.Minute)
	rel := store.Release{ID: "rel_tick", VariantID: v.ID, Version: "1.0.0", Build: 1, CreatedAt: oldTime}
	hook := store.ProductWebhook{ProductID: p.ID, Kind: "json", URL: hookSrv.URL, NotifiedAt: oldTime.Add(-time.Hour)}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&v).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&rel).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&hook).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.POST("/internal/serverless/tick", RequireServerlessSecret(cfg), ServerlessTick(db, cfg))
	req := httptest.NewRequest(http.MethodPost, "/internal/serverless/tick", nil)
	req.Header.Set(serverlessSecretHeader, string(cfg.Server.ServerlessSecret))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tick status=%d body=%s", w.Code, w.Body.String())
	}
	if !delivered {
		t.Fatal("expected ServerlessTick to deliver pending product webhook")
	}
}

func TestCompleteDirectUploadDispatchesTaskInServerlessMode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openAdminProductsTestDB(t)
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"abc"</ETag></CompleteMultipartUploadResult>`))
		case http.MethodHead:
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer s3Srv.Close()

	var mu sync.Mutex
	var gotBody map[string]string
	var gotSig string
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, &gotBody)
		gotSig = r.Header.Get(serverlessSigHeader)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer dispatchSrv.Close()

	oldPrivate := privateS3Client
	privateS3Client = func(settings store.SystemSettings) (*s3client.Client, error) {
		return s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey), nil
	}
	defer func() { privateS3Client = oldPrivate }()

	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   s3Srv.URL,
		"s3_bucket":     "bucket",
		"s3_access_key": "ak",
		"s3_secret_key": "sk",
	}).Error
	p := store.Product{ID: "prd_du", Slug: "du", Name: "DU", Published: true}
	v := store.Variant{ID: "var_du", ProductID: p.ID, Platform: "macos", Published: true}
	sess := store.UploadSession{
		ID: "upl_srv1", ProductID: p.ID, VariantID: v.ID, ReleaseID: "rel_du",
		FileName: "app.dmg", SizeBytes: 1024, PartSize: directPartSize, ObjectKey: "uploads/prd_du/var_du/rel_du/app.dmg",
		MultipartID: "mp-1", S3Endpoint: s3Srv.URL, S3Bucket: "bucket", Status: directUploading,
	}
	_ = db.Create(&p).Error
	_ = db.Create(&v).Error
	_ = db.Create(&sess).Error

	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.PrivateS3 = true
	cfg.Server.ServerlessSecret = []byte("serverless-secret-123456")
	cfg.Server.TaskDispatchURL = dispatchSrv.URL + "/dispatch"

	r := gin.New()
	r.POST("/admin/api/uploads/:uploadID/complete", CompleteDirectUpload(db, cfg))
	req := httptest.NewRequest(http.MethodPost, "/admin/api/uploads/upl_srv1/complete", strings.NewReader(`{"parts":[{"number":1,"etag":"\"e1\""}]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("complete status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBody["kind"] != "upload" || gotBody["id"] != "upl_srv1" || !strings.HasPrefix(gotSig, "sha256=") {
		t.Fatalf("unexpected task dispatch: body=%v sig=%q", gotBody, gotSig)
	}
}

func TestGCPMetadataTokenCacheSingleflightExpiryAnd401Refresh(t *testing.T) {
	resetGCPMetadataTokenCache()
	t.Cleanup(resetGCPMetadataTokenCache)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origNow := gcpTokenNow
	gcpTokenNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	defer func() { gcpTokenNow = origNow }()

	var metaCalls atomic.Int64
	var metaExpiresIn atomic.Int64
	metaExpiresIn.Store(300) // 300s -> cached for 300-60 = 240s

	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := metaCalls.Add(1)
		time.Sleep(15 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("gcp-token-%d", n),
			"expires_in":   metaExpiresIn.Load(),
		})
	}))
	defer metaSrv.Close()

	var taskCalls atomic.Int64
	tasksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		taskCalls.Add(1)
		// Reject token #2 with 401 to verify automatic cache invalidation + single retry.
		if r.Header.Get("Authorization") == "Bearer gcp-token-2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "ok"})
	}))
	defer tasksSrv.Close()

	oldMeta, oldTasks := gcpMetadataTokenURL, gcpCloudTasksBaseURL
	gcpMetadataTokenURL, gcpCloudTasksBaseURL = metaSrv.URL, tasksSrv.URL
	defer func() { gcpMetadataTokenURL, gcpCloudTasksBaseURL = oldMeta, oldTasks }()

	// 1. 16 concurrent cold callers deduplicate into 1 metadata HTTP fetch.
	tokens := make([]string, 16)
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, err := fetchGCPMetadataToken(context.Background())
			if err != nil {
				t.Errorf("fetch #%d: %v", idx, err)
				return
			}
			tokens[idx] = tok
		}(i)
	}
	wg.Wait()
	if metaCalls.Load() != 1 {
		t.Fatalf("expected singleflight to issue 1 metadata call, got %d", metaCalls.Load())
	}
	for i, tok := range tokens {
		if tok != "gcp-token-1" {
			t.Fatalf("token[%d]=%q, want gcp-token-1", i, tok)
		}
	}

	// 2. Within expires_in - 60s (at +239s), cached token is still reused.
	clockMu.Lock()
	curTime = curTime.Add(239 * time.Second)
	clockMu.Unlock()
	if tok, err := fetchGCPMetadataToken(context.Background()); err != nil || tok != "gcp-token-1" || metaCalls.Load() != 1 {
		t.Fatalf("expected cached token at +239s: tok=%q err=%v calls=%d", tok, err, metaCalls.Load())
	}

	// 3. Past expires_in - 60s (at +241s), expired token refreshes automatically.
	clockMu.Lock()
	curTime = curTime.Add(2 * time.Second)
	clockMu.Unlock()
	if tok, err := fetchGCPMetadataToken(context.Background()); err != nil || tok != "gcp-token-2" || metaCalls.Load() != 2 {
		t.Fatalf("expected refreshed token at +241s: tok=%q err=%v calls=%d", tok, err, metaCalls.Load())
	}

	// 4. Cloud Tasks HTTP 401 invalidates gcp-token-2, fetches gcp-token-3, retries once, and succeeds.
	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.ServerlessSecret = []byte("serverless-secret-123456")
	cfg.Server.CloudTasks.Queue = "projects/p/locations/us/queues/q"
	cfg.Server.CloudTasks.TargetOrigin = "https://aota.run.app"
	if err := dispatchCloudTask(context.Background(), cfg, "resign", "rsj_401"); err != nil {
		t.Fatalf("expected 401 refresh retry to succeed, got %v", err)
	}
	if metaCalls.Load() != 3 || taskCalls.Load() != 2 {
		t.Fatalf("expected 3 metadata calls and 2 task calls (401 + retry), got meta=%d tasks=%d", metaCalls.Load(), taskCalls.Load())
	}

	// 5. Short-lived token (expires_in <= 60s) is not cached.
	resetGCPMetadataTokenCache()
	metaExpiresIn.Store(45)
	if _, err := fetchGCPMetadataToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchGCPMetadataToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if metaCalls.Load() != 5 {
		t.Fatalf("expected expires_in<=60s token to bypass cache (5 total calls), got %d", metaCalls.Load())
	}
}

func TestDispatchCloudTasksBatchBoundedConcurrencyAndErrors(t *testing.T) {
	resetGCPMetadataTokenCache()
	t.Cleanup(resetGCPMetadataTokenCache)

	var metaCalls, taskCalls, active, peakActive atomic.Int64
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaCalls.Add(1)
		time.Sleep(10 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "batch-tok", "expires_in": 3600})
	}))
	defer metaSrv.Close()

	tasksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := peakActive.Load()
			if cur <= prev || peakActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)
		taskCalls.Add(1)
		time.Sleep(20 * time.Millisecond)

		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "/rsj_03") || strings.Contains(string(raw), "/rsj_14") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "ok"})
	}))
	defer tasksSrv.Close()

	oldMeta, oldTasks := gcpMetadataTokenURL, gcpCloudTasksBaseURL
	gcpMetadataTokenURL, gcpCloudTasksBaseURL = metaSrv.URL, tasksSrv.URL
	defer func() { gcpMetadataTokenURL, gcpCloudTasksBaseURL = oldMeta, oldTasks }()

	cfg := config.Default()
	cfg.Server.Serverless = true
	cfg.Server.ServerlessSecret = []byte("serverless-secret-123456")
	cfg.Server.CloudTasks.Queue = "projects/p/locations/us/queues/q"
	cfg.Server.CloudTasks.TargetOrigin = "https://aota.run.app"

	tasks := make([]serverlessTask, 20)
	for i := range tasks {
		tasks[i] = serverlessTask{Kind: "resign", ID: fmt.Sprintf("rsj_%02d", i)}
	}
	errs := dispatchCloudTasksBatch(context.Background(), cfg, tasks, 8)
	if len(errs) != 20 {
		t.Fatalf("len(errs)=%d, want 20", len(errs))
	}
	if metaCalls.Load() != 1 || taskCalls.Load() != 20 {
		t.Fatalf("expected 1 metadata call and 20 task calls, got meta=%d tasks=%d", metaCalls.Load(), taskCalls.Load())
	}
	if peakActive.Load() < 2 || peakActive.Load() > 8 {
		t.Fatalf("expected peak concurrency in [2,8], got %d", peakActive.Load())
	}
	for i, err := range errs {
		wantErr := i == 3 || i == 14
		if (err != nil) != wantErr {
			t.Fatalf("errs[%d]=%v, wantErr=%v", i, err, wantErr)
		}
	}
}
