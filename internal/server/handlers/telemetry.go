package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	telemetrySessionCookie = "aota_sid"
	maxTelemetryScanRows   = 50000
	defaultTelemetryDays   = 30
)

var (
	reTelemetrySession = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	reTelemetryToken   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
)

func normalizeSessionID(raw string) string {
	s := strings.TrimSpace(raw)
	if !reTelemetrySession.MatchString(s) {
		return ""
	}
	return s
}

func sanitizeTelemetryToken(raw string, maxLen int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	if !reTelemetryToken.MatchString(s) {
		var b strings.Builder
		for i := 0; i < len(s) && b.Len() < maxLen; i++ {
			ch := s[i]
			if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
				ch == '.' || ch == '_' || ch == '-' || ch == ':' {
				b.WriteByte(ch)
			}
		}
		return b.String()
	}
	return s
}

func truncateString(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func sessionIDFromContext(c *gin.Context, explicit string) string {
	if sid := normalizeSessionID(explicit); sid != "" {
		return sid
	}
	if c == nil {
		return ""
	}
	if sid := normalizeSessionID(c.Query("sid")); sid != "" {
		return sid
	}
	if tok, err := c.Cookie(telemetrySessionCookie); err == nil {
		if sid := normalizeSessionID(tok); sid != "" {
			return sid
		}
	}
	return ""
}

func withQueryParam(rawURL, key, val string) string {
	if rawURL == "" || key == "" || val == "" {
		return rawURL
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + url.QueryEscape(key) + "=" + url.QueryEscape(val)
}

func encodeExtraJSON(extra map[string]any) string {
	if len(extra) == 0 {
		return ""
	}
	b, err := json.Marshal(extra)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseExtraMap(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw[0] != '{' {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	return m
}

// resolveBoundDeviceID resolves the iOS device ID from the visitor's persistent
// registration cookie (aota_udid_device) without modifying cookies or failing requests.
func resolveBoundDeviceID(db *gorm.DB, c *gin.Context) string {
	if db == nil || c == nil {
		return ""
	}
	tok, err := c.Cookie(registeredDeviceCookie)
	if err != nil || len(tok) != 64 {
		return ""
	}
	hash, now := deviceTokenHash(tok), time.Now()
	var sess store.DeviceSession
	if err := db.Select("device_id").Where("token_hash = ? AND expires_at > ?", hash, now).Take(&sess).Error; err == nil && sess.DeviceID != "" {
		return sess.DeviceID
	}
	var reg store.UDIDNonce
	if err := db.Select("device_id").Where("browser_token_hash = ? AND used = ? AND created_at > ?", hash, true, now.Add(-deviceRegistrationTTL)).Take(&reg).Error; err == nil && reg.DeviceID != "" {
		return reg.DeviceID
	}
	return ""
}

// resolveDeviceIDBySession maps a browser session ID to the most recently enrolled
// iOS device, allowing cookie-less iOS appstored requests (manifest/download) that
// carry ?sid=... to correlate back to the device. When the async telemetry writer
// is active for db, lookup is deferred to the background flusher so hot HTTP
// handlers avoid synchronous SQLite reads.
func resolveDeviceIDBySession(db *gorm.DB, sessionID string) string {
	if db == nil || sessionID == "" {
		return ""
	}
	if asyncTelemetryFor(db) != nil {
		return deferredDeviceIDSentinel
	}
	return resolveDeviceIDBySessionSync(db, sessionID)
}

func resolveDeviceIDBySessionSync(db *gorm.DB, sessionID string) string {
	if db == nil || sessionID == "" {
		return ""
	}
	if devID := lookupDeviceIDBySessionNonce(db, sessionID); devID != "" {
		return devID
	}
	return lookupDeviceIDBySessionEvent(db, sessionID)
}

func lookupDeviceIDBySessionNonce(db *gorm.DB, sessionID string) string {
	var reg store.UDIDNonce
	if err := db.Select("device_id").Where("session_id = ? AND device_id <> ''", sessionID).
		Order("created_at desc").Take(&reg).Error; err == nil && reg.DeviceID != "" {
		return reg.DeviceID
	}
	return ""
}

func lookupDeviceIDBySessionEvent(db *gorm.DB, sessionID string) string {
	var ev store.Event
	if err := db.Select("device_id").Where("session_id = ? AND device_id <> ''", sessionID).
		Order("ts desc").Take(&ev).Error; err == nil && ev.DeviceID != "" {
		return ev.DeviceID
	}
	return ""
}

// resolveSessionIDForDevice finds the most recent browser session linked to a device.
func resolveSessionIDForDevice(db *gorm.DB, deviceID string) string {
	if db == nil || deviceID == "" {
		return ""
	}
	var reg store.UDIDNonce
	if err := db.Select("session_id").Where("device_id = ? AND session_id <> ''", deviceID).
		Order("created_at desc").Take(&reg).Error; err == nil && reg.SessionID != "" {
		return reg.SessionID
	}
	var ev store.Event
	if err := db.Select("session_id").Where("device_id = ? AND session_id <> ''", deviceID).
		Order("ts desc").Take(&ev).Error; err == nil && ev.SessionID != "" {
		return ev.SessionID
	}
	return ""
}

func resolveProductIDForEvent(db *gorm.DB, productID, variantID, releaseID string) string {
	if productID != "" || db == nil {
		return productID
	}
	if variantID == "" && releaseID != "" {
		var rel store.Release
		if db.Select("variant_id").Where("id = ?", releaseID).Take(&rel).Error == nil {
			variantID = rel.VariantID
		}
	}
	if variantID != "" {
		var v store.Variant
		if db.Select("product_id").Where("id = ?", variantID).Take(&v).Error == nil {
			return v.ProductID
		}
	}
	return ""
}

func recordTelemetryEvent(db *gorm.DB, ev store.Event) {
	if db == nil || ev.Type == "" {
		return
	}
	prepared, deferDevice, ok := prepareTelemetryEvent(ev)
	if !ok {
		return
	}
	if w := asyncTelemetryFor(db); w != nil && w.enqueueEvent(prepared, deferDevice) {
		return
	}
	if deferDevice && prepared.DeviceID == "" && prepared.SessionID != "" {
		prepared.DeviceID = resolveDeviceIDBySessionSync(db, prepared.SessionID)
	}
	if prepared.ProductID == "" {
		prepared.ProductID = resolveProductIDForEvent(db, "", prepared.VariantID, prepared.ReleaseID)
	}
	_ = db.Create(&prepared).Error
}

type telemetryFunnelStep struct {
	Key           string  `json:"key"`
	IOSOnly       bool    `json:"ios_only,omitempty"`
	Sessions      int     `json:"sessions"`
	Events        int     `json:"events"`
	RateFromStart float64 `json:"rate_from_start"`
	RateFromPrev  float64 `json:"rate_from_prev"`
}

type telemetryLatencyStat struct {
	Samples  int   `json:"samples"`
	MedianMs int64 `json:"median_ms"`
	P90Ms    int64 `json:"p90_ms"`
}

type telemetryBucket struct {
	Code     string `json:"code"`
	Type     string `json:"type,omitempty"`
	Count    int    `json:"count"`
	Sessions int    `json:"sessions"`
}

type telemetryFeedbackItem struct {
	Ts         time.Time `json:"ts"`
	Code       string    `json:"code"`
	Note       string    `json:"note,omitempty"`
	Phase      string    `json:"phase,omitempty"`
	ProductID  string    `json:"product_id,omitempty"`
	VariantID  string    `json:"variant_id,omitempty"`
	ReleaseID  string    `json:"release_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	DeviceID   string    `json:"device_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	Model      string    `json:"model,omitempty"`
	ModelName  string    `json:"model_name,omitempty"`
	OSVersion  string    `json:"os_version,omitempty"`
	IP         string    `json:"ip,omitempty"`
	UA         string    `json:"ua,omitempty"`
}

type telemetrySessionSummary struct {
	SessionID       string    `json:"session_id,omitempty"`
	DeviceID        string    `json:"device_id,omitempty"`
	DeviceName      string    `json:"device_name,omitempty"`
	Model           string    `json:"model,omitempty"`
	ModelName       string    `json:"model_name,omitempty"`
	OSVersion       string    `json:"os_version,omitempty"`
	ProductID       string    `json:"product_id,omitempty"`
	ProductName     string    `json:"product_name,omitempty"`
	VariantID       string    `json:"variant_id,omitempty"`
	ReleaseID       string    `json:"release_id,omitempty"`
	Platform        string    `json:"platform,omitempty"`
	LastStage       string    `json:"last_stage"`
	Outcome         string    `json:"outcome"` // completed, waiting, blocked, issue, dropped
	DownloadChannel string    `json:"download_channel,omitempty"`
	IssueCode       string    `json:"issue_code,omitempty"`
	RetryCount      int       `json:"retry_count"`
	EventCount      int       `json:"event_count"`
	StartedAt       time.Time `json:"started_at"`
	LastSeenAt      time.Time `json:"last_seen_at"`
	IP              string    `json:"ip,omitempty"`
}

type telemetryDeliveryConfig struct {
	StorageType            string   `json:"storage_type"`
	PrivateS3              bool     `json:"private_s3"`
	S3Bucket               string   `json:"s3_bucket,omitempty"`
	S3PublicURLSet         bool     `json:"s3_public_url_set,omitempty"`
	LANCacheEnabled        bool     `json:"lan_cache_enabled"`
	LANCacheOrigin         string   `json:"lan_cache_origin,omitempty"`
	OfficeNetworksCount    int      `json:"office_networks_count,omitempty"`
	DefaultDownloadSources []string `json:"default_download_sources"`
}

type telemetryUploadRecord struct {
	Ts                 time.Time      `json:"ts"`
	ReleaseID          string         `json:"release_id"`
	ProductID          string         `json:"product_id,omitempty"`
	ProductName        string         `json:"product_name,omitempty"`
	VariantID          string         `json:"variant_id,omitempty"`
	Platform           string         `json:"platform,omitempty"`
	Version            string         `json:"version,omitempty"`
	Build              int64          `json:"build,omitempty"`
	SizeBytes          int64          `json:"size_bytes,omitempty"`
	DurationMs         int64          `json:"duration_ms,omitempty"`
	TransferMs         int64          `json:"transfer_ms,omitempty"`
	SpeedBps           int64          `json:"speed_bps,omitempty"`
	TransferSpeedBps   int64          `json:"transfer_speed_bps,omitempty"`
	UploadChannel      string         `json:"upload_channel"`
	UploadSource       string         `json:"upload_source"`
	UploadMode         string         `json:"upload_mode,omitempty"`
	StorageTarget      string         `json:"storage_target"`
	StorageState       string         `json:"storage_state"`
	S3Synced           bool           `json:"s3_synced,omitempty"`
	S3SyncedAt         *time.Time     `json:"s3_synced_at,omitempty"`
	S3SyncMs           int64          `json:"s3_sync_ms,omitempty"`
	S3SyncSpeedBps     int64          `json:"s3_sync_speed_bps,omitempty"`
	Deleted            bool           `json:"deleted,omitempty"`
	DownloadSources    []string       `json:"download_sources"`
	DownloadsTotal     int            `json:"downloads_total"`
	DownloadsByChannel map[string]int `json:"downloads_by_channel,omitempty"`
	IP                 string         `json:"ip,omitempty"`
}

type telemetrySpeedStat struct {
	Samples   int   `json:"samples"`
	MedianBps int64 `json:"median_bps"`
	P90Bps    int64 `json:"p90_bps"`
	AvgBps    int64 `json:"avg_bps"`
}

type telemetryChannelPerf struct {
	Code     string               `json:"code"`
	Count    int                  `json:"count"`
	Duration telemetryLatencyStat `json:"duration"`
	Speed    telemetrySpeedStat   `json:"speed"`
}

type telemetryUploadsSummary struct {
	Total            int                     `json:"total"`
	S3Synced         int                     `json:"s3_synced"`
	LANOnlyPending   int                     `json:"lan_only_pending"`
	Duration         telemetryLatencyStat    `json:"duration"`
	Speed            telemetrySpeedStat      `json:"speed"`
	S3SyncLatency    telemetryLatencyStat    `json:"s3_sync_latency"`
	S3SyncSpeed      telemetrySpeedStat      `json:"s3_sync_speed"`
	ByChannel        []telemetryBucket       `json:"by_channel"`
	ByChannelPerf    []telemetryChannelPerf  `json:"by_channel_perf"`
	BySource         []telemetryBucket       `json:"by_source"`
	ByStorageTarget  []telemetryBucket       `json:"by_storage_target"`
	ByCurrentStorage []telemetryBucket       `json:"by_current_storage"`
	Recent           []telemetryUploadRecord `json:"recent"`
}

func computeSpeedStat(values []int64) telemetrySpeedStat {
	if len(values) == 0 {
		return telemetrySpeedStat{}
	}
	sorted := append([]int64(nil), values...)
	slices.Sort(sorted)
	n := len(sorted)
	med := sorted[(n-1)/2]
	if n%2 == 0 {
		med = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	p90Idx := int(float64(n-1) * 0.9)
	if p90Idx < 0 {
		p90Idx = 0
	}
	if p90Idx >= n {
		p90Idx = n - 1
	}
	var sum float64
	for _, v := range sorted {
		sum += float64(v)
	}
	return telemetrySpeedStat{
		Samples:   n,
		MedianBps: med,
		P90Bps:    sorted[p90Idx],
		AvgBps:    int64(sum / float64(n)),
	}
}

func int64FromMap(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		if v > 0 {
			return int64(v)
		}
	case int64:
		if v > 0 {
			return v
		}
	case int:
		if v > 0 {
			return int64(v)
		}
	}
	return 0
}

type telemetryDownloadsSummary struct {
	Total     int               `json:"total"`
	ByChannel []telemetryBucket `json:"by_channel"`
}

type telemetryDeliverySummary struct {
	Config    telemetryDeliveryConfig   `json:"config"`
	Uploads   telemetryUploadsSummary   `json:"uploads"`
	Downloads telemetryDownloadsSummary `json:"downloads"`
}

// availableDownloadSources reports every channel from which users can currently
// download rel under the server's active storage and LAN-cache configuration.
func availableDownloadSources(cfg *config.Config, settings store.SystemSettings, rel store.Release) []string {
	if strings.HasPrefix(rel.StoragePath, "s3://") {
		if cfg != nil && cfg.Server.PrivateS3 {
			hasLAN := cfg.Server.LANCache.Origin != "" && lancache.ValidDigest(rel.SHA256)
			if rel.LANOnly {
				if hasLAN {
					return []string{"lan_cache"}
				}
				return []string{}
			}
			out := make([]string, 0, 2)
			if hasLAN {
				out = append(out, "lan_cache")
			}
			if _, err := privateS3Client(settings); err == nil {
				out = append(out, "s3")
			}
			return out
		}
		if strings.TrimSpace(settings.S3PublicURL) != "" {
			return []string{"s3_public"}
		}
		return []string{}
	}
	return []string{"local"}
}

// releaseStorageState summarizes where a release's artifact currently resides.
func releaseStorageState(cfg *config.Config, rel store.Release) string {
	if strings.HasPrefix(rel.StoragePath, "s3://") {
		if rel.LANOnly {
			return "lan_cache_only"
		}
		if cfg != nil && cfg.Server.PrivateS3 && cfg.Server.LANCache.Origin != "" && lancache.ValidDigest(rel.SHA256) {
			return "s3_and_lan_cache"
		}
		return "s3"
	}
	return "local"
}

func defaultDownloadSources(cfg *config.Config, settings store.SystemSettings) []string {
	if settings.StorageType == "s3" {
		if cfg != nil && cfg.Server.PrivateS3 {
			out := make([]string, 0, 2)
			if cfg.Server.LANCache.Origin != "" {
				out = append(out, "lan_cache")
			}
			if _, err := privateS3Client(settings); err == nil {
				out = append(out, "s3")
			}
			return out
		}
		if strings.TrimSpace(settings.S3PublicURL) != "" {
			return []string{"s3_public"}
		}
		return []string{}
	}
	return []string{"local"}
}

func buildDeliveryConfig(cfg *config.Config, settings store.SystemSettings) telemetryDeliveryConfig {
	st := coalesceFirstNonEmpty(strings.ToLower(strings.TrimSpace(settings.StorageType)), "local")
	out := telemetryDeliveryConfig{
		StorageType:            st,
		S3Bucket:               settings.S3Bucket,
		S3PublicURLSet:         strings.TrimSpace(settings.S3PublicURL) != "",
		DefaultDownloadSources: defaultDownloadSources(cfg, settings),
	}
	if cfg != nil {
		out.PrivateS3 = cfg.Server.PrivateS3
		out.LANCacheEnabled = cfg.Server.LANCache.Origin != ""
		out.LANCacheOrigin = cfg.Server.LANCache.Origin
		out.OfficeNetworksCount = len(cfg.Server.LANCache.OfficeNetworks)
	}
	return out
}

func computeLatencyStat(values []int64) telemetryLatencyStat {
	if len(values) == 0 {
		return telemetryLatencyStat{}
	}
	sorted := append([]int64(nil), values...)
	slices.Sort(sorted)
	n := len(sorted)
	med := sorted[(n-1)/2]
	if n%2 == 0 {
		med = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	p90Idx := int(float64(n-1) * 0.9)
	if p90Idx < 0 {
		p90Idx = 0
	}
	if p90Idx >= n {
		p90Idx = n - 1
	}
	return telemetryLatencyStat{Samples: n, MedianMs: med, P90Ms: sorted[p90Idx]}
}

func roundRate(num, den int) float64 {
	if den <= 0 || num <= 0 {
		return 0
	}
	pct := float64(num) * 100.0 / float64(den)
	return float64(int(pct*10+0.5)) / 10.0
}

func telemetryResignDeviceIDs(ev store.Event) []string {
	var out []string
	if ev.DeviceID != "" {
		out = append(out, ev.DeviceID)
	}
	if m := parseExtraMap(ev.Extra); m != nil {
		if raw, ok := m["device_ids"].([]any); ok {
			for _, item := range raw {
				if s, ok := item.(string); ok && s != "" && !slices.Contains(out, s) {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

func resolveTelemetryWindow(c *gin.Context) (fromStr, toStr string, days int, fromTime *time.Time, toTime *time.Time) {
	fromStr = strings.TrimSpace(c.Query("from"))
	toStr = strings.TrimSpace(c.Query("to"))
	if fromStr != "" {
		if t, err := time.Parse("2006-01-02", fromStr); err == nil {
			fromTime = &t
		}
	}
	if toStr != "" {
		if t, err := time.Parse("2006-01-02", toStr); err == nil {
			end := t.Add(24 * time.Hour)
			toTime = &end
		}
	}
	rawDays := strings.TrimSpace(c.Query("days"))
	if fromTime == nil && toTime == nil {
		if strings.EqualFold(rawDays, "all") || rawDays == "0" {
			days = 0
			return
		}
		days = defaultTelemetryDays
		if rawDays != "" {
			if n, err := strconv.Atoi(rawDays); err == nil && n > 0 && n <= 365 {
				days = n
			}
		}
		cutoff := time.Now().AddDate(0, 0, -days)
		fromTime = &cutoff
		fromStr = cutoff.Format("2006-01-02")
	}
	return
}

var automatedTelemetryUATokens = []string{
	"curl/",
	"wget/",
	"httpie/",
	"go-http-client",
	"python-requests",
	"python-urllib",
	"postmanruntime",
	"insomnia/",
	"dingtalkbot",
	"slackbot",
	"twitterbot",
	"facebookexternalhit",
	"telegrambot",
	"linkedinbot",
	"googlebot",
	"bingbot",
	"bytespider",
	"yandexbot",
	"baiduspider",
	"duckduckbot",
	"applebot",
	"headlesschrome",
	"uptime",
}

func isAutomatedTelemetryUA(ua string) bool {
	low := strings.ToLower(strings.TrimSpace(ua))
	if low == "" {
		return false
	}
	for _, tok := range automatedTelemetryUATokens {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

// AdminTelemetrySummary aggregates the full distribution funnel, stage latencies,
// blockers/failures/friction signals, user feedback, delivery channels (upload
// path, storage destination, download sources), and recent user journeys.
func AdminTelemetrySummary(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		qdb := db.WithContext(c.Request.Context())
		settings, _ := getCachedSettings(db)
		deliveryCfg := buildDeliveryConfig(cfg, settings)

		productFilter := strings.TrimSpace(coalesceFirstNonEmpty(c.Query("product_id"), c.Query("product")))
		variantFilter := strings.TrimSpace(c.Query("variant_id"))
		releaseFilter := strings.TrimSpace(c.Query("release_id"))
		platformFilter := strings.ToLower(strings.TrimSpace(c.Query("platform")))
		includeBots := strings.EqualFold(strings.TrimSpace(c.Query("include_bots")), "true") || strings.TrimSpace(c.Query("include_bots")) == "1"
		fromStr, toStr, days, fromTime, toTime := resolveTelemetryWindow(c)

		if productFilter != "" {
			if p, err := findProductForKey(qdb, productFilter); err == nil {
				productFilter = p.ID
			}
		}

		// Load product & variant metadata for filtering and labeling.
		var products []store.Product
		_ = qdb.Select("id, name, slug").Find(&products).Error
		productNames := make(map[string]string, len(products))
		for _, p := range products {
			productNames[p.ID] = p.Name
		}

		var variants []store.Variant
		_ = qdb.Select("id, product_id, platform").Find(&variants).Error
		variantProduct := make(map[string]string, len(variants))
		variantPlatform := make(map[string]string, len(variants))
		var filterVariantIDs []string
		for _, v := range variants {
			variantProduct[v.ID] = v.ProductID
			variantPlatform[v.ID] = strings.ToLower(v.Platform)
			if platformFilter != "" && strings.ToLower(v.Platform) == platformFilter {
				if productFilter == "" || v.ProductID == productFilter {
					filterVariantIDs = append(filterVariantIDs, v.ID)
				}
			}
		}

		if platformFilter != "" && releaseFilter == "" && variantFilter == "" && len(filterVariantIDs) == 0 {
			// No variants match platform filter -> return empty summary cleanly.
			okJSON(c, http.StatusOK, emptyTelemetrySummary(fromStr, toStr, days, platformFilter, deliveryCfg))
			return
		}

		applyScope := func(q *gorm.DB) *gorm.DB {
			if fromTime != nil {
				q = q.Where("ts >= ?", *fromTime)
			}
			if toTime != nil {
				q = q.Where("ts < ?", *toTime)
			}
			if releaseFilter != "" {
				q = q.Where("release_id = ?", releaseFilter)
			} else if variantFilter != "" {
				q = q.Where("variant_id = ?", variantFilter)
			} else if platformFilter != "" {
				q = q.Where("variant_id IN ?", filterVariantIDs)
			} else if productFilter != "" {
				var prodVars []string
				for _, v := range variants {
					if v.ProductID == productFilter {
						prodVars = append(prodVars, v.ID)
					}
				}
				if len(prodVars) > 0 {
					q = q.Where("product_id = ? OR variant_id IN ?", productFilter, prodVars)
				} else {
					q = q.Where("product_id = ?", productFilter)
				}
			}
			return q
		}

		q := applyScope(qdb.Model(&store.Event{}).Where("type NOT IN ?", []string{"upload", "upload.s3_synced"}))

		// Fetch newest rows first when hitting the scan cap, then replay chronologically.
		var rawEvs []store.Event
		if err := q.Order("ts desc, id desc").Limit(maxTelemetryScanRows).Find(&rawEvs).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load telemetry events")
			return
		}
		truncated := len(rawEvs) >= maxTelemetryScanRows
		slices.Reverse(rawEvs)

		filteredBotEvents := 0
		evs := make([]store.Event, 0, len(rawEvs))
		for _, ev := range rawEvs {
			if isAutomatedTelemetryUA(ev.UA) {
				filteredBotEvents++
				if !includeBots {
					continue
				}
			}
			evs = append(evs, ev)
		}

		var uploadEvs []store.Event
		uq := applyScope(qdb.Model(&store.Event{}).Where("type IN ?", []string{"upload", "upload.s3_synced"}))
		if err := uq.Order("ts desc, id desc").Limit(5000).Find(&uploadEvs).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load upload telemetry events")
			return
		}
		slices.Reverse(uploadEvs)

		// Map device IDs to their primary session ID observed in this slice so
		// server-side device events (apple.register_ok, resign) join the same journey.
		deviceToSession := make(map[string]string)
		deviceIDSet := make(map[string]struct{})
		for _, ev := range evs {
			if ev.DeviceID != "" {
				deviceIDSet[ev.DeviceID] = struct{}{}
				if ev.SessionID != "" {
					deviceToSession[ev.DeviceID] = ev.SessionID
				}
			}
			for _, did := range telemetryResignDeviceIDs(ev) {
				deviceIDSet[did] = struct{}{}
			}
		}

		// Load device details for all referenced devices.
		deviceMeta := make(map[string]store.IOSDevice, len(deviceIDSet))
		if len(deviceIDSet) > 0 {
			ids := make([]string, 0, len(deviceIDSet))
			for id := range deviceIDSet {
				ids = append(ids, id)
			}
			var devs []store.IOSDevice
			if qdb.Where("id IN ?", ids).Find(&devs).Error == nil {
				for _, d := range devs {
					deviceMeta[d.ID] = d
				}
			}
		}

		actorFor := func(ev store.Event) string {
			if ev.SessionID != "" {
				return "s:" + ev.SessionID
			}
			if ev.DeviceID != "" {
				if sid := deviceToSession[ev.DeviceID]; sid != "" {
					return "s:" + sid
				}
				return "d:" + ev.DeviceID
			}
			if ev.IP != "" {
				return "ip:" + ev.IP + ":" + coalesceFirstNonEmpty(ev.VariantID, ev.ProductID)
			}
			return "ev:" + strconv.FormatUint(uint64(ev.ID), 10)
		}

		type stepAgg struct {
			events   int
			sessions map[string]struct{}
		}
		stepKeys := []string{
			"page_view", "enroll_start", "udid_bound", "apple_registered",
			"resigned", "install_click", "manifest_fetch", "download_start",
		}
		iosOnlyStep := map[string]bool{
			"enroll_start": true, "udid_bound": true, "apple_registered": true,
			"resigned": true, "manifest_fetch": true,
		}
		steps := make(map[string]*stepAgg, len(stepKeys))
		for _, k := range stepKeys {
			steps[k] = &stepAgg{sessions: map[string]struct{}{}}
		}
		addStep := func(step, actor string) {
			s := steps[step]
			if s == nil {
				return
			}
			s.events++
			s.sessions[actor] = struct{}{}
		}

		type bucketAcc struct {
			typ      string
			count    int
			sessions map[string]struct{}
		}
		blockersAcc := map[string]*bucketAcc{}
		failuresAcc := map[string]*bucketAcc{}
		frictionAcc := map[string]*bucketAcc{}
		feedbackAcc := map[string]*bucketAcc{}
		downloadChannelAcc := map[string]*bucketAcc{}
		releaseDownloads := map[string]map[string]int{}
		downloadsTotal := 0
		addBucket := func(m map[string]*bucketAcc, code, typ, actor string) {
			if code == "" {
				code = "unknown"
			}
			b := m[code]
			if b == nil {
				b = &bucketAcc{typ: typ, sessions: map[string]struct{}{}}
				m[code] = b
			}
			b.count++
			b.sessions[actor] = struct{}{}
		}

		var profileLatencies, approvalLatencies, resignLatencies, installToDownloadLatencies, lanProbeLatencies []int64
		var recentFeedback []telemetryFeedbackItem

		type journeyState struct {
			summary         telemetrySessionSummary
			hasVisit        bool
			hasEnroll       bool
			hasBound        bool
			hasAppleReg     bool
			hasResign       bool
			hasInstallClick bool
			hasManifest     bool
			hasDownload     bool
			hasBlocked      bool
			hasWaiting      bool
			hasFeedback     bool
			hasFailure      bool
			lastInstallAt   time.Time
		}
		journeys := map[string]*journeyState{}
		getJourney := func(actor string, ev store.Event) *journeyState {
			j := journeys[actor]
			if j == nil {
				j = &journeyState{
					summary: telemetrySessionSummary{
						SessionID:  ev.SessionID,
						DeviceID:   ev.DeviceID,
						ProductID:  coalesceFirstNonEmpty(ev.ProductID, variantProduct[ev.VariantID]),
						VariantID:  ev.VariantID,
						ReleaseID:  ev.ReleaseID,
						Platform:   variantPlatform[ev.VariantID],
						StartedAt:  ev.Ts,
						LastSeenAt: ev.Ts,
						IP:         ev.IP,
					},
				}
				journeys[actor] = j
			}
			j.summary.EventCount++
			if ev.Ts.Before(j.summary.StartedAt) {
				j.summary.StartedAt = ev.Ts
			}
			if ev.Ts.After(j.summary.LastSeenAt) {
				j.summary.LastSeenAt = ev.Ts
			}
			if j.summary.SessionID == "" && ev.SessionID != "" {
				j.summary.SessionID = ev.SessionID
			}
			if j.summary.DeviceID == "" && ev.DeviceID != "" {
				j.summary.DeviceID = ev.DeviceID
			}
			if ev.ProductID != "" {
				j.summary.ProductID = ev.ProductID
			} else if j.summary.ProductID == "" && ev.VariantID != "" {
				j.summary.ProductID = variantProduct[ev.VariantID]
			}
			if ev.VariantID != "" {
				j.summary.VariantID = ev.VariantID
				if plat := variantPlatform[ev.VariantID]; plat != "" {
					j.summary.Platform = plat
				}
			}
			if ev.ReleaseID != "" {
				j.summary.ReleaseID = ev.ReleaseID
			}
			if ev.IP != "" {
				j.summary.IP = ev.IP
			}
			return j
		}

		stageRank := func(stage string) int {
			switch {
			case stage == "":
				return 0
			case stage == "page_view":
				return 1
			case strings.HasPrefix(stage, "blocked:"):
				return 2
			case stage == "enroll_start":
				return 3
			case stage == "udid_bound":
				return 4
			case stage == "waiting_approval":
				return 5
			case stage == "waiting_resign":
				return 6
			case stage == "apple_registered":
				return 7
			case stage == "resigned":
				return 8
			case stage == "install_click":
				return 9
			case stage == "manifest_fetch":
				return 10
			case stage == "download_start":
				return 11
			default:
				return 1
			}
		}
		promoteStage := func(j *journeyState, stage string) {
			if stageRank(stage) >= stageRank(j.summary.LastStage) {
				j.summary.LastStage = stage
			}
		}

		for _, ev := range evs {
			actor := actorFor(ev)
			extra := parseExtraMap(ev.Extra)

			// For batch resign events, credit every affected device's journey too.
			if ev.Type == "resign" {
				if ev.DurationMs > 0 {
					resignLatencies = append(resignLatencies, ev.DurationMs)
				}
				dids := telemetryResignDeviceIDs(ev)
				if len(dids) == 0 {
					addStep("resigned", actor)
				} else {
					for _, did := range dids {
						a := "d:" + did
						if sid := deviceToSession[did]; sid != "" {
							a = "s:" + sid
						}
						addStep("resigned", a)
						if j, ok := journeys[a]; ok {
							j.hasResign = true
							promoteStage(j, "resigned")
							if ev.Ts.After(j.summary.LastSeenAt) {
								j.summary.LastSeenAt = ev.Ts
							}
						}
					}
				}
				continue
			}

			j := getJourney(actor, ev)
			if j.summary.Platform == "" && extra != nil {
				if p, ok := extra["platform"].(string); ok && p != "" {
					j.summary.Platform = strings.ToLower(p)
				}
			}

			switch ev.Type {
			case "visit", "page.view":
				addStep("page_view", actor)
				j.hasVisit = true
				promoteStage(j, "page_view")
			case "page.blocked":
				reason := coalesceFirstNonEmpty(ev.ErrorCode, stringFromMap(extra, "reason"))
				addBucket(blockersAcc, reason, ev.Type, actor)
				j.hasBlocked = true
				if j.summary.IssueCode == "" {
					j.summary.IssueCode = reason
				}
				promoteStage(j, "blocked:"+coalesceFirstNonEmpty(reason, "unknown"))
			case "gate.unlock_failed":
				addBucket(failuresAcc, coalesceFirstNonEmpty(ev.ErrorCode, "UNLOCK_FAILED"), ev.Type, actor)
				j.hasFailure = true
			case "bind", "enroll.start", "udid.profile_served":
				addStep("enroll_start", actor)
				j.hasEnroll = true
				promoteStage(j, "enroll_start")
			case "udid.callback_ok", "udid.claim_ok", "device.pending":
				addStep("udid_bound", actor)
				j.hasBound = true
				if ev.Type == "device.pending" {
					j.hasWaiting = true
					promoteStage(j, "waiting_approval")
				} else {
					promoteStage(j, "udid_bound")
				}
				if ev.Type == "udid.callback_ok" && ev.DurationMs > 0 {
					profileLatencies = append(profileLatencies, ev.DurationMs)
				}
			case "udid.callback_failed", "udid.claim_failed":
				code := coalesceFirstNonEmpty(ev.ErrorCode, ev.Type)
				addBucket(failuresAcc, code, ev.Type, actor)
				j.hasFailure = true
				j.summary.IssueCode = code
			case "apple.register_ok":
				addStep("apple_registered", actor)
				j.hasAppleReg = true
				promoteStage(j, "apple_registered")
				if ev.DurationMs > 0 {
					approvalLatencies = append(approvalLatencies, ev.DurationMs)
				}
			case "apple.register_failed":
				code := coalesceFirstNonEmpty(ev.ErrorCode, "APPLE_REGISTER_FAILED")
				addBucket(failuresAcc, code, ev.Type, actor)
				j.hasFailure = true
				j.summary.IssueCode = code
			case "resign_failed":
				code := coalesceFirstNonEmpty(ev.ErrorCode, "SIGNING_FAILED")
				addBucket(failuresAcc, code, ev.Type, actor)
				j.hasFailure = true
				j.summary.IssueCode = code
			case "waiting.entered":
				j.hasWaiting = true
				promoteStage(j, "waiting_resign")
			case "waiting.recheck":
				addBucket(frictionAcc, "waiting_recheck", ev.Type, actor)
				j.summary.RetryCount++
			case "profile.redownload":
				addBucket(frictionAcc, "profile_redownload", ev.Type, actor)
				j.summary.RetryCount++
			case "enroll.skip_direct":
				addBucket(frictionAcc, "enroll_skip_direct", ev.Type, actor)
			case "lan.probe":
				if ev.DurationMs > 0 {
					lanProbeLatencies = append(lanProbeLatencies, ev.DurationMs)
				}
				if ev.Status != "" && ev.Status != "ok" {
					addBucket(frictionAcc, "lan_probe_"+ev.Status, ev.Type, actor)
				}
			case "install", "install.click", "click":
				addStep("install_click", actor)
				j.hasInstallClick = true
				j.lastInstallAt = ev.Ts
				promoteStage(j, "install_click")
			case "install.retry":
				addBucket(frictionAcc, "install_retry", ev.Type, actor)
				j.summary.RetryCount++
			case "install.switch_public":
				addBucket(frictionAcc, "install_switch_public", ev.Type, actor)
				j.summary.RetryCount++
			case "manifest.fetch":
				if ev.Status == "failed" {
					code := coalesceFirstNonEmpty(ev.ErrorCode, "MANIFEST_FAILED")
					addBucket(failuresAcc, code, ev.Type, actor)
					j.hasFailure = true
					j.summary.IssueCode = code
				} else {
					addStep("manifest_fetch", actor)
					j.hasManifest = true
					promoteStage(j, "manifest_fetch")
				}
			case "download":
				addStep("download_start", actor)
				j.hasDownload = true
				promoteStage(j, "download_start")
				dlChannel := coalesceFirstNonEmpty(stringFromMap(extra, "channel"), "unknown")
				addBucket(downloadChannelAcc, dlChannel, ev.Type, actor)
				downloadsTotal++
				j.summary.DownloadChannel = dlChannel
				if ev.ReleaseID != "" {
					if releaseDownloads[ev.ReleaseID] == nil {
						releaseDownloads[ev.ReleaseID] = map[string]int{}
					}
					releaseDownloads[ev.ReleaseID][dlChannel]++
				}
				if !j.lastInstallAt.IsZero() {
					if diff := ev.Ts.Sub(j.lastInstallAt); diff >= 0 && diff <= 15*time.Minute {
						installToDownloadLatencies = append(installToDownloadLatencies, diff.Milliseconds())
					}
					j.lastInstallAt = time.Time{}
				}
			case "download.failed":
				code := coalesceFirstNonEmpty(ev.ErrorCode, "DOWNLOAD_FAILED")
				addBucket(failuresAcc, code, ev.Type, actor)
				j.hasFailure = true
				j.summary.IssueCode = code
			case "install.issue_feedback":
				code := coalesceFirstNonEmpty(ev.ErrorCode, stringFromMap(extra, "code"), "other")
				addBucket(feedbackAcc, code, ev.Type, actor)
				j.hasFeedback = true
				j.summary.IssueCode = code
				item := telemetryFeedbackItem{
					Ts:        ev.Ts,
					Code:      code,
					Note:      stringFromMap(extra, "note"),
					Phase:     stringFromMap(extra, "phase"),
					ProductID: coalesceFirstNonEmpty(ev.ProductID, variantProduct[ev.VariantID]),
					VariantID: ev.VariantID,
					ReleaseID: ev.ReleaseID,
					SessionID: ev.SessionID,
					DeviceID:  ev.DeviceID,
					IP:        ev.IP,
					UA:        ev.UA,
				}
				if d, ok := deviceMeta[ev.DeviceID]; ok {
					item.DeviceName = d.DeviceName
					item.Model = d.Model
					item.ModelName = apple.ModelName(d.Model)
					item.OSVersion = d.OSVersion
				}
				recentFeedback = append(recentFeedback, item)
			}
		}

		// Build ordered funnel steps.
		// Enrollment steps (enroll_start -> udid_bound -> apple_registered -> resigned)
		// form a branch for new iOS devices; install_click compares against page_view
		// because returning devices proceed directly from page_view to install_click.
		nonIOSFilter := platformFilter != "" && platformFilter != "ios"
		funnel := make([]telemetryFunnelStep, 0, len(stepKeys))
		startCount := len(steps["page_view"].sessions)
		for _, k := range stepKeys {
			if nonIOSFilter && iosOnlyStep[k] {
				continue
			}
			s := steps[k]
			cnt := len(s.sessions)
			if startCount == 0 && cnt > 0 {
				startCount = cnt
			}
			var prevDen int
			switch k {
			case "page_view":
				prevDen = cnt
			case "enroll_start", "install_click":
				prevDen = len(steps["page_view"].sessions)
			case "udid_bound":
				prevDen = len(steps["enroll_start"].sessions)
			case "apple_registered":
				prevDen = len(steps["udid_bound"].sessions)
			case "resigned":
				prevDen = len(steps["apple_registered"].sessions)
			case "manifest_fetch":
				prevDen = len(steps["install_click"].sessions)
			case "download_start":
				if !nonIOSFilter && len(steps["manifest_fetch"].sessions) > 0 && len(steps["manifest_fetch"].sessions) >= cnt {
					prevDen = len(steps["manifest_fetch"].sessions)
				} else {
					prevDen = len(steps["install_click"].sessions)
				}
			}
			ratePrev := roundRate(cnt, prevDen)
			if k == "page_view" && cnt > 0 {
				ratePrev = 100.0
			}
			funnel = append(funnel, telemetryFunnelStep{
				Key:           k,
				IOSOnly:       iosOnlyStep[k],
				Sessions:      cnt,
				Events:        s.events,
				RateFromStart: roundRate(cnt, startCount),
				RateFromPrev:  ratePrev,
			})
		}

		// Build recent sessions list sorted by last_seen_at DESC.
		sessions := make([]telemetrySessionSummary, 0, len(journeys))
		for _, j := range journeys {
			s := j.summary
			if s.ProductID != "" {
				s.ProductName = productNames[s.ProductID]
			}
			if d, ok := deviceMeta[s.DeviceID]; ok {
				s.DeviceName = d.DeviceName
				s.Model = d.Model
				s.ModelName = apple.ModelName(d.Model)
				s.OSVersion = d.OSVersion
			}
			switch {
			case j.hasFeedback || j.hasFailure:
				s.Outcome = "issue"
			case j.hasDownload:
				s.Outcome = "completed"
			case j.hasBlocked && !j.hasEnroll && !j.hasInstallClick:
				s.Outcome = "blocked"
			case j.hasWaiting && !j.hasResign && !j.hasDownload:
				s.Outcome = "waiting"
			default:
				s.Outcome = "dropped"
			}
			if s.LastStage == "" {
				s.LastStage = "page_view"
			}
			sessions = append(sessions, s)
		}
		sort.Slice(sessions, func(i, j int) bool {
			return sessions[i].LastSeenAt.After(sessions[j].LastSeenAt)
		})
		if len(sessions) > 30 {
			sessions = sessions[:30]
		}

		// Reverse recent feedback so newest is first and cap to 30.
		slices.Reverse(recentFeedback)
		if len(recentFeedback) > 30 {
			recentFeedback = recentFeedback[:30]
		}

		toBuckets := func(m map[string]*bucketAcc) []telemetryBucket {
			out := make([]telemetryBucket, 0, len(m))
			for code, acc := range m {
				out = append(out, telemetryBucket{
					Code:     code,
					Type:     acc.typ,
					Count:    acc.count,
					Sessions: len(acc.sessions),
				})
			}
			sort.Slice(out, func(i, j int) bool {
				if out[i].Count != out[j].Count {
					return out[i].Count > out[j].Count
				}
				return out[i].Code < out[j].Code
			})
			return out
		}

		feedbackBuckets := toBuckets(feedbackAcc)
		feedbackTotal := 0
		for _, b := range feedbackBuckets {
			feedbackTotal += b.Count
		}

		// Aggregate upload channels, storage targets, S3 sync latency, and live download sources.
		uploadChannelAcc := map[string]*bucketAcc{}
		uploadSourceAcc := map[string]*bucketAcc{}
		uploadStorageTargetAcc := map[string]*bucketAcc{}
		uploadCurrentStorageAcc := map[string]*bucketAcc{}
		syncByRelease := map[string]store.Event{}
		uploadReleaseIDSet := map[string]struct{}{}
		for _, ev := range uploadEvs {
			if ev.ReleaseID != "" {
				uploadReleaseIDSet[ev.ReleaseID] = struct{}{}
			}
			if ev.Type == "upload.s3_synced" && ev.ReleaseID != "" {
				syncByRelease[ev.ReleaseID] = ev
			}
		}
		releaseMeta := map[string]store.Release{}
		if len(uploadReleaseIDSet) > 0 {
			var rels []store.Release
			if qdb.Select("id, variant_id, version, build, size_bytes, sha256, storage_path, lan_only, download_count, created_at").
				Where("id IN ?", mapKeys(uploadReleaseIDSet)).Find(&rels).Error == nil {
				for _, r := range rels {
					releaseMeta[r.ID] = r
				}
			}
		}

		var s3SyncLatencies, s3SyncSpeeds []int64
		for _, ev := range uploadEvs {
			if ev.Type != "upload.s3_synced" {
				continue
			}
			if ev.DurationMs > 0 {
				s3SyncLatencies = append(s3SyncLatencies, ev.DurationMs)
			}
			syncExtra := parseExtraMap(ev.Extra)
			spd := int64FromMap(syncExtra, "s3_sync_speed_bps")
			if spd <= 0 && ev.DurationMs > 0 {
				sz := int64FromMap(syncExtra, "size_bytes")
				if sz <= 0 {
					if rel, ok := releaseMeta[ev.ReleaseID]; ok {
						sz = rel.SizeBytes
					}
				}
				spd = computeSpeedBps(sz, ev.DurationMs)
			}
			if spd > 0 {
				s3SyncSpeeds = append(s3SyncSpeeds, spd)
			}
		}

		uploadsTotal := 0
		s3SyncedCount := 0
		lanOnlyPending := 0
		var uploadDurations, uploadSpeeds []int64
		type chanPerfAcc struct {
			count     int
			durations []int64
			speeds    []int64
		}
		channelPerfAcc := map[string]*chanPerfAcc{}
		recentUploads := make([]telemetryUploadRecord, 0, len(uploadEvs))
		for _, ev := range uploadEvs {
			if ev.Type != "upload" {
				continue
			}
			uploadsTotal++
			extra := parseExtraMap(ev.Extra)
			rel, hasRel := releaseMeta[ev.ReleaseID]

			uploadChannel := stringFromMap(extra, "upload_channel")
			if uploadChannel == "" {
				if hasRel && rel.LANOnly {
					uploadChannel = "lan_cache"
				} else {
					uploadChannel = "unknown"
				}
			}
			uploadSource := coalesceFirstNonEmpty(stringFromMap(extra, "upload_source"), detectUploadSourceFromUA(ev.UA))
			uploadMode := stringFromMap(extra, "upload_mode")

			storageTarget := stringFromMap(extra, "storage_target")
			if storageTarget == "" {
				if hasRel {
					if rel.LANOnly {
						storageTarget = "lan_cache"
					} else if strings.HasPrefix(rel.StoragePath, "s3://") {
						storageTarget = "s3"
					} else {
						storageTarget = "local"
					}
				} else {
					storageTarget = "unknown"
				}
			}

			var storageState string
			var dlSources []string
			var deleted bool
			var version string
			var build, sizeBytes int64
			if hasRel {
				storageState = releaseStorageState(cfg, rel)
				dlSources = availableDownloadSources(cfg, settings, rel)
				version = rel.Version
				build = rel.Build
				sizeBytes = rel.SizeBytes
				if rel.LANOnly {
					lanOnlyPending++
				}
			} else {
				deleted = true
				storageState = "deleted"
				dlSources = []string{}
				sizeBytes = int64FromMap(extra, "size_bytes")
			}

			durMs := ev.DurationMs
			if durMs <= 0 {
				durMs = int64FromMap(extra, "duration_ms")
			}
			transferMs := int64FromMap(extra, "transfer_ms")
			speedBps := int64FromMap(extra, "speed_bps")
			if speedBps <= 0 {
				speedBps = computeSpeedBps(sizeBytes, durMs)
			}
			transferSpeedBps := int64FromMap(extra, "transfer_speed_bps")
			if transferSpeedBps <= 0 {
				transferSpeedBps = computeSpeedBps(sizeBytes, transferMs)
			}

			perf := channelPerfAcc[uploadChannel]
			if perf == nil {
				perf = &chanPerfAcc{}
				channelPerfAcc[uploadChannel] = perf
			}
			perf.count++
			if durMs > 0 {
				uploadDurations = append(uploadDurations, durMs)
				perf.durations = append(perf.durations, durMs)
			}
			if speedBps > 0 {
				uploadSpeeds = append(uploadSpeeds, speedBps)
				perf.speeds = append(perf.speeds, speedBps)
			}

			var s3Synced bool
			var s3SyncedAt *time.Time
			var s3SyncMs, s3SyncSpeedBps int64
			if syncEv, ok := syncByRelease[ev.ReleaseID]; ok {
				s3Synced = true
				ts := syncEv.Ts
				s3SyncedAt = &ts
				s3SyncMs = syncEv.DurationMs
				syncExtra := parseExtraMap(syncEv.Extra)
				s3SyncSpeedBps = int64FromMap(syncExtra, "s3_sync_speed_bps")
				if s3SyncSpeedBps <= 0 {
					s3SyncSpeedBps = computeSpeedBps(sizeBytes, s3SyncMs)
				}
				s3SyncedCount++
			} else if storageTarget == "lan_cache" && hasRel && !rel.LANOnly {
				s3Synced = true
				s3SyncedCount++
			}

			actorKey := coalesceFirstNonEmpty(ev.ReleaseID, "ev:"+strconv.FormatUint(uint64(ev.ID), 10))
			addBucket(uploadChannelAcc, uploadChannel, ev.Type, actorKey)
			addBucket(uploadSourceAcc, uploadSource, ev.Type, actorKey)
			addBucket(uploadStorageTargetAcc, storageTarget, ev.Type, actorKey)
			addBucket(uploadCurrentStorageAcc, storageState, ev.Type, actorKey)

			pid := coalesceFirstNonEmpty(ev.ProductID, variantProduct[ev.VariantID])
			dlByChan := releaseDownloads[ev.ReleaseID]
			dlTotal := 0
			for _, cnt := range dlByChan {
				dlTotal += cnt
			}
			recentUploads = append(recentUploads, telemetryUploadRecord{
				Ts:                 ev.Ts,
				ReleaseID:          ev.ReleaseID,
				ProductID:          pid,
				ProductName:        productNames[pid],
				VariantID:          ev.VariantID,
				Platform:           variantPlatform[ev.VariantID],
				Version:            version,
				Build:              build,
				SizeBytes:          sizeBytes,
				DurationMs:         durMs,
				TransferMs:         transferMs,
				SpeedBps:           speedBps,
				TransferSpeedBps:   transferSpeedBps,
				UploadChannel:      uploadChannel,
				UploadSource:       uploadSource,
				UploadMode:         uploadMode,
				StorageTarget:      storageTarget,
				StorageState:       storageState,
				S3Synced:           s3Synced,
				S3SyncedAt:         s3SyncedAt,
				S3SyncMs:           s3SyncMs,
				S3SyncSpeedBps:     s3SyncSpeedBps,
				Deleted:            deleted,
				DownloadSources:    dlSources,
				DownloadsTotal:     dlTotal,
				DownloadsByChannel: dlByChan,
				IP:                 ev.IP,
			})
		}
		slices.Reverse(recentUploads)
		if len(recentUploads) > 30 {
			recentUploads = recentUploads[:30]
		}

		byChannelBuckets := toBuckets(uploadChannelAcc)
		byChannelPerf := make([]telemetryChannelPerf, 0, len(byChannelBuckets))
		for _, b := range byChannelBuckets {
			p := channelPerfAcc[b.Code]
			if p == nil {
				continue
			}
			byChannelPerf = append(byChannelPerf, telemetryChannelPerf{
				Code:     b.Code,
				Count:    b.Count,
				Duration: computeLatencyStat(p.durations),
				Speed:    computeSpeedStat(p.speeds),
			})
		}

		delivery := telemetryDeliverySummary{
			Config: deliveryCfg,
			Uploads: telemetryUploadsSummary{
				Total:            uploadsTotal,
				S3Synced:         s3SyncedCount,
				LANOnlyPending:   lanOnlyPending,
				Duration:         computeLatencyStat(uploadDurations),
				Speed:            computeSpeedStat(uploadSpeeds),
				S3SyncLatency:    computeLatencyStat(s3SyncLatencies),
				S3SyncSpeed:      computeSpeedStat(s3SyncSpeeds),
				ByChannel:        byChannelBuckets,
				ByChannelPerf:    byChannelPerf,
				BySource:         toBuckets(uploadSourceAcc),
				ByStorageTarget:  toBuckets(uploadStorageTargetAcc),
				ByCurrentStorage: toBuckets(uploadCurrentStorageAcc),
				Recent:           recentUploads,
			},
			Downloads: telemetryDownloadsSummary{
				Total:     downloadsTotal,
				ByChannel: toBuckets(downloadChannelAcc),
			},
		}

		okJSON(c, http.StatusOK, gin.H{
			"window": gin.H{
				"from": fromStr, "to": toStr, "days": days,
				"total_events":        len(evs),
				"total_sessions":      len(journeys),
				"truncated":           truncated,
				"filtered_bot_events": filteredBotEvents,
				"include_bots":        includeBots,
			},
			"funnel": funnel,
			"latencies": gin.H{
				"profile_install":     computeLatencyStat(profileLatencies),
				"admin_approval":      computeLatencyStat(approvalLatencies),
				"resign":              computeLatencyStat(resignLatencies),
				"install_to_download": computeLatencyStat(installToDownloadLatencies),
				"lan_probe":           computeLatencyStat(lanProbeLatencies),
			},
			"blockers": toBuckets(blockersAcc),
			"failures": toBuckets(failuresAcc),
			"friction": toBuckets(frictionAcc),
			"feedback": gin.H{
				"total":   feedbackTotal,
				"by_code": feedbackBuckets,
				"recent":  recentFeedback,
			},
			"delivery":        delivery,
			"recent_sessions": sessions,
		})
	}
}

func emptyTelemetrySummary(fromStr, toStr string, days int, platform string, deliveryCfg telemetryDeliveryConfig) gin.H {
	nonIOS := platform != "" && platform != "ios"
	stepDefs := []struct {
		key     string
		iosOnly bool
	}{
		{"page_view", false}, {"enroll_start", true}, {"udid_bound", true}, {"apple_registered", true},
		{"resigned", true}, {"install_click", false}, {"manifest_fetch", true}, {"download_start", false},
	}
	funnel := make([]telemetryFunnelStep, 0, len(stepDefs))
	for _, s := range stepDefs {
		if nonIOS && s.iosOnly {
			continue
		}
		funnel = append(funnel, telemetryFunnelStep{Key: s.key, IOSOnly: s.iosOnly})
	}
	return gin.H{
		"window": gin.H{"from": fromStr, "to": toStr, "days": days, "total_events": 0, "total_sessions": 0, "truncated": false, "filtered_bot_events": 0, "include_bots": false},
		"funnel": funnel,
		"latencies": gin.H{
			"profile_install":     telemetryLatencyStat{},
			"admin_approval":      telemetryLatencyStat{},
			"resign":              telemetryLatencyStat{},
			"install_to_download": telemetryLatencyStat{},
			"lan_probe":           telemetryLatencyStat{},
		},
		"blockers": []telemetryBucket{},
		"failures": []telemetryBucket{},
		"friction": []telemetryBucket{},
		"feedback": gin.H{"total": 0, "by_code": []telemetryBucket{}, "recent": []telemetryFeedbackItem{}},
		"delivery": telemetryDeliverySummary{
			Config: deliveryCfg,
			Uploads: telemetryUploadsSummary{
				ByChannel:        []telemetryBucket{},
				ByChannelPerf:    []telemetryChannelPerf{},
				BySource:         []telemetryBucket{},
				ByStorageTarget:  []telemetryBucket{},
				ByCurrentStorage: []telemetryBucket{},
				Recent:           []telemetryUploadRecord{},
			},
			Downloads: telemetryDownloadsSummary{
				ByChannel: []telemetryBucket{},
			},
		},
		"recent_sessions": []telemetrySessionSummary{},
	}
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

// AdminTelemetryTrace returns the full chronological timeline for a session_id,
// device_id, or UDID, joining browser events, UDID callbacks, Apple registration,
// resigning, manifest fetches, downloads, and user feedback.
func AdminTelemetryTrace(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		qdb := db.WithContext(c.Request.Context())
		sessionID := normalizeSessionID(c.Query("session_id"))
		deviceID := strings.TrimSpace(c.Query("device_id"))
		udid := strings.TrimSpace(c.Query("udid"))
		limit, _ := parseLimitOffset(c, 200, 500)

		if sessionID == "" && deviceID == "" && udid == "" {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "provide session_id, device_id, or udid")
			return
		}

		var dev store.IOSDevice
		hasDev := false
		if udid != "" {
			if err := qdb.Where("LOWER(ud_id) = LOWER(?)", udid).First(&dev).Error; err == nil {
				hasDev = true
				deviceID = dev.ID
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
				return
			}
		} else if deviceID != "" {
			if err := qdb.Where("id = ?", deviceID).First(&dev).Error; err == nil {
				hasDev = true
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				errJSON(c, http.StatusInternalServerError, "DB", "device lookup failed")
				return
			}
		}

		// If started from session_id, discover linked device_id.
		if deviceID == "" && sessionID != "" {
			if linked := resolveDeviceIDBySessionSync(qdb, sessionID); linked != "" {
				deviceID = linked
				if qdb.Where("id = ?", deviceID).First(&dev).Error == nil {
					hasDev = true
				}
			}
		}

		// Gather all linked session IDs for this device.
		sessionSet := map[string]struct{}{}
		if sessionID != "" {
			sessionSet[sessionID] = struct{}{}
		}
		if deviceID != "" {
			var nonceSids []string
			_ = qdb.Model(&store.UDIDNonce{}).Where("device_id = ? AND session_id <> ''", deviceID).Pluck("session_id", &nonceSids).Error
			for _, s := range nonceSids {
				if ns := normalizeSessionID(s); ns != "" {
					sessionSet[ns] = struct{}{}
				}
			}
			var evSids []string
			_ = qdb.Model(&store.Event{}).Where("device_id = ? AND session_id <> ''", deviceID).Distinct().Pluck("session_id", &evSids).Error
			for _, s := range evSids {
				if ns := normalizeSessionID(s); ns != "" {
					sessionSet[ns] = struct{}{}
				}
			}
		}
		linkedSessions := make([]string, 0, len(sessionSet))
		for s := range sessionSet {
			linkedSessions = append(linkedSessions, s)
		}
		sort.Strings(linkedSessions)

		var evs []store.Event
		if len(linkedSessions) > 0 || deviceID != "" {
			q := qdb.Model(&store.Event{})
			switch {
			case len(linkedSessions) > 0 && deviceID != "":
				q = q.Where("session_id IN ? OR device_id = ?", linkedSessions, deviceID)
			case len(linkedSessions) > 0:
				q = q.Where("session_id IN ?", linkedSessions)
			case deviceID != "":
				q = q.Where("device_id = ?", deviceID)
			}
			if err := q.Order("ts desc, id desc").Limit(limit).Find(&evs).Error; err != nil {
				errJSON(c, http.StatusInternalServerError, "DB", "failed to load trace events")
				return
			}
			slices.Reverse(evs)
		}

		// Also include batch resign events whose extra mentions this device_id.
		if deviceID != "" {
			var batchResigns []store.Event
			if qdb.Where("type IN ? AND device_id = '' AND extra LIKE ?", []string{"resign", "resign_failed"}, "%"+deviceID+"%").
				Order("ts desc, id desc").Limit(50).Find(&batchResigns).Error == nil && len(batchResigns) > 0 {
				seen := make(map[uint]bool, len(evs))
				for _, e := range evs {
					seen[e.ID] = true
				}
				for _, e := range batchResigns {
					if !seen[e.ID] && slices.Contains(telemetryResignDeviceIDs(e), deviceID) {
						evs = append(evs, e)
					}
				}
				sort.Slice(evs, func(i, j int) bool {
					if evs[i].Ts.Equal(evs[j].Ts) {
						return evs[i].ID < evs[j].ID
					}
					return evs[i].Ts.Before(evs[j].Ts)
				})
				if len(evs) > limit {
					evs = evs[len(evs)-limit:]
				}
			}
		}

		// Enrich labels for products, variants, and releases referenced in the timeline.
		productIDs, variantIDs, releaseIDs := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
		for _, e := range evs {
			if e.ProductID != "" {
				productIDs[e.ProductID] = struct{}{}
			}
			if e.VariantID != "" {
				variantIDs[e.VariantID] = struct{}{}
			}
			if e.ReleaseID != "" {
				releaseIDs[e.ReleaseID] = struct{}{}
			}
		}
		variantMeta := map[string]store.Variant{}
		if len(variantIDs) > 0 {
			var vs []store.Variant
			_ = qdb.Select("id, product_id, platform, arch, display_name").Where("id IN ?", mapKeys(variantIDs)).Find(&vs).Error
			for _, v := range vs {
				variantMeta[v.ID] = v
				if v.ProductID != "" {
					productIDs[v.ProductID] = struct{}{}
				}
			}
		}
		productNames := map[string]string{}
		if len(productIDs) > 0 {
			var ps []store.Product
			_ = qdb.Select("id, name").Where("id IN ?", mapKeys(productIDs)).Find(&ps).Error
			for _, p := range ps {
				productNames[p.ID] = p.Name
			}
		}
		releaseLabels := map[string]string{}
		if len(releaseIDs) > 0 {
			var rs []store.Release
			_ = qdb.Select("id, version, build").Where("id IN ?", mapKeys(releaseIDs)).Find(&rs).Error
			for _, r := range rs {
				if r.Build > 0 {
					releaseLabels[r.ID] = r.Version + " (" + strconv.FormatInt(r.Build, 10) + ")"
				} else {
					releaseLabels[r.ID] = r.Version
				}
			}
		}

		items := make([]gin.H, 0, len(evs))
		retryCount := 0
		var feedbackCodes []string
		for _, e := range evs {
			pid := e.ProductID
			if pid == "" {
				pid = variantMeta[e.VariantID].ProductID
			}
			if e.Type == "install.retry" || e.Type == "install.switch_public" || e.Type == "profile.redownload" || e.Type == "waiting.recheck" {
				retryCount++
			}
			if e.Type == "install.issue_feedback" && e.ErrorCode != "" && !slices.Contains(feedbackCodes, e.ErrorCode) {
				feedbackCodes = append(feedbackCodes, e.ErrorCode)
			}
			items = append(items, gin.H{
				"id":            e.ID,
				"ts":            e.Ts,
				"type":          e.Type,
				"product_id":    pid,
				"product_name":  productNames[pid],
				"app_id":        e.AppID,
				"variant_id":    e.VariantID,
				"platform":      variantMeta[e.VariantID].Platform,
				"release_id":    e.ReleaseID,
				"release_label": releaseLabels[e.ReleaseID],
				"session_id":    e.SessionID,
				"device_id":     e.DeviceID,
				"status":        e.Status,
				"error_code":    e.ErrorCode,
				"duration_ms":   e.DurationMs,
				"ip":            e.IP,
				"ua":            e.UA,
				"extra":         e.Extra,
			})
		}

		var devPayload any
		if hasDev {
			devPayload = gin.H{
				"id":                  dev.ID,
				"udid":                dev.UDID,
				"device_name":         dev.DeviceName,
				"model":               dev.Model,
				"model_name":          apple.ModelName(dev.Model),
				"os_version":          dev.OSVersion,
				"created_at":          dev.CreatedAt,
				"verified_at":         dev.VerifiedAt,
				"apple_registered":    dev.AppleRegistered,
				"apple_registered_at": dev.AppleRegisteredAt,
				"apple_device_id":     dev.AppleDeviceID,
			}
		}

		var totalDurationMs int64
		if len(evs) >= 2 {
			totalDurationMs = evs[len(evs)-1].Ts.Sub(evs[0].Ts).Milliseconds()
		}

		okJSON(c, http.StatusOK, gin.H{
			"session_id":        sessionID,
			"linked_sessions":   linkedSessions,
			"device":            devPayload,
			"total":             len(items),
			"retry_count":       retryCount,
			"feedback_codes":    feedbackCodes,
			"total_duration_ms": totalDurationMs,
			"events":            items,
		})
	}
}

func mapKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
