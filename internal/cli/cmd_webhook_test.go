package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ahua9527/AOTA/internal/client"
)

func TestCLIWebhookProductAndAdmin(t *testing.T) {
	ts, workDir := startTestAOTAServer(t)
	cfgPath := filepath.Join(workDir, "cli-config.json")

	var gotPath, gotQuery, gotBody string
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(botSrv.Close)
	botHost := func() string {
		u, _ := url.Parse(botSrv.URL)
		return u.Host
	}()

	base := []string{"--config", cfgPath, "--server", ts.URL, "--token", "test-admin-token", "--json"}

	// Create a product to configure webhooks on.
	code, env, _, stderr := runCLI(t, "", append(base, "product", "create", "--name", "Orbit", "--slug", "orbit")...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("product create failed: code=%d stderr=%s", code, stderr)
	}

	// 1. Product webhook: initially unconfigured.
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "get", "orbit")...)
	if code != client.ExitOK {
		t.Fatalf("webhook get failed: code=%d stderr=%s", code, stderr)
	}
	data := env["data"].(map[string]any)
	if data["configured"] != false {
		t.Fatalf("expected configured=false, got %+v", data)
	}

	// 2. Configure product DingTalk webhook using --webhook-url-file and --secret-file (stdin).
	urlFile := filepath.Join(workDir, "dingtalk.url")
	if err := os.WriteFile(urlFile, []byte(botSrv.URL+"/prod?access_token=secret_tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, env, stdout, stderr := runCLI(t, "SECprod123\n", append(base, "webhook", "set", "orbit", "--kind", "dingtalk", "--webhook-url-file", urlFile, "--secret-file", "-")...)
	if code != client.ExitOK {
		t.Fatalf("webhook set failed: code=%d stderr=%s", code, stderr)
	}
	if strings.Contains(stdout, "secret_tok") || strings.Contains(stdout, "SECprod123") {
		t.Fatalf("webhook set leaked secret in output: %s", stdout)
	}
	data = env["data"].(map[string]any)
	if data["configured"] != true || data["kind"] != "dingtalk" || data["host"] != botHost || data["secret_set"] != true {
		t.Fatalf("unexpected webhook set data: %+v", data)
	}

	// 3. Update without --kind keeps existing kind ("dingtalk") and stored URL.
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "set", "orbit", "--secret", "SECprod456")...)
	if code != client.ExitOK {
		t.Fatalf("webhook partial update failed: code=%d stderr=%s", code, stderr)
	}
	data = env["data"].(map[string]any)
	if data["kind"] != "dingtalk" || data["host"] != botHost || data["secret_set"] != true {
		t.Fatalf("unexpected partial update data: %+v", data)
	}

	// 4. Test product webhook delivers signed DingTalk payload.
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "test", "orbit")...)
	if code != client.ExitOK {
		t.Fatalf("webhook test failed: code=%d stderr=%s", code, stderr)
	}
	if env["data"].(map[string]any)["sent"] != true {
		t.Fatalf("expected sent=true, got %+v", env)
	}
	if gotPath != "/prod" || !strings.Contains(gotQuery, "sign=") || !strings.Contains(gotBody, "[测试]") {
		t.Fatalf("unexpected DingTalk delivery: path=%q query=%q body=%q", gotPath, gotQuery, gotBody)
	}

	// 5. Delete product webhook requires --yes.
	code, _, _, _ = runCLI(t, "", append(base, "webhook", "delete", "orbit")...)
	if code != client.ExitUsage {
		t.Fatalf("expected ExitUsage without --yes, got %d", code)
	}
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "delete", "orbit", "--yes")...)
	if code != client.ExitOK || env["data"].(map[string]any)["configured"] != false {
		t.Fatalf("webhook delete failed: code=%d env=%+v stderr=%s", code, env, stderr)
	}

	// 6. Global admin webhook lifecycle via --admin.
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "set", "--admin", "--kind", "dingtalk", "--webhook-url", botSrv.URL+"/adm?access_token=adm_tok", "--secret", "SECadm")...)
	if code != client.ExitOK {
		t.Fatalf("admin webhook set failed: code=%d stderr=%s", code, stderr)
	}
	data = env["data"].(map[string]any)
	if data["configured"] != true || data["kind"] != "dingtalk" || data["host"] != botHost || data["secret_set"] != true {
		t.Fatalf("unexpected admin webhook set data: %+v", data)
	}
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "test", "--admin")...)
	if code != client.ExitOK || env["data"].(map[string]any)["sent"] != true {
		t.Fatalf("admin webhook test failed: code=%d env=%+v stderr=%s", code, env, stderr)
	}
	if gotPath != "/adm" || !strings.Contains(gotQuery, "sign=") || !strings.Contains(gotBody, "去登记") {
		t.Fatalf("unexpected admin DingTalk delivery: path=%q query=%q body=%q", gotPath, gotQuery, gotBody)
	}
	code, env, _, stderr = runCLI(t, "", append(base, "webhook", "delete", "--admin", "--yes")...)
	if code != client.ExitOK || env["data"].(map[string]any)["configured"] != false {
		t.Fatalf("admin webhook delete failed: code=%d env=%+v stderr=%s", code, env, stderr)
	}

	// 7. Validation errors: both product and --admin, empty file/stdin, no updates, conflicting flags.
	emptyFile := filepath.Join(workDir, "empty.txt")
	if err := os.WriteFile(emptyFile, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{
		{"webhook", "get", "orbit", "--admin"},
		{"webhook", "get"},
		{"webhook", "set", "orbit"},
		{"webhook", "set", "orbit", "--kind", "dingtalk", "--webhook-url-file", emptyFile},
		{"webhook", "set", "orbit", "--kind", "dingtalk", "--secret-file", "-"},
		{"webhook", "set", "orbit", "--kind", "dingtalk", "--webhook-url", "https://example.com", "--webhook-url-file", urlFile},
		{"webhook", "set", "orbit", "--kind", "dingtalk", "--webhook-url-file", "-", "--secret-file", "-"},
	} {
		code, _, _, _ = runCLI(t, "", append(base, bad...)...)
		if code != client.ExitUsage {
			t.Errorf("expected ExitUsage for %v, got %d", bad, code)
		}
	}
}
