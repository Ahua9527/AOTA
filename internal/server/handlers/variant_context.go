package handlers

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/store"
)

type releaseVariantContext struct {
	Variant store.Variant
	Product store.Product
}

func okJSON(c *gin.Context, status int, data any) { c.JSON(status, gin.H{"ok": true, "data": data}) }
func errJSON(c *gin.Context, status int, code, msg string) {
	c.JSON(status, gin.H{"ok": false, "error": gin.H{"code": code, "message": msg}})
}

func loadReleaseVariantContext(db *gorm.DB, rel store.Release) (releaseVariantContext, error) {
	if rel.VariantID == "" {
		return releaseVariantContext{}, gorm.ErrRecordNotFound
	}
	return loadVariantProductContext(db, rel.VariantID)
}

func loadVariantProductContext(db *gorm.DB, variantID string) (releaseVariantContext, error) {
	var v store.Variant
	if err := db.Where("id = ?", variantID).First(&v).Error; err != nil {
		return releaseVariantContext{}, err
	}
	var p store.Product
	return releaseVariantContext{Variant: v, Product: p}, db.Where("id = ?", v.ProductID).First(&p).Error
}

func isMissingRecord(err error) bool { return errors.Is(err, gorm.ErrRecordNotFound) }

func randHexN(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// xmlEscapeText produces valid XML 1.0 character data, replacing illegal control chars.
func xmlEscapeText(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// safeCSVCell neutralizes spreadsheet formula injection on leading =, +, -, @, tab, CR.
func safeCSVCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '@', '\t', '\r':
		return "'" + s
	case '-':
		if len(s) == 1 || s[1] < '0' || s[1] > '9' {
			return "'" + s
		}
	}
	return s
}

type cachedIcon struct {
	data        []byte
	contentType string
	etag        string
}

type cachedManifest struct {
	status                                  int
	errMsg, relID, bundleID, version, title string
	productID, variantID, appID             string
	locked                                  bool // the product is not public: check access on every request
}

type cachedElig struct {
	found, storeOnly, allDevices bool
	expiresAt                    time.Time
	udids                        map[string]struct{}
}

const (
	cacheTTL        = 30 * time.Second
	cacheMaxEntries = 4096
)

type cacheDomain uint8

const (
	cacheDomainCatalog  cacheDomain = iota // prod:, latest:, app:, appcast:, mmeta:, mxml:, dlmeta:
	cacheDomainAdmin                       // aprod:
	cacheDomainSettings                    // settings, dom:
	cacheDomainIcons                       // icon:
	cacheDomainElig                        // elig:
	cacheDomainKeys                        // key:
	cacheDomainIssues                      // sync_failed_uploads:
	cacheDomainCount
)

const cacheDomainAllMask uint8 = (1 << cacheDomainCount) - 1

func domainBit(d cacheDomain) uint8 { return 1 << d }

func domainForKey(key string) cacheDomain {
	switch {
	case key == "settings" || strings.HasPrefix(key, "dom:"):
		return cacheDomainSettings
	case strings.HasPrefix(key, "icon:"):
		return cacheDomainIcons
	case strings.HasPrefix(key, "elig:"):
		return cacheDomainElig
	case strings.HasPrefix(key, "key:"):
		return cacheDomainKeys
	case strings.HasPrefix(key, "aprod:"):
		return cacheDomainAdmin
	case strings.HasPrefix(key, "sync_failed_uploads:"):
		return cacheDomainIssues
	default:
		return cacheDomainCatalog
	}
}

// invalidationMaskForTable maps a GORM table write to only the cache domains
// whose cached values depend on that table. Writes to high-churn operational
// tables (events, UDID nonces, device sessions, resign jobs, webhooks,
// etc.) return 0 so they never flush public read caches. Empty or unknown table
// names fail safe by invalidating every domain.
func invalidationMaskForTable(table string) uint8 {
	table = strings.Trim(strings.ToLower(strings.TrimSpace(table)), "\"` ")
	switch table {
	case "events", "ud_id_nonces", "device_sessions", "ios_devices", "device_app_bindings",
		"upload_receipts", "resign_jobs",
		"object_cleanup_tasks", "object_cleanups", "product_webhooks", "admin_webhooks",
		"auth_tokens", "signing_policies", "signing_secrets":
		return 0
	case "upload_sessions", "detected_issues":
		return domainBit(cacheDomainIssues)
	case "system_settings":
		return domainBit(cacheDomainSettings)
	case "server_keys":
		return domainBit(cacheDomainKeys)
	case "access_tokens", "access_token_products":
		return domainBit(cacheDomainAdmin)
	case "products":
		return domainBit(cacheDomainCatalog) | domainBit(cacheDomainAdmin) | domainBit(cacheDomainIcons) | domainBit(cacheDomainElig)
	case "variants", "releases":
		return domainBit(cacheDomainCatalog) | domainBit(cacheDomainAdmin) | domainBit(cacheDomainElig)
	case "provisioning_profiles":
		return domainBit(cacheDomainCatalog) | domainBit(cacheDomainElig)
	case "apps":
		return domainBit(cacheDomainCatalog) | domainBit(cacheDomainIcons)
	case "share_links":
		return domainBit(cacheDomainCatalog)
	default:
		return cacheDomainAllMask
	}
}

type cacheEntry struct {
	val       any
	expiresAt time.Time // zero means no TTL expiry while cache is enabled (immutable server keys)
}

type cacheDomainBucket struct {
	entries map[string]cacheEntry
	gen     uint64
}

// dbReadCache memoizes read-mostly lookups for one database, partitioned into
// independent invalidation domains with per-entry TTLs and singleflight
// cold-miss coalescing. GORM creates, updates, and deletes invalidate only the
// affected domains via invalidationMaskForTable. Per-entry TTLs bound staleness
// for writes that skip GORM callbacks (the download counter) without a shared
// cache-wide expiration cliff, and the entry cap bounds memory per domain.
type dbReadCache struct {
	mu           sync.RWMutex
	writeMu      sync.Mutex
	domains      [cacheDomainCount]cacheDomainBucket
	telemetryGen uint64
	ttl          time.Duration
	sf           singleflight.Group
}

var dbCaches sync.Map // *sql.DB -> *dbReadCache

func cacheFor(db *gorm.DB) *dbReadCache {
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil
	}
	if v, ok := dbCaches.Load(sqlDB); ok {
		return v.(*dbReadCache)
	}
	c := &dbReadCache{ttl: cacheTTL}
	actual, loaded := dbCaches.LoadOrStore(sqlDB, c)
	if !loaded {
		inv := func(tx *gorm.DB) {
			table := ""
			if tx != nil && tx.Statement != nil {
				table = tx.Statement.Table
				if table == "" && tx.Statement.Schema != nil {
					table = tx.Statement.Schema.Table
				}
			}
			c.invalidateForTable(table)
		}
		_ = db.Callback().Create().After("gorm:create").Register("aota:cache_inv_create", inv)
		_ = db.Callback().Update().After("gorm:update").Register("aota:cache_inv_update", inv)
		_ = db.Callback().Delete().After("gorm:delete").Register("aota:cache_inv_delete", inv)
	}
	return actual.(*dbReadCache)
}

// ConfigureDBReadCache sets the read-cache TTL for db. A TTL <= 0 disables
// caching entirely so stateless serverless instances never serve stale rows.
func ConfigureDBReadCache(db *gorm.DB, ttl time.Duration) {
	dc := cacheFor(db)
	if dc == nil {
		return
	}
	dc.mu.Lock()
	oldTTL := dc.ttl
	dc.ttl = ttl
	if ttl <= 0 || ttl != oldTTL {
		for i := range dc.domains {
			dc.domains[i].entries = nil
			dc.domains[i].gen++
		}
		dc.telemetryGen++
	}
	dc.mu.Unlock()
}

func (c *dbReadCache) enabled() bool {
	c.mu.RLock()
	ok := c.ttl > 0
	c.mu.RUnlock()
	return ok
}

func (c *dbReadCache) invalidate() {
	c.mu.Lock()
	for d := cacheDomain(0); d < cacheDomainCount; d++ {
		c.domains[d].entries = nil
		c.domains[d].gen++
	}
	c.telemetryGen++
	c.mu.Unlock()
}

func (c *dbReadCache) invalidateForTable(table string) {
	norm := strings.Trim(strings.ToLower(strings.TrimSpace(table)), "\"` ")
	mask := invalidationMaskForTable(norm)
	bumpTelemetry := norm != "events"
	if mask == 0 && !bumpTelemetry {
		return
	}
	c.mu.Lock()
	if mask != 0 {
		for d := cacheDomain(0); d < cacheDomainCount; d++ {
			if mask&domainBit(d) != 0 {
				c.domains[d].entries = nil
				c.domains[d].gen++
			}
		}
	}
	if bumpTelemetry {
		c.telemetryGen++
	}
	c.mu.Unlock()
}

func (c *dbReadCache) invalidateMask(mask uint8) {
	c.mu.Lock()
	for d := cacheDomain(0); d < cacheDomainCount; d++ {
		if mask&domainBit(d) != 0 {
			c.domains[d].entries = nil
			c.domains[d].gen++
		}
	}
	c.mu.Unlock()
}

// cacheGet returns the cached value and its domain generation. On a miss, read
// the database after this call and pass the generation to cachePut.
func cacheGet[V any](db *gorm.DB, key string) (V, uint64, bool) {
	var zero V
	dc := cacheFor(db)
	if dc == nil {
		return zero, 0, false
	}
	dom := domainForKey(key)
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	b := &dc.domains[dom]
	if dc.ttl <= 0 {
		return zero, b.gen, false
	}
	entry, exists := b.entries[key]
	if !exists {
		return zero, b.gen, false
	}
	if !entry.expiresAt.IsZero() && !time.Now().Before(entry.expiresAt) {
		return zero, b.gen, false
	}
	typed, ok := entry.val.(V)
	return typed, b.gen, ok
}

// cachePut stores val only if its domain was not invalidated since cacheGet
// returned gen, so a read that raced with a write never caches pre-write state.
func cachePut[V any](db *gorm.DB, key string, gen uint64, val V) {
	dc := cacheFor(db)
	if dc == nil {
		return
	}
	dom := domainForKey(key)
	dc.mu.Lock()
	defer dc.mu.Unlock()
	b := &dc.domains[dom]
	if dc.ttl <= 0 || b.gen != gen {
		return
	}
	now := time.Now()
	if b.entries == nil {
		b.entries = make(map[string]cacheEntry)
	} else if _, exists := b.entries[key]; !exists && len(b.entries) >= cacheMaxEntries {
		for k, e := range b.entries {
			if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
				delete(b.entries, k)
			}
		}
		if len(b.entries) >= cacheMaxEntries {
			b.entries = make(map[string]cacheEntry)
		}
	}
	var exp time.Time
	if dom != cacheDomainKeys {
		exp = now.Add(dc.ttl)
	}
	b.entries[key] = cacheEntry{val: val, expiresAt: exp}
}

func sfKey(gen uint64, key string) string {
	return strconv.FormatUint(gen, 36) + "\x00" + key
}

// cacheDo coalesces concurrent cold-cache loads for key at domain generation
// gen. Keying singleflight by (gen, key) guarantees a request arriving after a
// write invalidates the domain never joins a pre-write flight.
func cacheDo[V any](db *gorm.DB, key string, gen uint64, load func() (V, error)) (V, error) {
	dc := cacheFor(db)
	if dc == nil || !dc.enabled() {
		return load()
	}
	v, err, _ := dc.sf.Do(sfKey(gen, key), func() (any, error) {
		return load()
	})
	if err != nil {
		var zero V
		return zero, err
	}
	return v.(V), nil
}

type iconFlightResult struct {
	notFound bool
}

type iconMissingMarker struct{}

// SingleflightIcon coalesces concurrent cold-cache misses for icon endpoints
// so simultaneous requests share one DB/storage/resize load before serving
// from dbReadCache, while preserving per-request ETag/304 handling and ttl=0.
// Missing (404) icons are negatively cached in the icons domain (evicted on
// products/apps writes and disabled when ttl <= 0) so staggered 404 floods
// never hammer the database.
func SingleflightIcon(db *gorm.DB, keyPrefix, paramName string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param(paramName)
		if id == "" {
			next(c)
			return
		}
		key := keyPrefix + id
		_, gen, ok := cacheGet[cachedIcon](db, key)
		if ok {
			next(c)
			return
		}
		missKey := "icon:404:" + key
		if _, _, missing := cacheGet[iconMissingMarker](db, missKey); missing {
			c.Status(http.StatusNotFound)
			return
		}
		dc := cacheFor(db)
		if dc == nil || !dc.enabled() {
			next(c)
			return
		}
		ran := false
		val, _, _ := dc.sf.Do(sfKey(gen, key), func() (any, error) {
			if _, _, hit := cacheGet[cachedIcon](db, key); hit {
				return iconFlightResult{notFound: false}, nil
			}
			if _, _, missing := cacheGet[iconMissingMarker](db, missKey); missing {
				return iconFlightResult{notFound: true}, nil
			}
			ran = true
			next(c)
			notFound := c.Writer.Status() == http.StatusNotFound && c.Request.Context().Err() == nil
			if notFound {
				cachePut(db, missKey, gen, iconMissingMarker{})
			}
			return iconFlightResult{notFound: notFound}, nil
		})
		if ran {
			return
		}
		if res, ok := val.(iconFlightResult); ok && res.notFound {
			c.Status(http.StatusNotFound)
			return
		}
		next(c)
	}
}

// CachedSystemSettings returns the default SystemSettings row via dbReadCache.
func CachedSystemSettings(db *gorm.DB) (store.SystemSettings, bool) {
	return getCachedSettings(db)
}

func getCachedSettings(db *gorm.DB) (store.SystemSettings, bool) {
	s, gen, ok := cacheGet[store.SystemSettings](db, "settings")
	if ok {
		return s, true
	}
	type settingsLoad struct {
		s  store.SystemSettings
		ok bool
	}
	res, _ := cacheDo(db, "settings", gen, func() (settingsLoad, error) {
		if cached, _, hit := cacheGet[store.SystemSettings](db, "settings"); hit {
			return settingsLoad{s: cached, ok: true}, nil
		}
		var row store.SystemSettings
		if db.Where("id = ?", "default").Take(&row).Error != nil {
			return settingsLoad{}, nil
		}
		cachePut(db, "settings", gen, row)
		return settingsLoad{s: row, ok: true}, nil
	})
	return res.s, res.ok
}

func sha256ETag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func safeIconContentType(b []byte) string {
	ct := http.DetectContentType(b)
	if ct == "image/png" || ct == "image/jpeg" || ct == "image/gif" || ct == "image/webp" || (strings.HasPrefix(ct, "image/") && ct != "image/svg+xml") {
		return ct
	}
	return "image/png"
}
