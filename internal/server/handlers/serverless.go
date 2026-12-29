package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	serverlessSecretHeader = "X-AOTA-Serverless-Secret"
	serverlessTSHeader     = "X-AOTA-Serverless-Timestamp"
	serverlessSigHeader    = "X-AOTA-Serverless-Signature"

	serverlessMaxSkew     = 300
	directUploadLeaseTTL  = 20 * time.Minute
	resignJobLeaseTTL     = 20 * time.Minute
	maxResignJobAttempts  = 3
	resignJobStatusPend   = "pending"
	resignJobStatusRun    = "running"
	resignJobStatusDone   = "done"
	resignJobStatusFailed = "failed"

	gcpTokenRefreshSkew                  = 60 * time.Second
	defaultGCPTokenTTL                   = 5 * time.Minute
	maxGCPTokenCacheEntries              = 16
	defaultServerlessDispatchConcurrency = 8
)

var (
	gcpMetadataTokenURL  = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	gcpCloudTasksBaseURL = "https://cloudtasks.googleapis.com/v2"
	serverlessHTTPClient = newServerlessHTTPClient()
	gcpTokenNow          = time.Now
)

func newServerlessHTTPClient() *http.Client {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := tr.Clone()
		cloned.MaxIdleConns = 64
		cloned.MaxIdleConnsPerHost = 16
		cloned.IdleConnTimeout = 90 * time.Second
		return &http.Client{Timeout: 10 * time.Second, Transport: cloned}
	}
	return &http.Client{Timeout: 10 * time.Second}
}

var serverlessDBs sync.Map

func markServerlessDB(db *gorm.DB, cfg *config.Config) {
	if db != nil && cfg != nil && cfg.Server.Serverless {
		serverlessDBs.Store(db, struct{}{})
	}
}

func isServerlessMode(db *gorm.DB) bool {
	if v := strings.TrimSpace(os.Getenv("AOTA_SERVERLESS")); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil && enabled {
			return true
		}
	}
	if db != nil {
		if _, ok := serverlessDBs.Load(db); ok {
			return true
		}
	}
	return false
}

type cachedGCPToken struct {
	token     string
	expiresAt time.Time
}

type gcpTokenFlight struct {
	done  chan struct{}
	token string
	err   error
}

var gcpTokenCache = struct {
	mu       sync.Mutex
	entries  map[string]cachedGCPToken
	inflight map[string]*gcpTokenFlight
}{
	entries:  map[string]cachedGCPToken{},
	inflight: map[string]*gcpTokenFlight{},
}

func invalidateGCPMetadataToken(tokenURL, expectedToken string) {
	gcpTokenCache.mu.Lock()
	if cur, ok := gcpTokenCache.entries[tokenURL]; ok && (expectedToken == "" || cur.token == expectedToken) {
		delete(gcpTokenCache.entries, tokenURL)
	}
	gcpTokenCache.mu.Unlock()
}

func resetGCPMetadataTokenCache() {
	gcpTokenCache.mu.Lock()
	clear(gcpTokenCache.entries)
	gcpTokenCache.mu.Unlock()
}

// signServerlessRequest computes sha256=<hex HMAC-SHA256(secret, ts + "\n" + method + "\n" + path + "\n" + sha256Hex(body))>.
func signServerlessRequest(secret []byte, timestamp, method, path string, body []byte) string {
	sum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.ToUpper(method)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(path))
	mac.Write([]byte("\n"))
	mac.Write([]byte(hex.EncodeToString(sum[:])))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func constantTimeMatch(expected, got []byte) bool {
	return len(expected) > 0 && len(got) == len(expected) && subtle.ConstantTimeCompare(expected, got) == 1
}

// RequireServerlessSecret guards /internal/serverless/* endpoints using either
// X-AOTA-Serverless-Secret or HMAC-SHA256 timestamped signature headers.
func RequireServerlessSecret(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		secret := cfg.Server.ServerlessSecret
		if len(secret) == 0 {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": gin.H{"code": "SERVERLESS_SECRET_MISSING", "message": "AOTA_SERVERLESS_SECRET is not configured"}})
			return
		}
		if raw := strings.TrimSpace(c.GetHeader(serverlessSecretHeader)); raw != "" {
			if constantTimeMatch(secret, []byte(raw)) {
				c.Next()
				return
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "invalid serverless secret"}})
			return
		}
		ts := strings.TrimSpace(c.GetHeader(serverlessTSHeader))
		sig := strings.TrimSpace(c.GetHeader(serverlessSigHeader))
		if ts == "" || sig == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "missing serverless credentials"}})
			return
		}
		tsInt, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "invalid serverless timestamp"}})
			return
		}
		diff := time.Now().Unix() - tsInt
		if diff < -serverlessMaxSkew || diff > serverlessMaxSkew {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "expired serverless timestamp"}})
			return
		}
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"ok": false, "error": gin.H{"code": "BAD_REQUEST", "message": "failed to read request body"}})
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		want := signServerlessRequest(secret, ts, c.Request.Method, c.Request.URL.EscapedPath(), body)
		if !constantTimeMatch([]byte(want), []byte(sig)) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "invalid serverless signature"}})
			return
		}
		c.Next()
	}
}

func dispatchServerlessJob(ctx context.Context, cfg *config.Config, kind, id string) {
	if cfg == nil || !cfg.Server.Serverless {
		return
	}
	if cfg.Server.CloudTasks.Queue != "" {
		if err := dispatchCloudTask(ctx, cfg, kind, id); err != nil {
			log.Printf("[serverless] cloud task dispatch %s:%s failed: %v", kind, id, err)
		}
		return
	}
	if cfg.Server.TaskDispatchURL != "" {
		if err := dispatchWebhookTask(ctx, cfg, kind, id); err != nil {
			log.Printf("[serverless] webhook task dispatch %s:%s failed: %v", kind, id, err)
		}
	}
}

func fetchGCPMetadataToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tokenURL := gcpMetadataTokenURL
	now := gcpTokenNow()

	gcpTokenCache.mu.Lock()
	if entry, ok := gcpTokenCache.entries[tokenURL]; ok && entry.token != "" && now.Before(entry.expiresAt) {
		gcpTokenCache.mu.Unlock()
		return entry.token, nil
	}
	if flight, ok := gcpTokenCache.inflight[tokenURL]; ok {
		gcpTokenCache.mu.Unlock()
		select {
		case <-flight.done:
			return flight.token, flight.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	flight := &gcpTokenFlight{done: make(chan struct{})}
	gcpTokenCache.inflight[tokenURL] = flight
	gcpTokenCache.mu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		tok, ttl, err := fetchGCPMetadataTokenUncached(fetchCtx, tokenURL)

		gcpTokenCache.mu.Lock()
		if err == nil && tok != "" && ttl > 0 {
			fetchedAt := gcpTokenNow()
			if len(gcpTokenCache.entries) >= maxGCPTokenCacheEntries {
				for k, v := range gcpTokenCache.entries {
					if !fetchedAt.Before(v.expiresAt) {
						delete(gcpTokenCache.entries, k)
					}
				}
				if len(gcpTokenCache.entries) >= maxGCPTokenCacheEntries {
					var oldestKey string
					var oldestExp time.Time
					first := true
					for k, v := range gcpTokenCache.entries {
						if first || v.expiresAt.Before(oldestExp) {
							oldestKey, oldestExp, first = k, v.expiresAt, false
						}
					}
					delete(gcpTokenCache.entries, oldestKey)
				}
			}
			gcpTokenCache.entries[tokenURL] = cachedGCPToken{
				token:     tok,
				expiresAt: fetchedAt.Add(ttl),
			}
		}
		delete(gcpTokenCache.inflight, tokenURL)
		flight.token = tok
		flight.err = err
		close(flight.done)
		gcpTokenCache.mu.Unlock()
	}()

	select {
	case <-flight.done:
		return flight.token, flight.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func fetchGCPMetadataTokenUncached(ctx context.Context, tokenURL string) (string, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := serverlessHTTPClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("metadata token HTTP %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   *int   `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", 0, errors.New("metadata server returned no access_token")
	}
	ttl := defaultGCPTokenTTL
	if out.ExpiresIn != nil {
		ttl = time.Duration(*out.ExpiresIn)*time.Second - gcpTokenRefreshSkew
		if ttl < 0 {
			ttl = 0
		}
	}
	return out.AccessToken, ttl, nil
}

func dispatchCloudTask(ctx context.Context, cfg *config.Config, kind, id string) error {
	dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	tokenURL := gcpMetadataTokenURL
	token, err := fetchGCPMetadataToken(dctx)
	if err != nil {
		return err
	}
	jobPath := "/internal/serverless/jobs/" + kind
	if id != "" {
		jobPath += "/" + id
	}
	httpReq := map[string]any{
		"httpMethod": "POST",
		"url":        cfg.Server.CloudTasks.TargetOrigin + jobPath,
		"headers": map[string]string{
			"Content-Type":         "application/json",
			serverlessSecretHeader: string(cfg.Server.ServerlessSecret),
		},
	}
	if sa := strings.TrimSpace(cfg.Server.CloudTasks.ServiceAccount); sa != "" {
		httpReq["oidcToken"] = map[string]string{
			"serviceAccountEmail": sa,
			"audience":            cfg.Server.CloudTasks.TargetOrigin,
		}
	}
	body, err := json.Marshal(map[string]any{
		"task": map[string]any{
			"httpRequest": httpReq,
		},
	})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(gcpCloudTasksBaseURL, "/") + "/" + cfg.Server.CloudTasks.Queue + "/tasks"
	status, err := postCloudTask(dctx, endpoint, token, body)
	if err != nil {
		return err
	}
	// If a cached token was revoked or expired early, invalidate and retry once.
	if status == http.StatusUnauthorized {
		invalidateGCPMetadataToken(tokenURL, token)
		token, err = fetchGCPMetadataToken(dctx)
		if err != nil {
			return err
		}
		status, err = postCloudTask(dctx, endpoint, token, body)
		if err != nil {
			return err
		}
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("cloud tasks HTTP %d", status)
	}
	return nil
}

func postCloudTask(ctx context.Context, endpoint, token string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := serverlessHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

type serverlessTask struct {
	Kind string
	ID   string
}

// dispatchCloudTasksBatch dispatches a slice of Cloud Tasks using a bounded
// worker pool (default 8 workers) while sharing the cached GCP metadata token
// and returning per-task errors aligned with tasks.
func dispatchCloudTasksBatch(ctx context.Context, cfg *config.Config, tasks []serverlessTask, maxConcurrency int) []error {
	if len(tasks) == 0 {
		return nil
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultServerlessDispatchConcurrency
	}
	workers := min(maxConcurrency, len(tasks))
	errs := make([]error, len(tasks))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(tasks) {
					return
				}
				if err := ctx.Err(); err != nil {
					errs[idx] = err
					continue
				}
				errs[idx] = dispatchCloudTask(ctx, cfg, tasks[idx].Kind, tasks[idx].ID)
			}
		}()
	}
	wg.Wait()
	return errs
}

// dispatchServerlessJobsBatch dispatches multiple serverless jobs concurrently
// with bounded concurrency, preserving per-task error reporting.
func dispatchServerlessJobsBatch(ctx context.Context, cfg *config.Config, tasks []serverlessTask, maxConcurrency int) []error {
	if cfg == nil || !cfg.Server.Serverless || len(tasks) == 0 {
		return nil
	}
	if cfg.Server.CloudTasks.Queue != "" {
		return dispatchCloudTasksBatch(ctx, cfg, tasks, maxConcurrency)
	}
	if cfg.Server.TaskDispatchURL == "" {
		return nil
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultServerlessDispatchConcurrency
	}
	workers := min(maxConcurrency, len(tasks))
	errs := make([]error, len(tasks))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(tasks) {
					return
				}
				if err := ctx.Err(); err != nil {
					errs[idx] = err
					continue
				}
				errs[idx] = dispatchWebhookTask(ctx, cfg, tasks[idx].Kind, tasks[idx].ID)
			}
		}()
	}
	wg.Wait()
	return errs
}

func dispatchWebhookTask(ctx context.Context, cfg *config.Config, kind, id string) error {
	dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string]string{"kind": kind, "id": id})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(dctx, http.MethodPost, cfg.Server.TaskDispatchURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if len(cfg.Server.ServerlessSecret) > 0 {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set(serverlessTSHeader, ts)
		req.Header.Set(serverlessSigHeader, signServerlessRequest(cfg.Server.ServerlessSecret, ts, http.MethodPost, req.URL.EscapedPath(), body))
	}
	resp, err := serverlessHTTPClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("task dispatch HTTP %d", resp.StatusCode)
	}
	return nil
}

func enqueueServerlessResignJob(db *gorm.DB, cfg *config.Config, rel store.Release, devices []store.IOSDevice) (string, error) {
	markServerlessDB(db, cfg)
	newIDs := make([]string, 0, len(devices))
	seen := map[string]bool{}
	for _, d := range devices {
		if d.ID != "" && !seen[d.ID] {
			seen[d.ID] = true
			newIDs = append(newIDs, d.ID)
		}
	}
	var existing store.ResignJob
	err := db.Where("release_id = ? AND status = ?", rel.ID, resignJobStatusPend).Order("created_at desc").Limit(1).Find(&existing).Error
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	if existing.ID != "" {
		merged := mergeDeviceIDsJSON(existing.DeviceIDsJSON, newIDs)
		if err := db.Model(&store.ResignJob{}).Where("id = ?", existing.ID).Updates(map[string]any{
			"device_ids_json": merged,
			"updated_at":      now,
		}).Error; err != nil {
			return "", err
		}
		dispatchServerlessJob(context.Background(), cfg, "resign", existing.ID)
		return existing.ID, nil
	}
	rawIDs, _ := json.Marshal(newIDs)
	job := store.ResignJob{
		ID:            "rsj_" + randHexN(8),
		ReleaseID:     rel.ID,
		VariantID:     rel.VariantID,
		Status:        resignJobStatusPend,
		DeviceIDsJSON: string(rawIDs),
		Via:           "server",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(&job).Error; err != nil {
		return "", err
	}
	dispatchServerlessJob(context.Background(), cfg, "resign", job.ID)
	return job.ID, nil
}

func mergeDeviceIDsJSON(raw string, add []string) string {
	var cur []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cur)
	}
	seen := make(map[string]bool, len(cur)+len(add))
	out := make([]string, 0, len(cur)+len(add))
	for _, id := range append(cur, add...) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func runResignJobByID(ctx context.Context, db *gorm.DB, cfg *config.Config, jobID string) (bool, error) {
	now := time.Now().UTC()
	lease := now.Add(resignJobLeaseTTL)
	res := db.Model(&store.ResignJob{}).
		Where("id = ? AND (status = ? OR (status = ? AND (lease_until IS NULL OR lease_until < ?)))", jobID, resignJobStatusPend, resignJobStatusRun, now).
		Updates(map[string]any{
			"status":      resignJobStatusRun,
			"lease_until": lease,
			"attempts":    gorm.Expr("attempts + 1"),
			"updated_at":  now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	var job store.ResignJob
	if err := db.Where("id = ?", jobID).First(&job).Error; err != nil {
		return false, err
	}
	var rel store.Release
	if err := db.Where("id = ?", job.ReleaseID).First(&rel).Error; err != nil {
		_ = db.Model(&store.ResignJob{}).Where("id = ?", jobID).Updates(map[string]any{
			"status":      resignJobStatusFailed,
			"last_error":  "release not found",
			"lease_until": nil,
			"updated_at":  time.Now().UTC(),
		}).Error
		return true, err
	}

	var devIDs []string
	if strings.TrimSpace(job.DeviceIDsJSON) != "" {
		_ = json.Unmarshal([]byte(job.DeviceIDsJSON), &devIDs)
	}
	var notifyDevs []store.IOSDevice
	if len(devIDs) > 0 {
		_ = db.Where("id IN ?", devIDs).Find(&notifyDevs).Error
	}

	iosResignMu.Lock()
	markResignStarted(rel.ID)
	if len(notifyDevs) > 0 {
		addResignNotifyDevices(rel.ID, notifyDevs)
	}
	resignErr := resignIOSRelease(ctx, db, cfg, rel)
	if resignErr == nil || job.Attempts >= maxResignJobAttempts {
		recordResign(db, cfg, rel, resignErr)
	} else {
		takeResignNotifyDevices(rel.ID)
		takeResignDurationMs(rel.ID)
	}
	iosResignMu.Unlock()

	finNow := time.Now().UTC()
	if resignErr == nil {
		return true, db.Model(&store.ResignJob{}).Where("id = ?", jobID).Updates(map[string]any{
			"status":      resignJobStatusDone,
			"last_error":  "",
			"lease_until": nil,
			"updated_at":  finNow,
		}).Error
	}
	nextStatus := resignJobStatusPend
	if job.Attempts >= maxResignJobAttempts {
		nextStatus = resignJobStatusFailed
	}
	_ = db.Model(&store.ResignJob{}).Where("id = ?", jobID).Updates(map[string]any{
		"status":      nextStatus,
		"last_error":  resignErr.Error(),
		"lease_until": nil,
		"updated_at":  finNow,
	}).Error
	return true, resignErr
}

func runPendingResignJobs(ctx context.Context, db *gorm.DB, cfg *config.Config, limit int) (int, int) {
	if limit <= 0 {
		return 0, 0
	}
	now := time.Now().UTC()
	var ids []string
	if err := db.Model(&store.ResignJob{}).
		Where("status = ? OR (status = ? AND (lease_until IS NULL OR lease_until < ?))", resignJobStatusPend, resignJobStatusRun, now).
		Order("created_at asc").Limit(limit).Pluck("id", &ids).Error; err != nil {
		log.Printf("[serverless] list pending resign jobs: %v", err)
		return 0, 0
	}
	done, failed := 0, 0
	for _, id := range ids {
		claimed, err := runResignJobByID(ctx, db, cfg, id)
		if !claimed {
			continue
		}
		if err != nil {
			failed++
		} else {
			done++
		}
	}
	return done, failed
}

func runDirectUploadJobByID(db *gorm.DB, cfg *config.Config, uploadID string) (bool, error) {
	now := time.Now().UTC()
	lease := now.Add(directUploadLeaseTTL)
	res := db.Model(&store.UploadSession{}).
		Where("id = ? AND status = ? AND (lease_until IS NULL OR lease_until < ?)", uploadID, directProcessing, now).
		Updates(map[string]any{
			"lease_until": lease,
			"updated_at":  now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	processDirectUpload(db, cfg, uploadID)
	return true, nil
}

func runPendingDirectUploads(db *gorm.DB, cfg *config.Config, limit int) int {
	if limit <= 0 {
		return 0
	}
	now := time.Now().UTC()
	var ids []string
	if err := db.Model(&store.UploadSession{}).
		Where("status = ? AND (lease_until IS NULL OR lease_until < ?)", directProcessing, now).
		Order("updated_at asc").Limit(limit).Pluck("id", &ids).Error; err != nil {
		log.Printf("[serverless] list pending uploads: %v", err)
		return 0
	}
	processed := 0
	for _, id := range ids {
		if claimed, err := runDirectUploadJobByID(db, cfg, id); err == nil && claimed {
			processed++
		}
	}
	return processed
}

// ServerlessTick executes one bounded maintenance pass: pending webhooks,
// pending direct uploads, pending iOS re-sign jobs, stale upload expiry,
// orphan object cleanup, and scheduled backup (when enabled and due).
func ServerlessTick(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	markServerlessDB(db, cfg)
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		now := time.Now()
		n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
		n.deliverPending(ctx, now)
		uploads := runPendingDirectUploads(db, cfg, 3)
		resignOK, resignFailed := runPendingResignJobs(ctx, db, cfg, 2)
		expireDirectUploads(db, cfg)
		retryObjectCleanups(db, cfg)

		backupRan := false
		if s, ok := getCachedSettings(db); ok && s.BackupEnabled {
			interval, _ := backupSchedule(s)
			if s.LastBackupAt == nil || time.Since(*s.LastBackupAt) >= interval {
				if _, err := runBackup(ctx, db); err == nil {
					backupRan = true
				} else if !errors.Is(err, errBackupRunning) {
					log.Printf("[serverless] scheduled backup: %v", err)
				}
			}
		}
		okJSON(c, http.StatusOK, gin.H{
			"uploads_processed": uploads,
			"resign_done":       resignOK,
			"resign_failed":     resignFailed,
			"backup_ran":        backupRan,
		})
	}
}

func ServerlessRunUploadJob(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := strings.TrimSpace(c.Param("uploadID"))
		if id == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing uploadID")
			return
		}
		claimed, err := runDirectUploadJobByID(db, cfg, id)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"id": id, "claimed": claimed})
	}
}

func ServerlessRunResignJob(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	markServerlessDB(db, cfg)
	return func(c *gin.Context) {
		id := strings.TrimSpace(c.Param("jobID"))
		if id == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing jobID")
			return
		}
		claimed, err := runResignJobByID(c.Request.Context(), db, cfg, id)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "RESIGN_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"id": id, "claimed": claimed})
	}
}

func ServerlessRunWebhooks(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
		n.deliverPending(c.Request.Context(), time.Now())
		okJSON(c, http.StatusOK, gin.H{"ok": true})
	}
}

func ServerlessRunBackup(db *gorm.DB) gin.HandlerFunc {
	return AdminRunBackup(db)
}
