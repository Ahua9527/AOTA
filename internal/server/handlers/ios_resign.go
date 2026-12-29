package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

// iosResignMu runs one background re-signing at a time.
var iosResignMu sync.Mutex

// iosResignDoneGen increments whenever a re-signing finishes successfully so a
// queued resignForNewDevices goroutine only re-queries when a concurrent resign
// completed while it waited for iosResignMu.
var iosResignDoneGen atomic.Uint64

// resignNotify tracks newly registered iOS devices waiting for a queued
// auto-resign of a release to complete so the product group can be notified,
// along with when resigning was queued for telemetry latency tracking.
var resignNotify = struct {
	sync.Mutex
	pending   map[string][]store.IOSDevice
	startedAt map[string]time.Time
}{pending: map[string][]store.IOSDevice{}, startedAt: map[string]time.Time{}}

func markResignStarted(releaseID string) {
	if releaseID == "" {
		return
	}
	resignNotify.Lock()
	defer resignNotify.Unlock()
	if _, ok := resignNotify.startedAt[releaseID]; !ok {
		resignNotify.startedAt[releaseID] = time.Now()
	}
}

func takeResignDurationMs(releaseID string) int64 {
	if releaseID == "" {
		return 0
	}
	resignNotify.Lock()
	defer resignNotify.Unlock()
	t, ok := resignNotify.startedAt[releaseID]
	delete(resignNotify.startedAt, releaseID)
	if !ok || t.IsZero() {
		return 0
	}
	return max(int64(0), time.Since(t).Milliseconds())
}

func addResignNotifyDevices(releaseID string, devices []store.IOSDevice) {
	if releaseID == "" || len(devices) == 0 {
		return
	}
	resignNotify.Lock()
	defer resignNotify.Unlock()
	if _, ok := resignNotify.startedAt[releaseID]; !ok {
		resignNotify.startedAt[releaseID] = time.Now()
	}
	cur := resignNotify.pending[releaseID]
	seen := make(map[string]bool, len(cur))
	for _, d := range cur {
		seen[d.ID] = true
	}
	for _, d := range devices {
		if d.ID != "" && !seen[d.ID] {
			seen[d.ID] = true
			cur = append(cur, d)
		}
	}
	resignNotify.pending[releaseID] = cur
}

func takeResignNotifyDevices(releaseID string) []store.IOSDevice {
	resignNotify.Lock()
	defer resignNotify.Unlock()
	devs := resignNotify.pending[releaseID]
	delete(resignNotify.pending, releaseID)
	return devs
}

// releasesMissingDevices returns the newest release of every iOS variant with
// server-side signing active (explicitly enabled, or default-on when a team
// iOS identity is configured and not explicitly disabled) whose profile lacks
// any of udids.
func releasesMissingDevices(db *gorm.DB, udids []string) ([]store.Release, error) {
	teamReady, err := hasTeamIOSSigningConfigured(db)
	if err != nil {
		return nil, err
	}
	type candidateRow struct {
		store.Release
		ProvisionedDevices string `gorm:"column:provisioned_devices"`
	}
	var query string
	if teamReady {
		query = `
			WITH latest_ids AS (
				SELECT r.id,
				       ROW_NUMBER() OVER (PARTITION BY r.variant_id ORDER BY r.created_at DESC, r.id DESC) AS rn
				FROM releases r
				JOIN variants v ON v.id = r.variant_id
				LEFT JOIN signing_policies sp ON sp.variant_id = v.id
				WHERE v.platform = ? AND (sp.variant_id IS NULL OR NOT sp.disabled)
			)
			SELECT r.*,
			       COALESCE(pp.provisioned_devices, '') AS provisioned_devices
			FROM latest_ids l
			JOIN releases r ON r.id = l.id
			LEFT JOIN provisioning_profiles pp ON pp.release_id = r.id
			WHERE l.rn = 1 AND COALESCE(pp.provisions_all_devices, FALSE) = FALSE`
	} else {
		query = `
			WITH latest_ids AS (
				SELECT r.id,
				       ROW_NUMBER() OVER (PARTITION BY r.variant_id ORDER BY r.created_at DESC, r.id DESC) AS rn
				FROM releases r
				JOIN variants v ON v.id = r.variant_id
				JOIN signing_policies sp ON sp.variant_id = v.id
				WHERE v.platform = ? AND NOT sp.disabled
			)
			SELECT r.*,
			       COALESCE(pp.provisioned_devices, '') AS provisioned_devices
			FROM latest_ids l
			JOIN releases r ON r.id = l.id
			LEFT JOIN provisioning_profiles pp ON pp.release_id = r.id
			WHERE l.rn = 1 AND COALESCE(pp.provisions_all_devices, FALSE) = FALSE`
	}
	var rows []candidateRow
	if err := db.Raw(query, "ios").Scan(&rows).Error; err != nil {
		return nil, err
	}
	lowerUDIDs := make([]string, len(udids))
	for i, u := range udids {
		lowerUDIDs[i] = strings.ToLower(u)
	}
	var out []store.Release
	for _, row := range rows {
		if !listsLowerUDIDs(row.ProvisionedDevices, lowerUDIDs) {
			out = append(out, row.Release)
		}
	}
	return out, nil
}

func listsUDIDs(provisioned string, udids []string) bool {
	lowerUDIDs := make([]string, len(udids))
	for i, u := range udids {
		lowerUDIDs[i] = strings.ToLower(u)
	}
	return listsLowerUDIDs(provisioned, lowerUDIDs)
}

func listsLowerUDIDs(provisioned string, lowerUDIDs []string) bool {
	if len(lowerUDIDs) == 0 {
		return true
	}
	var listed []string
	_ = json.Unmarshal([]byte(provisioned), &listed)
	set := make(map[string]bool, len(listed))
	for _, u := range listed {
		set[strings.ToLower(u)] = true
	}
	for _, u := range lowerUDIDs {
		if !set[u] {
			return false
		}
	}
	return true
}

// resignForNewDevices re-signs, in the background (or via durable ResignJob
// rows in serverless mode), the releases releasesMissingDevices finds for
// devices just registered with Apple, so their testers can install without a
// new upload. Builds in S3 go to the office cache when there is one (see
// queueLANResign). It returns how many releases it queued; each result is
// recorded as a resign or resign_failed event.
func resignForNewDevices(db *gorm.DB, cfg *config.Config, devices []store.IOSDevice) int {
	if len(devices) == 0 {
		return 0
	}
	udids := make([]string, 0, len(devices))
	for _, d := range devices {
		if d.UDID != "" {
			udids = append(udids, d.UDID)
		}
	}
	if len(udids) == 0 {
		return 0
	}
	genBefore := iosResignDoneGen.Load()
	rels, err := releasesMissingDevices(db, udids)
	if err != nil {
		log.Printf("[resign] find releases: %v", err)
		return 0
	}
	if len(rels) == 0 {
		return 0
	}
	// Builds in S3 go to the office cache when there is one; the rest are re-signed here.
	toCache := func(r store.Release) bool {
		return cfg.Server.LANCache.Origin != "" && strings.HasPrefix(r.StoragePath, "s3://")
	}
	if cfg.Server.Serverless {
		for _, rel := range rels {
			if toCache(rel) {
				addResignNotifyDevices(rel.ID, devices)
				queueLANResign(db, cfg, rel)
				continue
			}
			if _, err := enqueueServerlessResignJob(db, cfg, rel, devices); err != nil {
				log.Printf("[resign] enqueue serverless job for %s: %v", rel.ID, err)
			}
		}
		return len(rels)
	}
	for _, rel := range rels {
		addResignNotifyDevices(rel.ID, devices)
		if toCache(rel) {
			queueLANResign(db, cfg, rel)
		}
	}
	if !slices.ContainsFunc(rels, func(r store.Release) bool { return !toCache(r) }) {
		return len(rels)
	}
	origRels := rels
	go func() {
		iosResignMu.Lock()
		defer iosResignMu.Unlock()
		rels := origRels
		if iosResignDoneGen.Load() != genBefore {
			// Another re-signing finished while we waited for the lock; refresh so
			// already-covered releases are skipped and notified instead of re-signed.
			var err error
			rels, err = releasesMissingDevices(db, udids)
			if err != nil {
				log.Printf("[resign] find releases: %v", err)
				return
			}
		}
		stillMissing := make(map[string]bool, len(rels))
		for _, rel := range rels {
			stillMissing[rel.ID] = true
			if !toCache(rel) {
				recordResign(db, cfg, rel, resignIOSRelease(context.Background(), db, cfg, rel))
			}
		}
		// If a concurrent re-sign already covered these devices, notify for them now.
		for _, rel := range origRels {
			if !toCache(rel) && !stillMissing[rel.ID] {
				if pendingDevs := takeResignNotifyDevices(rel.ID); len(pendingDevs) > 0 {
					go notifyDevicesReadyAfterResign(db, cfg, rel, pendingDevs)
				}
			}
		}
	}()
	return len(rels)
}

// ManualResignResult describes a manually queued iOS re-signing request.
type ManualResignResult struct {
	ReleaseID  string `json:"release_id"`
	VariantID  string `json:"variant_id"`
	ProductID  string `json:"product_id"`
	Version    string `json:"version"`
	Build      int64  `json:"build"`
	Status     string `json:"status"`
	Via        string `json:"via"`
	SHA256     string `json:"sha256"`
	JobID      string `json:"job_id,omitempty"`
	PageURL    string `json:"page_url,omitempty"`
	ReleaseURL string `json:"release_url,omitempty"`
}

func attachResignInstallURLs(db *gorm.DB, domains publicDomains, res *ManualResignResult) {
	if res == nil || res.ProductID == "" || res.ReleaseID == "" {
		return
	}
	var p store.Product
	if err := db.Select("id, slug").Where("id = ?", res.ProductID).First(&p).Error; err != nil {
		return
	}
	res.PageURL = productPageURL(domains, p)
	res.ReleaseURL = releasePageURL(domains, p, res.ReleaseID)
}

type manualResignError struct {
	Status  int
	Code    string
	Message string
}

func (e *manualResignError) Error() string { return e.Message }

// triggerManualIOSResign validates that rel belongs to an iOS variant with
// server-side signing active and queues it for re-signing on the office cache
// (when available for S3 builds and not bypassed) or on this server.
func triggerManualIOSResign(db *gorm.DB, cfg *config.Config, rel store.Release, v store.Variant, noLANCache bool) (ManualResignResult, error) {
	if v.Platform != "ios" {
		return ManualResignResult{}, &manualResignError{Status: http.StatusBadRequest, Code: "INVALID_PLATFORM", Message: "only iOS releases can be re-signed"}
	}
	src, err := findSigningSource(db, cfg.Server.SigningDir, v.ID, "ios")
	if err != nil {
		return ManualResignResult{}, &manualResignError{Status: http.StatusInternalServerError, Code: "SIGNING", Message: err.Error()}
	}
	if src == nil {
		return ManualResignResult{}, &manualResignError{
			Status:  http.StatusUnprocessableEntity,
			Code:    "SIGNING_NOT_CONFIGURED",
			Message: "server-side iOS signing is not enabled for this variant; configure a team iOS distribution certificate or enable signing for the variant first",
		}
	}
	useCache := !noLANCache && cfg.Server.LANCache.Origin != "" && strings.HasPrefix(rel.StoragePath, "s3://") && src.fromDB
	if rel.LANOnly && !useCache {
		return ManualResignResult{}, &manualResignError{
			Status:  http.StatusConflict,
			Code:    "LAN_ONLY",
			Message: "this release is still uploading from the office cache and can only be re-signed through the office cache",
		}
	}
	res := ManualResignResult{
		ReleaseID: rel.ID,
		VariantID: rel.VariantID,
		ProductID: v.ProductID,
		Version:   rel.Version,
		Build:     rel.Build,
		Status:    "queued",
		SHA256:    rel.SHA256,
	}
	markResignStarted(rel.ID)
	if useCache {
		queueLANResign(db, cfg, rel)
		res.Via = "lan_cache"
		return res, nil
	}
	res.Via = "server"
	if cfg.Server.Serverless {
		jobID, err := enqueueServerlessResignJob(db, cfg, rel, nil)
		if err != nil {
			return ManualResignResult{}, &manualResignError{Status: http.StatusInternalServerError, Code: "RESIGN_FAILED", Message: err.Error()}
		}
		res.JobID = jobID
		return res, nil
	}
	go resignOnServer(db, cfg, rel)
	return res, nil
}

// AdminResignRelease queues an iOS release for manual server-side or office-cache re-signing.
func AdminResignRelease(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var rel store.Release
		if err := db.Where("id = ?", strings.TrimSpace(c.Param("releaseID"))).First(&rel).Error; err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found")
			return
		}
		var v store.Variant
		if err := db.Where("id = ?", rel.VariantID).First(&v).Error; err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found")
			return
		}
		if !middleware.PrincipalFrom(c).CanAccessProduct(v.ProductID) {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found")
			return
		}
		var req struct {
			NoLANCache bool `json:"no_lan_cache"`
		}
		if c.Request.ContentLength > 0 {
			if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid JSON body")
				return
			}
		}
		res, err := triggerManualIOSResign(db, cfg, rel, v, req.NoLANCache)
		if err != nil {
			var mErr *manualResignError
			if errors.As(err, &mErr) {
				errJSON(c, mErr.Status, mErr.Code, mErr.Message)
				return
			}
			errJSON(c, http.StatusInternalServerError, "RESIGN_FAILED", err.Error())
			return
		}
		effectiveCfg := cfg
		if effectiveCfg == nil {
			effectiveCfg = config.Default()
		}
		attachResignInstallURLs(db, resolvePublicDomains(c, db, effectiveCfg), &res)
		okJSON(c, http.StatusOK, res)
	}
}

// recordResign records the result of re-signing rel as a resign or
// resign_failed event, and notifies the product webhook if auto-resign
// succeeded for newly registered device(s).
func recordResign(db *gorm.DB, cfg *config.Config, rel store.Release, err error) {
	devs := takeResignNotifyDevices(rel.ID)
	durationMs := takeResignDurationMs(rel.ID)
	var v store.Variant
	_ = db.Select("product_id").Where("id = ?", rel.VariantID).First(&v).Error

	ev := store.Event{
		Type:       "resign",
		ProductID:  v.ProductID,
		VariantID:  rel.VariantID,
		ReleaseID:  rel.ID,
		Status:     "ok",
		DurationMs: durationMs,
		Ts:         time.Now(),
	}
	if len(devs) == 1 {
		ev.DeviceID = devs[0].ID
		ev.SessionID = resolveSessionIDForDevice(db, devs[0].ID)
	}
	extraMap := map[string]any{}
	if len(devs) > 0 {
		ids := make([]string, 0, len(devs))
		for _, d := range devs {
			if d.ID != "" {
				ids = append(ids, d.ID)
			}
		}
		if len(ids) > 0 {
			extraMap["device_ids"] = ids
		}
	}
	if err != nil {
		log.Printf("[resign] release %s: %v", rel.ID, err)
		ev.Type = "resign_failed"
		ev.Status = "failed"
		ev.ErrorCode = "SIGNING_FAILED"
		extraMap["error"] = err.Error()
		ev.Extra = encodeExtraJSON(extraMap)
		recordServerDetectedIssue(db, cfg, detectedIssueInput{
			Source:     "api",
			Operation:  issuereport.OperationResign,
			Code:       "SIGNING_FAILED",
			Message:    err.Error(),
			StatusCode: http.StatusUnprocessableEntity,
			ProductID:  v.ProductID,
			VariantID:  rel.VariantID,
			ReleaseID:  rel.ID,
			Context:    map[string]string{"version": rel.Version},
		})
	} else if len(extraMap) > 0 {
		ev.Extra = encodeExtraJSON(extraMap)
	}
	_ = db.Create(&ev).Error
	if err == nil {
		iosResignDoneGen.Add(1)
	}
	if err == nil && len(devs) > 0 {
		if cfg != nil && cfg.Server.Serverless {
			notifyDevicesReadyAfterResign(db, cfg, rel, devs)
		} else {
			// Ensure GORM read-cache callbacks are registered on the caller
			// goroutine before spawning the async webhook goroutine.
			_ = cacheFor(db)
			go notifyDevicesReadyAfterResign(db, cfg, rel, devs)
		}
	}
}

// resignIOSRelease signs the stored IPA into a sibling staging file using the
// variant's policy, then swaps it in and updates the release's hash, size, and
// profile together without copying or re-hashing the archive unnecessarily.
func resignIOSRelease(ctx context.Context, db *gorm.DB, cfg *config.Config, rel store.Release) error {
	settings, _ := getCachedSettings(db)
	src := filepath.FromSlash(rel.StoragePath)
	inputPath := src
	tmp := filepath.Join(filepath.Dir(src), ".resign-"+filepath.Base(src))
	var cloud *s3client.Client
	oldKey, storedInS3 := strings.CutPrefix(rel.StoragePath, "s3://")
	if storedInS3 {
		if !cfg.Server.PrivateS3 {
			return errors.New("re-signing builds stored in S3 requires private S3 distribution; upload a new build")
		}
		var err error
		cloud, err = privateS3Client(settings)
		if err != nil {
			return err
		}
		s3Ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		ctx = s3Ctx
		dir, err := os.MkdirTemp("", "aota-resign-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		inputPath = filepath.Join(dir, "input.ipa")
		tmp = filepath.Join(dir, "release.ipa")
		if err := stageS3IPA(ctx, cloud, oldKey, inputPath); err != nil {
			return err
		}
	} else if info, err := os.Stat(src); err != nil || info.IsDir() {
		return errors.New("could not copy the stored IPA")
	}
	defer os.Remove(tmp)
	res, err := prepareSignedReleaseTo(ctx, db, cfg, rel.VariantID, "ios", inputPath, tmp, settings)
	if err != nil {
		return err
	}
	if !res.Replaced {
		return errors.New("the build is not an Ad Hoc build AOTA can re-sign; upload a new build")
	}
	sha, size := res.SHA256, res.Size
	if sha == "" || size <= 0 {
		sha, size, err = hashReleaseFile(tmp)
		if err != nil {
			return err
		}
	}
	if sha == rel.SHA256 {
		return errors.New("the build is not an Ad Hoc build AOTA can re-sign; upload a new build")
	}
	var profile *store.ProvisioningProfile
	if len(res.MainProfile) > 0 {
		profile = parseProvisioningProfileToStore(rel.ID, res.MainProfile)
	} else {
		profile = readProvisioningProfile(rel.ID, tmp)
	}
	updates := map[string]any{"sha256": sha, "size_bytes": size}
	var newKey string
	if cloud != nil {
		newKey = path.Join("uploads", "resigned", rel.ID, randHexN(16)+".ipa")
		file, err := os.Open(tmp)
		if err != nil {
			return err
		}
		err = cloud.Upload(ctx, newKey, file, contentTypeForExt(".ipa"))
		file.Close()
		if err != nil {
			return err
		}
		updates["storage_path"] = "s3://" + newKey
	}
	err = saveResignedRelease(db, rel, updates, profile, func() error {
		if cloud != nil {
			return nil
		}
		return os.Rename(tmp, src)
	})
	if cloud != nil {
		removeKey := oldKey
		if err != nil {
			removeKey = newKey
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if cleanupErr := cloud.Delete(cleanup, removeKey); cleanupErr != nil {
			log.Printf("[resign] release %s: delete superseded S3 object: %v", rel.ID, cleanupErr)
		}
	}
	return err
}

func stageS3IPA(ctx context.Context, cloud *s3client.Client, key, filename string) error {
	body, err := cloud.Download(ctx, key)
	if err != nil {
		return err
	}
	defer body.Close()
	file, err := os.Create(filename)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	return errors.Join(err, file.Close())
}

func saveResignedRelease(db *gorm.DB, rel store.Release, updates map[string]any, profile *store.ProvisioningProfile, swap func() error) error {
	if dc := cacheFor(db); dc != nil {
		dc.writeMu.Lock()
		defer dc.writeMu.Unlock()
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		// lan_only too: a LAN-only build made public meanwhile has the old file in S3.
		res := tx.Model(&store.Release{}).Where("id = ? AND sha256 = ? AND storage_path = ? AND lan_only = ?", rel.ID, rel.SHA256, rel.StoragePath, rel.LANOnly).Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("the release was changed or deleted while it was re-signed")
		}
		if err := tx.Where("release_id = ?", rel.ID).Delete(&store.ProvisioningProfile{}).Error; err != nil {
			return err
		}
		if profile != nil {
			if err := tx.Create(profile).Error; err != nil {
				return err
			}
		}
		// Inside the transaction, so a failed swap leaves the record as it was.
		return swap()
	})
	if err == nil {
		iosResignDoneGen.Add(1)
	}
	return err
}
