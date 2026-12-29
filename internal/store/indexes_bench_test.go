package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestSchemaIndexHarshBenchmark runs the harsh-condition SQLite query & insert
// benchmark when AOTA_RUN_SCHEMA_BENCH=1 is set. Normal `go test ./...` skips it
// so CI remains fast; run with:
//
//	AOTA_RUN_SCHEMA_BENCH=1 go test -v -run TestSchemaIndexHarshBenchmark ./internal/store
func TestSchemaIndexHarshBenchmark(t *testing.T) {
	if os.Getenv("AOTA_RUN_SCHEMA_BENCH") != "1" {
		t.Skip("set AOTA_RUN_SCHEMA_BENCH=1 to run harsh-condition schema benchmarks")
	}

	label := os.Getenv("AOTA_BENCH_LABEL")
	if label == "" {
		label = "RUN"
	}
	outPath := os.Getenv("AOTA_BENCH_OUT")

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "bench.db")
	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	var sqliteVer string
	_ = sqlDB.QueryRow("SELECT sqlite_version()").Scan(&sqliteVer)
	t.Logf("=== Go SQLite Benchmark [%s] (sqlite %s) ===", label, sqliteVer)

	// Seed harsh-condition dataset:
	// - 500 products, 2,000 variants, 200,000 releases (100/variant, 3 lan_only=1)
	// - 300,000 events
	// - 5,000 ios_devices (10 unregistered, realistic pending queue)
	// - 10,000 upload_sessions (20 uploading, 9,980 done/failed)
	tSeed := time.Now()
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	insProd, err := tx.Prepare(`INSERT INTO products (id, slug, name, description, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, ?, 1, ?, ?, 'public', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	insVar, err := tx.Prepare(`INSERT INTO variants (id, product_id, platform, identifier, display_name, arch, installer_type, published, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	insRel, err := tx.Prepare(`INSERT INTO releases (id, app_id, variant_id, version, build, changelog, min_os, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, notarized, sparkle_ed_signature, download_count, channel, device_family, lan_only, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', ?, ?, '', ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}

	platforms := []string{"ios", "android", "macos", "windows"}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for p := 0; p < 500; p++ {
		pid := fmt.Sprintf("prd_%04d", p)
		ts := base.Add(time.Duration(p) * time.Minute)
		if _, err := insProd.Exec(pid, fmt.Sprintf("app-%d", p), fmt.Sprintf("App %d", p), "desc", ts, ts); err != nil {
			t.Fatal(err)
		}
		for vi := 0; vi < 4; vi++ {
			vid := fmt.Sprintf("var_%04d_%d", p, vi)
			plat := platforms[vi]
			arch := ""
			if plat == "macos" {
				arch = "arm64"
			}
			if _, err := insVar.Exec(vid, pid, plat, fmt.Sprintf("com.demo.p%d.%s", p, plat), fmt.Sprintf("App %d %s", p, plat), arch, "dmg", vi, ts, ts); err != nil {
				t.Fatal(err)
			}
			for r := 1; r <= 100; r++ {
				rid := fmt.Sprintf("rel_%04d_%d_%03d", p, vi, r)
				appID := ""
				if p < 20 && vi == 0 {
					appID = fmt.Sprintf("app_leg_%d", p)
				}
				lanOnly := 0
				if p == 499 && r >= 98 {
					lanOnly = 1
				}
				ch := "stable"
				if r%5 == 0 {
					ch = "beta"
				}
				rts := base.Add(time.Duration(p*1000+r) * time.Minute)
				if _, err := insRel.Exec(rid, appID, vid, fmt.Sprintf("1.0.%d", r), r, "notes", "14.0", 1024, "sha", "s3://uploads/"+rid, "app.dmg", ".dmg", "application/octet-stream", r%50, ch, lanOnly, rts); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	_ = insProd.Close()
	_ = insVar.Close()
	_ = insRel.Close()

	insEv, err := tx.Prepare(`INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, ?, 10, '127.0.0.1', 'Mozilla', '')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300000; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		mod := i % 100
		status := "ok"
		errCode := ""
		if mod >= 95 && mod < 99 {
			status = "failed"
		} else if mod == 99 {
			status = "blocked"
		}
		if status != "ok" {
			switch mod {
			case 95:
				errCode = "SIGN_TIMEOUT"
			case 96:
				errCode = "UDID_MISSING"
			case 97:
				errCode = "NON_IOS_UA"
			default:
				errCode = "ACCESS_DENIED"
			}
		}
		p := i % 500
		if _, err := insEv.Exec(ts, "download", fmt.Sprintf("prd_%04d", p), fmt.Sprintf("var_%04d_%d", p, i%4), fmt.Sprintf("rel_%04d_0_100", p), fmt.Sprintf("sess_%d", i%10000), fmt.Sprintf("dev_%d", i%5000), status, errCode); err != nil {
			t.Fatal(err)
		}
	}
	_ = insEv.Close()

	insDev, err := tx.Prepare(`INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at, last_ip, apple_registered) VALUES (?, ?, ?, 'iPhone16,1', '18.0', ?, ?, '127.0.0.1', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		ts := base.Add(time.Duration(i) * 10 * time.Second)
		udid := fmt.Sprintf("00008130-%016dAbCd", i)
		reg := 1
		if i < 10 {
			reg = 0
		}
		if _, err := insDev.Exec(fmt.Sprintf("dev_%05d", i), udid, fmt.Sprintf("iPhone %d", i), ts, ts, reg); err != nil {
			t.Fatal(err)
		}
	}
	_ = insDev.Close()

	insUpl, err := tx.Prepare(`INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES (?, 'prd_0001', 'var_0001_0', ?, 'a.ipa', 1024, 1024, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10000; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		st := "done"
		if i < 20 {
			st = "uploading"
		} else if i%2 == 1 {
			st = "failed"
		}
		if _, err := insUpl.Exec(fmt.Sprintf("upl_%05d", i), fmt.Sprintf("rel_u_%d", i), fmt.Sprintf("uploads/%d", i), fmt.Sprintf("mp_%d", i), st, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	_ = insUpl.Close()

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Seeded in %v", time.Since(tSeed).Round(time.Millisecond))

	type querySpec struct {
		Name   string
		SQL    string
		Params []any
	}
	type queryResult struct {
		MedianMs float64  `json:"median_ms"`
		AvgMs    float64  `json:"avg_ms"`
		Plan     []string `json:"plan"`
	}

	queries := []querySpec{
		{
			Name:   "ProductLatest (Go, NOT lan_only)",
			SQL:    "SELECT releases.* FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published AND variants.platform = ? AND NOT releases.lan_only ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
			Params: []any{"prd_0250", "macos"},
		},
		{
			Name:   "ProductLatest (lan_only = 0)",
			SQL:    "SELECT releases.* FROM releases JOIN variants ON variants.id = releases.variant_id WHERE variants.product_id = ? AND variants.published = 1 AND variants.platform = ? AND releases.lan_only = 0 ORDER BY releases.build desc, releases.created_at desc LIMIT 1",
			Params: []any{"prd_0250", "macos"},
		},
		{
			Name:   "SparkleAppcast (single variant, lan_only=0)",
			SQL:    "SELECT * FROM releases WHERE variant_id IN (?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
			Params: []any{"var_0250_2", false},
		},
		{
			Name:   "SparkleAppcast (multi variant, lan_only=0)",
			SQL:    "SELECT * FROM releases WHERE variant_id IN (?, ?) AND lan_only = ? ORDER BY build desc, created_at desc, id desc LIMIT 20",
			Params: []any{"var_0250_2", "var_0250_3", false},
		},
		{
			Name:   "LANCacheLANOnly (WHERE lan_only AND id > ?)",
			SQL:    "SELECT id, sha256, size_bytes FROM releases WHERE lan_only AND id > ? ORDER BY id LIMIT 500",
			Params: []any{""},
		},
		{
			Name:   "AdminListEvents?status=failed (300k)",
			SQL:    "SELECT * FROM events WHERE status = ? ORDER BY ts desc LIMIT 100 OFFSET 0",
			Params: []any{"failed"},
		},
		{
			Name:   "AdminListEvents?error_code=SIGN_TIMEOUT (300k)",
			SQL:    "SELECT * FROM events WHERE error_code = ? ORDER BY ts desc LIMIT 100 OFFSET 0",
			Params: []any{"SIGN_TIMEOUT"},
		},
		{
			Name:   "AdminListIOSDevices?unregistered=true (5k)",
			SQL:    "SELECT * FROM ios_devices WHERE ios_devices.apple_registered = ? ORDER BY ios_devices.created_at desc LIMIT 100 OFFSET 0",
			Params: []any{false},
		},
		{
			Name:   "UDIDCallback LOWER(ud_id) lookup (5k)",
			SQL:    "SELECT * FROM ios_devices WHERE LOWER(ud_id) = LOWER(?) LIMIT 1",
			Params: []any{"00008130-0000000000004999abcd"},
		},
		{
			Name:   "releasesMissingDevices (variant_id, created_at DESC)",
			SQL:    "SELECT * FROM releases WHERE variant_id = ? ORDER BY created_at DESC LIMIT 1",
			Params: []any{"var_0250_0"},
		},
		{
			Name:   "Webhook pending releases (variant_id IN, created_at > ?)",
			SQL:    "SELECT * FROM releases WHERE variant_id IN (?, ?, ?, ?) AND created_at > ? ORDER BY created_at",
			Params: []any{"var_0250_0", "var_0250_1", "var_0250_2", "var_0250_3", base.Add(200 * 24 * time.Hour)},
		},
		{
			Name:   "AdminListProducts SUM(download_count) covering",
			SQL:    "SELECT variant_id, SUM(download_count) FROM releases WHERE variant_id IN (?, ?, ?, ?) GROUP BY variant_id",
			Params: []any{"var_0250_0", "var_0250_1", "var_0250_2", "var_0250_3"},
		},
		{
			Name:   "AppDetailJSON (app_id, build DESC, created_at DESC)",
			SQL:    "SELECT * FROM releases WHERE app_id = ? ORDER BY build desc, created_at desc LIMIT 10",
			Params: []any{"app_leg_10"},
		},
		{
			Name:   "expireDirectUploads stale uploading (status, created_at)",
			SQL:    "SELECT * FROM upload_sessions WHERE status = ? AND created_at < ?",
			Params: []any{"uploading", base.Add(15 * time.Minute)},
		},
		{
			Name:   "expireDirectUploads prune finished (status, updated_at)",
			SQL:    "SELECT id FROM upload_sessions WHERE status IN (?, ?) AND updated_at < ?",
			Params: []any{"done", "failed", base.Add(30 * time.Minute)},
		},
	}

	results := map[string]any{}
	for _, q := range queries {
		rows, err := sqlDB.Query("EXPLAIN QUERY PLAN "+q.SQL, q.Params...)
		if err != nil {
			t.Fatalf("%s explain: %v", q.Name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			_ = rows.Scan(&id, &parent, &notused, &detail)
			plan = append(plan, detail)
		}
		_ = rows.Close()

		runOnce := func() {
			r, err := sqlDB.Query(q.SQL, q.Params...)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := r.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			for r.Next() {
				_ = r.Scan(ptrs...)
			}
			_ = r.Close()
		}
		runOnce()
		const iters = 15
		samples := make([]float64, 0, iters)
		var sum float64
		for i := 0; i < iters; i++ {
			t0 := time.Now()
			runOnce()
			ms := float64(time.Since(t0).Microseconds()) / 1000.0
			samples = append(samples, ms)
			sum += ms
		}
		slices.Sort(samples)
		med := samples[len(samples)/2]
		avg := sum / float64(iters)
		results[q.Name] = queryResult{MedianMs: med, AvgMs: avg, Plan: plan}
		t.Logf("[%s] median=%.3fms avg=%.3fms", q.Name, med, avg)
		for _, p := range plan {
			t.Logf("  PLAN: %s", p)
		}
	}

	// Benchmark 2,000 event inserts on a 50k table
	dbInsPath := filepath.Join(tmpDir, "bench_ins.db")
	dbIns, err := OpenDB(dbInsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := AutoMigrate(dbIns); err != nil {
		t.Fatal(err)
	}
	sqlIns, _ := dbIns.DB()
	t.Cleanup(func() { _ = sqlIns.Close() })

	tx2, _ := sqlIns.Begin()
	st2, _ := tx2.Prepare(`INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, 'download', ?, '', ?, ?, ?, ?, ?, ?, 12, '127.0.0.1', 'UA', '')`)
	for i := 0; i < 50000; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		st, ec := "ok", ""
		if i%20 == 0 {
			st, ec = "failed", "ERR"
		}
		_, _ = st2.Exec(ts, fmt.Sprintf("prd_%d", i%100), fmt.Sprintf("var_%d", i%400), fmt.Sprintf("rel_%d", i%5000), fmt.Sprintf("sess_%d", i%5000), fmt.Sprintf("dev_%d", i%2000), st, ec)
	}
	_ = st2.Close()
	_ = tx2.Commit()

	tIns0 := time.Now()
	tx3, _ := sqlIns.Begin()
	st3, _ := tx3.Prepare(`INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, 'download', ?, '', ?, ?, ?, ?, 'ok', '', 12, '127.0.0.1', 'UA', '')`)
	for i := 50000; i < 52000; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		_, _ = st3.Exec(ts, fmt.Sprintf("prd_%d", i%100), fmt.Sprintf("var_%d", i%400), fmt.Sprintf("rel_%d", i%5000), fmt.Sprintf("sess_%d", i%5000), fmt.Sprintf("dev_%d", i%2000))
	}
	_ = st3.Close()
	_ = tx3.Commit()
	insTxMs := float64(time.Since(tIns0).Microseconds()) / 1000.0
	t.Logf("[events 2,000 inserts on 50k table (tx)] %.3fms", insTxMs)
	results["events_2000_inserts_tx_ms"] = insTxMs

	var idxCount int
	_ = sqlDB.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex_%'").Scan(&idxCount)
	fi, _ := os.Stat(dbPath)
	sizeMiB := float64(fi.Size()) / 1024.0 / 1024.0
	t.Logf("[DB stats] indexes=%d size=%.2f MiB", idxCount, sizeMiB)
	results["index_count"] = idxCount
	results["db_size_mib"] = sizeMiB

	if outPath != "" {
		b, _ := json.MarshalIndent(results, "", "  ")
		_ = os.WriteFile(outPath, b, 0o644)
	}
}
