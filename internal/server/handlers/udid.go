package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	pendingDeviceCookie       = "aota_udid_pending"
	registeredDeviceCookie    = "aota_udid_device"
	udidClaimParam            = "udid_claim"
	deviceRegistrationTTL     = 365 * 24 * time.Hour
	deviceSessionRefreshAfter = 30 * 24 * time.Hour
	deviceClaimTTL            = 5 * time.Minute
)

var (
	reUDID      = regexp.MustCompile(`(?i)<key>UDID</key>\s*<string>([A-Fa-f0-9-]{4,64})</string>`)
	reProduct   = regexp.MustCompile(`(?i)<key>PRODUCT</key>\s*<string>([^<]+)</string>`)
	reVersion   = regexp.MustCompile(`(?i)<key>VERSION</key>\s*<string>([^<]+)</string>`)
	reDevName   = regexp.MustCompile(`(?i)<key>DEVICE_NAME</key>\s*<string>([^<]+)</string>`)
	reChallenge = regexp.MustCompile(`(?i)<key>CHALLENGE</key>\s*<string>([^<]+)</string>`)
)

func deviceTokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func setDeviceCookie(c *gin.Context, name, value string, age time.Duration) {
	maxAge := int(age.Seconds())
	expires := time.Now().Add(age).UTC()
	if age <= 0 {
		maxAge = -1
		expires = time.Unix(1, 0).UTC()
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Expires:  expires,
		MaxAge:   maxAge,
		Secure:   requestScheme(c.Request) == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func saveDeviceSession(db *gorm.DB, tokenHash, deviceID string, createdAt, expiresAt time.Time) error {
	sess := store.DeviceSession{
		TokenHash: tokenHash,
		DeviceID:  deviceID,
		CreatedAt: createdAt,
		ExpiresAt: expiresAt,
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&sess).Error
}

var errUDIDNonceAlreadyUsed = errors.New("udid nonce already used")

// ConsumeUDIDClaim exchanges the single-use udid_claim parameter from the iOS
// Profile Service 301 redirect for a site-wide persistent aota_udid_device
// cookie on a top-level browser navigation, then redirects to the clean URL
// without udid_claim.
func ConsumeUDIDClaim(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claim := c.Query(udidClaimParam)
		if claim == "" {
			c.Next()
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Referrer-Policy", "no-referrer")
		if len(claim) == 64 {
			now, qdb := time.Now(), db.WithContext(c.Request.Context())
			var sessionToken string
			var claimed store.UDIDNonce
			var claimedProductID string
			err := qdb.Transaction(func(tx *gorm.DB) error {
				var regRow struct {
					store.UDIDNonce
					ProductID string `gorm:"column:product_id"`
				}
				err := tx.Table("ud_id_nonces").
					Select("ud_id_nonces.*, COALESCE(variants.product_id, '') AS product_id").
					Joins("JOIN ios_devices ON ios_devices.id = ud_id_nonces.device_id").
					Joins("LEFT JOIN variants ON variants.id = ud_id_nonces.variant_id").
					Where("ud_id_nonces.claim_token_hash = ? AND ud_id_nonces.used = ? AND ud_id_nonces.claim_used = ? AND ud_id_nonces.claim_expires_at > ?",
						deviceTokenHash(claim), true, false, now).
					Take(&regRow).Error
				if err != nil {
					return err
				}
				reg := regRow.UDIDNonce
				res := tx.Model(&store.UDIDNonce{}).
					Where("nonce = ? AND claim_used = ?", reg.Nonce, false).
					Update("claim_used", true)
				if res.Error != nil || res.RowsAffected == 0 {
					return res.Error
				}
				tok := randHexN(32)
				if err := saveDeviceSession(tx, deviceTokenHash(tok), reg.DeviceID, now, now.Add(deviceRegistrationTTL)); err != nil {
					return err
				}
				sessionToken = tok
				claimed = reg
				claimedProductID = regRow.ProductID
				return nil
			})
			if err == nil && sessionToken != "" {
				setDeviceCookie(c, registeredDeviceCookie, sessionToken, deviceRegistrationTTL)
				setDeviceCookie(c, pendingDeviceCookie, "", -time.Second)
				sid := sessionIDFromContext(c, claimed.SessionID)
				recordTelemetryEvent(qdb, store.Event{
					Type:       "udid.claim_ok",
					ProductID:  claimedProductID,
					AppID:      claimed.AppID,
					VariantID:  claimed.VariantID,
					ReleaseID:  claimed.ReleaseID,
					SessionID:  sid,
					DeviceID:   claimed.DeviceID,
					Status:     "ok",
					DurationMs: max(int64(0), now.Sub(claimed.CreatedAt).Milliseconds()),
					IP:         c.ClientIP(),
					UA:         c.Request.UserAgent(),
					Ts:         now,
				})
			} else {
				// Safari / iOS Settings sometimes replays the one-time claim redirect URL
				// seconds after the first request already succeeded and issued a device cookie.
				// Treat a replay from the already-bound device as idempotent rather than a failure.
				var prev store.UDIDNonce
				alreadyBound := qdb.Select("device_id").
					Where("claim_token_hash = ? AND used = ? AND claim_used = ?", deviceTokenHash(claim), true, true).
					Take(&prev).Error == nil && prev.DeviceID != "" && resolveBoundDeviceID(qdb, c) == prev.DeviceID
				if !alreadyBound {
					recordTelemetryEvent(qdb, store.Event{
						Type:      "udid.claim_failed",
						VariantID: c.Query("variant"),
						ReleaseID: c.Query("r"),
						SessionID: sessionIDFromContext(c, ""),
						Status:    "failed",
						ErrorCode: "INVALID_OR_EXPIRED_CLAIM",
						IP:        c.ClientIP(),
						UA:        c.Request.UserAgent(),
						Extra:     encodeExtraJSON(map[string]any{"path": c.Request.URL.Path}),
						Ts:        now,
					})
				}
			}
		} else {
			recordTelemetryEvent(db.WithContext(c.Request.Context()), store.Event{
				Type:      "udid.claim_failed",
				VariantID: c.Query("variant"),
				ReleaseID: c.Query("r"),
				SessionID: sessionIDFromContext(c, ""),
				Status:    "failed",
				ErrorCode: "MALFORMED_CLAIM",
				IP:        c.ClientIP(),
				UA:        c.Request.UserAgent(),
				Extra:     encodeExtraJSON(map[string]any{"path": c.Request.URL.Path}),
				Ts:        time.Now(),
			})
		}
		q := c.Request.URL.Query()
		q.Del(udidClaimParam)
		target := "/" + strings.TrimLeft(c.Request.URL.Path, "/")
		if encoded := q.Encode(); encoded != "" {
			target += "?" + encoded
		}
		c.Redirect(http.StatusFound, target)
		c.Abort()
	}
}

func UDIDStatus(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		qdb := db.WithContext(c.Request.Context())
		variantID, appID := c.Query("variant"), c.Query("app")
		deviceID, deviceUDID, bound, now := "", "", false, time.Now()

		if token, _ := c.Cookie(pendingDeviceCookie); len(token) == 64 {
			var reg struct {
				DeviceID  string    `gorm:"column:device_id"`
				CreatedAt time.Time `gorm:"column:created_at"`
				UDID      string    `gorm:"column:ud_id"`
			}
			err := qdb.Table("ud_id_nonces").
				Select("ud_id_nonces.device_id, ud_id_nonces.created_at, ios_devices.ud_id").
				Joins("JOIN ios_devices ON ios_devices.id = ud_id_nonces.device_id").
				Where("ud_id_nonces.browser_token_hash = ? AND ud_id_nonces.used = ? AND ud_id_nonces.created_at > ? AND ud_id_nonces.expires_at > ?",
					deviceTokenHash(token), true, now.Add(-deviceRegistrationTTL), now).
				Take(&reg).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
				return
			}
			if err == nil {
				bound, deviceID, deviceUDID = true, reg.DeviceID, reg.UDID
				exp := reg.CreatedAt.Add(deviceRegistrationTTL)
				if err := saveDeviceSession(qdb, deviceTokenHash(token), reg.DeviceID, reg.CreatedAt, exp); err != nil {
					errJSON(c, http.StatusInternalServerError, "DB", "device session save failed")
					return
				}
				setDeviceCookie(c, registeredDeviceCookie, token, time.Until(exp))
				setDeviceCookie(c, pendingDeviceCookie, "", -time.Second)
			}
		}

		if !bound {
			if token, _ := c.Cookie(registeredDeviceCookie); len(token) == 64 {
				hash := deviceTokenHash(token)
				var sess struct {
					DeviceID  string    `gorm:"column:device_id"`
					ExpiresAt time.Time `gorm:"column:expires_at"`
					UDID      string    `gorm:"column:ud_id"`
				}
				err := qdb.Table("device_sessions").
					Select("device_sessions.device_id, device_sessions.expires_at, ios_devices.ud_id").
					Joins("JOIN ios_devices ON ios_devices.id = device_sessions.device_id").
					Where("device_sessions.token_hash = ? AND device_sessions.expires_at > ?", hash, now).
					Take(&sess).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
					return
				}
				if err == nil {
					bound, deviceID, deviceUDID = true, sess.DeviceID, sess.UDID
					if sess.ExpiresAt.Before(now.Add(deviceRegistrationTTL - deviceSessionRefreshAfter)) {
						nextExp := now.Add(deviceRegistrationTTL)
						if qdb.Model(&store.DeviceSession{}).Where("token_hash = ?", hash).Update("expires_at", nextExp).Error == nil {
							setDeviceCookie(c, registeredDeviceCookie, token, deviceRegistrationTTL)
						}
					}
				} else {
					// Backfill persistent cookies created before DeviceSession existed so
					// they survive future deletions of the original product or variant.
					var reg struct {
						DeviceID  string    `gorm:"column:device_id"`
						CreatedAt time.Time `gorm:"column:created_at"`
						UDID      string    `gorm:"column:ud_id"`
					}
					err := qdb.Table("ud_id_nonces").
						Select("ud_id_nonces.device_id, ud_id_nonces.created_at, ios_devices.ud_id").
						Joins("JOIN ios_devices ON ios_devices.id = ud_id_nonces.device_id").
						Where("ud_id_nonces.browser_token_hash = ? AND ud_id_nonces.used = ? AND ud_id_nonces.created_at > ?",
							hash, true, now.Add(-deviceRegistrationTTL)).
						Take(&reg).Error
					if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
						errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
						return
					}
					if err == nil {
						bound, deviceID, deviceUDID = true, reg.DeviceID, reg.UDID
						exp := reg.CreatedAt.Add(deviceRegistrationTTL)
						if exp.Before(now.Add(deviceRegistrationTTL - deviceSessionRefreshAfter)) {
							exp = now.Add(deviceRegistrationTTL)
							setDeviceCookie(c, registeredDeviceCookie, token, deviceRegistrationTTL)
						}
						_ = saveDeviceSession(qdb, hash, reg.DeviceID, reg.CreatedAt, exp)
					}
				}
			}
		}

		if nonce := c.Query("nonce"); !bound && nonce != "" {
			var reg struct {
				DeviceID  string `gorm:"column:device_id"`
				VariantID string `gorm:"column:variant_id"`
				AppID     string `gorm:"column:app_id"`
				UDID      string `gorm:"column:ud_id"`
			}
			err := qdb.Table("ud_id_nonces").
				Select("ud_id_nonces.device_id, ud_id_nonces.variant_id, ud_id_nonces.app_id, COALESCE(ios_devices.ud_id, '') AS ud_id").
				Joins("LEFT JOIN ios_devices ON ios_devices.id = ud_id_nonces.device_id").
				Where("ud_id_nonces.nonce = ? AND ud_id_nonces.used = ? AND ud_id_nonces.expires_at > ? AND (ud_id_nonces.browser_token_hash = '' OR ud_id_nonces.browser_token_hash IS NULL)", nonce, true, now).
				Take(&reg).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
				return
			}
			if err == nil && (variantID == "" || reg.VariantID == variantID) && (appID == "" || reg.AppID == appID) {
				bound, deviceID, deviceUDID = true, reg.DeviceID, reg.UDID
			}
		}
		elig, err := releaseEligibilityWithUDID(qdb, variantID, c.Query("release"), deviceID, deviceUDID)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "eligibility lookup failed")
			return
		}
		okJSON(c, http.StatusOK, gin.H{"bound": bound, "eligibility": elig})
	}
}

func loadCachedElig(db *gorm.DB, variantID, releaseID string) (cachedElig, error) {
	key := "elig:" + variantID + "\x00" + releaseID
	ce, gen, ok := cacheGet[cachedElig](db, key)
	if ok {
		return ce, nil
	}
	var p store.ProvisioningProfile
	err := db.Select("provisioning_profiles.expiration_date, provisioning_profiles.profile_type, provisioning_profiles.provisions_all_devices, provisioning_profiles.provisioned_devices").
		Joins("JOIN releases ON releases.id = provisioning_profiles.release_id").
		Joins("JOIN variants ON variants.id = releases.variant_id").
		Joins("JOIN products ON products.id = variants.product_id").
		Where("releases.id = ? AND releases.variant_id = ? AND variants.published AND products.published", releaseID, variantID).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return cachedElig{}, nil
	}
	if err != nil {
		return cachedElig{}, err
	}
	ce = cachedElig{
		found: true, allDevices: p.ProvisionsAllDevices,
		expiresAt: p.ExpirationDate, storeOnly: p.ProfileType == "app-store" && p.ProvisionedDevices == "",
	}
	if p.ProvisionedDevices != "" {
		var devs []string
		if json.Unmarshal([]byte(p.ProvisionedDevices), &devs) == nil {
			ce.udids = make(map[string]struct{}, len(devs))
			for _, u := range devs {
				ce.udids[strings.ToLower(u)] = struct{}{}
			}
		}
	}
	if ce.udids == nil {
		ce.udids = make(map[string]struct{})
	}
	cachePut(db, key, gen, ce)
	return ce, nil
}

func releaseEligibility(db *gorm.DB, variantID, releaseID, deviceID string) (string, error) {
	return releaseEligibilityWithUDID(db, variantID, releaseID, deviceID, "")
}

func releaseEligibilityWithUDID(db *gorm.DB, variantID, releaseID, deviceID, deviceUDID string) (string, error) {
	if variantID == "" || releaseID == "" {
		return "unknown", nil
	}
	ce, err := loadCachedElig(db, variantID, releaseID)
	if err != nil || !ce.found {
		return "unknown", err
	}
	if ce.storeOnly || (!ce.expiresAt.IsZero() && !time.Now().Before(ce.expiresAt)) {
		return "unavailable", nil
	}
	if ce.allDevices {
		return "eligible", nil
	}
	if deviceUDID == "" {
		if deviceID == "" {
			return "unknown", nil
		}
		var dev store.IOSDevice
		if err := db.Select("ud_id").Where("id = ?", deviceID).First(&dev).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "unknown", nil
			}
			return "", err
		}
		deviceUDID = dev.UDID
	}
	if _, ok := ce.udids[strings.ToLower(deviceUDID)]; ok {
		return "eligible", nil
	}
	return "unavailable", nil
}

func loadUDIDVariantProduct(db *gorm.DB, whereCol, val string) (releaseVariantContext, error) {
	var row struct {
		VID         string  `gorm:"column:v_id"`
		VProductID  string  `gorm:"column:v_product_id"`
		VPlatform   string  `gorm:"column:v_platform"`
		VPublished  bool    `gorm:"column:v_published"`
		VLegacyApp  *string `gorm:"column:v_legacy_app_id"`
		PID         string  `gorm:"column:p_id"`
		PSlug       string  `gorm:"column:p_slug"`
		PPublished  bool    `gorm:"column:p_published"`
		PAccessMode string  `gorm:"column:p_access_mode"`
		PAccessVer  int64   `gorm:"column:p_access_version"`
	}
	err := db.Table("variants").
		Select(`variants.id AS v_id, variants.product_id AS v_product_id, variants.platform AS v_platform,
			variants.published AS v_published, variants.legacy_app_id AS v_legacy_app_id,
			products.id AS p_id, products.slug AS p_slug, products.published AS p_published,
			products.access_mode AS p_access_mode, products.access_version AS p_access_version`).
		Joins("JOIN products ON products.id = variants.product_id").
		Where("variants."+whereCol+" = ?", val).
		Take(&row).Error
	if err != nil {
		return releaseVariantContext{}, err
	}
	return releaseVariantContext{
		Variant: store.Variant{
			ID:          row.VID,
			ProductID:   row.VProductID,
			Platform:    row.VPlatform,
			Published:   row.VPublished,
			LegacyAppID: row.VLegacyApp,
		},
		Product: store.Product{
			ID:            row.PID,
			Slug:          row.PSlug,
			Published:     row.PPublished,
			AccessMode:    row.PAccessMode,
			AccessVersion: row.PAccessVer,
		},
	}, nil
}

func UDIDProfile(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		nonce := randHexN(16)
		primaryDomain := resolvePublicDomains(c, db, cfg).Primary
		org := cfg.GetOrganization()
		if s, ok := getCachedSettings(db); ok && s.Organization != "" {
			org = s.Organization
		}
		appID, variantID := c.Query("app"), c.Query("variant")
		productID := ""
		var (
			ctx    releaseVariantContext
			hasCtx bool
		)
		if variantID == "" && appID != "" {
			if loaded, err := loadUDIDVariantProduct(db, "legacy_app_id", appID); err == nil {
				ctx, hasCtx, variantID = loaded, true, loaded.Variant.ID
			}
		}
		if variantID != "" {
			if !hasCtx {
				loaded, err := loadUDIDVariantProduct(db, "id", variantID)
				if err != nil {
					c.String(http.StatusNotFound, "iOS variant not found")
					return
				}
				ctx = loaded
			}
			if ctx.Variant.Platform != "ios" || !ctx.Variant.Published || !ctx.Product.Published {
				c.String(http.StatusNotFound, "iOS variant not found")
				return
			}
			if !requireFileAccessReadFirst(c, db, ctx.Product) {
				return
			}
			productID = ctx.Product.ID
			appID = ""
			if ctx.Variant.LegacyAppID != nil {
				appID = *ctx.Variant.LegacyAppID
			}
		} else if appID != "" {
			if db.First(&store.App{}, "id = ? AND platform = ? AND published = ?", appID, "ios", true).Error != nil || legacyAppLocked(db, appID) {
				c.String(http.StatusNotFound, "iOS app not found")
				return
			}
		}
		deviceName := strings.TrimSpace(c.Query("name"))
		if !validDeviceName(deviceName) {
			c.String(http.StatusBadRequest, "设备名称须为 1 至 128 个字符，且不能包含控制字符")
			return
		}
		browserToken, now := randHexN(32), time.Now()
		sid := sessionIDFromContext(c, "")
		rec := store.UDIDNonce{
			Nonce: nonce, AppID: appID, VariantID: variantID, ReleaseID: c.Query("release"), DeviceName: deviceName,
			SessionID: sid, BrowserTokenHash: deviceTokenHash(browserToken), CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
		}
		if db.WithContext(c.Request.Context()).Create(&rec).Error != nil {
			c.String(http.StatusInternalServerError, "could not start device registration")
			return
		}
		recordTelemetryEvent(db.WithContext(c.Request.Context()), store.Event{
			Type:      "udid.profile_served",
			ProductID: productID,
			AppID:     appID,
			VariantID: variantID,
			ReleaseID: rec.ReleaseID,
			SessionID: sid,
			Status:    "ok",
			IP:        c.ClientIP(),
			UA:        c.Request.UserAgent(),
			Extra:     encodeExtraJSON(map[string]any{"device_name": deviceName}),
			Ts:        now,
		})
		setDeviceCookie(c, pendingDeviceCookie, browserToken, 10*time.Minute)
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Type", "application/x-apple-aspen-config")
		c.Header("Content-Disposition", `attachment; filename="profile.mobileconfig"`)
		c.String(http.StatusOK, mobileconfig(primaryDomain+"/udid/callback?nonce="+nonce, org, cfg.GetBundleIDPrefix()+".profile-service",
			org+" - Device Registration", "Register this device for app installation on this AOTA site.",
			[]string{"UDID", "PRODUCT", "VERSION", "DEVICE_NAME"}, nonce))
	}
}

type DeviceInfo struct {
	UDID, Product, Version, DeviceName, Challenge string
}

func extractDeviceInfo(s string) DeviceInfo {
	sub := func(re *regexp.Regexp, unesc bool) string {
		if m := re.FindStringSubmatch(s); len(m) > 1 {
			if unesc {
				return html.UnescapeString(m[1])
			}
			return m[1]
		}
		return ""
	}
	return DeviceInfo{
		UDID: sub(reUDID, false), Product: sub(reProduct, true), Version: sub(reVersion, true),
		DeviceName: sub(reDevName, true), Challenge: sub(reChallenge, true),
	}
}

func UDIDCallback(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		nonce, now, qdb := c.Query("nonce"), time.Now(), db.WithContext(c.Request.Context())
		var regRow struct {
			store.UDIDNonce
			VariantProductID string `gorm:"column:variant_product_id"`
			ProductID        string `gorm:"column:product_id"`
			ProductSlug      string `gorm:"column:product_slug"`
		}
		var err error
		if nonce == "" {
			err = gorm.ErrRecordNotFound
		} else {
			err = qdb.Table("ud_id_nonces").
				Select("ud_id_nonces.*, COALESCE(variants.product_id, '') AS variant_product_id, COALESCE(products.id, '') AS product_id, COALESCE(products.slug, '') AS product_slug").
				Joins("LEFT JOIN variants ON variants.id = ud_id_nonces.variant_id").
				Joins("LEFT JOIN products ON products.id = variants.product_id").
				Where("ud_id_nonces.nonce = ? AND ud_id_nonces.expires_at > ?", nonce, now).
				Take(&regRow).Error
		}
		if nonce == "" || errors.Is(err, gorm.ErrRecordNotFound) {
			recordTelemetryEvent(qdb, store.Event{
				Type:      "udid.callback_failed",
				SessionID: sessionIDFromContext(c, ""),
				Status:    "failed",
				ErrorCode: "INVALID_NONCE",
				IP:        c.ClientIP(),
				UA:        c.Request.UserAgent(),
				Extra:     encodeExtraJSON(map[string]any{"nonce_present": nonce != ""}),
				Ts:        now,
			})
			errJSON(c, http.StatusBadRequest, "INVALID_NONCE", "invalid or expired nonce")
			return
		}
		if err != nil {
			c.String(http.StatusInternalServerError, "registration lookup failed")
			return
		}
		reg := regRow.UDIDNonce
		productID := coalesceFirstNonEmpty(regRow.ProductID, regRow.VariantProductID)
		redirectProductKey := coalesceFirstNonEmpty(regRow.ProductSlug, regRow.ProductID)
		// Resolve public domain before the write transaction invalidates dbReadCache.
		primary := resolvePublicDomains(c, qdb, cfg).Primary
		var claimToken string
		if !reg.Used {
			body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
			if err != nil {
				recordTelemetryEvent(qdb, store.Event{
					Type:      "udid.callback_failed",
					ProductID: productID,
					AppID:     reg.AppID,
					VariantID: reg.VariantID,
					ReleaseID: reg.ReleaseID,
					SessionID: reg.SessionID,
					Status:    "failed",
					ErrorCode: "INVALID_PAYLOAD",
					IP:        c.ClientIP(),
					UA:        c.Request.UserAgent(),
					Ts:        now,
				})
				c.String(http.StatusBadRequest, "invalid registration payload")
				return
			}
			info := extractDeviceInfo(string(body))
			if info.UDID == "" {
				recordTelemetryEvent(qdb, store.Event{
					Type:      "udid.callback_failed",
					ProductID: productID,
					AppID:     reg.AppID,
					VariantID: reg.VariantID,
					ReleaseID: reg.ReleaseID,
					SessionID: reg.SessionID,
					Status:    "failed",
					ErrorCode: "UDID_MISSING",
					IP:        c.ClientIP(),
					UA:        c.Request.UserAgent(),
					Ts:        now,
				})
				errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "udid not found")
				return
			}
			if info.Challenge != "" && info.Challenge != nonce {
				recordTelemetryEvent(qdb, store.Event{
					Type:      "udid.callback_failed",
					ProductID: productID,
					AppID:     reg.AppID,
					VariantID: reg.VariantID,
					ReleaseID: reg.ReleaseID,
					SessionID: reg.SessionID,
					Status:    "failed",
					ErrorCode: "CHALLENGE_MISMATCH",
					IP:        c.ClientIP(),
					UA:        c.Request.UserAgent(),
					Ts:        now,
				})
				errJSON(c, http.StatusBadRequest, "INVALID_NONCE", "challenge mismatch")
				return
			}
			if reg.DeviceName != "" {
				info.DeviceName = reg.DeviceName // the name typed on the install page wins over what iOS sends
			}
			if productID == "" && reg.ReleaseID != "" {
				productID = resolveProductIDForEvent(qdb, "", reg.VariantID, reg.ReleaseID)
			}
			var pending *store.IOSDevice // set when an admin should register the device with Apple
			var savedDev store.IOSDevice
			err = qdb.Transaction(func(tx *gorm.DB) error {
				var dev store.IOSDevice
				err := tx.Where("LOWER(ud_id) = LOWER(?)", info.UDID).Take(&dev).Error
				if errors.Is(err, gorm.ErrRecordNotFound) {
					dev = store.IOSDevice{ID: "dev_" + randHexN(8), UDID: info.UDID, DeviceName: info.DeviceName, Model: info.Product, OSVersion: info.Version, VerifiedAt: &now, LastIP: c.ClientIP()}
					if err := tx.Create(&dev).Error; err != nil {
						return err
					}
				} else if err != nil {
					return err
				} else {
					up := map[string]any{"last_ip": c.ClientIP(), "verified_at": now}
					if info.DeviceName != "" {
						up["device_name"] = gorm.Expr("COALESCE(NULLIF(device_name, ''), ?)", info.DeviceName)
					}
					if info.Product != "" {
						up["model"] = info.Product
					}
					if info.Version != "" {
						up["os_version"] = info.Version
					}
					if err := tx.Model(&dev).Updates(up).Error; err != nil {
						return err
					}
					if dev.DeviceName == "" && info.DeviceName != "" {
						dev.DeviceName = info.DeviceName
					}
					if info.Product != "" {
						dev.Model = info.Product
					}
					if info.Version != "" {
						dev.OSVersion = info.Version
					}
				}
				// Atomically claim the nonce and persist device_id + claim token in ONE UPDATE.
				tok := randHexN(32)
				claimExp := now.Add(deviceClaimTTL)
				res := tx.Model(&store.UDIDNonce{}).
					Where("nonce = ? AND used = ?", nonce, false).
					Updates(map[string]any{
						"used":             true,
						"device_id":        dev.ID,
						"claim_token_hash": deviceTokenHash(tok),
						"claim_expires_at": claimExp,
						"claim_used":       false,
					})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected == 0 {
					return errUDIDNonceAlreadyUsed
				}
				if reg.VariantID != "" || reg.AppID != "" {
					q := tx.Where("LOWER(ud_id) = LOWER(?)", info.UDID)
					if reg.VariantID != "" {
						q = q.Where("variant_id = ?", reg.VariantID)
					} else {
						q = q.Where("app_id = ?", reg.AppID)
					}
					var b store.DeviceAppBinding
					bindRes := q.Attrs(store.DeviceAppBinding{ID: "bind_" + randHexN(8), UDID: dev.UDID, DeviceID: dev.ID, AppID: reg.AppID, VariantID: reg.VariantID}).FirstOrCreate(&b)
					if bindRes.Error != nil {
						return bindRes.Error
					}
					if bindRes.RowsAffected > 0 && reg.VariantID != "" && !dev.AppleRegistered {
						pending = &dev
						payload, _ := json.Marshal(map[string]any{"device_id": dev.ID, "udid": dev.UDID, "device_name": dev.DeviceName, "model": dev.Model, "os_version": dev.OSVersion})
						if err := tx.Create(&store.Event{
							Type: "device.pending", ProductID: productID, AppID: reg.AppID, VariantID: reg.VariantID, ReleaseID: reg.ReleaseID,
							SessionID: reg.SessionID, DeviceID: dev.ID, Status: "pending",
							IP: c.ClientIP(), UA: c.Request.UserAgent(), Extra: string(payload), Ts: now,
						}).Error; err != nil {
							return err
						}
					}
				}
				savedDev = dev
				claimToken = tok
				return nil
			})
			if errors.Is(err, errUDIDNonceAlreadyUsed) {
				err = nil
			}
			if err != nil {
				recordTelemetryEvent(qdb, store.Event{
					Type:      "udid.callback_failed",
					ProductID: productID,
					AppID:     reg.AppID,
					VariantID: reg.VariantID,
					ReleaseID: reg.ReleaseID,
					SessionID: reg.SessionID,
					Status:    "failed",
					ErrorCode: "DB_ERROR",
					IP:        c.ClientIP(),
					UA:        c.Request.UserAgent(),
					Ts:        now,
				})
				c.String(http.StatusInternalServerError, "could not save device registration")
				return
			}
			if savedDev.ID != "" {
				recordTelemetryEvent(qdb, store.Event{
					Type:       "udid.callback_ok",
					ProductID:  productID,
					AppID:      reg.AppID,
					VariantID:  reg.VariantID,
					ReleaseID:  reg.ReleaseID,
					SessionID:  reg.SessionID,
					DeviceID:   savedDev.ID,
					Status:     "ok",
					DurationMs: max(int64(0), now.Sub(reg.CreatedAt).Milliseconds()),
					IP:         c.ClientIP(),
					UA:         c.Request.UserAgent(),
					Extra: encodeExtraJSON(map[string]any{
						"device_name":      savedDev.DeviceName,
						"model":            savedDev.Model,
						"os_version":       savedDev.OSVersion,
						"apple_registered": savedDev.AppleRegistered,
					}),
					Ts: now,
				})
			}
			if pending != nil {
				if cfg != nil && cfg.Server.Serverless {
					notifyPendingDevice(db, cfg, reg.VariantID, *pending)
				} else {
					go notifyPendingDevice(db, cfg, reg.VariantID, *pending)
				}
			}
		}
		c.Header("Location", buildUDIDRedirectURLWithProduct(primary, redirectProductKey, reg.VariantID, reg.AppID, reg.ReleaseID, claimToken))
		c.Status(http.StatusMovedPermanently)
		c.Writer.WriteHeaderNow()
	}
}

func generateUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

func loadVariantContextByLegacyAppID(db *gorm.DB, appID string) (releaseVariantContext, error) {
	var v store.Variant
	if err := db.Where("legacy_app_id = ?", appID).First(&v).Error; err != nil {
		return releaseVariantContext{}, err
	}
	var p store.Product
	return releaseVariantContext{Variant: v, Product: p}, db.Where("id = ?", v.ProductID).First(&p).Error
}

func buildUDIDRedirectURL(db *gorm.DB, primary, variantID, appID, releaseID, claimToken string) string {
	productKey := ""
	if variantID != "" {
		if ctx, err := loadUDIDVariantProduct(db, "id", variantID); err == nil {
			productKey = productPathKey(ctx.Product)
		}
	}
	return buildUDIDRedirectURLWithProduct(primary, productKey, variantID, appID, releaseID, claimToken)
}

func buildUDIDRedirectURLWithProduct(primary, productKey, variantID, appID, releaseID, claimToken string) string {
	if variantID != "" && productKey != "" {
		q := url.Values{"udid_bound": {"1"}, "variant": {variantID}}
		if releaseID != "" {
			q.Set("r", releaseID)
		}
		if claimToken != "" {
			q.Set(udidClaimParam, claimToken)
		}
		return primary + "/products/" + productKey + "?" + q.Encode()
	}
	if appID != "" {
		q := url.Values{"udid_bound": {"1"}}
		if claimToken != "" {
			q.Set(udidClaimParam, claimToken)
		}
		return primary + "/apps/" + appID + "?" + q.Encode()
	}
	return primary + "/?udid_bound=1"
}

func mobileconfig(callbackURL, org, payloadID, displayName, desc string, attrs []string, challenge string) string {
	org = coalesceFirstNonEmpty(org, "Device Registration")
	displayName = coalesceFirstNonEmpty(displayName, "Profile Service")
	desc = coalesceFirstNonEmpty(desc, "Install this profile to register your device for app installation.")
	payloadID = coalesceFirstNonEmpty(payloadID, "com.example.profile-service")
	if len(attrs) == 0 {
		attrs = []string{"UDID", "PRODUCT", "VERSION", "DEVICE_NAME", "SERIAL"}
	}
	var attrsXML strings.Builder
	for _, a := range attrs {
		attrsXML.WriteString("\n\t\t<string>" + xmlEscapeText(a) + "</string>")
	}
	challengeXML := ""
	if challenge != "" {
		challengeXML = "\n\t<key>Challenge</key>\n\t<string>" + xmlEscapeText(challenge) + "</string>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>PayloadContent</key><dict><key>URL</key><string>%s</string>%s<key>DeviceAttributes</key><array>%s</array></dict><key>PayloadOrganization</key><string>%s</string><key>PayloadDisplayName</key><string>%s</string><key>PayloadVersion</key><integer>1</integer><key>PayloadUUID</key><string>%s</string><key>PayloadIdentifier</key><string>%s</string><key>PayloadDescription</key><string>%s</string><key>PayloadType</key><string>Profile Service</string></dict></plist>`,
		xmlEscapeText(callbackURL), challengeXML, attrsXML.String(), xmlEscapeText(org), xmlEscapeText(displayName), generateUUID(), xmlEscapeText(payloadID), xmlEscapeText(desc))
}
