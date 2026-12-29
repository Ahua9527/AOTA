package handlers

import (
	"context"
	"crypto/x509"
	"errors"
	"log"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	"github.com/Ahua9527/AOTA/internal/store"
)

// Re-signing for new devices with an office cache: the server queues the
// newest iOS builds that lack the devices, and the cache, which already holds
// them, re-signs them with the materials it gets here and uploads the result
// to S3 itself. When the cache does not take a job within lanResignClaimWait,
// or does not finish it within lanResignFinishWait, the server re-signs the
// build itself. A LAN-only build is not in S3 yet, so only the cache can
// re-sign it; its job waits for the cache. The queue is kept in memory.

const (
	lanResignClaimWait         = 3 * time.Minute
	lanResignFinishWait        = 30 * time.Minute
	lanResignDefaultClaimBatch = 4
	lanResignMaxClaimBatch     = 8
)

// claimOpenSigningSecret is a variable so tests can verify shared team secrets
// (such as the team iOS .p12) are decrypted only once per claim response.
var claimOpenSigningSecret = openSigningSecret

type lanResignJob struct {
	rel     store.Release
	queued  time.Time
	claimed time.Time
}

var lanResign = struct {
	sync.Mutex
	jobs map[string]*lanResignJob
}{jobs: map[string]*lanResignJob{}}

// queueLANResign hands rel to the office cache, unless it is already queued.
func queueLANResign(db *gorm.DB, cfg *config.Config, rel store.Release) {
	lanResign.Lock()
	defer lanResign.Unlock()
	if _, ok := lanResign.jobs[rel.ID]; ok {
		return
	}
	lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: time.Now()}
	time.AfterFunc(lanResignClaimWait, func() { checkLANResign(db, cfg, rel.ID) })
}

// checkLANResign re-signs a job on the server once the cache is late with it.
func checkLANResign(db *gorm.DB, cfg *config.Config, id string) {
	var cur store.Release
	err := db.Where("id = ?", id).First(&cur).Error
	lanResign.Lock()
	job := lanResign.jobs[id]
	if job == nil {
		lanResign.Unlock()
		return
	}
	if err != nil || cur.SHA256 != job.rel.SHA256 || cur.StoragePath != job.rel.StoragePath {
		// Deleted, or re-signed or replaced meanwhile.
		delete(lanResign.jobs, id)
		lanResign.Unlock()
		takeResignNotifyDevices(id)
		takeResignDurationMs(id)
		return
	}
	wait := lanResignClaimWait - time.Since(job.queued)
	if !job.claimed.IsZero() {
		wait = lanResignFinishWait - time.Since(job.claimed)
	}
	if wait <= 0 && job.claimed.IsZero() && hasClaimedLANResignLocked() {
		// The office cache is alive and actively processing a bounded batch;
		// keep remaining queued jobs waiting for their turn instead of
		// triggering a redundant server-side re-sign storm.
		job.queued, wait = time.Now(), lanResignClaimWait
	}
	if wait > 0 || cur.LANOnly {
		if wait <= 0 {
			// Offer it to the cache again.
			job.claimed, job.queued, wait = time.Time{}, time.Now(), lanResignClaimWait
		}
		lanResign.Unlock()
		time.AfterFunc(wait, func() { checkLANResign(db, cfg, id) })
		return
	}
	delete(lanResign.jobs, id)
	lanResign.Unlock()
	log.Printf("[resign] office cache did not re-sign %s in time; re-signing on the server", id)
	go resignOnServer(db, cfg, cur)
}

func resignOnServer(db *gorm.DB, cfg *config.Config, rel store.Release) {
	iosResignMu.Lock()
	defer iosResignMu.Unlock()
	recordResign(db, cfg, rel, resignIOSRelease(context.Background(), db, cfg, rel))
}

// claimedLANResign returns the job for a release the cache has claimed.
func claimedLANResign(c *gin.Context, id string) (store.Release, bool) {
	lanResign.Lock()
	job := lanResign.jobs[id]
	lanResign.Unlock()
	if job == nil || job.claimed.IsZero() {
		errJSON(c, http.StatusGone, "NOT_PENDING", "the re-signing job is gone")
		return store.Release{}, false
	}
	return job.rel, true
}

// finishLANResign drops the job, records its result and, when the cache
// failed and the build is in S3, re-signs it on the server instead.
func finishLANResign(db *gorm.DB, cfg *config.Config, rel store.Release, err error) {
	lanResign.Lock()
	delete(lanResign.jobs, rel.ID)
	lanResign.Unlock()
	if err == nil {
		recordResign(db, cfg, rel, nil)
		return
	}
	var cur store.Release
	if db.Where("id = ? AND sha256 = ? AND NOT lan_only", rel.ID, rel.SHA256).First(&cur).Error == nil {
		log.Printf("[resign] office cache could not re-sign %s (%v); re-signing on the server", rel.ID, err)
		go resignOnServer(db, cfg, cur)
		return
	}
	recordResign(db, cfg, rel, errors.New("office cache: "+err.Error()))
}

type lanResignClaim struct {
	ReleaseID string        `json:"release_id"`
	SHA256    string        `json:"sha256"`
	Signing   lanPublishKit `json:"signing"`
}

func hasClaimedLANResignLocked() bool {
	for _, job := range lanResign.jobs {
		if !job.claimed.IsZero() {
			return true
		}
	}
	return false
}

type claimSecretKey struct {
	scope string
	name  string
}

func decryptClaimSigningFiles(key []byte, secrets []store.SigningSecret, cache map[claimSecretKey][]byte) (map[string][]byte, error) {
	files := make(map[string][]byte, len(secrets))
	for _, s := range secrets {
		name := s.Name
		if s.Scope == teamSigningScope {
			if name = teamSecretLayout["ios"][s.Name]; name == "" {
				continue
			}
		}
		ck := claimSecretKey{scope: s.Scope, name: s.Name}
		data, ok := cache[ck]
		if !ok {
			var err error
			data, err = claimOpenSigningSecret(key, s)
			if err != nil {
				return nil, err
			}
			cache[ck] = data
		}
		files[name] = data
	}
	return files, nil
}

// LANResignClaim gives the cache a bounded batch of queued jobs with their
// signing materials, decrypting shared team secrets once per claim response.
func LANResignClaim(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := lanResignDefaultClaimBatch
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "limit must be a positive integer")
				return
			}
			if n > lanResignMaxClaimBatch {
				n = lanResignMaxClaimBatch
			}
			limit = n
		}
		lanResign.Lock()
		var unclaimed []*lanResignJob
		for _, job := range lanResign.jobs {
			if job.claimed.IsZero() {
				unclaimed = append(unclaimed, job)
			}
		}
		sort.Slice(unclaimed, func(i, j int) bool {
			if !unclaimed[i].queued.Equal(unclaimed[j].queued) {
				return unclaimed[i].queued.Before(unclaimed[j].queued)
			}
			return unclaimed[i].rel.ID < unclaimed[j].rel.ID
		})
		now := time.Now()
		n := min(limit, len(unclaimed))
		rels := make([]store.Release, 0, n)
		for i := range n {
			unclaimed[i].claimed = now
			rels = append(rels, unclaimed[i].rel)
		}
		// Refresh queued timestamps on remaining unclaimed jobs so they do not
		// expire while the cache processes this bounded batch.
		for i := n; i < len(unclaimed); i++ {
			unclaimed[i].queued = now
		}
		lanResign.Unlock()

		out := make([]lanResignClaim, 0, len(rels))
		if len(rels) == 0 {
			okJSON(c, http.StatusOK, gin.H{"jobs": out})
			return
		}
		decrypted := make(map[claimSecretKey][]byte)
		sources := make(map[string]*signingSource)
		for _, rel := range rels {
			src, cached := sources[rel.VariantID]
			var err error
			if !cached {
				src, err = findSigningSource(db, cfg.Server.SigningDir, rel.VariantID, "ios")
				if err == nil {
					sources[rel.VariantID] = src
				}
			}
			var files map[string][]byte
			if err == nil && (src == nil || !src.fromDB) {
				err = errors.New("the variant no longer has an iOS signing policy")
			}
			if err == nil {
				files, err = decryptClaimSigningFiles(cfg.Server.SecretKey, src.secrets, decrypted)
			}
			if err != nil {
				finishLANResign(db, cfg, rel, err)
				continue
			}
			out = append(out, lanResignClaim{ReleaseID: rel.ID, SHA256: rel.SHA256, Signing: lanPublishKit{Policy: src.policy, Files: files}})
		}
		okJSON(c, http.StatusOK, gin.H{"jobs": out})
	}
}

// LANResignProfile renews the iOS Ad Hoc profile of a claimed job.
func LANResignProfile(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID   string `json:"release_id"`
			BundleID    string `json:"bundle_id"`
			Certificate []byte `json:"certificate"`
			Current     []byte `json:"current"`
		}
		if c.ShouldBindJSON(&req) != nil || req.BundleID == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id, bundle_id and certificate are required")
			return
		}
		cert, err := x509.ParseCertificate(req.Certificate)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid certificate")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		settings, _ := getCachedSettings(db)
		profile, err := adHocProfileFetcher(db, cfg.Server.SecretKey, settings, rel.VariantID)(req.BundleID, cert, req.Current)
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"profile": profile})
	}
}

// LANResignStart prepares the upload of a re-signed build. A LAN-only build
// keeps its S3 key and needs no upload here: the cache replaces the file it
// is going to upload. Other builds get a new S3 key.
func LANResignStart(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string `json:"release_id"`
			Size      int64  `json:"size"`
		}
		if c.ShouldBindJSON(&req) != nil || req.Size <= 0 {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id and size are required")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		var cur store.Release
		if err := db.Where("id = ? AND sha256 = ? AND storage_path = ?", rel.ID, rel.SHA256, rel.StoragePath).First(&cur).Error; err != nil {
			errJSON(c, http.StatusGone, "NOT_PENDING", "the release was changed or deleted")
			return
		}
		if cur.LANOnly {
			okJSON(c, http.StatusOK, gin.H{"lan_only": true})
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := privateS3Client(settings)
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "S3", err.Error())
			return
		}
		ctx, key := c.Request.Context(), path.Join("uploads", "resigned", rel.ID, randHexN(16)+".ipa")
		uploadID, err := cloud.CreateMultipartUpload(ctx, key, contentTypeForExt(".ipa"))
		if err != nil {
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		partSize := multipartPartSize(req.Size)
		parts, err := presignParts(ctx, cloud, key, uploadID, int((req.Size+partSize-1)/partSize))
		if err != nil {
			_ = cloud.AbortMultipartUpload(ctx, key, uploadID)
			errJSON(c, http.StatusInternalServerError, "S3", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"key": key, "upload_id": uploadID, "part_size": partSize, "parts": parts})
	}
}

// LANResignFinish records the cache's result. On success it completes the
// upload started by LANResignStart, if any, and swaps the build in.
func LANResignFinish(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string   `json:"release_id"`
			Error     string   `json:"error"`
			SHA256    string   `json:"sha256"`
			Size      int64    `json:"size"`
			Profile   []byte   `json:"profile"`
			Key       string   `json:"key"`
			UploadID  string   `json:"upload_id"`
			ETags     []string `json:"etags"`
		}
		if c.ShouldBindJSON(&req) != nil || (req.Error == "" && (!lancache.ValidDigest(req.SHA256) || req.Size <= 0)) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id with an error, or sha256 and size, are required")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		if req.Key != "" && !strings.HasPrefix(req.Key, "uploads/resigned/"+rel.ID+"/") {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid key")
			return
		}
		ctx := c.Request.Context()
		settings, _ := getCachedSettings(db)
		cloud, cloudErr := privateS3Client(settings)
		abort := func() {
			if req.Key != "" && cloudErr == nil {
				_ = cloud.AbortMultipartUpload(ctx, req.Key, req.UploadID)
			}
		}
		if req.Error != "" {
			abort()
			finishLANResign(db, cfg, rel, errors.New(req.Error))
			okJSON(c, http.StatusOK, gin.H{})
			return
		}
		var err error
		updates := map[string]any{"sha256": req.SHA256, "size_bytes": req.Size}
		if req.Key != "" {
			if err = cloudErr; err == nil {
				err = cloud.CompleteMultipartUpload(ctx, req.Key, req.UploadID, req.ETags)
			}
			if err == nil {
				if size, sizeErr := cloud.Size(ctx, req.Key); sizeErr != nil || size != req.Size {
					err = errors.New("the uploaded file does not match the re-signed size")
				}
			}
			updates["storage_path"] = "s3://" + req.Key
		}
		// Without a key the build was LAN-only at start; if it is public by
		// now, S3 has the old file, the update below fails and the server
		// re-signs from S3 (see finishLANResign).
		rel.LANOnly = req.Key == ""
		if err == nil {
			err = saveResignedRelease(db, rel, updates, parseProvisioningProfileToStore(rel.ID, req.Profile), func() error { return nil })
		}
		if req.Key != "" && cloudErr == nil {
			// Remove the object that is no longer used.
			removeKey := strings.TrimPrefix(rel.StoragePath, "s3://")
			if err != nil {
				removeKey = req.Key
			}
			if delErr := cloud.Delete(context.Background(), removeKey); delErr != nil {
				log.Printf("[resign] release %s: delete superseded S3 object: %v", rel.ID, delErr)
			}
		}
		finishLANResign(db, cfg, rel, err)
		if err != nil {
			errJSON(c, http.StatusConflict, "RESIGN_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"release_id": rel.ID})
	}
}
