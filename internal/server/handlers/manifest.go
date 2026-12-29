package handlers

import (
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

const plistURLPrefix = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>items</key><array><dict><key>assets</key><array><dict><key>kind</key><string>software-package</string><key>url</key><string>`

type cachedManifestMeta struct {
	cachedManifest
	accessMode    string
	accessVersion int64
}

type cachedManifestXML struct {
	baseXML []byte
	prefix  []byte
	suffix  []byte
}

func isIOSManifestUA(ua string) bool {
	u := strings.ToLower(ua)
	for _, tok := range []string{"iphone", "ipad", "ipod", "darwin", "cfnetwork", "appstored"} {
		if strings.Contains(u, tok) {
			return true
		}
	}
	return false
}

func loadManifestMeta(db *gorm.DB, releaseID string) cachedManifestMeta {
	cm, gen, ok := cacheGet[cachedManifestMeta](db, "mmeta:"+releaseID)
	if ok {
		return cm
	}
	cm = computeManifestMeta(db, releaseID)
	if cm.status == http.StatusOK {
		cachePut(db, "mmeta:"+releaseID, gen, cm)
	}
	return cm
}

func computeManifestMeta(db *gorm.DB, releaseID string) cachedManifestMeta {
	var row struct {
		ID         string `gorm:"column:id"`
		AppID      string `gorm:"column:app_id"`
		VariantID  string `gorm:"column:variant_id"`
		Version    string `gorm:"column:version"`
		Build      int64  `gorm:"column:build"`
		VID        string `gorm:"column:v_id"`
		VPlatform  string `gorm:"column:v_platform"`
		VIdent     string `gorm:"column:v_identifier"`
		VPublished bool   `gorm:"column:v_published"`
		PID        string `gorm:"column:p_id"`
		PName      string `gorm:"column:p_name"`
		PPublished bool   `gorm:"column:p_published"`
		PAccess    string `gorm:"column:p_access_mode"`
		PAccessVer int64  `gorm:"column:p_access_version"`
		PPBundleID string `gorm:"column:pp_bundle_id"`
	}
	err := db.Table("releases").
		Select(`releases.id, releases.app_id, releases.variant_id, releases.version, releases.build,
			COALESCE(variants.id, '') AS v_id, COALESCE(variants.platform, '') AS v_platform,
			COALESCE(variants.identifier, '') AS v_identifier, COALESCE(variants.published, FALSE) AS v_published,
			COALESCE(products.id, '') AS p_id, COALESCE(products.name, '') AS p_name,
			COALESCE(products.published, FALSE) AS p_published,
			COALESCE(products.access_mode, '') AS p_access_mode, COALESCE(products.access_version, 0) AS p_access_version,
			COALESCE(provisioning_profiles.bundle_id, '') AS pp_bundle_id`).
		Joins("LEFT JOIN variants ON variants.id = releases.variant_id").
		Joins("LEFT JOIN products ON products.id = variants.product_id").
		Joins("LEFT JOIN provisioning_profiles ON provisioning_profiles.release_id = releases.id").
		Where("releases.id = ?", releaseID).
		Take(&row).Error
	if err != nil {
		return cachedManifestMeta{cachedManifest: cachedManifest{status: http.StatusNotFound, errMsg: "not found"}}
	}

	var (
		platform      string
		bundleID      string
		title         string
		productID     string
		accessMode    string
		accessVersion int64
		locked        bool
	)
	if row.VID != "" && row.PID != "" {
		if !row.PPublished || !row.VPublished {
			return cachedManifestMeta{cachedManifest: cachedManifest{status: http.StatusNotFound, errMsg: "variant not published"}}
		}
		platform = row.VPlatform
		bundleID = coalesceFirstNonEmpty(row.VIdent, row.PPBundleID)
		title = row.PName
		productID = row.PID
		accessMode = row.PAccess
		accessVersion = row.PAccessVer
		locked = !isPublicProduct(store.Product{AccessMode: accessMode})
	} else {
		var app store.App
		if row.AppID == "" || db.Where("id = ?", row.AppID).First(&app).Error != nil || !app.Published || legacyAppLocked(db, app.ID) {
			return cachedManifestMeta{cachedManifest: cachedManifest{status: http.StatusNotFound, errMsg: "app not found"}}
		}
		platform = app.Platform
		bundleID = coalesceFirstNonEmpty(app.BundleID, row.PPBundleID)
		title = app.Name
	}
	if !strings.EqualFold(platform, "ios") {
		return cachedManifestMeta{cachedManifest: cachedManifest{status: http.StatusNotFound, errMsg: "not an ios release"}}
	}
	ver := row.Version
	if row.Build > 0 && ver != "" {
		ver = fmt.Sprintf("%s (%d)", row.Version, row.Build)
	}
	return cachedManifestMeta{
		cachedManifest: cachedManifest{
			status:    http.StatusOK,
			relID:     row.ID,
			bundleID:  bundleID,
			version:   ver,
			title:     title,
			productID: productID,
			variantID: row.VariantID,
			appID:     row.AppID,
			locked:    locked,
		},
		accessMode:    accessMode,
		accessVersion: accessVersion,
	}
}

func loadManifestXML(db *gorm.DB, cm cachedManifestMeta, baseDL string) cachedManifestXML {
	xKey := "mxml:" + cm.relID + "\x00" + baseDL
	cx, gen, ok := cacheGet[cachedManifestXML](db, xKey)
	if ok {
		return cx
	}
	prefix := []byte(plistURLPrefix + xmlEscapeText(baseDL))
	suffix := []byte(fmt.Sprintf(`</string></dict></array><key>metadata</key><dict><key>bundle-identifier</key><string>%s</string><key>bundle-version</key><string>%s</string><key>kind</key><string>software</string><key>title</key><string>%s</string></dict></dict></array></dict></plist>`,
		xmlEscapeText(cm.bundleID), xmlEscapeText(cm.version), xmlEscapeText(cm.title)))
	baseXML := make([]byte, len(prefix)+len(suffix))
	copy(baseXML, prefix)
	copy(baseXML[len(prefix):], suffix)
	cx = cachedManifestXML{baseXML: baseXML, prefix: prefix, suffix: suffix}
	cachePut(db, xKey, gen, cx)
	return cx
}

func renderManifestXML(cx cachedManifestXML, baseHasQuery bool, lan, grant, sid string) []byte {
	if lan == "" && grant == "" && sid == "" {
		return cx.baseXML
	}
	escLan := ""
	if lan != "" {
		escLan = url.QueryEscape(lan)
	}
	escGrant := ""
	if grant != "" {
		escGrant = url.QueryEscape(grant)
	}
	escSID := ""
	if sid != "" {
		escSID = url.QueryEscape(sid)
	}
	extraLen := 0
	if escLan != "" {
		extraLen += 5 + len("lan=") + len(escLan)
	}
	if escGrant != "" {
		extraLen += 5 + len("a=") + len(escGrant)
	}
	if escSID != "" {
		extraLen += 5 + len("sid=") + len(escSID)
	}
	out := make([]byte, 0, len(cx.prefix)+extraLen+len(cx.suffix))
	out = append(out, cx.prefix...)
	hasQ := baseHasQuery
	appendParam := func(k, v string) {
		if hasQ {
			out = append(out, "&amp;"...)
		} else {
			out = append(out, '?')
			hasQ = true
		}
		out = append(out, k...)
		out = append(out, '=')
		out = append(out, v...)
	}
	if escLan != "" {
		appendParam("lan", escLan)
	}
	if escGrant != "" {
		appendParam("a", escGrant)
	}
	if escSID != "" {
		appendParam("sid", escSID)
	}
	out = append(out, cx.suffix...)
	return out
}

func manifestExtraJSON(useLAN, locked bool) string {
	switch {
	case locked && useLAN:
		return `{"lan":true,"locked":true}`
	case locked:
		return `{"lan":false,"locked":true}`
	case useLAN:
		return `{"lan":true}`
	default:
		return `{"lan":false}`
	}
}

func IOSManifest(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		cm := loadManifestMeta(db, c.Param("releaseID"))
		if cm.status != http.StatusOK {
			c.String(cm.status, cm.errMsg)
			return
		}
		sid := sessionIDFromContext(c, "")
		devID := resolveBoundDeviceID(db, c)
		if devID == "" && sid != "" {
			devID = resolveDeviceIDBySession(db, sid)
		}
		recordManifest := func(status, errCode, extraJSON string) {
			recordTelemetryEvent(db, store.Event{
				Type:      "manifest.fetch",
				ProductID: cm.productID,
				AppID:     cm.appID,
				VariantID: cm.variantID,
				ReleaseID: cm.relID,
				SessionID: sid,
				DeviceID:  devID,
				Status:    status,
				ErrorCode: errCode,
				IP:        c.ClientIP(),
				UA:        c.Request.UserAgent(),
				Extra:     extraJSON,
			})
		}
		if !isIOSManifestUA(c.Request.UserAgent()) {
			recordManifest("failed", "NON_IOS_UA", "")
			c.String(http.StatusForbidden, "This app is only available on iOS devices")
			return
		}
		c.Header("Cache-Control", "private, no-store")
		baseDL := resolvePublicDomains(c, db, cfg).DownloadBase + "/d/" + cm.relID
		lan := c.Query("lan")
		useLAN := cfg.Server.LANCache.Origin != "" && len(lan) > 0 && len(lan) <= 96 && lan != "probe"
		lanParam := ""
		if useLAN {
			lanParam = lan
		}
		grantParam := ""
		if cm.locked {
			// iOS fetches the IPA without cookies: sign its URL for this visitor.
			// Use cached accessMode/accessVersion to avoid re-querying products,
			// and load the grant key read-first so dbReadCache stays hot.
			p := store.Product{
				ID:            cm.productID,
				Published:     true,
				AccessMode:    cm.accessMode,
				AccessVersion: cm.accessVersion,
			}
			key, err := loadGrantKeyReadFirst(db)
			if err != nil {
				c.String(http.StatusInternalServerError, "could not check access")
				return
			}
			now := time.Now()
			var grant *accessGrant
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
					c.String(http.StatusInternalServerError, "could not check access")
					return
				}
				if valid {
					grant = &g
					break
				}
			}
			if grant == nil {
				recordManifest("failed", "ACCESS_DENIED", "")
				c.String(http.StatusForbidden, "Open the install page to install this app")
				return
			}
			fg := *grant
			if limit := now.Add(fileGrantTTL); fg.Expires.After(limit) {
				fg.Expires = limit
			}
			grantParam = signGrant(key, fg)
		}
		cx := loadManifestXML(db, cm, baseDL)
		xmlBytes := renderManifestXML(cx, strings.Contains(baseDL, "?"), lanParam, grantParam, sid)
		recordManifest("ok", "", manifestExtraJSON(useLAN, cm.locked))
		c.Data(http.StatusOK, "application/xml", xmlBytes)
	}
}

func plistTemplate(downloadURL, bundleID, version, title string) string {
	return fmt.Sprintf(plistURLPrefix+`%s</string></dict></array><key>metadata</key><dict><key>bundle-identifier</key><string>%s</string><key>bundle-version</key><string>%s</string><key>kind</key><string>software</string><key>title</key><string>%s</string></dict></dict></array></dict></plist>`,
		xmlEscapeText(downloadURL), xmlEscapeText(bundleID), xmlEscapeText(version), xmlEscapeText(title))
}
