package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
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
	if ok {
		if len(ci.data) == 0 {
			c.Status(http.StatusNotFound)
			return
		}
	} else {
		iconPath, found := resolve()
		if !found {
			cachePut(db, key, gen, cachedIcon{})
			c.Status(http.StatusNotFound)
			return
		}
		var b []byte
		var err error
		s3Key, isS3 := strings.CutPrefix(iconPath, "s3://")
		if isS3 {
			settings, hasSettings := getCachedSettings(db)
			if !hasSettings || settings.S3Endpoint == "" || settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" {
				cachePut(db, key, gen, cachedIcon{})
				c.Status(http.StatusNotFound)
				return
			}
			s3c := s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
			rc, dlErr := s3c.Download(ctx, s3Key)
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
			if !isS3 && (errors.Is(err, os.ErrNotExist) || (err == nil && len(b) == 0)) {
				cachePut(db, key, gen, cachedIcon{})
			}
			c.Status(http.StatusNotFound)
			return
		}
		// Downscale legacy oversized icons (e.g. 1024x1024) on cache fill so
		// existing products benefit immediately without re-uploading.
		if cfg, _, decErr := image.DecodeConfig(bytes.NewReader(b)); decErr == nil &&
			(cfg.Width > maxProductIconDim || cfg.Height > maxProductIconDim) {
			if shrunk, _, _, shrunkOK := normalizeRasterIconPNG(b); shrunkOK && len(shrunk) < len(b) {
				b = shrunk
				if !isS3 {
					writeBackNormalizedIcon(iconPath, shrunk)
				}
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

// writeBackNormalizedIcon atomically persists a downscaled local icon back to
// disk so subsequent cold reads or restarts avoid repeated 1024px resampling.
// Errors are intentionally ignored so read-only filesystems keep serving 200 OK.
func writeBackNormalizedIcon(iconPath string, data []byte) {
	fi, err := os.Lstat(iconPath)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(iconPath), ".icon-norm-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	_ = tmp.Chmod(0o644)
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, iconPath); err != nil {
		_ = os.Remove(tmpPath)
	}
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

// loadGrantKeyReadFirst returns the access-grant HMAC key using a read-only
// SELECT first so read hot paths avoid grantKey()'s unconditional ON CONFLICT
// INSERT, which otherwise bumps dbReadCache.gen and flushes cached entries.
func loadGrantKeyReadFirst(db *gorm.DB) ([]byte, error) {
	key, gen, ok := cacheGet[[]byte](db, "key:"+grantKeyName)
	if ok {
		return key, nil
	}
	var row store.ServerKey
	err := db.Where("name = ?", grantKeyName).First(&row).Error
	if err == nil && len(row.Value) > 0 {
		cachePut(db, "key:"+grantKeyName, gen, row.Value)
		return row.Value, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return grantKey(db)
}

// requireFileAccessReadFirst enforces productAccess using loadGrantKeyReadFirst
// so locked file downloads never trigger grantKey()'s unconditional INSERT.
func requireFileAccessReadFirst(c *gin.Context, db *gorm.DB, p store.Product) bool {
	if isPublicProduct(p) {
		return true
	}
	key, err := loadGrantKeyReadFirst(db)
	if err != nil {
		errJSON(c, http.StatusInternalServerError, "DB", "failed to check access")
		return false
	}
	now := time.Now()
	cookie, _ := c.Cookie(accessCookiePref + p.ID)
	for _, raw := range []string{cookie, c.Query("a")} {
		if raw == "" {
			continue
		}
		g, ok := parseGrant(key, raw, now)
		if !ok {
			continue
		}
		valid, vErr := validGrant(db, p, g, now)
		if vErr != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to check access")
			return false
		}
		if valid {
			return true
		}
	}
	c.Header("Cache-Control", "no-store")
	errJSON(c, http.StatusForbidden, "ACCESS_REQUIRED", "open the install page to get this file")
	return false
}

type cachedDownloadMeta struct {
	found      bool
	errMsg     string
	rel        store.Release
	ext        string
	filename   string
	product    store.Product
	hasProduct bool
}

func loadDownloadMeta(db *gorm.DB, releaseID string) cachedDownloadMeta {
	key := "dlmeta:" + releaseID
	dm, gen, ok := cacheGet[cachedDownloadMeta](db, key)
	if ok {
		return dm
	}

	var row struct {
		ID         string `gorm:"column:id"`
		AppID      string `gorm:"column:app_id"`
		VariantID  string `gorm:"column:variant_id"`
		Version    string `gorm:"column:version"`
		Build      int64  `gorm:"column:build"`
		SHA256     string `gorm:"column:sha256"`
		Storage    string `gorm:"column:storage_path"`
		FileExt    string `gorm:"column:file_ext"`
		LANOnly    bool   `gorm:"column:lan_only"`
		VID        string `gorm:"column:v_id"`
		VPlatform  string `gorm:"column:v_platform"`
		VArch      string `gorm:"column:v_arch"`
		VPublished bool   `gorm:"column:v_published"`
		PID        string `gorm:"column:p_id"`
		PName      string `gorm:"column:p_name"`
		PSlug      string `gorm:"column:p_slug"`
		PPublished bool   `gorm:"column:p_published"`
		PAccess    string `gorm:"column:p_access_mode"`
		PAccessVer int64  `gorm:"column:p_access_version"`
	}
	err := db.Table("releases").
		Select(`releases.id, releases.app_id, releases.variant_id, releases.version, releases.build,
			releases.sha256, releases.storage_path, releases.file_ext, releases.lan_only,
			COALESCE(variants.id, '') AS v_id, COALESCE(variants.platform, '') AS v_platform,
			COALESCE(variants.arch, '') AS v_arch, COALESCE(variants.published, FALSE) AS v_published,
			COALESCE(products.id, '') AS p_id, COALESCE(products.name, '') AS p_name,
			COALESCE(products.slug, '') AS p_slug, COALESCE(products.published, FALSE) AS p_published,
			COALESCE(products.access_mode, '') AS p_access_mode, COALESCE(products.access_version, 0) AS p_access_version`).
		Joins("LEFT JOIN variants ON variants.id = releases.variant_id").
		Joins("LEFT JOIN products ON products.id = variants.product_id").
		Where("releases.id = ?", releaseID).
		Take(&row).Error
	if err != nil {
		dm := cachedDownloadMeta{errMsg: "release not found"}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			cachePut(db, key, gen, dm)
		}
		return dm
	}

	rel := store.Release{
		ID:          row.ID,
		AppID:       row.AppID,
		VariantID:   row.VariantID,
		Version:     row.Version,
		Build:       row.Build,
		SHA256:      row.SHA256,
		StoragePath: row.Storage,
		FileExt:     row.FileExt,
		LANOnly:     row.LANOnly,
	}
	ext := coalesceFirstNonEmpty(rel.FileExt, detectFileExt(rel.StoragePath))
	if row.VID != "" && row.PID != "" {
		if !row.PPublished || !row.VPublished {
			dm := cachedDownloadMeta{errMsg: "variant not published"}
			cachePut(db, key, gen, dm)
			return dm
		}
		p := store.Product{
			ID:            row.PID,
			Name:          row.PName,
			Slug:          row.PSlug,
			Published:     true,
			AccessMode:    row.PAccess,
			AccessVersion: row.PAccessVer,
		}
		v := store.Variant{
			ID:        row.VID,
			Platform:  row.VPlatform,
			Arch:      row.VArch,
			Published: true,
		}
		dm := cachedDownloadMeta{
			found:      true,
			rel:        rel,
			ext:        ext,
			filename:   downloadFilename(p, v, rel, ext),
			product:    p,
			hasProduct: true,
		}
		cachePut(db, key, gen, dm)
		return dm
	}
	if rel.AppID != "" {
		var app store.App
		if db.Where("id = ?", rel.AppID).First(&app).Error != nil || !app.Published || legacyAppLocked(db, app.ID) {
			return cachedDownloadMeta{errMsg: "app not published"}
		}
		dm := cachedDownloadMeta{
			found:    true,
			rel:      rel,
			ext:      ext,
			filename: rel.StoragePath,
		}
		cachePut(db, key, gen, dm)
		return dm
	}
	dm = cachedDownloadMeta{errMsg: "variant not found"}
	cachePut(db, key, gen, dm)
	return dm
}

var defaultPrivateS3ClientPtr = reflect.ValueOf(privateS3Client).Pointer()

func isDefaultPrivateS3Client() bool {
	return reflect.ValueOf(privateS3Client).Pointer() == defaultPrivateS3ClientPtr
}

// hasPrivateS3Config validates private S3 configuration purely from settings
// without allocating an AWS SDK v2 client.
func hasPrivateS3Config(settings store.SystemSettings) bool {
	if settings.S3Endpoint == "" || settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" {
		return false
	}
	u, err := url.Parse(settings.S3Endpoint)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func downloadAvailableSources(cfg *config.Config, settings store.SystemSettings, rel store.Release) []string {
	if strings.HasPrefix(rel.StoragePath, "s3://") {
		if cfg != nil && cfg.Server.PrivateS3 {
			hasLAN := cfg.Server.LANCache.Origin != "" && lancache.ValidDigest(rel.SHA256)
			if rel.LANOnly {
				if hasLAN {
					return []string{"lan_cache"}
				}
				return []string{}
			}
			out := make([]string, 0, 2)
			if hasLAN {
				out = append(out, "lan_cache")
			}
			s3Ready := false
			if isDefaultPrivateS3Client() {
				s3Ready = hasPrivateS3Config(settings)
			} else {
				_, err := privateS3Client(settings)
				s3Ready = err == nil
			}
			if s3Ready {
				out = append(out, "s3")
			}
			return out
		}
		if strings.TrimSpace(settings.S3PublicURL) != "" {
			return []string{"s3_public"}
		}
		return []string{}
	}
	return []string{"local"}
}

type downloadEventExtra struct {
	AvailableSources []string `json:"available_sources"`
	Channel          string   `json:"channel,omitempty"`
	SHA256           string   `json:"sha256,omitempty"`
	StorageState     string   `json:"storage_state"`
}

func encodeDownloadExtra(channel string, availSources []string, storageState, sha256Hex string) string {
	b, err := json.Marshal(downloadEventExtra{
		AvailableSources: availSources,
		Channel:          channel,
		SHA256:           sha256Hex,
		StorageState:     storageState,
	})
	if err != nil {
		return ""
	}
	return string(b)
}

type sigV4CachedKey struct {
	secretHash [32]byte
	region     string
	dateStamp  [8]byte
	key        [32]byte
}

var sigV4KeyCache atomic.Pointer[sigV4CachedKey]

func sha256String(s string) [32]byte {
	if len(s) <= 128 {
		var buf [128]byte
		n := copy(buf[:], s)
		return sha256.Sum256(buf[:n])
	}
	return sha256.Sum256([]byte(s))
}

func deriveSigV4Key(secretKey string, dateStamp [8]byte, region string) [32]byte {
	secretHash := sha256String(secretKey)
	if cached := sigV4KeyCache.Load(); cached != nil &&
		cached.dateStamp == dateStamp &&
		cached.region == region &&
		cached.secretHash == secretHash {
		return cached.key
	}
	var initKeyBuf [128]byte
	initKey := append(initKeyBuf[:0], "AWS4"...)
	initKey = append(initKey, secretKey...)
	kDate := hmacSHA256Bytes(initKey, dateStamp[:])
	kRegion := hmacSHA256String(kDate[:], region)
	kService := hmacSHA256String(kRegion[:], "s3")
	kSigning := hmacSHA256String(kService[:], "aws4_request")
	sigV4KeyCache.Store(&sigV4CachedKey{
		secretHash: secretHash,
		region:     region,
		dateStamp:  dateStamp,
		key:        kSigning,
	})
	return kSigning
}

func hmacSHA256Bytes(key, data []byte) [32]byte {
	var out [32]byte
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(data)
	m.Sum(out[:0])
	return out
}

func hmacSHA256String(key []byte, data string) [32]byte {
	var out [32]byte
	m := hmac.New(sha256.New, key)
	_, _ = io.WriteString(m, data)
	m.Sum(out[:0])
	return out
}

const upperHex = "0123456789ABCDEF"

func isAWSUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

func appendAWSEscaped(dst []byte, s string, escapeSlash bool) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isAWSUnreserved(c) || (!escapeSlash && c == '/') {
			dst = append(dst, c)
		} else {
			dst = append(dst, '%', upperHex[c>>4], upperHex[c&0x0f])
		}
	}
	return dst
}

func isValidS3RegionLabel(region string) bool {
	if region == "" || len(region) > 63 || region[0] == '-' || region[len(region)-1] == '-' {
		return false
	}
	for i := 0; i < len(region); i++ {
		c := region[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func sanitizeSigV4Host(scheme, hostport string) string {
	colon := strings.IndexByte(hostport, ':')
	if colon == -1 {
		return hostport
	}
	var port string
	if i := strings.Index(hostport, "]:"); i != -1 {
		port = hostport[i+2:]
	} else if strings.Contains(hostport, "]") {
		return hostport
	} else {
		port = hostport[colon+1:]
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		if i := strings.IndexByte(hostport, ']'); i != -1 {
			return strings.TrimPrefix(hostport[:i], "[")
		}
		return hostport[:colon]
	}
	return hostport
}

func formatAMZTimestamp(t time.Time) [16]byte {
	u := t.UTC()
	yr, mo, dy := u.Date()
	hr, mn, sc := u.Clock()
	var buf [16]byte
	buf[0] = byte('0' + yr/1000%10)
	buf[1] = byte('0' + yr/100%10)
	buf[2] = byte('0' + yr/10%10)
	buf[3] = byte('0' + yr%10)
	buf[4] = byte('0' + int(mo)/10)
	buf[5] = byte('0' + int(mo)%10)
	buf[6] = byte('0' + dy/10)
	buf[7] = byte('0' + dy%10)
	buf[8] = 'T'
	buf[9] = byte('0' + hr/10)
	buf[10] = byte('0' + hr%10)
	buf[11] = byte('0' + mn/10)
	buf[12] = byte('0' + mn%10)
	buf[13] = byte('0' + sc/10)
	buf[14] = byte('0' + sc%10)
	buf[15] = 'Z'
	return buf
}

// presignS3GetURL generates an AWS SigV4 presigned path-style S3 GetObject URL
// byte-for-byte compatible with s3client.Client.PresignDownload, without
// allocating an AWS SDK v2 client. Returns ("", false) for exotic endpoint,
// region, or bucket configurations so callers can fall back cleanly to the SDK.
func presignS3GetURL(settings store.SystemSettings, key, disposition string, ttl time.Duration, now time.Time) (string, bool) {
	if settings.S3Endpoint == "" || settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" || key == "" || ttl < 0 {
		return "", false
	}
	bucket := settings.S3Bucket
	if strings.HasPrefix(bucket, "arn:") || strings.HasSuffix(bucket, "--x-s3") {
		return "", false
	}
	for i := 0; i < len(bucket); i++ {
		if bucket[i] < 0x10 {
			return "", false
		}
	}
	region := strings.TrimSpace(os.Getenv("AOTA_S3_REGION"))
	if region == "" {
		region = "auto"
	}
	if region == "aws-global" || strings.Contains(region, "fips") || !isValidS3RegionLabel(region) {
		return "", false
	}
	u, err := url.Parse(settings.S3Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		u.Host == "" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" ||
		strings.Contains(u.Host, "%") {
		return "", false
	}
	basePath := u.Path
	for i := 0; i < len(basePath); i++ {
		c := basePath[i]
		if !(isAWSUnreserved(c) || c == '/') {
			return "", false
		}
	}
	if basePath == "" {
		basePath = "/"
	} else {
		if basePath[0] != '/' {
			basePath = "/" + basePath
		}
		if basePath[len(basePath)-1] != '/' {
			basePath += "/"
		}
	}

	var pathBuf [256]byte
	escapedPath := append(pathBuf[:0], basePath...)
	escapedPath = appendAWSEscaped(escapedPath, bucket, true)
	escapedPath = append(escapedPath, '/')
	escapedPath = appendAWSEscaped(escapedPath, key, false)

	tsBuf := formatAMZTimestamp(now)
	var dateStamp [8]byte
	copy(dateStamp[:], tsBuf[:8])
	expiresSec := int64(ttl / time.Second)

	var queryBuf [384]byte
	cq := append(queryBuf[:0], "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential="...)
	cq = appendAWSEscaped(cq, settings.S3AccessKey, true)
	cq = append(cq, "%2F"...)
	cq = append(cq, dateStamp[:]...)
	cq = append(cq, "%2F"...)
	cq = append(cq, region...)
	cq = append(cq, "%2Fs3%2Faws4_request&X-Amz-Date="...)
	cq = append(cq, tsBuf[:]...)
	cq = append(cq, "&X-Amz-Expires="...)
	cq = strconv.AppendInt(cq, expiresSec, 10)
	cq = append(cq, "&X-Amz-SignedHeaders=host"...)
	if disposition != "" {
		cq = append(cq, "&response-content-disposition="...)
		cq = appendAWSEscaped(cq, disposition, true)
	}
	cq = append(cq, "&x-id=GetObject"...)

	signHost := sanitizeSigV4Host(u.Scheme, u.Host)

	var crBuf [768]byte
	cr := append(crBuf[:0], "GET\n"...)
	cr = append(cr, escapedPath...)
	cr = append(cr, '\n')
	cr = append(cr, cq...)
	cr = append(cr, "\nhost:"...)
	cr = append(cr, signHost...)
	cr = append(cr, "\n\nhost\nUNSIGNED-PAYLOAD"...)
	crHash := sha256.Sum256(cr)

	var stsBuf [192]byte
	sts := append(stsBuf[:0], "AWS4-HMAC-SHA256\n"...)
	sts = append(sts, tsBuf[:]...)
	sts = append(sts, '\n')
	sts = append(sts, dateStamp[:]...)
	sts = append(sts, '/')
	sts = append(sts, region...)
	sts = append(sts, "/s3/aws4_request\n"...)
	var crHashHex [64]byte
	hex.Encode(crHashHex[:], crHash[:])
	sts = append(sts, crHashHex[:]...)

	signingKey := deriveSigV4Key(settings.S3SecretKey, dateStamp, region)
	var sigRaw [32]byte
	mac := hmac.New(sha256.New, signingKey[:])
	_, _ = mac.Write(sts)
	mac.Sum(sigRaw[:0])
	var sigHex [64]byte
	hex.Encode(sigHex[:], sigRaw[:])

	var out strings.Builder
	out.Grow(len(u.Scheme) + 3 + len(u.Host) + len(escapedPath) + 1 + len(cq) + len("&X-Amz-Signature=") + 64)
	out.WriteString(u.Scheme)
	out.WriteString("://")
	out.WriteString(u.Host)
	out.Write(escapedPath)
	out.WriteByte('?')
	out.Write(cq)
	out.WriteString("&X-Amz-Signature=")
	out.Write(sigHex[:])
	return out.String(), true
}

// s3PublicObjectURL joins an S3/R2/GCS public base URL (such as
// "https://storage.googleapis.com/<bucket>" or a custom CDN domain) with an
// object key, percent-encoding each path segment per RFC 3986 while preserving
// "/" delimiters.
func s3PublicObjectURL(publicBase, key string) string {
	base := strings.TrimRight(strings.TrimSpace(publicBase), "/")
	cleanKey := strings.TrimLeft(key, "/")
	escaped := appendAWSEscaped(make([]byte, 0, len(cleanKey)), cleanKey, false)
	return base + "/" + string(escaped)
}

func downloadPrivateS3Fast(c *gin.Context, cfg *config.Config, rel store.Release, settings store.SystemSettings, filename string, record func(channel string), recordFail func(code string)) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	cache := cfg.Server.LANCache
	route := c.Query("lan")
	name := filepath.Base(filename)
	eligible := cache.Origin != "" && lancache.ValidDigest(rel.SHA256)
	if eligible && lancache.ValidTicket(cache.Key, rel.SHA256, name, route, time.Now()) {
		record("lan")
		c.Redirect(http.StatusFound, lancache.FileURL(cache.Origin, rel.SHA256, name, route))
		return
	}
	if rel.LANOnly {
		recordFail("LAN_ONLY_UPLOADING")
		errJSON(c, http.StatusConflict, "UPLOADING", "this version is still uploading and can only be installed in the office for now")
		return
	}
	if isDefaultPrivateS3Client() {
		if !hasPrivateS3Config(settings) {
			log.Printf("[download] could not sign S3 download for release %s: private S3 requires an HTTPS endpoint, bucket and credentials", rel.ID)
			recordFail("S3_PRESIGN_FAILED")
			errJSON(c, http.StatusServiceUnavailable, "S3", "could not prepare S3 download")
			return
		}
		if address, ok := presignS3GetURL(settings, strings.TrimPrefix(rel.StoragePath, "s3://"), safeContentDisposition(filename), s3DownloadTTL, time.Now()); ok {
			record("s3")
			c.Redirect(http.StatusFound, address)
			return
		}
	}
	downloadPrivateS3(c, cfg, rel, settings, filename, record, recordFail)
}

func Download(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		meta := loadDownloadMeta(db, c.Param("releaseID"))
		if !meta.found {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", meta.errMsg)
			return
		}
		if meta.hasProduct {
			if !requireFileAccessReadFirst(c, db, meta.product) {
				return
			}
		}

		rel := meta.rel
		ext := meta.ext
		filename := meta.filename
		productID := ""
		if meta.hasProduct {
			productID = meta.product.ID
		}
		isS3 := strings.HasPrefix(rel.StoragePath, "s3://")

		// Handle ?lan=probe early before unnecessary device/session lookups,
		// telemetry setup, or S3 configuration checks.
		if cfg.Server.LANCache.Origin != "" && c.Query("lan") == "probe" {
			if !isS3 {
				c.Header("Cache-Control", "no-store")
				c.Status(http.StatusNoContent)
				return
			}
			if cfg.Server.PrivateS3 {
				c.Header("Cache-Control", "private, no-store")
				c.Header("Referrer-Policy", "no-referrer")
				cache := cfg.Server.LANCache
				if !lancache.ValidDigest(rel.SHA256) || !isOfficeClient(cache.OfficeNetworks, c.ClientIP()) {
					c.Status(http.StatusNoContent)
					return
				}
				name := filepath.Base(filename)
				ticket := lancache.Ticket(cache.Key, rel.SHA256, name, time.Now().Add(lanTicketTTL))
				okJSON(c, http.StatusOK, gin.H{
					"url": lancache.FileURL(cache.Origin, rel.SHA256, name, ticket), "ticket": ticket, "sha256": rel.SHA256,
				})
				return
			}
		}

		sid := sessionIDFromContext(c, "")
		devID := resolveBoundDeviceID(db, c)
		if devID == "" && sid != "" {
			devID = resolveDeviceIDBySession(db, sid)
		}
		settings, _ := getCachedSettings(db)
		availSources := downloadAvailableSources(cfg, settings, rel)
		storageState := releaseStorageState(cfg, rel)
		recordDownload := func(channel string) {
			extra := encodeDownloadExtra(channel, availSources, storageState, rel.SHA256)
			recordDownloadTelemetry(db, rel.ID, store.Event{
				Type: "download", ProductID: productID, AppID: rel.AppID, VariantID: rel.VariantID, ReleaseID: rel.ID,
				SessionID: sid, DeviceID: devID, Status: "ok", IP: c.ClientIP(), UA: c.Request.UserAgent(), Extra: extra,
			})
		}
		recordDownloadFailure := func(code string) {
			recordTelemetryEvent(db, store.Event{
				Type: "download.failed", ProductID: productID, AppID: rel.AppID, VariantID: rel.VariantID, ReleaseID: rel.ID,
				SessionID: sid, DeviceID: devID, Status: "failed", ErrorCode: code, IP: c.ClientIP(), UA: c.Request.UserAgent(),
				Extra: encodeDownloadExtra("", availSources, storageState, ""),
			})
		}
		if isS3 {
			if cfg.Server.PrivateS3 {
				downloadPrivateS3Fast(c, cfg, rel, settings, filename, recordDownload, recordDownloadFailure)
				return
			}
			if settings.S3PublicURL == "" {
				recordDownloadFailure("S3_URL_NOT_CONFIGURED")
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "S3 public URL not configured")
				return
			}
			recordDownload("s3_public")
			c.Redirect(http.StatusFound, s3PublicObjectURL(settings.S3PublicURL, strings.TrimPrefix(rel.StoragePath, "s3://")))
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
