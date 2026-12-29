package handlers

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	csvExportBatchSize = 2000
	csvExportBufSize   = 64 * 1024
)

func PostEvent(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
		var in struct {
			Type       string         `json:"type"`
			ProductID  string         `json:"product_id"`
			AppID      string         `json:"app_id"`
			VariantID  string         `json:"variant_id"`
			ReleaseID  string         `json:"release_id"`
			SessionID  string         `json:"session_id"`
			Status     string         `json:"status"`
			ErrorCode  string         `json:"error_code"`
			DurationMs int64          `json:"duration_ms"`
			Extra      map[string]any `json:"extra"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Type) == "" ||
			(in.ProductID == "" && in.AppID == "" && in.VariantID == "" && in.ReleaseID == "") {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid event payload")
			return
		}
		evType := sanitizeTelemetryToken(in.Type, 48)
		if evType == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid event type")
			return
		}
		productID := strings.TrimSpace(in.ProductID)
		if productID == "" && in.Extra != nil {
			if pid, ok := in.Extra["product_id"].(string); ok {
				productID = strings.TrimSpace(pid)
			}
		}
		qdb := db.WithContext(c.Request.Context())
		var variantPlatform string
		if in.VariantID != "" || in.ReleaseID != "" {
			vid := strings.TrimSpace(in.VariantID)
			if vid == "" && in.ReleaseID != "" {
				vid = resolveReleaseVariantID(qdb, strings.TrimSpace(in.ReleaseID))
			}
			if vid != "" {
				meta := resolveVariantMeta(qdb, vid)
				if productID == "" && meta.productID != "" {
					productID = meta.productID
				}
				variantPlatform = meta.platform
			}
		}
		sid := sessionIDFromContext(c, in.SessionID)
		devID := resolveBoundDeviceID(qdb, c)
		if devID == "" && sid != "" && (variantPlatform == "" || variantPlatform == "ios") {
			devID = resolveDeviceIDBySession(qdb, sid)
		}
		extraJSON := ""
		if len(in.Extra) > 0 {
			if b, err := json.Marshal(in.Extra); err == nil {
				extraJSON = string(b)
			}
		}
		recordTelemetryEvent(qdb, store.Event{
			Type:       evType,
			ProductID:  productID,
			AppID:      in.AppID,
			VariantID:  in.VariantID,
			ReleaseID:  in.ReleaseID,
			SessionID:  sid,
			DeviceID:   devID,
			Status:     in.Status,
			ErrorCode:  in.ErrorCode,
			DurationMs: in.DurationMs,
			IP:         c.ClientIP(),
			UA:         c.Request.UserAgent(),
			Extra:      extraJSON,
			Ts:         time.Now(),
		})
		c.JSON(http.StatusCreated, gin.H{"ok": true})
	}
}

// eventFilter selects events by exact column values and a YYYY-MM-DD date range.
type eventFilter struct {
	ProductID, AppID, VariantID, ReleaseID, SessionID, DeviceID, Type, Status, ErrorCode, From, To string
}

func eventFilterFromQuery(c *gin.Context) eventFilter {
	return eventFilter{
		ProductID: c.Query("product_id"),
		AppID:     c.Query("app_id"),
		VariantID: c.Query("variant_id"),
		ReleaseID: c.Query("release_id"),
		SessionID: c.Query("session_id"),
		DeviceID:  c.Query("device_id"),
		Type:      c.Query("type"),
		Status:    c.Query("status"),
		ErrorCode: c.Query("error_code"),
		From:      c.Query("from"),
		To:        c.Query("to"),
	}
}

func eventFilterQuery(db *gorm.DB, f eventFilter) *gorm.DB {
	q := db.Model(&store.Event{})
	for _, kv := range [][2]string{
		{"product_id", f.ProductID}, {"app_id", f.AppID}, {"variant_id", f.VariantID}, {"release_id", f.ReleaseID},
		{"session_id", f.SessionID}, {"device_id", f.DeviceID}, {"type", f.Type}, {"status", f.Status}, {"error_code", f.ErrorCode},
	} {
		if kv[1] != "" {
			q = q.Where(kv[0]+" = ?", kv[1])
		}
	}
	return applyDateRange(q, "ts", f.From, f.To)
}

func listEvents(db *gorm.DB, f eventFilter, limit, offset int) ([]gin.H, int64, error) {
	q := eventFilterQuery(db, f)
	var total int64
	var evs []store.Event
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := q.Order("ts desc").Limit(limit).Offset(offset).Find(&evs).Error; err != nil {
		return nil, 0, err
	}
	devIDSet := make(map[string]struct{})
	for _, e := range evs {
		if e.DeviceID != "" {
			devIDSet[e.DeviceID] = struct{}{}
		}
	}
	deviceNames := make(map[string]string, len(devIDSet))
	if len(devIDSet) > 0 {
		for id, meta := range loadTelemetryDeviceMeta(db, mapKeys(devIDSet)) {
			deviceNames[id] = meta.DeviceName
		}
	}
	items := make([]gin.H, 0, len(evs))
	for _, e := range evs {
		items = append(items, gin.H{
			"ts": e.Ts, "type": e.Type, "product_id": e.ProductID, "app_id": e.AppID,
			"variant_id": e.VariantID, "release_id": e.ReleaseID, "session_id": e.SessionID,
			"device_id": e.DeviceID, "device_name": deviceNames[e.DeviceID], "status": e.Status,
			"error_code": e.ErrorCode, "duration_ms": e.DurationMs, "ip": e.IP, "ua": e.UA, "extra": e.Extra,
		})
	}
	return items, total, nil
}

func AdminListEvents(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Not cached: event writes skip cache invalidation (see cacheFor).
		limit, offset := parseLimitOffset(c, 100, 1000)
		items, total, err := listEvents(db, eventFilterFromQuery(c), limit, offset)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to list events")
			return
		}
		body, err := json.Marshal(gin.H{"ok": true, "data": gin.H{"items": items, "total": total}})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "ENCODE", err.Error())
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	}
}

func applyDateRange(q *gorm.DB, col, from, to string) *gorm.DB {
	if t, err := time.Parse("2006-01-02", from); from != "" && err == nil {
		q = q.Where(col+" >= ?", t)
	}
	if t, err := time.Parse("2006-01-02", to); to != "" && err == nil {
		q = q.Where(col+" < ?", t.Add(24*time.Hour))
	}
	return q
}

func parseLimitOffset(c *gin.Context, defLimit, maxLimit int) (int, int) {
	limit, offset := defLimit, 0
	if n, err := strconv.Atoi(c.Query("limit")); err == nil && n > 0 && n <= maxLimit {
		limit = n
	}
	if n, err := strconv.Atoi(c.Query("offset")); err == nil && n >= 0 {
		offset = n
	}
	return limit, offset
}

const applePortalNameSyncNote = "Local AOTA display name updated; Apple Developer Portal device name is not automatically modified."

var (
	errInvalidDeviceID   = errors.New("device id is required")
	errInvalidDeviceName = errors.New("device_name must be 1 to 128 characters without control characters")
)

func validDeviceName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 128 && !strings.ContainsFunc(name, unicode.IsControl)
}

func iosDeviceItem(d store.IOSDevice) gin.H {
	return gin.H{
		"id": d.ID, "udid": d.UDID, "device_name": d.DeviceName, "model": d.Model, "model_name": apple.ModelName(d.Model), "os_version": d.OSVersion,
		"created_at": d.CreatedAt, "verified_at": d.VerifiedAt, "apple_registered": d.AppleRegistered,
		"apple_registered_at": d.AppleRegisteredAt, "apple_device_id": d.AppleDeviceID,
	}
}

func renameIOSDeviceByID(db *gorm.DB, id, rawName string) (store.IOSDevice, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return store.IOSDevice{}, errInvalidDeviceID
	}
	name := strings.TrimSpace(rawName)
	if !validDeviceName(name) {
		return store.IOSDevice{}, errInvalidDeviceName
	}
	var dev store.IOSDevice
	if err := db.Where("id = ?", id).First(&dev).Error; err != nil {
		return store.IOSDevice{}, err
	}
	if err := db.Model(&store.IOSDevice{}).Where("id = ?", dev.ID).Update("device_name", name).Error; err != nil {
		return store.IOSDevice{}, err
	}
	dev.DeviceName = name
	return dev, nil
}

func AdminRenameIOSDevice(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input struct {
			DeviceName *string `json:"device_name"`
			Name       *string `json:"name"`
		}
		if c.ShouldBindJSON(&input) != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid JSON payload")
			return
		}
		var rawName string
		switch {
		case input.DeviceName != nil:
			rawName = *input.DeviceName
		case input.Name != nil:
			rawName = *input.Name
		default:
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "device_name is required")
			return
		}
		dev, err := renameIOSDeviceByID(db.WithContext(c.Request.Context()), c.Param("id"), rawName)
		switch {
		case errors.Is(err, errInvalidDeviceID), errors.Is(err, errInvalidDeviceName):
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		case errors.Is(err, gorm.ErrRecordNotFound):
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "device not found")
		case err != nil:
			errJSON(c, http.StatusInternalServerError, "DB", "failed to update device name")
		default:
			out := iosDeviceItem(dev)
			if dev.AppleDeviceID != "" || dev.AppleRegistered {
				out["apple_portal_synced"] = false
				out["note"] = applePortalNameSyncNote
			}
			okJSON(c, http.StatusOK, out)
		}
	}
}

// deviceFilter selects bound iOS devices; Query matches UDID, name, model, or OS.
type deviceFilter struct {
	VariantID, AppID, Query, From, To string
	Unregistered                      bool
}

func listIOSDevices(db *gorm.DB, f deviceFilter, limit, offset int) ([]gin.H, int64, error) {
	q := db.Model(&store.IOSDevice{})
	if f.VariantID != "" {
		q = q.Joins("INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id").Where("device_app_bindings.variant_id = ?", f.VariantID)
	} else if f.AppID != "" {
		q = q.Joins("INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id").Where("device_app_bindings.app_id = ?", f.AppID)
	}
	q = applyDateRange(q, "ios_devices.created_at", f.From, f.To)
	if f.Unregistered {
		q = q.Where("ios_devices.apple_registered = ?", false)
	}
	if f.Query != "" {
		like := "%" + f.Query + "%"
		q = q.Where("ios_devices.ud_id LIKE ? OR ios_devices.device_name LIKE ? OR ios_devices.model LIKE ? OR ios_devices.os_version LIKE ?", like, like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var ds []store.IOSDevice
	if err := q.Order("ios_devices.created_at desc").Limit(limit).Offset(offset).Find(&ds).Error; err != nil {
		return nil, 0, err
	}
	items := make([]gin.H, 0, len(ds))
	for _, d := range ds {
		items = append(items, iosDeviceItem(d))
	}
	return items, total, nil
}

func AdminListIOSDevices(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, offset := parseLimitOffset(c, 100, 1000)
		items, total, err := listIOSDevices(db, deviceFilter{VariantID: c.Query("variant_id"), AppID: c.Query("app_id"), Query: c.Query("q"), From: c.Query("from"), To: c.Query("to"), Unregistered: c.Query("unregistered") == "1" || strings.EqualFold(c.Query("unregistered"), "true")}, limit, offset)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to list iOS devices")
			return
		}
		okJSON(c, http.StatusOK, gin.H{"items": items, "total": total})
	}
}

func listVariantsWithProduct(db *gorm.DB, iosOnly bool) gin.HandlerFunc {
	type row struct {
		ID, Platform, Arch, InstallerType, Identifier, DisplayName, ProductID, ProductName string
	}
	return func(c *gin.Context) {
		q := db.Table("variants").Select("variants.id, variants.platform, variants.arch, variants.installer_type, variants.identifier, variants.display_name, variants.product_id, products.name AS product_name")
		if iosOnly {
			q = q.Joins("INNER JOIN products ON products.id = variants.product_id").Where("variants.platform = ?", "ios").Order("variants.created_at asc")
		} else {
			q = q.Joins("LEFT JOIN products ON products.id = variants.product_id").Order("variants.sort_order asc, variants.created_at asc")
		}
		q = productScope(q, "variants.product_id", middleware.PrincipalFrom(c))
		var rows []row
		if q.Scan(&rows).Error != nil {
			okJSON(c, http.StatusOK, gin.H{"items": []gin.H{}})
			return
		}
		items := make([]gin.H, 0, len(rows))
		for _, r := range rows {
			it := gin.H{"id": r.ID, "identifier": r.Identifier, "display_name": r.DisplayName, "product_id": r.ProductID, "product_name": r.ProductName}
			if !iosOnly {
				it["platform"], it["arch"], it["installer_type"] = r.Platform, r.Arch, r.InstallerType
			}
			items = append(items, it)
		}
		okJSON(c, http.StatusOK, gin.H{"items": items})
	}
}

func AdminListVariants(db *gorm.DB) gin.HandlerFunc    { return listVariantsWithProduct(db, false) }
func AdminListIOSVariants(db *gorm.DB) gin.HandlerFunc { return listVariantsWithProduct(db, true) }

type csvStreamWriter struct {
	ctx     context.Context
	bw      *bufio.Writer
	w       *csv.Writer
	rowBuf  []string
	aborted bool
}

func newCSVStreamWriter(c *gin.Context, filename string, header []string) *csvStreamWriter {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", safeContentDisposition(filename))
	bw := bufio.NewWriterSize(c.Writer, csvExportBufSize)
	w := csv.NewWriter(bw)
	sw := &csvStreamWriter{
		ctx:    c.Request.Context(),
		bw:     bw,
		w:      w,
		rowBuf: make([]string, len(header)),
	}
	if err := w.Write(header); err != nil {
		sw.aborted = true
	}
	return sw
}

func (sw *csvStreamWriter) writeRowBuf() bool {
	if sw.aborted {
		return false
	}
	for i, s := range sw.rowBuf {
		sw.rowBuf[i] = safeCSVCell(s)
	}
	if err := sw.w.Write(sw.rowBuf); err != nil {
		sw.aborted = true
		return false
	}
	return true
}

func (sw *csvStreamWriter) flushBatch() bool {
	if sw.aborted {
		return false
	}
	sw.w.Flush()
	if err := sw.w.Error(); err != nil {
		sw.aborted = true
		return false
	}
	if err := sw.bw.Flush(); err != nil {
		sw.aborted = true
		return false
	}
	if sw.ctx.Err() != nil {
		sw.aborted = true
		return false
	}
	return true
}

func ExportReleases(db *gorm.DB) gin.HandlerFunc {
	type releaseCSVRow struct {
		appID         string
		variantID     string
		id            string
		version       string
		build         int64
		createdAt     time.Time
		sizeBytes     int64
		sha256        string
		downloadCount int64
		channel       string
	}
	return func(c *gin.Context) {
		sw := newCSVStreamWriter(c, "releases.csv", []string{"app_id", "variant_id", "release_id", "version", "build", "created_at", "size_bytes", "sha256", "download_count", "channel"})
		from, to := c.Query("from"), c.Query("to")
		appID, variantID := c.Query("app_id"), c.Query("variant_id")

		batch := make([]releaseCSVRow, 0, csvExportBatchSize)
		var (
			hasCursor     bool
			lastBuild     int64
			lastCreatedAt time.Time
			lastID        string
		)
		for !sw.aborted && sw.ctx.Err() == nil {
			q := applyDateRange(db.WithContext(sw.ctx).Model(&store.Release{}), "created_at", from, to).
				Select("app_id, variant_id, id, version, build, created_at, size_bytes, sha256, download_count, channel")
			if appID != "" {
				q = q.Where("app_id = ?", appID)
			}
			if variantID != "" {
				q = q.Where("variant_id = ?", variantID)
			}
			if hasCursor {
				q = q.Where("build <= ? AND (build < ? OR created_at < ? OR (created_at = ? AND id > ?))",
					lastBuild, lastBuild, lastCreatedAt, lastCreatedAt, lastID)
			}
			rows, err := q.Order("build desc, created_at desc, id asc").Limit(csvExportBatchSize).Rows()
			if err != nil {
				break
			}
			batch = batch[:0]
			var (
				sApp, sVar, sID, sVer, sSHA, sChan sql.NullString
				sBuild, sSize, sDL                 sql.NullInt64
				sCreated                           scanTime
			)
			for rows.Next() {
				if rows.Scan(&sApp, &sVar, &sID, &sVer, &sBuild, &sCreated, &sSize, &sSHA, &sDL, &sChan) == nil {
					batch = append(batch, releaseCSVRow{
						appID:         sApp.String,
						variantID:     sVar.String,
						id:            sID.String,
						version:       sVer.String,
						build:         sBuild.Int64,
						createdAt:     sCreated.Time,
						sizeBytes:     sSize.Int64,
						sha256:        sSHA.String,
						downloadCount: sDL.Int64,
						channel:       sChan.String,
					})
				}
			}
			_ = rows.Close() // Release SQLite connection before writing to the network.

			if len(batch) == 0 {
				break
			}
			for i := range batch {
				r := &batch[i]
				sw.rowBuf[0] = r.appID
				sw.rowBuf[1] = r.variantID
				sw.rowBuf[2] = r.id
				sw.rowBuf[3] = r.version
				sw.rowBuf[4] = strconv.FormatInt(r.build, 10)
				sw.rowBuf[5] = r.createdAt.Format("2006-01-02 15:04:05")
				sw.rowBuf[6] = strconv.FormatInt(r.sizeBytes, 10)
				sw.rowBuf[7] = r.sha256
				sw.rowBuf[8] = strconv.FormatInt(r.downloadCount, 10)
				sw.rowBuf[9] = r.channel
				if !sw.writeRowBuf() {
					break
				}
			}
			if !sw.flushBatch() || len(batch) < csvExportBatchSize {
				break
			}
			last := &batch[len(batch)-1]
			hasCursor = true
			lastBuild = last.build
			lastCreatedAt = last.createdAt
			lastID = last.id
		}
		sw.flushBatch()
	}
}

func ExportEvents(db *gorm.DB) gin.HandlerFunc {
	type eventCSVRow struct {
		id         uint
		ts         time.Time
		typ        string
		appID      string
		variantID  string
		releaseID  string
		ip         string
		ua         string
		extra      string
		productID  string
		sessionID  string
		deviceID   string
		status     string
		errorCode  string
		durationMs int64
	}
	return func(c *gin.Context) {
		sw := newCSVStreamWriter(c, "events.csv", []string{"ts", "type", "app_id", "variant_id", "release_id", "ip", "ua", "extra", "product_id", "session_id", "device_id", "status", "error_code", "duration_ms"})
		f := eventFilterFromQuery(c)

		batch := make([]eventCSVRow, 0, csvExportBatchSize)
		var (
			hasCursor bool
			lastTs    time.Time
			lastID    uint
		)
		for !sw.aborted && sw.ctx.Err() == nil {
			q := eventFilterQuery(db.WithContext(sw.ctx), f).
				Select("id, ts, type, app_id, variant_id, release_id, ip, ua, extra, product_id, session_id, device_id, status, error_code, duration_ms")
			if hasCursor {
				q = q.Where("ts <= ? AND (ts < ? OR id > ?)", lastTs, lastTs, lastID)
			}
			rows, err := q.Order("ts desc, id asc").Limit(csvExportBatchSize).Rows()
			if err != nil {
				break
			}
			batch = batch[:0]
			var (
				scanID                                                                       uint
				sTs                                                                          scanTime
				sType, sApp, sVar, sRel, sIP, sUA, sExtra, sProd, sSess, sDev, sStat, sErrCd sql.NullString
				sDur                                                                         sql.NullInt64
			)
			for rows.Next() {
				if rows.Scan(&scanID, &sTs, &sType, &sApp, &sVar, &sRel, &sIP, &sUA, &sExtra, &sProd, &sSess, &sDev, &sStat, &sErrCd, &sDur) == nil {
					batch = append(batch, eventCSVRow{
						id:         scanID,
						ts:         sTs.Time,
						typ:        sType.String,
						appID:      sApp.String,
						variantID:  sVar.String,
						releaseID:  sRel.String,
						ip:         sIP.String,
						ua:         sUA.String,
						extra:      sExtra.String,
						productID:  sProd.String,
						sessionID:  sSess.String,
						deviceID:   sDev.String,
						status:     sStat.String,
						errorCode:  sErrCd.String,
						durationMs: sDur.Int64,
					})
				}
			}
			_ = rows.Close() // Release SQLite connection before writing to the network.

			if len(batch) == 0 {
				break
			}
			for i := range batch {
				e := &batch[i]
				sw.rowBuf[0] = e.ts.Format("2006-01-02 15:04:05")
				sw.rowBuf[1] = e.typ
				sw.rowBuf[2] = e.appID
				sw.rowBuf[3] = e.variantID
				sw.rowBuf[4] = e.releaseID
				sw.rowBuf[5] = e.ip
				sw.rowBuf[6] = e.ua
				sw.rowBuf[7] = e.extra
				sw.rowBuf[8] = e.productID
				sw.rowBuf[9] = e.sessionID
				sw.rowBuf[10] = e.deviceID
				sw.rowBuf[11] = e.status
				sw.rowBuf[12] = e.errorCode
				sw.rowBuf[13] = strconv.FormatInt(e.durationMs, 10)
				if !sw.writeRowBuf() {
					break
				}
			}
			if !sw.flushBatch() || len(batch) < csvExportBatchSize {
				break
			}
			last := &batch[len(batch)-1]
			hasCursor = true
			lastTs = last.ts
			lastID = last.id
		}
		sw.flushBatch()
	}
}

func ExportIOSDevices(db *gorm.DB) gin.HandlerFunc {
	type deviceCSVRow struct {
		id         string
		udid       string
		deviceName string
		model      string
		osVersion  string
		createdAt  time.Time
		verifiedAt scanTime
	}
	return func(c *gin.Context) {
		sw := newCSVStreamWriter(c, "ios_devices.csv", []string{"udid", "device_name", "model", "os_version", "created_at", "verified_at"})
		appID, vid := c.Query("app_id"), c.Query("variant_id")
		from, to := c.Query("from"), c.Query("to")

		batch := make([]deviceCSVRow, 0, csvExportBatchSize)
		var (
			hasCursor     bool
			lastCreatedAt time.Time
			lastID        string
		)
		for !sw.aborted && sw.ctx.Err() == nil {
			q := applyDateRange(db.WithContext(sw.ctx).Model(&store.IOSDevice{}), "ios_devices.created_at", from, to).
				Select("ios_devices.id, ios_devices.ud_id, ios_devices.device_name, ios_devices.model, ios_devices.os_version, ios_devices.created_at, ios_devices.verified_at")
			if appID != "" && vid != "" {
				q = q.Where("EXISTS (SELECT 1 FROM device_app_bindings WHERE device_app_bindings.ud_id = ios_devices.ud_id AND device_app_bindings.app_id = ? AND device_app_bindings.variant_id = ?)", appID, vid)
			} else if appID != "" {
				q = q.Where("EXISTS (SELECT 1 FROM device_app_bindings WHERE device_app_bindings.ud_id = ios_devices.ud_id AND device_app_bindings.app_id = ?)", appID)
			} else if vid != "" {
				q = q.Where("EXISTS (SELECT 1 FROM device_app_bindings WHERE device_app_bindings.ud_id = ios_devices.ud_id AND device_app_bindings.variant_id = ?)", vid)
			}
			if hasCursor {
				q = q.Where("ios_devices.created_at <= ? AND (ios_devices.created_at < ? OR ios_devices.id < ?)",
					lastCreatedAt, lastCreatedAt, lastID)
			}
			rows, err := q.Order("ios_devices.created_at desc, ios_devices.id desc").Limit(csvExportBatchSize).Rows()
			if err != nil {
				break
			}
			batch = batch[:0]
			var (
				sID, sUDID, sName, sModel, sOS sql.NullString
				sCreated, sVerified            scanTime
			)
			for rows.Next() {
				if rows.Scan(&sID, &sUDID, &sName, &sModel, &sOS, &sCreated, &sVerified) == nil {
					batch = append(batch, deviceCSVRow{
						id:         sID.String,
						udid:       sUDID.String,
						deviceName: sName.String,
						model:      sModel.String,
						osVersion:  sOS.String,
						createdAt:  sCreated.Time,
						verifiedAt: sVerified,
					})
				}
			}
			_ = rows.Close() // Release SQLite connection before writing to the network.

			if len(batch) == 0 {
				break
			}
			for i := range batch {
				d := &batch[i]
				ver := ""
				if d.verifiedAt.Valid {
					ver = d.verifiedAt.Time.Format("2006-01-02 15:04:05")
				}
				sw.rowBuf[0] = d.udid
				sw.rowBuf[1] = d.deviceName
				sw.rowBuf[2] = d.model
				sw.rowBuf[3] = d.osVersion
				sw.rowBuf[4] = d.createdAt.Format("2006-01-02 15:04:05")
				sw.rowBuf[5] = ver
				if !sw.writeRowBuf() {
					break
				}
			}
			if !sw.flushBatch() || len(batch) < csvExportBatchSize {
				break
			}
			last := &batch[len(batch)-1]
			hasCursor = true
			lastCreatedAt = last.createdAt
			lastID = last.id
		}
		sw.flushBatch()
	}
}
