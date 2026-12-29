package handlers

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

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

func loadProfilesByIDs(db *gorm.DB, relIDs []string) map[string]store.ProvisioningProfile {
	out := make(map[string]store.ProvisioningProfile)
	if len(relIDs) == 0 {
		return out
	}
	var profiles []store.ProvisioningProfile
	db.Where("release_id IN ?", relIDs).Find(&profiles)
	for _, p := range profiles {
		out[p.ReleaseID] = p
	}
	return out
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

func formatProvisioningProfile(p store.ProvisioningProfile) gin.H {
	res := gin.H{
		"uuid": p.UUID, "name": p.Name, "team_id": p.TeamID, "team_name": p.TeamName,
		"app_id_name": p.AppIDName, "app_id_prefix": p.AppIDPrefix, "bundle_id": p.BundleID,
		"platform": p.Platform, "profile_type": p.ProfileType,
		"provisions_all_devices": p.ProvisionsAllDevices, "creation_date": p.CreationDate, "expiration_date": p.ExpirationDate,
	}
	if p.Certificates != "" && json.Valid([]byte(p.Certificates)) {
		res["certificates"] = json.RawMessage(p.Certificates)
	}
	if p.ProvisionedDevices != "" {
		var devices []string
		if json.Unmarshal([]byte(p.ProvisionedDevices), &devices) == nil {
			res["provisioned_devices"], res["device_count"] = devices, len(devices)
		}
	}
	if p.Entitlements != "" && json.Valid([]byte(p.Entitlements)) {
		res["entitlements"] = json.RawMessage(p.Entitlements)
	}
	return res
}
