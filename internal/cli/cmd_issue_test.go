package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/store"
)

func runCLIApp(t *testing.T, app *App, args ...string) (int, map[string]any, map[string]any, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app.Stdout = &stdout
	app.Stderr = &stderr
	if app.Stdin == nil {
		app.Stdin = strings.NewReader("")
	}
	code := app.Run(context.Background(), args)
	var outJSON, errJSON map[string]any
	if stdout.Len() > 0 {
		_ = json.Unmarshal(stdout.Bytes(), &outJSON)
	}
	if stderr.Len() > 0 {
		_ = json.Unmarshal(stderr.Bytes(), &errJSON)
	}
	return code, outJSON, errJSON, stdout.String(), stderr.String()
}

func TestCLIAutoDetectsUploadProductAndPublishIssuesAndReportsToGitHub(t *testing.T) {
	backend, workDir, db := startTestAOTAServerDB(t)
	var failCreate, failUpload atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failCreate.Load() && r.Method == http.MethodPost && r.URL.Path == "/admin/api/products" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"DB","message":"sqlite busy while creating product on ` + r.Host + ` with token test-admin-token"}}`))
			return
		}
		if failUpload.Load() && r.Method == http.MethodPost && (r.URL.Path == "/upload" || r.URL.Path == "/smart-upload") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"SIGNING_FAILED","message":"codesign failed for /Users/huxley/build.ipa using Bearer secret-bearer-value"}}`))
			return
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	cfgPath := filepath.Join(workDir, "cli-config.json")
	t.Setenv("AOTA_SERVER", proxy.URL)
	t.Setenv("AOTA_UPLOAD_URL", proxy.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", cfgPath)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("AOTA_DISABLE_ISSUE_DETECTION", "")

	// 1. Non-reportable usage error (missing --name) must NOT create a detected issue.
	app := &App{Version: "0.5.0", Commit: "abc1234"}
	code, _, errJSON, _, _ := runCLIApp(t, app, "product", "create", "--json")
	if code != client.ExitUsage {
		t.Fatalf("expected ExitUsage, got %d", code)
	}
	if _, hasReport := errJSON["issue_report"]; hasReport {
		t.Fatalf("usage error should not trigger issue_report: %+v", errJSON)
	}

	// 2. Server error on `product create` auto-detects and returns structured feedback.
	failCreate.Store(true)
	code, _, errJSON, _, rawStderr := runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"product", "create", "--name", "Broken App", "--slug", "broken-app", "--json")
	if code != client.ExitServer {
		t.Fatalf("expected ExitServer, got %d stderr=%s", code, rawStderr)
	}
	report, ok := errJSON["issue_report"].(map[string]any)
	if !ok || report["detected"] != true || report["ask_user_to_report"] != true || report["operation"] != issuereport.OperationProductCreate {
		t.Fatalf("expected auto-detected product_create issue_report, got: %+v", errJSON)
	}
	prodIssueID, _ := report["issue_id"].(string)
	if !strings.HasPrefix(prodIssueID, "iss_") {
		t.Fatalf("unexpected issue_id: %q", prodIssueID)
	}
	reportBytes, _ := json.Marshal(report)
	if strings.Contains(string(reportBytes), "test-admin-token") || strings.Contains(string(reportBytes), strings.TrimPrefix(proxy.URL, "http://")) {
		t.Fatalf("issue_report leaked AOTA token or server host: %s", string(reportBytes))
	}

	// Re-running the same failing command deduplicates instead of creating a second record.
	_, _, errJSON2, _, _ := runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"product", "create", "--name", "Broken App", "--slug", "broken-app", "--json")
	if errJSON2["issue_report"].(map[string]any)["issue_id"] != prodIssueID {
		t.Fatalf("expected deduplicated issue_id %q, got %+v", prodIssueID, errJSON2["issue_report"])
	}
	failCreate.Store(false)

	// 3. Create real product + variant, then hit SIGNING_FAILED during upload.
	code, outJSON, _, _, rawStderr := runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"product", "create", "--name", "Orbit", "--slug", "orbit", "--json")
	if code != client.ExitOK {
		t.Fatalf("create product: code=%d stderr=%s", code, rawStderr)
	}
	prodID := outJSON["data"].(map[string]any)["product"].(map[string]any)["id"].(string)

	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"variant", "create", prodID, "--platform", "macos", "--arch", "arm64", "--installer-type", "dmg", "--json")
	if code != client.ExitOK {
		t.Fatalf("create variant: code=%d stderr=%s", code, rawStderr)
	}
	varID := outJSON["data"].(map[string]any)["variant"].(map[string]any)["id"].(string)

	dmgPath := filepath.Join(workDir, "Orbit-1.0.0-arm64.dmg")
	if err := os.WriteFile(dmgPath, []byte("fake-dmg"), 0o600); err != nil {
		t.Fatal(err)
	}

	failUpload.Store(true)
	code, _, errJSON, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"release", "upload", dmgPath, "--variant", varID, "--version", "1.0.0", "--json")
	if code != client.ExitGeneral {
		t.Fatalf("expected ExitGeneral for 422 SIGNING_FAILED, got %d stderr=%s", code, rawStderr)
	}
	upReport, ok := errJSON["issue_report"].(map[string]any)
	if !ok || upReport["operation"] != issuereport.OperationUpload || upReport["category"] != "signing_error" {
		t.Fatalf("expected upload signing_error issue_report, got: %+v", errJSON)
	}
	uploadIssueID := upReport["issue_id"].(string)
	upReportBytes, _ := json.Marshal(upReport)
	if strings.Contains(string(upReportBytes), "secret-bearer-value") || strings.Contains(string(upReportBytes), "/Users/huxley") {
		t.Fatalf("upload issue_report leaked secret or home path: %s", string(upReportBytes))
	}
	failUpload.Store(false)

	// 4. `aota issue list` & `aota issue show` inspect the sanitized draft.
	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "list", "--json")
	if code != client.ExitOK {
		t.Fatalf("issue list failed: code=%d stderr=%s", code, rawStderr)
	}
	items := outJSON["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 deduplicated local issues, got %d: %+v", len(items), items)
	}

	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "show", uploadIssueID, "--json")
	if code != client.ExitOK {
		t.Fatalf("issue show failed: code=%d stderr=%s", code, rawStderr)
	}
	draft := outJSON["data"].(map[string]any)["draft"].(map[string]any)
	bodyStr := draft["body"].(string)
	if strings.Contains(bodyStr, "secret-bearer-value") || strings.Contains(bodyStr, "/Users/huxley") || strings.Contains(bodyStr, proxy.URL) {
		t.Fatalf("issue show draft body leaked sensitive data:\n%s", bodyStr)
	}

	// 5. `aota issue report` refuses without `--yes`, allows `--dry-run` and `--method url`.
	code, _, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "report", uploadIssueID, "--json")
	if code != client.ExitUsage || !strings.Contains(rawStderr, "CONFIRMATION_REQUIRED") {
		t.Fatalf("expected CONFIRMATION_REQUIRED without --yes, got code=%d stderr=%s", code, rawStderr)
	}
	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "report", uploadIssueID, "--dry-run", "--json")
	if code != client.ExitOK || outJSON["data"].(map[string]any)["dry_run"] != true {
		t.Fatalf("dry-run failed: code=%d out=%+v stderr=%s", code, outJSON, rawStderr)
	}
	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "report", uploadIssueID, "--method", "url", "--json")
	if code != client.ExitOK || outJSON["data"].(map[string]any)["method"] != "url" || !strings.Contains(outJSON["data"].(map[string]any)["issue_url"].(string), "github.com/Ahua9527/AOTA/issues/new?") {
		t.Fatalf("method url failed: code=%d out=%+v stderr=%s", code, outJSON, rawStderr)
	}

	// 6. `aota issue report --yes --method api` submits to GitHub API and marks local issue as reported.
	var receivedGHBody string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/Ahua9527/AOTA/issues" {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer ghp_mocktoken1234567890" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		receivedGHBody, _ = payload["body"].(string)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":123,"html_url":"https://github.com/Ahua9527/AOTA/issues/123","title":"reported"}`))
	}))
	t.Cleanup(ghSrv.Close)

	ghTokFile := filepath.Join(workDir, "gh-token")
	if err := os.WriteFile(ghTokFile, []byte("ghp_mocktoken1234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reportApp := &App{Version: "0.5.0", Commit: "abc1234", issueGitHubAPIBase: ghSrv.URL}
	code, outJSON, _, _, rawStderr = runCLIApp(t, reportApp,
		"issue", "report", uploadIssueID, "--yes", "--method", "api",
		"--github-token-file", ghTokFile, "--note", "reproduced with ffp_secret9999", "--json")
	if code != client.ExitOK {
		t.Fatalf("issue report api failed: code=%d stderr=%s", code, rawStderr)
	}
	repData := outJSON["data"].(map[string]any)
	if repData["submitted"] != true || repData["issue_url"] != "https://github.com/Ahua9527/AOTA/issues/123" {
		t.Fatalf("unexpected report data: %+v", repData)
	}
	if strings.Contains(receivedGHBody, "ffp_secret9999") || strings.Contains(receivedGHBody, "test-admin-token") || strings.Contains(receivedGHBody, "ghp_mocktoken1234567890") {
		t.Fatalf("GitHub issue body leaked secret:\n%s", receivedGHBody)
	}
	// Re-reporting an already-reported issue without --force avoids creating a duplicate.
	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234", issueGitHubAPIBase: ghSrv.URL},
		"issue", "report", uploadIssueID, "--yes", "--method", "api", "--github-token-file", ghTokFile, "--json")
	if code != client.ExitOK || outJSON["data"].(map[string]any)["already_reported"] != true {
		t.Fatalf("expected already_reported guard, got code=%d out=%+v stderr=%s", code, outJSON, rawStderr)
	}

	// 7. `aota issue report --yes --method gh` submits via gh runner hook and marks server issue as reported.
	srvIssue := store.DetectedIssue{
		ID:             "iss_server0001",
		Fingerprint:    "fp_srv",
		Source:         "mcp",
		Operation:      issuereport.OperationPublish,
		Category:       "publish_error",
		Severity:       "high",
		ErrorCode:      "DB",
		ErrorMessage:   "failed to publish product",
		Summary:        "failed to publish product",
		SuggestedTitle: "[publish] DB: failed to publish product",
		Labels:         "bug,auto-detected",
		ProductID:      prodID,
		Occurrences:    1,
		Status:         issuereport.StatusOpen,
	}
	if err := db.Create(&srvIssue).Error; err != nil {
		t.Fatal(err)
	}
	ghApp := &App{
		Version: "0.5.0",
		Commit:  "abc1234",
		issueGHRunner: func(_ context.Context, args []string, stdin string) (string, error) {
			if len(args) < 4 || args[0] != "issue" || args[1] != "create" || !strings.Contains(stdin, "failed to publish product") {
				t.Errorf("unexpected gh args=%v stdin=%s", args, stdin)
			}
			return "https://github.com/Ahua9527/AOTA/issues/456\n", nil
		},
	}
	code, outJSON, _, _, rawStderr = runCLIApp(t, ghApp, "issue", "report", "iss_server0001", "--yes", "--method", "gh", "--json")
	if code != client.ExitOK || outJSON["data"].(map[string]any)["issue_url"] != "https://github.com/Ahua9527/AOTA/issues/456" || outJSON["data"].(map[string]any)["issue_number"] != float64(456) {
		t.Fatalf("gh bridge report failed: code=%d out=%+v stderr=%s", code, outJSON, rawStderr)
	}
	var updatedSrv store.DetectedIssue
	if err := db.First(&updatedSrv, "id = ?", "iss_server0001").Error; err != nil || updatedSrv.Status != issuereport.StatusReported || updatedSrv.ReportedURL != "https://github.com/Ahua9527/AOTA/issues/456" {
		t.Fatalf("expected server issue marked reported, got: %+v err=%v", updatedSrv, err)
	}

	// 8. `aota issue dismiss` dismisses the remaining open local issue.
	code, outJSON, _, _, rawStderr = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "dismiss", prodIssueID, "--json")
	if code != client.ExitOK || outJSON["data"].(map[string]any)["status"] != issuereport.StatusDismissed {
		t.Fatalf("issue dismiss failed: code=%d out=%+v stderr=%s", code, outJSON, rawStderr)
	}
	code, outJSON, _, _, _ = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "issue", "list", "--json")
	if code != client.ExitOK || len(outJSON["data"].(map[string]any)["items"].([]any)) != 0 {
		t.Fatalf("expected 0 open issues after report + dismiss, got: %+v", outJSON)
	}

	// 9. Opt-out via AOTA_DISABLE_ISSUE_DETECTION=1 suppresses auto-detection.
	t.Setenv("AOTA_DISABLE_ISSUE_DETECTION", "1")
	failCreate.Store(true)
	_, _, errJSON, _, _ = runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"}, "product", "create", "--name", "Silent", "--json")
	if _, hasReport := errJSON["issue_report"]; hasReport {
		t.Fatalf("expected issue_report suppressed when AOTA_DISABLE_ISSUE_DETECTION=1, got %+v", errJSON)
	}
}

func TestCLIReleasePublishPartialFailureSharesSingleIssueID(t *testing.T) {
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
	cfgPath := filepath.Join(workDir, "cli-config.json")
	t.Setenv("AOTA_SERVER", proxy.URL)
	t.Setenv("AOTA_UPLOAD_URL", proxy.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", cfgPath)
	t.Setenv("AOTA_DISABLE_ISSUE_DETECTION", "")

	dmg := filepath.Join(workDir, "Orbit-2.0.0-arm64.dmg")
	if err := os.WriteFile(dmg, []byte("fake-dmg"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, outJSON, errJSON, _, rawStderr := runCLIApp(t, &App{Version: "0.5.0", Commit: "abc1234"},
		"release", "publish", "--product", "orbit-partial", "--create-missing", "--public", dmg, "--json")
	if code != client.ExitPartial {
		t.Fatalf("expected ExitPartial, got %d stderr=%s", code, rawStderr)
	}
	stdoutReport, ok1 := outJSON["data"].(map[string]any)["issue_report"].(map[string]any)
	stderrReport, ok2 := errJSON["issue_report"].(map[string]any)
	if !ok1 || !ok2 {
		t.Fatalf("expected issue_report in both stdout and stderr: out=%+v err=%+v", outJSON, errJSON)
	}
	if stdoutReport["issue_id"] == "" || stdoutReport["issue_id"] != stderrReport["issue_id"] {
		t.Fatalf("stdout and stderr issue_id mismatch: stdout=%v stderr=%v", stdoutReport["issue_id"], stderrReport["issue_id"])
	}
}
