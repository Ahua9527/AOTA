package handlers

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

var productWriteMu sync.Mutex

type adminVariantInput struct {
	Platform      string `json:"platform"`
	Identifier    string `json:"identifier"`
	DisplayName   string `json:"display_name"`
	Arch          string `json:"arch"`
	InstallerType string `json:"installer_type"`
	MinOS         string `json:"min_os"`
	Published     *bool  `json:"published"`
	SortOrder     *int   `json:"sort_order"`
}

type adminProductInput struct {
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	Description *string `json:"description"`
	Published   *bool   `json:"published"`
	AccessMode  *string `json:"access_mode"`
	Password    *string `json:"password"`
	// RetainReleases keeps the newest N releases per variant; 0 keeps all.
	RetainReleases *int `json:"retain_releases"`
}

func isValidPlatform(p string) bool {
	_, ok := allowedPlatformExts[strings.ToLower(strings.TrimSpace(p))]
	return ok
}

// createAdminProduct creates a product. A non-empty ownerTokenID grants that
// personal access token control of the new product in the same transaction.
func createAdminProduct(db *gorm.DB, input adminProductInput, published bool, ownerTokenID string) (store.Product, error) {
	productWriteMu.Lock()
	defer productWriteMu.Unlock()
	slug := coalesceFirstNonEmpty(adminSlugify(input.Slug), adminSlugify(input.Name), "product")
	desc := ""
	if input.Description != nil {
		desc = *input.Description
	}
	p := store.Product{ID: "prd_" + randHexN(8), Name: strings.TrimSpace(input.Name), Slug: slug, Description: desc, Published: published}
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		if p.Slug, err = nextAdminProductSlug(tx, slug); err != nil {
			return err
		}
		if err = tx.Select("*").Create(&p).Error; err != nil {
			return err
		}
		if ownerTokenID != "" {
			if err = tx.Create(&store.AccessTokenProduct{TokenID: ownerTokenID, ProductID: p.ID}).Error; err != nil {
				return err
			}
		}
		if p.Published != published {
			p.Published = published
			return tx.Model(&p).Update("published", published).Error
		}
		return nil
	})
	return p, err
}

func adminProductPayload(p store.Product) gin.H {
	return gin.H{
		"id": p.ID, "slug": p.Slug, "name": p.Name, "description": p.Description,
		"icon_url": productIconURL(p, ""), "icon_custom": p.IconCustom,
		"published": p.Published, "retain_releases": p.RetainReleases,
		"created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
		"access_mode": productAccessMode(p), "password_set": p.PasswordHash != "",
	}
}

func createAdminVariant(db *gorm.DB, p store.Product, input adminVariantInput, published bool) (store.Variant, error) {
	v := store.Variant{
		ID: "var_" + randHexN(8), ProductID: p.ID, Platform: strings.ToLower(strings.TrimSpace(input.Platform)),
		Identifier: input.Identifier, DisplayName: coalesceFirstNonEmpty(input.DisplayName, p.Name),
		Arch: input.Arch, InstallerType: input.InstallerType, MinOS: input.MinOS, Published: published,
	}
	if input.SortOrder != nil {
		v.SortOrder = *input.SortOrder
	}
	if err := db.Select("*").Create(&v).Error; err != nil {
		return store.Variant{}, err
	}
	if v.Published != published {
		if err := db.Model(&v).Update("published", published).Error; err != nil {
			return store.Variant{}, err
		}
		v.Published = published
	}
	return v, nil
}

func adminVariantPayload(v store.Variant) gin.H {
	return gin.H{
		"id": v.ID, "product_id": v.ProductID, "platform": v.Platform, "identifier": v.Identifier,
		"legacy_app_id": v.LegacyAppID, "display_name": v.DisplayName, "arch": v.Arch,
		"installer_type": v.InstallerType, "min_os": v.MinOS, "published": v.Published, "sort_order": v.SortOrder,
	}
}

func findAdminProduct(db *gorm.DB, idOrSlug string) (store.Product, error) {
	var p store.Product
	key := strings.TrimSpace(idOrSlug)
	return p, db.Where("id = ? OR slug = ?", key, key).First(&p).Error
}

// productScope limits queries to the products a personal token may access.
// Admin callers are not limited.
func productScope(q *gorm.DB, col string, p *middleware.Principal) *gorm.DB {
	if p.Admin {
		return q
	}
	ids := make([]string, 0, len(p.Products))
	for id := range p.Products {
		ids = append(ids, id)
	}
	return q.Where(col+" IN ?", ids)
}

const sqlInChunkSize = 80 // Keeps IN (...) clauses safely under Cloudflare D1's 100-parameter limit.

func chunkStrings(items []string, size int) [][]string {
	if len(items) == 0 {
		return nil
	}
	if size <= 0 || len(items) <= size {
		return [][]string{items}
	}
	chunks := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := min(start+size, len(items))
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

func isNewerReleaseOrder(build int64, createdAt time.Time, curBuild int64, curCreatedAt time.Time) bool {
	if build != curBuild {
		return build > curBuild
	}
	return createdAt.After(curCreatedAt)
}

type productListFilter struct {
	Query, Published string
	Limit, Offset    int
}

// listAdminProducts returns product summaries with variant counts, platforms,
// downloads, and the latest release, limited to what the principal may access.
func listAdminProducts(db *gorm.DB, principal *middleware.Principal, f productListFilter) ([]gin.H, int64, error) {
	q := productScope(db.Model(&store.Product{}), "id", principal)
	if f.Query != "" {
		like := "%" + f.Query + "%"
		q = q.Where("name LIKE ? OR slug LIKE ?", like, like)
	}
	if f.Published == "true" || f.Published == "false" {
		q = q.Where("published = ?", f.Published == "true")
	}
	var total int64
	var products []store.Product
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := q.Order("created_at desc").Limit(f.Limit).Offset(f.Offset).Find(&products).Error; err != nil {
		return nil, 0, err
	}

	productIDs := make([]string, len(products))
	for i, p := range products {
		productIDs[i] = p.ID
	}

	type variantSummaryRow struct {
		VariantID          string     `gorm:"column:variant_id"`
		ProductID          string     `gorm:"column:product_id"`
		Platform           string     `gorm:"column:platform"`
		Published          bool       `gorm:"column:published"`
		TotalDownloads     int64      `gorm:"column:total_downloads"`
		HasDeviceFamily    int        `gorm:"column:has_device_family"`
		LatestID           string     `gorm:"column:latest_id"`
		LatestVersion      string     `gorm:"column:latest_version"`
		LatestBuild        int64      `gorm:"column:latest_build"`
		LatestCreatedAt    *time.Time `gorm:"column:latest_created_at"`
		LatestDeviceFamily string     `gorm:"column:latest_device_family"`
	}
	type latestMeta struct {
		version   string
		build     int64
		createdAt time.Time
	}
	type familyMeta struct {
		family    string
		build     int64
		createdAt time.Time
	}

	variantCountByProd := make(map[string]int, len(products))
	platformsByProd := make(map[string][]string, len(products))
	seenPlatformByProd := make(map[string]map[string]bool, len(products))
	hasAnyMacOSByProd := make(map[string]bool, len(products))
	hasPubMacOSByProd := make(map[string]bool, len(products))
	downloadsByProd := make(map[string]int64, len(products))
	latestByProd := make(map[string]latestMeta, len(products))
	iosFamilyByProd := make(map[string]familyMeta, len(products)) // from the newest build that recorded it
	var fallbackFamilyVariantIDs []string

	const variantSummarySQL = `
		WITH target_variants AS (
			SELECT id, product_id, platform, published, sort_order, created_at,
			       (
			           SELECT r2.id
			           FROM releases r2
			           WHERE r2.variant_id = variants.id
			           ORDER BY r2.build DESC, r2.created_at DESC
			           LIMIT 1
			       ) AS latest_release_id
			FROM variants
			WHERE product_id IN ?
		),
		variant_stats AS (
			SELECT r.variant_id,
			       CAST(COALESCE(SUM(r.download_count), 0) AS BIGINT) AS total_downloads,
			       MAX(CASE WHEN r.device_family <> '' THEN 1 ELSE 0 END) AS has_device_family
			FROM target_variants tv
			JOIN releases r ON r.variant_id = tv.id
			GROUP BY r.variant_id
		)
		SELECT tv.id AS variant_id,
		       tv.product_id,
		       tv.platform,
		       tv.published,
		       COALESCE(vs.total_downloads, 0) AS total_downloads,
		       COALESCE(vs.has_device_family, 0) AS has_device_family,
		       COALESCE(r.id, '') AS latest_id,
		       COALESCE(r.version, '') AS latest_version,
		       COALESCE(r.build, 0) AS latest_build,
		       r.created_at AS latest_created_at,
		       COALESCE(r.device_family, '') AS latest_device_family
		FROM target_variants tv
		LEFT JOIN variant_stats vs ON vs.variant_id = tv.id
		LEFT JOIN releases r ON r.id = tv.latest_release_id
		ORDER BY tv.sort_order ASC, tv.created_at ASC`

	for _, chunk := range chunkStrings(productIDs, sqlInChunkSize) {
		var rows []variantSummaryRow
		if err := db.Raw(variantSummarySQL, chunk).Scan(&rows).Error; err != nil {
			return nil, 0, err
		}
		for _, row := range rows {
			pid := row.ProductID
			variantCountByProd[pid]++
			seen := seenPlatformByProd[pid]
			if seen == nil {
				seen = make(map[string]bool, 4)
				seenPlatformByProd[pid] = seen
			}
			if !seen[row.Platform] {
				seen[row.Platform] = true
				platformsByProd[pid] = append(platformsByProd[pid], row.Platform)
			}
			if strings.EqualFold(row.Platform, "macos") {
				hasAnyMacOSByProd[pid] = true
				if row.Published {
					hasPubMacOSByProd[pid] = true
				}
			}
			downloadsByProd[pid] += row.TotalDownloads
			if row.LatestID == "" {
				continue
			}
			var createdAt time.Time
			if row.LatestCreatedAt != nil {
				createdAt = *row.LatestCreatedAt
			}
			if cur, exists := latestByProd[pid]; !exists || isNewerReleaseOrder(row.LatestBuild, createdAt, cur.build, cur.createdAt) {
				latestByProd[pid] = latestMeta{version: row.LatestVersion, build: row.LatestBuild, createdAt: createdAt}
			}
			if row.LatestDeviceFamily != "" {
				if cur, exists := iosFamilyByProd[pid]; !exists || isNewerReleaseOrder(row.LatestBuild, createdAt, cur.build, cur.createdAt) {
					iosFamilyByProd[pid] = familyMeta{family: row.LatestDeviceFamily, build: row.LatestBuild, createdAt: createdAt}
				}
			} else if row.HasDeviceFamily != 0 {
				fallbackFamilyVariantIDs = append(fallbackFamilyVariantIDs, row.VariantID)
			}
		}
	}

	if len(fallbackFamilyVariantIDs) > 0 {
		type familyFallbackRow struct {
			ProductID    string     `gorm:"column:product_id"`
			Build        int64      `gorm:"column:build"`
			CreatedAt    *time.Time `gorm:"column:created_at"`
			DeviceFamily string     `gorm:"column:device_family"`
		}
		const familyFallbackSQL = `
			WITH latest_family AS (
				SELECT v.product_id,
				       (
				           SELECT r2.id
				           FROM releases r2
				           WHERE r2.variant_id = v.id AND r2.device_family <> ''
				           ORDER BY r2.build DESC, r2.created_at DESC
				           LIMIT 1
				       ) AS release_id
				FROM variants v
				WHERE v.id IN ?
			)
			SELECT lf.product_id,
			       r.build,
			       r.created_at,
			       r.device_family
			FROM latest_family lf
			JOIN releases r ON r.id = lf.release_id`
		for _, chunk := range chunkStrings(fallbackFamilyVariantIDs, sqlInChunkSize) {
			var rows []familyFallbackRow
			if err := db.Raw(familyFallbackSQL, chunk).Scan(&rows).Error; err != nil {
				return nil, 0, err
			}
			for _, row := range rows {
				if row.DeviceFamily == "" {
					continue
				}
				var createdAt time.Time
				if row.CreatedAt != nil {
					createdAt = *row.CreatedAt
				}
				if cur, exists := iosFamilyByProd[row.ProductID]; !exists || isNewerReleaseOrder(row.Build, createdAt, cur.build, cur.createdAt) {
					iosFamilyByProd[row.ProductID] = familyMeta{family: row.DeviceFamily, build: row.Build, createdAt: createdAt}
				}
			}
		}
	}

	items := make([]gin.H, 0, len(products))
	for _, p := range products {
		platforms := platformsByProd[p.ID]
		if platforms == nil {
			platforms = make([]string, 0)
		}
		item := adminProductPayload(p)
		item["variant_count"], item["platforms"], item["downloads"] = variantCountByProd[p.ID], platforms, downloadsByProd[p.ID]
		item["ios_device_family"] = iosFamilyByProd[p.ID].family
		item["sparkle_feed"] = buildSparkleFeedStatus(p, hasAnyMacOSByProd[p.ID], hasPubMacOSByProd[p.ID], "")
		if lat, ok := latestByProd[p.ID]; ok {
			item["latest_version"], item["latest_build"], item["latest_release_at"] = lat.version, lat.build, lat.createdAt
		}
		items = append(items, item)
	}
	return items, total, nil
}

func AdminListProducts(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal := middleware.PrincipalFrom(c)
		cacheKey := "aprod:" + principal.TokenID + "?" + c.Request.URL.RawQuery
		cached, gen, ok := cacheGet[[]byte](db, cacheKey)
		if ok {
			c.Data(http.StatusOK, "application/json; charset=utf-8", cached)
			return
		}
		limit, offset := parseLimitOffset(c, 200, 1000)
		items, total, err := listAdminProducts(db, principal, productListFilter{Query: c.Query("q"), Published: c.Query("published"), Limit: limit, Offset: offset})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to list products")
			return
		}
		body, err := json.Marshal(gin.H{"ok": true, "data": gin.H{"items": items, "total": total}})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "ENCODE", err.Error())
			return
		}
		cachePut(db, cacheKey, gen, body)
		c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	}
}

func adminReleaseItem(r store.Release) gin.H {
	return gin.H{
		"id": r.ID, "version": r.Version, "build": r.Build, "created_at": r.CreatedAt,
		"download_count": r.DownloadCount, "size_bytes": r.SizeBytes, "channel": r.Channel,
		"min_os": r.MinOS, "changelog": r.Changelog, "file_ext": r.FileExt, "file_name": r.FileName,
		"sha256": r.SHA256, "sparkle_ed_signature": r.SparkleEdSignature, "lan_only": r.LANOnly,
	}
}

func AdminGetProduct(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		variants, releaseMap, profileMap, err := loadProductTree(db, p.ID, false)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		items := make([]gin.H, 0, len(variants))
		var usedBytes, releaseCount int64
		for _, v := range variants {
			rels := make([]gin.H, 0, len(releaseMap[v.ID]))
			for _, r := range releaseMap[v.ID] {
				usedBytes += r.SizeBytes
				releaseCount++
				item := adminReleaseItem(r)
				if pr, ok := profileMap[r.ID]; ok {
					item["provisioning_profile"] = formatProvisioningProfile(pr)
				}
				rels = append(rels, item)
			}
			vp := adminVariantPayload(v)
			delete(vp, "product_id")
			vp["releases"] = rels
			items = append(items, vp)
		}
		okJSON(c, http.StatusOK, gin.H{
			"product":      adminProductPayload(p),
			"variants":     items,
			"usage":        gin.H{"size_bytes": usedBytes, "release_count": releaseCount},
			"sparkle_feed": productSparkleFeedStatus(p, variants, ""),
		})
	}
}

func AdminGetVariantStats(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var v store.Variant
		if db.Where("id = ?", c.Param("variantID")).First(&v).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found")
			return
		}
		var p store.Product
		if db.Where("id = ?", v.ProductID).First(&p).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		var releases []store.Release
		db.Where("variant_id = ?", v.ID).Order("build desc, created_at desc").Find(&releases)
		items := make([]gin.H, 0, len(releases))
		for _, r := range releases {
			item := adminReleaseItem(r)
			delete(item, "size_bytes")
			items = append(items, item)
		}
		vp := adminVariantPayload(v)
		delete(vp, "legacy_app_id")
		delete(vp, "sort_order")
		okJSON(c, http.StatusOK, gin.H{"product": gin.H{"id": p.ID, "slug": p.Slug, "name": p.Name}, "variant": vp, "releases": items})
	}
}

func AdminCreateProduct(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input adminProductInput
		if err := c.ShouldBindJSON(&input); err != nil || strings.TrimSpace(input.Name) == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid product payload")
			return
		}
		p, err := createAdminProduct(db, input, input.Published == nil || *input.Published, middleware.PrincipalFrom(c).TokenID)
		if err != nil {
			recordServerDetectedIssue(db, nil, detectedIssueInput{
				Source:       "api",
				Operation:    issuereport.OperationProductCreate,
				Code:         "DB",
				Message:      err.Error(),
				StatusCode:   http.StatusInternalServerError,
				OwnerTokenID: middleware.PrincipalFrom(c).TokenID,
			})
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusCreated, gin.H{"product": adminProductPayload(p)})
	}
}

func updateAdminProduct(db *gorm.DB, p *store.Product, updates map[string]any) error {
	if len(updates) > 0 {
		if err := db.Model(p).Updates(updates).Error; err != nil {
			return err
		}
	}
	return db.First(p, "id = ?", p.ID).Error
}

// inputError is a caller mistake that maps to HTTP 400 rather than 500.
type inputError string

func (e inputError) Error() string { return string(e) }

func writeInputOrDBError(c *gin.Context, err error) {
	var ie inputError
	if errors.As(err, &ie) {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", ie.Error())
		return
	}
	errJSON(c, http.StatusInternalServerError, "DB", err.Error())
}

// updateProductFields applies the non-empty fields of input to p and reloads it.
func updateProductFields(db *gorm.DB, p *store.Product, input adminProductInput) error {
	productWriteMu.Lock()
	defer productWriteMu.Unlock()
	updates := map[string]any{}
	if name := strings.TrimSpace(input.Name); name != "" {
		updates["name"] = name
	}
	if input.Description != nil {
		updates["description"] = *input.Description
	}
	if input.Published != nil {
		updates["published"] = *input.Published
	}
	if input.RetainReleases != nil {
		if *input.RetainReleases < 0 || *input.RetainReleases > maxRetainReleases {
			return inputError("retain_releases must be between 0 and 1000")
		}
		updates["retain_releases"] = *input.RetainReleases
	}
	if input.Slug != "" {
		slug := adminSlugify(input.Slug)
		if slug == "" {
			return inputError("invalid slug")
		}
		var existing store.Product
		if slug != p.Slug && db.Where("slug = ? AND id <> ?", slug, p.ID).First(&existing).Error == nil {
			return inputError("slug already exists")
		}
		updates["slug"] = slug
	}
	if input.AccessMode != nil || input.Password != nil {
		if err := applyAccessInput(*p, input.AccessMode, input.Password, updates); err != nil {
			return err
		}
	}
	return updateAdminProduct(db, p, updates)
}

func AdminUpdateProduct(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input adminProductInput
		if err := c.ShouldBindJSON(&input); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid product payload")
			return
		}
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		if err := updateProductFields(db, &p, input); err != nil {
			var ie inputError
			if !errors.As(err, &ie) {
				op := issuereport.OperationProductCreate
				if input.Published != nil {
					op = issuereport.OperationPublish
				}
				recordServerDetectedIssue(db, nil, detectedIssueInput{
					Source:       "api",
					Operation:    op,
					Code:         "DB",
					Message:      err.Error(),
					StatusCode:   http.StatusInternalServerError,
					ProductID:    p.ID,
					OwnerTokenID: middleware.PrincipalFrom(c).TokenID,
				})
			}
			writeInputOrDBError(c, err)
			return
		}
		okJSON(c, http.StatusOK, gin.H{"product": adminProductPayload(p)})
	}
}

func AdminCreateVariant(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input adminVariantInput
		if err := c.ShouldBindJSON(&input); err != nil || !isValidPlatform(input.Platform) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid variant payload")
			return
		}
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		var v store.Variant
		err = db.Transaction(func(tx *gorm.DB) error {
			var e error
			v, e = createAdminVariant(tx, p, input, input.Published == nil || *input.Published)
			return e
		})
		if err != nil {
			recordServerDetectedIssue(db, nil, detectedIssueInput{
				Source:       "api",
				Operation:    issuereport.OperationVariantCreate,
				Code:         "DB",
				Message:      err.Error(),
				StatusCode:   http.StatusInternalServerError,
				ProductID:    p.ID,
				OwnerTokenID: middleware.PrincipalFrom(c).TokenID,
				Context:      map[string]string{"platform": strings.ToLower(strings.TrimSpace(input.Platform))},
			})
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusCreated, gin.H{"variant": adminVariantPayload(v)})
	}
}

// variantFieldUpdates returns the column updates for the non-empty fields of input.
func variantFieldUpdates(input adminVariantInput) map[string]any {
	updates := map[string]any{}
	for k, val := range map[string]string{
		"platform": strings.ToLower(strings.TrimSpace(input.Platform)), "identifier": input.Identifier,
		"display_name": input.DisplayName, "arch": input.Arch, "installer_type": input.InstallerType, "min_os": input.MinOS,
	} {
		if val != "" {
			updates[k] = val
		}
	}
	if input.Published != nil {
		updates["published"] = *input.Published
	}
	if input.SortOrder != nil {
		updates["sort_order"] = *input.SortOrder
	}
	return updates
}

func AdminUpdateVariant(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input adminVariantInput
		if err := c.ShouldBindJSON(&input); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid variant payload")
			return
		}
		if input.Platform != "" && !isValidPlatform(input.Platform) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid platform")
			return
		}
		var v store.Variant
		if db.Where("id = ?", c.Param("variantID")).First(&v).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found")
			return
		}
		if updates := variantFieldUpdates(input); len(updates) > 0 {
			if err := db.Model(&v).Updates(updates).Error; err != nil {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
				return
			}
		}
		if err := db.Where("id = ?", v.ID).First(&v).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"variant": adminVariantPayload(v)})
	}
}

func adminSlugify(input string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(strings.ToLower(input)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
		} else if (r == '-' || r == '_' || unicode.IsSpace(r)) && !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func nextAdminProductSlug(db *gorm.DB, base string) (string, error) {
	var existing []string
	if err := db.Model(&store.Product{}).Where("slug = ? OR slug LIKE ?", base, base+"-%").Pluck("slug", &existing).Error; err != nil {
		return "", err
	}
	used := make(map[string]struct{}, len(existing))
	for _, s := range existing {
		used[s] = struct{}{}
	}
	if _, ok := used[base]; !ok {
		return base, nil
	}
	for i := 2; ; i++ {
		if cand := base + "-" + strconv.Itoa(i); !func() bool { _, ok := used[cand]; return ok }() {
			return cand, nil
		}
	}
}

func deleteReleaseFiles(db *gorm.DB, releases []store.Release) {
	var s3Keys []string
	for _, r := range releases {
		if r.StoragePath == "" {
			continue
		}
		if key, isS3 := strings.CutPrefix(r.StoragePath, "s3://"); isS3 {
			s3Keys = append(s3Keys, key)
			continue
		}
		if err := os.Remove(r.StoragePath); err != nil && !os.IsNotExist(err) {
			log.Printf("WARN: failed to delete file %s: %v", r.StoragePath, err)
		}
		if dir := filepath.Dir(r.StoragePath); strings.HasPrefix(filepath.ToSlash(filepath.Clean(dir)), "uploads/") {
			_ = os.Remove(filepath.Join(dir, "meta.json"))
			_ = os.Remove(dir)
		}
	}
	if len(s3Keys) == 0 {
		return
	}
	s, ok := getCachedSettings(db)
	if !ok || s.S3Endpoint == "" || s.S3Bucket == "" || s.S3AccessKey == "" || s.S3SecretKey == "" {
		return
	}
	s3c := s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey)
	if _, err := s3c.DeleteObjects(context.Background(), s3Keys); err != nil {
		log.Printf("WARN: failed to delete %d s3 release object(s): %v", len(s3Keys), err)
	}
}

func deleteVariantsCascadeTx(tx *gorm.DB, vids []string) ([]store.Release, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	var releases []store.Release
	for _, vchunk := range chunkStrings(vids, sqlInChunkSize) {
		var batch []store.Release
		if err := tx.Where("variant_id IN ?", vchunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		releases = append(releases, batch...)
	}
	if len(releases) > 0 {
		rids := make([]string, len(releases))
		for i, r := range releases {
			rids[i] = r.ID
		}
		for _, rchunk := range chunkStrings(rids, sqlInChunkSize) {
			if err := tx.Where("release_id IN ?", rchunk).Delete(&store.ProvisioningProfile{}).Error; err != nil {
				return nil, err
			}
		}
	}
	for _, vchunk := range chunkStrings(vids, sqlInChunkSize) {
		for _, m := range []any{&store.DeviceAppBinding{}, &store.UDIDNonce{}, &store.Release{}} {
			if err := tx.Where("variant_id IN ?", vchunk).Delete(m).Error; err != nil {
				return nil, err
			}
		}
	}
	return releases, nil
}

// deleteProductCascade removes a product with its variants, releases, token
// grants, and stored files.
func deleteProductCascade(db *gorm.DB, p store.Product) error {
	var releases []store.Release
	if err := db.Transaction(func(tx *gorm.DB) error {
		var vids []string
		if err := tx.Model(&store.Variant{}).Where("product_id = ?", p.ID).Pluck("id", &vids).Error; err != nil {
			return err
		}
		var err error
		if releases, err = deleteVariantsCascadeTx(tx, vids); err != nil {
			return err
		}
		if err := tx.Where("product_id = ?", p.ID).Delete(&store.Variant{}).Error; err != nil {
			return err
		}
		if err := tx.Where("product_id = ?", p.ID).Delete(&store.AccessTokenProduct{}).Error; err != nil {
			return err
		}
		if err := tx.Where("product_id = ?", p.ID).Delete(&store.ProductWebhook{}).Error; err != nil {
			return err
		}
		if err := tx.Where("product_id = ?", p.ID).Delete(&store.ShareLink{}).Error; err != nil {
			return err
		}
		return tx.Delete(&p).Error
	}); err != nil {
		return err
	}
	deleteReleaseFiles(db, releases)
	if p.IconPath != "" {
		if key, isS3 := strings.CutPrefix(p.IconPath, "s3://"); isS3 {
			if s, ok := getCachedSettings(db); ok && s.S3Endpoint != "" && s.S3Bucket != "" && s.S3AccessKey != "" && s.S3SecretKey != "" {
				s3c := s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey)
				if err := s3c.Delete(context.Background(), key); err != nil {
					log.Printf("WARN: failed to delete s3 icon %s: %v", p.IconPath, err)
				}
			}
		} else {
			_ = os.Remove(p.IconPath)
		}
	}
	return nil
}

// deleteVariantCascade removes a variant with its releases and stored files.
func deleteVariantCascade(db *gorm.DB, v store.Variant) error {
	var releases []store.Release
	if err := db.Transaction(func(tx *gorm.DB) error {
		var e error
		if releases, e = deleteVariantsCascadeTx(tx, []string{v.ID}); e != nil {
			return e
		}
		return tx.Delete(&v).Error
	}); err != nil {
		return err
	}
	deleteReleaseFiles(db, releases)
	return nil
}

// deleteReleasesCascade removes releases, their provisioning profiles, and
// their files in one batched transaction while reusing a single S3 client.
func deleteReleasesCascade(db *gorm.DB, releases []store.Release) error {
	if len(releases) == 0 {
		return nil
	}
	ids := make([]string, len(releases))
	for i, r := range releases {
		ids[i] = r.ID
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, chunk := range chunkStrings(ids, sqlInChunkSize) {
			if err := tx.Where("release_id IN ?", chunk).Delete(&store.ProvisioningProfile{}).Error; err != nil {
				return err
			}
			if err := tx.Where("id IN ?", chunk).Delete(&store.Release{}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	deleteReleaseFiles(db, releases)
	return nil
}

// deleteReleaseCascade removes a release, its provisioning profile, and its file.
func deleteReleaseCascade(db *gorm.DB, r store.Release) error {
	return deleteReleasesCascade(db, []store.Release{r})
}

const maxRetainReleases = 1000

// pruneVariantReleases deletes a variant's releases beyond the newest keep, in
// install-page order (build, then upload time). keepID, the release just
// uploaded, always stays and counts toward keep.
func pruneVariantReleases(db *gorm.DB, variantID, keepID string, keep int) error {
	if keep <= 0 {
		return nil
	}
	var releases []store.Release
	if err := db.Select("id, storage_path").
		Where("variant_id = ? AND id <> ?", variantID, keepID).
		Order("build desc, created_at desc").
		Find(&releases).Error; err != nil {
		return err
	}
	if len(releases) < keep {
		return nil
	}
	return deleteReleasesCascade(db, releases[keep-1:])
}

func AdminDeleteProduct(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		if err := deleteProductCascade(db, p); err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func AdminDeleteVariant(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var v store.Variant
		if db.Where("id = ?", c.Param("variantID")).First(&v).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found")
			return
		}
		if err := deleteVariantCascade(db, v); err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func AdminDeleteRelease(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var r store.Release
		if db.Where("id = ?", c.Param("releaseID")).First(&r).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found")
			return
		}
		if err := deleteReleaseCascade(db, r); err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

type adminReleaseUpdateInput struct {
	Changelog          *string `json:"changelog"`
	Channel            *string `json:"channel"`
	MinOS              *string `json:"min_os"`
	SparkleEdSignature *string `json:"sparkle_ed_signature"`
}

// validReleaseLabel reports whether v is at most 64 runes with no ASCII control characters.
func validReleaseLabel(v string) bool {
	if utf8.RuneCountInString(v) > 64 {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// releaseFieldUpdates validates a partial release update and returns its columns.
func releaseFieldUpdates(input adminReleaseUpdateInput) (map[string]any, error) {
	updates := map[string]any{}
	if input.Changelog != nil {
		updates["changelog"] = *input.Changelog
	}
	if input.SparkleEdSignature != nil {
		signature, err := normalizeSparkleEdSignature(*input.SparkleEdSignature)
		if err != nil {
			return nil, inputError(err.Error())
		}
		updates["sparkle_ed_signature"] = signature
	}
	for col, v := range map[string]*string{"channel": input.Channel, "min_os": input.MinOS} {
		if v == nil {
			continue
		}
		if !validReleaseLabel(*v) {
			return nil, inputError("channel and min_os must be at most 64 characters without control characters")
		}
		updates[col] = *v
	}
	if len(updates) == 0 {
		return nil, inputError("specify at least one of changelog, channel, min_os, sparkle_ed_signature")
	}
	return updates, nil
}

// AdminUpdateRelease partially updates release metadata: omitted fields are kept, "" clears a field.
func AdminUpdateRelease(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input adminReleaseUpdateInput
		if err := c.ShouldBindJSON(&input); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid release payload")
			return
		}
		updates, err := releaseFieldUpdates(input)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		var r store.Release
		if err := db.Where("id = ?", c.Param("releaseID")).First(&r).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			}
			return
		}
		if err := db.Model(&r).Updates(updates).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		if err := db.Where("id = ?", r.ID).First(&r).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		item := adminReleaseItem(r)
		item["variant_id"] = r.VariantID
		var p store.Product
		if err := db.Select("products.id, products.slug").
			Joins("INNER JOIN variants ON variants.product_id = products.id").
			Where("variants.id = ?", r.VariantID).First(&p).Error; err == nil {
			effectiveCfg := cfg
			if effectiveCfg == nil {
				effectiveCfg = config.Default()
			}
			domains := resolvePublicDomains(c, db, effectiveCfg)
			pageURL := productPageURL(domains, p)
			releaseURL := releasePageURL(domains, p, r.ID)
			item["release_url"] = releaseURL
			okJSON(c, http.StatusOK, gin.H{"release": item, "page_url": pageURL, "release_url": releaseURL})
			return
		}
		okJSON(c, http.StatusOK, gin.H{"release": item})
	}
}

// AdminUploadProductIcon sets a custom product icon from either a multipart
// "icon" file upload or a JSON {"icon_base64": "..."} payload. Custom icons
// are preserved across subsequent uploads unless update_icon=true is requested.
func AdminUploadProductIcon(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		var raw []byte
		if strings.HasPrefix(strings.ToLower(c.ContentType()), "multipart/form-data") {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, (5<<20)+(64<<10))
			fh, err := c.FormFile("icon")
			if err != nil {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing icon file")
				return
			}
			f, err := fh.Open()
			if err != nil {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "failed to read icon file")
				return
			}
			defer f.Close()
			raw, err = io.ReadAll(io.LimitReader(f, (5<<20)+1))
			if err != nil {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "failed to read icon file")
				return
			}
		} else {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<20)
			var in struct {
				IconBase64 string `json:"icon_base64"`
			}
			if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.IconBase64) == "" {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "provide multipart icon file or JSON icon_base64")
				return
			}
			b64 := strings.TrimSpace(in.IconBase64)
			if i := strings.Index(b64, "base64,"); i >= 0 {
				b64 = b64[i+7:]
			}
			raw, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid base64 image")
				return
			}
		}
		legacyAppID := ""
		if p.LegacyAppID != nil {
			legacyAppID = *p.LegacyAppID
		}
		_, w, h, storedSize, err := writeProductIcon(db, p.ID, legacyAppID, "", true, raw)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "INVALID_ICON", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{
			"icon_url":    "/icon/products/" + p.ID,
			"icon_custom": true,
			"width":       w,
			"height":      h,
			"size_bytes":  storedSize,
		})
	}
}

func iconPlatformPriority(platform string) int {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "ios":
		return 0
	case "macos":
		return 1
	case "android":
		return 2
	case "windows":
		return 3
	default:
		return 4
	}
}

// AdminRefreshProductIcon re-extracts and stores a product's icon from an
// existing release package (either a specific release_id/variant_id or the
// newest available release across the product's variants).
func AdminRefreshProductIcon(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		var in struct {
			ReleaseID string `json:"release_id"`
			VariantID string `json:"variant_id"`
		}
		if c.Request.ContentLength != 0 {
			if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid request payload")
				return
			}
		}
		in.ReleaseID = strings.TrimSpace(in.ReleaseID)
		in.VariantID = strings.TrimSpace(in.VariantID)

		var variants []store.Variant
		if err := db.Where("product_id = ?", p.ID).Find(&variants).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		if len(variants) == 0 {
			errJSON(c, http.StatusNotFound, "NO_RELEASES", "product has no variants or releases")
			return
		}
		variantByID := make(map[string]store.Variant, len(variants))
		vids := make([]string, 0, len(variants))
		for _, v := range variants {
			variantByID[v.ID] = v
			vids = append(vids, v.ID)
		}
		if in.VariantID != "" {
			if _, ok := variantByID[in.VariantID]; !ok {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "variant not found for this product")
				return
			}
			vids = []string{in.VariantID}
		}

		var candidates []store.Release
		if in.ReleaseID != "" {
			var rel store.Release
			if err := db.Where("id = ? AND variant_id IN ?", in.ReleaseID, vids).First(&rel).Error; err != nil {
				if isMissingRecord(err) {
					errJSON(c, http.StatusNotFound, "NOT_FOUND", "release not found for this product")
				} else {
					errJSON(c, http.StatusInternalServerError, "DB", err.Error())
				}
				return
			}
			if rel.LANOnly {
				errJSON(c, http.StatusConflict, "LAN_ONLY", "release is still syncing from the office cache to S3")
				return
			}
			candidates = []store.Release{rel}
		} else {
			if err := db.Where("variant_id IN ?", vids).Order("build desc, created_at desc").Limit(20).Find(&candidates).Error; err != nil {
				errJSON(c, http.StatusInternalServerError, "DB", err.Error())
				return
			}
			// Keep newest release per variant first, ordered by platform icon fidelity.
			sort.SliceStable(candidates, func(i, j int) bool {
				pi := iconPlatformPriority(variantByID[candidates[i].VariantID].Platform)
				pj := iconPlatformPriority(variantByID[candidates[j].VariantID].Platform)
				if pi != pj {
					return pi < pj
				}
				if candidates[i].Build != candidates[j].Build {
					return candidates[i].Build > candidates[j].Build
				}
				return candidates[i].CreatedAt.After(candidates[j].CreatedAt)
			})
		}
		if len(candidates) == 0 {
			errJSON(c, http.StatusNotFound, "NO_RELEASES", "no releases found to extract an icon from")
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Minute)
		defer cancel()
		settings, _ := getCachedSettings(db)
		var s3c *s3client.Client
		getS3 := func() (*s3client.Client, error) {
			if s3c != nil {
				return s3c, nil
			}
			if settings.S3Endpoint == "" || settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" {
				return nil, errors.New("S3 storage is not configured")
			}
			if cfg != nil && cfg.Server.PrivateS3 {
				cl, err := privateS3Client(settings)
				if err != nil {
					return nil, err
				}
				s3c = cl
				return s3c, nil
			}
			s3c = s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey)
			return s3c, nil
		}

		sawLANOnly := false
		for _, rel := range candidates {
			if rel.LANOnly {
				sawLANOnly = true
				continue
			}
			ext := coalesceFirstNonEmpty(rel.FileExt, detectFileExt(rel.FileName), detectFileExt(rel.StoragePath))
			if ext != ".ipa" && ext != ".apk" && ext != ".dmg" && ext != ".exe" {
				continue
			}
			var iconData []byte
			localPath := rel.StoragePath
			cleanupTmp := ""
			needLocalExtract := true
			if strings.HasPrefix(rel.StoragePath, "s3://") {
				cloud, err := getS3()
				if err != nil {
					if in.ReleaseID != "" {
						errJSON(c, http.StatusServiceUnavailable, "S3", err.Error())
						return
					}
					continue
				}
				key := strings.TrimPrefix(rel.StoragePath, "s3://")
				if ext == ".ipa" {
					if rangedIcon, ok := extractIPAIconFromS3Range(ctx, cloud, key, rel.FileName, rel.SizeBytes); ok {
						iconData = rangedIcon
						needLocalExtract = false
					}
				}
				if needLocalExtract {
					tmp, err := os.CreateTemp("", "aota-icon-*"+ext)
					if err != nil {
						errJSON(c, http.StatusInternalServerError, "IO", err.Error())
						return
					}
					tmpPath := tmp.Name()
					_ = tmp.Close()
					if _, _, err := downloadS3Object(ctx, cloud, key, tmpPath); err != nil {
						_ = os.Remove(tmpPath)
						if in.ReleaseID != "" {
							errJSON(c, http.StatusBadGateway, "S3", "failed to download release from S3: "+err.Error())
							return
						}
						continue
					}
					localPath = tmpPath
					cleanupTmp = tmpPath
				}
			} else if _, err := os.Stat(localPath); err != nil {
				continue
			}

			if needLocalExtract {
				iconData = extractReleasePackageIcon(ctx, ext, localPath, rel.FileName, rel.SizeBytes)
				if cleanupTmp != "" {
					_ = os.Remove(cleanupTmp)
				}
			}
			if len(iconData) == 0 {
				continue
			}

			legacyAppID := ""
			if p.LegacyAppID != nil {
				legacyAppID = *p.LegacyAppID
			}
			_, w, h, storedSize, err := writeProductIcon(db, p.ID, legacyAppID, rel.VariantID, false, iconData)
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "IO", err.Error())
				return
			}
			okJSON(c, http.StatusOK, gin.H{
				"icon_url":    "/icon/products/" + p.ID,
				"icon_custom": false,
				"release_id":  rel.ID,
				"variant_id":  rel.VariantID,
				"platform":    variantByID[rel.VariantID].Platform,
				"version":     rel.Version,
				"build":       rel.Build,
				"width":       w,
				"height":      h,
				"size_bytes":  storedSize,
			})
			return
		}

		if sawLANOnly {
			errJSON(c, http.StatusConflict, "LAN_ONLY", "latest release is still syncing from the office cache to S3")
			return
		}
		errJSON(c, http.StatusUnprocessableEntity, "NO_ICON_FOUND", "no extractable icon was found in this product's releases")
	}
}

// extractIPAIconFromS3Range extracts a raster icon from an S3-hosted IPA using
// HTTP Range requests with zero local disk writes. It returns (icon, true) when
// Range inspection completed cleanly (even if the IPA contained no icon), or
// (nil, false) when Range access failed so the caller can fall back to a full download.
func extractIPAIconFromS3Range(ctx context.Context, cloud *s3client.Client, key, origName string, sizeHint int64) ([]byte, bool) {
	ra, err := s3client.NewRangeReaderAt(ctx, cloud, key, sizeHint)
	if err != nil {
		log.Printf("[icon-refresh] s3 range open failed for %s: %v; falling back to full download", key, err)
		return nil, false
	}
	zr, err := zip.NewReader(ra, ra.Size())
	if err != nil {
		log.Printf("[icon-refresh] s3 range zip open failed for %s: %v; falling back to full download", key, err)
		return nil, false
	}
	parsed, err := parseIPAFromZip(zr, origName, ra.Size())
	if err != nil || ra.Err() != nil {
		log.Printf("[icon-refresh] s3 range parse failed for %s (parse=%v io=%v); falling back to full download", key, err, ra.Err())
		return nil, false
	}
	iconB64 := strFromMap(parsed, "icon_base64")
	if iconB64 == "" {
		return nil, true
	}
	if i := strings.Index(iconB64, "base64,"); i >= 0 {
		iconB64 = iconB64[i+7:]
	}
	data, err := base64.StdEncoding.DecodeString(iconB64)
	if err != nil || !validateRasterIcon(data) {
		return nil, true
	}
	return data, true
}
