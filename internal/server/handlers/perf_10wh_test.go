package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// sqlMetrics tracks SQL statement counts, rows scanned/affected, and peak bind
// parameter count across GORM operations for D1 safety and 10WH verification.
type sqlMetrics struct {
	queries   atomic.Int64
	rows      atomic.Int64
	maxParams atomic.Int64
	enabled   atomic.Bool
}

func (m *sqlMetrics) reset() {
	m.queries.Store(0)
	m.rows.Store(0)
	m.maxParams.Store(0)
	m.enabled.Store(true)
}

func (m *sqlMetrics) pause() {
	m.enabled.Store(false)
}

func (m *sqlMetrics) record(db *gorm.DB) {
	if !m.enabled.Load() {
		return
	}
	m.queries.Add(1)
	if db.RowsAffected > 0 {
		m.rows.Add(db.RowsAffected)
	}
	n := int64(len(db.Statement.Vars))
	for {
		cur := m.maxParams.Load()
		if n <= cur || m.maxParams.CompareAndSwap(cur, n) {
			break
		}
	}
}

func attachSQLMetrics(t testing.TB, db *gorm.DB) *sqlMetrics {
	t.Helper()
	m := &sqlMetrics{}
	name := "perf10wh_metrics"
	_ = db.Callback().Query().After("gorm:query").Register(name+"_q", m.record)
	_ = db.Callback().Create().After("gorm:create").Register(name+"_c", m.record)
	_ = db.Callback().Update().After("gorm:update").Register(name+"_u", m.record)
	_ = db.Callback().Delete().After("gorm:delete").Register(name+"_d", m.record)
	_ = db.Callback().Raw().After("gorm:raw").Register(name+"_raw", m.record)
	_ = db.Callback().Row().After("gorm:row").Register(name+"_row", m.record)
	return m
}

func openPerf10WHDB(tb testing.TB) (*gorm.DB, *sqlMetrics) {
	tb.Helper()
	db, err := store.OpenDB(filepath.Join(tb.TempDir(), "perf10wh.db"))
	if err != nil {
		tb.Fatalf("open db: %v", err)
	}
	db.Logger = logger.Default.LogMode(logger.Silent)
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("auto migrate: %v", err)
	}
	m := attachSQLMetrics(tb, db)
	return db, m
}

func seedWebhookIdleDataset(tb testing.TB, db *gorm.DB, nProducts, variantsPerProd, releasesPerVariant int, base time.Time) {
	tb.Helper()
	products := make([]store.Product, 0, nProducts)
	variants := make([]store.Variant, 0, nProducts*variantsPerProd)
	releases := make([]store.Release, 0, nProducts*variantsPerProd*releasesPerVariant)
	hooks := make([]store.ProductWebhook, 0, nProducts)
	platforms := []string{"ios", "android", "macos", "windows"}

	for i := 0; i < nProducts; i++ {
		pid := fmt.Sprintf("prd_wh_%04d", i)
		products = append(products, store.Product{
			ID:        pid,
			Slug:      fmt.Sprintf("wh-prod-%04d", i),
			Name:      fmt.Sprintf("Webhook Product %04d", i),
			Published: true,
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
		hooks = append(hooks, store.ProductWebhook{
			ProductID:  pid,
			Kind:       "json",
			URL:        "https://example.invalid/unused",
			NotifiedAt: base.Add(2 * time.Hour),
			UpdatedAt:  base.Add(2 * time.Hour),
		})
		for j := 0; j < variantsPerProd; j++ {
			vid := fmt.Sprintf("var_wh_%04d_%d", i, j)
			variants = append(variants, store.Variant{
				ID:        vid,
				ProductID: pid,
				Platform:  platforms[j%len(platforms)],
				Published: true,
				SortOrder: j,
				CreatedAt: base.Add(time.Duration(j) * time.Second),
			})
			for k := 0; k < releasesPerVariant; k++ {
				releases = append(releases, store.Release{
					ID:        fmt.Sprintf("rel_wh_%04d_%d_%d", i, j, k),
					VariantID: vid,
					Version:   fmt.Sprintf("1.0.%d", k),
					Build:     int64(k + 1),
					CreatedAt: base.Add(time.Duration(k+1) * time.Minute),
				})
			}
		}
	}
	if err := db.CreateInBatches(products, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(variants, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(releases, 500).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(hooks, 200).Error; err != nil {
		tb.Fatal(err)
	}
}

func seedAdminListHugeDataset(tb testing.TB, db *gorm.DB, nProducts, variantsPerProd, releasesPerVariant int) {
	tb.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	platforms := []string{"ios", "android", "macos", "windows"}
	products := make([]store.Product, 0, nProducts)
	variants := make([]store.Variant, 0, nProducts*variantsPerProd)
	releases := make([]store.Release, 0, nProducts*variantsPerProd*releasesPerVariant)

	for i := 0; i < nProducts; i++ {
		pid := fmt.Sprintf("prd_huge_%04d", i)
		products = append(products, store.Product{
			ID:        pid,
			Slug:      fmt.Sprintf("huge-prod-%04d", i),
			Name:      fmt.Sprintf("Huge Product %04d", i),
			Published: true,
			CreatedAt: base.Add(time.Duration(i) * time.Hour),
		})
		for j := 0; j < variantsPerProd; j++ {
			vid := fmt.Sprintf("var_huge_%04d_%d", i, j)
			plat := platforms[j%len(platforms)]
			variants = append(variants, store.Variant{
				ID:        vid,
				ProductID: pid,
				Platform:  plat,
				Published: true,
				SortOrder: j,
				CreatedAt: base.Add(time.Duration(j) * time.Minute),
			})
			for k := 0; k < releasesPerVariant; k++ {
				fam := ""
				if plat == "ios" {
					// Mix cases: some products have device_family on latest, some only on older builds, some none.
					if i%3 == 0 {
						fam = "iphone,ipad"
					} else if i%3 == 1 && k < releasesPerVariant-2 {
						fam = "iphone"
					}
				}
				releases = append(releases, store.Release{
					ID:            fmt.Sprintf("rel_huge_%04d_%d_%03d", i, j, k),
					VariantID:     vid,
					Version:       fmt.Sprintf("1.%d.%d", j, k),
					Build:         int64(k + 1),
					DownloadCount: int64((i+j+k)%17 + 1),
					DeviceFamily:  fam,
					StoragePath:   fmt.Sprintf("uploads/%s/%s/r%d/app.bin", pid, vid, k),
					CreatedAt:     base.Add(time.Duration(i*100+j*10+k) * time.Minute),
				})
			}
		}
	}
	if err := db.CreateInBatches(products, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(variants, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(releases, 500).Error; err != nil {
		tb.Fatal(err)
	}
}

func seedIOSResignHugeDataset(tb testing.TB, db *gorm.DB, nIOSVariants int) {
	tb.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := make([]byte, 32)
	if _, err := saveSigningSecret(db, key, teamSigningScope, generatedIOSIdentity, []byte("pem")); err != nil {
		tb.Fatal(err)
	}
	products := make([]store.Product, 0, nIOSVariants)
	variants := make([]store.Variant, 0, nIOSVariants)
	releases := make([]store.Release, 0, nIOSVariants*3)
	profiles := make([]store.ProvisioningProfile, 0, nIOSVariants*3)

	for i := 0; i < nIOSVariants; i++ {
		pid := fmt.Sprintf("prd_ios_%04d", i)
		vid := fmt.Sprintf("var_ios_%04d", i)
		products = append(products, store.Product{
			ID: pid, Slug: fmt.Sprintf("ios-%04d", i), Name: fmt.Sprintf("iOS App %04d", i), Published: true,
		})
		variants = append(variants, store.Variant{
			ID: vid, ProductID: pid, Platform: "ios", Identifier: fmt.Sprintf("com.example.ios%04d", i), Published: true,
		})
		for k := 0; k < 3; k++ {
			rid := fmt.Sprintf("rel_ios_%04d_%d", i, k)
			releases = append(releases, store.Release{
				ID: rid, VariantID: vid, Version: fmt.Sprintf("1.0.%d", k), Build: int64(k + 1),
				StoragePath: fmt.Sprintf("uploads/%s/%s/%s/app.ipa", pid, vid, rid),
				CreatedAt:   base.Add(time.Duration(k+1) * time.Minute),
			})
			provisionsAll := i%10 == 0
			devs := `["00008110-OLD"]`
			if i%5 == 0 {
				devs = `["00008110-OLD","00008110-NEW"]`
			}
			profiles = append(profiles, store.ProvisioningProfile{
				ID:                   fmt.Sprintf("pp_ios_%04d_%d", i, k),
				ReleaseID:            rid,
				ProfileType:          "ad-hoc",
				ProvisionsAllDevices: provisionsAll,
				ProvisionedDevices:   devs,
			})
		}
	}
	if err := db.CreateInBatches(products, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(variants, 200).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(releases, 500).Error; err != nil {
		tb.Fatal(err)
	}
	if err := db.CreateInBatches(profiles, 500).Error; err != nil {
		tb.Fatal(err)
	}
}

// TestPerf10WHMetricsReport logs exact SQL counts, peak bind params, rows, and
// latencies for all 6 target scenarios so BEFORE and AFTER runs are directly comparable.
func TestPerf10WHMetricsReport(t *testing.T) {
	if os.Getenv("AOTA_PERF_REPORT") == "" {
		t.Skip("set AOTA_PERF_REPORT=1 to run 10WH metrics report")
	}
	gin.SetMode(gin.ReleaseMode)
	const d1RTT = 20 * time.Millisecond

	t.Run("1_WebhookIdlePoll_500p_2000v_6000r", func(t *testing.T) {
		db, m := openPerf10WHDB(t)
		cfg := config.Default()
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		seedWebhookIdleDataset(t, db, 500, 4, 3, base)
		n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}

		// Warm up once, then measure 5 ticks.
		m.reset()
		start := time.Now()
		n.deliverPending(context.Background(), base.Add(3*time.Hour))
		dur := time.Since(start)
		q := m.queries.Load()
		mp := m.maxParams.Load()
		simD1 := dur + time.Duration(q)*d1RTT
		t.Logf("RESULT webhook_idle: sql=%d max_params=%d sqlite=%s sim_d1_20ms=%s", q, mp, dur, simD1)
	})

	t.Run("2_WebhookHarshHungEndpoints_3hung2s_30healthy50ms", func(t *testing.T) {
		db, _ := openPerf10WHDB(t)
		cfg := config.Default()
		cfg.Server.PrimaryDomain = "https://ota.example.com"

		oldClient := webhookHTTP
		webhookHTTP = &http.Client{
			Timeout:       2 * time.Second,
			CheckRedirect: oldClient.CheckRedirect,
		}
		t.Cleanup(func() { webhookHTTP = oldClient })

		var mu sync.Mutex
		healthyDoneTimes := make([]time.Duration, 0, 30)
		var startTime time.Time
		stopHung := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hung" {
				select {
				case <-r.Context().Done():
				case <-stopHung:
				case <-time.After(5 * time.Second):
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			mu.Lock()
			healthyDoneTimes = append(healthyDoneTimes, time.Since(startTime))
			mu.Unlock()
		}))
		defer func() {
			close(stopHung)
			srv.Close()
		}()

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		// Seed 3 hung endpoints FIRST (worst-case head-of-line blocking) + 30 healthy endpoints.
		for i := 0; i < 33; i++ {
			pid := fmt.Sprintf("prd_harsh_%02d", i)
			vid := fmt.Sprintf("var_harsh_%02d", i)
			rid := fmt.Sprintf("rel_harsh_%02d", i)
			endpoint := srv.URL + "/healthy"
			if i < 3 {
				endpoint = srv.URL + "/hung"
			}
			if err := db.Create(&store.Product{ID: pid, Slug: pid, Name: pid, Published: true}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&store.Variant{ID: vid, ProductID: pid, Platform: "ios", Published: true}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&store.Release{ID: rid, VariantID: vid, Version: "1.0.0", Build: 1, CreatedAt: base.Add(time.Minute)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&store.ProductWebhook{ProductID: pid, Kind: "json", URL: endpoint, NotifiedAt: base}).Error; err != nil {
				t.Fatal(err)
			}
		}

		n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
		startTime = time.Now()
		n.deliverPending(context.Background(), base.Add(10*time.Minute))
		totalDur := time.Since(startTime)

		mu.Lock()
		nHealthy := len(healthyDoneTimes)
		var maxHealthy time.Duration
		for _, d := range healthyDoneTimes {
			if d > maxHealthy {
				maxHealthy = d
			}
		}
		mu.Unlock()
		t.Logf("RESULT webhook_harsh: healthy_delivered=%d/30 all_healthy_done=%s total_tick=%s", nHealthy, maxHealthy, totalDur)
	})

	t.Run("3_AdminListProducts_200p_800v_40000r", func(t *testing.T) {
		db, m := openPerf10WHDB(t)
		seedAdminListHugeDataset(t, db, 200, 4, 50)
		r := gin.New()
		r.GET("/admin/api/products", AdminListProducts(db))

		m.reset()
		start := time.Now()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/api/products?limit=200", nil)
		r.ServeHTTP(rr, req)
		dur := time.Since(start)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		q := m.queries.Load()
		rows := m.rows.Load()
		mp := m.maxParams.Load()
		t.Logf("RESULT admin_list_huge: sql=%d max_params=%d rows=%d sqlite=%s sim_d1_20ms=%s body_bytes=%d",
			q, mp, rows, dur, dur+time.Duration(q)*d1RTT, rr.Body.Len())
	})

	t.Run("4_ReleasesMissingDevices_501ios", func(t *testing.T) {
		db, m := openPerf10WHDB(t)
		seedIOSResignHugeDataset(t, db, 501)

		m.reset()
		start := time.Now()
		rels, err := releasesMissingDevices(db, []string{"00008110-NEW"})
		dur := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		q := m.queries.Load()
		mp := m.maxParams.Load()
		t.Logf("RESULT releases_missing_501: count=%d sql=%d max_params=%d sqlite=%s sim_d1_20ms=%s",
			len(rels), q, mp, dur, dur+time.Duration(q)*d1RTT)
	})

	t.Run("5_AdminCreateAccessToken_200products", func(t *testing.T) {
		db, m := openPerf10WHDB(t)
		cfg := config.Default()
		pids := make([]string, 200)
		prods := make([]store.Product, 200)
		for i := 0; i < 200; i++ {
			pids[i] = fmt.Sprintf("prd_tok_%04d", i)
			prods[i] = store.Product{ID: pids[i], Slug: fmt.Sprintf("tok-prod-%04d", i), Name: fmt.Sprintf("Tok %04d", i), Published: true}
		}
		if err := db.CreateInBatches(prods, 200).Error; err != nil {
			t.Fatal(err)
		}

		r := gin.New()
		r.POST("/admin/api/tokens", AdminCreateAccessToken(db, cfg))
		payload, _ := json.Marshal(map[string]any{"name": "ci-bot", "product_ids": pids})

		m.reset()
		start := time.Now()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rr, req)
		dur := time.Since(start)
		if rr.Code != http.StatusCreated {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		q := m.queries.Load()
		mp := m.maxParams.Load()
		t.Logf("RESULT create_token_200: sql=%d max_params=%d sqlite=%s sim_d1_20ms=%s",
			q, mp, dur, dur+time.Duration(q)*d1RTT)
	})

	t.Run("6_PruneVariantReleases_100to10", func(t *testing.T) {
		db, m := openPerf10WHDB(t)
		dir := t.TempDir()
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		rels := make([]store.Release, 100)
		profs := make([]store.ProvisioningProfile, 100)
		for i := 0; i < 100; i++ {
			rid := fmt.Sprintf("rel_prune_%03d", i)
			p := filepath.Join(dir, rid+".ipa")
			if err := os.WriteFile(p, []byte("ipa"), 0o644); err != nil {
				t.Fatal(err)
			}
			rels[i] = store.Release{
				ID:          rid,
				VariantID:   "var_prune",
				Version:     fmt.Sprintf("1.0.%d", i),
				Build:       int64(i + 1),
				StoragePath: p,
				CreatedAt:   base.Add(time.Duration(i) * time.Minute),
			}
			profs[i] = store.ProvisioningProfile{
				ID:        fmt.Sprintf("pp_prune_%03d", i),
				ReleaseID: rid,
			}
		}
		if err := db.CreateInBatches(rels, 100).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.CreateInBatches(profs, 100).Error; err != nil {
			t.Fatal(err)
		}

		m.reset()
		start := time.Now()
		if err := pruneVariantReleases(db, "var_prune", "rel_prune_099", 10); err != nil {
			t.Fatal(err)
		}
		dur := time.Since(start)
		q := m.queries.Load()
		mp := m.maxParams.Load()
		t.Logf("RESULT prune_100_to_10: sql=%d max_params=%d sqlite=%s sim_d1_20ms=%s",
			q, mp, dur, dur+time.Duration(q)*d1RTT)
	})
}

func BenchmarkWebhookIdlePoll500(b *testing.B) {
	db, _ := openPerf10WHDB(b)
	cfg := config.Default()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedWebhookIdleDataset(b, db, 500, 4, 3, base)
	n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
	now := base.Add(3 * time.Hour)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n.deliverPending(context.Background(), now)
	}
}

func BenchmarkAdminListProductsHuge(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	db, _ := openPerf10WHDB(b)
	seedAdminListHugeDataset(b, db, 200, 4, 50)
	r := gin.New()
	r.GET("/admin/api/products", AdminListProducts(db))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Unique query string per iteration to bypass response cache and measure uncached DB query cost.
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/admin/api/products?limit=200&_b=%d", i), nil)
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d", rr.Code)
		}
	}
}

func BenchmarkReleasesMissingDevices501(b *testing.B) {
	db, _ := openPerf10WHDB(b)
	seedIOSResignHugeDataset(b, db, 501)
	udids := []string{"00008110-NEW"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rels, err := releasesMissingDevices(db, udids)
		if err != nil || len(rels) == 0 {
			b.Fatalf("unexpected: len=%d err=%v", len(rels), err)
		}
	}
}

func explainQueryPlan(t *testing.T, db *gorm.DB, sql string, args ...any) []string {
	t.Helper()
	type planRow struct {
		ID     int    `gorm:"column:id"`
		Parent int    `gorm:"column:parent"`
		Not    int    `gorm:"column:notused"`
		Detail string `gorm:"column:detail"`
	}
	var rows []planRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+sql, args...).Scan(&rows).Error; err != nil {
		t.Fatalf("explain query plan failed: %v", err)
	}
	details := make([]string, len(rows))
	for i, r := range rows {
		details[i] = r.Detail
	}
	return details
}

func TestPerf10WHQueryPlans(t *testing.T) {
	db, _ := openPerf10WHDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedWebhookIdleDataset(t, db, 50, 4, 3, base)

	whPlan := explainQueryPlan(t, db, `
		SELECT DISTINCT pw.product_id, pw.kind, pw.url, pw.secret, pw.notified_at, pw.updated_at
		FROM releases r
		JOIN variants v ON v.id = r.variant_id
		JOIN product_webhooks pw ON pw.product_id = v.product_id
		WHERE r.created_at > (SELECT MIN(COALESCE(notified_at, '')) FROM product_webhooks)
		  AND r.created_at > COALESCE(pw.notified_at, '')`)
	t.Logf("webhook idle plan: %v", whPlan)
	foundIdx := false
	for _, line := range whPlan {
		if containsAll(line, "idx_releases_created_at") {
			foundIdx = true
		}
	}
	if !foundIdx {
		t.Fatalf("expected webhook idle gate to use idx_releases_created_at, got plan: %v", whPlan)
	}

	bindingPlan := explainQueryPlan(t, db, `SELECT variant_id, app_id FROM device_app_bindings WHERE device_id = ? ORDER BY created_at DESC LIMIT 1`, "dev_1")
	t.Logf("device binding plan: %v", bindingPlan)
	foundBindingIdx := false
	for _, line := range bindingPlan {
		if containsAll(line, "idx_device_app_bindings_device_id") {
			foundBindingIdx = true
		}
		if containsAll(line, "SCAN device_app_bindings") {
			t.Fatalf("unexpected full scan on device_app_bindings: %v", bindingPlan)
		}
	}
	if !foundBindingIdx {
		t.Fatalf("expected device_app_bindings query to use idx_device_app_bindings_device_id, got: %v", bindingPlan)
	}

	adminPlan := explainQueryPlan(t, db, `
		WITH target_variants AS (
			SELECT id, product_id, platform, sort_order, created_at,
			       (
			           SELECT r2.id
			           FROM releases r2
			           WHERE r2.variant_id = variants.id
			           ORDER BY r2.build DESC, r2.created_at DESC
			           LIMIT 1
			       ) AS latest_release_id
			FROM variants
			WHERE product_id IN (?, ?)
		),
		variant_stats AS (
			SELECT r.variant_id,
			       COALESCE(SUM(r.download_count), 0) AS total_downloads,
			       MAX(CASE WHEN r.device_family <> '' THEN 1 ELSE 0 END) AS has_device_family
			FROM target_variants tv
			JOIN releases r ON r.variant_id = tv.id
			GROUP BY r.variant_id
		)
		SELECT tv.id AS variant_id, tv.product_id, tv.platform,
		       COALESCE(vs.total_downloads, 0) AS total_downloads,
		       COALESCE(vs.has_device_family, 0) AS has_device_family,
		       COALESCE(r.id, '') AS latest_id, COALESCE(r.version, '') AS latest_version,
		       COALESCE(r.build, 0) AS latest_build, r.created_at AS latest_created_at,
		       COALESCE(r.device_family, '') AS latest_device_family
		FROM target_variants tv
		LEFT JOIN variant_stats vs ON vs.variant_id = tv.id
		LEFT JOIN releases r ON r.id = tv.latest_release_id
		ORDER BY tv.sort_order ASC, tv.created_at ASC`, "prd_wh_0000", "prd_wh_0001")
	t.Logf("admin list plan: %v", adminPlan)
	for _, line := range adminPlan {
		if containsAll(line, "SCAN releases") {
			t.Fatalf("unexpected full table scan on releases in admin list plan: %v", adminPlan)
		}
	}

	resignPlan := explainQueryPlan(t, db, `
		WITH latest_ids AS (
			SELECT r.id,
			       ROW_NUMBER() OVER (PARTITION BY r.variant_id ORDER BY r.created_at DESC, r.id DESC) AS rn
			FROM releases r
			JOIN variants v ON v.id = r.variant_id
			LEFT JOIN signing_policies sp ON sp.variant_id = v.id
			WHERE v.platform = ? AND (sp.variant_id IS NULL OR NOT sp.disabled)
		)
		SELECT r.*, COALESCE(pp.provisioned_devices, '') AS provisioned_devices
		FROM latest_ids l
		JOIN releases r ON r.id = l.id
		LEFT JOIN provisioning_profiles pp ON pp.release_id = r.id
		WHERE l.rn = 1 AND COALESCE(pp.provisions_all_devices, 0) = 0`, "ios")
	t.Logf("resign CTE plan: %v", resignPlan)
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !bytes.Contains([]byte(s), []byte(sub)) {
			return false
		}
	}
	return true
}

// referenceListAdminProducts computes the exact pre-optimization result in Go
// so TestAdminListProductsExactEquivalenceAndD1Chunking can assert byte-for-byte JSON identity.
func referenceListAdminProducts(t *testing.T, db *gorm.DB, limit, offset int) ([]gin.H, int64) {
	t.Helper()
	var total int64
	var products []store.Product
	if err := db.Model(&store.Product{}).Count(&total).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&store.Product{}).Order("created_at desc").Limit(limit).Offset(offset).Find(&products).Error; err != nil {
		t.Fatal(err)
	}
	variantsByProd := make(map[string][]store.Variant, len(products))
	variantToProd := make(map[string]string)
	var allVariantIDs []string
	var allVariants []store.Variant
	if err := db.Order("sort_order asc, created_at asc").Find(&allVariants).Error; err != nil {
		t.Fatal(err)
	}
	prodSet := make(map[string]bool, len(products))
	for _, p := range products {
		prodSet[p.ID] = true
	}
	for _, v := range allVariants {
		if !prodSet[v.ProductID] {
			continue
		}
		variantsByProd[v.ProductID] = append(variantsByProd[v.ProductID], v)
		allVariantIDs = append(allVariantIDs, v.ID)
		variantToProd[v.ID] = v.ProductID
	}
	downloadsByProd := make(map[string]int64, len(products))
	latestByProd := make(map[string]store.Release, len(products))
	iosFamilyByProd := make(map[string]string, len(products))
	if len(allVariantIDs) > 0 {
		var rels []store.Release
		if err := db.Order("build desc, created_at desc").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		for _, r := range rels {
			pid, ok := variantToProd[r.VariantID]
			if !ok {
				continue
			}
			downloadsByProd[pid] += r.DownloadCount
			if _, exists := latestByProd[pid]; !exists {
				latestByProd[pid] = r
			}
			if _, exists := iosFamilyByProd[pid]; !exists && r.DeviceFamily != "" {
				iosFamilyByProd[pid] = r.DeviceFamily
			}
		}
	}
	items := make([]gin.H, 0, len(products))
	for _, p := range products {
		vs := variantsByProd[p.ID]
		platforms, seen := make([]string, 0, len(vs)), make(map[string]bool, len(vs))
		for _, v := range vs {
			if !seen[v.Platform] {
				seen[v.Platform] = true
				platforms = append(platforms, v.Platform)
			}
		}
		item := adminProductPayload(p)
		item["variant_count"], item["platforms"], item["downloads"] = len(vs), platforms, downloadsByProd[p.ID]
		item["ios_device_family"] = iosFamilyByProd[p.ID]
		item["sparkle_feed"] = productSparkleFeedStatus(p, vs, "")
		if lat, ok := latestByProd[p.ID]; ok {
			item["latest_version"], item["latest_build"], item["latest_release_at"] = lat.Version, lat.Build, lat.CreatedAt
		}
		items = append(items, item)
	}
	return items, total
}

func TestAdminListProductsExactEquivalenceAndD1Chunking(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, m := openPerf10WHDB(t)
	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	// 120 products (>100 D1 param limit), covering every edge case:
	// - 0 variants
	// - variant with 0 releases
	// - multi-variant with equal build tie-broken by created_at
	// - two iOS variants where fallback build competes with another variant's device_family
	// - latest iOS release missing device_family falling back to older release
	seedAdminListHugeDataset(t, db, 115, 3, 8)

	// Edge case products:
	edgeProds := []store.Product{
		{ID: "prd_edge_novar", Slug: "edge-novar", Name: "No Variants", Published: true, CreatedAt: base.Add(1000 * time.Hour)},
		{ID: "prd_edge_norel", Slug: "edge-norel", Name: "No Releases", Published: true, CreatedAt: base.Add(1001 * time.Hour)},
		{ID: "prd_edge_tie", Slug: "edge-tie", Name: "Build Tie", Published: true, CreatedAt: base.Add(1002 * time.Hour)},
		{ID: "prd_edge_fam_compete", Slug: "edge-fam", Name: "Family Compete", Published: true, CreatedAt: base.Add(1003 * time.Hour)},
	}
	if err := db.Create(&edgeProds).Error; err != nil {
		t.Fatal(err)
	}
	edgeVars := []store.Variant{
		{ID: "var_edge_norel", ProductID: "prd_edge_norel", Platform: "macos", SortOrder: 0, Published: true, CreatedAt: base},
		{ID: "var_edge_tie_a", ProductID: "prd_edge_tie", Platform: "ios", SortOrder: 0, Published: true, CreatedAt: base},
		{ID: "var_edge_tie_b", ProductID: "prd_edge_tie", Platform: "android", SortOrder: 1, Published: true, CreatedAt: base.Add(time.Second)},
		{ID: "var_edge_fam_a", ProductID: "prd_edge_fam_compete", Platform: "ios", SortOrder: 0, Published: true, CreatedAt: base},
		{ID: "var_edge_fam_b", ProductID: "prd_edge_fam_compete", Platform: "ios", SortOrder: 1, Published: true, CreatedAt: base.Add(time.Second)},
	}
	if err := db.Create(&edgeVars).Error; err != nil {
		t.Fatal(err)
	}
	edgeRels := []store.Release{
		{ID: "rel_tie_a", VariantID: "var_edge_tie_a", Version: "2.0.0-ios", Build: 50, DownloadCount: 10, DeviceFamily: "iphone", CreatedAt: base.Add(10 * time.Minute)},
		{ID: "rel_tie_b", VariantID: "var_edge_tie_b", Version: "2.0.0-and", Build: 50, DownloadCount: 25, CreatedAt: base.Add(20 * time.Minute)},
		// Variant A has latest build 100 with empty device_family and older build 90 with "iphone".
		// Variant B has build 95 with "ipad" -> must win over Variant A's older build 90!
		{ID: "rel_fam_a_old", VariantID: "var_edge_fam_a", Version: "1.0", Build: 90, DownloadCount: 3, DeviceFamily: "iphone", CreatedAt: base.Add(1 * time.Minute)},
		{ID: "rel_fam_a_new", VariantID: "var_edge_fam_a", Version: "1.2", Build: 100, DownloadCount: 4, DeviceFamily: "", CreatedAt: base.Add(3 * time.Minute)},
		{ID: "rel_fam_b", VariantID: "var_edge_fam_b", Version: "1.1", Build: 95, DownloadCount: 5, DeviceFamily: "ipad", CreatedAt: base.Add(2 * time.Minute)},
	}
	if err := db.Create(&edgeRels).Error; err != nil {
		t.Fatal(err)
	}

	wantItems, wantTotal := referenceListAdminProducts(t, db, 200, 0)
	wantJSON, err := json.Marshal(gin.H{"ok": true, "data": gin.H{"items": wantItems, "total": wantTotal}})
	if err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/admin/api/products", AdminListProducts(db))

	m.reset()
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/products?limit=200", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := m.maxParams.Load(); got > 80 {
		t.Fatalf("D1 param limit exceeded: max_params=%d, want <= 80", got)
	}
	if !bytes.Equal(rr.Body.Bytes(), wantJSON) {
		t.Fatalf("AdminListProducts JSON mismatch:\n got=%s\nwant=%s", rr.Body.String(), string(wantJSON))
	}
}

func TestWebhookIdleGateZeroTimeNullAndConcurrentHarshDelivery(t *testing.T) {
	db, m := openPerf10WHDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 1. Idle gate on 100 products must execute exactly 1 SQL query.
	seedWebhookIdleDataset(t, db, 100, 2, 2, base)
	n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
	m.reset()
	n.deliverPending(context.Background(), base.Add(3*time.Hour))
	if got := m.queries.Load(); got != 1 {
		t.Fatalf("idle poll executed %d SQL queries, want 1", got)
	}

	// 2. Zero-time notified_at and SQL NULL notified_at both deliver cleanly,
	//    and stale retry entries clear after backoff when releases are gone.
	var mu sync.Mutex
	delivered := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delivered[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, id := range []string{"prd_zero", "prd_null"} {
		if err := db.Create(&store.Product{ID: id, Slug: id, Name: id, Published: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&store.Variant{ID: "var_" + id, ProductID: id, Platform: "ios", Published: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&store.Release{ID: "rel_" + id, VariantID: "var_" + id, Version: "1.0", Build: 1, CreatedAt: base.Add(time.Minute)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&store.ProductWebhook{ProductID: "prd_zero", Kind: "json", URL: srv.URL + "/zero"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES (?, ?, ?, '', NULL, ?)`,
		"prd_null", "json", srv.URL+"/null", base).Error; err != nil {
		t.Fatal(err)
	}
	// Stale retry entry for a product with no pending releases whose backoff has elapsed.
	n.retry["prd_stale"] = webhookRetry{failures: 2, next: base.Add(time.Hour)}

	n.deliverPending(context.Background(), base.Add(3*time.Hour))
	mu.Lock()
	zeroCount, nullCount := delivered["/zero"], delivered["/null"]
	mu.Unlock()
	if zeroCount != 1 || nullCount != 1 {
		t.Fatalf("expected zero=1 null=1 deliveries, got zero=%d null=%d", zeroCount, nullCount)
	}
	if _, exists := n.retry["prd_stale"]; exists {
		t.Fatal("stale retry entry should have been cleared after backoff elapsed")
	}

	// 3. Harsh condition: 3 hung endpoints (500ms timeout) + 20 healthy endpoints (20ms RTT).
	//    All 20 healthy endpoints must finish well before the hung endpoints time out!
	oldClient := webhookHTTP
	webhookHTTP = &http.Client{Timeout: 500 * time.Millisecond, CheckRedirect: oldClient.CheckRedirect}
	t.Cleanup(func() { webhookHTTP = oldClient })

	stopHung := make(chan struct{})
	var healthyDone atomic.Int32
	var healthyFinish time.Duration
	var tickStart time.Time
	harshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hung" {
			select {
			case <-r.Context().Done():
			case <-stopHung:
			case <-time.After(2 * time.Second):
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		if healthyDone.Add(1) == 20 {
			mu.Lock()
			healthyFinish = time.Since(tickStart)
			mu.Unlock()
		}
	}))
	defer func() {
		close(stopHung)
		harshSrv.Close()
	}()

	db2, _ := openPerf10WHDB(t)
	for i := 0; i < 23; i++ {
		pid := fmt.Sprintf("prd_c_%02d", i)
		vid := fmt.Sprintf("var_c_%02d", i)
		rid := fmt.Sprintf("rel_c_%02d", i)
		u := harshSrv.URL + "/ok"
		if i < 3 {
			u = harshSrv.URL + "/hung"
		}
		_ = db2.Create(&store.Product{ID: pid, Slug: pid, Name: pid, Published: true}).Error
		_ = db2.Create(&store.Variant{ID: vid, ProductID: pid, Platform: "ios", Published: true}).Error
		_ = db2.Create(&store.Release{ID: rid, VariantID: vid, Version: "1.0", Build: 1, CreatedAt: base.Add(time.Minute)}).Error
		_ = db2.Create(&store.ProductWebhook{ProductID: pid, Kind: "json", URL: u, NotifiedAt: base}).Error
	}
	n2 := &webhookNotifier{db: db2, cfg: cfg, retry: map[string]webhookRetry{}}
	tickStart = time.Now()
	n2.deliverPending(context.Background(), base.Add(10*time.Minute))
	if got := healthyDone.Load(); got != 20 {
		t.Fatalf("expected 20 healthy deliveries, got %d", got)
	}
	mu.Lock()
	hf := healthyFinish
	mu.Unlock()
	if hf >= 400*time.Millisecond {
		t.Fatalf("healthy webhooks were head-of-line blocked by hung endpoints: finished in %s (timeout=500ms)", hf)
	}
	for i := 0; i < 3; i++ {
		pid := fmt.Sprintf("prd_c_%02d", i)
		if n2.retry[pid].failures != 1 {
			t.Fatalf("expected retry failure recorded for hung %s, got %+v", pid, n2.retry[pid])
		}
	}
}

func TestPruneVariantReleasesBatchedSQLAndS3Cleanup(t *testing.T) {
	db, m := openPerf10WHDB(t)
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 1. Local files + provisioning profiles: prune 100 -> 10 in <= 5 SQL queries and <= 80 params.
	rels := make([]store.Release, 100)
	profs := make([]store.ProvisioningProfile, 100)
	for i := 0; i < 100; i++ {
		rid := fmt.Sprintf("rel_bp_%03d", i)
		p := filepath.Join(dir, rid+".ipa")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		rels[i] = store.Release{ID: rid, VariantID: "var_bp", Build: int64(i + 1), StoragePath: p, CreatedAt: base.Add(time.Duration(i) * time.Minute)}
		profs[i] = store.ProvisioningProfile{ID: fmt.Sprintf("pp_bp_%03d", i), ReleaseID: rid}
	}
	if err := db.CreateInBatches(rels, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(profs, 100).Error; err != nil {
		t.Fatal(err)
	}

	m.reset()
	if err := pruneVariantReleases(db, "var_bp", "rel_bp_099", 10); err != nil {
		t.Fatal(err)
	}
	if q := m.queries.Load(); q > 6 {
		t.Fatalf("pruneVariantReleases executed %d SQL queries, want <= 6", q)
	}
	if mp := m.maxParams.Load(); mp > 80 {
		t.Fatalf("pruneVariantReleases max_params=%d, want <= 80", mp)
	}
	var relLeft, profLeft int64
	db.Model(&store.Release{}).Where("variant_id = ?", "var_bp").Count(&relLeft)
	db.Model(&store.ProvisioningProfile{}).Count(&profLeft)
	if relLeft != 10 || profLeft != 10 {
		t.Fatalf("expected 10 releases and 10 profiles left, got rel=%d prof=%d", relLeft, profLeft)
	}

	// 2. S3 storage paths: single S3 client reused to delete all pruned objects.
	var mu sync.Mutex
	deletedKeys := map[string]bool{}
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletedKeys[r.URL.Path] = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s3Srv.Close()

	if err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"s3_endpoint":   s3Srv.URL,
		"s3_bucket":     "bucket",
		"s3_access_key": "ak",
		"s3_secret_key": "sk",
	}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		rid := fmt.Sprintf("rel_s3_%02d", i)
		if err := db.Create(&store.Release{
			ID:          rid,
			VariantID:   "var_s3",
			Build:       int64(i + 1),
			StoragePath: "s3://uploads/test/" + rid + ".ipa",
			CreatedAt:   base.Add(time.Duration(i) * time.Minute),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneVariantReleases(db, "var_s3", "rel_s3_04", 2); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletedKeys) != 3 {
		t.Fatalf("expected 3 S3 deletes, got %d: %v", len(deletedKeys), deletedKeys)
	}
}

func TestReleasesMissingDevicesSingleSQLAndNoDuplicateBgQuery(t *testing.T) {
	db, m := openPerf10WHDB(t)
	seedIOSResignHugeDataset(t, db, 120)
	// Add a non-iOS variant, a disabled iOS variant, and an iOS variant with 0 releases.
	_ = db.Create(&store.Product{ID: "prd_misc", Slug: "misc", Name: "Misc", Published: true}).Error
	_ = db.Create(&store.Variant{ID: "var_and_misc", ProductID: "prd_misc", Platform: "android", Published: true}).Error
	_ = db.Create(&store.Release{ID: "rel_and_misc", VariantID: "var_and_misc", Version: "1.0", Build: 1}).Error
	_ = db.Create(&store.Variant{ID: "var_ios_dis", ProductID: "prd_misc", Platform: "ios", Published: true}).Error
	_ = db.Create(&store.SigningPolicy{VariantID: "var_ios_dis", Disabled: true}).Error
	_ = db.Create(&store.Release{ID: "rel_ios_dis", VariantID: "var_ios_dis", Version: "1.0", Build: 1}).Error
	_ = db.Create(&store.Variant{ID: "var_ios_empty", ProductID: "prd_misc", Platform: "ios", Published: true}).Error

	m.reset()
	rels, err := releasesMissingDevices(db, []string{"00008110-NEW"})
	if err != nil {
		t.Fatal(err)
	}
	if q := m.queries.Load(); q != 2 {
		t.Fatalf("releasesMissingDevices executed %d SQL queries, want 2", q)
	}
	// Out of 120 iOS variants: i%5==0 (24) already list NEW (which also includes all i%10==0), so 96 missing.
	if len(rels) != 96 {
		t.Fatalf("expected 96 missing releases, got %d", len(rels))
	}
	for _, r := range rels {
		if r.VariantID == "var_and_misc" || r.VariantID == "var_ios_dis" || r.VariantID == "var_ios_empty" {
			t.Fatalf("unexpected release returned: %+v", r)
		}
		if r.Build != 3 {
			t.Fatalf("expected newest release (build 3) for %s, got build %d", r.VariantID, r.Build)
		}
	}

	// Non-team-ready mode: remove team secret, enable explicit signing policy on 1 variant only.
	if err := db.Where("scope = ?", teamSigningScope).Delete(&store.SigningSecret{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.SigningPolicy{VariantID: "var_ios_0001", Identifier: "com.example.ios0001"}).Error; err != nil {
		t.Fatal(err)
	}
	m.reset()
	rels, err = releasesMissingDevices(db, []string{"00008110-NEW"})
	if err != nil {
		t.Fatal(err)
	}
	if q := m.queries.Load(); q != 2 {
		t.Fatalf("non-team releasesMissingDevices executed %d SQL queries, want 2", q)
	}
	if len(rels) != 1 || rels[0].VariantID != "var_ios_0001" {
		t.Fatalf("expected only var_ios_0001, got %+v", rels)
	}

	// Verify resignForNewDevices passes the already-computed missing releases slice
	// to its background goroutine without re-running the CTE when no concurrent resign ran.
	var cteExecs atomic.Int64
	_ = db.Callback().Row().After("gorm:row").Register("count_resign_cte", func(tx *gorm.DB) {
		if bytes.Contains([]byte(tx.Statement.SQL.String()), []byte("WITH latest_ids")) {
			cteExecs.Add(1)
		}
	})
	cfg := config.Default()
	queued := resignForNewDevices(db, cfg, []store.IOSDevice{{ID: "dev_bg_1", UDID: "00008110-NEW"}})
	if queued != 1 {
		t.Fatalf("expected 1 queued resign, got %d", queued)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var cnt int64
		db.Model(&store.Event{}).Where("type = ? AND variant_id = ?", "resign_failed", "var_ios_0001").Count(&cnt)
		if cnt > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Acquire iosResignMu to ensure the background goroutine has exited.
	iosResignMu.Lock()
	iosResignMu.Unlock()
	if got := cteExecs.Load(); got != 1 {
		t.Fatalf("expected releasesMissingDevices CTE to execute once (not twice in background), got %d", got)
	}
}

func TestRecordAppleRegisterTelemetryIndexedAndFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, m := openPerf10WHDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Seed 500 unrelated bindings + 1 indexed binding + 1 legacy UDID-only binding.
	bindings := make([]store.DeviceAppBinding, 0, 502)
	for i := 0; i < 500; i++ {
		bindings = append(bindings, store.DeviceAppBinding{
			ID:        fmt.Sprintf("bind_noise_%04d", i),
			DeviceID:  fmt.Sprintf("dev_noise_%04d", i),
			UDID:      fmt.Sprintf("00008140-%016d", i),
			VariantID: "var_noise",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	bindings = append(bindings,
		store.DeviceAppBinding{
			ID: "bind_indexed", DeviceID: "dev_idx", UDID: "00008140-AAAA1111BBBB2222",
			VariantID: "var_indexed", AppID: "app_idx", CreatedAt: base.Add(time.Hour),
		},
		store.DeviceAppBinding{
			ID: "bind_legacy", DeviceID: "", UDID: "00008140-CCCC3333DDDD4444",
			VariantID: "var_legacy", AppID: "app_leg", CreatedAt: base.Add(time.Hour),
		},
	)
	if err := db.CreateInBatches(bindings, 200).Error; err != nil {
		t.Fatal(err)
	}

	makeCtx := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/ios_devices/register", nil)
		return c
	}

	// Indexed device_id path should NOT fall back to LOWER(ud_id).
	m.reset()
	recordAppleRegisterTelemetry(db, makeCtx(), store.IOSDevice{ID: "dev_idx", UDID: "00008140-aaaa1111bbbb2222", CreatedAt: base}, "APPLE1", nil)
	var evIdx store.Event
	if err := db.Where("device_id = ? AND type = ?", "dev_idx", "apple.register_ok").First(&evIdx).Error; err != nil {
		t.Fatal(err)
	}
	if evIdx.VariantID != "var_indexed" || evIdx.AppID != "app_idx" {
		t.Fatalf("indexed telemetry mismatch: %+v", evIdx)
	}

	// Legacy UDID-only fallback path (device_id not present on binding).
	recordAppleRegisterTelemetry(db, makeCtx(), store.IOSDevice{ID: "dev_leg_new", UDID: "00008140-cccc3333dddd4444", CreatedAt: base}, "APPLE2", nil)
	var evLeg store.Event
	if err := db.Where("device_id = ? AND type = ?", "dev_leg_new", "apple.register_ok").First(&evLeg).Error; err != nil {
		t.Fatal(err)
	}
	if evLeg.VariantID != "var_legacy" || evLeg.AppID != "app_leg" {
		t.Fatalf("legacy fallback telemetry mismatch: %+v", evLeg)
	}
}

func TestAccessTokensBatchCreateUpdateAndErrorPreservation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, m := openPerf10WHDB(t)
	cfg := config.Default()

	prods := make([]store.Product, 200)
	keys := make([]string, 0, 205)
	for i := 0; i < 200; i++ {
		pid := fmt.Sprintf("prd_at_%04d", i)
		slug := fmt.Sprintf("at-slug-%04d", i)
		prods[i] = store.Product{ID: pid, Slug: slug, Name: fmt.Sprintf("AT %04d", i), Published: true}
		if i%2 == 0 {
			keys = append(keys, pid)
		} else {
			keys = append(keys, " "+slug+" ")
		}
	}
	// Duplicate ID + slug for same product must deduplicate cleanly.
	keys = append(keys, prods[0].Slug, prods[1].ID)
	if err := db.CreateInBatches(prods, 200).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.POST("/admin/api/tokens", AdminCreateAccessToken(db, cfg))
	r.PUT("/admin/api/tokens/:tokenID", AdminUpdateAccessToken(db))
	r.GET("/admin/api/tokens", AdminListAccessTokens(db))

	// 1. Create with 200 products (IDs + slugs + duplicates): D1 safe and batched.
	body, _ := json.Marshal(map[string]any{"name": "batch-token", "product_ids": keys})
	m.reset()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create token failed: %d %s", w.Code, w.Body.String())
	}
	if q := m.queries.Load(); q > 15 {
		t.Fatalf("create token executed %d SQL queries, want <= 15", q)
	}
	if mp := m.maxParams.Load(); mp > 80 {
		t.Fatalf("create token max_params=%d, want <= 80", mp)
	}
	var createResp struct {
		OK   bool `json:"ok"`
		Data struct {
			Token struct {
				ID         string   `json:"id"`
				ProductIDs []string `json:"product_ids"`
			} `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	if len(createResp.Data.Token.ProductIDs) != 200 {
		t.Fatalf("expected 200 deduplicated product_ids, got %d", len(createResp.Data.Token.ProductIDs))
	}

	// 2. Update with 150 products: D1 safe and batched.
	updBody, _ := json.Marshal(map[string]any{"name": "batch-token-v2", "product_ids": keys[:150]})
	m.reset()
	wUpd := httptest.NewRecorder()
	reqUpd := httptest.NewRequest(http.MethodPut, "/admin/api/tokens/"+createResp.Data.Token.ID, bytes.NewReader(updBody))
	reqUpd.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wUpd, reqUpd)
	if wUpd.Code != http.StatusOK {
		t.Fatalf("update token failed: %d %s", wUpd.Code, wUpd.Body.String())
	}
	if mp := m.maxParams.Load(); mp > 80 {
		t.Fatalf("update token max_params=%d, want <= 80", mp)
	}
	var grantCount int64
	db.Model(&store.AccessTokenProduct{}).Where("token_id = ?", createResp.Data.Token.ID).Count(&grantCount)
	if grantCount != 150 {
		t.Fatalf("expected 150 grants after update, got %d", grantCount)
	}

	// 3. Unknown product key preserves exact error message (even past first 40-item chunk).
	badKeys := append(append([]string(nil), keys[:55]...), "  prd_does_not_exist  ", "prd_second_missing")
	badBody, _ := json.Marshal(map[string]any{"name": "bad-token", "product_ids": badKeys})
	wBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", bytes.NewReader(badBody))
	reqBad.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest || !bytes.Contains(wBad.Body.Bytes(), []byte(`"product not found: prd_does_not_exist"`)) {
		t.Fatalf("expected exact 400 error for first missing key, got %d %s", wBad.Code, wBad.Body.String())
	}

	// 4. Empty product_ids succeeds with zero product-lookup queries.
	emptyBody, _ := json.Marshal(map[string]any{"name": "empty-token", "product_ids": []string{}})
	m.reset()
	wEmpty := httptest.NewRecorder()
	reqEmpty := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", bytes.NewReader(emptyBody))
	reqEmpty.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wEmpty, reqEmpty)
	if wEmpty.Code != http.StatusCreated {
		t.Fatalf("empty product_ids failed: %d %s", wEmpty.Code, wEmpty.Body.String())
	}
	if q := m.queries.Load(); q != 1 {
		t.Fatalf("empty product_ids token create executed %d SQL queries, want 1", q)
	}
}
