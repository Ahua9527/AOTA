package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	maxAppleClientCacheEntries = 8
	batchAppleRegisterWorkers  = 6
	appleRateLimitMaxRetries   = 3
)

var (
	manualUDIDPattern         = regexp.MustCompile(`(?i)^(?:[a-f0-9]{8,16}-[a-f0-9]{8,32}|[a-f0-9]{40})$`)
	appleRateLimitBaseBackoff = 250 * time.Millisecond
)

type cachedAppleClientEntry struct {
	client   *apple.Client
	lastUsed uint64
}

var appleClientCache = struct {
	mu      sync.Mutex
	seq     uint64
	entries map[[32]byte]cachedAppleClientEntry
}{
	entries: make(map[[32]byte]cachedAppleClientEntry, maxAppleClientCacheEntries),
}

func appleClientCacheKey(keyID, issuerID, privateKey, teamID string) [32]byte {
	h := sha256.New()
	var lb [8]byte
	for _, part := range []string{keyID, issuerID, privateKey, teamID} {
		binary.BigEndian.PutUint64(lb[:], uint64(len(part)))
		h.Write(lb[:])
		h.Write([]byte(part))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// getCachedAppleClient returns a reusable *apple.Client keyed by the SHA-256
// digest of its credentials so the client's 20-minute JWT cache and HTTP
// Keep-Alive pool are preserved across requests. Credential changes produce a
// different digest and immediately create a fresh client.
func getCachedAppleClient(keyID, issuerID, privateKey, teamID string) (*apple.Client, error) {
	if keyID == "" || issuerID == "" || privateKey == "" {
		return apple.NewClient(keyID, issuerID, privateKey, teamID)
	}
	key := appleClientCacheKey(keyID, issuerID, privateKey, teamID)

	appleClientCache.mu.Lock()
	if entry, ok := appleClientCache.entries[key]; ok {
		appleClientCache.seq++
		entry.lastUsed = appleClientCache.seq
		appleClientCache.entries[key] = entry
		appleClientCache.mu.Unlock()
		return entry.client, nil
	}
	appleClientCache.mu.Unlock()

	client, err := apple.NewClient(keyID, issuerID, privateKey, teamID)
	if err != nil {
		return nil, err
	}

	appleClientCache.mu.Lock()
	defer appleClientCache.mu.Unlock()
	if entry, ok := appleClientCache.entries[key]; ok {
		appleClientCache.seq++
		entry.lastUsed = appleClientCache.seq
		appleClientCache.entries[key] = entry
		return entry.client, nil
	}
	if len(appleClientCache.entries) >= maxAppleClientCacheEntries {
		var oldestKey [32]byte
		var oldestSeq uint64
		first := true
		for k, v := range appleClientCache.entries {
			if first || v.lastUsed < oldestSeq {
				oldestKey, oldestSeq, first = k, v.lastUsed, false
			}
		}
		delete(appleClientCache.entries, oldestKey)
	}
	appleClientCache.seq++
	appleClientCache.entries[key] = cachedAppleClientEntry{client: client, lastUsed: appleClientCache.seq}
	return client, nil
}

func resetAppleClientCache() {
	appleClientCache.mu.Lock()
	clear(appleClientCache.entries)
	appleClientCache.seq = 0
	appleClientCache.mu.Unlock()
}

func validManualUDID(udid string) bool {
	return manualUDIDPattern.MatchString(udid)
}

func getAppleClient(db *gorm.DB) (*apple.Client, error) {
	s, ok := getCachedSettings(db)
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	return getCachedAppleClient(s.AppleKeyID, s.AppleIssuerID, s.ApplePrivateKey, s.AppleTeamID)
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
		client, err := getCachedAppleClient(s.AppleKeyID, s.AppleIssuerID, s.ApplePrivateKey, s.AppleTeamID)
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
		if dev.ID != "" && db.Select("variant_id, app_id").Where("device_id = ?", dev.ID).Order("created_at desc").Take(&binding).Error == nil {
			variantID, appID = binding.VariantID, binding.AppID
		} else if dev.UDID != "" && db.Select("variant_id, app_id").Where("LOWER(ud_id) = LOWER(?)", dev.UDID).Order("created_at desc").Take(&binding).Error == nil {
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
		resigning := resignForNewDevices(db, cfg, []store.IOSDevice{dev})
		okJSON(c, http.StatusOK, gin.H{"message": msg, "apple_device_id": appleID, "resigning": resigning})
	}
}

func isAppleRateLimitErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *apple.ErrorResponse
	if errors.As(err, &apiErr) {
		for _, e := range apiErr.Errors {
			if strings.TrimSpace(e.Status) == "429" {
				return true
			}
			code := strings.ToUpper(e.Code)
			if strings.Contains(code, "RATE_LIMIT") || strings.Contains(code, "TOO_MANY") {
				return true
			}
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "status 429") || strings.Contains(msg, "too many requests") || strings.Contains(msg, "rate_limit")
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// appleRateController runs Apple API calls concurrently until HTTP 429 is
// observed, then gracefully degrades to serialized paced retries so already
// succeeded devices are preserved and remaining devices recover cleanly.
type appleRateController struct {
	throttled     atomic.Bool
	serialMu      sync.Mutex
	nextAllowedAt time.Time
}

func (rc *appleRateController) do(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if rc.throttled.Load() {
		rc.serialMu.Lock()
		if d := time.Until(rc.nextAllowedAt); d > 0 {
			if !sleepWithContext(ctx, d) {
				rc.serialMu.Unlock()
				return ctx.Err()
			}
		}
		err = fn()
		if err != nil && isAppleRateLimitErr(err) {
			rc.nextAllowedAt = time.Now().Add(appleRateLimitBaseBackoff)
		} else {
			rc.nextAllowedAt = time.Now().Add(appleRateLimitBaseBackoff / 4)
		}
		rc.serialMu.Unlock()
	} else {
		err = fn()
	}
	if err == nil || !isAppleRateLimitErr(err) {
		return err
	}

	rc.throttled.Store(true)
	for attempt := 0; attempt < appleRateLimitMaxRetries; attempt++ {
		backoff := appleRateLimitBaseBackoff << attempt
		rc.serialMu.Lock()
		target := time.Now().Add(backoff)
		if rc.nextAllowedAt.After(target) {
			target = rc.nextAllowedAt
		}
		if d := time.Until(target); d > 0 {
			if !sleepWithContext(ctx, d) {
				rc.serialMu.Unlock()
				return ctx.Err()
			}
		}
		err = fn()
		if err != nil && isAppleRateLimitErr(err) {
			rc.nextAllowedAt = time.Now().Add(backoff)
		} else {
			rc.nextAllowedAt = time.Now().Add(appleRateLimitBaseBackoff / 4)
		}
		rc.serialMu.Unlock()
		if err == nil || !isAppleRateLimitErr(err) {
			return err
		}
	}
	return err
}

type batchAppleOutcome struct {
	appleID string
	err     error
}

type batchAppleTask struct {
	udidKey     string
	dev         store.IOSDevice
	needsLookup bool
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

		// Collect unique unregistered devices so we fetch the team device list
		// once and register only missing UDIDs concurrently.
		hasUnregistered := false
		for _, id := range req.DeviceIDs {
			if dev, exists := byID[id]; exists && !dev.AppleRegistered {
				hasUnregistered = true
				break
			}
		}

		outcomes := make(map[string]batchAppleOutcome)
		if hasUnregistered {
			var existingByUDID map[string]apple.Device
			if listed, listErr := client.ListDevices(); listErr == nil {
				existingByUDID = make(map[string]apple.Device, len(listed))
				for _, d := range listed {
					if key := strings.ToLower(strings.TrimSpace(d.Attributes.UDID)); key != "" {
						existingByUDID[key] = d
					}
				}
			}

			seenUDID := make(map[string]bool)
			var tasks []batchAppleTask
			for _, id := range req.DeviceIDs {
				dev, exists := byID[id]
				if !exists || dev.AppleRegistered {
					continue
				}
				udidKey := strings.ToLower(strings.TrimSpace(dev.UDID))
				if seenUDID[udidKey] {
					continue
				}
				seenUDID[udidKey] = true
				if existingByUDID != nil {
					if existing, found := existingByUDID[udidKey]; found {
						outcomes[udidKey] = batchAppleOutcome{appleID: existing.ID}
						continue
					}
					tasks = append(tasks, batchAppleTask{udidKey: udidKey, dev: dev, needsLookup: false})
				} else {
					tasks = append(tasks, batchAppleTask{udidKey: udidKey, dev: dev, needsLookup: true})
				}
			}

			if len(tasks) > 0 {
				taskResults := make([]batchAppleOutcome, len(tasks))
				workers := min(batchAppleRegisterWorkers, len(tasks))
				ctx := c.Request.Context()
				var rc appleRateController
				var next atomic.Int64
				var wg sync.WaitGroup
				wg.Add(workers)
				for w := 0; w < workers; w++ {
					go func() {
						defer wg.Done()
						for {
							idx := int(next.Add(1) - 1)
							if idx >= len(tasks) {
								return
							}
							t := tasks[idx]
							var appleID string
							var opErr error
							if t.needsLookup {
								var existing *apple.Device
								opErr = rc.do(ctx, func() error {
									var e error
									existing, e = client.FindDeviceByUDID(t.dev.UDID)
									return e
								})
								if opErr != nil {
									taskResults[idx] = batchAppleOutcome{err: fmt.Errorf("failed to check device: %w", opErr)}
									continue
								}
								if existing != nil {
									taskResults[idx] = batchAppleOutcome{appleID: existing.ID}
									continue
								}
							}
							var created *apple.Device
							opErr = rc.do(ctx, func() error {
								var e error
								created, e = client.RegisterDevice(t.dev.UDID, safeDeviceName(t.dev))
								return e
							})
							if opErr != nil {
								taskResults[idx] = batchAppleOutcome{err: fmt.Errorf("failed to register device: %w", opErr)}
								continue
							}
							if created != nil {
								appleID = created.ID
							}
							taskResults[idx] = batchAppleOutcome{appleID: appleID}
						}
					}()
				}
				wg.Wait()
				for i, t := range tasks {
					outcomes[t.udidKey] = taskResults[i]
				}
			}
		}

		// Persist DB updates and record telemetry sequentially on the handler
		// goroutine in request order (safe for SQLite and *gin.Context).
		results := make([]map[string]any, 0, len(req.DeviceIDs))
		okCount, failCount := 0, 0
		var registered []store.IOSDevice
		for _, id := range req.DeviceIDs {
			res := map[string]any{"device_id": id}
			dev, exists := byID[id]
			if !exists {
				res["success"], res["error"] = false, "Device not found"
				failCount++
				results = append(results, res)
				continue
			}
			if dev.AppleRegistered {
				recordAppleRegisterTelemetry(db, c, dev, dev.AppleDeviceID, nil)
				res["success"], res["message"], res["apple_device_id"] = true, "Device already registered", dev.AppleDeviceID
				okCount++
				registered = append(registered, dev)
				results = append(results, res)
				continue
			}
			udidKey := strings.ToLower(strings.TrimSpace(dev.UDID))
			out := outcomes[udidKey]
			if out.err != nil {
				recordAppleRegisterTelemetry(db, c, dev, "", out.err)
				res["success"], res["error"] = false, out.err.Error()
				failCount++
				results = append(results, res)
				continue
			}
			if err := db.Model(&dev).Updates(map[string]any{
				"apple_registered":    true,
				"apple_registered_at": time.Now(),
				"apple_device_id":     out.appleID,
			}).Error; err != nil {
				updateErr := fmt.Errorf("failed to update device status: %w", err)
				recordAppleRegisterTelemetry(db, c, dev, "", updateErr)
				res["success"], res["error"] = false, updateErr.Error()
				failCount++
				results = append(results, res)
				continue
			}
			dev.AppleRegistered = true
			dev.AppleDeviceID = out.appleID
			byID[id] = dev
			recordAppleRegisterTelemetry(db, c, dev, out.appleID, nil)
			res["success"], res["message"], res["apple_device_id"] = true, "Device registered successfully", out.appleID
			okCount++
			registered = append(registered, dev)
			results = append(results, res)
		}
		resigning := resignForNewDevices(db, cfg, registered)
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
		resigning := resignForNewDevices(db, cfg, []store.IOSDevice{dev})
		okJSON(c, http.StatusOK, gin.H{"id": dev.ID, "message": "Device registered successfully", "apple_device_id": appleID, "resigning": resigning})
	}
}
