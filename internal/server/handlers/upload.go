package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"howett.net/plist"

	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

type uploadParams struct {
	VariantID, ProductID, ProductSlug, ProductName, LegacyAppID string
	Platform, Identifier, Version, Channel, MinOS, Changelog    string
	SparkleEdSignature                                          string
	Build                                                       int64
	IconBase64, Filename, SavedFilePath                         string
	PreHash                                                     string
	PreSize                                                     int64
	BackfillIdentifier                                          bool
	// ParsedIcon is the icon found in the package. IconBase64, sent with the
	// upload, always applies. Otherwise a package icon fills an empty product
	// icon, updates an auto-extracted icon from the same variant (or legacy
	// unowned icon), or replaces any icon when UpdateIcon is true.
	ParsedIcon    string
	HasIcon       bool
	IconVariantID string
	IconCustom    bool
	UpdateIcon    bool
	// Receipt is recorded with the release when the client sent a request key.
	Receipt *store.UploadReceipt
	// Telemetry metadata describing how and where the package was uploaded.
	UploadChannel    string // "lan_cache" | "direct_s3" | "server"
	UploadSource     string // "cli" | "admin_web" | "api"
	UploadMode       string // "smart" | "plain"
	StorageTarget    string // "s3" | "lan_cache" | "local"
	S3Bucket         string
	Signed           bool
	DownloadSources  []string
	UploadStartedAt  time.Time
	UploadDurationMs int64 // pre-measured duration (e.g. from LAN cache) added to server commit time
	TransferMs       int64 // client-to-ingest transfer duration when measurable
}

func computeSpeedBps(sizeBytes, durationMs int64) int64 {
	if sizeBytes <= 0 || durationMs <= 0 {
		return 0
	}
	return int64(float64(sizeBytes) * 1000.0 / float64(durationMs))
}

func detectUploadSourceFromUA(ua string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	switch {
	case strings.HasPrefix(lower, "aota-cli"):
		return "cli"
	case strings.Contains(lower, "mozilla/") && (strings.Contains(lower, "applewebkit/") || strings.Contains(lower, "gecko/")):
		return "admin_web"
	default:
		return "api"
	}
}

func detectUploadSource(c *gin.Context) string {
	if c == nil {
		return "api"
	}
	for _, raw := range []string{c.GetHeader("X-AOTA-Client"), c.PostForm("client_source")} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "cli", "admin_web", "api":
			return strings.ToLower(strings.TrimSpace(raw))
		}
	}
	if src := detectUploadSourceFromUA(c.Request.UserAgent()); src != "api" {
		return src
	}
	if ref := strings.ToLower(c.GetHeader("Referer")); strings.Contains(ref, "/admin") {
		return "admin_web"
	}
	return "api"
}

func parseUploadFormTarget(c *gin.Context, db *gorm.DB, cfg *config.Config) (uploadTarget, *multipart.FileHeader, string, bool) {
	vid := strings.TrimSpace(c.PostForm("variant_id"))
	if vid == "" {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing variant_id")
		return uploadTarget{}, nil, "", false
	}
	target, err := loadUploadTarget(db, vid)
	// Admin tokens may target any variant; personal tokens only their products.
	if err == nil && !middleware.PrincipalFrom(c).CanAccessProduct(target.Product.ID) {
		err = errors.New("variant not found")
	}
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return uploadTarget{}, nil, "", false
	}
	file, err := c.FormFile("app_file")
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing app_file")
		return uploadTarget{}, nil, "", false
	}
	ext := detectFileExt(file.Filename)
	if !isAllowedVariantFileExt(target.Variant.Platform, ext) {
		recordUploadFailureIssue(c, db, cfg, http.StatusBadRequest, "BAD_REQUEST", "file extension mismatch", target.Product.ID, target.Variant.ID, "", map[string]string{
			"platform": target.Variant.Platform,
			"file_ext": ext,
		})
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "file extension mismatch")
		return uploadTarget{}, nil, "", false
	}
	return target, file, ext, true
}

// uploadFields are the optional release fields a client sends with a package.
type uploadFields struct {
	Version, Build, Channel, MinOS, Changelog, IconBase64, SparkleEdSignature string
	UpdateIcon                                                                bool
}

func parseBoolFormField(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func formUploadFields(c *gin.Context) uploadFields {
	return uploadFields{
		Version: c.PostForm("version"), Build: c.PostForm("build"), Channel: c.PostForm("channel"),
		MinOS: c.PostForm("min_os"), Changelog: c.PostForm("changelog"), IconBase64: c.PostForm("icon_base64"), SparkleEdSignature: c.PostForm("sparkle_ed_signature"),
		UpdateIcon: parseBoolFormField(c.PostForm("update_icon")),
	}
}

func plainUploadParams(target uploadTarget, f uploadFields) uploadParams {
	build, _ := strconv.ParseInt(f.Build, 10, 64)
	return uploadParams{
		VariantID: target.Variant.ID, ProductID: target.Product.ID, ProductSlug: target.Product.Slug,
		ProductName: target.Product.Name, LegacyAppID: target.LegacyAppID, Platform: target.Variant.Platform,
		Identifier: target.Variant.Identifier, Version: f.Version, Build: build,
		Channel: f.Channel, MinOS: coalesceFirstNonEmpty(f.MinOS, target.Variant.MinOS), SparkleEdSignature: f.SparkleEdSignature,
		Changelog: f.Changelog, IconBase64: f.IconBase64,
		HasIcon: target.Product.IconPath != "", IconVariantID: target.Product.IconVariantID,
		IconCustom: target.Product.IconCustom, UpdateIcon: f.UpdateIcon,
	}
}

// parsePackage reads release details from an IPA or APK; other packages give nil.
func parsePackage(ext, path, name string, size int64) (gin.H, error) {
	switch ext {
	case ".apk":
		return parseAPKFromPath(path, name, size)
	case ".ipa":
		return parseIPAFromPath(path, name, size)
	}
	return nil, nil
}

// smartUploadParams takes release details from the parsed package. Fields the
// client sent win over parsed ones.
func smartUploadParams(target uploadTarget, f uploadFields, parsed gin.H) uploadParams {
	p := uploadParams{
		VariantID: target.Variant.ID, ProductID: target.Product.ID, ProductSlug: target.Product.Slug,
		ProductName: target.Product.Name, LegacyAppID: target.LegacyAppID, Platform: target.Variant.Platform,
		Identifier: target.Variant.Identifier, MinOS: target.Variant.MinOS, SparkleEdSignature: f.SparkleEdSignature,
		HasIcon: target.Product.IconPath != "", IconVariantID: target.Product.IconVariantID,
		IconCustom: target.Product.IconCustom, UpdateIcon: f.UpdateIcon,
	}
	if p.Platform == "ios" {
		p.Identifier, p.Version = coalesceFirstNonEmpty(strFromMap(parsed, "bundle_id"), p.Identifier), strFromMap(parsed, "version")
		p.Build, _ = strconv.ParseInt(strFromMap(parsed, "build"), 10, 64)
	} else if p.Platform == "android" {
		p.Identifier, p.Version = coalesceFirstNonEmpty(strFromMap(parsed, "package_name"), p.Identifier), strFromMap(parsed, "version_name")
		if v, ok := parsed["version_code"].(int); ok {
			p.Build = int64(v)
		}
		p.MinOS = coalesceFirstNonEmpty(strFromMap(parsed, "min_sdk"), p.MinOS)
	}
	p.MinOS = coalesceFirstNonEmpty(f.MinOS, strFromMap(parsed, "min_os"), p.MinOS)
	p.IconBase64, p.ParsedIcon = f.IconBase64, strFromMap(parsed, "icon_base64")
	p.BackfillIdentifier = target.Variant.Identifier == "" && p.Identifier != ""
	p.Version = coalesceFirstNonEmpty(f.Version, p.Version)
	if f.Build != "" {
		p.Build, _ = strconv.ParseInt(f.Build, 10, 64)
	}
	p.Channel, p.Changelog = coalesceFirstNonEmpty(f.Channel), coalesceFirstNonEmpty(f.Changelog)
	return p
}

// smartUploadFilename names a parsed package after its original name, the
// upload time and its version.
func smartUploadFilename(original, version, ext string) string {
	stem := strings.TrimSuffix(filepath.Base(original), filepath.Ext(filepath.Base(original)))
	return fmt.Sprintf("%s_%s_%s%s", coalesceFirstNonEmpty(sanitizeFilename(stem), "app"), time.Now().Format("20060102_150405"), coalesceFirstNonEmpty(sanitizeFilename(version), "0"), ext)
}

func Upload(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		startedAt := time.Now()
		target, file, _, ok := parseUploadFormTarget(c, db, cfg)
		if !ok {
			return
		}
		transferMs := time.Since(startedAt).Milliseconds()
		receipt, err := formUploadRequest(c, false).receipt(target.Variant.ID)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		p := plainUploadParams(target, formUploadFields(c))
		var signatureErr error
		p.SparkleEdSignature, signatureErr = normalizeSparkleEdSignature(p.SparkleEdSignature)
		if signatureErr != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", signatureErr.Error())
			return
		}
		p.Receipt = receipt
		p.UploadChannel = "server"
		p.UploadSource = detectUploadSource(c)
		p.UploadMode = "plain"
		p.UploadStartedAt = startedAt
		p.TransferMs = transferMs
		doUpload(c, db, cfg, file, p)
	}
}

func SmartUpload(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		startedAt := time.Now()
		target, file, ext, ok := parseUploadFormTarget(c, db, cfg)
		if !ok {
			return
		}
		transferMs := time.Since(startedAt).Milliseconds()
		receipt, err := formUploadRequest(c, true).receipt(target.Variant.ID)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		origTmp, err := os.CreateTemp("", "smart-orig-*"+ext)
		if err != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusInternalServerError, "IO", err.Error(), target.Product.ID, target.Variant.ID, "", map[string]string{"platform": target.Variant.Platform, "file_ext": ext, "smart_upload": "true"})
			errJSON(c, http.StatusInternalServerError, "IO", err.Error())
			return
		}
		origPath := origTmp.Name()
		defer os.Remove(origPath)
		src, err := file.Open()
		if err != nil {
			origTmp.Close()
			recordUploadFailureIssue(c, db, cfg, http.StatusBadRequest, "BAD_FILE", err.Error(), target.Product.ID, target.Variant.ID, "", map[string]string{"platform": target.Variant.Platform, "file_ext": ext, "smart_upload": "true"})
			errJSON(c, http.StatusBadRequest, "BAD_FILE", err.Error())
			return
		}
		h := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(origTmp, h), src)
		src.Close()
		if cerr := origTmp.Close(); copyErr == nil {
			copyErr = cerr
		}
		if copyErr != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusInternalServerError, "IO", copyErr.Error(), target.Product.ID, target.Variant.ID, "", map[string]string{"platform": target.Variant.Platform, "file_ext": ext, "smart_upload": "true"})
			errJSON(c, http.StatusInternalServerError, "IO", copyErr.Error())
			return
		}
		preHash := hex.EncodeToString(h.Sum(nil))

		parsed, err := parsePackage(ext, origPath, file.Filename, file.Size)
		if err != nil {
			recordUploadFailureIssue(c, db, cfg, http.StatusBadRequest, "PARSE_ERROR", err.Error(), target.Product.ID, target.Variant.ID, "", map[string]string{"platform": target.Variant.Platform, "file_ext": ext, "smart_upload": "true"})
			errJSON(c, http.StatusBadRequest, "PARSE_ERROR", err.Error())
			return
		}
		p := smartUploadParams(target, formUploadFields(c), parsed)
		var signatureErr error
		p.SparkleEdSignature, signatureErr = normalizeSparkleEdSignature(p.SparkleEdSignature)
		if signatureErr != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", signatureErr.Error())
			return
		}
		p.SavedFilePath = origPath
		p.PreHash = preHash
		p.PreSize = written
		p.Filename = smartUploadFilename(file.Filename, p.Version, ext)
		p.Receipt = receipt
		p.UploadChannel = "server"
		p.UploadSource = detectUploadSource(c)
		p.UploadMode = "smart"
		p.UploadStartedAt = startedAt
		p.TransferMs = transferMs
		doUpload(c, db, cfg, file, p)
	}
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_")
	}
	return strings.Trim(out, ".")
}

func isValidRasterIconHeader(data []byte) bool {
	if len(data) == 0 || len(data) > 5<<20 {
		return false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= 4096 && cfg.Height <= 4096 &&
		(format == "png" || format == "jpeg" || format == "gif" || format == "webp")
}

func validateRasterIcon(data []byte) bool {
	if !isValidRasterIconHeader(data) {
		return false
	}
	_, _, err := image.Decode(bytes.NewReader(data))
	return err == nil
}

// maxProductIconDim caps stored and served product icons to 256px on the
// longest edge (~3x Retina for the 88-92px hero tile) so 1024px App Store
// assets extracted from IPAs/APKs do not stream hundreds of kilobytes per load.
const maxProductIconDim = 256

func downscaleImageToFit(img image.Image, maxDim int) (image.Image, int, int, bool) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxDim && h <= maxDim {
		return img, w, h, false
	}
	if w >= h {
		h = max(1, (h*maxDim+w/2)/w)
		w = maxDim
	} else {
		w = max(1, (w*maxDim+h/2)/h)
		h = maxDim
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.BiLinear.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	return dst, w, h, true
}

// normalizeRasterIconPNG validates a raster image (PNG, JPEG, GIF, or WebP),
// downscales oversized icons to fit within maxProductIconDim (preserving aspect
// ratio), and returns clean PNG bytes along with its pixel dimensions.
func normalizeRasterIconPNG(data []byte) ([]byte, int, int, bool) {
	if len(data) == 0 || len(data) > 5<<20 {
		return nil, 0, 0, false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 ||
		(format != "png" && format != "jpeg" && format != "gif" && format != "webp") {
		return nil, 0, 0, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, false
	}
	img, w, h, resized := downscaleImageToFit(img, maxProductIconDim)
	if format == "png" && !resized {
		return data, w, h, true
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, 0, 0, false
	}
	return buf.Bytes(), w, h, true
}

// writeProductIcon writes PNG bytes to S3/R2 when S3 storage is active, or
// atomically to uploads/<productID>/icon.png on local disk, and updates the
// product's icon metadata (triggering read-cache invalidation).
func writeProductIcon(db *gorm.DB, productID, legacyAppID, variantID string, custom bool, iconData []byte) (string, int, int, int64, error) {
	pngBytes, w, h, ok := normalizeRasterIconPNG(iconData)
	if !ok {
		return "", 0, 0, 0, errors.New("invalid image; upload a PNG, JPEG, WebP, or GIF up to 5 MB")
	}
	relKey := filepath.ToSlash(filepath.Join("uploads", productID, "icon.png"))
	iconPath := relKey
	if settings, hasSettings := getCachedSettings(db); hasSettings &&
		settings.StorageType == "s3" && settings.S3Endpoint != "" && settings.S3Bucket != "" &&
		settings.S3AccessKey != "" && settings.S3SecretKey != "" {
		s3c := s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := s3c.Upload(ctx, relKey, bytes.NewReader(pngBytes), "image/png")
		cancel()
		if err != nil {
			return "", 0, 0, 0, err
		}
		iconPath = "s3://" + relKey
	} else {
		dir := filepath.Dir(relKey)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", 0, 0, 0, err
		}
		tmp, err := os.CreateTemp(dir, ".icon-*.png")
		if err != nil {
			return "", 0, 0, 0, err
		}
		tmpPath := tmp.Name()
		if _, err := tmp.Write(pngBytes); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return "", 0, 0, 0, err
		}
		if err := tmp.Chmod(0o644); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return "", 0, 0, 0, err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", 0, 0, 0, err
		}
		if err := os.Rename(tmpPath, relKey); err != nil {
			_ = os.Remove(tmpPath)
			return "", 0, 0, 0, err
		}
	}
	updates := map[string]any{
		"icon_path":       iconPath,
		"icon_custom":     custom,
		"icon_variant_id": variantID,
		"updated_at":      time.Now(),
	}
	if custom {
		updates["icon_variant_id"] = ""
	}
	dc := cacheFor(db)
	if dc != nil {
		dc.writeMu.Lock()
	}
	updateErr := db.Model(&store.Product{}).Where("id = ?", productID).Updates(updates).Error
	if updateErr == nil && legacyAppID != "" {
		_ = db.Model(&store.App{}).Where("id = ?", legacyAppID).Update("icon_path", iconPath).Error
	}
	if dc != nil {
		dc.writeMu.Unlock()
	}
	if updateErr != nil {
		return "", 0, 0, 0, updateErr
	}
	return iconPath, w, h, int64(len(pngBytes)), nil
}

func safeUploadFilename(raw, ext string) string {
	if raw == "" {
		return "app" + ext
	}
	base := filepath.Base(strings.ReplaceAll(raw, "\\", "/"))
	stem := base
	if len(base) > len(ext) && strings.EqualFold(base[len(base)-len(ext):], ext) {
		stem = base[:len(base)-len(ext)]
	}
	return coalesceFirstNonEmpty(sanitizeFilename(stem), "app") + ext
}

func hasZipMagicFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var m [4]byte
	n, _ := io.ReadFull(f, m[:])
	return n == 4 && m[0] == 'P' && m[1] == 'K'
}

// uploadFailure is an upload error with the HTTP status and code to report.
type uploadFailure struct {
	Status        int
	Code, Message string
}

func newUploadRelease(p uploadParams, releaseID, ext string) store.Release {
	return store.Release{
		ID: releaseID, AppID: p.LegacyAppID, VariantID: p.VariantID, Version: p.Version, Build: p.Build,
		Channel: p.Channel, MinOS: p.MinOS, Changelog: p.Changelog, SparkleEdSignature: p.SparkleEdSignature, FileExt: ext, MimeType: contentTypeForExt(ext),
	}
}

func releaseS3Key(productID, variantID, releaseID, filename string) string {
	return fmt.Sprintf("uploads/%s/%s/%s/%s", productID, variantID, releaseID, filename)
}

func doUpload(c *gin.Context, db *gorm.DB, cfg *config.Config, file *multipart.FileHeader, p uploadParams) {
	ext := detectFileExt(file.Filename)
	release := newUploadRelease(p, "rel_"+randHexN(8), ext)
	appDir := filepath.Join("uploads", p.ProductID, p.VariantID, release.ID)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		errJSON(c, http.StatusInternalServerError, "IO", err.Error())
		return
	}
	keepLocal := false
	defer func() {
		if !keepLocal {
			_ = os.RemoveAll(appDir)
		}
	}()

	release.FileName = safeUploadFilename(p.Filename, ext)
	destPath := filepath.Join(appDir, release.FileName)
	if filepath.Dir(filepath.Clean(destPath)) != filepath.Clean(appDir) {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid filename")
		return
	}
	preHash, preSize, ok := stageUploadFile(c, file, ext, p.SavedFilePath, p.PreHash, p.PreSize, destPath)
	if !ok {
		return
	}
	if p.Receipt != nil {
		if preHash == "" {
			var err error
			if preHash, preSize, err = hashReleaseFile(destPath); err != nil {
				errJSON(c, http.StatusInternalServerError, "IO", err.Error())
				return
			}
		}
		if preHash != p.Receipt.SourceSHA256 {
			errJSON(c, http.StatusBadRequest, "SOURCE_SHA256_MISMATCH", "the uploaded file does not match source_sha256")
			return
		}
		// Only once the bytes match may a retry get the recorded release.
		if answerReplay(c, db, cfg, p) {
			return
		}
	}
	var fail *uploadFailure
	keepLocal, _, fail = finishUpload(c.Request.Context(), db, cfg, p, &release, destPath, preHash, preSize, nil, c.ClientIP(), c.Request.UserAgent(), nil)
	if fail != nil && fail.Code == receiptTaken && answerReplay(c, db, cfg, p) {
		return
	}
	if fail != nil {
		recordUploadFailureIssue(c, db, cfg, fail.Status, fail.Code, fail.Message, p.ProductID, p.VariantID, release.ID, map[string]string{
			"platform": p.Platform,
			"file_ext": ext,
			"version":  p.Version,
		})
		errJSON(c, fail.Status, fail.Code, fail.Message)
		return
	}
	okJSON(c, http.StatusCreated, uploadResponse(c, db, cfg, p, release))
}

// sameS3Target reports whether two endpoint/bucket pairs route to the same S3
// bucket according to s3client.Target.
func sameS3Target(epA, bktA, epB, bktB string) bool {
	if epA == "" || bktA == "" || epB == "" || bktB == "" {
		return false
	}
	targetA, errA := s3client.Target(epA, bktA)
	targetB, errB := s3client.Target(epB, bktB)
	return errA == nil && errB == nil && targetA == targetB
}

// finishUpload signs, hashes and stores a package staged at destPath, then
// records the release. When sourceS3 is non-nil, the staged bytes with hash
// preHash already live at the release's key in sourceS3, so they are uploaded
// to the current S3 store only when signing changed them or storage switched
// to a different S3 target. onCommit runs inside the release transaction. It
// returns whether the release keeps its local file and whether the caller
// should delete the original object from sourceS3.
func finishUpload(ctx context.Context, db *gorm.DB, cfg *config.Config, p uploadParams, release *store.Release, destPath, preHash string, preSize int64, sourceS3 *s3client.Client, ip, ua string, onCommit func(tx *gorm.DB) error) (bool, bool, *uploadFailure) {
	release.StoragePath = filepath.ToSlash(destPath)
	settings, _ := getCachedSettings(db)
	signed, notarized, err := prepareSignedRelease(ctx, db, cfg, p.VariantID, p.Platform, destPath, settings)
	if err != nil {
		return false, false, &uploadFailure{http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error()}
	}
	release.Notarized = notarized
	release.SparkleEdSignature = p.SparkleEdSignature
	if !signed && preHash != "" {
		release.SHA256, release.SizeBytes = preHash, preSize
	} else if release.SHA256, release.SizeBytes, err = hashReleaseFile(destPath); err != nil {
		return false, false, &uploadFailure{http.StatusInternalServerError, "IO", err.Error()}
	}

	var profile *store.ProvisioningProfile
	if p.Platform == "ios" {
		profile, release.DeviceFamily = readIPAMetadata(release.ID, destPath)
	}
	iconData := extractUploadIcon(ctx, p, destPath, release.FileExt)

	var uploadedS3, wroteS3 *s3client.Client
	var uploadedS3Key string
	sameStore := false
	settings, _ = getCachedSettings(db)
	if cfg.Server.PrivateS3 && settings.StorageType == "s3" {
		if _, err := privateS3Client(settings); err != nil {
			return false, false, &uploadFailure{http.StatusServiceUnavailable, "S3", err.Error()}
		}
	}
	if settings.StorageType == "s3" && settings.S3Endpoint != "" && settings.S3Bucket != "" && settings.S3AccessKey != "" && settings.S3SecretKey != "" {
		s3c := s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
		s3Key := releaseS3Key(p.ProductID, p.VariantID, release.ID, release.FileName)
		sameStore = sourceS3 != nil && sameS3Target(sourceS3.Endpoint(), sourceS3.Bucket(), s3c.Endpoint(), s3c.Bucket())
		if sourceS3 == nil || !sameStore || release.SHA256 != preHash {
			f, err := os.Open(destPath)
			if err != nil {
				return false, false, &uploadFailure{http.StatusInternalServerError, "IO", "failed to read file for S3 upload"}
			}
			err = s3c.Upload(ctx, s3Key, f, release.MimeType)
			f.Close()
			if err != nil {
				return false, false, &uploadFailure{http.StatusInternalServerError, "S3", err.Error()}
			}
			wroteS3 = s3c
		}
		uploadedS3, uploadedS3Key, release.StoragePath = s3c, s3Key, "s3://"+s3Key
	}

	p.Signed = signed
	if uploadedS3 != nil {
		p.StorageTarget = "s3"
		p.S3Bucket = uploadedS3.Bucket()
	} else {
		p.StorageTarget = "local"
	}
	p.DownloadSources = availableDownloadSources(cfg, settings, *release)

	if err := recordRelease(db, p, release, profile, iconData, ip, ua, onCommit); err != nil {
		// The key belongs to this attempt's release ID alone. Bytes that were
		// already in S3 are deleted by the caller from the store holding them,
		// which may not be the current one.
		if wroteS3 != nil {
			deleteAttemptObject(ctx, db, wroteS3, uploadedS3Key)
		}
		if errors.Is(err, errReceiptTaken) {
			return false, false, &uploadFailure{http.StatusConflict, receiptTaken, err.Error()}
		}
		return false, false, &uploadFailure{http.StatusInternalServerError, "DB", err.Error()}
	}
	keepLocal := uploadedS3 == nil
	cleanSourceS3 := sourceS3 != nil && (keepLocal || !sameStore)

	if keepLocal {
		meta := map[string]any{
			"app_id": p.LegacyAppID, "product_id": p.ProductID, "variant_id": p.VariantID, "release_id": release.ID,
			"platform": p.Platform, "identifier": p.Identifier, "version": p.Version, "build": p.Build, "min_os": p.MinOS,
			"size": release.SizeBytes, "sha256": release.SHA256, "changelog": p.Changelog, "uploaded_by": "api", "uploaded_at": time.Now().UTC(),
		}
		if mf, err := os.Create(filepath.Join(filepath.Dir(destPath), "meta.json")); err == nil {
			_ = json.NewEncoder(mf).Encode(meta)
			_ = mf.Close()
		} else {
			log.Printf("[upload] WARN: failed to write meta.json: %v", err)
		}
	}
	return keepLocal, cleanSourceS3, nil
}

// recordRelease saves a stored release with its profile and receipt, then sets
// the product icon, logs the upload and applies the product's release
// retention. It returns errReceiptTaken, having saved nothing, when another
// release already has the receipt's request key.
func recordRelease(db *gorm.DB, p uploadParams, release *store.Release, profile *store.ProvisioningProfile, iconData []byte, ip, ua string, onCommit func(tx *gorm.DB) error) error {
	release.CreatedAt = time.Now()
	dc := cacheFor(db)
	if dc != nil {
		dc.writeMu.Lock()
	}
	txErr := db.Transaction(func(tx *gorm.DB) error {
		if p.Receipt != nil {
			r := *p.Receipt
			r.ReleaseID, r.CreatedAt = release.ID, release.CreatedAt
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&r)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errReceiptTaken
			}
		}
		if err := tx.Create(release).Error; err != nil {
			return err
		}
		if profile != nil {
			if err := tx.Create(profile).Error; err != nil {
				return err
			}
		}
		if p.BackfillIdentifier {
			if err := tx.Model(&store.Variant{}).Where("id = ? AND identifier = ''", p.VariantID).Update("identifier", p.Identifier).Error; err != nil {
				return err
			}
		}
		if onCommit != nil {
			return onCommit(tx)
		}
		return nil
	})
	if txErr == nil {
		uploadExtra := map[string]any{
			"upload_channel": coalesceFirstNonEmpty(p.UploadChannel, "server"),
			"upload_source":  coalesceFirstNonEmpty(p.UploadSource, detectUploadSourceFromUA(ua)),
			"upload_mode":    coalesceFirstNonEmpty(p.UploadMode, "plain"),
			"storage_target": coalesceFirstNonEmpty(p.StorageTarget, func() string {
				if release.LANOnly {
					return "lan_cache"
				}
				if strings.HasPrefix(release.StoragePath, "s3://") {
					return "s3"
				}
				return "local"
			}()),
			"lan_only":   release.LANOnly,
			"size_bytes": release.SizeBytes,
			"signed":     p.Signed,
		}
		if p.S3Bucket != "" {
			uploadExtra["s3_bucket"] = p.S3Bucket
		}
		if len(p.DownloadSources) > 0 {
			uploadExtra["download_sources"] = p.DownloadSources
		}
		durMs := p.UploadDurationMs
		if !p.UploadStartedAt.IsZero() {
			elapsed := time.Since(p.UploadStartedAt).Milliseconds()
			if elapsed > 0 {
				durMs += elapsed
			} else if durMs == 0 {
				durMs = 1
			}
		}
		if durMs > 0 {
			uploadExtra["duration_ms"] = durMs
			if speedBps := computeSpeedBps(release.SizeBytes, durMs); speedBps > 0 {
				uploadExtra["speed_bps"] = speedBps
			}
		}
		if p.TransferMs > 0 {
			uploadExtra["transfer_ms"] = p.TransferMs
			if transferSpeed := computeSpeedBps(release.SizeBytes, p.TransferMs); transferSpeed > 0 {
				uploadExtra["transfer_speed_bps"] = transferSpeed
			}
		}
		_ = db.Create(&store.Event{
			Type: "upload", ProductID: p.ProductID, AppID: p.LegacyAppID, VariantID: p.VariantID,
			ReleaseID: release.ID, Status: "ok", DurationMs: durMs, IP: ip, UA: ua, Extra: encodeExtraJSON(uploadExtra),
		}).Error
	}
	if dc != nil {
		dc.writeMu.Unlock()
	}
	if txErr != nil {
		return txErr
	}
	// Run icon normalization and S3/disk upload after releasing dc.writeMu so
	// slow network I/O never blocks concurrent DB writers.
	if len(iconData) > 0 {
		_, _, _, _, _ = writeProductIcon(db, p.ProductID, p.LegacyAppID, p.VariantID, false, iconData)
	}
	var product store.Product
	if err := db.Select("retain_releases").Where("id = ?", p.ProductID).First(&product).Error; err != nil {
		log.Printf("[upload] WARN: retention skipped: %v", err)
	} else if err := pruneVariantReleases(db, p.VariantID, release.ID, product.RetainReleases); err != nil {
		log.Printf("[upload] WARN: retention failed for variant %s: %v", p.VariantID, err)
	}
	return nil
}

func uploadResponse(c *gin.Context, db *gorm.DB, cfg *config.Config, p uploadParams, release store.Release) gin.H {
	domains := resolvePublicDomains(c, db, cfg)
	key := coalesceFirstNonEmpty(p.ProductSlug, p.ProductID)
	manifestURL := domains.Primary + "/ios/" + release.ID + "/manifest.plist"
	return gin.H{
		"app":     gin.H{"id": p.LegacyAppID, "name": p.ProductName, "platform": p.Platform, "bundle_id": p.Identifier, "product_id": p.ProductID, "variant_id": p.VariantID},
		"release": gin.H{"id": release.ID, "version": release.Version, "build": release.Build, "created_at": release.CreatedAt, "notarized": release.Notarized, "sparkle_ed_signature": release.SparkleEdSignature, "lan_only": release.LANOnly},
		"urls": gin.H{
			"page": domains.Primary + "/products/" + key, "release_page": fmt.Sprintf("%s/products/%s?r=%s&variant=%s", domains.Primary, key, release.ID, p.VariantID),
			"download": domains.DownloadBase + "/d/" + release.ID, "ios_manifest": manifestURL,
			"ios_install": "itms-services://?action=download-manifest&url=" + url.QueryEscape(manifestURL),
		},
	}
}

func stageUploadFile(c *gin.Context, file *multipart.FileHeader, ext, savedPath, preHash string, preSize int64, destPath string) (string, int64, bool) {
	if savedPath != "" {
		if requiresZipMagic(ext) && !hasZipMagicFile(savedPath) {
			errJSON(c, http.StatusBadRequest, "BAD_FILE", "invalid archive")
			return "", 0, false
		}
		if os.Rename(savedPath, destPath) != nil {
			if err := copyFile(savedPath, destPath); err != nil {
				errJSON(c, http.StatusInternalServerError, "IO", err.Error())
				return "", 0, false
			}
			_ = os.Remove(savedPath)
		}
		return preHash, preSize, true
	}
	src, err := file.Open()
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_FILE", "failed to open uploaded file")
		return "", 0, false
	}
	defer src.Close()
	var reader io.Reader = src
	if requiresZipMagic(ext) {
		var magic [4]byte
		if n, _ := io.ReadFull(src, magic[:]); n < 4 || magic[0] != 'P' || magic[1] != 'K' {
			errJSON(c, http.StatusBadRequest, "BAD_FILE", "invalid archive")
			return "", 0, false
		}
		reader = io.MultiReader(bytes.NewReader(magic[:]), src)
	}
	dest, err := os.Create(destPath)
	if err != nil {
		errJSON(c, http.StatusInternalServerError, "IO", err.Error())
		return "", 0, false
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dest, h), reader)
	if closeErr := dest.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		errJSON(c, http.StatusInternalServerError, "IO", err.Error())
		return "", 0, false
	}
	return hex.EncodeToString(h.Sum(nil)), n, true
}

// extractUploadIcon returns the product icon to store:
//  1. An explicit icon_base64 sent with the upload always applies.
//  2. A manually uploaded custom icon (IconCustom) is preserved unless UpdateIcon is true.
//  3. On multi-platform products, once a variant owns the auto-extracted icon
//     (IconVariantID != ""), uploads to other variants preserve it unless UpdateIcon is true.
//  4. Uploads to an empty-icon product, a legacy unowned icon, or the owning variant
//     automatically extract and update the product icon from the new package.
func extractUploadIcon(ctx context.Context, p uploadParams, destPath, ext string) []byte {
	decode := func(iconB64 string) []byte {
		if i := strings.Index(iconB64, "base64,"); i >= 0 {
			iconB64 = iconB64[i+7:]
		}
		if data, err := base64.StdEncoding.DecodeString(iconB64); err == nil && isValidRasterIconHeader(data) {
			return data
		}
		return nil
	}
	if p.IconBase64 != "" {
		return decode(p.IconBase64)
	}
	if p.HasIcon && !p.UpdateIcon {
		if p.IconCustom {
			return nil
		}
		if p.IconVariantID != "" && p.IconVariantID != p.VariantID {
			return nil
		}
	}
	if p.ParsedIcon != "" {
		return decode(p.ParsedIcon)
	}
	if ext == ".dmg" || ext == ".exe" {
		return desktopPackageIcon(ctx, destPath, ext)
	}
	return nil
}

// extractReleasePackageIcon extracts a raster icon directly from a package file
// on disk (IPA, APK, DMG, or EXE).
func extractReleasePackageIcon(ctx context.Context, ext, filePath, origName string, size int64) []byte {
	ext = strings.ToLower(strings.TrimSpace(ext))
	switch ext {
	case ".ipa", ".apk":
		parsed, err := parsePackage(ext, filePath, origName, size)
		if err != nil {
			return nil
		}
		iconB64 := strFromMap(parsed, "icon_base64")
		if iconB64 == "" {
			return nil
		}
		if i := strings.Index(iconB64, "base64,"); i >= 0 {
			iconB64 = iconB64[i+7:]
		}
		if data, err := base64.StdEncoding.DecodeString(iconB64); err == nil && isValidRasterIconHeader(data) {
			return data
		}
		return nil
	case ".dmg", ".exe":
		return desktopPackageIcon(ctx, filePath, ext)
	default:
		return nil
	}
}

func hashReleaseFile(filename string) (string, int64, error) {
	f, err := os.Open(filename)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

type uploadTarget struct {
	Product     store.Product
	Variant     store.Variant
	LegacyAppID string
}

func loadUploadTarget(db *gorm.DB, variantID string) (uploadTarget, error) {
	var v store.Variant
	if err := db.Where("id = ?", variantID).First(&v).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return uploadTarget{}, fmt.Errorf("variant not found")
		}
		return uploadTarget{}, err
	}
	var p store.Product
	if err := db.Where("id = ?", v.ProductID).First(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return uploadTarget{}, fmt.Errorf("product not found")
		}
		return uploadTarget{}, err
	}
	t := uploadTarget{Product: p, Variant: v}
	if v.LegacyAppID != nil {
		t.LegacyAppID = *v.LegacyAppID
	}
	return t, nil
}

func detectFileExt(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, ext := range []string{".tar.gz", ".appimage", ".ipa", ".apk", ".dmg", ".pkg", ".exe", ".msi", ".deb", ".rpm", ".zip"} {
		if strings.HasSuffix(lower, ext) {
			return ext
		}
	}
	return strings.ToLower(filepath.Ext(lower))
}

var allowedPlatformExts = map[string]map[string]struct{}{
	"ios": {".ipa": {}}, "android": {".apk": {}}, "macos": {".dmg": {}, ".pkg": {}, ".zip": {}},
	"windows": {".exe": {}, ".msi": {}, ".zip": {}}, "linux": {".appimage": {}, ".deb": {}, ".rpm": {}, ".tar.gz": {}, ".zip": {}},
}

func isAllowedVariantFileExt(platform, ext string) bool {
	_, ok := allowedPlatformExts[strings.ToLower(platform)][strings.ToLower(ext)]
	return ok
}

func requiresZipMagic(ext string) bool {
	ext = strings.ToLower(ext)
	return ext == ".ipa" || ext == ".apk" || ext == ".zip"
}

var extContentTypes = map[string]string{
	".apk": "application/vnd.android.package-archive", ".dmg": "application/x-apple-diskimage",
	".exe": "application/vnd.microsoft.portable-executable", ".msi": "application/x-msi",
	".deb": "application/vnd.debian.binary-package", ".rpm": "application/x-rpm",
	".tar.gz": "application/gzip", ".zip": "application/zip",
}

func contentTypeForExt(ext string) string {
	if ct, ok := extContentTypes[strings.ToLower(ext)]; ok {
		return ct
	}
	return "application/octet-stream"
}

func coalesceFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseIPADeviceFamily(plistBytes []byte) string {
	if len(plistBytes) == 0 {
		return ""
	}
	var info struct {
		Family []int `plist:"UIDeviceFamily"`
	}
	if _, err := plist.Unmarshal(plistBytes, &info); err != nil {
		return ""
	}
	iphone, ipad := len(info.Family) == 0 || slices.Contains(info.Family, 1), slices.Contains(info.Family, 2)
	switch {
	case iphone && ipad:
		return "iphone,ipad"
	case ipad:
		return "ipad"
	case iphone:
		return "iphone"
	}
	return ""
}

// readIPAMetadata opens an IPA ZIP once to read both embedded.mobileprovision
// and UIDeviceFamily from Info.plist.
func readIPAMetadata(releaseID, ipaPath string) (*store.ProvisioningProfile, string) {
	zr, err := zip.OpenReader(ipaPath)
	if err != nil {
		return nil, ""
	}
	defer zr.Close()
	var provisionBytes, plistBytes []byte
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, "Payload/") || strings.Count(f.Name, "/") != 2 {
			continue
		}
		if provisionBytes == nil && strings.HasSuffix(f.Name, ".app/embedded.mobileprovision") {
			provisionBytes = readZipLimited(f, maxArchiveMemberBytes)
		} else if plistBytes == nil && strings.HasSuffix(f.Name, ".app/Info.plist") {
			plistBytes = readZipLimited(f, maxArchiveMemberBytes)
		}
		if provisionBytes != nil && plistBytes != nil {
			break
		}
	}
	return parseProvisioningProfileToStore(releaseID, provisionBytes), parseIPADeviceFamily(plistBytes)
}

func readProvisioningProfile(releaseID, ipaPath string) *store.ProvisioningProfile {
	return parseProvisioningProfileToStore(releaseID, readEmbeddedProfile(ipaPath))
}

// readEmbeddedProfile returns the app's embedded.mobileprovision, or nil.
func readEmbeddedProfile(ipaPath string) []byte {
	zr, err := zip.OpenReader(ipaPath)
	if err != nil {
		return nil
	}
	defer zr.Close()
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "Payload/") && strings.Count(f.Name, "/") == 2 && strings.HasSuffix(f.Name, ".app/embedded.mobileprovision") {
			return readZipLimited(f, maxArchiveMemberBytes)
		}
	}
	return nil
}

// readIPADeviceFamily reports which devices the app declares in UIDeviceFamily (1 = iPhone, 2 = iPad).
// Apple treats a missing key as iPhone only.
func readIPADeviceFamily(ipaPath string) string {
	zr, err := zip.OpenReader(ipaPath)
	if err != nil {
		return ""
	}
	defer zr.Close()
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "Payload/") && strings.Count(f.Name, "/") == 2 && strings.HasSuffix(f.Name, ".app/Info.plist") {
			var info struct {
				Family []int `plist:"UIDeviceFamily"`
			}
			if _, err := plist.Unmarshal(readZipLimited(f, maxArchiveMemberBytes), &info); err != nil {
				return ""
			}
			iphone, ipad := len(info.Family) == 0 || slices.Contains(info.Family, 1), slices.Contains(info.Family, 2)
			switch {
			case iphone && ipad:
				return "iphone,ipad"
			case ipad:
				return "ipad"
			case iphone:
				return "iphone"
			}
			return ""
		}
	}
	return ""
}

func parseProvisioningProfileToStore(releaseID string, provisionData []byte) *store.ProvisioningProfile {
	p := parseMobileProvisionRaw(provisionData)
	if p == nil {
		return nil
	}
	sp := store.ProvisioningProfile{
		ID: "prof_" + randHexN(8), ReleaseID: releaseID, CreatedAt: time.Now(),
		UUID: p.UUID, Name: p.Name, AppIDName: p.AppIDName, AppIDPrefix: p.AppIDPrefix,
		TeamID: p.TeamID, TeamName: p.TeamName, BundleID: p.BundleID, Platform: p.Platform,
		ProfileType: p.ProfileType, ProvisionsAllDevices: p.ProvisionsAllDevices,
		CreationDate: p.CreationDate, ExpirationDate: p.ExpirationDate,
	}
	marshalField := func(v any) string {
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return ""
	}
	if p.Entitlements != nil {
		sp.Entitlements = marshalField(p.Entitlements)
	}
	if len(p.ProvisionedDevices) > 0 {
		sp.ProvisionedDevices = marshalField(p.ProvisionedDevices)
	}
	if len(p.Certificates) > 0 {
		sp.Certificates = marshalField(p.Certificates)
	}
	return &sp
}
