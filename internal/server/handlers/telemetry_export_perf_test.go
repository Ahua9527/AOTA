package handlers

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

// openPerfSQLiteDB opens a production-configured SQLite DB via store.OpenDB
// (WAL, MaxOpenConns(1), PrepareStmt, busy_timeout) so benchmarks and
// concurrency tests mirror real server behavior.
func openPerfSQLiteDB(tb testing.TB) *gorm.DB {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "perf.db")
	db, err := store.OpenDB(path)
	if err != nil {
		tb.Fatalf("open perf db: %v", err)
	}
	tb.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("auto migrate: %v", err)
	}
	return db
}

type perfDatasetOpts struct {
	NumEvents   int
	NumDevices  int
	NumReleases int
	NumUploads  int
	NumResigns  int
}

type perfDatasetInfo struct {
	ProductID      string
	IOSVariantID   string
	AndVariantID   string
	TargetDeviceID string
	TargetUDID     string
	TargetSession  string
	LatestRelID    string
}

// seedPerfDataset inserts realistic telemetry, device, and release records
// directly with fast SQLite transactions so even 300k-row datasets seed quickly.
func seedPerfDataset(tb testing.TB, db *gorm.DB, opts perfDatasetOpts) perfDatasetInfo {
	tb.Helper()
	base := time.Now().Add(-15 * 24 * time.Hour).Truncate(time.Second)

	settings := store.SystemSettings{
		ID:          "default",
		StorageType: "s3",
		S3Endpoint:  "https://s3.example.com",
		S3Bucket:    "aota-perf-bucket",
		S3AccessKey: "perf-ak",
		S3SecretKey: "perf-sk",
	}
	if err := db.Save(&settings).Error; err != nil {
		tb.Fatalf("save settings: %v", err)
	}

	prod := store.Product{ID: "prd_perf01", Slug: "perf-app", Name: "Perf App", Published: true, CreatedAt: base, UpdatedAt: base}
	vIOS := store.Variant{ID: "var_perf_ios", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.perf.ios", DisplayName: "iOS", Published: true, CreatedAt: base, UpdatedAt: base}
	vAnd := store.Variant{ID: "var_perf_and", ProductID: prod.ID, Platform: "android", Identifier: "com.example.perf.and", DisplayName: "Android", Published: true, CreatedAt: base, UpdatedAt: base}
	for _, rec := range []any{&prod, &vIOS, &vAnd} {
		if err := db.Create(rec).Error; err != nil {
			tb.Fatalf("seed %T: %v", rec, err)
		}
	}

	sqlDB, err := db.DB()
	if err != nil {
		tb.Fatalf("sqlDB: %v", err)
	}

	tx, err := sqlDB.Begin()
	if err != nil {
		tb.Fatalf("begin tx: %v", err)
	}

	// Seed devices
	if opts.NumDevices > 0 {
		stmt, err := tx.Prepare(`INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at, last_ip, apple_registered) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			tb.Fatalf("prepare devices: %v", err)
		}
		bindStmt, err := tx.Prepare(`INSERT INTO device_app_bindings (id, device_id, ud_id, app_id, variant_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`)
		if err != nil {
			tb.Fatalf("prepare bindings: %v", err)
		}
		for i := 0; i < opts.NumDevices; i++ {
			id := fmt.Sprintf("dev_%06d", i)
			udid := fmt.Sprintf("00008140-%016d", i)
			ts := base.Add(time.Duration(i) * time.Minute)
			var ver any
			if i%5 != 0 {
				ver = ts.Add(10 * time.Second)
			}
			if _, err := stmt.Exec(id, udid, fmt.Sprintf("Device %d", i), "iPhone16,1", "18.2", ts, ver, "10.0.0.1", i%2 == 0); err != nil {
				tb.Fatalf("insert device %d: %v", i, err)
			}
			if _, err := bindStmt.Exec(fmt.Sprintf("bind_%06d", i), id, udid, "app_perf_ios", vIOS.ID, ts); err != nil {
				tb.Fatalf("insert binding %d: %v", i, err)
			}
		}
		_ = stmt.Close()
		_ = bindStmt.Close()
	}

	// Seed releases (with realistic 2KB changelogs so SELECT * penalty is measured honestly)
	changelog := strings.Repeat("Fixed rendering glitch and improved startup speed. ", 40)
	shaHex := strings.Repeat("a", 64)
	latestRelID := "rel_000000"
	if opts.NumReleases > 0 {
		stmt, err := tx.Prepare(`INSERT INTO releases (id, app_id, variant_id, version, build, changelog, min_os, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, notarized, download_count, channel, lan_only, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			tb.Fatalf("prepare releases: %v", err)
		}
		for i := 0; i < opts.NumReleases; i++ {
			rid := fmt.Sprintf("rel_%06d", i)
			vid := vIOS.ID
			appID := "app_perf_ios"
			if i%2 == 1 {
				vid = vAnd.ID
				appID = "app_perf_and"
			}
			ts := base.Add(time.Duration(i) * time.Minute)
			storage := fmt.Sprintf("s3://uploads/%s/%s/%s/app.ipa", prod.ID, vid, rid)
			if _, err := stmt.Exec(rid, appID, vid, fmt.Sprintf("1.%d.0", i%100), int64(i+1), changelog, "16.0", int64(25<<20), shaHex, storage, "app.ipa", ".ipa", "application/octet-stream", false, int64(i%50), "canary", i%20 == 0, ts); err != nil {
				tb.Fatalf("insert release %d: %v", i, err)
			}
			latestRelID = rid
		}
		_ = stmt.Close()
	}

	// Seed events: ~67% unbound/non-iOS (device_id = ''), ~33% bound iOS, plus uploads and batch resigns
	evStmt, err := tx.Prepare(`INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		tb.Fatalf("prepare events: %v", err)
	}
	humanUA := "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1"
	botUA := "curl/8.7.1"
	types := []string{"visit", "page.view", "install", "manifest.fetch", "download", "lan.probe", "enroll.start", "udid.callback_ok", "apple.register_ok", "install.issue_feedback"}

	targetDev := "dev_000042"
	targetUDID := fmt.Sprintf("00008140-%016d", 42)
	targetSess := "ses_target_000042"

	for i := 0; i < opts.NumEvents; i++ {
		ts := base.Add(time.Duration(i) * 100 * time.Millisecond)
		typ := types[i%len(types)]
		vid := vIOS.ID
		if i%3 != 0 {
			vid = vAnd.ID
		}
		rid := latestRelID
		if opts.NumReleases > 0 {
			rid = fmt.Sprintf("rel_%06d", i%opts.NumReleases)
		}
		sid := fmt.Sprintf("ses_%06d", i%5000)
		did := ""
		if i%3 == 0 && opts.NumDevices > 0 {
			did = fmt.Sprintf("dev_%06d", i%opts.NumDevices)
		}
		ua := humanUA
		if i%25 == 0 {
			ua = botUA
		}
		extra := `{"path":"/products/perf-app"}`
		errCode := ""
		dur := int64(0)
		switch typ {
		case "download":
			extra = `{"channel":"s3"}`
		case "lan.probe":
			dur = int64(20 + i%80)
			extra = `{"lan":true}`
		case "udid.callback_ok", "apple.register_ok":
			dur = int64(1000 + i%5000)
		case "install.issue_feedback":
			errCode = "unverified_app"
			extra = `{"code":"unverified_app","note":"retry worked","phase":"done"}`
		}
		if _, err := evStmt.Exec(ts, typ, prod.ID, "", vid, rid, sid, did, "ok", errCode, dur, fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255), ua, extra); err != nil {
			tb.Fatalf("insert event %d: %v", i, err)
		}
	}

	// Add target device's events + batch resign events (device_id = '', extra mentions targetDev)
	targetBase := base.Add(time.Duration(opts.NumEvents)*100*time.Millisecond + time.Second)
	for j, typ := range []string{"visit", "bind", "udid.profile_served", "udid.callback_ok", "apple.register_ok", "install", "manifest.fetch", "download"} {
		did := ""
		if j >= 3 {
			did = targetDev
		}
		extra := ""
		if typ == "download" {
			extra = `{"channel":"lan"}`
		}
		if _, err := evStmt.Exec(targetBase.Add(time.Duration(j)*time.Second), typ, prod.ID, "", vIOS.ID, latestRelID, targetSess, did, "ok", "", int64(500), "10.9.9.9", humanUA, extra); err != nil {
			tb.Fatalf("insert target event: %v", err)
		}
	}
	numResigns := opts.NumResigns
	if numResigns == 0 {
		numResigns = 20
	}
	for i := 0; i < numResigns; i++ {
		dids := []string{fmt.Sprintf("dev_%06d", i%max(1, opts.NumDevices))}
		if i == numResigns-1 {
			dids = append(dids, targetDev)
		}
		extra := encodeExtraJSON(map[string]any{"device_ids": dids})
		typ := "resign"
		if i%10 == 5 {
			typ = "resign_failed"
		}
		if _, err := evStmt.Exec(targetBase.Add(time.Duration(10+i)*time.Second), typ, prod.ID, "", vIOS.ID, latestRelID, "", "", "ok", "", int64(4500), "127.0.0.1", "aota-server", extra); err != nil {
			tb.Fatalf("insert resign event: %v", err)
		}
	}

	// Add upload events
	for i := 0; i < opts.NumUploads; i++ {
		rid := latestRelID
		if opts.NumReleases > 0 {
			rid = fmt.Sprintf("rel_%06d", i%opts.NumReleases)
		}
		ts := base.Add(time.Duration(i) * time.Minute)
		extra := `{"upload_channel":"lan_cache","upload_source":"cli","upload_mode":"smart","storage_target":"lan_cache","transfer_ms":1200}`
		if _, err := evStmt.Exec(ts, "upload", prod.ID, "", vIOS.ID, rid, "", "", "ok", "", int64(2500), "10.1.1.1", "aota-cli/0.9.0", extra); err != nil {
			tb.Fatalf("insert upload event %d: %v", i, err)
		}
		if i%2 == 0 {
			if _, err := evStmt.Exec(ts.Add(10*time.Second), "upload.s3_synced", prod.ID, "", vIOS.ID, rid, "", "", "ok", "", int64(9000), "10.1.1.1", "aota-cli/0.9.0", `{"storage_target":"s3"}`); err != nil {
				tb.Fatalf("insert s3_synced event %d: %v", i, err)
			}
		}
	}
	_ = evStmt.Close()

	// Seed a UDIDNonce linking targetSess -> targetDev
	if opts.NumDevices > 0 {
		if _, err := tx.Exec(`INSERT INTO ud_id_nonces (nonce, variant_id, release_id, device_id, session_id, used, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"nonce_perf_target", vIOS.ID, latestRelID, targetDev, targetSess, true, targetBase, targetBase.Add(10*time.Minute)); err != nil {
			tb.Fatalf("insert nonce: %v", err)
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatalf("commit seed tx: %v", err)
	}

	return perfDatasetInfo{
		ProductID:      prod.ID,
		IOSVariantID:   vIOS.ID,
		AndVariantID:   vAnd.ID,
		TargetDeviceID: targetDev,
		TargetUDID:     targetUDID,
		TargetSession:  targetSess,
		LatestRelID:    latestRelID,
	}
}

func perfDeliveryConfig() *config.Config {
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	cfg.Server.PrivateS3 = true
	cfg.Server.LANCache.Origin = "https://lan.example.com"
	cfg.Server.LANCache.OfficeNetworks = []string{"10.0.0.0/8"}
	return cfg
}

// attachGormQueryCounter registers silent GORM callbacks on a dedicated test DB
// and returns an atomic counter that callers can reset before measuring.
func attachGormQueryCounter(db *gorm.DB) *atomic.Int64 {
	var count atomic.Int64
	name := fmt.Sprintf("perf:count_%d", time.Now().UnixNano())
	inc := func(*gorm.DB) { count.Add(1) }
	_ = db.Callback().Query().Before("gorm:query").Register(name+"_q", inc)
	_ = db.Callback().Create().Before("gorm:create").Register(name+"_c", inc)
	_ = db.Callback().Update().Before("gorm:update").Register(name+"_u", inc)
	_ = db.Callback().Delete().Before("gorm:delete").Register(name+"_d", inc)
	_ = db.Callback().Row().Before("gorm:row").Register(name+"_r", inc)
	_ = db.Callback().Raw().Before("gorm:raw").Register(name+"_raw", inc)
	return &count
}

// throttledResponseWriter simulates a slow or disconnecting HTTP client.
type throttledResponseWriter struct {
	header      http.Header
	status      int
	written     int64
	chunkDelay  time.Duration
	chunkBytes  int
	pending     int
	failAfter   int64
	writeErr    error
	cancelFn    context.CancelFunc
	mu          sync.Mutex
	totalWrites int
}

func (w *throttledResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *throttledResponseWriter) WriteHeader(code int) { w.status = code }

func (w *throttledResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.failAfter > 0 && w.written >= w.failAfter {
		if w.cancelFn != nil {
			w.cancelFn()
		}
		err := w.writeErr
		if err == nil {
			err = errors.New("client disconnected")
		}
		w.mu.Unlock()
		return 0, err
	}
	w.written += int64(len(p))
	w.pending += len(p)
	w.totalWrites++
	shouldSleep := w.chunkDelay > 0 && w.pending >= w.chunkBytes
	if shouldSleep {
		w.pending = 0
	}
	w.mu.Unlock()

	if shouldSleep {
		time.Sleep(w.chunkDelay)
	}
	return len(p), nil
}

func (w *throttledResponseWriter) Flush() {}

type discardResponseWriter struct {
	header http.Header
	status int
	bytes  int64
}

func (d *discardResponseWriter) Header() http.Header {
	if d.header == nil {
		d.header = make(http.Header)
	}
	return d.header
}
func (d *discardResponseWriter) WriteHeader(code int) { d.status = code }
func (d *discardResponseWriter) Write(p []byte) (int, error) {
	d.bytes += int64(len(p))
	return len(p), nil
}

// --- Correctness, EXPLAIN QUERY PLAN, Parity & Harsh-Condition Tests ---

func TestAdminTelemetryTraceQueryPlansUseOptimalIndexes(t *testing.T) {
	db := openPerfSQLiteDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlDB: %v", err)
	}

	explain := func(q string, args ...any) string {
		rows, err := sqlDB.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed for %q: %v", q, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan eqp: %v", err)
			}
			details = append(details, detail)
		}
		return strings.Join(details, " | ")
	}

	// 1. Batch resign queries MUST use idx_events_type_ts and NEVER idx_events_dev_ts.
	for _, typ := range []string{"resign", "resign_failed"} {
		plan := explain(
			`SELECT `+traceEventCols+` FROM events WHERE type = ? AND +device_id = '' AND extra LIKE ? ORDER BY ts desc, id desc LIMIT 50`,
			typ, "%dev_000042%",
		)
		if !strings.Contains(plan, "idx_events_type_ts") {
			t.Fatalf("batch %s plan did not use idx_events_type_ts: %s", typ, plan)
		}
		if strings.Contains(plan, "idx_events_dev_ts") {
			t.Fatalf("batch %s plan fell into idx_events_dev_ts trap: %s", typ, plan)
		}
	}

	// 2. Split device_id and session_id trace queries MUST use their dedicated indexes with no MULTI-INDEX OR.
	devPlan := explain(`SELECT `+traceEventCols+` FROM events WHERE device_id = ? ORDER BY ts desc, id desc LIMIT 200`, "dev_000042")
	if !strings.Contains(devPlan, "idx_events_dev_ts") || strings.Contains(devPlan, "MULTI-INDEX OR") {
		t.Fatalf("unexpected device trace plan: %s", devPlan)
	}
	sessPlan := explain(`SELECT `+traceEventCols+` FROM events WHERE session_id = ? ORDER BY ts desc, id desc LIMIT 200`, "ses_target_000042")
	if !strings.Contains(sessPlan, "idx_events_sess_ts") || strings.Contains(sessPlan, "MULTI-INDEX OR") {
		t.Fatalf("unexpected session trace plan: %s", sessPlan)
	}

	// 3. ExportEvents keyset pagination MUST use idx_events_ts with ZERO Temp B-Tree.
	evExportPlan := explain(`SELECT id, ts, type FROM events WHERE ts <= ? AND (ts < ? OR id > ?) ORDER BY ts desc, id asc LIMIT 2000`, time.Now(), time.Now(), 100)
	if !strings.Contains(evExportPlan, "idx_events_ts") || strings.Contains(evExportPlan, "TEMP B-TREE") {
		t.Fatalf("unexpected ExportEvents keyset plan: %s", evExportPlan)
	}
}

func TestAdminTelemetryTraceBatchResignAndSplitMergeParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	now := time.Now().Truncate(time.Second)

	prod := store.Product{ID: "prd_tr1", Slug: "trace-app", Name: "Trace App", Published: true}
	vIOS := store.Variant{ID: "var_tr1", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.tr", Published: true}
	rel := store.Release{ID: "rel_tr1", VariantID: vIOS.ID, Version: "1.2.3", Build: 42}
	dev := store.IOSDevice{ID: "dev_tr_1", UDID: "00008140-TRACE0000001", DeviceName: "QA Phone", Model: "iPhone16,1", OSVersion: "18.2"}
	nonce := store.UDIDNonce{Nonce: "n_tr1", VariantID: vIOS.ID, ReleaseID: rel.ID, DeviceID: dev.ID, SessionID: "ses_trace_alpha01", Used: true, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	for _, rec := range []any{&prod, &vIOS, &rel, &dev, &nonce} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	seedEvents := []store.Event{
		{Type: "visit", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: "ses_trace_alpha01", Ts: now.Add(1 * time.Second)},
		{Type: "apple.register_ok", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, DeviceID: dev.ID, Ts: now.Add(2 * time.Second)},
		// Batch resign mentioning exact dev.ID (device_id == "")
		{Type: "resign", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, DeviceID: "", Extra: `{"device_ids":["dev_other","dev_tr_1"]}`, Ts: now.Add(3 * time.Second)},
		// Batch resign_failed mentioning exact dev.ID (device_id == "")
		{Type: "resign_failed", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, DeviceID: "", ErrorCode: "SIGNING_FAILED", Extra: `{"device_ids":["dev_tr_1"]}`, Ts: now.Add(4 * time.Second)},
		// Substring trap: dev_tr_10 MUST NOT match dev_tr_1!
		{Type: "resign", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, DeviceID: "", Extra: `{"device_ids":["dev_tr_10"]}`, Ts: now.Add(5 * time.Second)},
		// Second linked session discovered via device_id event
		{Type: "download", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: "ses_trace_beta002", DeviceID: dev.ID, Ts: now.Add(6 * time.Second)},
		{Type: "install.issue_feedback", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: "ses_trace_beta002", ErrorCode: "unverified_app", Ts: now.Add(7 * time.Second)},
	}
	if err := db.Create(&seedEvents).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	g := gin.New()
	g.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))

	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?device_id="+dev.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("trace status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Total          int      `json:"total"`
			LinkedSessions []string `json:"linked_sessions"`
			Events         []struct {
				Type  string `json:"type"`
				Extra string `json:"extra"`
			} `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.OK {
		t.Fatalf("decode trace: err=%v body=%s", err, w.Body.String())
	}
	// Expect 6 events in exact chronological order (dev_tr_10 excluded).
	wantTypes := []string{"visit", "apple.register_ok", "resign", "resign_failed", "download", "install.issue_feedback"}
	if resp.Data.Total != len(wantTypes) {
		t.Fatalf("expected %d events, got %d (%+v)", len(wantTypes), resp.Data.Total, resp.Data.Events)
	}
	for i, want := range wantTypes {
		if resp.Data.Events[i].Type != want {
			t.Fatalf("event[%d].type = %q, want %q", i, resp.Data.Events[i].Type, want)
		}
	}
	if strings.Join(resp.Data.LinkedSessions, ",") != "ses_trace_alpha01,ses_trace_beta002" {
		t.Fatalf("unexpected linked_sessions: %v", resp.Data.LinkedSessions)
	}
}

func TestAdminTelemetrySummaryCacheAndInvalidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openPerfSQLiteDB(t)
	db.Logger = logger.Discard
	seedPerfDataset(t, db, perfDatasetOpts{NumEvents: 500, NumDevices: 120, NumReleases: 30, NumUploads: 40})
	cfg := perfDeliveryConfig()
	sqlCount := attachGormQueryCounter(db)

	g := gin.New()
	g.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))

	// 1. Cold call populates cache.
	sqlCount.Store(0)
	wCold := httptest.NewRecorder()
	g.ServeHTTP(wCold, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
	if wCold.Code != http.StatusOK {
		t.Fatalf("cold status=%d", wCold.Code)
	}
	coldSQL := sqlCount.Load()
	if coldSQL == 0 {
		t.Fatal("expected cold summary to query DB")
	}

	// 2. Warm call hits cache with 0 SQL and byte-for-byte identical response.
	sqlCount.Store(0)
	wWarm := httptest.NewRecorder()
	g.ServeHTTP(wWarm, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
	if wWarm.Code != http.StatusOK {
		t.Fatalf("warm status=%d", wWarm.Code)
	}
	if got := sqlCount.Load(); got != 0 {
		t.Fatalf("expected 0 SQL queries on warm summary cache hit, got %d", got)
	}
	if !bytes.Equal(wCold.Body.Bytes(), wWarm.Body.Bytes()) {
		t.Fatal("warm cached summary body differs from cold summary body")
	}

	// 3. Different query params must not collide.
	sqlCount.Store(0)
	wBots := httptest.NewRecorder()
	g.ServeHTTP(wBots, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30&include_bots=1", nil))
	if wBots.Code != http.StatusOK || sqlCount.Load() == 0 {
		t.Fatalf("expected cache miss for include_bots=1, status=%d sql=%d", wBots.Code, sqlCount.Load())
	}

	// 4. Non-event DB mutation immediately invalidates cached summary.
	if err := db.Model(&store.Product{}).Where("id = ?", "prd_perf01").Update("name", "Renamed Perf App").Error; err != nil {
		t.Fatalf("rename product: %v", err)
	}
	sqlCount.Store(0)
	wAfterMut := httptest.NewRecorder()
	g.ServeHTTP(wAfterMut, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
	if sqlCount.Load() == 0 {
		t.Fatal("expected product update to invalidate telemetry summary cache")
	}
	if !strings.Contains(wAfterMut.Body.String(), "Renamed Perf App") {
		t.Fatalf("expected updated product name after invalidation, got body snippet: %.200s", wAfterMut.Body.String())
	}

	// 5. ConfigureDBReadCache(db, 0) disables summary caching completely.
	ConfigureDBReadCache(db, 0)
	defer ConfigureDBReadCache(db, cacheTTL)
	sqlCount.Store(0)
	wUncached := httptest.NewRecorder()
	g.ServeHTTP(wUncached, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
	if sqlCount.Load() == 0 {
		t.Fatal("expected ConfigureDBReadCache(db, 0) to bypass summary cache")
	}
	if !bytes.Equal(wAfterMut.Body.Bytes(), wUncached.Body.Bytes()) {
		t.Fatal("uncached summary body differs from cached body")
	}
}

func TestIsAutomatedTelemetryUAParity(t *testing.T) {
	refIsBot := func(ua string) bool {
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

	cases := []string{
		"",
		"   ",
		"curl",
		"a/b",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1",
		"com.apple.appstored/1.0 iOS/18.7",
		"Profile/1.0",
		"aota-cli/0.9.0 (darwin; arm64)",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 HeadlessChrome/120.0.0.0 Safari/537.36",
		"Mozilla/5.0 中文浏览器/1.0",
		"Mozilla/5.0 中文 GoogleBot/2.1",
		strings.Repeat("Mozilla/5.0 ", 30) + "Googlebot/2.1",
		strings.Repeat("Mozilla/5.0 ", 30) + "Safari/604.1",
	}
	for _, tok := range automatedTelemetryUATokens {
		cases = append(cases,
			tok,
			strings.ToUpper(tok),
			"Prefix-"+strings.ToUpper(tok[:2])+tok[2:]+"-Suffix/1.0",
			"  "+tok+"  ",
		)
	}
	for _, tc := range cases {
		got := isAutomatedTelemetryUA(tc)
		want := refIsBot(tc)
		if got != want {
			t.Fatalf("isAutomatedTelemetryUA(%q) = %v, want %v", tc, got, want)
		}
	}

	humanUA := "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1"
	allocs := testing.AllocsPerRun(1000, func() {
		if isAutomatedTelemetryUA(humanUA) {
			t.Fatal("human UA flagged as bot")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/run for ASCII UA, got %.1f", allocs)
	}
}

func TestPostEventSQLReductionAndUDIDBindFreshness(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openPerfSQLiteDB(t)
	db.Logger = logger.Discard
	info := seedPerfDataset(t, db, perfDatasetOpts{NumEvents: 100, NumDevices: 10, NumReleases: 10})
	sqlCount := attachGormQueryCounter(db)

	g := gin.New()
	g.POST("/events", PostEvent(db))

	post := func(payload string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /events status=%d body=%s", w.Code, w.Body.String())
		}
	}

	// 1. Warm non-iOS variant metadata once, then even brand-new sessions execute only 1 SQL (INSERT).
	post(fmt.Sprintf(`{"type":"visit","variant_id":%q,"release_id":%q,"session_id":"ses_and_warm_001"}`, info.AndVariantID, info.LatestRelID))
	sqlCount.Store(0)
	post(fmt.Sprintf(`{"type":"visit","variant_id":%q,"release_id":%q,"session_id":"ses_and_brandnew2"}`, info.AndVariantID, info.LatestRelID))
	if got := sqlCount.Load(); got != 1 {
		t.Fatalf("expected 1 SQL for non-iOS PostEvent (brand-new session), got %d", got)
	}

	// 2. Unbound iOS session: 1st event populates negative sid->dev cache, 2nd event executes only 1 SQL.
	iosSid := "ses_ios_fresh_bind1"
	post(fmt.Sprintf(`{"type":"visit","variant_id":%q,"release_id":%q,"session_id":%q}`, info.IOSVariantID, info.LatestRelID, iosSid))
	sqlCount.Store(0)
	post(fmt.Sprintf(`{"type":"bind","variant_id":%q,"release_id":%q,"session_id":%q}`, info.IOSVariantID, info.LatestRelID, iosSid))
	if got := sqlCount.Load(); got != 1 {
		t.Fatalf("expected 1 SQL for repeat-session iOS PostEvent, got %d", got)
	}

	// 3. Once UDID enrollment binds iosSid -> dev_000001 (updating ud_id_nonces),
	// negative cache MUST invalidate immediately so the next PostEvent attaches dev_000001.
	now := time.Now()
	if err := db.Create(&store.UDIDNonce{
		Nonce:     "nonce_fresh_bind1",
		VariantID: info.IOSVariantID,
		ReleaseID: info.LatestRelID,
		DeviceID:  "dev_000001",
		SessionID: iosSid,
		Used:      true,
		CreatedAt: now,
		ExpiresAt: now.Add(10 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("create nonce: %v", err)
	}
	post(fmt.Sprintf(`{"type":"install","variant_id":%q,"release_id":%q,"session_id":%q}`, info.IOSVariantID, info.LatestRelID, iosSid))

	var lastEv store.Event
	if err := db.Where("session_id = ? AND type = ?", iosSid, "install").Order("id desc").First(&lastEv).Error; err != nil {
		t.Fatalf("load install event: %v", err)
	}
	if lastEv.DeviceID != "dev_000001" {
		t.Fatalf("stale negative session cache: got device_id=%q, want dev_000001", lastEv.DeviceID)
	}
	if lastEv.ProductID != info.ProductID {
		t.Fatalf("expected resolved product_id=%q, got %q", info.ProductID, lastEv.ProductID)
	}
}

func TestCSVExportsByteForByteParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openPerfSQLiteDB(t)
	base := time.Now().Add(-72 * time.Hour).Truncate(time.Second)

	// Seed 4,250 events (3 batches of 2,000), including 40 identical-timestamp rows
	// straddling the 2,000-row batch boundary, formula-injection cells, quotes, and newlines.
	sqlDB, _ := db.DB()
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}

	evStmt, err := tx.Prepare(`INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare events: %v", err)
	}
	boundaryTs := base.Add(2000 * time.Second)
	for i := 0; i < 4250; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if i >= 1980 && i < 2020 {
			ts = boundaryTs // 40 ties right across batch 1 / batch 2 boundary
		}
		ua := "Mozilla/5.0"
		extra := `{"channel":"s3"}`
		if i%100 == 0 {
			ua = `=HYPERLINK("http://evil.example")`
			extra = "-SUM(1,2)"
		} else if i%100 == 1 {
			ua = "+1+1"
			extra = "-42"
		} else if i%100 == 2 {
			ua = "line1\nline2,\"quoted\""
			extra = "@cmd"
		}
		vid := "var_csv_a"
		if i%3 == 0 {
			vid = "var_csv_b"
		}
		if _, err := evStmt.Exec(ts, "download", "prd_csv", "app_csv", vid, fmt.Sprintf("rel_%04d", i%50), fmt.Sprintf("ses_%04d", i%200), fmt.Sprintf("dev_%04d", i%100), "ok", "", int64(i%500), "10.0.0.1", ua, extra); err != nil {
			t.Fatalf("insert event %d: %v", i, err)
		}
	}
	_ = evStmt.Close()

	// Seed 2,350 releases (2 batches of 2,000) with ties on (build, created_at) across boundary and large changelogs.
	relStmt, err := tx.Prepare(`INSERT INTO releases (id, app_id, variant_id, version, build, changelog, size_bytes, sha256, storage_path, download_count, channel, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare releases: %v", err)
	}
	bigChangelog := strings.Repeat("Release notes paragraph.\n", 100)
	relBoundaryTs := base.Add(1500 * time.Minute)
	for i := 0; i < 2350; i++ {
		build := int64(i / 5)
		ts := base.Add(time.Duration(i) * time.Minute)
		if i >= 1980 && i < 2020 {
			build = 400
			ts = relBoundaryTs
		}
		ver := fmt.Sprintf("1.%d.0", i)
		ch := "canary"
		if i%77 == 0 {
			ver = "=1+1"
			ch = "+beta"
		}
		vid := "var_csv_a"
		appID := "app_csv_a"
		if i%4 == 0 {
			vid = "var_csv_b"
			appID = "app_csv_b"
		}
		if _, err := relStmt.Exec(fmt.Sprintf("rel_%05d", i), appID, vid, ver, build, bigChangelog, int64(1024+i), strings.Repeat("a", 64), "s3://k", int64(i%30), ch, ts); err != nil {
			t.Fatalf("insert release %d: %v", i, err)
		}
	}
	_ = relStmt.Close()

	// Seed 2,300 iOS devices (2 batches) with duplicate bindings, NULL verified_at, ties across boundary, and formula names.
	devStmt, err := tx.Prepare(`INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare devices: %v", err)
	}
	bindStmt, err := tx.Prepare(`INSERT INTO device_app_bindings (id, device_id, ud_id, app_id, variant_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare bindings: %v", err)
	}
	devBoundaryTs := base.Add(1200 * time.Minute)
	for i := 0; i < 2300; i++ {
		id := fmt.Sprintf("dev_%05d", i)
		udid := fmt.Sprintf("00008140-%016d", i)
		ts := base.Add(time.Duration(i) * time.Minute)
		if i >= 1985 && i < 2015 {
			ts = devBoundaryTs
		}
		name := fmt.Sprintf("Phone %d", i)
		if i%50 == 0 {
			name = "=CMD|'calc'"
		}
		var ver any
		if i%3 != 0 {
			ver = ts.Add(30 * time.Second)
		}
		if _, err := devStmt.Exec(id, udid, name, "iPhone16,2", "18.1", ts, ver); err != nil {
			t.Fatalf("insert device %d: %v", i, err)
		}
		// Insert two bindings for the same device to verify deduplication parity.
		if _, err := bindStmt.Exec(fmt.Sprintf("b1_%05d", i), id, udid, "app_csv_a", "var_csv_a", ts); err != nil {
			t.Fatalf("insert binding1 %d: %v", i, err)
		}
		if i%2 == 0 {
			if _, err := bindStmt.Exec(fmt.Sprintf("b2_%05d", i), id, udid, "app_csv_a", "var_csv_a", ts.Add(time.Second)); err != nil {
				t.Fatalf("insert binding2 %d: %v", i, err)
			}
		}
	}
	_ = devStmt.Close()
	_ = bindStmt.Close()

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	// Reference legacy single-cursor encoders (using GORM ScanRows & exact original formatting).
	legacyWriteCSV := func(header []string, rowsFn func(emit func(...string))) []byte {
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		_ = w.Write(header)
		rowsFn(func(cols ...string) {
			for i, s := range cols {
				cols[i] = safeCSVCell(s)
			}
			_ = w.Write(cols)
		})
		w.Flush()
		return buf.Bytes()
	}

	// 1. ExportEvents parity (unfiltered + filtered)
	for _, query := range []string{"", "?variant_id=var_csv_a"} {
		g := gin.New()
		g.GET("/events.csv", ExportEvents(db))
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/events.csv"+query, nil))

		f := eventFilter{}
		if query != "" {
			f.VariantID = "var_csv_a"
		}
		want := legacyWriteCSV(
			[]string{"ts", "type", "app_id", "variant_id", "release_id", "ip", "ua", "extra", "product_id", "session_id", "device_id", "status", "error_code", "duration_ms"},
			func(emit func(...string)) {
				rows, err := eventFilterQuery(db, f).Order("ts desc, id asc").Rows()
				if err != nil {
					t.Fatalf("legacy events rows: %v", err)
				}
				defer rows.Close()
				for rows.Next() {
					var e store.Event
					if err := db.ScanRows(rows, &e); err != nil {
						t.Fatalf("scan event: %v", err)
					}
					emit(e.Ts.Format("2006-01-02 15:04:05"), e.Type, e.AppID, e.VariantID, e.ReleaseID, e.IP, e.UA, e.Extra, e.ProductID, e.SessionID, e.DeviceID, e.Status, e.ErrorCode, strconv.FormatInt(e.DurationMs, 10))
				}
			},
		)
		if !bytes.Equal(rr.Body.Bytes(), want) {
			t.Fatalf("ExportEvents(%q) byte mismatch: got %d bytes, want %d bytes", query, rr.Body.Len(), len(want))
		}
	}

	// 2. ExportReleases parity (unfiltered + filtered)
	for _, query := range []string{"", "?variant_id=var_csv_b"} {
		g := gin.New()
		g.GET("/releases.csv", ExportReleases(db))
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/releases.csv"+query, nil))

		want := legacyWriteCSV(
			[]string{"app_id", "variant_id", "release_id", "version", "build", "created_at", "size_bytes", "sha256", "download_count", "channel"},
			func(emit func(...string)) {
				q := db.Model(&store.Release{})
				if query != "" {
					q = q.Where("variant_id = ?", "var_csv_b")
				}
				rows, err := q.Order("build desc, created_at desc, id asc").Rows()
				if err != nil {
					t.Fatalf("legacy releases rows: %v", err)
				}
				defer rows.Close()
				for rows.Next() {
					var r store.Release
					if err := db.ScanRows(rows, &r); err != nil {
						t.Fatalf("scan release: %v", err)
					}
					emit(r.AppID, r.VariantID, r.ID, r.Version, strconv.FormatInt(r.Build, 10), r.CreatedAt.Format("2006-01-02 15:04:05"), strconv.FormatInt(r.SizeBytes, 10), r.SHA256, strconv.FormatInt(r.DownloadCount, 10), r.Channel)
				}
			},
		)
		if !bytes.Equal(rr.Body.Bytes(), want) {
			t.Fatalf("ExportReleases(%q) byte mismatch: got %d bytes, want %d bytes", query, rr.Body.Len(), len(want))
		}
	}

	// 3. ExportIOSDevices parity (unfiltered + variant_id filtered with duplicate bindings)
	for _, query := range []string{"", "?variant_id=var_csv_a", "?app_id=app_csv_a&variant_id=var_csv_a"} {
		g := gin.New()
		g.GET("/ios_devices.csv", ExportIOSDevices(db))
		rr := httptest.NewRecorder()
		g.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/ios_devices.csv"+query, nil))

		want := legacyWriteCSV(
			[]string{"udid", "device_name", "model", "os_version", "created_at", "verified_at"},
			func(emit func(...string)) {
				q := db.Model(&store.IOSDevice{})
				if query != "" {
					q = q.Joins("INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id").
						Where("device_app_bindings.variant_id = ?", "var_csv_a").
						Distinct("ios_devices.*")
					if strings.Contains(query, "app_id=") {
						q = q.Where("device_app_bindings.app_id = ?", "app_csv_a")
					}
				}
				rows, err := q.Order("ios_devices.created_at desc, ios_devices.id desc").Rows()
				if err != nil {
					t.Fatalf("legacy devices rows: %v", err)
				}
				defer rows.Close()
				for rows.Next() {
					var d store.IOSDevice
					if err := db.ScanRows(rows, &d); err != nil {
						t.Fatalf("scan device: %v", err)
					}
					ver := ""
					if d.VerifiedAt != nil {
						ver = d.VerifiedAt.Format("2006-01-02 15:04:05")
					}
					emit(d.UDID, d.DeviceName, d.Model, d.OSVersion, d.CreatedAt.Format("2006-01-02 15:04:05"), ver)
				}
			},
		)
		if !bytes.Equal(rr.Body.Bytes(), want) {
			t.Fatalf("ExportIOSDevices(%q) byte mismatch: got %d bytes, want %d bytes", query, rr.Body.Len(), len(want))
		}
	}
}

// TestCSVExportSlowClientDoesNotStarveConcurrentReaders verifies that a slow
// HTTP client (>500ms download) never holds SQLite's MaxOpenConns(1) cursor
// across network writes and keeps 16 concurrent readers responsive.
func TestCSVExportSlowClientDoesNotStarveConcurrentReaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openPerfSQLiteDB(t)
	seedPerfDataset(t, db, perfDatasetOpts{NumEvents: 10_000, NumDevices: 50, NumReleases: 20})

	r := gin.New()
	r.GET("/admin/exports/events.csv", ExportEvents(db))

	// Throttled writer sleeps 50ms every 128KB (~20 chunks -> ~1s download).
	tw := &throttledResponseWriter{chunkDelay: 50 * time.Millisecond, chunkBytes: 128 * 1024}

	var exportDone atomic.Bool
	exportStarted := make(chan struct{})
	var exportDur time.Duration
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		close(exportStarted)
		req := httptest.NewRequest(http.MethodGet, "/admin/exports/events.csv", nil)
		r.ServeHTTP(tw, req)
		exportDur = time.Since(start)
		exportDone.Store(true)
	}()

	<-exportStarted
	time.Sleep(30 * time.Millisecond)

	const readers = 16
	var latMu sync.Mutex
	var latencies []time.Duration
	var readWg sync.WaitGroup
	for i := 0; i < readers; i++ {
		readWg.Add(1)
		go func() {
			defer readWg.Done()
			for !exportDone.Load() {
				t0 := time.Now()
				var cnt int64
				if err := db.Model(&store.Product{}).Count(&cnt).Error; err != nil {
					t.Errorf("concurrent reader failed: %v", err)
					return
				}
				dt := time.Since(t0)
				latMu.Lock()
				latencies = append(latencies, dt)
				latMu.Unlock()
				time.Sleep(15 * time.Millisecond)
			}
		}()
	}

	wg.Wait()
	readWg.Wait()

	slices.Sort(latencies)
	if len(latencies) < 100 {
		t.Fatalf("expected >=100 concurrent reader completions during slow export, got %d (starved!)", len(latencies))
	}
	p50 := latencies[len(latencies)/2]
	p99 := latencies[int(float64(len(latencies)-1)*0.99)]
	maxLat := latencies[len(latencies)-1]
	t.Logf("Slow CSV export: exportDur=%v bytes=%d readerSamples=%d p50=%v p99=%v max=%v",
		exportDur, tw.written, len(latencies), p50, p99, maxLat)

	if tw.written < 2<<20 {
		t.Fatalf("expected full CSV payload (>2MB), got %d bytes", tw.written)
	}
	if p99 > 100*time.Millisecond {
		t.Fatalf("concurrent reader p99 starved during slow CSV export: p99=%v (max=%v)", p99, maxLat)
	}
}

func TestCSVExportClientDisconnectCancelsCleanly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openPerfSQLiteDB(t)
	db.Logger = logger.Discard
	seedPerfDataset(t, db, perfDatasetOpts{NumEvents: 10_000, NumDevices: 5_000, NumReleases: 6_000})
	sqlCount := attachGormQueryCounter(db)

	r := gin.New()
	r.GET("/events.csv", ExportEvents(db))
	r.GET("/releases.csv", ExportReleases(db))
	r.GET("/ios_devices.csv", ExportIOSDevices(db))

	for _, tc := range []struct {
		name       string
		path       string
		maxBatches int64
	}{
		{"events", "/events.csv", 2},
		{"releases", "/releases.csv", 2},
		{"ios_devices", "/ios_devices.csv", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tw := &throttledResponseWriter{
				failAfter: 64 * 1024, // fail right after first buffered flush
				cancelFn:  cancel,
			}
			sqlCount.Store(0)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil).WithContext(ctx)
			r.ServeHTTP(tw, req)
			queries := sqlCount.Load()
			if queries == 0 || queries > tc.maxBatches {
				t.Fatalf("%s disconnect should abort after 1..%d SQL batches, ran %d", tc.name, tc.maxBatches, queries)
			}
		})
	}
}

// TestPerfPeakHeapAndSQLSnapshot prints a deterministic snapshot of latency and
// allocation volume across the major 100k-scale paths.
func TestPerfPeakHeapAndSQLSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 100k snapshot in -short mode")
	}
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(t)
	info := seedPerfDataset(t, db, perfDatasetOpts{
		NumEvents:   100_000,
		NumDevices:  5_000,
		NumReleases: 5_000,
		NumUploads:  5_000,
		NumResigns:  200,
	})
	cfg := perfDeliveryConfig()

	r := gin.New()
	r.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))
	r.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))
	r.GET("/admin/exports/events.csv", ExportEvents(db))

	measure := func(name string, fn func()) {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		t0 := time.Now()
		fn()
		dt := time.Since(t0)
		runtime.ReadMemStats(&after)
		t.Logf("SNAPSHOT %-32s dur=%-10v totalAlloc=%.2fMB mallocs=%d",
			name, dt.Round(time.Microsecond), float64(after.TotalAlloc-before.TotalAlloc)/(1024*1024), after.Mallocs-before.Mallocs)
	}

	ConfigureDBReadCache(db, 0)
	measure("Summary_100k_Cold", func() {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("summary cold status=%d", rr.Code)
		}
	})
	ConfigureDBReadCache(db, cacheTTL)
	{
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
	}
	measure("Summary_100k_Warm", func() {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("summary warm status=%d", rr.Code)
		}
	})
	measure("Trace_100k", func() {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?device_id="+info.TargetDeviceID, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("trace status=%d", rr.Code)
		}
	})
	measure("ExportEvents_100k", func() {
		rr := &discardResponseWriter{}
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/exports/events.csv", nil))
		if rr.bytes == 0 {
			t.Fatalf("empty export")
		}
	})
}

// --- Benchmarks ---

func BenchmarkAdminTelemetryTrace_10k(b *testing.B) {
	benchAdminTelemetryTrace(b, 10_000, 1_000, 200)
}

func BenchmarkAdminTelemetryTrace_300k(b *testing.B) {
	benchAdminTelemetryTrace(b, 300_000, 5_000, 500)
}

func benchAdminTelemetryTrace(b *testing.B, numEvents, numDevices, numResigns int) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	info := seedPerfDataset(b, db, perfDatasetOpts{
		NumEvents:   numEvents,
		NumDevices:  numDevices,
		NumReleases: 200,
		NumResigns:  numResigns,
	})
	r := gin.New()
	r.GET("/admin/api/telemetry/trace", AdminTelemetryTrace(db))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/trace?device_id="+info.TargetDeviceID, nil)
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
}

func BenchmarkAdminTelemetrySummary_10k_Cold(b *testing.B) {
	benchAdminTelemetrySummary(b, perfDatasetOpts{NumEvents: 10_000, NumDevices: 1_000, NumReleases: 200, NumUploads: 200}, false)
}

func BenchmarkAdminTelemetrySummary_100k_5kDevs_5kUploads_Cold(b *testing.B) {
	benchAdminTelemetrySummary(b, perfDatasetOpts{NumEvents: 100_000, NumDevices: 5_000, NumReleases: 5_000, NumUploads: 5_000}, false)
}

func BenchmarkAdminTelemetrySummary_100k_5kDevs_5kUploads_Warm(b *testing.B) {
	benchAdminTelemetrySummary(b, perfDatasetOpts{NumEvents: 100_000, NumDevices: 5_000, NumReleases: 5_000, NumUploads: 5_000}, true)
}

func benchAdminTelemetrySummary(b *testing.B, opts perfDatasetOpts, warm bool) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	seedPerfDataset(b, db, opts)
	cfg := perfDeliveryConfig()
	if !warm {
		ConfigureDBReadCache(db, 0)
	}
	r := gin.New()
	r.GET("/admin/api/telemetry/summary", AdminTelemetrySummary(db, cfg))

	if warm {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("warmup status=%d", rr.Code)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/telemetry/summary?days=30", nil))
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
}

func BenchmarkPostEvent_NonIOS(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	db.Logger = logger.Discard
	info := seedPerfDataset(b, db, perfDatasetOpts{NumEvents: 1_000, NumDevices: 100, NumReleases: 50})
	r := gin.New()
	r.POST("/events", PostEvent(db))

	payload := fmt.Sprintf(`{"type":"visit","variant_id":%q,"release_id":%q,"session_id":"ses_nonios_bench01","status":"ok"}`, info.AndVariantID, info.LatestRelID)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		b.Fatalf("warmup status=%d", rr.Code)
	}

	sqlCount := attachGormQueryCounter(db)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			b.Fatalf("status=%d", rr.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(sqlCount.Load())/float64(b.N), "sql/op")
}

func BenchmarkPostEvent_IOSRepeatSession(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	db.Logger = logger.Discard
	info := seedPerfDataset(b, db, perfDatasetOpts{NumEvents: 1_000, NumDevices: 100, NumReleases: 50})
	r := gin.New()
	r.POST("/events", PostEvent(db))

	payload := fmt.Sprintf(`{"type":"visit","variant_id":%q,"release_id":%q,"session_id":"ses_ios_unbound01","status":"ok"}`, info.IOSVariantID, info.LatestRelID)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rr, req)

	sqlCount := attachGormQueryCounter(db)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			b.Fatalf("status=%d", rr.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(sqlCount.Load())/float64(b.N), "sql/op")
}

func BenchmarkExportEvents_10k(b *testing.B) {
	benchExportEvents(b, 10_000)
}

func BenchmarkExportEvents_100k(b *testing.B) {
	benchExportEvents(b, 100_000)
}

func benchExportEvents(b *testing.B, numEvents int) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	seedPerfDataset(b, db, perfDatasetOpts{NumEvents: numEvents, NumDevices: 100, NumReleases: 100})
	r := gin.New()
	r.GET("/admin/exports/events.csv", ExportEvents(db))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := &discardResponseWriter{}
		req := httptest.NewRequest(http.MethodGet, "/admin/exports/events.csv", nil)
		r.ServeHTTP(rr, req)
		if rr.status != 0 && rr.status != http.StatusOK {
			b.Fatalf("status=%d", rr.status)
		}
	}
}

func BenchmarkExportReleases_10k(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	seedPerfDataset(b, db, perfDatasetOpts{NumEvents: 100, NumDevices: 10, NumReleases: 10_000})
	r := gin.New()
	r.GET("/admin/exports/releases.csv", ExportReleases(db))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := &discardResponseWriter{}
		req := httptest.NewRequest(http.MethodGet, "/admin/exports/releases.csv", nil)
		r.ServeHTTP(rr, req)
		if rr.status != 0 && rr.status != http.StatusOK {
			b.Fatalf("status=%d", rr.status)
		}
	}
}

func BenchmarkExportIOSDevices_5k(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db := openPerfSQLiteDB(b)
	info := seedPerfDataset(b, db, perfDatasetOpts{NumEvents: 100, NumDevices: 5_000, NumReleases: 10})
	r := gin.New()
	r.GET("/admin/exports/ios_devices.csv", ExportIOSDevices(db))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := &discardResponseWriter{}
		req := httptest.NewRequest(http.MethodGet, "/admin/exports/ios_devices.csv?variant_id="+info.IOSVariantID, nil)
		r.ServeHTTP(rr, req)
		if rr.status != 0 && rr.status != http.StatusOK {
			b.Fatalf("status=%d", rr.status)
		}
	}
}
