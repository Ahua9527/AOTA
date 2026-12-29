package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func isPlatformCompatible(platform, userAgent string) bool {
	ua := strings.ToLower(userAgent)
	switch strings.ToLower(platform) {
	case "ios":
		return strings.Contains(ua, "iphone") || strings.Contains(ua, "ipad") || strings.Contains(ua, "ipod")
	case "android":
		return strings.Contains(ua, "android")
	}
	return true
}

func legacyAppPayload(a store.App, iconURL string) gin.H {
	h := gin.H{"id": a.ID, "name": a.Name, "platform": a.Platform, "bundle_id": a.BundleID, "application_id": a.ApplicationID}
	if iconURL != "" {
		h["icon_url"] = iconURL
	} else {
		h["published"], h["created_at"] = a.Published, a.CreatedAt
	}
	return h
}

func legacyReleaseURLs(appID, relID string, d publicDomains) gin.H {
	mURL := d.Primary + "/ios/" + relID + "/manifest.plist"
	return gin.H{
		"download": d.DownloadBase + "/d/" + relID, "ios_manifest": mURL,
		"ios_install":  "itms-services://?action=download-manifest&url=" + url.QueryEscape(mURL),
		"release_page": d.Primary + "/apps/" + appID + "?r=" + relID,
	}
}

func LegacyAppRedirect(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, err := loadVariantContextByLegacyAppID(db, c.Param("appID"))
		if c.Param("appID") == "" || err != nil || !ctx.Product.Published || !ctx.Variant.Published {
			c.Status(http.StatusNotFound)
			return
		}
		target := "/products/" + productPathKey(ctx.Product)
		if raw := c.Request.URL.RawQuery; raw != "" {
			target += "?" + raw
		}
		c.Redirect(http.StatusMovedPermanently, target)
	}
}

type cachedAppDetail struct {
	defaultBody []byte
	appRaw      json.RawMessage
	itemsRaw    json.RawMessage
	relIDs      map[string]struct{}
}

type appDetailLoad struct {
	status  int
	errCode string
	errMsg  string
	data    cachedAppDetail
}

func AppDetailJSON(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		appID := c.Param("appID")
		selID := c.Query("r")
		domains := resolvePublicDomains(c, db, cfg)
		cacheKey := "app:" + appID + "\x00" + domains.Primary + "\x00" + domains.DownloadBase

		writeAppDetail := func(ca cachedAppDetail) {
			if selID != "" {
				if _, ok := ca.relIDs[selID]; ok {
					okJSON(c, http.StatusOK, gin.H{
						"app":      ca.appRaw,
						"releases": ca.itemsRaw,
						"urls":     legacyReleaseURLs(appID, selID, domains),
					})
					return
				}
			}
			c.Data(http.StatusOK, "application/json; charset=utf-8", ca.defaultBody)
		}

		ca, gen, ok := cacheGet[cachedAppDetail](db, cacheKey)
		if ok {
			writeAppDetail(ca)
			return
		}

		res, _ := cacheDo(db, cacheKey, gen, func() (appDetailLoad, error) {
			if cached, _, hit := cacheGet[cachedAppDetail](db, cacheKey); hit {
				return appDetailLoad{status: http.StatusOK, data: cached}, nil
			}
			var app store.App
			if db.Where("id = ?", appID).Take(&app).Error != nil || !app.Published {
				return appDetailLoad{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "app not found"}, nil
			}
			if legacyAppLocked(db, app.ID) {
				return appDetailLoad{status: http.StatusForbidden, errCode: "ACCESS_REQUIRED", errMsg: "this app's install page requires a password or a share link; use /api/products"}, nil
			}
			var rels []store.Release
			_ = db.Where("app_id = ?", app.ID).Order("build desc, created_at desc").Limit(10).Find(&rels).Error
			iconURL := ""
			if app.IconPath != "" {
				iconURL = domains.Primary + "/icon/" + app.ID
			}
			urls := gin.H{}
			if len(rels) > 0 {
				urls = legacyReleaseURLs(app.ID, rels[0].ID, domains)
			}
			profileMap := loadProfilesForReleases(db, app.Platform == "ios", rels)
			items := make([]gin.H, 0, len(rels))
			relIDs := make(map[string]struct{}, len(rels))
			for _, r := range rels {
				relIDs[r.ID] = struct{}{}
				it := gin.H{
					"id": r.ID, "version": r.Version, "build": r.Build, "created_at": r.CreatedAt,
					"download_count": r.DownloadCount, "channel": r.Channel, "min_os": r.MinOS, "changelog": r.Changelog,
					"urls": legacyReleaseURLs(app.ID, r.ID, domains),
				}
				if p, ok := profileMap[r.ID]; ok {
					it["provisioning_profile"] = formatProvisioningProfile(p)
				}
				items = append(items, it)
			}
			appH := legacyAppPayload(app, iconURL)
			appH["icon_url"] = iconURL
			appRaw, err := json.Marshal(appH)
			if err != nil {
				return appDetailLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			itemsRaw, err := json.Marshal(items)
			if err != nil {
				return appDetailLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			defaultBody, err := json.Marshal(gin.H{"ok": true, "data": gin.H{"app": json.RawMessage(appRaw), "releases": json.RawMessage(itemsRaw), "urls": urls}})
			if err != nil {
				return appDetailLoad{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: err.Error()}, nil
			}
			built := cachedAppDetail{
				defaultBody: defaultBody,
				appRaw:      appRaw,
				itemsRaw:    itemsRaw,
				relIDs:      relIDs,
			}
			cachePut(db, cacheKey, gen, built)
			return appDetailLoad{status: http.StatusOK, data: built}, nil
		})
		if res.status != http.StatusOK {
			errJSON(c, res.status, res.errCode, res.errMsg)
			return
		}
		writeAppDetail(res.data)
	}
}

func AdminListApps(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		q := db.Model(&store.App{})
		if s := c.Query("q"); s != "" {
			like := "%" + s + "%"
			q = q.Where("name LIKE ? OR bundle_id LIKE ? OR application_id LIKE ?", like, like, like)
		}
		var apps []store.App
		if q.Order("created_at desc").Limit(200).Find(&apps).Error != nil {
			okJSON(c, http.StatusOK, gin.H{"items": []gin.H{}})
			return
		}
		items := make([]gin.H, 0, len(apps))
		for _, a := range apps {
			items = append(items, legacyAppPayload(a, ""))
		}
		okJSON(c, http.StatusOK, gin.H{"items": items})
	}
}

func AdminGetApp(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var app store.App
		if db.Where("id = ?", c.Param("appID")).First(&app).Error != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "app not found")
			return
		}
		var rels []store.Release
		_ = db.Where("app_id = ?", app.ID).Order("build desc, created_at desc").Limit(10).Find(&rels).Error
		profileMap := loadProfilesForReleases(db, app.Platform == "ios", rels)
		releases := make([]gin.H, 0, len(rels))
		for _, r := range rels {
			it := gin.H{"id": r.ID, "version": r.Version, "build": r.Build, "created_at": r.CreatedAt, "download_count": r.DownloadCount, "channel": r.Channel, "min_os": r.MinOS, "changelog": r.Changelog}
			if p, ok := profileMap[r.ID]; ok {
				it["provisioning_profile"] = formatProvisioningProfile(p)
			}
			releases = append(releases, it)
		}
		okJSON(c, http.StatusOK, gin.H{"app": legacyAppPayload(app, ""), "releases": releases})
	}
}

func setAppPublished(db *gorm.DB, published bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var app store.App
		if err := db.Where("id = ?", c.Param("appID")).First(&app).Error; err != nil {
			if isMissingRecord(err) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "App not found")
			} else {
				errJSON(c, http.StatusInternalServerError, "DATABASE_ERROR", "Failed to query app")
			}
			return
		}
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&app).Update("published", published).Error; err != nil {
				return err
			}
			if err := tx.Model(&store.Product{}).Where("legacy_app_id = ?", app.ID).Update("published", published).Error; err != nil {
				return err
			}
			return tx.Model(&store.Variant{}).Where("legacy_app_id = ?", app.ID).Update("published", published).Error
		})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DATABASE_ERROR", "Failed to update app")
			return
		}
		okJSON(c, http.StatusOK, gin.H{"id": app.ID, "published": published})
	}
}

func PublishApp(db *gorm.DB) gin.HandlerFunc   { return setAppPublished(db, true) }
func UnpublishApp(db *gorm.DB) gin.HandlerFunc { return setAppPublished(db, false) }

// sqlInBatchSize keeps WHERE ... IN (?) queries safely below Cloudflare D1's
// 100-parameter hard limit, leaving headroom for extra bind parameters.
const sqlInBatchSize = 80

type publicProfileRow struct {
	ReleaseID            string    `gorm:"column:release_id"`
	UUID                 string    `gorm:"column:uuid"`
	Name                 string    `gorm:"column:name"`
	TeamID               string    `gorm:"column:team_id"`
	TeamName             string    `gorm:"column:team_name"`
	AppIDName            string    `gorm:"column:app_id_name"`
	AppIDPrefix          string    `gorm:"column:app_id_prefix"`
	BundleID             string    `gorm:"column:bundle_id"`
	Platform             string    `gorm:"column:platform"`
	ProfileType          string    `gorm:"column:profile_type"`
	ProvisionsAllDevices bool      `gorm:"column:provisions_all_devices"`
	CreationDate         time.Time `gorm:"column:creation_date"`
	ExpirationDate       time.Time `gorm:"column:expiration_date"`
	DeviceCount          int       `gorm:"column:device_count"`
}

const (
	publicProfileScalarCols = "release_id, COALESCE(uuid,''), COALESCE(name,''), COALESCE(team_id,''), COALESCE(team_name,''), " +
		"COALESCE(app_id_name,''), COALESCE(app_id_prefix,''), COALESCE(bundle_id,''), COALESCE(platform,''), COALESCE(profile_type,''), " +
		"COALESCE(provisions_all_devices,FALSE), creation_date, expiration_date, "

	publicProfilePostgresSelectSQL = publicProfileScalarCols + "COALESCE(provisioned_devices, '')"

	publicProfileFastSelectSQL = publicProfileScalarCols +
		"CASE WHEN provisioned_devices IS NOT NULL AND provisioned_devices <> '' AND (SUBSTR(provisioned_devices, 1, 1) = '[' OR SUBSTR(LTRIM(provisioned_devices, ' ' || char(9, 10, 13)), 1, 1) = '[') " +
		"THEN COALESCE(json_array_length(provisioned_devices), 0) ELSE -1 END AS device_count"

	publicProfileSafeSelectSQL = publicProfileScalarCols +
		"CASE WHEN provisioned_devices IS NOT NULL AND provisioned_devices <> '' AND (SUBSTR(provisioned_devices, 1, 1) = '[' OR SUBSTR(LTRIM(provisioned_devices, ' ' || char(9, 10, 13)), 1, 1) = '[') AND json_valid(provisioned_devices) " +
		"THEN COALESCE(json_array_length(provisioned_devices), 0) ELSE -1 END AS device_count"
)

type flexTime struct {
	t time.Time
}

func (ft *flexTime) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		ft.t = time.Time{}
		return nil
	case time.Time:
		ft.t = v
		return nil
	case []byte:
		return ft.parseString(string(v))
	case string:
		return ft.parseString(v)
	default:
		return fmt.Errorf("unsupported time scan type %T", src)
	}
}

func (ft *flexTime) parseString(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		ft.t = time.Time{}
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, s); err == nil {
			ft.t = parsed
			return nil
		}
	}
	return fmt.Errorf("cannot parse time %q", s)
}

type provisioningProfilePayload struct {
	UUID                 string          `json:"uuid"`
	Name                 string          `json:"name"`
	TeamID               string          `json:"team_id"`
	TeamName             string          `json:"team_name"`
	AppIDName            string          `json:"app_id_name"`
	AppIDPrefix          string          `json:"app_id_prefix"`
	BundleID             string          `json:"bundle_id"`
	Platform             string          `json:"platform"`
	ProfileType          string          `json:"profile_type"`
	ProvisionsAllDevices bool            `json:"provisions_all_devices"`
	CreationDate         time.Time       `json:"creation_date"`
	ExpirationDate       time.Time       `json:"expiration_date"`
	Certificates         json.RawMessage `json:"certificates,omitempty"`
	ProvisionedDevices   json.RawMessage `json:"provisioned_devices,omitempty"`
	DeviceCount          *int            `json:"device_count,omitempty"`
	Entitlements         json.RawMessage `json:"entitlements,omitempty"`
}

func loadProfilesByIDsErr(db *gorm.DB, relIDs []string) (map[string]store.ProvisioningProfile, error) {
	out := make(map[string]store.ProvisioningProfile, len(relIDs))
	if len(relIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(relIDs); start += sqlInBatchSize {
		end := start + sqlInBatchSize
		if end > len(relIDs) {
			end = len(relIDs)
		}
		var batch []store.ProvisioningProfile
		if err := db.Where("release_id IN ?", relIDs[start:end]).Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, p := range batch {
			out[p.ReleaseID] = p
		}
	}
	return out, nil
}

func loadProfilesByIDs(db *gorm.DB, relIDs []string) map[string]store.ProvisioningProfile {
	out, err := loadProfilesByIDsErr(db, relIDs)
	if err != nil {
		return map[string]store.ProvisioningProfile{}
	}
	return out
}

// loadPublicProfilesByIDs fetches only scalar provisioning profile fields and
// SQL-computed device_count for public install pages, avoiding transferring
// multi-megabyte provisioned_devices, certificates, and entitlements blobs.
func loadPublicProfilesByIDs(db *gorm.DB, relIDs []string) (map[string]publicProfileRow, error) {
	out := make(map[string]publicProfileRow, len(relIDs))
	if len(relIDs) == 0 {
		return out, nil
	}
	if store.IsPostgresDB(db) {
		for start := 0; start < len(relIDs); start += sqlInBatchSize {
			end := start + sqlInBatchSize
			if end > len(relIDs) {
				end = len(relIDs)
			}
			rows, err := db.Model(&store.ProvisioningProfile{}).
				Select(publicProfilePostgresSelectSQL).
				Where("release_id IN ?", relIDs[start:end]).
				Rows()
			if err != nil {
				return nil, err
			}
			var p publicProfileRow
			var createdAt, expiresAt flexTime
			var rawDevices string
			for rows.Next() {
				if err := rows.Scan(
					&p.ReleaseID, &p.UUID, &p.Name, &p.TeamID, &p.TeamName,
					&p.AppIDName, &p.AppIDPrefix, &p.BundleID, &p.Platform, &p.ProfileType,
					&p.ProvisionsAllDevices, &createdAt, &expiresAt, &rawDevices,
				); err != nil {
					_ = rows.Close()
					return nil, err
				}
				p.CreationDate = createdAt.t
				p.ExpirationDate = expiresAt.t
				p.DeviceCount = countPublicProfileDevices(rawDevices)
				out[p.ReleaseID] = p
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
		}
		return out, nil
	}
	scanBatch := func(selectSQL string, chunk []string) error {
		rows, err := db.Model(&store.ProvisioningProfile{}).
			Select(selectSQL).
			Where("release_id IN ?", chunk).
			Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var p publicProfileRow
		var createdAt, expiresAt flexTime
		for rows.Next() {
			if err := rows.Scan(
				&p.ReleaseID, &p.UUID, &p.Name, &p.TeamID, &p.TeamName,
				&p.AppIDName, &p.AppIDPrefix, &p.BundleID, &p.Platform, &p.ProfileType,
				&p.ProvisionsAllDevices, &createdAt, &expiresAt, &p.DeviceCount,
			); err != nil {
				return err
			}
			p.CreationDate = createdAt.t
			p.ExpirationDate = expiresAt.t
			out[p.ReleaseID] = p
		}
		return rows.Err()
	}
	for start := 0; start < len(relIDs); start += sqlInBatchSize {
		end := start + sqlInBatchSize
		if end > len(relIDs) {
			end = len(relIDs)
		}
		chunk := relIDs[start:end]
		if err := scanBatch(publicProfileFastSelectSQL, chunk); err != nil {
			// Fall back to json_valid-guarded SQL if a row contains malformed JSON starting with '['.
			if safeErr := scanBatch(publicProfileSafeSelectSQL, chunk); safeErr != nil {
				return nil, safeErr
			}
		}
	}
	return out, nil
}

func loadProfilesForReleases(db *gorm.DB, isIOS bool, rels []store.Release) map[string]store.ProvisioningProfile {
	if !isIOS || len(rels) == 0 {
		return map[string]store.ProvisioningProfile{}
	}
	ids := make([]string, len(rels))
	for i, r := range rels {
		ids[i] = r.ID
	}
	return loadProfilesByIDs(db, ids)
}

var jsonStrSafe [256]bool

func init() {
	for i := 0x20; i < 256; i++ {
		jsonStrSafe[i] = true
	}
	jsonStrSafe['"'] = false
	jsonStrSafe['\\'] = false
}

func skipJSONWS(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func isJSONHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// countPublicProfileDevices counts JSON array elements in provisioned_devices
// without letting malformed text trigger a PostgreSQL json/jsonb parse error,
// returning -1 when empty, non-array, or invalid JSON (matching SQLite's path).
func countPublicProfileDevices(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return -1
	}
	if n, ok := countJSONStringArray(trimmed); ok {
		return n
	}
	var arr []json.RawMessage
	if json.Unmarshal([]byte(trimmed), &arr) == nil {
		return len(arr)
	}
	return -1
}

// countJSONStringArray validates that s is a JSON array of strings (or JSON
// null, matching json.Unmarshal into []string) and returns its element count
// in a single zero-allocation pass.
func countJSONStringArray(s string) (int, bool) {
	n := len(s)
	i := skipJSONWS(s, 0)
	if i >= n {
		return 0, false
	}
	if s[i] == 'n' {
		if i+4 <= n && s[i:i+4] == "null" && skipJSONWS(s, i+4) == n {
			return 0, true
		}
		return 0, false
	}
	if s[i] != '[' {
		return 0, false
	}
	i = skipJSONWS(s, i+1)
	if i >= n {
		return 0, false
	}
	if s[i] == ']' {
		return 0, skipJSONWS(s, i+1) == n
	}
	count := 0
	for {
		if i >= n || s[i] != '"' {
			return 0, false
		}
		i++
		for {
			for i < n && jsonStrSafe[s[i]] {
				i++
			}
			if i >= n {
				return 0, false
			}
			b := s[i]
			if b == '"' {
				i++
				break
			}
			if b == '\\' {
				i++
				if i >= n {
					return 0, false
				}
				switch s[i] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					i++
				case 'u':
					if i+4 >= n || !isJSONHex(s[i+1]) || !isJSONHex(s[i+2]) || !isJSONHex(s[i+3]) || !isJSONHex(s[i+4]) {
						return 0, false
					}
					i += 5
				default:
					return 0, false
				}
				continue
			}
			return 0, false
		}
		count++
		i = skipJSONWS(s, i)
		if i >= n {
			return 0, false
		}
		if s[i] == ',' {
			i = skipJSONWS(s, i+1)
			continue
		}
		if s[i] == ']' {
			return count, skipJSONWS(s, i+1) == n
		}
		return 0, false
	}
}

func formatProvisioningProfile(p store.ProvisioningProfile) provisioningProfilePayload {
	out := provisioningProfilePayload{
		UUID:                 p.UUID,
		Name:                 p.Name,
		TeamID:               p.TeamID,
		TeamName:             p.TeamName,
		AppIDName:            p.AppIDName,
		AppIDPrefix:          p.AppIDPrefix,
		BundleID:             p.BundleID,
		Platform:             p.Platform,
		ProfileType:          p.ProfileType,
		ProvisionsAllDevices: p.ProvisionsAllDevices,
		CreationDate:         p.CreationDate,
		ExpirationDate:       p.ExpirationDate,
	}
	if p.Certificates != "" {
		if raw := []byte(p.Certificates); json.Valid(raw) {
			out.Certificates = raw
		}
	}
	if p.ProvisionedDevices != "" {
		if count, ok := countJSONStringArray(p.ProvisionedDevices); ok {
			out.ProvisionedDevices = json.RawMessage(p.ProvisionedDevices)
			out.DeviceCount = &count
		}
	}
	if p.Entitlements != "" {
		if raw := []byte(p.Entitlements); json.Valid(raw) {
			out.Entitlements = raw
		}
	}
	return out
}
