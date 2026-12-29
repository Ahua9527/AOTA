package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestDetectArtifact(t *testing.T) {
	cases := []struct {
		file      string
		platform  string
		arch      string
		installer string
		version   string
	}{
		{"MyApp-1.2.3-arm64.dmg", "macos", "arm64", "dmg", "1.2.3"},
		{"MyApp-1.2.3-beta.1-arm64.dmg", "macos", "arm64", "dmg", "1.2.3-beta.1"},
		{"MyApp_v2.0.1-intel.dmg", "macos", "x86_64", "dmg", "2.0.1"},
		{"MyApp-1.4.0-x64.exe", "windows", "x86_64", "exe", "1.4.0"},
		{"MyApp-1.4.0-arm64.msi", "windows", "arm64", "msi", "1.4.0"},
		{"MyApp-1.4.0-x86_64.AppImage", "linux", "x86_64", "appimage", "1.4.0"},
		{"myapp_1.4.0_amd64.deb", "linux", "x86_64", "deb", "1.4.0"},
		{"MyApp-1.4.0.ipa", "ios", "arm64", "ipa", "1.4.0"},
		{"MyApp-1.4.0-arm64-v8a.apk", "android", "arm64", "apk", "1.4.0"},
		{"MyApp-macos-universal.zip", "macos", "universal", "zip", ""},
	}
	for _, tc := range cases {
		spec := DetectArtifact(tc.file)
		if spec.Platform != tc.platform || spec.Arch != tc.arch || spec.InstallerType != tc.installer || spec.Version != tc.version {
			t.Errorf("DetectArtifact(%q) = %+v, want platform=%s arch=%s installer=%s version=%s",
				tc.file, spec, tc.platform, tc.arch, tc.installer, tc.version)
		}
	}
}

func TestParseArtifactFlag(t *testing.T) {
	spec, err := ParseArtifactFlag("macos:apple-silicon:zip=/tmp/app.zip")
	if err != nil {
		t.Fatalf("ParseArtifactFlag: %v", err)
	}
	if spec.Platform != "macos" || spec.Arch != "arm64" || spec.InstallerType != "zip" || spec.FilePath != "/tmp/app.zip" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

func startTestAOTAServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	ts, workDir, _ := startTestAOTAServerDB(t)
	return ts, workDir
}

// startTestAOTAServerDB is startTestAOTAServer that also returns its database.
func startTestAOTAServerDB(t *testing.T) (*httptest.Server, string, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	workDir := t.TempDir()
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// One connection, as store.OpenDB uses: with several, concurrent uploads
	// in a shared-cache memory database fail with "database table is locked".
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	cfg := &config.Config{}
	cfg.Server.DataDir = filepath.Join(workDir, "data")
	cfg.Server.Organization = "Test Org"
	cfg.Auth.AdminTokens = []string{"test-admin-token"}

	g := gin.New()
	server.RegisterRoutes(g, db, cfg)
	ts := httptest.NewServer(g)
	t.Cleanup(ts.Close)

	// Seed default settings pointing to test server
	db.Save(&store.SystemSettings{
		ID:               "default",
		PrimaryDomain:    ts.URL,
		SecondaryDomains: "[]",
		Organization:     "Test Org",
		StorageType:      "local",
	})

	return ts, workDir, db
}

func runCLI(t *testing.T, stdin string, args ...string) (int, map[string]any, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &App{
		Version: "test",
		Commit:  "abc1234",
		Stdin:   strings.NewReader(stdin),
		Stdout:  &stdout,
		Stderr:  &stderr,
	}
	code := app.Run(context.Background(), args)

	var parsed map[string]any
	if stdout.Len() > 0 {
		_ = json.Unmarshal(stdout.Bytes(), &parsed)
	}
	return code, parsed, stdout.String(), stderr.String()
}

func writeFakeZip(t *testing.T, path string, content string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	// A macOS zip must hold an .app.
	w, err := zw.Create("Orbit.app/Contents/README.txt")
	if err != nil {
		t.Fatalf("zip entry: %v", err)
	}
	_, _ = w.Write([]byte(content))
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
}

func TestReleasePublishReportsFailedVisibilityUpdate(t *testing.T) {
	backend, workDir := startTestAOTAServer(t)
	var rejected atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/admin/api/products/") && !rejected.Swap(true) {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("AOTA_SERVER", proxy.URL)
	t.Setenv("AOTA_UPLOAD_URL", proxy.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))
	artifact := filepath.Join(workDir, "Orbit-1.0.0-arm64.dmg")
	if err := os.WriteFile(artifact, []byte("installer"), 0o600); err != nil {
		t.Fatal(err)
	}

	publish := []string{"release", "publish", "--product", "orbit", "--create-missing", "--public", artifact, "--json"}
	code, receipt, _, stderr := runCLI(t, "", publish...)
	if code != client.ExitPartial || receipt["ok"] != false || !strings.Contains(stderr, "PRODUCT_PUBLISH_FAILED") {
		t.Fatalf("expected publication failure, got code=%d receipt=%v stderr=%s", code, receipt, stderr)
	}
	data := receipt["data"].(map[string]any)
	item := data["results"].([]any)[0].(map[string]any)
	releaseID, _ := item["release_id"].(string)
	productID := data["product"].(map[string]any)["id"].(string)
	// The server keeps upload receipts: the request keys stay saved until the
	// product is published, so the same command can simply run again.
	if data["product_published"] != false || item["success"] != true || releaseID == "" || !strings.Contains(stderr, "run the same command again") {
		t.Fatalf("missing upload receipt or retry command: %v, %s", data, stderr)
	}

	code, receipt, _, stderr = runCLI(t, "", publish...)
	if code != client.ExitOK {
		t.Fatalf("retry publication: %s", stderr)
	}
	item = receipt["data"].(map[string]any)["results"].([]any)[0].(map[string]any)
	if item["release_id"] != releaseID || item["replayed"] != true {
		t.Fatalf("rerun should report the uploaded release without uploading it again: %v", item)
	}
	detail, err := client.New(proxy.URL, "test-admin-token").GetProduct(context.Background(), productID)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Product.Published || len(detail.Variants) != 1 || len(detail.Variants[0].Releases) != 1 || detail.Variants[0].Releases[0].ID != releaseID {
		t.Fatalf("expected original release published after retry: %+v", detail)
	}
}

// A stopped cache behind a live reverse proxy answers 502: doctor must call it
// unavailable and uploads must go direct without posting to it.
func TestUploadSkipsLANCacheAnsweringBadGateway(t *testing.T) {
	backend, workDir := startTestAOTAServer(t)
	var cachePosts atomic.Int32
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			cachePosts.Add(1)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(cache.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/upload-config" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"storage_type": "local", "lan_cache_origin": cache.URL}})
			return
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("AOTA_SERVER", proxy.URL)
	t.Setenv("AOTA_UPLOAD_URL", "")
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))

	code, env, _, stderr := runCLI(t, "", "doctor", "--json")
	if code != client.ExitOK || env["data"].(map[string]any)["ok"] != true {
		t.Fatalf("doctor: code=%d env=%v stderr=%s", code, env, stderr)
	}
	lanCheck := ""
	for _, c := range env["data"].(map[string]any)["checks"].([]any) {
		if c := c.(map[string]any); c["name"] == "upload.lan_cache" {
			lanCheck, _ = c["message"].(string)
		}
	}
	if !strings.Contains(lanCheck, "unreachable") {
		t.Fatalf("doctor should report the cache unavailable, got %q", lanCheck)
	}

	artifact := filepath.Join(workDir, "Orbit-1.0.0-arm64.dmg")
	if err := os.WriteFile(artifact, []byte("installer"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, env, _, stderr = runCLI(t, "", "release", "upload", artifact, "--product", "orbit", "--create-missing", "--json")
	if code != client.ExitOK || cachePosts.Load() != 0 {
		t.Fatalf("upload: code=%d cache posts=%d stderr=%s", code, cachePosts.Load(), stderr)
	}
	if id, _ := env["data"].(map[string]any)["release"].(map[string]any)["id"].(string); id == "" {
		t.Fatalf("no release id in upload output: %v", env)
	}
}

func TestCLIEndToEndAgentWorkflow(t *testing.T) {
	t.Setenv("AOTA_SERVER", "")
	t.Setenv("AOTA_URL", "")
	t.Setenv("AOTA_TOKEN", "")
	t.Setenv("AOTA_PROFILE", "")

	ts, workDir := startTestAOTAServer(t)
	cfgPath := filepath.Join(workDir, "cli-config.json")

	// 1. Auth login via --token-stdin + verify
	code, env, _, stderr := runCLI(t, "test-admin-token\n",
		"auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-stdin", "--json")
	if code != client.ExitOK {
		t.Fatalf("auth login failed: code=%d stderr=%s", code, stderr)
	}
	data := env["data"].(map[string]any)
	if data["scope"] != "admin" {
		t.Fatalf("expected scope=admin, got %v", data["scope"])
	}

	// 2. Doctor check
	code, env, _, stderr = runCLI(t, "", "doctor", "--config", cfgPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("doctor failed: code=%d stderr=%s", code, stderr)
	}
	if env["data"].(map[string]any)["ok"] != true {
		t.Fatalf("expected doctor ok=true, got %v", env)
	}

	// 3. Create sample multi-platform artifacts
	distDir := filepath.Join(workDir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatalf("mkdir dist: %v", err)
	}
	dmgArm := filepath.Join(distDir, "Orbit-1.5.0-arm64.dmg")
	dmgIntel := filepath.Join(distDir, "Orbit-1.5.0-x64.dmg")
	winExe := filepath.Join(distDir, "Orbit-1.5.0-x64.exe")
	linuxApp := filepath.Join(distDir, "Orbit-1.5.0-x86_64.AppImage")
	macZip := filepath.Join(distDir, "Orbit-portable.zip")
	_ = os.WriteFile(dmgArm, []byte("fake-dmg-arm64-bytes"), 0o644)
	_ = os.WriteFile(dmgIntel, []byte("fake-dmg-intel-bytes"), 0o644)
	_ = os.WriteFile(winExe, []byte("fake-exe-x64-bytes"), 0o644)
	_ = os.WriteFile(linuxApp, []byte("fake-appimage-bytes"), 0o644)
	writeFakeZip(t, macZip, "portable-mac-payload")

	// 4. Dry-run multi-platform publish (should not mutate server)
	code, env, _, stderr = runCLI(t, "",
		"release", "publish",
		"--config", cfgPath,
		"--product", "orbit",
		"--product-name", "Orbit Studio",
		"--version", "1.5.0",
		"--build", "150",
		"--changelog", "Initial multi-platform release",
		"--create-missing",
		"--public",
		"--dry-run",
		"--artifact", "macos:universal:zip="+macZip,
		dmgArm, dmgIntel, winExe, linuxApp,
		"--json",
	)
	if code != client.ExitOK {
		t.Fatalf("dry-run publish failed: code=%d stderr=%s", code, stderr)
	}
	dryData := env["data"].(map[string]any)
	if dryData["dry_run"] != true || dryData["product_action"] != "create" {
		t.Fatalf("unexpected dry-run data: %+v", dryData)
	}

	// Verify product was NOT created by dry-run
	code, _, _, _ = runCLI(t, "", "product", "get", "orbit", "--config", cfgPath, "--json")
	if code != client.ExitNotFound {
		t.Fatalf("expected exit %d (not found) after dry-run, got %d", client.ExitNotFound, code)
	}

	// 5. Real multi-platform publish
	code, env, _, stderr = runCLI(t, "",
		"release", "publish",
		"--config", cfgPath,
		"--product", "orbit",
		"--product-name", "Orbit Studio",
		"--version", "1.5.0",
		"--build", "150",
		"--changelog", "Initial multi-platform release",
		"--create-missing",
		"--public",
		"--artifact", "macos:universal:zip="+macZip,
		dmgArm, dmgIntel, winExe, linuxApp,
		"--json",
	)
	if code != client.ExitOK {
		t.Fatalf("real publish failed: code=%d stderr=%s", code, stderr)
	}
	pubData := env["data"].(map[string]any)
	if pubData["succeeded"] != float64(5) || pubData["failed"] != float64(0) || pubData["product_published"] != true {
		t.Fatalf("unexpected publish summary: %+v", pubData)
	}

	// Verify publish output exposes only install page links (never /d/ direct links),
	// while the internal /d/<release_id> route still downloads bytes normally.
	wantPage := ts.URL + "/products/orbit"
	if pubData["page_url"] != wantPage {
		t.Fatalf("expected page_url=%q, got %v", wantPage, pubData["page_url"])
	}
	results := pubData["results"].([]any)
	firstRes := results[0].(map[string]any)
	if _, hasDL := firstRes["download_url"]; hasDL {
		t.Fatalf("publish result must not include download_url: %+v", firstRes)
	}
	if _, hasIOS := firstRes["ios_install_url"]; hasIOS {
		t.Fatalf("publish result must not include ios_install_url: %+v", firstRes)
	}
	firstRelID := firstRes["release_id"].(string)
	if got := firstRes["release_url"]; got != wantPage+"?r="+firstRelID {
		t.Fatalf("expected release_url=%q, got %v", wantPage+"?r="+firstRelID, got)
	}
	dlURL := ts.URL + "/d/" + firstRelID
	resp, err := http.Get(dlURL)
	if err != nil {
		t.Fatalf("GET %s: %v", dlURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("unexpected download response status=%d len=%d", resp.StatusCode, len(body))
	}

	// 6. Re-running publish reuses existing product & variants (no duplicate variants!)
	manifestPath := filepath.Join(workDir, "release.json")
	manifestJSON := fmt.Sprintf(`{
		"product": "orbit",
		"version": "1.5.1",
		"build": 151,
		"changelog": "Manifest patch release",
		"artifacts": [
			{"file": %q, "platform": "macos", "arch": "arm64", "installer_type": "dmg"}
		]
	}`, dmgArm)
	_ = os.WriteFile(manifestPath, []byte(manifestJSON), 0o644)

	code, env, _, stderr = runCLI(t, "", "release", "publish", "--config", cfgPath, "--manifest", manifestPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("manifest publish failed: code=%d stderr=%s", code, stderr)
	}
	mResults := env["data"].(map[string]any)["results"].([]any)
	if mResults[0].(map[string]any)["variant_created"] != false {
		t.Fatalf("expected existing macOS arm64 variant to be reused, got %+v", mResults[0])
	}

	// 7. Product get by slug + variant ensure idempotency
	code, env, _, stderr = runCLI(t, "", "product", "get", "orbit", "--config", cfgPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("product get failed: code=%d stderr=%s", code, stderr)
	}
	variants := env["data"].(map[string]any)["variants"].([]any)
	if len(variants) != 5 {
		t.Fatalf("expected exactly 5 variants (no duplicates), got %d", len(variants))
	}

	code, env, _, stderr = runCLI(t, "", "variant", "ensure", "orbit", "--platform", "macos", "--arch", "arm64", "--installer-type", "dmg", "--config", cfgPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("variant ensure failed: code=%d stderr=%s", code, stderr)
	}
	if env["data"].(map[string]any)["created"] != false {
		t.Fatalf("expected variant ensure created=false, got %v", env["data"])
	}

	// 8. Settings partial merge
	code, env, _, stderr = runCLI(t, "", "settings", "set", "--organization", "Orbit Labs", "--config", cfgPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("settings set failed: code=%d stderr=%s", code, stderr)
	}
	setData := env["data"].(map[string]any)
	if setData["organization"] != "Orbit Labs" || setData["primary_domain"] != ts.URL {
		t.Fatalf("expected merged settings, got %+v", setData)
	}

	// 9. Delete safety check: without --yes must exit 2
	code, _, _, _ = runCLI(t, "", "product", "delete", "orbit", "--config", cfgPath, "--json")
	if code != client.ExitUsage {
		t.Fatalf("expected exit %d without --yes, got %d", client.ExitUsage, code)
	}
	code, _, _, stderr = runCLI(t, "", "product", "delete", "orbit", "--yes", "--config", cfgPath, "--json")
	if code != client.ExitOK {
		t.Fatalf("product delete --yes failed: code=%d stderr=%s", code, stderr)
	}

	// 10. Skill print & install + schema
	code, _, stdout, stderr := runCLI(t, "", "skill", "print")
	if code != client.ExitOK || !strings.Contains(stdout, "name: aota") {
		t.Fatalf("skill print failed: code=%d stderr=%s", code, stderr)
	}

	skillDir := filepath.Join(workDir, "installed-skill")
	code, _, _, stderr = runCLI(t, "", "skill", "install", "--dir", skillDir, "--json")
	if code != client.ExitOK {
		t.Fatalf("skill install failed: code=%d stderr=%s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md installed: %v", err)
	}
	// Reinstall without --force should fail with exit 2
	code, _, _, _ = runCLI(t, "", "skill", "install", "--dir", skillDir, "--json")
	if code != client.ExitUsage {
		t.Fatalf("expected exit %d on duplicate skill install without --force, got %d", client.ExitUsage, code)
	}

	// Schema outputs valid JSON envelope
	code, env, _, stderr = runCLI(t, "", "schema")
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("schema failed: code=%d stderr=%s", code, stderr)
	}

	// 11. Auth failure returns ExitAuth (3)
	code, _, _, _ = runCLI(t, "", "product", "list", "--server", ts.URL, "--token", "wrong-token", "--json")
	if code != client.ExitAuth {
		t.Fatalf("expected exit %d for invalid token, got %d", client.ExitAuth, code)
	}
}

func TestReleaseUpdateCLI(t *testing.T) {
	backend, workDir := startTestAOTAServer(t)
	t.Setenv("AOTA_SERVER", backend.URL)
	t.Setenv("AOTA_UPLOAD_URL", backend.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))
	artifact := filepath.Join(workDir, "Orbit-1.0.0-arm64.dmg")
	if err := os.WriteFile(artifact, []byte("installer"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, env, _, stderr := runCLI(t, "", "release", "upload", artifact, "--product", "orbit", "--create-missing",
		"--channel", "beta", "--min-os", "13", "--changelog", "first", "--json")
	if code != client.ExitOK {
		t.Fatalf("upload: %d %s", code, stderr)
	}
	releaseID, _ := env["data"].(map[string]any)["release"].(map[string]any)["id"].(string)
	if releaseID == "" {
		t.Fatalf("no release id in upload output: %v", env)
	}

	notes := filepath.Join(workDir, "notes.md")
	if err := os.WriteFile(notes, []byte("from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no fields":          {"release", "update", releaseID},
		"both changelog":     {"release", "update", releaseID, "--changelog", "a", "--changelog-file", notes},
		"no id":              {"release", "update", "--channel", "x"},
		"missing notes file": {"release", "update", releaseID, "--changelog-file", filepath.Join(workDir, "nope.md")},
	} {
		if code, _, _, _ := runCLI(t, "", args...); code != client.ExitUsage {
			t.Errorf("%s: exit %d, want %d", name, code, client.ExitUsage)
		}
	}

	release := func(args ...string) map[string]any {
		t.Helper()
		code, env, _, stderr := runCLI(t, "", append([]string{"release", "update", releaseID, "--json"}, args...)...)
		if code != client.ExitOK {
			t.Fatalf("update %v: %d %s", args, code, stderr)
		}
		return env["data"].(map[string]any)["release"].(map[string]any)
	}
	if rel := release("--changelog-file", notes); rel["changelog"] != "from file" || rel["channel"] != "beta" || rel["min_os"] != "13" {
		t.Errorf("after changelog-file update: %v", rel)
	}
	if rel := release("--channel", ""); rel["channel"] != nil || rel["min_os"] != "13" || rel["changelog"] != "from file" {
		t.Errorf("after clearing channel: %v", rel)
	}
	if rel := release("--sparkle-ed-signature", strings.Repeat("A", 86)); rel["sparkle_ed_signature"] == nil {
		t.Errorf("after setting Sparkle signature: %v", rel)
	}

	if code, _, _, _ := runCLI(t, "", "release", "update", "rel_missing", "--channel", "x"); code != client.ExitNotFound {
		t.Errorf("missing release: exit %d, want %d", code, client.ExitNotFound)
	}
	t.Setenv("AOTA_TOKEN", "test-unknown-token")
	if code, _, _, _ := runCLI(t, "", "release", "update", releaseID, "--channel", "x"); code != client.ExitAuth {
		t.Errorf("unknown token: exit %d, want %d", code, client.ExitAuth)
	}

	code, env, _, _ = runCLI(t, "", "schema")
	if code != client.ExitOK {
		t.Fatal("schema failed")
	}
	found := false
	for _, c := range env["data"].(map[string]any)["commands"].([]any) {
		if m := c.(map[string]any); m["path"] == "release update <release-id>" {
			found = true
			for _, f := range []string{"--changelog", "--changelog-file", "--channel", "--min-os", "--sparkle-ed-signature"} {
				if !strings.Contains(fmt.Sprint(m["flags"]), f) {
					t.Errorf("schema missing flag %s", f)
				}
			}
		}
	}
	if !found {
		t.Error("schema missing release update")
	}
}

func TestReleaseUploadSparkleEdSignatureAndIdentity(t *testing.T) {
	backend, workDir := startTestAOTAServer(t)
	t.Setenv("AOTA_SERVER", backend.URL)
	t.Setenv("AOTA_UPLOAD_URL", backend.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))

	artifact := filepath.Join(workDir, "SparkleApp-1.2.0-arm64.dmg")
	if err := os.WriteFile(artifact, []byte("dmg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	sig := strings.Repeat("A", 86) + "=="
	code, env, _, stderr := runCLI(t, "", "release", "upload", artifact,
		"--product", "sparkle-app", "--create-missing",
		"--version", "1.2.0", "--build", "120",
		"--sparkle-ed-signature", sig, "--json")
	if code != client.ExitOK {
		t.Fatalf("release upload with sparkle sig: exit %d stderr=%s", code, stderr)
	}
	rel := env["data"].(map[string]any)["release"].(map[string]any)
	if got, _ := rel["sparkle_ed_signature"].(string); got != sig {
		t.Fatalf("uploaded release sparkle_ed_signature = %q, want %q", got, sig)
	}

	keys := &uploadKeys{server: backend.URL}
	r1 := client.UploadRequest{VariantID: "var_1", FilePath: artifact, Version: "1.2.0", Build: 120, SparkleEdSignature: sig}
	r2 := r1
	r2.SparkleEdSignature = strings.Repeat("B", 86) + "=="
	if keys.uploadIdentity(&r1, "deadbeef") == keys.uploadIdentity(&r2, "deadbeef") {
		t.Fatal("uploadIdentity must differ when SparkleEdSignature changes")
	}
}

func TestSkillInstallAutoDetectsExistingAgentHomes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}

	code, env, _, stderr := runCLI(t, "", "skill", "install", "--target", "auto", "--json")
	if code != client.ExitOK {
		t.Fatalf("skill install --target auto failed: code=%d stderr=%s", code, stderr)
	}
	for _, sub := range []string{".agents", ".claude", ".codex"} {
		if _, err := os.Stat(filepath.Join(home, sub, "skills", "aota", "SKILL.md")); err != nil {
			t.Fatalf("expected SKILL.md installed under %s: %v", sub, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor", "skills", "aota", "SKILL.md")); err == nil {
		t.Fatalf("did not expect .cursor skill dir to be created when ~/.cursor does not exist")
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "magpie", "library", "skills", "aota", "SKILL.md")); err == nil {
		t.Fatalf("did not expect magpie skill dir to be created when ~/.config/magpie does not exist")
	}
	dirs := env["data"].(map[string]any)["installed_dirs"].([]any)
	if len(dirs) != 3 {
		t.Fatalf("installed_dirs = %v, want 3 entries", dirs)
	}

	// Creating ~/.config/magpie causes --target auto to pick up ~/.config/magpie/library/skills/aota.
	if err := os.MkdirAll(filepath.Join(home, ".config", "magpie"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Re-running without --force fails with ExitUsage, with --force succeeds.
	if code, _, _, _ := runCLI(t, "", "skill", "install", "--target", "auto", "--json"); code != client.ExitUsage {
		t.Fatalf("duplicate auto install without --force: exit %d, want %d", code, client.ExitUsage)
	}
	code, env, _, stderr = runCLI(t, "", "skill", "install", "--target", "auto", "--force", "--json")
	if code != client.ExitOK {
		t.Fatalf("auto install with --force failed: code=%d stderr=%s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "magpie", "library", "skills", "aota", "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md installed under ~/.config/magpie/library/skills/aota: %v", err)
	}
	dirs = env["data"].(map[string]any)["installed_dirs"].([]any)
	if len(dirs) != 4 {
		t.Fatalf("installed_dirs after adding ~/.config/magpie = %v, want 4 entries", dirs)
	}
}

func TestSkillInstallMagpieAndAllTargets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	code, env, _, stderr := runCLI(t, "", "skill", "install", "--target", "magpie", "--json")
	if code != client.ExitOK {
		t.Fatalf("skill install --target magpie failed: code=%d stderr=%s", code, stderr)
	}
	magpieSkill := filepath.Join(home, ".config", "magpie", "library", "skills", "aota", "SKILL.md")
	if _, err := os.Stat(magpieSkill); err != nil {
		t.Fatalf("expected SKILL.md at %s: %v", magpieSkill, err)
	}
	dirs := env["data"].(map[string]any)["installed_dirs"].([]any)
	if len(dirs) != 1 || dirs[0] != filepath.Join(home, ".config", "magpie", "library", "skills", "aota") {
		t.Fatalf("installed_dirs = %v, want single magpie path", dirs)
	}

	code, env, _, stderr = runCLI(t, "", "skill", "install", "--target", "all", "--force", "--json")
	if code != client.ExitOK {
		t.Fatalf("skill install --target all failed: code=%d stderr=%s", code, stderr)
	}
	dirs = env["data"].(map[string]any)["installed_dirs"].([]any)
	if len(dirs) != 5 {
		t.Fatalf("installed_dirs for --target all = %v, want 5 entries", dirs)
	}
	for _, p := range []string{
		filepath.Join(home, ".agents", "skills", "aota", "SKILL.md"),
		filepath.Join(home, ".claude", "skills", "aota", "SKILL.md"),
		filepath.Join(home, ".codex", "skills", "aota", "SKILL.md"),
		filepath.Join(home, ".cursor", "skills", "aota", "SKILL.md"),
		magpieSkill,
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected SKILL.md at %s: %v", p, err)
		}
	}
}

func TestAuthLoginTokenFileAndDoctorDiagnostics(t *testing.T) {
	t.Setenv("AOTA_SERVER", "")
	t.Setenv("AOTA_URL", "")
	t.Setenv("AOTA_TOKEN", "")
	t.Setenv("AOTA_ADMIN_TOKEN", "")
	t.Setenv("AOTA_PROFILE", "")

	ts, workDir := startTestAOTAServer(t)
	cfgPath := filepath.Join(workDir, "cli-config.json")

	// 1. Login with --token-file trims trailing whitespace and authenticates cleanly.
	tokFile := filepath.Join(workDir, "secret-token")
	if err := os.WriteFile(tokFile, []byte("test-admin-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, env, _, stderr := runCLI(t, "", "auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-file", tokFile, "--json")
	if code != client.ExitOK {
		t.Fatalf("auth login --token-file failed: code=%d stderr=%s", code, stderr)
	}
	if env["data"].(map[string]any)["scope"] != "admin" {
		t.Fatalf("expected scope=admin, got %v", env["data"])
	}

	// 2. Empty --token-file and empty --token-stdin report clear MISSING_TOKEN errors.
	emptyFile := filepath.Join(workDir, "empty-token")
	if err := os.WriteFile(emptyFile, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, _, stderr = runCLI(t, "", "auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-file", emptyFile, "--json")
	if code != client.ExitUsage || !strings.Contains(stderr, "is empty") {
		t.Fatalf("expected empty token file error, got code=%d stderr=%s", code, stderr)
	}
	code, _, _, stderr = runCLI(t, " \n", "auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-stdin", "--json")
	if code != client.ExitUsage || !strings.Contains(stderr, "stdin token is empty") {
		t.Fatalf("expected empty stdin token error, got code=%d stderr=%s", code, stderr)
	}
	code, _, _, stderr = runCLI(t, "test-admin-token", "auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-stdin", "--token-file", tokFile, "--json")
	if code != client.ExitUsage || !strings.Contains(stderr, "use only one of --token-stdin or --token-file") {
		t.Fatalf("expected mutually exclusive flag error, got code=%d stderr=%s", code, stderr)
	}

	// 3. Doctor detects hand-edited top-level config.json fields and AOTA_ADMIN_TOKEN without leaking secret values.
	flatCfg := filepath.Join(workDir, "flat-config.json")
	const leakedToken = "super-secret-do-not-print"
	const envAdminSecret = "env-admin-secret-do-not-print"
	if err := os.WriteFile(flatCfg, []byte(`{"server":"https://ota.example.com","token":"`+leakedToken+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AOTA_ADMIN_TOKEN", envAdminSecret)
	code, env, stdout, stderr := runCLI(t, "", "doctor", "--config", flatCfg, "--json")
	if code == client.ExitOK {
		t.Fatalf("expected doctor failure for flat config, got stdout=%s", stdout)
	}
	if strings.Contains(stdout, leakedToken) || strings.Contains(stderr, leakedToken) ||
		strings.Contains(stdout, envAdminSecret) || strings.Contains(stderr, envAdminSecret) {
		t.Fatalf("doctor output leaked secret value: stdout=%s stderr=%s", stdout, stderr)
	}
	checks := env["data"].(map[string]any)["checks"].([]any)
	var srvMsg, tokMsg string
	for _, item := range checks {
		m := item.(map[string]any)
		switch m["name"] {
		case "config.server":
			srvMsg = m["message"].(string)
		case "config.token":
			tokMsg = m["message"].(string)
		}
	}
	if !strings.Contains(srvMsg, "found top-level server/url") || !strings.Contains(srvMsg, "aota auth login") {
		t.Fatalf("expected top-level server hint, got %q", srvMsg)
	}
	for _, want := range []string{"AOTA_TOKEN", "any non-empty admin or personal token", `found top-level "token"`, "AOTA_ADMIN_TOKEN is set in env"} {
		if !strings.Contains(tokMsg, want) {
			t.Fatalf("expected token doctor message to contain %q, got %q", want, tokMsg)
		}
	}
}

func TestDeviceRenameCLI(t *testing.T) {
	backend, workDir, db := startTestAOTAServerDB(t)
	t.Setenv("AOTA_SERVER", backend.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))

	dev := store.IOSDevice{
		ID:              "dev_cli_ren1",
		UDID:            "00008140-0011223344556677",
		DeviceName:      "原始名称iPhone",
		Model:           "iPhone16,1",
		OSVersion:       "18.2",
		AppleRegistered: true,
		AppleDeviceID:   "APPLE_CLI_1",
	}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.Event{Type: "apple.register_ok", DeviceID: dev.ID, Status: "ok"}).Error; err != nil {
		t.Fatal(err)
	}

	// Invalid arguments -> ExitUsage (2)
	for name, args := range map[string][]string{
		"no args":         {"device", "rename"},
		"missing name":    {"device", "rename", dev.ID},
		"empty pos name":  {"device", "rename", dev.ID, "   "},
		"empty flag name": {"device", "rename", dev.ID, "--name", "   "},
		"both pos & flag": {"device", "rename", dev.ID, "PosName", "--name", "FlagName"},
		"too many pos":    {"device", "rename", dev.ID, "A", "B"},
	} {
		if code, _, _, _ := runCLI(t, "", args...); code != client.ExitUsage {
			t.Errorf("%s: exit %d, want %d", name, code, client.ExitUsage)
		}
	}

	// Positional rename (human output shows device name + Apple Developer Portal note)
	code, _, stdout, stderr := runCLI(t, "", "device", "rename", dev.ID, "测试成员的 iPhone")
	if code != client.ExitOK {
		t.Fatalf("positional rename failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Renamed device "+dev.ID+" -> 测试成员的 iPhone") || !strings.Contains(stdout, "Apple Developer Portal") {
		t.Fatalf("unexpected human output: %q", stdout)
	}

	// Flag --name with --json
	code, env, _, stderr := runCLI(t, "", "device", "rename", dev.ID, "--name", "QA Lead iPhone", "--json")
	if code != client.ExitOK {
		t.Fatalf("--name rename failed: code=%d stderr=%s", code, stderr)
	}
	data := env["data"].(map[string]any)
	if data["id"] != dev.ID || data["udid"] != dev.UDID || data["device_name"] != "QA Lead iPhone" || data["apple_portal_synced"] != false {
		t.Fatalf("unexpected --json rename output: %+v", data)
	}

	// Subcommand alias `update`
	code, env, _, stderr = runCLI(t, "", "device", "update", dev.ID, "测试成员的 iPhone", "--json")
	if code != client.ExitOK || env["data"].(map[string]any)["device_name"] != "测试成员的 iPhone" {
		t.Fatalf("device update alias failed: code=%d env=%+v stderr=%s", code, env, stderr)
	}

	// Subsequent `device list` and `event list` display the updated name.
	code, env, _, stderr = runCLI(t, "", "device", "list", "--json")
	if code != client.ExitOK {
		t.Fatalf("device list failed: code=%d stderr=%s", code, stderr)
	}
	items := env["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["device_name"] != "测试成员的 iPhone" {
		t.Fatalf("device list did not show updated name: %+v", items)
	}
	code, _, evStdout, stderr := runCLI(t, "", "event", "list", "--device", dev.ID)
	if code != client.ExitOK || !strings.Contains(evStdout, "测试成员的 iPhone") {
		t.Fatalf("event list did not show updated device_name: code=%d stdout=%q stderr=%s", code, evStdout, stderr)
	}

	// Missing device -> ExitNotFound (4)
	if code, _, _, _ := runCLI(t, "", "device", "rename", "dev_missing", "Ghost"); code != client.ExitNotFound {
		t.Errorf("missing device: exit %d, want %d", code, client.ExitNotFound)
	}

	// Bad token -> ExitAuth (3)
	t.Setenv("AOTA_TOKEN", "wrong-token")
	if code, _, _, _ := runCLI(t, "", "device", "rename", dev.ID, "Nope"); code != client.ExitAuth {
		t.Errorf("bad token: exit %d, want %d", code, client.ExitAuth)
	}

	// Schema includes device rename with --name flag.
	code, env, _, _ = runCLI(t, "", "schema")
	if code != client.ExitOK {
		t.Fatal("schema failed")
	}
	found := false
	for _, c := range env["data"].(map[string]any)["commands"].([]any) {
		if m := c.(map[string]any); m["path"] == "device rename <device-id> <new-name>" {
			found = true
			if !strings.Contains(fmt.Sprint(m["flags"]), "--name") {
				t.Errorf("schema device rename missing --name flag: %+v", m)
			}
		}
	}
	if !found {
		t.Error("schema missing device rename command")
	}
}

func TestCLIProductInspectSparkleFeedVisibility(t *testing.T) {
	ts, workDir, db := startTestAOTAServerDB(t)
	t.Setenv("AOTA_SERVER", ts.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))

	sig := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
	products := []store.Product{
		{ID: "prd_avail", Slug: "mac-avail", Name: "Mac Avail", Published: true, AccessMode: "public"},
		{ID: "prd_pw", Slug: "mac-pw", Name: "Mac Protected", Published: true, AccessMode: "password", PasswordHash: "pbkdf2-sha256$600000$s$h"},
		{ID: "prd_link", Slug: "mac-link", Name: "Mac Link", Published: true, AccessMode: "link"},
		{ID: "prd_unpub", Slug: "mac-unpub", Name: "Mac Draft", Published: false, AccessMode: "public"},
		{ID: "prd_nomac", Slug: "ios-only", Name: "iOS Only", Published: true, AccessMode: "public"},
	}
	for i := range products {
		wantPublished := products[i].Published
		if err := db.Create(&products[i]).Error; err != nil {
			t.Fatal(err)
		}
		if !wantPublished {
			if err := db.Model(&products[i]).Update("published", false).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	variants := []store.Variant{
		{ID: "var_avail", ProductID: "prd_avail", Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true},
		{ID: "var_pw", ProductID: "prd_pw", Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true},
		{ID: "var_link", ProductID: "prd_link", Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true},
		{ID: "var_unpub", ProductID: "prd_unpub", Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true},
		{ID: "var_nomac", ProductID: "prd_nomac", Platform: "ios", Arch: "arm64", InstallerType: "ipa", Published: true},
	}
	for i := range variants {
		if err := db.Create(&variants[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&store.Release{
		ID:                 "rel_pw_mac",
		VariantID:          "var_pw",
		Version:            "2.1.0",
		Build:              210,
		SparkleEdSignature: sig,
	}).Error; err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		slug       string
		accessMode string
		available  bool
		status     string
		wantURL    string
	}{
		{"mac-avail", "public", true, "available", ts.URL + "/sparkle/mac-avail/appcast.xml"},
		{"mac-pw", "password", false, "access_restricted", ""},
		{"mac-link", "link", false, "access_restricted", ""},
		{"mac-unpub", "public", false, "unpublished", ""},
		{"ios-only", "public", false, "no_macos_variant", ""},
	}

	for _, tc := range cases {
		// 1. JSON via `aota product inspect <slug> --json`
		code, env, stdout, stderr := runCLI(t, "", "product", "inspect", tc.slug, "--json")
		if code != client.ExitOK || env["ok"] != true {
			t.Fatalf("product inspect %s --json failed: code=%d stderr=%s", tc.slug, code, stderr)
		}
		for _, forbidden := range []string{"/d/", "download_url", "ios_install_url"} {
			if strings.Contains(stdout, forbidden) {
				t.Errorf("%s JSON must not contain %q:\n%s", tc.slug, forbidden, stdout)
			}
		}
		data := env["data"].(map[string]any)
		prod := data["product"].(map[string]any)
		if prod["access_mode"] != tc.accessMode {
			t.Errorf("%s JSON access_mode=%v, want %q", tc.slug, prod["access_mode"], tc.accessMode)
		}
		sf := data["sparkle_feed"].(map[string]any)
		if sf["public_available"] != tc.available || sf["status"] != tc.status {
			t.Errorf("%s JSON sparkle_feed=%v, want available=%v status=%q", tc.slug, sf, tc.available, tc.status)
		}
		if tc.wantURL != "" {
			if sf["feed_url"] != tc.wantURL {
				t.Errorf("%s JSON feed_url=%v, want %q", tc.slug, sf["feed_url"], tc.wantURL)
			}
		} else if _, hasURL := sf["feed_url"]; hasURL {
			t.Errorf("%s JSON expected no feed_url, got %v", tc.slug, sf["feed_url"])
		}

		// 2. Human-readable text via `aota product inspect <slug>`
		code, _, stdout, stderr = runCLI(t, "", "product", "inspect", tc.slug)
		if code != client.ExitOK {
			t.Fatalf("product inspect %s text failed: code=%d stderr=%s", tc.slug, code, stderr)
		}
		if !strings.Contains(stdout, "Access:    "+tc.accessMode) {
			t.Errorf("%s text missing Access line:\n%s", tc.slug, stdout)
		}
		if tc.available {
			if !strings.Contains(stdout, "Sparkle:   available ("+tc.wantURL+")") {
				t.Errorf("%s text missing available Sparkle URL:\n%s", tc.slug, stdout)
			}
		} else {
			if !strings.Contains(stdout, "Sparkle:   "+tc.status) {
				t.Errorf("%s text missing Sparkle status %q:\n%s", tc.slug, tc.status, stdout)
			}
			if tc.status == "access_restricted" && !strings.Contains(stdout, "aota product inspect --json") {
				t.Errorf("%s text missing authenticated CLI guidance:\n%s", tc.slug, stdout)
			}
		}
	}

	// 3. `aota release list mac-pw --platform macos --json` surfaces access_mode, sparkle_feed, sparkle_ed_signature, and install-page release_url
	code, env, stdout, stderr := runCLI(t, "", "release", "list", "mac-pw", "--platform", "macos", "--json")
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("release list mac-pw failed: code=%d stderr=%s", code, stderr)
	}
	for _, forbidden := range []string{"/d/", "download_url", "ios_install_url"} {
		if strings.Contains(stdout, forbidden) {
			t.Fatalf("release list JSON must not contain %q:\n%s", forbidden, stdout)
		}
	}
	relData := env["data"].(map[string]any)
	if relData["product"].(map[string]any)["access_mode"] != "password" {
		t.Fatalf("release list product access_mode=%v, want password", relData["product"])
	}
	if relData["sparkle_feed"].(map[string]any)["status"] != "access_restricted" {
		t.Fatalf("release list sparkle_feed=%v, want access_restricted", relData["sparkle_feed"])
	}
	items := relData["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["sparkle_ed_signature"] != sig || items[0].(map[string]any)["release_url"] != ts.URL+"/products/mac-pw?r=rel_pw_mac" {
		t.Fatalf("release list unexpected item: %v", items)
	}

	// 4. Confirm public appcast returns 404 for password and link products
	for _, slug := range []string{"mac-pw", "mac-link", "mac-unpub"} {
		resp, err := http.Get(ts.URL + "/sparkle/" + slug + "/appcast.xml?arch=arm64&limit=100")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /sparkle/%s/appcast.xml got %d, want 404", slug, resp.StatusCode)
		}
	}

	// 5. Fallback when an older server omits sparkle_feed in GET /admin/api/products/:id
	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"data": map[string]any{
				"product": map[string]any{
					"id":          "prd_legacy",
					"slug":        "legacy-mac",
					"name":        "Legacy Mac",
					"published":   true,
					"access_mode": "password",
				},
				"variants": []map[string]any{
					{"id": "var_legacy_mac", "platform": "macos", "arch": "arm64", "published": true},
				},
			},
		})
	}))
	t.Cleanup(legacySrv.Close)
	code, env, _, stderr = runCLI(t, "", "product", "inspect", "legacy-mac", "--server", legacySrv.URL, "--token", "tok", "--json")
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("legacy fallback inspect failed: code=%d stderr=%s", code, stderr)
	}
	legacyFeed := env["data"].(map[string]any)["sparkle_feed"].(map[string]any)
	if legacyFeed["status"] != "access_restricted" || legacyFeed["public_available"] != false {
		t.Fatalf("unexpected legacy fallback sparkle_feed: %v", legacyFeed)
	}
}

func TestCLIInstallPageOnlyLinksRegression(t *testing.T) {
	ts, workDir := startTestAOTAServer(t)
	cfgPath := filepath.Join(workDir, "cli-config.json")
	t.Setenv("AOTA_SERVER", ts.URL)
	t.Setenv("AOTA_UPLOAD_URL", ts.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", cfgPath)

	assertNoDirectLinks := func(label, out string) {
		t.Helper()
		for _, forbidden := range []string{"/d/", "download_url", "ios_install_url", "ios_manifest", "manifest.plist", "itms-services://", "Download URL:", "iOS Install:"} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("%s must not contain %q, got:\n%s", label, forbidden, out)
			}
		}
	}

	distDir := filepath.Join(workDir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dmgPath := filepath.Join(distDir, "Orbit-2.0.0-arm64.dmg")
	if err := os.WriteFile(dmgPath, []byte("dmg-install-page-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	ipaColor := color.RGBA{R: 12, G: 120, B: 240, A: 255}
	ipaPath := filepath.Join(distDir, "Orbit-2.0.0.ipa")
	makeCLITestIPA(t, ipaPath, "2.0.0", "200", makeCLITestPNG(t, 64, 64, ipaColor))

	wantPage := ts.URL + "/products/orbit-cli"

	// 1. release publish (--json) with macOS + iOS artifacts
	code, env, stdout, stderr := runCLI(t, "",
		"release", "publish", "--product", "orbit-cli", "--product-name", "Orbit CLI",
		"--version", "2.0.0", "--build", "200", "--create-missing", "--public",
		dmgPath, ipaPath, "--json",
	)
	if code != client.ExitOK {
		t.Fatalf("release publish --json failed: code=%d stderr=%s", code, stderr)
	}
	assertNoDirectLinks("release publish --json", stdout)
	pubData := env["data"].(map[string]any)
	if pubData["page_url"] != wantPage {
		t.Fatalf("release publish page_url=%v, want %q", pubData["page_url"], wantPage)
	}
	pubResults := pubData["results"].([]any)
	if len(pubResults) != 2 {
		t.Fatalf("expected 2 publish results, got %d", len(pubResults))
	}
	var macRelID, iosRelID, iosVarID string
	for _, raw := range pubResults {
		it := raw.(map[string]any)
		rid := it["release_id"].(string)
		if got := it["release_url"]; got != wantPage+"?r="+rid {
			t.Fatalf("publish item release_url=%v, want %q", got, wantPage+"?r="+rid)
		}
		if it["platform"] == "macos" {
			macRelID = rid
		} else if it["platform"] == "ios" {
			iosRelID = rid
			iosVarID = it["variant_id"].(string)
		}
	}
	if macRelID == "" || iosRelID == "" || iosVarID == "" {
		t.Fatalf("missing published release IDs: %+v", pubResults)
	}

	// 2. release publish (text)
	dmgPath2 := filepath.Join(distDir, "Orbit-2.0.1-arm64.dmg")
	if err := os.WriteFile(dmgPath2, []byte("dmg-install-page-test-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stdout, stderr = runCLI(t, "",
		"release", "publish", "--product", "orbit-cli", "--version", "2.0.1", "--build", "201", dmgPath2,
	)
	if code != client.ExitOK {
		t.Fatalf("release publish text failed: code=%d stderr=%s", code, stderr)
	}
	assertNoDirectLinks("release publish text", stdout)
	if !strings.Contains(stdout, wantPage) || !strings.Contains(stdout, wantPage+"?r=rel_") {
		t.Fatalf("release publish text missing install page URLs:\n%s", stdout)
	}

	// 3. release upload (--json and text) for iOS IPA
	ipaPath2 := filepath.Join(distDir, "Orbit-2.0.2.ipa")
	makeCLITestIPA(t, ipaPath2, "2.0.2", "202", makeCLITestPNG(t, 64, 64, ipaColor))
	code, env, stdout, stderr = runCLI(t, "",
		"release", "upload", ipaPath2, "--variant", iosVarID, "--version", "2.0.2", "--build", "202", "--json",
	)
	if code != client.ExitOK {
		t.Fatalf("release upload --json failed: code=%d stderr=%s", code, stderr)
	}
	assertNoDirectLinks("release upload --json", stdout)
	upData := env["data"].(map[string]any)
	upRelID := upData["release"].(map[string]any)["id"].(string)
	wantUpRel := wantPage + "?r=" + upRelID
	upURLs := upData["urls"].(map[string]any)
	if upURLs["page"] != wantPage || upURLs["release_page"] != wantUpRel || upData["page_url"] != wantPage || upData["release_url"] != wantUpRel {
		t.Fatalf("unexpected release upload URLs: %+v", upData)
	}

	ipaPath3 := filepath.Join(distDir, "Orbit-2.0.3.ipa")
	makeCLITestIPA(t, ipaPath3, "2.0.3", "203", makeCLITestPNG(t, 64, 64, ipaColor))
	code, _, stdout, stderr = runCLI(t, "",
		"release", "upload", ipaPath3, "--variant", iosVarID, "--version", "2.0.3", "--build", "203",
	)
	if code != client.ExitOK {
		t.Fatalf("release upload text failed: code=%d stderr=%s", code, stderr)
	}
	assertNoDirectLinks("release upload text", stdout)
	if !strings.Contains(stdout, "Page URL:     "+wantPage) || !strings.Contains(stdout, "Release URL:  "+wantPage+"?r=rel_") {
		t.Fatalf("release upload text missing install page URLs:\n%s", stdout)
	}

	// 4. product list, product get / inspect (--json and text)
	for _, cmd := range [][]string{
		{"product", "list", "--json"},
		{"product", "list"},
		{"product", "get", "orbit-cli", "--json"},
		{"product", "get", "orbit-cli"},
		{"product", "inspect", "orbit-cli", "--json"},
		{"product", "inspect", "orbit-cli"},
	} {
		code, _, stdout, stderr = runCLI(t, "", cmd...)
		if code != client.ExitOK {
			t.Fatalf("%v failed: code=%d stderr=%s", cmd, code, stderr)
		}
		assertNoDirectLinks(strings.Join(cmd, " "), stdout)
		if !strings.Contains(stdout, wantPage) {
			t.Fatalf("%v missing page URL %q:\n%s", cmd, wantPage, stdout)
		}
		if cmd[1] != "list" && !strings.Contains(stdout, wantPage+"?r=") {
			t.Fatalf("%v missing release page URL %q:\n%s", cmd, wantPage+"?r=", stdout)
		}
	}

	// 5. release list (--json and text)
	for _, cmd := range [][]string{
		{"release", "list", "orbit-cli", "--json"},
		{"release", "list", "orbit-cli"},
	} {
		code, _, stdout, stderr = runCLI(t, "", cmd...)
		if code != client.ExitOK {
			t.Fatalf("%v failed: code=%d stderr=%s", cmd, code, stderr)
		}
		assertNoDirectLinks(strings.Join(cmd, " "), stdout)
		if !strings.Contains(stdout, wantPage) || !strings.Contains(stdout, wantPage+"?r="+macRelID) || !strings.Contains(stdout, wantPage+"?r="+iosRelID) {
			t.Fatalf("%v missing install page URLs:\n%s", cmd, stdout)
		}
	}

	// 6. variant stats (--json and text)
	for _, cmd := range [][]string{
		{"variant", "stats", iosVarID, "--json"},
		{"variant", "stats", iosVarID},
	} {
		code, _, stdout, stderr = runCLI(t, "", cmd...)
		if code != client.ExitOK {
			t.Fatalf("%v failed: code=%d stderr=%s", cmd, code, stderr)
		}
		assertNoDirectLinks(strings.Join(cmd, " "), stdout)
		if !strings.Contains(stdout, wantPage) || !strings.Contains(stdout, wantPage+"?r="+iosRelID) {
			t.Fatalf("%v missing install page URLs:\n%s", cmd, stdout)
		}
	}

	// 7. release update (--json and text)
	for _, cmd := range [][]string{
		{"release", "update", iosRelID, "--changelog", "json notes", "--json"},
		{"release", "update", iosRelID, "--changelog", "text notes"},
	} {
		code, _, stdout, stderr = runCLI(t, "", cmd...)
		if code != client.ExitOK {
			t.Fatalf("%v failed: code=%d stderr=%s", cmd, code, stderr)
		}
		assertNoDirectLinks(strings.Join(cmd, " "), stdout)
		if !strings.Contains(stdout, wantPage) || !strings.Contains(stdout, wantPage+"?r="+iosRelID) {
			t.Fatalf("%v missing install page URLs:\n%s", cmd, stdout)
		}
	}

	// 8. release resign (queued and --wait, --json and text) against mock server
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/products/orbit-cli":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"product": map[string]any{"id": "prd_mock", "slug": "orbit-cli", "name": "Orbit CLI"},
					"variants": []map[string]any{{
						"id": "var_mock", "product_id": "prd_mock", "platform": "ios",
						"releases": []map[string]any{{"id": "rel_mock", "variant_id": "var_mock", "version": "2.0.0", "build": 200, "sha256": strings.Repeat("a", 64)}},
					}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/releases/rel_mock/resign":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"release_id": "rel_mock", "variant_id": "var_mock", "product_id": "prd_mock",
					"version": "2.0.0", "build": 200, "status": "queued", "via": "server", "sha256": strings.Repeat("a", 64),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/products/prd_mock":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"product": map[string]any{"id": "prd_mock", "slug": "orbit-cli"},
					"variants": []map[string]any{{
						"id": "var_mock", "product_id": "prd_mock", "platform": "ios",
						"releases": []map[string]any{{"id": "rel_mock", "version": "2.0.0", "build": 200, "sha256": strings.Repeat("b", 64)}},
					}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()

	mockPage := mock.URL + "/products/orbit-cli"
	mockRel := mockPage + "?r=rel_mock"
	for _, cmd := range [][]string{
		{"release", "resign", "--product", "orbit-cli", "--server", mock.URL, "--token", "tok", "--json"},
		{"release", "resign", "--product", "orbit-cli", "--server", mock.URL, "--token", "tok"},
		{"release", "resign", "--product", "orbit-cli", "--wait", "--timeout", "10s", "--server", mock.URL, "--token", "tok", "--json"},
		{"release", "resign", "--product", "orbit-cli", "--wait", "--timeout", "10s", "--server", mock.URL, "--token", "tok"},
	} {
		code, _, stdout, stderr = runCLI(t, "", cmd...)
		if code != client.ExitOK {
			t.Fatalf("%v failed: code=%d stderr=%s", cmd, code, stderr)
		}
		assertNoDirectLinks(strings.Join(cmd, " "), stdout)
		if !strings.Contains(stdout, mockPage) || !strings.Contains(stdout, mockRel) {
			t.Fatalf("%v missing install page URLs:\n%s", cmd, stdout)
		}
	}

	// 9. Verify the internal /d/<release_id> route still serves the uploaded file normally.
	resp, err := http.Get(ts.URL + "/d/" + macRelID)
	if err != nil {
		t.Fatalf("GET /d/%s: %v", macRelID, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "dmg-install-page-test" {
		t.Fatalf("internal /d/%s route failed: status=%d body=%q", macRelID, resp.StatusCode, string(body))
	}
}
