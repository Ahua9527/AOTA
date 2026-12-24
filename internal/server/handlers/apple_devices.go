package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

var manualUDIDPattern = regexp.MustCompile(`(?i)^(?:[a-f0-9]{8,16}-[a-f0-9]{8,32}|[a-f0-9]{40})$`)

func validManualUDID(udid string) bool {
	return manualUDIDPattern.MatchString(udid)
}

func getAppleClient(db *gorm.DB) (*apple.Client, error) {
	s, ok := getCachedSettings(db)
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	return apple.NewClient(s.AppleKeyID, s.AppleIssuerID, s.ApplePrivateKey, s.AppleTeamID)
}

func safeDeviceName(d store.IOSDevice) string {
	return coalesceFirstNonEmpty(d.DeviceName, apple.ModelName(d.Model), apple.DefaultDeviceName(d.UDID))
}

func registerDeviceWithApple(db *gorm.DB, client *apple.Client, d *store.IOSDevice) (string, string, error) {
	if d.AppleRegistered {
		return d.AppleDeviceID, "Device already registered", nil
	}
	existing, err := client.FindDeviceByUDID(d.UDID)
	if err != nil {
		return "", "", fmt.Errorf("failed to check device: %w", err)
	}
	var appleID string
	if existing != nil {
		appleID = existing.ID
	} else if created, err := client.RegisterDevice(d.UDID, safeDeviceName(*d)); err != nil {
		return "", "", fmt.Errorf("failed to register device: %w", err)
	} else {
		appleID = created.ID
	}
	if err := db.Model(d).Updates(map[string]any{"apple_registered": true, "apple_registered_at": time.Now(), "apple_device_id": appleID}).Error; err != nil {
		return "", "", fmt.Errorf("failed to update device status: %w", err)
	}
	return appleID, "Device registered successfully", nil
}

func AppleStatus(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		s, ok := getCachedSettings(db)
		if !ok {
			okJSON(c, http.StatusOK, gin.H{"configured": false, "connected": false, "message": "Settings not found"})
			return
		}
		if s.AppleKeyID == "" || s.AppleIssuerID == "" || s.ApplePrivateKey == "" {
			okJSON(c, http.StatusOK, gin.H{"configured": false, "connected": false, "message": "Apple API credentials not configured"})
			return
		}
		client, err := apple.NewClient(s.AppleKeyID, s.AppleIssuerID, s.ApplePrivateKey, s.AppleTeamID)
		if err != nil {
			okJSON(c, http.StatusOK, gin.H{"configured": true, "connected": false, "message": "Failed to create client: " + err.Error()})
			return
		}
		if err := client.TestConnection(); err != nil {
			okJSON(c, http.StatusOK, gin.H{"configured": true, "connected": false, "message": "Connection test failed: " + err.Error()})
			return
		}
		okJSON(c, http.StatusOK, gin.H{"configured": true, "connected": true, "message": "Connected successfully"})
	}
}

func AppleListDevices(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		client, err := getAppleClient(db)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "APPLE_NOT_CONFIGURED", "Apple API not configured: "+err.Error())
			return
		}
		devices, err := client.ListDevices()
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "APPLE_API_ERROR", "Failed to list devices: "+err.Error())
			return
		}
		okJSON(c, http.StatusOK, devices)
	}
}

func recordAppleRegisterTelemetry(db *gorm.DB, c *gin.Context, dev store.IOSDevice, appleID string, err error) {
	if db == nil {
		return
	}
	var variantID, appID, releaseID, sessionID string
	var nonce store.UDIDNonce
	if db.Select("variant_id, app_id, release_id, session_id").Where("device_id = ?", dev.ID).Order("created_at desc").Take(&nonce).Error == nil {
		variantID, appID, releaseID, sessionID = nonce.VariantID, nonce.AppID, nonce.ReleaseID, nonce.SessionID
	}
	if variantID == "" {
		var binding store.DeviceAppBinding
		if db.Select("variant_id, app_id").Where("device_id = ? OR LOWER(ud_id) = LOWER(?)", dev.ID, dev.UDID).Order("created_at desc").Take(&binding).Error == nil {
			variantID, appID = binding.VariantID, binding.AppID
		}
	}
	var durationMs int64
	if !dev.CreatedAt.IsZero() {
		durationMs = max(int64(0), time.Since(dev.CreatedAt).Milliseconds())
	}
	ev := store.Event{
		Type:       "apple.register_ok",
		AppID:      appID,
		VariantID:  variantID,
		ReleaseID:  releaseID,
		SessionID:  sessionID,
		DeviceID:   dev.ID,
		Status:     "ok",
		DurationMs: durationMs,
		IP:         c.ClientIP(),
		UA:         c.Request.UserAgent(),
		Ts:         time.Now(),
	}
	if err != nil {
		ev.Type = "apple.register_failed"
		ev.Status = "failed"
		ev.ErrorCode = "APPLE_REGISTER_FAILED"
		ev.Extra = encodeExtraJSON(map[string]any{"error": err.Error(), "device_name": dev.DeviceName, "model": dev.Model})
	} else {
		ev.Extra = encodeExtraJSON(map[string]any{"apple_device_id": appleID, "device_name": dev.DeviceName, "model": dev.Model, "os_version": dev.OSVersion})
	}
	recordTelemetryEvent(db, ev)
}

func RegisterDeviceToApple(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		if id == "" {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "Device ID is required")
			return
		}
		var dev store.IOSDevice
		if db.Where("id = ?", id).First(&dev).Error != nil {
			errJSON(c, http.StatusNotFound, "DEVICE_NOT_FOUND", "Device not found")
			return
		}
		if dev.AppleRegistered {
			okJSON(c, http.StatusOK, gin.H{"message": "Device already registered", "apple_device_id": dev.AppleDeviceID})
			return
		}
		client, err := getAppleClient(db)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "APPLE_NOT_CONFIGURED", "Apple API not configured: "+err.Error())
			return
		}
		appleID, msg, err := registerDeviceWithApple(db, client, &dev)
		recordAppleRegisterTelemetry(db, c, dev, appleID, err)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "APPLE_REGISTER_FAILED", err.Error())
			return
		}
		resigning, jobIDs := resignForNewDevicesWithJobs(db, cfg, []store.IOSDevice{dev})
		for _, jid := range jobIDs {
			appendAsyncJobHeader(c, "resign", jid)
		}
		okJSON(c, http.StatusOK, gin.H{"message": msg, "apple_device_id": appleID, "resigning": resigning})
	}
}

func BatchRegisterDevicesToApple(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			DeviceIDs []string `json:"device_ids"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || len(req.DeviceIDs) == 0 {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "No device IDs provided")
			return
		}
		client, err := getAppleClient(db)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "APPLE_NOT_CONFIGURED", "Apple API not configured: "+err.Error())
			return
		}
		var devs []store.IOSDevice
		db.Where("id IN ?", req.DeviceIDs).Find(&devs)
		byID := make(map[string]store.IOSDevice, len(devs))
		for _, d := range devs {
			byID[d.ID] = d
		}
		results := make([]map[string]any, 0, len(req.DeviceIDs))
		okCount, failCount := 0, 0
		var registered []store.IOSDevice
		for _, id := range req.DeviceIDs {
			res := map[string]any{"device_id": id}
			if dev, exists := byID[id]; !exists {
				res["success"], res["error"] = false, "Device not found"
				failCount++
			} else if appleID, msg, err := registerDeviceWithApple(db, client, &dev); err != nil {
				recordAppleRegisterTelemetry(db, c, dev, "", err)
				res["success"], res["error"] = false, err.Error()
				failCount++
			} else {
				recordAppleRegisterTelemetry(db, c, dev, appleID, nil)
				res["success"], res["message"], res["apple_device_id"] = true, msg, appleID
				okCount++
				registered = append(registered, dev)
			}
			results = append(results, res)
		}
		resigning, jobIDs := resignForNewDevicesWithJobs(db, cfg, registered)
		for _, jid := range jobIDs {
			appendAsyncJobHeader(c, "resign", jid)
		}
		okJSON(c, http.StatusOK, gin.H{"success_count": okCount, "fail_count": failCount, "results": results, "resigning": resigning})
	}
}

// AddIOSDevice creates a device from an administrator-supplied UDID and
// registers it with Apple immediately. An optional variant creates the same
// product binding used by profile enrollment, so automatic re-signing and the
// product notification can target the right install page.
func AddIOSDevice(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			UDID       string `json:"udid"`
			DeviceName string `json:"device_name"`
			VariantID  string `json:"variant_id"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "invalid JSON payload")
			return
		}
		req.UDID, req.DeviceName = strings.TrimSpace(req.UDID), strings.TrimSpace(req.DeviceName)
		if !validManualUDID(req.UDID) {
			errJSON(c, http.StatusBadRequest, "INVALID_UDID", "UDID must be 40 hex characters or 8-16 hex, hyphen, 8-32 hex")
			return
		}
		if !validDeviceName(req.DeviceName) {
			errJSON(c, http.StatusBadRequest, "INVALID_DEVICE_NAME", "device name is required and must be 1 to 128 characters")
			return
		}
		var dev store.IOSDevice
		if err := db.Where("LOWER(ud_id) = LOWER(?)", req.UDID).First(&dev).Error; err == nil {
			errJSON(c, http.StatusConflict, "DEVICE_EXISTS", "this UDID is already registered in AOTA")
			return
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
			return
		}
		if req.VariantID != "" {
			var v store.Variant
			if err := db.Where("id = ? AND platform = ?", req.VariantID, "ios").First(&v).Error; err != nil {
				errJSON(c, http.StatusBadRequest, "INVALID_VARIANT", "iOS variant not found")
				return
			}
		}
		client, err := getAppleClient(db)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "APPLE_NOT_CONFIGURED", "Apple API not configured: "+err.Error())
			return
		}
		now := time.Now()
		dev = store.IOSDevice{ID: "dev_" + randHexN(8), UDID: req.UDID, DeviceName: req.DeviceName, VerifiedAt: &now, LastIP: c.ClientIP()}
		existing, err := client.FindDeviceByUDID(dev.UDID)
		if err != nil {
			errJSON(c, http.StatusBadGateway, "APPLE_REGISTER_FAILED", fmt.Sprintf("failed to check device: %v", err))
			return
		}
		var appleID string
		if existing != nil {
			appleID = existing.ID
		} else if created, err := client.RegisterDevice(dev.UDID, safeDeviceName(dev)); err != nil {
			errJSON(c, http.StatusBadGateway, "APPLE_REGISTER_FAILED", fmt.Sprintf("failed to register device: %v", err))
			return
		} else {
			appleID = created.ID
		}
		regAt := time.Now()
		dev.AppleRegistered = true
		dev.AppleRegisteredAt = &regAt
		dev.AppleDeviceID = appleID
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&dev).Error; err != nil {
				return err
			}
			if req.VariantID != "" {
				b := store.DeviceAppBinding{ID: "bind_" + randHexN(8), UDID: dev.UDID, DeviceID: dev.ID, VariantID: req.VariantID}
				if err := tx.Create(&b).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "could not save device")
			return
		}
		recordAppleRegisterTelemetry(db, c, dev, appleID, nil)
		resigning, jobIDs := resignForNewDevicesWithJobs(db, cfg, []store.IOSDevice{dev})
		for _, jid := range jobIDs {
			appendAsyncJobHeader(c, "resign", jid)
		}
		okJSON(c, http.StatusOK, gin.H{"id": dev.ID, "message": "Device registered successfully", "apple_device_id": appleID, "resigning": resigning})
	}
}
