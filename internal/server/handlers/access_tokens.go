package handlers

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

func init() {
	middleware.RegisterDBReadCacheTTLResolver(func(sqlDB *sql.DB) (time.Duration, bool) {
		v, ok := dbCaches.Load(sqlDB)
		if !ok {
			return 0, false
		}
		dc := v.(*dbReadCache)
		dc.mu.RLock()
		ttl := dc.ttl
		dc.mu.RUnlock()
		return ttl, true
	})
}

// RequireProductAccess resolves the product behind the :productID, :variantID,
// or :releaseID route parameter and answers 404 when a personal token has not
// been granted that product, so other products' existence is not revealed.
func RequireProductAccess(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal := middleware.PrincipalFrom(c)
		if principal.Admin {
			c.Next()
			return
		}
		productID, kind, err := routeProductID(db, c)
		if err != nil && !isMissingRecord(err) {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"ok": false, "error": gin.H{"code": "DB", "message": err.Error()}})
			return
		}
		if err != nil || !principal.CanAccessProduct(productID) {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"ok": false, "error": gin.H{"code": "NOT_FOUND", "message": kind + " not found"}})
			return
		}
		c.Next()
	}
}

func routeProductID(db *gorm.DB, c *gin.Context) (string, string, error) {
	if key := c.Param("productID"); key != "" {
		p, err := findAdminProduct(db, key)
		return p.ID, "product", err
	}
	if id := c.Param("variantID"); id != "" {
		var v store.Variant
		err := db.Select("id, product_id").Where("id = ?", id).First(&v).Error
		return v.ProductID, "variant", err
	}
	var row struct {
		ProductID sql.NullString `gorm:"column:product_id"`
	}
	res := db.Raw(
		"SELECT v.product_id FROM releases r JOIN variants v ON v.id = r.variant_id WHERE r.id = ? LIMIT 1",
		c.Param("releaseID"),
	).Scan(&row)
	if res.Error != nil {
		return "", "release", res.Error
	}
	if res.RowsAffected == 0 {
		return "", "release", gorm.ErrRecordNotFound
	}
	return row.ProductID.String, "release", nil
}

type accessTokenInput struct {
	Name       *string   `json:"name"`
	ProductIDs *[]string `json:"product_ids"`
}

func accessTokenPayload(t store.AccessToken, products []store.Product) gin.H {
	ids := make([]string, 0, len(products))
	items := make([]gin.H, 0, len(products))
	for _, p := range products {
		ids = append(ids, p.ID)
		items = append(items, gin.H{"id": p.ID, "slug": p.Slug, "name": p.Name})
	}
	return gin.H{
		"id": t.ID, "name": t.Name, "token_prefix": t.TokenPrefix, "product_ids": ids, "products": items,
		"copyable": len(t.TokenCiphertext) > 0, "created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
	}
}

// accessTokenScope binds a stored token ciphertext to its token ID.
const accessTokenScope = "access-token"

// setTokenSecret sets the hash and prefix for secret and, when key is set,
// its encrypted copy. Without a key the token can only be copied once.
func setTokenSecret(t *store.AccessToken, key []byte, secret string) error {
	t.TokenHash, t.TokenPrefix, t.TokenCiphertext = middleware.HashToken(secret), secret[:12], nil
	if len(key) == 0 {
		return nil
	}
	sealed, err := sealSigningSecret(key, accessTokenScope, t.ID, []byte(secret))
	t.TokenCiphertext = sealed
	return err
}

const (
	tokenProductResolveBatch = 40 // 40 * 2 (id IN + slug IN) = 80 params, safe under D1's 100-param limit.
	tokenProductInsertBatch  = 40 // 40 * 2 (token_id, product_id) = 80 params, safe under D1's 100-param limit.
)

func tokenProducts(db *gorm.DB, tokenIDs []string) (map[string][]store.Product, error) {
	out := make(map[string][]store.Product, len(tokenIDs))
	if len(tokenIDs) == 0 {
		return out, nil
	}
	type row struct {
		TokenID string
		store.Product
	}
	for _, chunk := range chunkStrings(tokenIDs, sqlInChunkSize) {
		var rows []row
		if err := db.Table("access_token_products").
			Select("access_token_products.token_id, products.*").
			Joins("INNER JOIN products ON products.id = access_token_products.product_id").
			Where("access_token_products.token_id IN ?", chunk).Order("products.name asc").Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.TokenID] = append(out[r.TokenID], r.Product)
		}
	}
	return out, nil
}

// resolveTokenProducts maps product IDs or slugs to products, rejecting unknown keys.
func resolveTokenProducts(db *gorm.DB, keys []string) ([]store.Product, error) {
	if len(keys) == 0 {
		return []store.Product{}, nil
	}
	uniqueKeys := make([]string, 0, len(keys))
	seenKeys := make(map[string]struct{}, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if _, exists := seenKeys[k]; exists {
			continue
		}
		seenKeys[k] = struct{}{}
		uniqueKeys = append(uniqueKeys, k)
	}

	byID := make(map[string]store.Product, len(uniqueKeys))
	bySlug := make(map[string]store.Product, len(uniqueKeys))
	for _, chunk := range chunkStrings(uniqueKeys, tokenProductResolveBatch) {
		var batch []store.Product
		if err := db.Where("id IN ? OR slug IN ?", chunk, chunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, p := range batch {
			byID[p.ID] = p
			if p.Slug != "" {
				bySlug[p.Slug] = p
			}
		}
	}

	seen := make(map[string]bool, len(keys))
	products := make([]store.Product, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		p, ok := byID[k]
		if !ok {
			p, ok = bySlug[k]
		}
		if !ok {
			return nil, inputError("product not found: " + k)
		}
		if !seen[p.ID] {
			seen[p.ID] = true
			products = append(products, p)
		}
	}
	return products, nil
}

func validTokenName(input *string) (string, error) {
	if input == nil {
		return "", inputError("name is required")
	}
	name := strings.TrimSpace(*input)
	if name == "" || utf8.RuneCountInString(name) > 128 {
		return "", inputError("name must be 1 to 128 characters")
	}
	return name, nil
}

func insertTokenProducts(tx *gorm.DB, tokenID string, products []store.Product) error {
	if len(products) == 0 {
		return nil
	}
	rows := make([]store.AccessTokenProduct, len(products))
	for i, p := range products {
		rows[i] = store.AccessTokenProduct{TokenID: tokenID, ProductID: p.ID}
	}
	return tx.CreateInBatches(rows, tokenProductInsertBatch).Error
}

func replaceTokenProducts(tx *gorm.DB, tokenID string, products []store.Product) error {
	if err := tx.Where("token_id = ?", tokenID).Delete(&store.AccessTokenProduct{}).Error; err != nil {
		return err
	}
	return insertTokenProducts(tx, tokenID, products)
}

func AdminListAccessTokens(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var tokens []store.AccessToken
		if err := db.Order("created_at asc").Find(&tokens).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		ids := make([]string, len(tokens))
		for i, t := range tokens {
			ids[i] = t.ID
		}
		products, err := tokenProducts(db, ids)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		items := make([]gin.H, 0, len(tokens))
		for _, t := range tokens {
			items = append(items, accessTokenPayload(t, products[t.ID]))
		}
		okJSON(c, http.StatusOK, gin.H{"items": items})
	}
}

// AdminCreateAccessToken returns the plaintext token; AdminGetAccessTokenSecret
// returns it again later when AOTA_SECRET_KEY is set.
func AdminCreateAccessToken(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input accessTokenInput
		if err := c.ShouldBindJSON(&input); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid token payload")
			return
		}
		name, err := validTokenName(input.Name)
		if err != nil {
			writeInputOrDBError(c, err)
			return
		}
		var keys []string
		if input.ProductIDs != nil {
			keys = *input.ProductIDs
		}
		products, err := resolveTokenProducts(db, keys)
		if err != nil {
			writeInputOrDBError(c, err)
			return
		}
		secret := middleware.PersonalTokenPrefix + randHexN(24)
		t := store.AccessToken{ID: "tok_" + randHexN(8), Name: name}
		if err := setTokenSecret(&t, cfg.Server.SecretKey, secret); err != nil {
			errJSON(c, http.StatusInternalServerError, "INTERNAL", "could not store the token")
			return
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&t).Error; err != nil {
				return err
			}
			return insertTokenProducts(tx, t.ID, products)
		})
		middleware.InvalidateAuthCache(db)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		item := accessTokenPayload(t, products)
		item["token"] = secret
		okJSON(c, http.StatusCreated, gin.H{"token": item})
	}
}

// AdminUpdateAccessToken renames a token and/or replaces its product grants.
func AdminUpdateAccessToken(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input accessTokenInput
		if err := c.ShouldBindJSON(&input); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid token payload")
			return
		}
		var t store.AccessToken
		if err := db.Where("id = ?", c.Param("tokenID")).First(&t).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "token not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			}
			return
		}
		var products []store.Product
		if input.ProductIDs != nil {
			var err error
			if products, err = resolveTokenProducts(db, *input.ProductIDs); err != nil {
				writeInputOrDBError(c, err)
				return
			}
		}
		if input.Name != nil {
			name, err := validTokenName(input.Name)
			if err != nil {
				writeInputOrDBError(c, err)
				return
			}
			t.Name = name
		}
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&t).Update("name", t.Name).Error; err != nil {
				return err
			}
			if input.ProductIDs == nil {
				return nil
			}
			return replaceTokenProducts(tx, t.ID, products)
		})
		middleware.InvalidateAuthCache(db)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		granted, err := tokenProducts(db, []string{t.ID})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"token": accessTokenPayload(t, granted[t.ID])})
	}
}

// AdminRotateAccessToken replaces a token's secret and returns the new
// plaintext. The old secret stops working at once; the token ID, name, and
// product grants stay.
func AdminRotateAccessToken(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var t store.AccessToken
		if err := db.Where("id = ?", c.Param("tokenID")).First(&t).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "token not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			}
			return
		}
		secret := middleware.PersonalTokenPrefix + randHexN(24)
		if err := setTokenSecret(&t, cfg.Server.SecretKey, secret); err != nil {
			errJSON(c, http.StatusInternalServerError, "INTERNAL", "could not store the token")
			return
		}
		err := db.Model(&t).Updates(map[string]any{"token_hash": t.TokenHash, "token_prefix": t.TokenPrefix, "token_ciphertext": t.TokenCiphertext}).Error
		middleware.InvalidateAuthCache(db)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		granted, err := tokenProducts(db, []string{t.ID})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		item := accessTokenPayload(t, granted[t.ID])
		item["token"] = secret
		okJSON(c, http.StatusOK, gin.H{"token": item})
	}
}

// AdminGetAccessTokenSecret returns a token's plaintext for an admin to copy.
// Tokens created or rotated without AOTA_SECRET_KEY were never stored.
func AdminGetAccessTokenSecret(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var t store.AccessToken
		if err := db.Where("id = ?", c.Param("tokenID")).First(&t).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "token not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			}
			return
		}
		if len(t.TokenCiphertext) == 0 {
			errJSON(c, http.StatusConflict, "TOKEN_NOT_STORED", "this token was not stored; rotate it to get one that can be copied again")
			return
		}
		secret, err := openSigningSecret(cfg.Server.SecretKey, store.SigningSecret{Scope: accessTokenScope, Name: t.ID, Ciphertext: t.TokenCiphertext})
		if errors.Is(err, errNoSecretKey) {
			errJSON(c, http.StatusConflict, "SECRET_KEY_MISSING", err.Error())
			return
		}
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "INTERNAL", "token could not be decrypted; check AOTA_SECRET_KEY")
			return
		}
		okJSON(c, http.StatusOK, gin.H{"token": string(secret)})
	}
}

// AdminDeleteAccessToken revokes a token immediately.
func AdminDeleteAccessToken(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var t store.AccessToken
		if err := db.Where("id = ?", c.Param("tokenID")).First(&t).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "token not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			}
			return
		}
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("token_id = ?", t.ID).Delete(&store.AccessTokenProduct{}).Error; err != nil {
				return err
			}
			return tx.Delete(&t).Error
		})
		middleware.InvalidateAuthCache(db)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}
