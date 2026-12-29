package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func buildBenchUDIDList(n int) string {
	var b strings.Builder
	b.Grow(n*28 + 2)
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"00008030-%016X"`, i)
	}
	b.WriteByte(']')
	return b.String()
}

type benchProductSpec struct {
	slug               string
	numVariants        int
	numIOSVariants     int
	releasesPerVariant int
	udidsPerProfile    int
	password           string
}

func seedBenchProduct(b *testing.B, db *gorm.DB, spec benchProductSpec) (store.Product, string) {
	b.Helper()
	p := store.Product{
		ID:          "prd_" + spec.slug,
		Slug:        spec.slug,
		Name:        "Bench " + spec.slug,
		Description: "Benchmark product fixture",
		Published:   true,
	}
	if err := db.Create(&p).Error; err != nil {
		b.Fatalf("create product: %v", err)
	}

	otherPlatforms := []string{"android", "macos", "windows", "linux"}
	variants := make([]store.Variant, 0, spec.numVariants)
	for i := 0; i < spec.numVariants; i++ {
		var plat, ext string
		if i < spec.numIOSVariants {
			plat = "ios"
			ext = "ipa"
		} else {
			plat = otherPlatforms[(i-spec.numIOSVariants)%len(otherPlatforms)]
			ext = "bin"
		}
		variants = append(variants, store.Variant{
			ID:            fmt.Sprintf("var_%s_%02d", spec.slug, i),
			ProductID:     p.ID,
			Platform:      plat,
			Identifier:    fmt.Sprintf("com.bench.%s.%d", plat, i),
			DisplayName:   fmt.Sprintf("%s %d", plat, i),
			InstallerType: ext,
			SortOrder:     i,
			Published:     true,
		})
	}
	if err := db.CreateInBatches(&variants, 100).Error; err != nil {
		b.Fatalf("create variants: %v", err)
	}

	udidsJSON := buildBenchUDIDList(spec.udidsPerProfile)
	certsJSON := `[{"name":"Apple Distribution: Example Corp","serial":"0123456789ABCDEF","sha1":"AABBCCDDEEFF00112233445566778899AABBCCDD"}]`
	entJSON := `{"application-identifier":"TEAM123456.com.bench.ios","aps-environment":"production","get-task-allow":false,"keychain-access-groups":["TEAM123456.*"]}`
	now := time.Now().UTC().Truncate(time.Second)

	releases := make([]store.Release, 0, spec.numVariants*spec.releasesPerVariant)
	profiles := make([]store.ProvisioningProfile, 0, spec.numIOSVariants*spec.releasesPerVariant)
	for i, v := range variants {
		for j := 0; j < spec.releasesPerVariant; j++ {
			relID := fmt.Sprintf("rel_%s_%02d_%04d", spec.slug, i, j)
			releases = append(releases, store.Release{
				ID:          relID,
				VariantID:   v.ID,
				Version:     fmt.Sprintf("1.%d.%d", i, j),
				Build:       int64(j + 1),
				Channel:     "beta",
				MinOS:       "16.0",
				Changelog:   "Release notes for build",
				SizeBytes:   42_000_000,
				StoragePath: fmt.Sprintf("s3://bucket/%s/%s/%s/app.%s", p.ID, v.ID, relID, v.InstallerType),
				CreatedAt:   now.Add(time.Duration(j) * time.Minute),
			})
			if v.Platform == "ios" {
				profiles = append(profiles, store.ProvisioningProfile{
					ID:                 fmt.Sprintf("prof_%s_%02d_%04d", spec.slug, i, j),
					ReleaseID:          relID,
					UUID:               fmt.Sprintf("uuid-%02d-%04d", i, j),
					Name:               "Bench AdHoc Profile",
					TeamID:             "TEAM123456",
					TeamName:           "Bench Team",
					AppIDName:          "Bench App",
					AppIDPrefix:        "TEAM123456",
					BundleID:           v.Identifier,
					Platform:           "iOS",
					ProfileType:        "ad-hoc",
					CreationDate:       now.Add(-24 * time.Hour),
					ExpirationDate:     now.Add(365 * 24 * time.Hour),
					Certificates:       certsJSON,
					ProvisionedDevices: udidsJSON,
					Entitlements:       entJSON,
					CreatedAt:          now,
				})
			}
		}
	}
	if err := db.CreateInBatches(&releases, 500).Error; err != nil {
		b.Fatalf("create releases: %v", err)
	}
	if len(profiles) > 0 {
		if err := db.CreateInBatches(&profiles, 200).Error; err != nil {
			b.Fatalf("create profiles: %v", err)
		}
	}

	cookie := ""
	if spec.password != "" {
		mode := accessPassword
		pw := spec.password
		if err := updateProductFields(db, &p, adminProductInput{AccessMode: &mode, Password: &pw}); err != nil {
			b.Fatalf("lock product: %v", err)
		}
		key, err := grantKey(db)
		if err != nil {
			b.Fatalf("grant key: %v", err)
		}
		g := accessGrant{ProductID: p.ID, Source: "p", Version: p.AccessVersion, Expires: time.Now().Add(24 * time.Hour)}
		cookie = accessCookiePref + p.ID + "=" + signGrant(key, g)
	}
	return p, cookie
}

func BenchmarkProductDetail10WH(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://dl.example.com"

	runSuite := func(b *testing.B, spec benchProductSpec) {
		db := openBenchDB(b)
		p, cookie := seedBenchProduct(b, db, spec)

		var queryCount atomic.Int64
		var maxInParams atomic.Int64
		trackSQL := func(tx *gorm.DB) {
			queryCount.Add(1)
		}
		trackParams := func(tx *gorm.DB) {
			n := int64(len(tx.Statement.Vars))
			for {
				cur := maxInParams.Load()
				if n <= cur || maxInParams.CompareAndSwap(cur, n) {
					break
				}
			}
		}
		_ = db.Callback().Query().Before("gorm:query").Register("bench:track_sql_q", trackSQL)
		_ = db.Callback().Query().After("gorm:query").Register("bench:track_params_q", trackParams)
		_ = db.Callback().Row().Before("gorm:row").Register("bench:track_sql_r", trackSQL)
		_ = db.Callback().Row().After("gorm:row").Register("bench:track_params_r", trackParams)
		_ = db.Callback().Raw().Before("gorm:raw").Register("bench:track_sql_raw", trackSQL)
		_ = db.Callback().Raw().After("gorm:raw").Register("bench:track_params_raw", trackParams)

		r := gin.New()
		r.GET("/api/products/:productID", ProductDetailJSON(db, cfg))

		doReq := func(target, etag string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if cookie != "" {
				req.Header.Set("Cookie", cookie)
			}
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			r.ServeHTTP(rr, req)
			return rr
		}

		target := "/api/products/" + p.Slug

		b.Run("Cold", func(b *testing.B) {
			maxInParams.Store(0)
			var payloadBytes int64
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				cacheFor(db).invalidate()
				b.StartTimer()
				rr := doReq(target, "")
				if rr.Code != http.StatusOK {
					b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				payloadBytes = int64(rr.Body.Len())
			}
			b.ReportMetric(float64(payloadBytes), "payload_B")
			b.ReportMetric(float64(maxInParams.Load()), "max_sql_params")
		})

		b.Run("Warm200", func(b *testing.B) {
			cacheFor(db).invalidate()
			first := doReq(target, "")
			if first.Code != http.StatusOK {
				b.Fatalf("warmup status=%d", first.Code)
			}
			queryCount.Store(0)
			var payloadBytes int64
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rr := doReq(target, "")
				if rr.Code != http.StatusOK {
					b.Fatalf("status=%d", rr.Code)
				}
				payloadBytes = int64(rr.Body.Len())
			}
			b.ReportMetric(float64(payloadBytes), "payload_B")
			b.ReportMetric(float64(queryCount.Load())/float64(b.N), "queries/op")
		})

		if spec.password == "" {
			b.Run("WarmIfNoneMatch", func(b *testing.B) {
				cacheFor(db).invalidate()
				first := doReq(target, "")
				if first.Code != http.StatusOK {
					b.Fatalf("warmup status=%d", first.Code)
				}
				etag := first.Header().Get("ETag")
				var payloadBytes int64
				var statusCode int
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rr := doReq(target, etag)
					if rr.Code != http.StatusOK && rr.Code != http.StatusNotModified {
						b.Fatalf("status=%d", rr.Code)
					}
					statusCode = rr.Code
					payloadBytes = int64(rr.Body.Len())
				}
				b.ReportMetric(float64(payloadBytes), "payload_B")
				b.ReportMetric(float64(statusCode), "http_status")
			})
		}

		if spec.releasesPerVariant > 20 && spec.password == "" {
			limitTarget := target + "?limit=20"
			b.Run("Limit20Cold", func(b *testing.B) {
				maxInParams.Store(0)
				var payloadBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					cacheFor(db).invalidate()
					b.StartTimer()
					rr := doReq(limitTarget, "")
					if rr.Code != http.StatusOK {
						b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
					}
					payloadBytes = int64(rr.Body.Len())
				}
				b.ReportMetric(float64(payloadBytes), "payload_B")
				b.ReportMetric(float64(maxInParams.Load()), "max_sql_params")
			})
		}
	}

	b.Run("Normal_4v_20r_50udid", func(b *testing.B) {
		runSuite(b, benchProductSpec{
			slug: "norm", numVariants: 4, numIOSVariants: 1,
			releasesPerVariant: 20, udidsPerProfile: 50,
		})
	})

	b.Run("NormalLocked_4v_20r_50udid", func(b *testing.B) {
		runSuite(b, benchProductSpec{
			slug: "normlock", numVariants: 4, numIOSVariants: 1,
			releasesPerVariant: 20, udidsPerProfile: 50,
			password: "secret-password",
		})
	})

	b.Run("Huge_20v_500r_1000udid", func(b *testing.B) {
		runSuite(b, benchProductSpec{
			slug: "huge", numVariants: 20, numIOSVariants: 4,
			releasesPerVariant: 500, udidsPerProfile: 1000,
		})
	})

	b.Run("HugeLocked_20v_500r_1000udid", func(b *testing.B) {
		runSuite(b, benchProductSpec{
			slug: "hugelock", numVariants: 20, numIOSVariants: 4,
			releasesPerVariant: 500, udidsPerProfile: 1000,
			password: "secret-password",
		})
	})
}

func BenchmarkFormatProvisioningProfile1000UDIDs(b *testing.B) {
	now := time.Now().UTC().Truncate(time.Second)
	prof := store.ProvisioningProfile{
		ID:                 "prof_bench",
		ReleaseID:          "rel_bench",
		UUID:               "11111111-2222-3333-4444-555555555555",
		Name:               "Bench AdHoc 1000",
		TeamID:             "TEAM123456",
		TeamName:           "Bench Team",
		AppIDName:          "Bench App",
		AppIDPrefix:        "TEAM123456",
		BundleID:           "com.bench.ios",
		Platform:           "iOS",
		ProfileType:        "ad-hoc",
		CreationDate:       now.Add(-24 * time.Hour),
		ExpirationDate:     now.Add(365 * 24 * time.Hour),
		Certificates:       `[{"name":"Apple Distribution: Example Corp","serial":"0123456789ABCDEF"}]`,
		ProvisionedDevices: buildBenchUDIDList(1000),
		Entitlements:       `{"application-identifier":"TEAM123456.com.bench.ios","aps-environment":"production"}`,
	}

	b.Run("FormatOnly", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = formatProvisioningProfile(prof)
		}
	})

	b.Run("FormatAndMarshal", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			raw, err := json.Marshal(formatProvisioningProfile(prof))
			if err != nil || len(raw) == 0 {
				b.Fatalf("marshal: %v", err)
			}
		}
	})
}

func legacyFormatProvisioningProfileRef(p store.ProvisioningProfile) gin.H {
	res := gin.H{
		"uuid": p.UUID, "name": p.Name, "team_id": p.TeamID, "team_name": p.TeamName,
		"app_id_name": p.AppIDName, "app_id_prefix": p.AppIDPrefix, "bundle_id": p.BundleID,
		"platform": p.Platform, "profile_type": p.ProfileType,
		"provisions_all_devices": p.ProvisionsAllDevices, "creation_date": p.CreationDate, "expiration_date": p.ExpirationDate,
	}
	if p.Certificates != "" && json.Valid([]byte(p.Certificates)) {
		res["certificates"] = json.RawMessage(p.Certificates)
	}
	if p.ProvisionedDevices != "" {
		var devices []string
		if json.Unmarshal([]byte(p.ProvisionedDevices), &devices) == nil {
			res["provisioned_devices"], res["device_count"] = devices, len(devices)
		}
	}
	if p.Entitlements != "" && json.Valid([]byte(p.Entitlements)) {
		res["entitlements"] = json.RawMessage(p.Entitlements)
	}
	return res
}

func TestFormatProvisioningProfileEquivalence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	base := store.ProvisioningProfile{
		UUID:           "uuid-1",
		Name:           "AdHoc Profile",
		TeamID:         "TEAM1",
		TeamName:       "Example Team",
		AppIDName:      "Example App",
		AppIDPrefix:    "TEAM1",
		BundleID:       "com.example.app",
		Platform:       "iOS",
		ProfileType:    "ad-hoc",
		CreationDate:   now.Add(-time.Hour),
		ExpirationDate: now.Add(time.Hour),
	}

	cases := []struct {
		name    string
		devices string
		certs   string
		ents    string
	}{
		{"normal", `["UDID-1","UDID-2","UDID-3"]`, `[{"name":"Cert"}]`, `{"get-task-allow":false}`},
		{"whitespace", " [ \n \"UDID-1\" , \t \"UDID-2\" ] ", `[]`, `{}`},
		{"empty_array", `[]`, `[]`, `{}`},
		{"json_null", `null`, ``, ``},
		{"empty_string", ``, ``, ``},
		{"escapes_and_html", `["a\"b","c\\d","e\/f\b\f\n\r\t\u0041","<script>&"]`, `[{"name":"<A&B>"}]`, `{"k":"v"}`},
		{"invalid_unclosed", `["UDID-1"`, `bad`, `bad`},
		{"invalid_trailing_comma", `["UDID-1",]`, ``, ``},
		{"invalid_missing_comma", `["UDID-1" "UDID-2"]`, ``, ``},
		{"invalid_trailing_garbage", `["UDID-1"] extra`, ``, ``},
		{"invalid_control_char", "[\"bad\x01ctrl\"]", ``, ``},
		{"invalid_escape", `["bad\q"]`, ``, ``},
		{"invalid_unicode_short", `["bad\u123"]`, ``, ``},
		{"invalid_unicode_hex", `["bad\u123z"]`, ``, ``},
		{"non_array_object", `{"a":"b"}`, ``, ``},
		{"non_string_array", `[1, 2, 3]`, ``, ``},
		{"large_1000", buildBenchUDIDList(1000), `[{"name":"Cert"}]`, `{"k":"v"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.ProvisionedDevices = tc.devices
			p.Certificates = tc.certs
			p.Entitlements = tc.ents

			gotBytes, err := json.Marshal(formatProvisioningProfile(p))
			if err != nil {
				t.Fatalf("marshal got: %v", err)
			}
			wantBytes, err := json.Marshal(legacyFormatProvisioningProfileRef(p))
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			var gotMap, wantMap map[string]any
			if err := json.Unmarshal(gotBytes, &gotMap); err != nil {
				t.Fatalf("unmarshal got: %v", err)
			}
			if err := json.Unmarshal(wantBytes, &wantMap); err != nil {
				t.Fatalf("unmarshal want: %v", err)
			}
			if !reflect.DeepEqual(gotMap, wantMap) {
				t.Fatalf("mismatch:\ngot:  %s\nwant: %s", gotBytes, wantBytes)
			}
		})
	}
}

func TestLoadProfilesD1ChunkingIOSOnlyAndPublicLean(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"

	p := store.Product{ID: "prd_chunk", Slug: "chunk-app", Name: "Chunk App", Published: true}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	iosVar := store.Variant{ID: "var_c_ios", ProductID: p.ID, Platform: "ios", Identifier: "com.chunk.ios", Published: true}
	andVar := store.Variant{ID: "var_c_and", ProductID: p.ID, Platform: "android", Identifier: "com.chunk.and", Published: true}
	if err := db.Create(&iosVar).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&andVar).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	var releases []store.Release
	var profiles []store.ProvisioningProfile
	for i := 0; i < 190; i++ {
		iosRelID := fmt.Sprintf("rel_c_ios_%03d", i)
		andRelID := fmt.Sprintf("rel_c_and_%03d", i)
		releases = append(releases,
			store.Release{ID: iosRelID, VariantID: iosVar.ID, Version: "1.0", Build: int64(i + 1), CreatedAt: now.Add(time.Duration(i) * time.Second)},
			store.Release{ID: andRelID, VariantID: andVar.ID, Version: "1.0", Build: int64(i + 1), CreatedAt: now.Add(time.Duration(i) * time.Second)},
		)
		devJSON := `["UDID-A","UDID-B","UDID-C"]`
		switch i {
		case 0:
			devJSON = "" // empty -> device_count omitted
		case 1:
			devJSON = "[]" // empty array -> device_count 0
		case 2:
			devJSON = " \n [\"UDID-WS\"]" // leading whitespace -> device_count 1
		case 3:
			devJSON = "[corrupt-json" // corrupt JSON starting with '[' -> triggers safe fallback, device_count omitted
		case 4:
			devJSON = "{}" // object -> device_count omitted
		}
		profiles = append(profiles, store.ProvisioningProfile{
			ID:                 fmt.Sprintf("prof_c_%03d", i),
			ReleaseID:          iosRelID,
			UUID:               fmt.Sprintf("uuid-%03d", i),
			Name:               "Profile",
			TeamID:             "TEAM",
			TeamName:           "Team",
			BundleID:           "com.chunk.ios",
			Platform:           "iOS",
			ProfileType:        "ad-hoc",
			CreationDate:       now.Add(-time.Hour),
			ExpirationDate:     now.Add(24 * time.Hour),
			Certificates:       `[{"name":"Cert"}]`,
			ProvisionedDevices: devJSON,
			Entitlements:       `{"k":"v"}`,
			CreatedAt:          now,
		})
	}
	if err := db.CreateInBatches(&releases, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(&profiles, 100).Error; err != nil {
		t.Fatal(err)
	}

	var maxParams atomic.Int64
	var sawAndroidInProfileQuery atomic.Bool
	inspect := func(tx *gorm.DB) {
		n := int64(len(tx.Statement.Vars))
		for {
			cur := maxParams.Load()
			if n <= cur || maxParams.CompareAndSwap(cur, n) {
				break
			}
		}
		if strings.Contains(tx.Statement.SQL.String(), "provisioning_profiles") {
			for _, v := range tx.Statement.Vars {
				if s, ok := v.(string); ok && strings.HasPrefix(s, "rel_c_and_") {
					sawAndroidInProfileQuery.Store(true)
				}
			}
		}
	}
	_ = db.Callback().Query().After("gorm:query").Register("test:chunk_q", inspect)
	_ = db.Callback().Row().After("gorm:row").Register("test:chunk_r", inspect)
	_ = db.Callback().Raw().After("gorm:raw").Register("test:chunk_raw", inspect)

	// 1. Admin / loadProductTree: all 190 profiles loaded in <=80-param batches, iOS-only.
	_, _, fullProfs, err := loadProductTree(db, p.ID, false)
	if err != nil {
		t.Fatalf("loadProductTree: %v", err)
	}
	if len(fullProfs) != 190 {
		t.Fatalf("expected 190 full profiles, got %d", len(fullProfs))
	}
	if maxParams.Load() > sqlInBatchSize {
		t.Fatalf("max SQL params = %d, want <= %d", maxParams.Load(), sqlInBatchSize)
	}
	if sawAndroidInProfileQuery.Load() {
		t.Fatal("non-iOS release ID was passed to provisioning_profiles query")
	}

	// 2. Public ProductDetailJSON: lean profiles with exact device_count & no UDID/cert/entitlement leak.
	maxParams.Store(0)
	payload := performJSONRequest(t, ProductDetailJSON(db, cfg), http.MethodGet, "/api/products/"+p.Slug, gin.Params{
		{Key: "productID", Value: p.Slug},
	})
	if maxParams.Load() > sqlInBatchSize {
		t.Fatalf("public ProductDetailJSON max SQL params = %d, want <= %d", maxParams.Load(), sqlInBatchSize)
	}
	if sawAndroidInProfileQuery.Load() {
		t.Fatal("public ProductDetailJSON passed non-iOS release ID to provisioning_profiles query")
	}
	variants := payload["data"].(map[string]any)["variants"].([]any)
	var iosRels []any
	for _, rawV := range variants {
		v := rawV.(map[string]any)
		if v["platform"] == "ios" {
			iosRels = v["releases"].([]any)
		}
	}
	if len(iosRels) != 190 {
		t.Fatalf("expected 190 ios releases, got %d", len(iosRels))
	}
	byID := make(map[string]map[string]any, len(iosRels))
	for _, rawR := range iosRels {
		r := rawR.(map[string]any)
		byID[r["id"].(string)] = r
	}
	checkPublicProfile := func(relID string, wantCount *int) {
		t.Helper()
		prof, ok := byID[relID]["provisioning_profile"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing provisioning_profile", relID)
		}
		for _, forbidden := range []string{"provisioned_devices", "certificates", "entitlements"} {
			if _, exists := prof[forbidden]; exists {
				t.Fatalf("%s leaked %q in public ProductDetailJSON", relID, forbidden)
			}
		}
		got, has := prof["device_count"]
		if wantCount == nil {
			if has {
				t.Fatalf("%s expected omitted device_count, got %v", relID, got)
			}
		} else if !has || int(got.(float64)) != *wantCount {
			t.Fatalf("%s device_count = %v (has=%v), want %d", relID, got, has, *wantCount)
		}
	}
	zero, one, three := 0, 1, 3
	checkPublicProfile("rel_c_ios_000", nil)
	checkPublicProfile("rel_c_ios_001", &zero)
	checkPublicProfile("rel_c_ios_002", &one)
	checkPublicProfile("rel_c_ios_003", nil)
	checkPublicProfile("rel_c_ios_004", nil)
	checkPublicProfile("rel_c_ios_005", &three)

	// 3. AdminGetProduct STILL returns full provisioned_devices, certificates, entitlements, device_count.
	adminPayload := performAdminJSONRequest(t, AdminGetProduct(db), http.MethodGet, "/admin/api/products/"+p.ID, gin.Params{
		{Key: "productID", Value: p.ID},
	}, nil)
	adminVars := adminPayload["data"].(map[string]any)["variants"].([]any)
	for _, rawV := range adminVars {
		v := rawV.(map[string]any)
		if v["platform"] != "ios" {
			continue
		}
		firstRel := v["releases"].([]any)[0].(map[string]any)
		prof := firstRel["provisioning_profile"].(map[string]any)
		if devs, ok := prof["provisioned_devices"].([]any); !ok || len(devs) != 3 {
			t.Fatalf("AdminGetProduct missing provisioned_devices: %v", prof)
		}
		if _, ok := prof["certificates"]; !ok {
			t.Fatalf("AdminGetProduct missing certificates: %v", prof)
		}
		if _, ok := prof["entitlements"]; !ok {
			t.Fatalf("AdminGetProduct missing entitlements: %v", prof)
		}
		if int(prof["device_count"].(float64)) != 3 {
			t.Fatalf("AdminGetProduct device_count = %v, want 3", prof["device_count"])
		}
	}
}

func TestProductDetailJSONETag304AndInvalidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	cfg.Server.LANCache.Origin = "https://lan.example.com"
	cfg.Server.LANCache.OfficeNetworks = []string{"203.0.113.10/32"}
	product, _, _ := seedProductFixture(t, db)
	if err := db.Model(&store.Release{}).Where("id = ?", "rel_ios").Update("storage_path", "s3://bucket/app.ipa").Error; err != nil {
		t.Fatal(err)
	}

	g := gin.New()
	if err := g.SetTrustedProxies([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))

	get := func(path, ifNoneMatch, xff string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		g.ServeHTTP(w, req)
		return w
	}

	w1 := get("/api/products/"+product.Slug, "", "198.51.100.1")
	if w1.Code != http.StatusOK {
		t.Fatalf("first GET: %d", w1.Code)
	}
	etag := w1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected non-empty ETag header")
	}
	if got := w1.Header().Get("Cache-Control"); got != "public, no-cache" {
		t.Fatalf("Cache-Control = %q, want public, no-cache", got)
	}

	for _, hdr := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		w304 := get("/api/products/"+product.Slug, hdr, "198.51.100.1")
		if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 || w304.Header().Get("ETag") != etag {
			t.Fatalf("If-None-Match=%q: got status=%d len=%d etag=%q", hdr, w304.Code, w304.Body.Len(), w304.Header().Get("ETag"))
		}
	}

	wMiss := get("/api/products/"+product.Slug, `"different"`, "198.51.100.1")
	if wMiss.Code != http.StatusOK || wMiss.Body.Len() == 0 {
		t.Fatalf("mismatched ETag: status=%d len=%d", wMiss.Code, wMiss.Body.Len())
	}

	// Office LAN client gets private, no-cache and a distinct ETag (lan_cache: true).
	wOffice := get("/api/products/"+product.Slug, etag, "203.0.113.10")
	if wOffice.Code != http.StatusOK {
		t.Fatalf("office client with external ETag must get 200, got %d", wOffice.Code)
	}
	if got := wOffice.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("office Cache-Control = %q, want private, no-cache", got)
	}
	officeETag := wOffice.Header().Get("ETag")
	if officeETag == "" || officeETag == etag {
		t.Fatalf("office ETag %q should differ from external ETag %q", officeETag, etag)
	}
	wOffice304 := get("/api/products/"+product.Slug, officeETag, "203.0.113.10")
	if wOffice304.Code != http.StatusNotModified || wOffice304.Body.Len() != 0 {
		t.Fatalf("office 304: status=%d len=%d", wOffice304.Code, wOffice304.Body.Len())
	}

	// Mutating the product invalidates the cache and produces a new ETag.
	if err := db.Model(&store.Product{}).Where("id = ?", product.ID).Update("name", "Demo Suite v2").Error; err != nil {
		t.Fatal(err)
	}
	wAfter := get("/api/products/"+product.Slug, etag, "198.51.100.1")
	if wAfter.Code != http.StatusOK {
		t.Fatalf("after mutation with old ETag: got %d, want 200", wAfter.Code)
	}
	newETag := wAfter.Header().Get("ETag")
	if newETag == "" || newETag == etag {
		t.Fatalf("expected new ETag after mutation, got %q (old %q)", newETag, etag)
	}
	if !strings.Contains(wAfter.Body.String(), "Demo Suite v2") {
		t.Fatalf("expected updated name in body: %s", wAfter.Body.String())
	}
}

func TestProductDetailJSONLockedBaseCacheZeroQueriesAndStrictAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"
	product, _, _ := seedProductFixture(t, db)
	// Inject tricky changelog strings to verify template splicing cannot corrupt user data.
	tricky := `Changelog with a=1, a%3D2, AOTA_GRANT_test, <script>&"quotes" 中文`
	if err := db.Model(&store.Release{}).Where("id = ?", "rel_ios").Update("changelog", tricky).Error; err != nil {
		t.Fatal(err)
	}
	mode, pw := accessPassword, "open-sesame"
	if err := updateProductFields(db, &product, adminProductInput{AccessMode: &mode, Password: &pw}); err != nil {
		t.Fatal(err)
	}
	share := store.ShareLink{ID: "shl_test", ProductID: product.ID, Token: "sharetok", ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&share).Error; err != nil {
		t.Fatal(err)
	}

	var queries atomic.Int64
	countQ := func(*gorm.DB) { queries.Add(1) }
	_ = db.Callback().Query().Before("gorm:query").Register("test:lock_q", countQ)
	_ = db.Callback().Row().Before("gorm:row").Register("test:lock_r", countQ)
	_ = db.Callback().Raw().Before("gorm:raw").Register("test:lock_raw", countQ)

	g := gin.New()
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))
	g.POST("/api/products/:productID/unlock", ProductUnlock(db, cfg))

	do := func(method, path, body, cookie string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		g.ServeHTTP(w, req)
		return w
	}

	// 1. Unauthenticated -> 403
	if w := do(http.MethodGet, "/api/products/"+product.Slug, "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated: got %d, want 403", w.Code)
	}

	// 2. Unlock with password and warm base cache.
	wUnlock := do(http.MethodPost, "/api/products/"+product.Slug+"/unlock", `{"password":"open-sesame"}`, "")
	if wUnlock.Code != http.StatusOK || len(wUnlock.Result().Cookies()) != 1 {
		t.Fatalf("unlock: status=%d", wUnlock.Code)
	}
	pwCookie := wUnlock.Result().Cookies()[0].Name + "=" + wUnlock.Result().Cookies()[0].Value

	wCold := do(http.MethodGet, "/api/products/"+product.Slug, "", pwCookie)
	if wCold.Code != http.StatusOK {
		t.Fatalf("cold locked GET: %d %s", wCold.Code, wCold.Body.String())
	}
	if cc := wCold.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("locked Cache-Control = %q, want private, no-store", cc)
	}

	// 3. Warm locked GET must execute 0 DB queries and produce byte-identical JSON to a fresh build.
	queries.Store(0)
	wWarm := do(http.MethodGet, "/api/products/"+product.Slug, "", pwCookie)
	if wWarm.Code != http.StatusOK {
		t.Fatalf("warm locked GET: %d", wWarm.Code)
	}
	if gotQ := queries.Load(); gotQ != 0 {
		t.Fatalf("warm password-locked ProductDetailJSON ran %d DB queries, want 0", gotQ)
	}
	if cc := wWarm.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("warm locked Cache-Control = %q, want private, no-store", cc)
	}

	// Extract the exact grant parameter from the warm response and compare against a fresh build.
	var decoded struct {
		Data struct {
			Variants []struct {
				Platform      string `json:"platform"`
				LatestRelease struct {
					Changelog string             `json:"changelog"`
					Actions   releaseActionLinks `json:"actions"`
				} `json:"latest_release"`
			} `json:"variants"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wWarm.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal warm: %v", err)
	}
	var gotGrant string
	for _, v := range decoded.Data.Variants {
		if v.Platform == "ios" {
			if v.LatestRelease.Changelog != tricky {
				t.Fatalf("changelog corrupted: got %q want %q", v.LatestRelease.Changelog, tricky)
			}
			dlURL, _ := url.Parse(v.LatestRelease.Actions.Download)
			gotGrant = dlURL.Query().Get("a")
			if gotGrant == "" {
				t.Fatalf("expected signed download link: %+v", v.LatestRelease.Actions)
			}
			mfURL, _ := url.Parse(v.LatestRelease.Actions.IOSManifest)
			if mfURL.Query().Get("a") != gotGrant {
				t.Fatalf("manifest grant %q != download grant %q", mfURL.Query().Get("a"), gotGrant)
			}
		}
	}
	domains := publicDomains{Primary: "https://download.example.com", DownloadBase: "https://download.example.com"}
	vs, rm, pm, err := loadPublicProductTree(db, product.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	freshEnv, _ := buildProductDetailEnvelope(product, vs, rm, pm, domains, false, gotGrant)
	freshBytes, err := json.Marshal(freshEnv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wWarm.Body.Bytes(), freshBytes) {
		t.Fatalf("spliced locked JSON differs from fresh marshal:\ngot:  %s\nwant: %s", wWarm.Body.Bytes(), freshBytes)
	}

	// 4. While base cache is warm, unauthenticated and forged requests MUST still be rejected with 403.
	if w := do(http.MethodGet, "/api/products/"+product.Slug, "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated while base cache warm: got %d, want 403", w.Code)
	}
	if w := do(http.MethodGet, "/api/products/"+product.Slug, "", accessCookiePref+product.ID+"=forged"); w.Code != http.StatusForbidden {
		t.Fatalf("forged cookie while base cache warm: got %d, want 403", w.Code)
	}

	// 5. A share-link visitor gets their OWN signed link (never leaks password visitor's grant).
	wShareUnlock := do(http.MethodPost, "/api/products/"+product.Slug+"/unlock", `{"share":"sharetok"}`, "")
	if wShareUnlock.Code != http.StatusOK {
		t.Fatalf("share unlock: %d", wShareUnlock.Code)
	}
	shareCookie := wShareUnlock.Result().Cookies()[0].Name + "=" + wShareUnlock.Result().Cookies()[0].Value
	wShare := do(http.MethodGet, "/api/products/"+product.Slug, "", shareCookie)
	if wShare.Code != http.StatusOK {
		t.Fatalf("share GET: %d", wShare.Code)
	}
	if !strings.Contains(wShare.Body.String(), "."+share.ID+".") {
		t.Fatalf("share visitor response did not contain share link grant: %s", wShare.Body.String())
	}

	// 6. Revoking share link immediately denies access.
	if err := db.Delete(&share).Error; err != nil {
		t.Fatal(err)
	}
	if w := do(http.MethodGet, "/api/products/"+product.Slug, "", shareCookie); w.Code != http.StatusForbidden {
		t.Fatalf("revoked share link: got %d, want 403", w.Code)
	}

	// 7. Changing password immediately invalidates base cache and old password cookie.
	newPW := "new-secret"
	if err := updateProductFields(db, &product, adminProductInput{Password: &newPW}); err != nil {
		t.Fatal(err)
	}
	if w := do(http.MethodGet, "/api/products/"+product.Slug, "", pwCookie); w.Code != http.StatusForbidden {
		t.Fatalf("old password cookie after password change: got %d, want 403", w.Code)
	}

	// 8. Locked product with 0 releases (empty variants) caches and serves cleanly.
	emptyProd := store.Product{ID: "prd_lock_empty", Slug: "lock-empty", Name: "Lock Empty", Published: true}
	emptyVar := store.Variant{ID: "var_lock_empty", ProductID: emptyProd.ID, Platform: "ios", Identifier: "com.empty.ios", Published: true}
	if err := db.Create(&emptyProd).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&emptyVar).Error; err != nil {
		t.Fatal(err)
	}
	if err := updateProductFields(db, &emptyProd, adminProductInput{AccessMode: &mode, Password: &newPW}); err != nil {
		t.Fatal(err)
	}
	wEU := do(http.MethodPost, "/api/products/lock-empty/unlock", `{"password":"new-secret"}`, "")
	if wEU.Code != http.StatusOK {
		t.Fatalf("empty locked unlock: %d", wEU.Code)
	}
	emptyCookie := wEU.Result().Cookies()[0].Name + "=" + wEU.Result().Cookies()[0].Value
	for i := 0; i < 2; i++ {
		wE := do(http.MethodGet, "/api/products/lock-empty", "", emptyCookie)
		if wE.Code != http.StatusOK || !strings.Contains(wE.Body.String(), `"latest_release":null,"releases":[]`) {
			t.Fatalf("empty locked pass %d: status=%d body=%s", i, wE.Code, wE.Body.String())
		}
	}
}

func TestProductDetailJSONOptionalLimitAndConcurrency(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"

	p := store.Product{ID: "prd_lim", Slug: "lim-app", Name: "Limit App", Published: true}
	vIOS := store.Variant{ID: "var_lim_ios", ProductID: p.ID, Platform: "ios", Identifier: "com.lim.ios", Published: true}
	vAnd := store.Variant{ID: "var_lim_and", ProductID: p.ID, Platform: "android", Identifier: "com.lim.and", Published: true}
	for _, rec := range []any{&p, &vIOS, &vAnd} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= 10; i++ {
		rIOS := store.Release{ID: fmt.Sprintf("rel_lim_ios_%02d", i), VariantID: vIOS.ID, Version: "1.0", Build: int64(i), CreatedAt: now.Add(time.Duration(i) * time.Minute)}
		rAnd := store.Release{ID: fmt.Sprintf("rel_lim_and_%02d", i), VariantID: vAnd.ID, Version: "1.0", Build: int64(i), CreatedAt: now.Add(time.Duration(i) * time.Minute)}
		prof := store.ProvisioningProfile{
			ID: fmt.Sprintf("prof_lim_%02d", i), ReleaseID: rIOS.ID, UUID: fmt.Sprintf("u-%02d", i),
			Name: "P", Platform: "iOS", ProfileType: "ad-hoc", ProvisionedDevices: `["U1","U2"]`,
			CreationDate: now, ExpirationDate: now.Add(time.Hour),
		}
		for _, rec := range []any{&rIOS, &rAnd, &prof} {
			if err := db.Create(rec).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	g := gin.New()
	g.GET("/api/products/:productID", ProductDetailJSON(db, cfg))

	get := func(target string) (int, map[string]any) {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// Default (unlimited) returns all 10 per variant.
	code, env := get("/api/products/lim-app")
	if code != http.StatusOK {
		t.Fatalf("default status=%d", code)
	}
	for _, rawV := range env["data"].(map[string]any)["variants"].([]any) {
		v := rawV.(map[string]any)
		if got := len(v["releases"].([]any)); got != 10 {
			t.Fatalf("default %v releases = %d, want 10", v["platform"], got)
		}
	}

	// ?limit=3 returns newest 3 per variant (builds 10, 9, 8) and does not pollute unlimited cache.
	code, env = get("/api/products/lim-app?limit=3")
	if code != http.StatusOK {
		t.Fatalf("limit=3 status=%d", code)
	}
	for _, rawV := range env["data"].(map[string]any)["variants"].([]any) {
		v := rawV.(map[string]any)
		rels := v["releases"].([]any)
		if len(rels) != 3 {
			t.Fatalf("limit=3 %v releases = %d, want 3", v["platform"], len(rels))
		}
		if gotBuild := int(rels[0].(map[string]any)["build"].(float64)); gotBuild != 10 {
			t.Fatalf("newest build = %d, want 10", gotBuild)
		}
		if gotOldest := int(rels[2].(map[string]any)["build"].(float64)); gotOldest != 8 {
			t.Fatalf("3rd build = %d, want 8", gotOldest)
		}
		if v["platform"] == "ios" {
			prof := rels[0].(map[string]any)["provisioning_profile"].(map[string]any)
			if int(prof["device_count"].(float64)) != 2 {
				t.Fatalf("limit=3 ios device_count = %v, want 2", prof["device_count"])
			}
		}
	}

	// Invalid limit returns 400 BAD_REQUEST.
	for _, bad := range []string{"0", "-5", "abc", "1001"} {
		if code, _ := get("/api/products/lim-app?limit=" + bad); code != http.StatusBadRequest {
			t.Errorf("limit=%s: got %d, want 400", bad, code)
		}
	}

	// Concurrent reads + 304 checks stay race-free.
	wInit := httptest.NewRecorder()
	g.ServeHTTP(wInit, httptest.NewRequest(http.MethodGet, "/api/products/lim-app", nil))
	etag := wInit.Header().Get("ETag")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				w := httptest.NewRecorder()
				target := "/api/products/lim-app"
				if idx%3 == 1 {
					target += "?limit=3"
				}
				req := httptest.NewRequest(http.MethodGet, target, nil)
				if idx%3 == 2 {
					req.Header.Set("If-None-Match", etag)
				}
				g.ServeHTTP(w, req)
				if w.Code != http.StatusOK && w.Code != http.StatusNotModified {
					t.Errorf("concurrent status=%d", w.Code)
				}
			}
		}(i)
	}
	wg.Wait()
}
