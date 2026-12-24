package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

// Direct uploads let a client send a package straight to S3. The server then
// downloads it once to parse and sign it, and uploads it again only when
// signing changed it. This keeps large packages off a slow server uplink.
const (
	directPartSize       = 16 << 20
	directMaxParts       = 10000
	directURLTTL         = 24 * time.Hour
	directProcessTimeout = 2 * time.Hour
	directKeepFinished   = 7 * 24 * time.Hour

	directUploading  = "uploading"
	directProcessing = "processing"
	directDone       = "done"
	directFailed     = "failed"
)

var directUploadQueue = make(chan string, 64)

type directUploadRequest struct {
	VariantID          string `json:"variant_id"`
	FileName           string `json:"file_name"`
	Size               int64  `json:"size"`
	Smart              bool   `json:"smart"`
	UpdateIcon         bool   `json:"update_icon"`
	Version            string `json:"version"`
	Build              int64  `json:"build"`
	Channel            string `json:"channel"`
	MinOS              string `json:"min_os"`
	Changelog          string `json:"changelog"`
	SparkleEdSignature string `json:"sparkle_ed_signature"`
	// Optional, see uploadRequest.
	RequestKey   string `json:"request_key"`
	SourceSHA256 string `json:"source_sha256"`
}

// directUploadReceipt is the receipt to record for a direct upload, or nil
// when it was started without a request key.
func directUploadReceipt(s store.UploadSession) (*store.UploadReceipt, error) {
	r := uploadRequest{
		RequestKey: s.RequestKey, SourceSHA256: s.SourceSHA256, Smart: s.Smart, Version: s.Version, SparkleEdSignature: s.SparkleEdSignature,
		Channel: s.Channel, MinOS: s.MinOS, Changelog: s.Changelog,
	}
	// Processing uses only a positive build; anything else means none was sent.
	if s.Build > 0 {
		r.Build = &s.Build
	}
	return r.receipt(s.VariantID)
}

// directUploadClient returns the S3 client for direct uploads, or an error
// when S3 storage is not set up.
func directUploadClient(cfg *config.Config, s store.SystemSettings) (*s3client.Client, error) {
	if s.StorageType != "s3" || s.S3Endpoint == "" || s.S3Bucket == "" || s.S3AccessKey == "" || s.S3SecretKey == "" {
		return nil, errors.New("direct upload needs S3 storage")
	}
	if cfg.Server.PrivateS3 {
		return privateS3Client(s)
	}
	return s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey), nil
}

// multipartPartSize is directPartSize, or larger for files that would need
// more than the 10,000 parts S3 allows.
func multipartPartSize(size int64) int64 {
	if need := (size + directMaxParts - 1) / directMaxParts; need > directPartSize {
		return (need + 1<<20 - 1) &^ (1<<20 - 1)
	}
	return directPartSize
}

func presignParts(ctx context.Context, cloud *s3client.Client, key, uploadID string, count int) ([]gin.H, error) {
	parts := make([]gin.H, count)
	for i := range parts {
		u, err := cloud.PresignUploadPart(ctx, key, uploadID, int32(i+1), directURLTTL)
		if err != nil {
			return nil, err
		}
		parts[i] = gin.H{"number": i + 1, "url": u}
	}
	return parts, nil
}

func directPartCount(s store.UploadSession) int {
	return int((s.SizeBytes + s.PartSize - 1) / s.PartSize)
}

// StartDirectUpload starts a multipart upload and returns one presigned URL per part.
func StartDirectUpload(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req directUploadRequest
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.VariantID) == "" || req.Size <= 0 {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "variant_id, file_name and a positive size are required")
			return
		}
		target, err := loadUploadTarget(db, strings.TrimSpace(req.VariantID))
		if err == nil && !middleware.PrincipalFrom(c).CanAccessProduct(target.Product.ID) {
			err = errors.New("variant not found")
		}
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		req.SparkleEdSignature, err = normalizeSparkleEdSignature(req.SparkleEdSignature)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		ext := detectFileExt(req.FileName)
		if !isAllowedVariantFileExt(target.Variant.Platform, ext) {
			recordUploadFailureIssue(c, db, cfg, http.StatusBadRequest, "BAD_REQUEST", "file extension mismatch", target.Product.ID, target.Variant.ID, "", map[string]string{
				"platform":      target.Variant.Platform,
				"file_ext":      ext,
				"direct_upload": "true",
			})
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "file extension mismatch")
			return
		}
		s := store.UploadSession{
			ID: "upl_" + randHexN(8), ProductID: target.Product.ID, VariantID: target.Variant.ID, ReleaseID: "rel_" + randHexN(8),
			FileName: safeUploadFilename(req.FileName, ext), SizeBytes: req.Size, PartSize: directPartSize, Smart: req.Smart, UpdateIcon: req.UpdateIcon,
			Version: req.Version, Build: req.Build, Channel: req.Channel, MinOS: req.MinOS, Changelog: req.Changelog, SparkleEdSignature: req.SparkleEdSignature,
			ClientIP: c.ClientIP(), UserAgent: c.Request.UserAgent(), Status: directUploading,
			RequestKey: req.RequestKey, SourceSHA256: req.SourceSHA256,
		}
		p := plainUploadParams(target, uploadFields{})
		if p.Receipt, err = directUploadReceipt(s); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		if answerReplay(c, db, cfg, p) {
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := directUploadClient(cfg, settings)
		if err != nil {
			errJSON(c, http.StatusConflict, "DIRECT_UPLOAD_UNAVAILABLE", err.Error())
			return
		}
		s.PartSize = multipartPartSize(req.Size)
		s.ObjectKey = releaseS3Key(s.ProductID, s.VariantID, s.ReleaseID, s.FileName)
		s.S3Endpoint, s.S3Bucket = cloud.Endpoint(), cloud.Bucket()
		ctx := c.Request.Context()
		if s.MultipartID, err = cloud.CreateMultipartUpload(ctx, s.ObjectKey, contentTypeForExt(ext)); err != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusBadGateway, "S3", err.Error(), s.ProductID, s.VariantID, s.ReleaseID, map[string]string{"direct_upload": "true", "stage": "create_multipart", "file_ext": ext})
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		parts, err := presignParts(ctx, cloud, s.ObjectKey, s.MultipartID, directPartCount(s))
		if err != nil {
			_ = cloud.AbortMultipartUpload(ctx, s.ObjectKey, s.MultipartID)
			recordUploadFailureIssue(c, db, cfg, http.StatusInternalServerError, "S3", err.Error(), s.ProductID, s.VariantID, s.ReleaseID, map[string]string{"direct_upload": "true", "stage": "presign_parts", "file_ext": ext})
			errJSON(c, http.StatusInternalServerError, "S3", err.Error())
			return
		}
		if err := db.Create(&s).Error; err != nil {
			_ = cloud.AbortMultipartUpload(ctx, s.ObjectKey, s.MultipartID)
			recordUploadFailureIssue(c, db, cfg, http.StatusInternalServerError, "DB", err.Error(), s.ProductID, s.VariantID, s.ReleaseID, map[string]string{"direct_upload": "true", "stage": "save_session", "file_ext": ext})
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusCreated, gin.H{"upload": gin.H{"id": s.ID, "part_size": s.PartSize, "parts": parts}})
	}
}

// CompleteDirectUpload joins the uploaded parts and queues the package for processing.
func CompleteDirectUpload(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		s, ok := loadDirectUpload(c, db)
		if !ok {
			return
		}
		if s.Status != directUploading {
			// A repeated request after the upload was already completed.
			okJSON(c, http.StatusAccepted, directUploadView(c, db, cfg, s))
			return
		}
		var req struct {
			Parts []struct {
				Number int    `json:"number"`
				ETag   string `json:"etag"`
			} `json:"parts"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || len(req.Parts) != directPartCount(s) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "list every uploaded part once, in order")
			return
		}
		etags := make([]string, len(req.Parts))
		for i, p := range req.Parts {
			if p.Number != i+1 || p.ETag == "" {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "list every uploaded part once, in order")
				return
			}
			etags[i] = p.ETag
		}
		settings, _ := getCachedSettings(db)
		cloud, err := directUploadClient(cfg, settings)
		if s.S3Endpoint != "" || s.S3Bucket != "" {
			if err != nil || !sameS3Target(s.S3Endpoint, s.S3Bucket, cloud.Endpoint(), cloud.Bucket()) {
				fail := storageChangedFailure()
				failDirectUpload(db, cfg, s.ID, fail)
				errJSON(c, fail.Status, fail.Code, fail.Message)
				return
			}
		} else if err != nil {
			errJSON(c, http.StatusConflict, "DIRECT_UPLOAD_UNAVAILABLE", err.Error())
			return
		}
		ctx := c.Request.Context()
		if err := cloud.CompleteMultipartUpload(ctx, s.ObjectKey, s.MultipartID, etags); err != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusBadGateway, "S3", err.Error(), s.ProductID, s.VariantID, s.ReleaseID, map[string]string{"direct_upload": "true", "upload_session_id": s.ID, "stage": "complete_multipart"})
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		if size, err := cloud.Size(ctx, s.ObjectKey); err != nil || size != s.SizeBytes {
			_ = cloud.Delete(ctx, s.ObjectKey)
			fail := &uploadFailure{http.StatusBadRequest, "SIZE_MISMATCH", "the uploaded file does not match the declared size"}
			failDirectUpload(db, cfg, s.ID, fail)
			errJSON(c, fail.Status, fail.Code, fail.Message)
			return
		}
		var transferMs int64
		if !s.CreatedAt.IsZero() {
			if d := time.Since(s.CreatedAt).Milliseconds(); d > 0 {
				transferMs = d
			} else {
				transferMs = 1
			}
		}
		if err := db.Model(&store.UploadSession{}).Where("id = ?", s.ID).Updates(map[string]any{
			"status": directProcessing, "transfer_ms": transferMs,
		}).Error; err != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusInternalServerError, "DB", err.Error(), s.ProductID, s.VariantID, s.ReleaseID, map[string]string{"direct_upload": "true", "upload_session_id": s.ID, "stage": "queue_processing"})
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		s.Status = directProcessing
		if cfg.Server.Serverless {
			appendAsyncJobHeader(c, "upload", s.ID)
			dispatchServerlessJob(c.Request.Context(), cfg, "upload", s.ID)
		} else {
			go func() { directUploadQueue <- s.ID }()
		}
		okJSON(c, http.StatusAccepted, directUploadView(c, db, cfg, s))
	}
}

// GetDirectUpload reports the state of a direct upload and, once done, the release.
func GetDirectUpload(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if s, ok := loadDirectUpload(c, db); ok {
			okJSON(c, http.StatusOK, directUploadView(c, db, cfg, s))
		}
	}
}

func loadDirectUpload(c *gin.Context, db *gorm.DB) (store.UploadSession, bool) {
	var s store.UploadSession
	if err := db.Where("id = ?", c.Param("uploadID")).First(&s).Error; err != nil || !middleware.PrincipalFrom(c).CanAccessProduct(s.ProductID) {
		errJSON(c, http.StatusNotFound, "NOT_FOUND", "upload not found")
		return s, false
	}
	return s, true
}

func directUploadView(c *gin.Context, db *gorm.DB, cfg *config.Config, s store.UploadSession) gin.H {
	view := gin.H{"id": s.ID, "status": s.Status}
	switch s.Status {
	case directFailed:
		view["error"] = gin.H{"status": s.ErrorStatus, "code": s.ErrorCode, "message": s.ErrorMessage}
	case directDone:
		// The release may have been deleted since; then there is no result.
		var rel store.Release
		target, err := loadUploadTarget(db, s.VariantID)
		if err == nil {
			err = db.Where("id = ?", s.ReleaseID).First(&rel).Error
		}
		if err == nil {
			view["result"] = uploadResponse(c, db, cfg, uploadParams{
				ProductID: target.Product.ID, ProductSlug: target.Product.Slug, ProductName: target.Product.Name,
				VariantID: target.Variant.ID, LegacyAppID: target.LegacyAppID, Platform: target.Variant.Platform,
				Identifier: coalesceFirstNonEmpty(s.Identifier, target.Variant.Identifier),
			}, rel)
		}
	}
	return view
}

func storageChangedFailure() *uploadFailure {
	return &uploadFailure{http.StatusConflict, "STORAGE_CHANGED", "storage settings changed while the upload was in progress"}
}

func failDirectUpload(db *gorm.DB, cfg *config.Config, id string, fail *uploadFailure) {
	err := db.Model(&store.UploadSession{}).Where("id = ?", id).Updates(map[string]any{
		"status": directFailed, "error_status": fail.Status, "error_code": fail.Code, "error_message": fail.Message,
	}).Error
	if err != nil {
		log.Printf("[direct-upload] %s: record failure: %v", id, err)
	}
	var s store.UploadSession
	if db.Where("id = ?", id).First(&s).Error == nil {
		recordUploadFailureIssue(nil, db, cfg, fail.Status, fail.Code, fail.Message, s.ProductID, s.VariantID, s.ReleaseID, map[string]string{
			"direct_upload":     "true",
			"upload_session_id": s.ID,
			"file_ext":          detectFileExt(s.FileName),
			"smart_upload":      strconv.FormatBool(s.Smart),
			"version":           s.Version,
		})
	}
}

// RunDirectUploads processes completed direct uploads one at a time, so a
// small server is not flooded, and expires uploads that were never completed.
// Uploads that were processing when the server stopped are processed again.
func RunDirectUploads(db *gorm.DB, cfg *config.Config) {
	var pending []string
	if err := db.Model(&store.UploadSession{}).Where("status = ?", directProcessing).Order("updated_at").Pluck("id", &pending).Error; err != nil {
		log.Printf("[direct-upload] list pending uploads: %v", err)
	}
	for _, id := range pending {
		processDirectUpload(db, cfg, id)
	}
	expireDirectUploads(db, cfg)
	retryObjectCleanups(db, cfg)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case id := <-directUploadQueue:
			processDirectUpload(db, cfg, id)
		case <-ticker.C:
			expireDirectUploads(db, cfg)
			retryObjectCleanups(db, cfg)
		}
	}
}

func processDirectUpload(db *gorm.DB, cfg *config.Config, id string) {
	var s store.UploadSession
	if db.Where("id = ? AND status = ?", id, directProcessing).First(&s).Error != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), directProcessTimeout)
	defer cancel()
	settings, _ := getCachedSettings(db)
	cloud, err := directUploadClient(cfg, settings)
	if s.S3Endpoint != "" || s.S3Bucket != "" {
		if err != nil || !sameS3Target(s.S3Endpoint, s.S3Bucket, cloud.Endpoint(), cloud.Bucket()) {
			fail := storageChangedFailure()
			log.Printf("[direct-upload] %s: %s", s.ID, fail.Message)
			failDirectUpload(db, cfg, s.ID, fail)
			if cleanupCloud, cerr := cleanupS3Client(cfg, settings); cerr == nil && sameS3Target(s.S3Endpoint, s.S3Bucket, cleanupCloud.Endpoint(), cleanupCloud.Bucket()) {
				cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
				defer stop()
				deleteAttemptObject(cleanup, db, cleanupCloud, s.ObjectKey)
			} else {
				enqueueObjectCleanup(db, s.ObjectKey, s.S3Endpoint, s.S3Bucket)
			}
			return
		}
	} else if err != nil {
		failDirectUpload(db, cfg, s.ID, &uploadFailure{http.StatusServiceUnavailable, "S3", err.Error()})
		return
	}
	fail := runDirectUpload(ctx, db, cfg, cloud, s)
	if fail == nil {
		return
	}
	log.Printf("[direct-upload] %s: %s", s.ID, fail.Message)
	failDirectUpload(db, cfg, s.ID, fail)
	cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	deleteAttemptObject(cleanup, db, cloud, s.ObjectKey)
}

func cleanupS3Client(cfg *config.Config, s store.SystemSettings) (*s3client.Client, error) {
	if s.S3Endpoint == "" || s.S3Bucket == "" || s.S3AccessKey == "" || s.S3SecretKey == "" {
		return nil, errors.New("S3 storage is not configured")
	}
	if cfg.Server.PrivateS3 {
		return privateS3Client(s)
	}
	return s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey), nil
}

func enqueueObjectCleanup(db *gorm.DB, key, endpoint, bucket string) {
	item := store.ObjectCleanup{
		ObjectKey:  key,
		S3Endpoint: endpoint,
		S3Bucket:   bucket,
		CreatedAt:  time.Now(),
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&item).Error; err != nil {
		log.Printf("[upload] remember %s for deletion: %v", key, err)
	}
}

// deleteAttemptObject deletes an S3 object that only an upload attempt
// without a recorded release uses from cloud, the store that holds it. When
// that fails, the key and cloud's endpoint and bucket are kept so
// retryObjectCleanups deletes it only from that store.
func deleteAttemptObject(ctx context.Context, db *gorm.DB, cloud *s3client.Client, key string) {
	err := cloud.Delete(ctx, key)
	if err == nil {
		return
	}
	log.Printf("[upload] delete %s: %v; will retry", key, err)
	enqueueObjectCleanup(db, key, cloud.Endpoint(), cloud.Bucket())
}

// retryObjectCleanups deletes the objects deleteAttemptObject could not. A task
// runs only when its recorded endpoint and bucket reach the same S3 target as
// the current settings (see s3client.Target), so a storage switch never
// deletes from a different store. The other tasks stay queued.
func retryObjectCleanups(db *gorm.DB, cfg *config.Config) {
	var items []store.ObjectCleanup
	if err := db.Find(&items).Error; err != nil || len(items) == 0 {
		return
	}
	settings, _ := getCachedSettings(db)
	cloud, err := cleanupS3Client(cfg, settings)
	if err != nil {
		log.Printf("[upload] %d objects wait for deletion: %v", len(items), err)
		return
	}
	current, err := s3client.Target(cloud.Endpoint(), cloud.Bucket())
	if err != nil {
		log.Printf("[upload] %d objects wait for deletion: %v", len(items), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, item := range items {
		if item.S3Endpoint == "" && item.S3Bucket == "" {
			if settings.StorageType != "s3" {
				continue
			}
		} else if target, err := s3client.Target(item.S3Endpoint, item.S3Bucket); err != nil || target != current {
			log.Printf("[upload] skip cleanup %s: target %s/%s is not the current store %s; keeping task", item.ObjectKey, item.S3Endpoint, item.S3Bucket, current)
			continue
		}
		if err := cloud.Delete(ctx, item.ObjectKey); err != nil {
			log.Printf("[upload] delete %s: %v; will retry", item.ObjectKey, err)
			continue
		}
		if err := db.Delete(&store.ObjectCleanup{}, "object_key = ? AND s3_endpoint = ? AND s3_bucket = ?", item.ObjectKey, item.S3Endpoint, item.S3Bucket).Error; err != nil {
			log.Printf("[upload] forget deleted %s: %v", item.ObjectKey, err)
		}
	}
}

func runDirectUpload(ctx context.Context, db *gorm.DB, cfg *config.Config, cloud *s3client.Client, s store.UploadSession) *uploadFailure {
	target, err := loadUploadTarget(db, s.VariantID)
	if err != nil {
		return &uploadFailure{http.StatusBadRequest, "BAD_REQUEST", err.Error()}
	}
	receipt, err := directUploadReceipt(s)
	if err != nil {
		return &uploadFailure{http.StatusBadRequest, "BAD_REQUEST", err.Error()}
	}
	ext := detectFileExt(s.FileName)
	appDir := filepath.Join("uploads", s.ProductID, s.VariantID, s.ReleaseID)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return &uploadFailure{http.StatusInternalServerError, "IO", err.Error()}
	}
	keepLocal := false
	defer func() {
		if !keepLocal {
			_ = os.RemoveAll(appDir)
		}
	}()
	destPath := filepath.Join(appDir, s.FileName)
	preHash, preSize, err := downloadS3Object(ctx, cloud, s.ObjectKey, destPath)
	if err != nil {
		return &uploadFailure{http.StatusBadGateway, "S3", err.Error()}
	}
	if preSize != s.SizeBytes {
		return &uploadFailure{http.StatusBadRequest, "SIZE_MISMATCH", "the uploaded file does not match the declared size"}
	}
	if receipt != nil && preHash != receipt.SourceSHA256 {
		return &uploadFailure{http.StatusBadRequest, "SOURCE_SHA256_MISMATCH", "the uploaded file does not match source_sha256"}
	}
	if requiresZipMagic(ext) && !hasZipMagicFile(destPath) {
		return &uploadFailure{http.StatusBadRequest, "BAD_FILE", "invalid archive"}
	}
	fields := uploadFields{Version: s.Version, Channel: s.Channel, MinOS: s.MinOS, Changelog: s.Changelog, SparkleEdSignature: s.SparkleEdSignature, UpdateIcon: s.UpdateIcon}
	if s.Build > 0 {
		fields.Build = strconv.FormatInt(s.Build, 10)
	}
	p := plainUploadParams(target, fields)
	if s.Smart {
		parsed, err := parsePackage(ext, destPath, s.FileName, s.SizeBytes)
		if err != nil {
			return &uploadFailure{http.StatusBadRequest, "PARSE_ERROR", err.Error()}
		}
		p = smartUploadParams(target, fields, parsed)
	}
	p.Receipt = receipt
	p.UploadChannel = "direct_s3"
	p.UploadSource = detectUploadSourceFromUA(s.UserAgent)
	if s.Smart {
		p.UploadMode = "smart"
	} else {
		p.UploadMode = "plain"
	}
	p.UploadStartedAt = s.CreatedAt
	p.TransferMs = s.TransferMs
	release := newUploadRelease(p, s.ReleaseID, ext)
	release.FileName = s.FileName
	var cleanSourceS3 bool
	var fail *uploadFailure
	keepLocal, cleanSourceS3, fail = finishUpload(ctx, db, cfg, p, &release, destPath, preHash, preSize, cloud, s.ClientIP, s.UserAgent, func(tx *gorm.DB) error {
		return tx.Model(&store.UploadSession{}).Where("id = ?", s.ID).Updates(map[string]any{"status": directDone, "identifier": p.Identifier}).Error
	})
	if fail != nil && fail.Code == receiptTaken {
		// Another upload with the same request key was recorded first; this
		// one's object is deleted and the upload reports that release.
		rel, replayFail := replayUploadReceipt(db, p.Receipt)
		if replayFail != nil {
			return replayFail
		}
		if rel == nil {
			return fail
		}
		deleteAttemptObject(ctx, db, cloud, s.ObjectKey)
		if err := db.Model(&store.UploadSession{}).Where("id = ?", s.ID).Updates(map[string]any{"status": directDone, "release_id": rel.ID}).Error; err != nil {
			return &uploadFailure{http.StatusInternalServerError, "DB", err.Error()}
		}
		return nil
	}
	if fail == nil && cleanSourceS3 {
		// Storage was switched away from the original S3 store while the
		// package was processed, so the release lives elsewhere now.
		deleteAttemptObject(ctx, db, cloud, s.ObjectKey)
	}
	return fail
}

// downloadS3Object saves an object to filename and returns its SHA-256 and size.
func downloadS3Object(ctx context.Context, cloud *s3client.Client, key, filename string) (string, int64, error) {
	body, err := cloud.Download(ctx, key)
	if err != nil {
		return "", 0, err
	}
	defer body.Close()
	file, err := os.Create(filename)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, h), body)
	if err = errors.Join(err, file.Close()); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// expireDirectUploads aborts uploads not completed within the URL lifetime and
// forgets finished ones after a week.
func expireDirectUploads(db *gorm.DB, cfg *config.Config) {
	var stale []store.UploadSession
	if err := db.Where("status = ? AND created_at < ?", directUploading, time.Now().Add(-directURLTTL)).Find(&stale).Error; err != nil {
		log.Printf("[direct-upload] list stale uploads: %v", err)
		return
	}
	if len(stale) > 0 {
		settings, _ := getCachedSettings(db)
		cloud, cloudErr := directUploadClient(cfg, settings)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, s := range stale {
			canAbort := cloudErr == nil && ((s.S3Endpoint == "" && s.S3Bucket == "") || sameS3Target(s.S3Endpoint, s.S3Bucket, cloud.Endpoint(), cloud.Bucket()))
			if canAbort {
				if err := cloud.AbortMultipartUpload(ctx, s.ObjectKey, s.MultipartID); err != nil {
					log.Printf("[direct-upload] %s: abort upload: %v", s.ID, err)
				}
			}
			failDirectUpload(db, cfg, s.ID, &uploadFailure{http.StatusGone, "UPLOAD_EXPIRED", "the upload was not completed in time"})
		}
	}
	if err := db.Where("status IN ? AND updated_at < ?", []string{directDone, directFailed}, time.Now().Add(-directKeepFinished)).Delete(&store.UploadSession{}).Error; err != nil {
		log.Printf("[direct-upload] delete finished uploads: %v", err)
	}
}
