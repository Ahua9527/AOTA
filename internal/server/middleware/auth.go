package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
)

var (
	adminScopes  = []string{"upload", "admin"}
	memberScopes = []string{"upload", "member"}
)

const (
	defaultAuthCacheTTL        = 30 * time.Second
	defaultAuthCacheMaxEntries = 1024
)

type authCacheEntry struct {
	tokenID  string
	name     string
	products []string
	cachedAt time.Time
}

func (e authCacheEntry) toPrincipal() *Principal {
	products := make(map[string]bool, len(e.products))
	for _, id := range e.products {
		products[id] = true
	}
	return &Principal{
		TokenID:  e.tokenID,
		Name:     e.name,
		Products: products,
	}
}

type authDBCache struct {
	mu             sync.RWMutex
	entries        map[[32]byte]authCacheEntry
	gen            uint64
	hasTTLOverride bool
	ttlOverride    time.Duration
	maxEntries     int
	registerOnce   sync.Once
}

var (
	authCaches             sync.Map // *sql.DB -> *authDBCache
	dbReadCacheTTLResolver atomic.Pointer[func(*sql.DB) (time.Duration, bool)]
)

// RegisterDBReadCacheTTLResolver binds a callback that reads the DB read-cache
// TTL configured for a *sql.DB (e.g. via handlers.ConfigureDBReadCache). When
// that TTL is <= 0, the auth cache is disabled as well.
func RegisterDBReadCacheTTLResolver(fn func(*sql.DB) (time.Duration, bool)) {
	if fn == nil {
		dbReadCacheTTLResolver.Store(nil)
		return
	}
	f := fn
	dbReadCacheTTLResolver.Store(&f)
}

func shouldInvalidateAuthCache(tx *gorm.DB) bool {
	if tx == nil || tx.Statement == nil {
		return true
	}
	table := tx.Statement.Table
	if table == "" && tx.Statement.Schema != nil {
		table = tx.Statement.Schema.Table
	}
	table = strings.TrimSpace(table)
	if idx := strings.IndexAny(table, " \t"); idx >= 0 {
		table = table[:idx]
	}
	table = strings.Trim(table, "`\"[]")
	switch table {
	case "", "access_tokens", "access_token_products":
		return true
	default:
		return false
	}
}

func (c *authDBCache) ensureCallbacks(db *gorm.DB) {
	c.registerOnce.Do(func() {
		inv := func(tx *gorm.DB) {
			if shouldInvalidateAuthCache(tx) {
				c.invalidate()
			}
		}
		_ = db.Callback().Create().After("gorm:create").Register("aota:auth_cache_inv_create", inv)
		_ = db.Callback().Update().After("gorm:update").Register("aota:auth_cache_inv_update", inv)
		_ = db.Callback().Delete().After("gorm:delete").Register("aota:auth_cache_inv_delete", inv)
	})
}

func authCacheFor(db *gorm.DB) (*authDBCache, *sql.DB) {
	if db == nil {
		return nil, nil
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil, nil
	}
	if v, ok := authCaches.Load(sqlDB); ok {
		ac := v.(*authDBCache)
		ac.ensureCallbacks(db)
		return ac, sqlDB
	}
	c := &authDBCache{maxEntries: defaultAuthCacheMaxEntries}
	actual, _ := authCaches.LoadOrStore(sqlDB, c)
	ac := actual.(*authDBCache)
	ac.ensureCallbacks(db)
	return ac, sqlDB
}

// ConfigureAuthCache sets an explicit TTL override for db's personal-token auth
// cache. A TTL <= 0 disables caching and immediately clears existing entries.
func ConfigureAuthCache(db *gorm.DB, ttl time.Duration) {
	ac, _ := authCacheFor(db)
	if ac == nil {
		return
	}
	ac.mu.Lock()
	ac.hasTTLOverride = true
	ac.ttlOverride = ttl
	if ttl <= 0 {
		ac.entries = nil
		ac.gen++
	}
	ac.mu.Unlock()
}

// InvalidateAuthCache immediately clears cached personal tokens for db and
// advances the cache generation so in-flight reads cannot store pre-mutation state.
func InvalidateAuthCache(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return
	}
	if v, ok := authCaches.Load(sqlDB); ok {
		v.(*authDBCache).invalidate()
	}
}

func (c *authDBCache) invalidate() {
	c.mu.Lock()
	c.entries = nil
	c.gen++
	c.mu.Unlock()
}

func resolveBaseAuthCacheTTL(cfg *config.Config, sqlDB *sql.DB) time.Duration {
	ttl := defaultAuthCacheTTL
	if cfg != nil {
		cfgTTL := cfg.ReadCacheTTL()
		if cfgTTL <= 0 {
			return 0
		}
		if cfgTTL < ttl {
			ttl = cfgTTL
		}
	}
	if sqlDB != nil {
		if fn := dbReadCacheTTLResolver.Load(); fn != nil && *fn != nil {
			if dbTTL, ok := (*fn)(sqlDB); ok {
				if dbTTL <= 0 {
					return 0
				}
				if dbTTL < ttl {
					ttl = dbTTL
				}
			}
		}
	}
	return ttl
}

func (c *authDBCache) get(key [32]byte, ttl time.Duration) (*Principal, uint64, bool) {
	c.mu.RLock()
	if c.hasTTLOverride {
		if c.ttlOverride <= 0 {
			ttl = 0
		} else if c.ttlOverride < ttl {
			ttl = c.ttlOverride
		}
	}
	gen := c.gen
	if ttl <= 0 {
		hasEntries := len(c.entries) > 0
		c.mu.RUnlock()
		if hasEntries {
			c.invalidate()
		}
		return nil, gen, false
	}
	entry, ok := c.entries[key]
	if !ok || time.Since(entry.cachedAt) > ttl {
		c.mu.RUnlock()
		return nil, gen, false
	}
	c.mu.RUnlock()
	return entry.toPrincipal(), gen, true
}

func (c *authDBCache) put(key [32]byte, gen uint64, entry authCacheEntry, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasTTLOverride {
		if c.ttlOverride <= 0 {
			ttl = 0
		} else if c.ttlOverride < ttl {
			ttl = c.ttlOverride
		}
	}
	if ttl <= 0 || c.gen != gen {
		return
	}
	if c.entries == nil {
		c.entries = make(map[[32]byte]authCacheEntry)
	} else if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		now := entry.cachedAt
		for k, v := range c.entries {
			if now.Sub(v.cachedAt) > ttl {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			c.entries = make(map[[32]byte]authCacheEntry)
		}
	}
	c.entries[key] = entry
}

func matchAnyToken(list []string, token string) bool {
	if token == "" {
		return false
	}
	tb := []byte(token)
	matched := 0
	for _, t := range list {
		if t != "" && subtle.ConstantTimeCompare([]byte(t), tb) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

// RequireAdmin accepts only configured admin tokens in X-Auth-Token.
func RequireAdmin(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := c.GetHeader("X-Auth-Token")
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "missing token"}})
			return
		}
		if !matchAnyToken(cfg.Auth.AdminTokens, token) {
			msg := "invalid token"
			if strings.HasPrefix(token, PersonalTokenPrefix) {
				msg = "admin token required: personal tokens can only manage their assigned products"
			}
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"ok": false, "error": gin.H{"code": "FORBIDDEN", "message": msg}})
			return
		}
		c.Set("token_scope", "admin")
		c.Set("token_scopes", adminScopes)
		c.Next()
	}
}

// PersonalTokenPrefix marks personal access tokens stored in the database.
const PersonalTokenPrefix = "ffp_"

// Principal is an authenticated caller: a configured admin token (full access)
// or a personal access token that has full control of its assigned products.
type Principal struct {
	Admin         bool
	TokenID, Name string
	Products      map[string]bool
}

// CanAccessProduct reports whether the caller may read or change productID.
func (p *Principal) CanAccessProduct(productID string) bool {
	return p.Admin || p.Products[productID]
}

// Scope is "admin" or "member" (personal token).
func (p *Principal) Scope() string {
	if p.Admin {
		return "admin"
	}
	return "member"
}

func (p *Principal) Scopes() []string {
	if p.Admin {
		return adminScopes
	}
	return memberScopes
}

// HashToken returns the hex SHA-256 digest stored for personal tokens.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

type tokenGrantRow struct {
	ID        string         `gorm:"column:id"`
	Name      string         `gorm:"column:name"`
	ProductID sql.NullString `gorm:"column:product_id"`
}

// Authenticate resolves token to a Principal, or returns nil for unknown tokens.
func Authenticate(cfg *config.Config, db *gorm.DB, token string) (*Principal, error) {
	switch {
	case token == "":
		return nil, nil
	case cfg != nil && matchAnyToken(cfg.Auth.AdminTokens, token):
		return &Principal{Admin: true}, nil
	case !strings.HasPrefix(token, PersonalTokenPrefix):
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("database unavailable")
	}

	sum := sha256.Sum256([]byte(token))
	ac, sqlDB := authCacheFor(db)
	ttl := resolveBaseAuthCacheTTL(cfg, sqlDB)
	var gen uint64
	if ac != nil {
		if p, g, ok := ac.get(sum, ttl); ok {
			return p, nil
		} else {
			gen = g
		}
	}

	tokenHash := hex.EncodeToString(sum[:])
	var rows []tokenGrantRow
	if err := db.Raw(
		"SELECT t.id, t.name, p.product_id FROM access_tokens t LEFT JOIN access_token_products p ON p.token_id = t.id WHERE t.token_hash = ?",
		tokenHash,
	).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		// Never negatively cache failed/unknown tokens.
		return nil, nil
	}

	products := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ProductID.Valid && row.ProductID.String != "" {
			products = append(products, row.ProductID.String)
		}
	}
	entry := authCacheEntry{
		tokenID:  rows[0].ID,
		name:     rows[0].Name,
		products: products,
		cachedAt: time.Now(),
	}
	if ac != nil && ttl > 0 {
		ac.put(sum, gen, entry, ttl)
	}
	return entry.toPrincipal(), nil
}

const principalKey = "principal"

// RequirePrincipal accepts configured admin tokens and personal tokens.
// Handlers must still check product access with PrincipalFrom(c).CanAccessProduct.
func RequirePrincipal(cfg *config.Config, db *gorm.DB) gin.HandlerFunc {
	// Register GORM invalidation hooks eagerly during route setup before concurrent traffic.
	authCacheFor(db)
	return func(c *gin.Context) {
		token := c.GetHeader("X-Auth-Token")
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": gin.H{"code": "UNAUTHORIZED", "message": "missing token"}})
			return
		}
		p, err := Authenticate(cfg, db, token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"ok": false, "error": gin.H{"code": "DB", "message": "failed to verify token"}})
			return
		}
		if p == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"ok": false, "error": gin.H{"code": "FORBIDDEN", "message": "invalid token"}})
			return
		}
		c.Set(principalKey, p)
		c.Set("token_scope", p.Scope())
		c.Set("token_scopes", p.Scopes())
		c.Next()
	}
}

// PrincipalFrom returns the caller set by RequirePrincipal. Every other
// authenticated route is guarded by RequireAdmin, so a missing principal
// means full admin access.
func PrincipalFrom(c *gin.Context) *Principal {
	if v, ok := c.Get(principalKey); ok {
		return v.(*Principal)
	}
	return &Principal{Admin: true}
}
