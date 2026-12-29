package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	maxProductDetailLimit   = 1000
	publicReleaseSelectCols = "id, variant_id, version, build, created_at, download_count, size_bytes, channel, min_os, changelog, notarized, sparkle_ed_signature, device_family, lan_only, storage_path"
	publicReleaseSelectSQL  = "id, variant_id, COALESCE(version,''), COALESCE(build,0), created_at, COALESCE(download_count,0), COALESCE(size_bytes,0), " +
		"COALESCE(channel,''), COALESCE(min_os,''), COALESCE(changelog,''), COALESCE(notarized,0), COALESCE(sparkle_ed_signature,''), COALESCE(device_family,''), " +
		"COALESCE(lan_only,0), COALESCE(storage_path,'')"
)

type publicDomains struct {
	Primary      string
	DownloadBase string
}

type releaseActionLinks struct {
	Download    string `json:"download"`
	ReleasePage string `json:"release_page"`
	IOSManifest string `json:"ios_manifest,omitempty"`
	IOSInstall  string `json:"ios_install,omitempty"`
}

type publicProvisioningProfileResp struct {
	UUID                 string    `json:"uuid"`
	Name                 string    `json:"name"`
	TeamID               string    `json:"team_id"`
	TeamName             string    `json:"team_name"`
	AppIDName            string    `json:"app_id_name"`
	AppIDPrefix          string    `json:"app_id_prefix"`
	BundleID             string    `json:"bundle_id"`
	Platform             string    `json:"platform"`
	ProfileType          string    `json:"profile_type"`
	ProvisionsAllDevices bool      `json:"provisions_all_devices"`
	CreationDate         time.Time `json:"creation_date"`
	ExpirationDate       time.Time `json:"expiration_date"`
	DeviceCount          *int      `json:"device_count,omitempty"`
}

type releaseDetailResp struct {
	ID                  string                         `json:"id"`
	Version             string                         `json:"version"`
	Build               int64                          `json:"build"`
	CreatedAt           time.Time                      `json:"created_at"`
	DownloadCount       int64                          `json:"download_count"`
	SizeBytes           int64                          `json:"size_bytes"`
	Channel             string                         `json:"channel"`
	MinOS               string                         `json:"min_os"`
	Changelog           string                         `json:"changelog"`
	Notarized           bool                           `json:"notarized"`
	SparkleEdSignature  string                         `json:"sparkle_ed_signature"`
	DeviceFamily        string                         `json:"device_family"`
	Actions             releaseActionLinks             `json:"actions"`
	Uploading           bool                           `json:"uploading,omitempty"`
	LANCache            bool                           `json:"lan_cache,omitempty"`
	ProvisioningProfile *publicProvisioningProfileResp `json:"provisioning_profile,omitempty"`
}

type variantDetailResp struct {
	ID            string              `json:"id"`
	Platform      string              `json:"platform"`
	Identifier    string              `json:"identifier"`
	LegacyAppID   *string             `json:"legacy_app_id"`
	DisplayName   string              `json:"display_name"`
	Arch          string              `json:"arch"`
	InstallerType string              `json:"installer_type"`
	MinOS         string              `json:"min_os"`
	Published     bool                `json:"published"`
	LatestRelease *releaseDetailResp  `json:"latest_release"`
	Releases      []releaseDetailResp `json:"releases"`
}

type productSummaryResp struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	IconURL     string `json:"icon_url"`
	Published   bool   `json:"published"`
}

type productDetailData struct {
	Product  productSummaryResp  `json:"product"`
	Variants []variantDetailResp `json:"variants"`
}

type productDetailEnvelope struct {
	OK   bool              `json:"ok"`
	Data productDetailData `json:"data"`
}

type cachedProductDetail struct {
	body []byte
	etag string
}

type grantSlotKind uint8

const (
	grantSlotRaw grantSlotKind = iota
	grantSlotEncoded
)

type cachedLockedProduct struct {
	product      store.Product
	chunks       [][]byte
	slots        []grantSlotKind
	baseBytes    int
	rawSlots     int
	encodedSlots int
}

func (b cachedLockedProduct) render(grantParam string) []byte {
	if len(b.slots) == 0 {
		return b.chunks[0]
	}
	esc := url.QueryEscape(grantParam)
	doubleEsc := url.QueryEscape(esc)
	total := b.baseBytes + b.rawSlots*len(esc) + b.encodedSlots*len(doubleEsc)
	buf := make([]byte, 0, total)
	for i, kind := range b.slots {
		buf = append(buf, b.chunks[i]...)
		if kind == grantSlotEncoded {
			buf = append(buf, doubleEsc...)
		} else {
			buf = append(buf, esc...)
		}
	}
	buf = append(buf, b.chunks[len(b.slots)]...)
	return buf
}

func loadProductTree(db *gorm.DB, productID string, onlyPublished bool) ([]store.Variant, map[string][]store.Release, map[string]store.ProvisioningProfile, error) {
	q := db.Where("product_id = ?", productID)
	if onlyPublished {
		q = q.Where("published = ?", true)
	}
	var variants []store.Variant
	if err := q.Order("sort_order asc, created_at asc").Find(&variants).Error; err != nil {
		return nil, nil, nil, err
	}
	byVariant := make(map[string][]store.Release, len(variants))
	if len(variants) == 0 {
		return variants, byVariant, map[string]store.ProvisioningProfile{}, nil
	}
	vids := make([]string, len(variants))
	iosVariants := make(map[string]struct{}, len(variants))
	for i, v := range variants {
		vids[i] = v.ID
		if strings.EqualFold(v.Platform, "ios") {
			iosVariants[v.ID] = struct{}{}
		}
	}
	releases, err := loadReleasesForVariants(db, vids)
	if err != nil {
		return nil, nil, nil, err
	}
	var iosRelIDs []string
	if len(iosVariants) > 0 {
		iosRelIDs = make([]string, 0, len(releases))
	}
	for _, r := range releases {
		byVariant[r.VariantID] = append(byVariant[r.VariantID], r)
		if _, isIOS := iosVariants[r.VariantID]; isIOS {
			iosRelIDs = append(iosRelIDs, r.ID)
		}
	}
	profiles, err := loadProfilesByIDsErr(db, iosRelIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	return variants, byVariant, profiles, nil
}

func loadReleasesForVariants(db *gorm.DB, vids []string) ([]store.Release, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	if len(vids) <= sqlInBatchSize {
		var releases []store.Release
		if err := db.Where("variant_id IN ?", vids).Order("build desc, created_at desc").Find(&releases).Error; err != nil {
			return nil, err
		}
		return releases, nil
	}
	var releases []store.Release
	for start := 0; start < len(vids); start += sqlInBatchSize {
		end := start + sqlInBatchSize
		if end > len(vids) {
			end = len(vids)
		}
		var batch []store.Release
		if err := db.Where("variant_id IN ?", vids[start:end]).Order("build desc, created_at desc").Find(&batch).Error; err != nil {
			return nil, err
		}
		releases = append(releases, batch...)
	}
	return releases, nil
}

func scanPublicReleaseRows(db *gorm.DB, vids []string, iosVariants map[string]struct{}, limit int) (map[string][]store.Release, []string, error) {
	byVariant := make(map[string][]store.Release, len(vids))
	if len(vids) == 0 {
		return byVariant, nil, nil
	}
	var iosRelIDs []string
	hasIOS := len(iosVariants) > 0
	scanBatch := func(q *gorm.DB) error {
		rows, err := q.Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var r store.Release
		var createdAt flexTime
		for rows.Next() {
			if err := rows.Scan(
				&r.ID, &r.VariantID, &r.Version, &r.Build, &createdAt,
				&r.DownloadCount, &r.SizeBytes, &r.Channel, &r.MinOS, &r.Changelog,
				&r.Notarized, &r.SparkleEdSignature, &r.DeviceFamily, &r.LANOnly, &r.StoragePath,
			); err != nil {
				return err
			}
			r.CreatedAt = createdAt.t
			byVariant[r.VariantID] = append(byVariant[r.VariantID], r)
			if hasIOS {
				if _, isIOS := iosVariants[r.VariantID]; isIOS {
					iosRelIDs = append(iosRelIDs, r.ID)
				}
			}
		}
		return rows.Err()
	}
	if limit > 0 {
		batchSize := sqlInBatchSize - 1 // reserve 1 bind slot for limit
		query := "SELECT " + publicReleaseSelectSQL + " FROM (" +
			"SELECT " + publicReleaseSelectCols + ", ROW_NUMBER() OVER (PARTITION BY variant_id ORDER BY build DESC, created_at DESC) AS rn " +
			"FROM releases WHERE variant_id IN ?" +
			") WHERE rn <= ? ORDER BY build DESC, created_at DESC"
		for start := 0; start < len(vids); start += batchSize {
			end := start + batchSize
			if end > len(vids) {
				end = len(vids)
			}
			if err := scanBatch(db.Raw(query, vids[start:end], limit)); err != nil {
				return nil, nil, err
			}
		}
		return byVariant, iosRelIDs, nil
	}
	for start := 0; start < len(vids); start += sqlInBatchSize {
		end := start + sqlInBatchSize
		if end > len(vids) {
			end = len(vids)
		}
		q := db.Model(&store.Release{}).Select(publicReleaseSelectSQL).
			Where("variant_id IN ?", vids[start:end]).
			Order("build desc, created_at desc")
		if err := scanBatch(q); err != nil {
			return nil, nil, err
		}
	}
	return byVariant, iosRelIDs, nil
}

func loadPublicProductTree(db *gorm.DB, productID string, limit int) ([]store.Variant, map[string][]store.Release, map[string]publicProfileRow, error) {
	var variants []store.Variant
	if err := db.Where("product_id = ? AND published = ?", productID, true).
		Order("sort_order asc, created_at asc").Find(&variants).Error; err != nil {
		return nil, nil, nil, err
	}
	if len(variants) == 0 {
		return variants, map[string][]store.Release{}, map[string]publicProfileRow{}, nil
	}
	vids := make([]string, len(variants))
	iosVariants := make(map[string]struct{}, len(variants))
	for i, v := range variants {
		vids[i] = v.ID
		if strings.EqualFold(v.Platform, "ios") {
			iosVariants[v.ID] = struct{}{}
		}
	}
	byVariant, iosRelIDs, err := scanPublicReleaseRows(db, vids, iosVariants, limit)
	if err != nil {
		return nil, nil, nil, err
	}
	profiles, err := loadPublicProfilesByIDs(db, iosRelIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	return variants, byVariant, profiles, nil
}

func parseProductDetailLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxProductDetailLimit {
		return 0, fmt.Errorf("limit must be an integer from 1 to %d", maxProductDetailLimit)
	}
	return n, nil
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	if ifNoneMatch == etag {
		return true
	}
	target := strings.TrimPrefix(etag, "W/")
	rest := ifNoneMatch
	for rest != "" {
		var part string
		if idx := strings.IndexByte(rest, ','); idx >= 0 {
			part, rest = rest[:idx], rest[idx+1:]
		} else {
			part, rest = rest, ""
		}
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == target {
			return true
		}
	}
	return false
}

func writePublicProductDetail(c *gin.Context, cached cachedProductDetail, officeClient bool) {
	if officeClient {
		c.Header("Cache-Control", "private, no-cache")
	} else {
		c.Header("Cache-Control", "public, no-cache")
	}
	c.Header("ETag", cached.etag)
	if etagMatches(c.GetHeader("If-None-Match"), cached.etag) {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", cached.body)
}

func buildProductDetailEnvelope(
	product store.Product,
	variants []store.Variant,
	releaseMap map[string][]store.Release,
	profileMap map[string]publicProfileRow,
	domains publicDomains,
	officeClient bool,
	grantParam string,
) (productDetailEnvelope, int) {
	productKey := productPathKey(product)
	dlPrefix := domains.DownloadBase + "/d/"
	pagePrefix := domains.Primary + "/products/" + productKey + "?r="
	manifestPrefix := domains.Primary + "/ios/"
	dlGrantSuffix, manGrantSuffix := "", ""
	if grantParam != "" {
		escGrant := url.QueryEscape(grantParam)
		if strings.Contains(dlPrefix, "?") {
			dlGrantSuffix = "&a=" + escGrant
		} else {
			dlGrantSuffix = "?a=" + escGrant
		}
		if strings.Contains(manifestPrefix, "?") {
			manGrantSuffix = "&a=" + escGrant
		} else {
			manGrantSuffix = "?a=" + escGrant
		}
	}
	items := make([]variantDetailResp, 0, len(variants))
	profilesBuf := make([]publicProvisioningProfileResp, len(profileMap))
	deviceCounts := make([]int, len(profileMap))
	pIdx := 0
	grantSlots := 0

	for _, v := range variants {
		rels := releaseMap[v.ID]
		isIOS := strings.EqualFold(v.Platform, "ios")
		relPayloads := make([]releaseDetailResp, 0, len(rels))
		for _, r := range rels {
			actions := releaseActionLinks{
				Download:    dlPrefix + r.ID + dlGrantSuffix,
				ReleasePage: pagePrefix + r.ID,
			}
			if isIOS {
				actions.IOSManifest = manifestPrefix + r.ID + "/manifest.plist" + manGrantSuffix
				actions.IOSInstall = "itms-services://?action=download-manifest&url=" + url.QueryEscape(actions.IOSManifest)
			}
			rd := releaseDetailResp{
				ID:                 r.ID,
				Version:            r.Version,
				Build:              r.Build,
				CreatedAt:          r.CreatedAt,
				DownloadCount:      r.DownloadCount,
				SizeBytes:          r.SizeBytes,
				Channel:            r.Channel,
				MinOS:              r.MinOS,
				Changelog:          r.Changelog,
				Notarized:          r.Notarized,
				SparkleEdSignature: r.SparkleEdSignature,
				DeviceFamily:       r.DeviceFamily,
				Actions:            actions,
				Uploading:          r.LANOnly,
				LANCache:           officeClient && strings.HasPrefix(r.StoragePath, "s3://"),
			}
			if p, ok := profileMap[r.ID]; ok {
				var prof *publicProvisioningProfileResp
				if pIdx < len(profilesBuf) {
					prof = &profilesBuf[pIdx]
					if p.DeviceCount >= 0 {
						deviceCounts[pIdx] = p.DeviceCount
						prof.DeviceCount = &deviceCounts[pIdx]
					}
					pIdx++
				} else {
					prof = &publicProvisioningProfileResp{}
					if p.DeviceCount >= 0 {
						n := p.DeviceCount
						prof.DeviceCount = &n
					}
				}
				prof.UUID = p.UUID
				prof.Name = p.Name
				prof.TeamID = p.TeamID
				prof.TeamName = p.TeamName
				prof.AppIDName = p.AppIDName
				prof.AppIDPrefix = p.AppIDPrefix
				prof.BundleID = p.BundleID
				prof.Platform = p.Platform
				prof.ProfileType = p.ProfileType
				prof.ProvisionsAllDevices = p.ProvisionsAllDevices
				prof.CreationDate = p.CreationDate
				prof.ExpirationDate = p.ExpirationDate
				rd.ProvisioningProfile = prof
			}
			relPayloads = append(relPayloads, rd)
		}
		var latest *releaseDetailResp
		if len(relPayloads) > 0 {
			latest = &relPayloads[0]
			perRelease := 1
			if isIOS {
				perRelease = 3
			}
			// releases[0] is serialized twice: once as latest_release and once in releases.
			grantSlots += (len(relPayloads) + 1) * perRelease
		}
		items = append(items, variantDetailResp{
			ID:            v.ID,
			Platform:      v.Platform,
			Identifier:    v.Identifier,
			LegacyAppID:   v.LegacyAppID,
			DisplayName:   v.DisplayName,
			Arch:          v.Arch,
			InstallerType: v.InstallerType,
			MinOS:         v.MinOS,
			Published:     v.Published,
			LatestRelease: latest,
			Releases:      relPayloads,
		})
	}

	return productDetailEnvelope{
		OK: true,
		Data: productDetailData{
			Product: productSummaryResp{
				ID:          product.ID,
				Slug:        product.Slug,
				Name:        product.Name,
				Description: product.Description,
				IconURL:     productIconURL(product, domains.Primary),
				Published:   product.Published,
			},
			Variants: items,
		},
	}, grantSlots
}

func buildLockedProductTemplate(
	product store.Product,
	variants []store.Variant,
	releaseMap map[string][]store.Release,
	profileMap map[string]publicProfileRow,
	domains publicDomains,
	officeClient bool,
) (cachedLockedProduct, error) {
	encodedMarker := []byte("a%3D")
	for attempt := 0; attempt < 4; attempt++ {
		placeholder := "AOTA_GRANT_" + randHexN(16)
		env, expectedSlots := buildProductDetailEnvelope(product, variants, releaseMap, profileMap, domains, officeClient, placeholder)
		raw, err := json.Marshal(env)
		if err != nil {
			return cachedLockedProduct{}, err
		}
		if expectedSlots == 0 {
			return cachedLockedProduct{
				product:   product,
				chunks:    [][]byte{raw},
				baseBytes: len(raw),
			}, nil
		}
		needle := []byte(placeholder)
		if bytes.Count(raw, needle) != expectedSlots {
			continue
		}
		chunks := make([][]byte, 0, expectedSlots+1)
		slots := make([]grantSlotKind, 0, expectedSlots)
		baseBytes, rawSlots, encodedSlots := 0, 0, 0
		rest := raw
		for {
			idx := bytes.Index(rest, needle)
			if idx < 0 {
				chunks = append(chunks, rest)
				baseBytes += len(rest)
				break
			}
			chunk := rest[:idx]
			chunks = append(chunks, chunk)
			baseBytes += len(chunk)
			if bytes.HasSuffix(chunk, encodedMarker) {
				slots = append(slots, grantSlotEncoded)
				encodedSlots++
			} else {
				slots = append(slots, grantSlotRaw)
				rawSlots++
			}
			rest = rest[idx+len(needle):]
		}
		return cachedLockedProduct{
			product:      product,
			chunks:       chunks,
			slots:        slots,
			baseBytes:    baseBytes,
			rawSlots:     rawSlots,
			encodedSlots: encodedSlots,
		}, nil
	}
	return cachedLockedProduct{}, fmt.Errorf("failed to build locked product template")
}

type productDetailLoad struct {
	status  int
	errCode string
	errMsg  string
	product store.Product
	cached  cachedProductDetail
}

type lockedProductLoad struct {
	status  int
	errCode string
	errMsg  string
	base    cachedLockedProduct
}

func ProductDetailJSON(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, err := parseProductDetailLimit(c.Query("limit"))
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		key := coalesceFirstNonEmpty(c.Param("productID"), c.Param("slug"))
		domains := resolvePublicDomains(c, db, cfg)
		officeClient := cfg.Server.LANCache.Origin != "" && isOfficeClient(cfg.Server.LANCache.OfficeNetworks, c.ClientIP())
		cacheSuffix := key + "\x00" + domains.Primary + "\x00" + domains.DownloadBase
		if officeClient {
			cacheSuffix += "\x00lan"
		}
		if limit > 0 {
			cacheSuffix += "\x00lim=" + strconv.Itoa(limit)
		}
		cacheKey := "prod:" + cacheSuffix
		cached, gen, ok := cacheGet[cachedProductDetail](db, cacheKey)
		if ok {
			writePublicProductDetail(c, cached, officeClient)
			return
		}

		baseKey := "baseProd:" + cacheSuffix
		if base, _, hasBase := cacheGet[cachedLockedProduct](db, baseKey); hasBase {
			allowed, grant, err := productAccess(c, db, base.product)
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "DB", "failed to check access")
				return
			}
			if !allowed {
				writeAccessRequired(c, base.product, productIconURL(base.product, domains.Primary))
				return
			}
			grantParam, err := fileGrantParam(db, grant)
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "INTERNAL", "failed to sign links")
				return
			}
			c.Header("Cache-Control", "private, no-store")
			c.Data(http.StatusOK, "application/json; charset=utf-8", base.render(grantParam))
			return
		}

		res, _ := cacheDo(db, cacheKey, gen, func() (productDetailLoad, error) {
			if hitEntry, _, hit := cacheGet[cachedProductDetail](db, cacheKey); hit {
				return productDetailLoad{status: http.StatusOK, cached: hitEntry}, nil
			}
			product, err := findProductForKey(db, key)
			if err != nil {
				return productDetailLoad{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "product not found"}, nil
			}
			if !product.Published {
				return productDetailLoad{status: http.StatusNotFound, errCode: "NOT_PUBLISHED", errMsg: "product not published"}, nil
			}
			// Non-public products require per-visitor access verification and signed links.
			if !isPublicProduct(product) {
				return productDetailLoad{product: product}, nil
			}
			variants, releaseMap, profileMap, err := loadPublicProductTree(db, product.ID, limit)
			if err != nil {
				return productDetailLoad{status: http.StatusInternalServerError, errCode: "DB", errMsg: "failed to load product variants"}, nil
			}
			env, _ := buildProductDetailEnvelope(product, variants, releaseMap, profileMap, domains, officeClient, "")
			body, err := json.Marshal(env)
			if err != nil {
				return productDetailLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			entry := cachedProductDetail{body: body, etag: sha256ETag(body)}
			cachePut(db, cacheKey, gen, entry)
			return productDetailLoad{status: http.StatusOK, cached: entry}, nil
		})
		if res.status == http.StatusOK {
			writePublicProductDetail(c, res.cached, officeClient)
			return
		}
		if res.status != 0 {
			errJSON(c, res.status, res.errCode, res.errMsg)
			return
		}

		product := res.product
		allowed, grant, err := productAccess(c, db, product)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to check access")
			return
		}
		if !allowed {
			writeAccessRequired(c, product, productIconURL(product, domains.Primary))
			return
		}
		grantParam, err := fileGrantParam(db, grant)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "INTERNAL", "failed to sign links")
			return
		}

		lockedRes, _ := cacheDo(db, baseKey, gen, func() (lockedProductLoad, error) {
			if hitBase, _, hit := cacheGet[cachedLockedProduct](db, baseKey); hit {
				return lockedProductLoad{status: http.StatusOK, base: hitBase}, nil
			}
			variants, releaseMap, profileMap, err := loadPublicProductTree(db, product.ID, limit)
			if err != nil {
				return lockedProductLoad{status: http.StatusInternalServerError, errCode: "DB", errMsg: "failed to load product variants"}, nil
			}
			base, err := buildLockedProductTemplate(product, variants, releaseMap, profileMap, domains, officeClient)
			if err != nil {
				return lockedProductLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			cachePut(db, baseKey, gen, base)
			return lockedProductLoad{status: http.StatusOK, base: base}, nil
		})
		if lockedRes.status != http.StatusOK {
			errJSON(c, lockedRes.status, lockedRes.errCode, lockedRes.errMsg)
			return
		}
		c.Header("Cache-Control", "private, no-store")
		c.Data(http.StatusOK, "application/json; charset=utf-8", lockedRes.base.render(grantParam))
	}
}

type cachedLatestRelease struct {
	build           int64
	bodyNoBuild     []byte
	bodyUpdateTrue  []byte
	bodyUpdateFalse []byte
}

type latestReleaseLoad struct {
	status  int
	errCode string
	errMsg  string
	data    cachedLatestRelease
}

type latestReleaseRow struct {
	store.Release
	VariantArch string `gorm:"column:variant_arch"`
}

// ProductLatestRelease answers in-app update checks with a platform's newest
// release, ordered like the install page: highest build, then newest upload.
// Non-public products omit download_url; clients open the gated page_url.
func ProductLatestRelease(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		platform := strings.ToLower(strings.TrimSpace(c.Query("platform")))
		if !isValidPlatform(platform) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "platform must be ios, android, macos, windows, or linux")
			return
		}
		var current int64
		hasBuild := c.Query("build") != ""
		if hasBuild {
			n, err := strconv.ParseInt(c.Query("build"), 10, 64)
			if err != nil {
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "build must be an integer")
				return
			}
			current = n
		}
		productParam := c.Param("productID")
		arch := c.Query("arch")
		channel := c.Query("channel")
		officeClient := cfg.Server.LANCache.Origin != "" && isOfficeClient(cfg.Server.LANCache.OfficeNetworks, c.ClientIP())
		domains := resolvePublicDomains(c, db, cfg)
		cacheKey := "latest:" + productParam + "\x00" + platform + "\x00" + arch + "\x00" + channel + "\x00" + domains.Primary + "\x00" + domains.DownloadBase
		if officeClient {
			cacheKey += "\x00lan"
		}

		writeLatest := func(cl cachedLatestRelease) {
			c.Header("Cache-Control", "no-store")
			body := cl.bodyNoBuild
			if hasBuild {
				if cl.build > current {
					body = cl.bodyUpdateTrue
				} else {
					body = cl.bodyUpdateFalse
				}
			}
			c.Data(http.StatusOK, "application/json; charset=utf-8", body)
		}

		cl, gen, ok := cacheGet[cachedLatestRelease](db, cacheKey)
		if ok {
			writeLatest(cl)
			return
		}

		res, _ := cacheDo(db, cacheKey, gen, func() (latestReleaseLoad, error) {
			if cached, _, hit := cacheGet[cachedLatestRelease](db, cacheKey); hit {
				return latestReleaseLoad{status: http.StatusOK, data: cached}, nil
			}
			p, err := findProductForKey(db, productParam)
			if err != nil || !p.Published {
				return latestReleaseLoad{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "product not found"}, nil
			}
			q := db.Model(&store.Release{}).Select("releases.*, variants.arch AS variant_arch").
				Joins("JOIN variants ON variants.id = releases.variant_id").
				Where("variants.product_id = ? AND variants.published AND variants.platform = ?", p.ID, platform)
			if arch != "" {
				q = q.Where("variants.arch = ?", arch)
			}
			if channel != "" {
				q = q.Where("releases.channel = ?", channel)
			}
			// Builds still uploading to S3 can only be installed in the office.
			// Unary + prevents SQLite from choosing idx_releases_lan_only.
			if !officeClient {
				q = q.Where("(+releases.lan_only = 0)")
			}
			var row latestReleaseRow
			if err := q.Order("releases.build desc, releases.created_at desc").Limit(1).Find(&row).Error; err != nil {
				return latestReleaseLoad{status: http.StatusInternalServerError, errCode: "DB", errMsg: "failed to load releases"}, nil
			}
			if row.ID == "" {
				return latestReleaseLoad{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "no matching release"}, nil
			}
			data := gin.H{
				"product": gin.H{"id": p.ID, "slug": p.Slug, "name": p.Name}, "platform": platform, "arch": row.VariantArch,
				"version": row.Version, "build": row.Build, "channel": row.Channel, "changelog": row.Changelog, "min_os": row.MinOS,
				"size_bytes": row.SizeBytes, "sha256": row.SHA256, "created_at": row.CreatedAt,
				"page_url": domains.Primary + "/products/" + productPathKey(p) + "?r=" + row.ID,
			}
			if isPublicProduct(p) {
				data["download_url"] = domains.DownloadBase + "/d/" + row.ID
			}
			bodyNoBuild, err := json.Marshal(gin.H{"ok": true, "data": data})
			if err != nil {
				return latestReleaseLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			data["update_available"] = true
			bodyUpdateTrue, err := json.Marshal(gin.H{"ok": true, "data": data})
			if err != nil {
				return latestReleaseLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			data["update_available"] = false
			bodyUpdateFalse, err := json.Marshal(gin.H{"ok": true, "data": data})
			if err != nil {
				return latestReleaseLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			built := cachedLatestRelease{
				build:           row.Build,
				bodyNoBuild:     bodyNoBuild,
				bodyUpdateTrue:  bodyUpdateTrue,
				bodyUpdateFalse: bodyUpdateFalse,
			}
			cachePut(db, cacheKey, gen, built)
			return latestReleaseLoad{status: http.StatusOK, data: built}, nil
		})
		if res.status != http.StatusOK {
			errJSON(c, res.status, res.errCode, res.errMsg)
			return
		}
		writeLatest(res.data)
	}
}

func findProductForKey(db *gorm.DB, key string) (store.Product, error) {
	if key == "" {
		return store.Product{}, gorm.ErrRecordNotFound
	}
	var p store.Product
	if db.Where("id = ? OR slug = ?", key, key).Take(&p).Error != nil {
		return store.Product{}, gorm.ErrRecordNotFound
	}
	return p, nil
}

// releaseActions builds a release's links. A non-empty grant is appended to
// the download and manifest URLs, which iOS fetches without cookies.
func releaseActions(productKey, platform string, domains publicDomains, releaseID, grant string) releaseActionLinks {
	a := releaseActionLinks{Download: withGrantParam(domains.DownloadBase+"/d/"+releaseID, grant), ReleasePage: domains.Primary + "/products/" + productKey + "?r=" + releaseID}
	if strings.EqualFold(platform, "ios") {
		a.IOSManifest = withGrantParam(domains.Primary+"/ios/"+releaseID+"/manifest.plist", grant)
		a.IOSInstall = "itms-services://?action=download-manifest&url=" + url.QueryEscape(a.IOSManifest)
	}
	return a
}

const defaultPrimaryDomain = "http://localhost:8000"

func isSafeHost(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		if ch := host[i]; ch <= 0x20 || ch == '/' || ch == '\\' || ch == '@' || ch == '?' || ch == '#' {
			return false
		}
	}
	return true
}

func requestScheme(req *http.Request) string {
	if req == nil {
		return "http"
	}
	if p := strings.ToLower(strings.TrimSpace(req.Header.Get("X-Forwarded-Proto"))); p == "https" || p == "http" {
		return p
	}
	if req.TLS != nil {
		return "https"
	}
	return "http"
}

func resolvePublicDomains(c *gin.Context, db *gorm.DB, cfg *config.Config) publicDomains {
	return publicDomainsForRequest(db, cfg, c.Request)
}

func publicDomainsForRequest(db *gorm.DB, cfg *config.Config, req *http.Request) publicDomains {
	scheme, reqHost := requestScheme(req), ""
	if req != nil {
		reqHost = req.Host
	}
	dKey := "dom:" + cfg.GetPrimaryDomain() + "\x00" + scheme + "\x00" + reqHost
	d, gen, ok := cacheGet[publicDomains](db, dKey)
	if ok {
		return d
	}
	primary, secondary := cfg.GetPrimaryDomain(), []string(nil)
	if s, ok := getCachedSettings(db); ok {
		if s.PrimaryDomain != "" && s.PrimaryDomain != defaultPrimaryDomain {
			primary = s.PrimaryDomain
		}
		if s.SecondaryDomains != "" && s.SecondaryDomains != "[]" {
			_ = json.Unmarshal([]byte(s.SecondaryDomains), &secondary)
		}
	}
	if len(secondary) == 0 {
		secondary = cfg.Server.SecondaryDomains
	}
	normalize := func(raw string) string {
		r := strings.TrimRight(strings.TrimSpace(raw), "/")
		if !strings.HasPrefix(r, "http://") && !strings.HasPrefix(r, "https://") {
			r = scheme + "://" + r
		}
		if req != nil {
			if u, err := url.Parse(r); err == nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1") {
				if isSafeHost(reqHost) {
					return scheme + "://" + reqHost
				}
				return r
			}
			if scheme == "https" && strings.HasPrefix(r, "http://") {
				return "https://" + strings.TrimPrefix(r, "http://")
			}
		}
		return r
	}
	d = publicDomains{Primary: normalize(primary)}
	d.DownloadBase = d.Primary
	if len(secondary) > 0 && secondary[0] != "" {
		d.DownloadBase = normalize(secondary[0])
	}
	cachePut(db, dKey, gen, d)
	return d
}

func productPathKey(p store.Product) string { return coalesceFirstNonEmpty(p.Slug, p.ID) }

func productIconURL(p store.Product, primary string) string {
	if p.IconPath != "" {
		return primary + "/icon/products/" + p.ID
	}
	if p.LegacyAppID != nil && *p.LegacyAppID != "" {
		return primary + "/icon/" + *p.LegacyAppID
	}
	return ""
}
