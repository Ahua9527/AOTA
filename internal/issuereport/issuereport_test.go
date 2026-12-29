package issuereport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestSanitizeRedactsAllSensitivePatterns(t *testing.T) {
	hints := RedactionHints{
		Secrets:   []string{"super-secret-admin-tok", "myS3SecretValue!"},
		ServerURL: "https://ota.internal.company.com",
		UploadURL: "https://upload.internal.company.com",
	}
	raw := strings.Join([]string{
		"Post https://ota.internal.company.com/upload failed",
		"fallback https://upload.internal.company.com/smart-upload",
		"Authorization: Bearer abcdef1234567890",
		"X-Auth-Token: super-secret-admin-tok",
		"personal token ffp_live_9876543210abcd",
		"github ghp_0123456789abcdef0123456789 and github_pat_11ABCDEF1234567890",
		"aws AKIAIOSFODNN7EXAMPLE and myS3SecretValue!",
		"dingtalk https://oapi.dingtalk.com/robot/send?access_token=ding_secret_999&sign=abcdef123 SECabcdef0123456789abcdef",
		"presigned https://s3.example.com/bucket/key?X-Amz-Signature=deadbeef&X-Amz-Credential=cred/2026&X-Amz-Security-Token=stoken",
		"creds https://admin:topsecret@proxy.internal:8080/path",
		"pgdsn postgres://aota:pgSuperPass99@10.1.2.3:5432/aota?sslmode=require",
		"cloudsql postgresql://aota:cloudSqlSecret@/aota?host=/cloudsql/proj:reg:inst&sslmode=disable",
		"libpq host=/cloudsql/proj:reg:inst user=aota password='quoted pg secret' dbname=aota",
		"path /Users/alice/projects/app.ipa and /home/bob/build.apk and C:\\Users\\carol\\app.exe",
		"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEF\n-----END PRIVATE KEY-----",
	}, "\n")

	clean := Sanitize(raw, hints)
	forbidden := []string{
		"ota.internal.company.com",
		"upload.internal.company.com",
		"abcdef1234567890",
		"super-secret-admin-tok",
		"ffp_live_9876543210abcd",
		"ghp_0123456789abcdef0123456789",
		"github_pat_11ABCDEF1234567890",
		"AKIAIOSFODNN7EXAMPLE",
		"myS3SecretValue!",
		"ding_secret_999",
		"SECabcdef0123456789abcdef",
		"deadbeef",
		"cred/2026",
		"stoken",
		"admin:topsecret",
		"pgSuperPass99",
		"cloudSqlSecret",
		"quoted pg secret",
		"/Users/alice",
		"/home/bob",
		`C:\Users\carol`,
		"MIIEvQIBADANBgkqhkiG9w0BAQEF",
	}
	for _, secret := range forbidden {
		if strings.Contains(clean, secret) {
			t.Errorf("Sanitize leaked sensitive substring %q in:\n%s", secret, clean)
		}
	}
	if !strings.Contains(clean, "<AOTA_SERVER>/upload") {
		t.Errorf("expected server URL placeholder, got:\n%s", clean)
	}
	if !strings.Contains(clean, "<AOTA_UPLOAD_SERVER>/smart-upload") {
		t.Errorf("expected upload server placeholder, got:\n%s", clean)
	}
}

func TestSanitizeCLIArgsRedactsFlags(t *testing.T) {
	hints := RedactionHints{
		Secrets:   []string{"raw-admin-secret"},
		ServerURL: "https://ota.corp.local",
	}
	cmd := SanitizeCLIArgs([]string{
		"release", "upload", "/Users/dev/dist/App.ipa",
		"--server", "https://ota.corp.local",
		"--token", "raw-admin-secret",
		"--token=raw-admin-secret",
		"--variant", "var_1234",
		"--json",
	}, hints)
	for _, secret := range []string{"raw-admin-secret", "ota.corp.local", "/Users/dev"} {
		if strings.Contains(cmd, secret) {
			t.Errorf("SanitizeCLIArgs leaked %q in %q", secret, cmd)
		}
	}
	if !strings.Contains(cmd, "--server <AOTA_SERVER>") || !strings.Contains(cmd, "--token [REDACTED]") {
		t.Errorf("expected redacted placeholders in %q", cmd)
	}
}

func TestClassifyCLIError(t *testing.T) {
	cases := []struct {
		name           string
		op, code, msg  string
		status, exit   int
		isUsage        bool
		wantReportable bool
		wantCategory   string
	}{
		{"s3 upload 500", OperationUpload, "S3_UPLOAD_FAILED", "upload part 1 of 3: HTTP 502", 502, 5, false, true, "storage_error"},
		{"signing failed", OperationUpload, "SIGNING_FAILED", "codesign failed", 422, 1, false, true, "signing_error"},
		{"partial publish", OperationPublish, "PARTIAL_PUBLISH", "1 of 3 artifacts failed", 0, 6, false, true, "partial_failure"},
		{"product create db", OperationProductCreate, "DB", "database is locked", 500, 5, false, true, "server_error"},
		{"ambiguous platform", OperationUpload, "AMBIGUOUS_PLATFORM", "cannot infer platform for foo.bin", 0, 2, true, true, "upload_error"},
		{"missing name usage", OperationProductCreate, "MISSING_NAME", "--name is required", 0, 2, true, false, ""},
		{"no server unconfigured", OperationUpload, "NO_SERVER", "server URL not configured", 401, 3, false, false, ""},
		{"missing create-missing hint", OperationPublish, "PRODUCT_NOT_FOUND", `product "foo" not found; pass --create-missing`, 404, 4, false, false, ""},
		{"delete confirm guard", OperationPublish, "CONFIRMATION_REQUIRED", "requires --yes", 0, 2, true, false, ""},
		{"non-watched operation", "", "DB", "database is locked", 500, 5, false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := ClassifyCLIError(tc.op, tc.code, tc.msg, tc.status, tc.exit, tc.isUsage)
			if cls.Reportable != tc.wantReportable {
				t.Fatalf("Reportable = %v, want %v (cls=%+v)", cls.Reportable, tc.wantReportable, cls)
			}
			if tc.wantReportable && cls.Category != tc.wantCategory {
				t.Fatalf("Category = %q, want %q", cls.Category, tc.wantCategory)
			}
		})
	}
}

func TestClassifyMCPError(t *testing.T) {
	if _, cls := ClassifyMCPError("aota_delete_product", "confirm must exactly equal prd_1", false); cls.Reportable {
		t.Fatalf("delete confirm guard must not be reportable: %+v", cls)
	}
	if _, cls := ClassifyMCPError("aota_create_product", "name is required", false); cls.Reportable {
		t.Fatalf("missing name must not be reportable: %+v", cls)
	}
	op, cls := ClassifyMCPError("aota_create_product", "SQLITE_BUSY: database is locked", false)
	if op != OperationProductCreate || !cls.Reportable || cls.Severity != "high" {
		t.Fatalf("expected reportable product create error, got op=%q cls=%+v", op, cls)
	}
	op, cls = ClassifyMCPError("aota_publish_product", "product has no published variant with a release; upload a build before publishing", true)
	if op != OperationPublish || !cls.Reportable || cls.Severity != "high" {
		t.Fatalf("expected high severity publish error when related upload failed, got op=%q cls=%+v", op, cls)
	}
}

func TestSubmitViaGitHubAPIAnd422LabelFallback(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/repos/Ahua9527/AOTA/issues" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer gh-test-tok" {
			t.Errorf("missing auth header: %q", r.Header.Get("Authorization"))
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		// First call fails 422 because labels were sent; second call retries without labels.
		if n == 1 {
			if _, hasLabels := payload["labels"]; !hasLabels {
				t.Errorf("expected labels on first attempt")
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
			return
		}
		if _, hasLabels := payload["labels"]; hasLabels {
			t.Errorf("expected labels omitted on retry")
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":99,"html_url":"https://github.com/Ahua9527/AOTA/issues/99","title":"[upload] S3 failed"}`))
	}))
	defer srv.Close()

	rec := BuildRecord("cli", OperationUpload, Classification{Reportable: true, Category: "storage_error", Severity: "high", Labels: []string{"bug", "area/upload"}}, "S3", "bucket timeout", RedactionHints{}, nil)
	draft := BuildDraft(rec, "Ahua9527/AOTA", "", "happens on 500MB IPA", nil, RedactionHints{})
	res, err := SubmitViaGitHubAPI(context.Background(), srv.Client(), srv.URL, "gh-test-tok", "aota-test", draft)
	if err != nil {
		t.Fatalf("SubmitViaGitHubAPI: %v", err)
	}
	if !res.Submitted || res.IssueNumber != 99 || res.IssueURL != "https://github.com/Ahua9527/AOTA/issues/99" || calls.Load() != 2 {
		t.Fatalf("unexpected result: %+v calls=%d", res, calls.Load())
	}
}

func TestUTF8TruncationNeverSplitsMultiByteRunes(t *testing.T) {
	longChinese := strings.Repeat("上传发布失败签名错误", 200)
	rec := BuildRecord("cli", OperationUpload, Classification{Reportable: true, Category: "signing_error", Severity: "high"}, "SIGNING_FAILED", longChinese, RedactionHints{}, nil)
	if !utf8.ValidString(rec.ErrorMessage) || !utf8.ValidString(rec.Summary) || !utf8.ValidString(rec.SuggestedTitle) {
		t.Fatalf("BuildRecord produced invalid UTF-8: msg=%v sum=%v title=%v", utf8.ValidString(rec.ErrorMessage), utf8.ValidString(rec.Summary), utf8.ValidString(rec.SuggestedTitle))
	}
	draft := BuildDraft(rec, DefaultRepo, "", strings.Repeat("备注上下文", 1000), nil, RedactionHints{})
	if !utf8.ValidString(draft.Title) || !utf8.ValidString(draft.Body) || !utf8.ValidString(draft.GitHubNewIssueURL) {
		t.Fatalf("BuildDraft produced invalid UTF-8")
	}
}
