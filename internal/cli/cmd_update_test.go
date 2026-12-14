package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ahua9527/AOTA/internal/client"
)

func buildTestReleaseArchive(t *testing.T, asset, binName string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if strings.HasSuffix(asset, ".zip") {
		zw := zip.NewWriter(&buf)
		w, err := zw.Create(binName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: binName, Mode: 0o755, Size: int64(len(payload)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCLIUpdateCheckReplaceAndSkillRefresh(t *testing.T) {
	asset, binName, err := releaseAssetForPlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported test platform: %v", err)
	}
	newBinaryPayload := []byte("#!/bin/sh\necho upgraded-v0.3.0\n")
	archiveBytes := buildTestReleaseArchive(t, asset, binName, newBinaryPayload)
	sum := sha256.Sum256(archiveBytes)
	validSHA := hex.EncodeToString(sum[:])

	tamperSHA := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Ahua9527/AOTA/releases/latest":
			http.Redirect(w, r, "/Ahua9527/AOTA/releases/tag/v0.3.0", http.StatusFound)
		case "/Ahua9527/AOTA/releases/download/v0.3.0/SHA256SUMS":
			if tamperSHA {
				fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), asset)
			} else {
				fmt.Fprintf(w, "%s  %s\n", validSHA, asset)
			}
		case "/Ahua9527/AOTA/releases/download/v0.3.0/" + asset:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("AOTA_UPDATE_BASE_URL", srv.URL)
	t.Setenv("AOTA_UPDATE_REPO", "Ahua9527/AOTA")
	home := t.TempDir()
	t.Setenv("HOME", home)
	exePath := filepath.Join(t.TempDir(), binName)
	if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	runUpdateApp := func(version string, args ...string) (int, map[string]any, string, string) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Version:        version,
			Commit:         "abc1234",
			Stdin:          strings.NewReader(""),
			Stdout:         &stdout,
			Stderr:         &stderr,
			updateExecPath: exePath,
			updateSkillRunner: func(_ context.Context, gotExe, target, dir string) ([]string, error) {
				if gotExe != exePath {
					return nil, fmt.Errorf("unexpected exe path %q", gotExe)
				}
				return installEmbeddedSkills(target, dir)
			},
		}
		code := app.Run(context.Background(), args)
		var env map[string]any
		_ = json.Unmarshal(stdout.Bytes(), &env)
		return code, env, stdout.String(), stderr.String()
	}

	// 1. --check reports update available without touching binary.
	code, env, _, stderr := runUpdateApp("v0.2.2", "update", "--check", "--json")
	if code != client.ExitOK {
		t.Fatalf("update --check failed: code=%d stderr=%s", code, stderr)
	}
	data := env["data"].(map[string]any)
	if data["update_available"] != true || data["target_version"] != "v0.3.0" {
		t.Fatalf("unexpected check data: %+v", data)
	}
	if raw, _ := os.ReadFile(exePath); string(raw) != "old-binary" {
		t.Fatalf("--check modified executable")
	}

	// 2. Tampered SHA256SUMS aborts cleanly without touching binary.
	tamperSHA = true
	code, _, _, stderr = runUpdateApp("v0.2.2", "update", "--json")
	if code == client.ExitOK || !strings.Contains(stderr, "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got code=%d stderr=%s", code, stderr)
	}
	if raw, _ := os.ReadFile(exePath); string(raw) != "old-binary" {
		t.Fatalf("failed checksum still modified executable")
	}
	tamperSHA = false

	// 3. Full update replaces binary and installs skill into ~/.agents/skills/aota.
	code, env, _, stderr = runUpdateApp("v0.2.2", "update", "--json")
	if code != client.ExitOK {
		t.Fatalf("update failed: code=%d stderr=%s", code, stderr)
	}
	data = env["data"].(map[string]any)
	if data["binary_updated"] != true || data["skill_updated"] != true {
		t.Fatalf("expected binary_updated=true skill_updated=true, got %+v", data)
	}
	if raw, _ := os.ReadFile(exePath); !bytes.Equal(raw, newBinaryPayload) {
		t.Fatalf("executable was not replaced: got %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "aota", "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md installed after update: %v", err)
	}

	// 4. Already up-to-date skips binary download and refreshes skills.
	code, env, _, stderr = runUpdateApp("v0.3.0", "update", "--json")
	if code != client.ExitOK {
		t.Fatalf("up-to-date update failed: code=%d stderr=%s", code, stderr)
	}
	data = env["data"].(map[string]any)
	if data["binary_updated"] != false || data["skill_updated"] != true {
		t.Fatalf("expected binary_updated=false skill_updated=true when up to date, got %+v", data)
	}
}

func TestCLIReleaseResign(t *testing.T) {
	t.Setenv("AOTA_SERVER", "")
	t.Setenv("AOTA_URL", "")
	t.Setenv("AOTA_TOKEN", "")
	t.Setenv("AOTA_PROFILE", "")

	ts, workDir := startTestAOTAServer(t)
	cfgPath := filepath.Join(workDir, "cli-config.json")
	code, _, _, stderr := runCLI(t, "test-admin-token\n", "auth", "login", "--config", cfgPath, "--server", ts.URL, "--token-stdin", "--json")
	if code != client.ExitOK {
		t.Fatalf("login failed: %s", stderr)
	}

	// Create product + iOS variant + dummy release directly via API? Upload an unsigned/dummy IPA isn't needed if we create product+variant and test error,
	// OR seed a DB? Easier: test via CLI product/variant creation + non-iOS error + missing signing error!
	code, env, _, stderr := runCLI(t, "", "product", "create", "--config", cfgPath, "--name", "CineNote", "--slug", "cinenote", "--json")
	if code != client.ExitOK {
		t.Fatalf("product create failed: %s", stderr)
	}
	_ = env
	code, env, _, stderr = runCLI(t, "", "variant", "create", "cinenote", "--config", cfgPath, "--platform", "ios", "--identifier", "com.qhdlab.cinenote", "--json")
	if code != client.ExitOK {
		t.Fatalf("variant create failed: %s", stderr)
	}
	dataMap := env["data"].(map[string]any)
	varID, _ := dataMap["id"].(string)
	if varID == "" {
		varID = dataMap["variant"].(map[string]any)["id"].(string)
	}

	// No releases yet -> 404 NOT_FOUND.
	code, _, _, stderr = runCLI(t, "", "release", "resign", "--variant", varID, "--config", cfgPath, "--json")
	if code != client.ExitNotFound {
		t.Fatalf("expected ExitNotFound for empty variant, got code=%d stderr=%s", code, stderr)
	}
	// Missing target flags -> ExitUsage.
	code, _, _, _ = runCLI(t, "", "release", "resign", "--config", cfgPath, "--json")
	if code != client.ExitUsage {
		t.Fatalf("expected ExitUsage when no target given, got code=%d", code)
	}

	// End-to-end happy path (resign + --wait) against a mock server simulating sha256 update.
	pollCount := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/products/cinenote":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"product": map[string]any{"id": "prd_1", "slug": "cinenote", "name": "CineNote"},
					"variants": []map[string]any{{
						"id": "var_1", "product_id": "prd_1", "platform": "ios", "identifier": "com.qhdlab.cinenote",
						"releases": []map[string]any{{"id": "rel_1", "variant_id": "var_1", "version": "0.1", "build": 3, "sha256": strings.Repeat("a", 64)}},
					}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/releases/rel_1/resign":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			via := "lan_cache"
			if body["no_lan_cache"] == true {
				via = "server"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"release_id": "rel_1", "variant_id": "var_1", "product_id": "prd_1",
					"version": "0.1", "build": 3, "status": "queued", "via": via, "sha256": strings.Repeat("a", 64),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/products/prd_1":
			pollCount++
			sha := strings.Repeat("b", 64)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"product": map[string]any{"id": "prd_1", "slug": "cinenote"},
					"variants": []map[string]any{{
						"id": "var_1", "product_id": "prd_1", "platform": "ios",
						"releases": []map[string]any{{
							"id": "rel_1", "version": "0.1", "build": 3, "sha256": sha,
							"provisioning_profile": map[string]any{"device_count": 12},
						}},
					}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()

	code, env, _, stderr = runCLI(t, "", "release", "resign", "--product", "cinenote", "--no-lan-cache", "--wait", "--timeout", "10s", "--server", mock.URL, "--token", "tok", "--json")
	if code != client.ExitOK {
		t.Fatalf("release resign --wait failed: code=%d stderr=%s", code, stderr)
	}
	resData := env["data"].(map[string]any)
	if resData["status"] != "resigned" || resData["via"] != "server" || resData["sha256"] != strings.Repeat("b", 64) || pollCount == 0 {
		t.Fatalf("unexpected resign --wait data: %+v (polls=%d)", resData, pollCount)
	}
}
