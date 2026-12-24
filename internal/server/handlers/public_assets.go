package handlers

import (
	"bytes"
	"context"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

func Healthz(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		sqlDB, err := db.DB()
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		if err := sqlDB.Ping(); err != nil {
			errJSON(c, http.StatusServiceUnavailable, "DB_DOWN", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"status": "ok"})
	}
}

func WhoAmI() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := middleware.PrincipalFrom(c)
		data := gin.H{"scope": p.Scope(), "scopes": p.Scopes()}
		if p.TokenID != "" {
			ids := make([]string, 0, len(p.Products))
			for id := range p.Products {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			data["token_id"], data["name"], data["product_ids"] = p.TokenID, p.Name, ids
		}
		okJSON(c, http.StatusOK, data)
	}
}

func AppIcon(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("appID")
		serveCachedIcon(c, db, "icon:a:"+id, func() (string, bool) {
			var app store.App
			if db.Select("id, icon_path, published").Where("id = ?", id).First(&app).Error != nil || !app.Published {
				return "", false
			}
			return coalesceFirstNonEmpty(app.IconPath, filepath.ToSlash(filepath.Join("uploads", app.ID, "icon.png"))), true
		})
	}
}

func ProductIcon(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("productID")
		serveCachedIcon(c, db, "icon:p:"+id, func() (string, bool) {
			var p store.Product
			if db.Select("id, icon_path, published").Where("id = ?", id).First(&p).Error != nil || !p.Published {
				return "", false
			}
			return coalesceFirstNonEmpty(p.IconPath, filepath.ToSlash(filepath.Join("uploads", p.ID, "icon.png"))), true
		})
	}
}

func serveCachedIcon(c *gin.Context, db *gorm.DB, key string, resolve func() (string, bool)) {
	ci, gen, ok := cacheGet[cachedIcon](db, key)
	if !ok {
		iconPath, found := resolve()
		if !found {
			c.Status(http.StatusNotFound)
			return
		}
		var b []byte
		var err error
		if key, isS3 := strings.CutPrefix(iconPath, "s3://"); isS3 {
			settings, hasSettings := getCachedSettings(db)
			if !hasSettings || settings.S3Endpoint == "" || settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" {
				c.Status(http.StatusNotFound)
				return
			}
			s3c := s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
			rc, dlErr := s3c.Download(ctx, key)
			if dlErr == nil {
				b, err = io.ReadAll(io.LimitReader(rc, (5<<20)+1))
				_ = rc.Close()
			} else {
				err = dlErr
			}
			cancel()
		} else {
			b, err = os.ReadFile(iconPath)
		}
		if err != nil || len(b) == 0 || len(b) > 5<<20 {
			c.Status(http.StatusNotFound)
			return
		}
		// Downscale legacy oversized icons (e.g. 1024x1024) on cache fill so
		// existing products benefit immediately without re-uploading.
		if cfg, _, decErr := image.DecodeConfig(bytes.NewReader(b)); decErr == nil &&
			(cfg.Width > maxProductIconDim || cfg.Height > maxProductIconDim) {
			if shrunk, _, _, ok := normalizeRasterIconPNG(b); ok && len(shrunk) < len(b) {
				b = shrunk
			}
		}
		ci = cachedIcon{data: b, contentType: safeIconContentType(b), etag: sha256ETag(b)}
		cachePut(db, key, gen, ci)
	}
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "public, no-cache")
	c.Header("ETag", ci.etag)
	if c.GetHeader("If-None-Match") == ci.etag {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, ci.contentType, ci.data)
}

func safeContentDisposition(filename string) string {
	base := filepath.Base(filename)
	if base == "" || base == "." || base == "/" {
		base = "download"
	}
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": base}); v != "" {
		return v
	}
	return "attachment"
}

// downloadFilename names a download "<product>-<version>(<build>)-<platform>-<arch><ext>",
// e.g. iSlate-Canary-0.2.0(65)-macOS-arm64.dmg, whatever the uploaded file was called.
// A non-ASCII product name falls back to the slug: some in-app browsers ignore
// the RFC 5987 filename* that a non-ASCII name needs and save as "rel_xxx".
func downloadFilename(p store.Product, v store.Variant, r store.Release, ext string) string {
	name := filenamePart(p.Name)
	if strings.IndexFunc(name, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		name = ""
	}
	version := filenamePart(r.Version)
	if r.Build > 0 {
		version += "(" + strconv.FormatInt(r.Build, 10) + ")"
	}
	parts := []string{coalesceFirstNonEmpty(name, filenamePart(p.Slug)), version,
		coalesceFirstNonEmpty(platformNames[v.Platform], filenamePart(v.Platform)), filenamePart(v.Arch)}
	kept := parts[:0]
	for _, s := range parts {
		if s != "" {
			kept = append(kept, s)
		}
	}
	return strings.Join(kept, "-") + ext
}

// filenamePart keeps letters of any script, digits, '.', '_' and '-', and turns
// each run of anything else (spaces, slashes, quotes) into one '-'.
func filenamePart(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-')
	})
	return strings.Trim(strings.Join(words, "-"), ".-")
}

func Download(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var rel store.Release
		if db.Where("id = ?", c.Param("releaseID")).First(&rel).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found")
			return
		}
		ext := coalesceFirstNonEmpty(rel.FileExt, detectFileExt(rel.StoragePath))
		filename := rel.StoragePath
		productID := ""
		if ctx, err := loadReleaseVariantContext(db, rel); err == nil {
			if !ctx.Product.Published || !ctx.Variant.Published {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not published")
				return
			}
			if !requireFileAccess(c, db, ctx.Product) {
				return
			}
			productID = ctx.Product.ID
			filename = downloadFilename(ctx.Product, ctx.Variant, rel, ext)
		} else if rel.AppID != "" {
			var app store.App
			if db.Where("id = ?", rel.AppID).First(&app).Error != nil || !app.Published || legacyAppLocked(db, app.ID) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "app not published")
				return
			}
		} else {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found")
			return
		}

		sid := sessionIDFromContext(c, "")
		devID := resolveBoundDeviceID(db, c)
		if devID == "" && sid != "" {
			devID = resolveDeviceIDBySession(db, sid)
		}
		settings, _ := getCachedSettings(db)
		availSources := availableDownloadSources(cfg, settings, rel)
		storageState := releaseStorageState(cfg, rel)
		recordDownload := func(channel string) {
			extra := encodeExtraJSON(map[string]any{
				"channel":           channel,
				"available_sources": availSources,
				"storage_state":     storageState,
				"sha256":            rel.SHA256,
			})
			_ = db.Transaction(func(tx *gorm.DB) error {
				// Raw SQL on purpose: it skips the cache-invalidation callbacks, so a
				// download does not flush every cached page. Cached download counts
				// lag by at most cacheTTL.
				_ = tx.Exec("UPDATE releases SET download_count = download_count + 1 WHERE id = ?", rel.ID).Error
				return tx.Create(&store.Event{
					Type: "download", ProductID: productID, AppID: rel.AppID, VariantID: rel.VariantID, ReleaseID: rel.ID,
					SessionID: sid, DeviceID: devID, Status: "ok", IP: c.ClientIP(), UA: c.Request.UserAgent(), Extra: extra,
				}).Error
			})
		}
		recordDownloadFailure := func(code string) {
			recordTelemetryEvent(db, store.Event{
				Type: "download.failed", ProductID: productID, AppID: rel.AppID, VariantID: rel.VariantID, ReleaseID: rel.ID,
				SessionID: sid, DeviceID: devID, Status: "failed", ErrorCode: code, IP: c.ClientIP(), UA: c.Request.UserAgent(),
				Extra: encodeExtraJSON(map[string]any{
					"available_sources": availSources,
					"storage_state":     storageState,
				}),
			})
		}
		probe := cfg.Server.LANCache.Origin != "" && c.Query("lan") == "probe"
		if strings.HasPrefix(rel.StoragePath, "s3://") {
			if cfg.Server.PrivateS3 {
				downloadPrivateS3(c, cfg, rel, settings, filename, recordDownload, recordDownloadFailure)
				return
			}
			if settings.S3PublicURL == "" {
				recordDownloadFailure("S3_URL_NOT_CONFIGURED")
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "S3 public URL not configured")
				return
			}
			recordDownload("s3_public")
			c.Redirect(http.StatusFound, strings.TrimRight(settings.S3PublicURL, "/")+"/"+strings.TrimPrefix(rel.StoragePath, "s3://"))
			return
		}
		if probe {
			c.Header("Cache-Control", "no-store")
			c.Status(http.StatusNoContent)
			return
		}
		if _, err := os.Stat(rel.StoragePath); err != nil {
			recordDownloadFailure("FILE_MISSING")
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "file missing")
			return
		}
		c.Header("Content-Type", contentTypeForExt(ext))
		c.Header("Content-Disposition", safeContentDisposition(filename))
		c.Header("Cache-Control", "no-store, no-transform")
		recordDownload("local")
		c.File(rel.StoragePath)
	}
}
