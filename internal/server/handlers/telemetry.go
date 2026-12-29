package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	telemetrySessionCookie     = "aota_sid"
	maxTelemetryScanRows       = 50000
	defaultTelemetryDays       = 30
	telemetrySummaryCacheTTL   = 12 * time.Second
	telemetrySummaryMaxEntries = 64
	telemetryMetaMaxEntries    = 4096
	telemetrySidMaxEntries     = 4096
)

type scanTime struct {
	Time  time.Time
	Valid bool
}

var scanTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.000Z",
	"2006-01-02T15:04:05",
}

func (st *scanTime) Scan(src any) error {
	st.Time = time.Time{}
	st.Valid = false
	switch v := src.(type) {
	case nil:
		return nil
	case time.Time:
		st.Time = v
		st.Valid = true
		return nil
	case string:
		return st.parseString(v)
	case []byte:
		return st.parseString(string(v))
	default:
		return nil
	}
}

func (st *scanTime) parseString(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range scanTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			st.Time = t
			st.Valid = true
			return nil
		}
	}
	return nil
}

type cachedVariantMeta struct {
	productID string
	platform  string
}

type cachedDeviceToken struct {
	deviceID  string
	expiresAt time.Time
}

type cachedSummaryEntry struct {
	body      []byte
	expiresAt time.Time
}

// telemetryDBCache stores bounded, per-DB telemetry caches isolated from the
// shared dbReadCache entry cap while inheriting its TTL and write invalidation
// generation (including ConfigureDBReadCache(db, 0) disabling).
type telemetryDBCache struct {
	mu        sync.RWMutex
	gen       uint64
	born      time.Time
	varMeta   map[string]cachedVariantMeta
	relVar    map[string]string
	sidDev    map[string]string
	devTok    map[string]cachedDeviceToken
	summaries map[string]cachedSummaryEntry
}

var telemetryCaches sync.Map // *sql.DB -> *telemetryDBCache

func telemetryCacheState(db *gorm.DB) (*telemetryDBCache, *dbReadCache, uint64, time.Duration) {
	if db == nil {
		return nil, nil, 0, 0
	}
	dc := cacheFor(db)
	if dc == nil {
		return nil, nil, 0, 0
	}
	dc.mu.RLock()
	ttl := dc.ttl
	gen := dc.gen
	dc.mu.RUnlock()
	if ttl <= 0 {
		return nil, dc, gen, 0
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil, dc, gen, 0
	}
	if v, ok := telemetryCaches.Load(sqlDB); ok {
		return v.(*telemetryDBCache), dc, gen, ttl
	}
	tc := &telemetryDBCache{gen: gen, born: time.Now()}
	actual, _ := telemetryCaches.LoadOrStore(sqlDB, tc)
	return actual.(*telemetryDBCache), dc, gen, ttl
}

func (tc *telemetryDBCache) resetIfStaleLocked(gen uint64, ttl time.Duration, now time.Time) {
	if tc.gen != gen || now.Sub(tc.born) > ttl {
		tc.gen = gen
		tc.born = now
		tc.varMeta = nil
		tc.relVar = nil
		tc.sidDev = nil
		tc.devTok = nil
		tc.summaries = nil
	}
}

func dcStillAtGen(dc *dbReadCache, gen uint64) bool {
	dc.mu.RLock()
	ok := dc.ttl > 0 && dc.gen == gen
	dc.mu.RUnlock()
	return ok
}

func getCachedTelemetrySummary(db *gorm.DB, key string) ([]byte, *telemetryDBCache, *dbReadCache, uint64, time.Duration, bool) {
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc == nil || ttl <= 0 {
		return nil, nil, dc, gen, 0, false
	}
	now := time.Now()
	tc.mu.RLock()
	if tc.gen == gen && now.Sub(tc.born) <= ttl && tc.summaries != nil {
		if entry, ok := tc.summaries[key]; ok && now.Before(entry.expiresAt) {
			body := entry.body
			tc.mu.RUnlock()
			return body, tc, dc, gen, ttl, true
		}
	}
	tc.mu.RUnlock()
	return nil, tc, dc, gen, ttl, false
}

func putCachedTelemetrySummary(tc *telemetryDBCache, dc *dbReadCache, gen uint64, ttl time.Duration, key string, body []byte) {
	if tc == nil || dc == nil || ttl <= 0 || !dcStillAtGen(dc, gen) {
		return
	}
	sumTTL := telemetrySummaryCacheTTL
	if ttl < sumTTL {
		sumTTL = ttl
	}
	now := time.Now()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.resetIfStaleLocked(gen, ttl, now)
	if tc.summaries == nil {
		tc.summaries = make(map[string]cachedSummaryEntry, 8)
	} else if len(tc.summaries) >= telemetrySummaryMaxEntries {
		for k, v := range tc.summaries {
			if !now.Before(v.expiresAt) {
				delete(tc.summaries, k)
			}
		}
		if len(tc.summaries) >= telemetrySummaryMaxEntries {
			tc.summaries = make(map[string]cachedSummaryEntry, 8)
		}
	}
	tc.summaries[key] = cachedSummaryEntry{body: body, expiresAt: now.Add(sumTTL)}
}

func cacheSessionDevice(db *gorm.DB, sessionID, deviceID string) {
	if sessionID == "" || deviceID == "" {
		return
	}
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc == nil || ttl <= 0 || !dcStillAtGen(dc, gen) {
		return
	}
	now := time.Now()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.resetIfStaleLocked(gen, ttl, now)
	if tc.sidDev == nil || len(tc.sidDev) >= telemetrySidMaxEntries {
		tc.sidDev = make(map[string]string, 64)
	}
	tc.sidDev[sessionID] = deviceID
}

func telemetryInChunkSize(db *gorm.DB) int {
	if store.IsD1DB(db) {
		return 80
	}
	return 400
}

func extraMightHaveKey(raw, quotedKey string) bool {
	if len(raw) < 4 || raw == "{}" {
		return false
	}
	return strings.Contains(raw, quotedKey) || strings.ContainsRune(raw, '\\')
}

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
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc != nil && ttl > 0 {
		tc.mu.RLock()
		if tc.gen == gen && now.Sub(tc.born) <= ttl && tc.devTok != nil {
			if cached, ok := tc.devTok[hash]; ok && (cached.deviceID == "" || now.Before(cached.expiresAt)) {
				tc.mu.RUnlock()
				return cached.deviceID
			}
		}
		tc.mu.RUnlock()
	}

	var resolved string
	var expiresAt time.Time
	var sess store.DeviceSession
	if err := db.Select("device_id, expires_at").Where("token_hash = ? AND expires_at > ?", hash, now).Take(&sess).Error; err == nil && sess.DeviceID != "" {
		resolved = sess.DeviceID
		expiresAt = sess.ExpiresAt
	} else {
		var reg store.UDIDNonce
		if err := db.Select("device_id, created_at").Where("browser_token_hash = ? AND used = ? AND created_at > ?", hash, true, now.Add(-deviceRegistrationTTL)).Take(&reg).Error; err == nil && reg.DeviceID != "" {
			resolved = reg.DeviceID
			expiresAt = reg.CreatedAt.Add(deviceRegistrationTTL)
		}
	}

	if tc != nil && ttl > 0 && dcStillAtGen(dc, gen) {
		tc.mu.Lock()
		tc.resetIfStaleLocked(gen, ttl, now)
		if tc.devTok == nil || len(tc.devTok) >= telemetryMetaMaxEntries {
			tc.devTok = make(map[string]cachedDeviceToken, 64)
		}
		tc.devTok[hash] = cachedDeviceToken{deviceID: resolved, expiresAt: expiresAt}
		tc.mu.Unlock()
	}
	return resolved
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
	now := time.Now()
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc != nil && ttl > 0 {
		tc.mu.RLock()
		if tc.gen == gen && now.Sub(tc.born) <= ttl && tc.sidDev != nil {
			if devID, ok := tc.sidDev[sessionID]; ok {
				tc.mu.RUnlock()
				return devID
			}
		}
		tc.mu.RUnlock()
	}

	devID := lookupDeviceIDBySessionNonce(db, sessionID)
	if devID == "" {
		devID = lookupDeviceIDBySessionEvent(db, sessionID)
	}

	if tc != nil && ttl > 0 && dcStillAtGen(dc, gen) {
		tc.mu.Lock()
		tc.resetIfStaleLocked(gen, ttl, now)
		if tc.sidDev == nil || len(tc.sidDev) >= telemetrySidMaxEntries {
			tc.sidDev = make(map[string]string, 64)
		}
		// Never overwrite a non-empty device binding stored concurrently via recordTelemetryEvent.
		if existing := tc.sidDev[sessionID]; existing == "" || devID != "" {
			tc.sidDev[sessionID] = devID
		}
		tc.mu.Unlock()
	}
	return devID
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

func resolveReleaseVariantID(db *gorm.DB, releaseID string) string {
	if db == nil || releaseID == "" {
		return ""
	}
	now := time.Now()
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc != nil && ttl > 0 {
		tc.mu.RLock()
		if tc.gen == gen && now.Sub(tc.born) <= ttl && tc.relVar != nil {
			if vid, ok := tc.relVar[releaseID]; ok {
				tc.mu.RUnlock()
				return vid
			}
		}
		tc.mu.RUnlock()
	}
	var vid string
	var rel store.Release
	if db.Select("variant_id").Where("id = ?", releaseID).Take(&rel).Error == nil {
		vid = rel.VariantID
	}
	if tc != nil && ttl > 0 && dcStillAtGen(dc, gen) {
		tc.mu.Lock()
		tc.resetIfStaleLocked(gen, ttl, now)
		if tc.relVar == nil || len(tc.relVar) >= telemetryMetaMaxEntries {
			tc.relVar = make(map[string]string, 64)
		}
		tc.relVar[releaseID] = vid
		tc.mu.Unlock()
	}
	return vid
}

func resolveVariantMeta(db *gorm.DB, variantID string) cachedVariantMeta {
	if db == nil || variantID == "" {
		return cachedVariantMeta{}
	}
	now := time.Now()
	tc, dc, gen, ttl := telemetryCacheState(db)
	if tc != nil && ttl > 0 {
		tc.mu.RLock()
		if tc.gen == gen && now.Sub(tc.born) <= ttl && tc.varMeta != nil {
			if meta, ok := tc.varMeta[variantID]; ok {
				tc.mu.RUnlock()
				return meta
			}
		}
		tc.mu.RUnlock()
	}
	var meta cachedVariantMeta
	var v store.Variant
	if db.Select("product_id, platform").Where("id = ?", variantID).Take(&v).Error == nil {
		meta = cachedVariantMeta{
			productID: v.ProductID,
			platform:  strings.ToLower(v.Platform),
		}
	}
	if tc != nil && ttl > 0 && dcStillAtGen(dc, gen) {
		tc.mu.Lock()
		tc.resetIfStaleLocked(gen, ttl, now)
		if tc.varMeta == nil || len(tc.varMeta) >= telemetryMetaMaxEntries {
			tc.varMeta = make(map[string]cachedVariantMeta, 64)
		}
		tc.varMeta[variantID] = meta
		tc.mu.Unlock()
	}
	return meta
}

func resolveProductIDForEvent(db *gorm.DB, productID, variantID, releaseID string) string {
	if productID != "" || db == nil {
		return productID
	}
	if variantID == "" && releaseID != "" {
		variantID = resolveReleaseVariantID(db, releaseID)
	}
	if variantID != "" {
		return resolveVariantMeta(db, variantID).productID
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
		if prepared.SessionID != "" && prepared.DeviceID != "" {
			cacheSessionDevice(db, prepared.SessionID, prepared.DeviceID)
		}
		return
	}
	if deferDevice && prepared.DeviceID == "" && prepared.SessionID != "" {
		prepared.DeviceID = resolveDeviceIDBySessionSync(db, prepared.SessionID)
	}
	if prepared.ProductID == "" {
		prepared.ProductID = resolveProductIDForEvent(db, "", prepared.VariantID, prepared.ReleaseID)
	}
	if err := db.Create(&prepared).Error; err == nil && prepared.SessionID != "" && prepared.DeviceID != "" {
		cacheSessionDevice(db, prepared.SessionID, prepared.DeviceID)
	}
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
	hasPrivateS3 := false
	if strings.HasPrefix(rel.StoragePath, "s3://") && cfg != nil && cfg.Server.PrivateS3 && !rel.LANOnly {
		_, err := privateS3Client(settings)
		hasPrivateS3 = err == nil
	}
	return availableDownloadSourcesWithPrivateS3(cfg, settings, rel, hasPrivateS3)
}

func availableDownloadSourcesWithPrivateS3(cfg *config.Config, settings store.SystemSettings, rel store.Release, hasPrivateS3 bool) []string {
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
			if hasPrivateS3 {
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

func defaultDownloadSourcesWithPrivateS3(cfg *config.Config, settings store.SystemSettings, hasPrivateS3 bool) []string {
	if settings.StorageType == "s3" {
		if cfg != nil && cfg.Server.PrivateS3 {
			out := make([]string, 0, 2)
			if cfg.Server.LANCache.Origin != "" {
				out = append(out, "lan_cache")
			}
			if hasPrivateS3 {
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

func buildDeliveryConfigWithPrivateS3(cfg *config.Config, settings store.SystemSettings, hasPrivateS3 bool) telemetryDeliveryConfig {
	st := coalesceFirstNonEmpty(strings.ToLower(strings.TrimSpace(settings.StorageType)), "local")
	out := telemetryDeliveryConfig{
		StorageType:            st,
		S3Bucket:               settings.S3Bucket,
		S3PublicURLSet:         strings.TrimSpace(settings.S3PublicURL) != "",
		DefaultDownloadSources: defaultDownloadSourcesWithPrivateS3(cfg, settings, hasPrivateS3),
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
	return resignDeviceIDs(ev.DeviceID, ev.Extra)
}

func resignDeviceIDs(deviceID, extra string) []string {
	var out []string
	if deviceID != "" {
		out = append(out, deviceID)
	}
	if extraMightHaveKey(extra, `"device_ids"`) {
		if m := parseExtraMap(extra); m != nil {
			if raw, ok := m["device_ids"].([]any); ok {
				for _, item := range raw {
					if s, ok := item.(string); ok && s != "" && !slices.Contains(out, s) {
						out = append(out, s)
					}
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

var (
	automatedBotTokensBytes = [][]byte{
		[]byte("dingtalkbot"),
		[]byte("slackbot"),
		[]byte("twitterbot"),
		[]byte("telegrambot"),
		[]byte("linkedinbot"),
		[]byte("googlebot"),
		[]byte("bingbot"),
		[]byte("yandexbot"),
		[]byte("duckduckbot"),
		[]byte("applebot"),
	}
	automatedDashTokensBytes = [][]byte{
		[]byte("go-http-client"),
		[]byte("python-requests"),
		[]byte("python-urllib"),
	}
	automatedSlashTokensBytes = [][]byte{
		[]byte("curl/"),
		[]byte("wget/"),
		[]byte("httpie/"),
		[]byte("insomnia/"),
	}
	tokBytespider          = []byte("bytespider")
	tokBaiduspider         = []byte("baiduspider")
	tokPostmanRuntime      = []byte("postmanruntime")
	tokFacebookExternalHit = []byte("facebookexternalhit")
	tokHeadlessChrome      = []byte("headlesschrome")
	tokUptime              = []byte("uptime")
)

func isAutomatedTelemetryUA(ua string) bool {
	// Shortest token in automatedTelemetryUATokens is 5 bytes ("curl/", "wget/").
	if len(ua) < 5 {
		return false
	}
	// Fast zero-allocation ASCII path covers 99.9%+ of real User-Agents (DB column max 255).
	var stack [256]byte
	if len(ua) <= len(stack) {
		low := stack[:len(ua)]
		var hasBot, hasDash, hasSlash, hasSpi, hasMan, hasFac, hasHea, hasUpt bool
		for i := 0; i < len(ua); i++ {
			c := ua[i]
			if c >= 0x80 {
				goto unicodeFallback
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			low[i] = c
			switch c {
			case '/':
				if i >= 4 && (low[i-1] == 'l' || low[i-1] == 't' || low[i-1] == 'e' || low[i-1] == 'a') {
					hasSlash = true
				}
			case '-':
				if i >= 2 && (low[i-1] == 'o' || low[i-1] == 'n') {
					hasDash = true
				}
			case 't':
				if i >= 2 && low[i-1] == 'o' && low[i-2] == 'b' {
					hasBot = true
				} else if i >= 2 && low[i-1] == 'p' && low[i-2] == 'u' {
					hasUpt = true
				}
			case 'i':
				if i >= 2 && low[i-1] == 'p' && low[i-2] == 's' {
					hasSpi = true
				}
			case 'n':
				if i >= 2 && low[i-1] == 'a' && low[i-2] == 'm' {
					hasMan = true
				}
			case 'c':
				if i >= 2 && low[i-1] == 'a' && low[i-2] == 'f' {
					hasFac = true
				}
			case 'a':
				if i >= 2 && low[i-1] == 'e' && low[i-2] == 'h' {
					hasHea = true
				}
			}
		}
		if hasSlash {
			for _, tok := range automatedSlashTokensBytes {
				if bytes.Contains(low, tok) {
					return true
				}
			}
		}
		if hasDash {
			for _, tok := range automatedDashTokensBytes {
				if bytes.Contains(low, tok) {
					return true
				}
			}
		}
		if hasBot {
			for _, tok := range automatedBotTokensBytes {
				if bytes.Contains(low, tok) {
					return true
				}
			}
		}
		if hasSpi && (bytes.Contains(low, tokBytespider) || bytes.Contains(low, tokBaiduspider)) {
			return true
		}
		if hasMan && bytes.Contains(low, tokPostmanRuntime) {
			return true
		}
		if hasFac && bytes.Contains(low, tokFacebookExternalHit) {
			return true
		}
		if hasHea && bytes.Contains(low, tokHeadlessChrome) {
			return true
		}
		if hasUpt && bytes.Contains(low, tokUptime) {
			return true
		}
		return false
	}

unicodeFallback:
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

type telemetryEventRow struct {
	ID         uint
	Ts         time.Time
	Type       string
	ProductID  string
	VariantID  string
	ReleaseID  string
	SessionID  string
	DeviceID   string
	Status     string
	ErrorCode  string
	DurationMs int64
	IP         string
	UA         string
	Extra      string
}

type telemetryUploadEventRow struct {
	ID         uint
	Ts         time.Time
	Type       string
	ProductID  string
	VariantID  string
	ReleaseID  string
	DurationMs int64
	IP         string
	UA         string
	Extra      string
}

type telemetryDeviceMetaRow struct {
	DeviceName string
	Model      string
	OSVersion  string
}

func fastDownloadChannel(raw string) string {
	switch raw {
	case `{"channel":"s3"}`:
		return "s3"
	case `{"channel":"lan"}`:
		return "lan"
	case `{"channel":"local"}`:
		return "local"
	case `{"channel":"s3_public"}`:
		return "s3_public"
	default:
		return ""
	}
}

type uploadExtraFields struct {
	UploadChannel    string  `json:"upload_channel"`
	UploadSource     string  `json:"upload_source"`
	UploadMode       string  `json:"upload_mode"`
	StorageTarget    string  `json:"storage_target"`
	SizeBytes        float64 `json:"size_bytes"`
	DurationMs       float64 `json:"duration_ms"`
	TransferMs       float64 `json:"transfer_ms"`
	SpeedBps         float64 `json:"speed_bps"`
	TransferSpeedBps float64 `json:"transfer_speed_bps"`
}

func parseUploadExtra(raw string) uploadExtraFields {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw == "{}" || raw[0] != '{' {
		return uploadExtraFields{}
	}
	var out uploadExtraFields
	if json.Unmarshal([]byte(raw), &out) != nil {
		return uploadExtraFields{}
	}
	return out
}

func posInt64(v float64) int64 {
	if v > 0 {
		return int64(v)
	}
	return 0
}

func loadTelemetryDeviceMeta(qdb *gorm.DB, ids []string) map[string]telemetryDeviceMetaRow {
	out := make(map[string]telemetryDeviceMetaRow, len(ids))
	if len(ids) == 0 {
		return out
	}
	chunk := telemetryInChunkSize(qdb)
	for start := 0; start < len(ids); start += chunk {
		end := min(start+chunk, len(ids))
		rows, err := qdb.Model(&store.IOSDevice{}).
			Select("id, device_name, model, os_version").
			Where("id IN ?", ids[start:end]).
			Rows()
		if err != nil {
			continue
		}
		var sID, sName, sModel, sOS sql.NullString
		for rows.Next() {
			if rows.Scan(&sID, &sName, &sModel, &sOS) == nil && sID.String != "" {
				out[sID.String] = telemetryDeviceMetaRow{
					DeviceName: sName.String,
					Model:      sModel.String,
					OSVersion:  sOS.String,
				}
			}
		}
		_ = rows.Close()
	}
	return out
}

func loadTelemetryReleaseMeta(qdb *gorm.DB, ids []string) map[string]store.Release {
	out := make(map[string]store.Release, len(ids))
	if len(ids) == 0 {
		return out
	}
	chunk := telemetryInChunkSize(qdb)
	for start := 0; start < len(ids); start += chunk {
		end := min(start+chunk, len(ids))
		rows, err := qdb.Model(&store.Release{}).
			Select("id, variant_id, version, build, size_bytes, sha256, storage_path, lan_only").
			Where("id IN ?", ids[start:end]).
			Rows()
		if err != nil {
			continue
		}
		var (
			sID, sVar, sVer, sSHA, sPath sql.NullString
			sBuild, sSize                sql.NullInt64
			sLANOnly                     sql.NullBool
		)
		for rows.Next() {
			if rows.Scan(&sID, &sVar, &sVer, &sBuild, &sSize, &sSHA, &sPath, &sLANOnly) == nil && sID.String != "" {
				out[sID.String] = store.Release{
					ID:          sID.String,
					VariantID:   sVar.String,
					Version:     sVer.String,
					Build:       sBuild.Int64,
					SizeBytes:   sSize.Int64,
					SHA256:      sSHA.String,
					StoragePath: sPath.String,
					LANOnly:     sLANOnly.Bool,
				}
			}
		}
		_ = rows.Close()
	}
	return out
}

// AdminTelemetrySummary aggregates the full distribution funnel, stage latencies,
// blockers/failures/friction signals, user feedback, delivery channels (upload
// path, storage destination, download sources), and recent user journeys.
func AdminTelemetrySummary(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		rawProduct := strings.TrimSpace(coalesceFirstNonEmpty(c.Query("product_id"), c.Query("product")))
		variantFilter := strings.TrimSpace(c.Query("variant_id"))
		releaseFilter := strings.TrimSpace(c.Query("release_id"))
		platformFilter := strings.ToLower(strings.TrimSpace(c.Query("platform")))
		includeBots := strings.EqualFold(strings.TrimSpace(c.Query("include_bots")), "true") || strings.TrimSpace(c.Query("include_bots")) == "1"
		fromStr, toStr, days, fromTime, toTime := resolveTelemetryWindow(c)

		var cfgKey string
		if cfg != nil {
			cfgKey = strconv.FormatBool(cfg.Server.PrivateS3) + "|" + cfg.Server.LANCache.Origin + "|" + strconv.Itoa(len(cfg.Server.LANCache.OfficeNetworks))
		}
		cacheKey := rawProduct + "\x00" + variantFilter + "\x00" + releaseFilter + "\x00" + platformFilter + "\x00" +
			strconv.FormatBool(includeBots) + "\x00" + fromStr + "\x00" + toStr + "\x00" + strconv.Itoa(days) + "\x00" + cfgKey
		cachedBody, tc, dc, gen, ttl, hit := getCachedTelemetrySummary(db, cacheKey)
		if hit {
			c.Data(http.StatusOK, "application/json; charset=utf-8", cachedBody)
			return
		}

		qdb := db.WithContext(c.Request.Context())
		settings, _ := getCachedSettings(db)
		hasPrivateS3 := false
		if cfg != nil && cfg.Server.PrivateS3 {
			_, err := privateS3Client(settings)
			hasPrivateS3 = err == nil
		}
		deliveryCfg := buildDeliveryConfigWithPrivateS3(cfg, settings, hasPrivateS3)

		productFilter := rawProduct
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

		writeSummaryResponse := func(payload gin.H) {
			body, err := json.Marshal(gin.H{"ok": true, "data": payload})
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "ENCODE", err.Error())
				return
			}
			putCachedTelemetrySummary(tc, dc, gen, ttl, cacheKey, body)
			c.Data(http.StatusOK, "application/json; charset=utf-8", body)
		}

		if platformFilter != "" && releaseFilter == "" && variantFilter == "" && len(filterVariantIDs) == 0 {
			// No variants match platform filter -> return empty summary cleanly.
			writeSummaryResponse(emptyTelemetrySummary(fromStr, toStr, days, platformFilter, deliveryCfg))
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

		// Stream newest non-upload rows with explicit column projection and raw
		// rows.Scan into fixed-size chunks (eliminating O(N) growslice copying
		// and a second full-slice filter copy). Chunks are replayed in reverse
		// to restore chronological order without in-place reversal.
		const summaryEventCols = "id, ts, type, product_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra"
		const eventChunkCap = 2048
		q := applyScope(qdb.Model(&store.Event{}).Where("type NOT IN ?", []string{"upload", "upload.s3_synced"}))
		evRows, err := q.Select(summaryEventCols).Order("ts desc, id desc").Limit(maxTelemetryScanRows).Rows()
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load telemetry events")
			return
		}
		rawCount := 0
		filteredBotEvents := 0
		totalEvs := 0
		evChunks := make([][]telemetryEventRow, 0, 26)
		curChunk := make([]telemetryEventRow, 0, 256)
		deviceToSession := make(map[string]string)
		var (
			scanID   uint
			sTs      scanTime
			sType    sql.NullString
			sProd    sql.NullString
			sVar     sql.NullString
			sRel     sql.NullString
			sSess    sql.NullString
			sDev     sql.NullString
			sStatus  sql.NullString
			sErrCode sql.NullString
			sDur     sql.NullInt64
			sIP      sql.NullString
			sUA      sql.NullString
			sExtra   sql.NullString
		)
		for evRows.Next() {
			if err := evRows.Scan(&scanID, &sTs, &sType, &sProd, &sVar, &sRel, &sSess, &sDev, &sStatus, &sErrCode, &sDur, &sIP, &sUA, &sExtra); err != nil {
				_ = evRows.Close()
				errJSON(c, http.StatusInternalServerError, "DB", "failed to load telemetry events")
				return
			}
			rawCount++
			if isAutomatedTelemetryUA(sUA.String) {
				filteredBotEvents++
				if !includeBots {
					continue
				}
			}
			typ := sType.String
			// Only retain UA for feedback items and Extra for event types/branches that inspect it.
			ua := ""
			if typ == "install.issue_feedback" {
				ua = sUA.String
			}
			extra := ""
			if sExtra.String != "" && sExtra.String != "{}" {
				if typ == "resign" || typ == "page.blocked" || typ == "download" || typ == "install.issue_feedback" || variantPlatform[sVar.String] == "" {
					extra = sExtra.String
				}
			}
			if len(curChunk) == cap(curChunk) {
				evChunks = append(evChunks, curChunk)
				curChunk = make([]telemetryEventRow, 0, eventChunkCap)
			}
			curChunk = append(curChunk, telemetryEventRow{
				ID:         scanID,
				Ts:         sTs.Time,
				Type:       typ,
				ProductID:  sProd.String,
				VariantID:  sVar.String,
				ReleaseID:  sRel.String,
				SessionID:  sSess.String,
				DeviceID:   sDev.String,
				Status:     sStatus.String,
				ErrorCode:  sErrCode.String,
				DurationMs: sDur.Int64,
				IP:         sIP.String,
				UA:         ua,
				Extra:      extra,
			})
			totalEvs++
		}
		if err := evRows.Err(); err != nil {
			_ = evRows.Close()
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load telemetry events")
			return
		}
		_ = evRows.Close()
		if len(curChunk) > 0 {
			evChunks = append(evChunks, curChunk)
		}
		truncated := rawCount >= maxTelemetryScanRows

		// Map device IDs to their latest observed session ID in chronological order
		// (matching the original forward replay where newer events overwrite older ones).
		for ci := len(evChunks) - 1; ci >= 0; ci-- {
			chunk := evChunks[ci]
			for i := len(chunk) - 1; i >= 0; i-- {
				if chunk[i].DeviceID != "" && chunk[i].SessionID != "" {
					deviceToSession[chunk[i].DeviceID] = chunk[i].SessionID
				}
			}
		}

		const summaryUploadCols = "id, ts, type, product_id, variant_id, release_id, duration_ms, ip, ua, extra"
		const uploadChunkCap = 512
		uq := applyScope(qdb.Model(&store.Event{}).Where("type IN ?", []string{"upload", "upload.s3_synced"}))
		upRows, err := uq.Select(summaryUploadCols).Order("ts desc, id desc").Limit(5000).Rows()
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load upload telemetry events")
			return
		}
		uploadChunks := make([][]telemetryUploadEventRow, 0, 10)
		curUpChunk := make([]telemetryUploadEventRow, 0, 64)
		for upRows.Next() {
			if err := upRows.Scan(&scanID, &sTs, &sType, &sProd, &sVar, &sRel, &sDur, &sIP, &sUA, &sExtra); err != nil {
				_ = upRows.Close()
				errJSON(c, http.StatusInternalServerError, "DB", "failed to load upload telemetry events")
				return
			}
			if len(curUpChunk) == cap(curUpChunk) {
				uploadChunks = append(uploadChunks, curUpChunk)
				curUpChunk = make([]telemetryUploadEventRow, 0, uploadChunkCap)
			}
			curUpChunk = append(curUpChunk, telemetryUploadEventRow{
				ID:         scanID,
				Ts:         sTs.Time,
				Type:       sType.String,
				ProductID:  sProd.String,
				VariantID:  sVar.String,
				ReleaseID:  sRel.String,
				DurationMs: sDur.Int64,
				IP:         sIP.String,
				UA:         sUA.String,
				Extra:      sExtra.String,
			})
		}
		if err := upRows.Err(); err != nil {
			_ = upRows.Close()
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load upload telemetry events")
			return
		}
		_ = upRows.Close()
		if len(curUpChunk) > 0 {
			uploadChunks = append(uploadChunks, curUpChunk)
		}

		actorFor := func(ev *telemetryEventRow) string {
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
		type rawFeedbackEntry struct {
			ev   *telemetryEventRow
			code string
		}
		// Keep a 30-slot ring buffer of the most recent feedback events so
		// extra JSON (note/phase) is only parsed for the final Top-30 items.
		var feedbackRing [30]rawFeedbackEntry
		feedbackCount := 0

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
		getJourney := func(actor string, ev *telemetryEventRow) *journeyState {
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

		for ci := len(evChunks) - 1; ci >= 0; ci-- {
			chunk := evChunks[ci]
			for i := len(chunk) - 1; i >= 0; i-- {
				ev := &chunk[i]
				actor := actorFor(ev)

				// For batch resign events, credit every affected device's journey too.
				if ev.Type == "resign" {
					if ev.DurationMs > 0 {
						resignLatencies = append(resignLatencies, ev.DurationMs)
					}
					dids := resignDeviceIDs(ev.DeviceID, ev.Extra)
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
				var extra map[string]any
				extraParsed := false
				getExtra := func() map[string]any {
					if !extraParsed {
						extraParsed = true
						if ev.Extra != "" && ev.Extra != "{}" {
							extra = parseExtraMap(ev.Extra)
						}
					}
					return extra
				}

				if j.summary.Platform == "" && extraMightHaveKey(ev.Extra, `"platform"`) {
					if m := getExtra(); m != nil {
						if p, ok := m["platform"].(string); ok && p != "" {
							j.summary.Platform = strings.ToLower(p)
						}
					}
				}

				switch ev.Type {
				case "visit", "page.view":
					addStep("page_view", actor)
					j.hasVisit = true
					promoteStage(j, "page_view")
				case "page.blocked":
					reason := ev.ErrorCode
					if reason == "" && extraMightHaveKey(ev.Extra, `"reason"`) {
						reason = stringFromMap(getExtra(), "reason")
					}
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
					dlChannel := fastDownloadChannel(ev.Extra)
					if dlChannel == "" && extraMightHaveKey(ev.Extra, `"channel"`) {
						dlChannel = stringFromMap(getExtra(), "channel")
					}
					dlChannel = coalesceFirstNonEmpty(dlChannel, "unknown")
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
					code := ev.ErrorCode
					if code == "" && extraMightHaveKey(ev.Extra, `"code"`) {
						code = stringFromMap(getExtra(), "code")
					}
					if code == "" {
						code = "other"
					}
					addBucket(feedbackAcc, code, ev.Type, actor)
					j.hasFeedback = true
					j.summary.IssueCode = code
					feedbackRing[feedbackCount%len(feedbackRing)] = rawFeedbackEntry{ev: ev, code: code}
					feedbackCount++
				}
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

		// Select Top-30 recent sessions by last_seen_at DESC without materializing
		// a full copy of every journey summary.
		topJourneys := make([]*journeyState, 0, min(30, len(journeys)))
		for _, j := range journeys {
			if len(topJourneys) < 30 {
				topJourneys = append(topJourneys, j)
				for idx := len(topJourneys) - 1; idx > 0 && topJourneys[idx].summary.LastSeenAt.After(topJourneys[idx-1].summary.LastSeenAt); idx-- {
					topJourneys[idx], topJourneys[idx-1] = topJourneys[idx-1], topJourneys[idx]
				}
			} else if j.summary.LastSeenAt.After(topJourneys[29].summary.LastSeenAt) {
				topJourneys[29] = j
				for idx := 29; idx > 0 && topJourneys[idx].summary.LastSeenAt.After(topJourneys[idx-1].summary.LastSeenAt); idx-- {
					topJourneys[idx], topJourneys[idx-1] = topJourneys[idx-1], topJourneys[idx]
				}
			}
		}
		sessions := make([]telemetrySessionSummary, 0, len(topJourneys))
		for _, j := range topJourneys {
			s := j.summary
			if s.ProductID != "" {
				s.ProductName = productNames[s.ProductID]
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

		// Build Top-30 recent feedback (newest first), parsing note/phase only for kept items.
		keepFeedback := min(feedbackCount, len(feedbackRing))
		recentFeedback := make([]telemetryFeedbackItem, 0, keepFeedback)
		for k := 0; k < keepFeedback; k++ {
			entry := feedbackRing[(feedbackCount-1-k)%len(feedbackRing)]
			ev := entry.ev
			var m map[string]any
			if extraMightHaveKey(ev.Extra, `"note"`) || extraMightHaveKey(ev.Extra, `"phase"`) {
				m = parseExtraMap(ev.Extra)
			}
			recentFeedback = append(recentFeedback, telemetryFeedbackItem{
				Ts:        ev.Ts,
				Code:      entry.code,
				Note:      stringFromMap(m, "note"),
				Phase:     stringFromMap(m, "phase"),
				ProductID: coalesceFirstNonEmpty(ev.ProductID, variantProduct[ev.VariantID]),
				VariantID: ev.VariantID,
				ReleaseID: ev.ReleaseID,
				SessionID: ev.SessionID,
				DeviceID:  ev.DeviceID,
				IP:        ev.IP,
				UA:        ev.UA,
			})
		}

		// Lazy Top-60 device metadata lookup: only query devices that actually
		// appear in the final Top-30 recent_sessions or Top-30 recent_feedback.
		topDevSet := make(map[string]struct{}, len(sessions)+len(recentFeedback))
		for i := range sessions {
			if sessions[i].DeviceID != "" {
				topDevSet[sessions[i].DeviceID] = struct{}{}
			}
		}
		for i := range recentFeedback {
			if recentFeedback[i].DeviceID != "" {
				topDevSet[recentFeedback[i].DeviceID] = struct{}{}
			}
		}
		if len(topDevSet) > 0 {
			deviceMeta := loadTelemetryDeviceMeta(qdb, mapKeys(topDevSet))
			for i := range sessions {
				if d, ok := deviceMeta[sessions[i].DeviceID]; ok {
					sessions[i].DeviceName = d.DeviceName
					sessions[i].Model = d.Model
					sessions[i].ModelName = apple.ModelName(d.Model)
					sessions[i].OSVersion = d.OSVersion
				}
			}
			for i := range recentFeedback {
				if d, ok := deviceMeta[recentFeedback[i].DeviceID]; ok {
					recentFeedback[i].DeviceName = d.DeviceName
					recentFeedback[i].Model = d.Model
					recentFeedback[i].ModelName = apple.ModelName(d.Model)
					recentFeedback[i].OSVersion = d.OSVersion
				}
			}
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
		type syncEventInfo struct {
			ts         time.Time
			durationMs int64
			speedBps   int64
		}
		syncByRelease := map[string]syncEventInfo{}
		uploadReleaseIDSet := map[string]struct{}{}
		totalUploadEvents := 0
		for ci := len(uploadChunks) - 1; ci >= 0; ci-- {
			chunk := uploadChunks[ci]
			for i := len(chunk) - 1; i >= 0; i-- {
				ev := &chunk[i]
				if ev.ReleaseID != "" {
					uploadReleaseIDSet[ev.ReleaseID] = struct{}{}
				}
				if ev.Type == "upload" {
					totalUploadEvents++
				}
			}
		}
		releaseMeta := loadTelemetryReleaseMeta(qdb, mapKeys(uploadReleaseIDSet))

		var s3SyncLatencies, s3SyncSpeeds []int64
		for ci := len(uploadChunks) - 1; ci >= 0; ci-- {
			chunk := uploadChunks[ci]
			for i := len(chunk) - 1; i >= 0; i-- {
				ev := &chunk[i]
				if ev.Type != "upload.s3_synced" {
					continue
				}
				if ev.DurationMs > 0 {
					s3SyncLatencies = append(s3SyncLatencies, ev.DurationMs)
				}
				var syncExtra map[string]any
				if extraMightHaveKey(ev.Extra, `"s3_sync_speed_bps"`) || extraMightHaveKey(ev.Extra, `"size_bytes"`) {
					syncExtra = parseExtraMap(ev.Extra)
				}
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
				if ev.ReleaseID != "" {
					syncByRelease[ev.ReleaseID] = syncEventInfo{
						ts:         ev.Ts,
						durationMs: ev.DurationMs,
						speedBps:   spd,
					}
				}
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
		recentStartIdx := max(0, totalUploadEvents-30)
		recentUploads := make([]telemetryUploadRecord, 0, min(30, totalUploadEvents))
		for ci := len(uploadChunks) - 1; ci >= 0; ci-- {
			chunk := uploadChunks[ci]
			for i := len(chunk) - 1; i >= 0; i-- {
				ev := &chunk[i]
				if ev.Type != "upload" {
					continue
				}
				uploadIdx := uploadsTotal
				uploadsTotal++
				ux := parseUploadExtra(ev.Extra)
				rel, hasRel := releaseMeta[ev.ReleaseID]

				uploadChannel := strings.TrimSpace(ux.UploadChannel)
				if uploadChannel == "" {
					if hasRel && rel.LANOnly {
						uploadChannel = "lan_cache"
					} else {
						uploadChannel = "unknown"
					}
				}
				uploadSource := coalesceFirstNonEmpty(strings.TrimSpace(ux.UploadSource), detectUploadSourceFromUA(ev.UA))

				storageTarget := strings.TrimSpace(ux.StorageTarget)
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
				var sizeBytes int64
				if hasRel {
					storageState = releaseStorageState(cfg, rel)
					sizeBytes = rel.SizeBytes
					if rel.LANOnly {
						lanOnlyPending++
					}
				} else {
					storageState = "deleted"
					sizeBytes = posInt64(ux.SizeBytes)
				}

				durMs := ev.DurationMs
				if durMs <= 0 {
					durMs = posInt64(ux.DurationMs)
				}
				speedBps := posInt64(ux.SpeedBps)
				if speedBps <= 0 {
					speedBps = computeSpeedBps(sizeBytes, durMs)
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

				syncInfo, hasSyncEv := syncByRelease[ev.ReleaseID]
				s3Synced := false
				if hasSyncEv {
					s3Synced = true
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

				if uploadIdx >= recentStartIdx {
					var dlSources []string
					var deleted bool
					var version string
					var build int64
					if hasRel {
						dlSources = availableDownloadSourcesWithPrivateS3(cfg, settings, rel, hasPrivateS3)
						version = rel.Version
						build = rel.Build
					} else {
						deleted = true
						dlSources = []string{}
					}
					transferMs := posInt64(ux.TransferMs)
					transferSpeedBps := posInt64(ux.TransferSpeedBps)
					if transferSpeedBps <= 0 {
						transferSpeedBps = computeSpeedBps(sizeBytes, transferMs)
					}
					var s3SyncedAt *time.Time
					var s3SyncMs, s3SyncSpeedBps int64
					if hasSyncEv {
						ts := syncInfo.ts
						s3SyncedAt = &ts
						s3SyncMs = syncInfo.durationMs
						s3SyncSpeedBps = syncInfo.speedBps
						if s3SyncSpeedBps <= 0 {
							s3SyncSpeedBps = computeSpeedBps(sizeBytes, s3SyncMs)
						}
					}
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
						UploadMode:         strings.TrimSpace(ux.UploadMode),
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
			}
		}
		slices.Reverse(recentUploads)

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

		writeSummaryResponse(gin.H{
			"window": gin.H{
				"from": fromStr, "to": toStr, "days": days,
				"total_events":        totalEvs,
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

const traceEventCols = "id, ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra"

func scanTraceEvents(q *gorm.DB) ([]store.Event, error) {
	rows, err := q.Select(traceEventCols).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.Event
	var (
		scanID   uint
		sTs      scanTime
		sType    sql.NullString
		sProd    sql.NullString
		sApp     sql.NullString
		sVar     sql.NullString
		sRel     sql.NullString
		sSess    sql.NullString
		sDev     sql.NullString
		sStatus  sql.NullString
		sErrCode sql.NullString
		sDur     sql.NullInt64
		sIP      sql.NullString
		sUA      sql.NullString
		sExtra   sql.NullString
	)
	for rows.Next() {
		if err := rows.Scan(&scanID, &sTs, &sType, &sProd, &sApp, &sVar, &sRel, &sSess, &sDev, &sStatus, &sErrCode, &sDur, &sIP, &sUA, &sExtra); err != nil {
			return nil, err
		}
		out = append(out, store.Event{
			ID:         scanID,
			Ts:         sTs.Time,
			Type:       sType.String,
			ProductID:  sProd.String,
			AppID:      sApp.String,
			VariantID:  sVar.String,
			ReleaseID:  sRel.String,
			SessionID:  sSess.String,
			DeviceID:   sDev.String,
			Status:     sStatus.String,
			ErrorCode:  sErrCode.String,
			DurationMs: sDur.Int64,
			IP:         sIP.String,
			UA:         sUA.String,
			Extra:      sExtra.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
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

		// Split session_id and device_id lookups into separate indexed queries
		// instead of `session_id IN ? OR device_id = ?`, avoiding SQLite's
		// MULTI-INDEX OR + full Temp B-Tree materialization.
		var evs []store.Event
		seen := make(map[uint]bool, limit)
		appendUnique := func(batch []store.Event) {
			for _, e := range batch {
				if !seen[e.ID] {
					seen[e.ID] = true
					evs = append(evs, e)
				}
			}
		}
		if deviceID != "" {
			part, err := scanTraceEvents(
				qdb.Model(&store.Event{}).Where("device_id = ?", deviceID).Order("ts desc, id desc").Limit(limit),
			)
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "DB", "failed to load trace events")
				return
			}
			appendUnique(part)
		}
		if len(linkedSessions) > 0 {
			if len(linkedSessions) <= 8 {
				for _, sid := range linkedSessions {
					part, err := scanTraceEvents(
						qdb.Model(&store.Event{}).Where("session_id = ?", sid).Order("ts desc, id desc").Limit(limit),
					)
					if err != nil {
						errJSON(c, http.StatusInternalServerError, "DB", "failed to load trace events")
						return
					}
					appendUnique(part)
				}
			} else {
				chunk := telemetryInChunkSize(qdb)
				for start := 0; start < len(linkedSessions); start += chunk {
					end := min(start+chunk, len(linkedSessions))
					part, err := scanTraceEvents(
						qdb.Model(&store.Event{}).Where("session_id IN ?", linkedSessions[start:end]).Order("ts desc, id desc").Limit(limit),
					)
					if err != nil {
						errJSON(c, http.StatusInternalServerError, "DB", "failed to load trace events")
						return
					}
					appendUnique(part)
				}
			}
		}
		if len(evs) > 1 {
			sort.Slice(evs, func(i, j int) bool {
				if evs[i].Ts.Equal(evs[j].Ts) {
					return evs[i].ID < evs[j].ID
				}
				return evs[i].Ts.Before(evs[j].Ts)
			})
			if len(evs) > limit {
				evs = evs[len(evs)-limit:]
				seen = make(map[uint]bool, len(evs))
				for _, e := range evs {
					seen[e.ID] = true
				}
			}
		}

		// Also include batch resign events whose extra mentions this device_id.
		// On SQLite/D1, unary `+device_id = ''` makes the planner choose
		// idx_events_type_ts rather than scanning ~67% of events via idx_events_dev_ts;
		// PostgreSQL does not support unary `+` on text and uses column stats natively.
		if deviceID != "" {
			var batchResigns []store.Event
			likePat := "%" + deviceID + "%"
			batchResignWhere := "type = ? AND +device_id = '' AND extra LIKE ?"
			if store.IsPostgresDB(qdb) {
				batchResignWhere = "type = ? AND device_id = '' AND extra LIKE ?"
			}
			for _, resignType := range []string{"resign", "resign_failed"} {
				part, err := scanTraceEvents(
					qdb.Model(&store.Event{}).
						Where(batchResignWhere, resignType, likePat).
						Order("ts desc, id desc").
						Limit(50),
				)
				if err == nil && len(part) > 0 {
					batchResigns = append(batchResigns, part...)
				}
			}
			if len(batchResigns) > 50 {
				sort.Slice(batchResigns, func(i, j int) bool {
					if batchResigns[i].Ts.Equal(batchResigns[j].Ts) {
						return batchResigns[i].ID > batchResigns[j].ID
					}
					return batchResigns[i].Ts.After(batchResigns[j].Ts)
				})
				batchResigns = batchResigns[:50]
			}
			if len(batchResigns) > 0 {
				added := false
				for _, e := range batchResigns {
					if !seen[e.ID] && slices.Contains(telemetryResignDeviceIDs(e), deviceID) {
						seen[e.ID] = true
						evs = append(evs, e)
						added = true
					}
				}
				if added {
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
		}

		// Enrich labels for products, variants, releases, and live device names referenced in the timeline.
		productIDs, variantIDs, releaseIDs, extraDeviceIDs := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
		deviceNames := map[string]string{}
		if hasDev && dev.ID != "" {
			deviceNames[dev.ID] = dev.DeviceName
		}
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
			if e.DeviceID != "" {
				if _, ok := deviceNames[e.DeviceID]; !ok {
					extraDeviceIDs[e.DeviceID] = struct{}{}
				}
			}
		}
		if len(extraDeviceIDs) > 0 {
			for id, meta := range loadTelemetryDeviceMeta(qdb, mapKeys(extraDeviceIDs)) {
				deviceNames[id] = meta.DeviceName
			}
		}
		chunk := telemetryInChunkSize(qdb)
		variantMeta := map[string]store.Variant{}
		if len(variantIDs) > 0 {
			keys := mapKeys(variantIDs)
			for start := 0; start < len(keys); start += chunk {
				end := min(start+chunk, len(keys))
				var vs []store.Variant
				_ = qdb.Select("id, product_id, platform, arch, display_name").Where("id IN ?", keys[start:end]).Find(&vs).Error
				for _, v := range vs {
					variantMeta[v.ID] = v
					if v.ProductID != "" {
						productIDs[v.ProductID] = struct{}{}
					}
				}
			}
		}
		productNames := map[string]string{}
		if len(productIDs) > 0 {
			keys := mapKeys(productIDs)
			for start := 0; start < len(keys); start += chunk {
				end := min(start+chunk, len(keys))
				var ps []store.Product
				_ = qdb.Select("id, name").Where("id IN ?", keys[start:end]).Find(&ps).Error
				for _, p := range ps {
					productNames[p.ID] = p.Name
				}
			}
		}
		releaseLabels := map[string]string{}
		if len(releaseIDs) > 0 {
			keys := mapKeys(releaseIDs)
			for start := 0; start < len(keys); start += chunk {
				end := min(start+chunk, len(keys))
				var rs []store.Release
				_ = qdb.Select("id, version, build").Where("id IN ?", keys[start:end]).Find(&rs).Error
				for _, r := range rs {
					if r.Build > 0 {
						releaseLabels[r.ID] = r.Version + " (" + strconv.FormatInt(r.Build, 10) + ")"
					} else {
						releaseLabels[r.ID] = r.Version
					}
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
				"device_name":   deviceNames[e.DeviceID],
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
