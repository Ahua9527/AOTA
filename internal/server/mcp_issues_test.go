package server_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestMCPAutoIssueDetectionAndGitHubReporting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "aota.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	var receivedGHTitle, receivedGHBody string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/Ahua9527/AOTA/issues" {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		receivedGHTitle, _ = payload["title"].(string)
		receivedGHBody, _ = payload["body"].(string)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":77,"html_url":"https://github.com/Ahua9527/AOTA/issues/77","title":"` + receivedGHTitle + `"}`))
	}))
	t.Cleanup(ghSrv.Close)
	t.Setenv("AOTA_GITHUB_API_BASE_URL", ghSrv.URL)

	router := gin.New()
	ts := httptest.NewUnstartedServer(router)
	t.Cleanup(ts.Close)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"test-admin-secret"}
	cfg.Server.MCPEnabled = true
	cfg.Server.PrimaryDomain = "http://" + ts.Listener.Addr().String()
	server.RegisterRoutes(router, db, cfg)
	ts.Start()

	connectMCP := func(token string) *mcp.ClientSession {
		t.Helper()
		c := mcp.NewClient(&mcp.Implementation{Name: "aota-test", Version: "1"}, nil)
		tr := &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			MaxRetries: -1,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				req := r.Clone(r.Context())
				req.Header.Set("Authorization", "Bearer "+token)
				return ts.Client().Transport.RoundTrip(req)
			})},
		}
		sess, err := c.Connect(t.Context(), tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		return sess
	}

	callOK := func(sess *mcp.ClientSession, name string, args map[string]any, out any) {
		t.Helper()
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError || res.StructuredContent == nil {
			t.Fatalf("%s: unexpected error/empty result: %+v", name, res.Content)
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
	}

	adminSess := connectMCP("test-admin-secret")
	toolsResp, err := adminSess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var toolNames []string
	for _, tool := range toolsResp.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	for _, want := range []string{"aota_list_detected_issues", "aota_prepare_issue_report", "aota_report_issue", "aota_dismiss_detected_issue"} {
		if !slices.Contains(toolNames, want) {
			t.Fatalf("missing MCP issue tool %q in %v", want, toolNames)
		}
	}

	// 1. Create two products: mine (for personal token) and theirs (admin only).
	var mine, theirs struct {
		ID, Slug string
	}
	callOK(adminSess, "aota_create_product", map[string]any{"name": "Mine", "slug": "mine"}, &mine)
	callOK(adminSess, "aota_create_product", map[string]any{"name": "Theirs", "slug": "theirs"}, &theirs)

	var iosVar struct {
		ID string
	}
	callOK(adminSess, "aota_ensure_variant", map[string]any{"product": mine.ID, "platform": "ios"}, &iosVar)

	// 2. Non-reportable MCP errors (missing name, delete confirm guard) must NOT attach [AOTA_DETECTED_ISSUE].
	badCreate, err := adminSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_create_product", Arguments: map[string]any{"name": ""}})
	if err != nil || !badCreate.IsError {
		t.Fatalf("expected error on empty name, got res=%+v err=%v", badCreate, err)
	}
	if len(badCreate.Content) > 1 {
		t.Fatalf("empty name should not emit detected issue feedback: %+v", badCreate.Content)
	}
	badDel, err := adminSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_delete_product", Arguments: map[string]any{"target": mine.ID, "confirm": "wrong"}})
	if err != nil || !badDel.IsError || len(badDel.Content) > 1 {
		t.Fatalf("delete confirm guard should not emit detected issue feedback: %+v", badDel.Content)
	}

	// 3. Simulate an async failed direct upload for "mine" and an HTTP /upload mismatch for "theirs".
	now := time.Now().UTC()
	if err := db.Create(&store.UploadSession{
		ID:           "upl_failed_mine",
		ProductID:    mine.ID,
		VariantID:    iosVar.ID,
		ReleaseID:    "rel_failed_mine",
		FileName:     "Mine.ipa",
		SizeBytes:    1024,
		Status:       "failed",
		ErrorStatus:  422,
		ErrorCode:    "SIGNING_FAILED",
		ErrorMessage: "provisioning profile expired with token test-admin-secret",
		CreatedAt:    now,
		UpdatedAt:    now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	var theirVar struct{ ID string }
	callOK(adminSess, "aota_ensure_variant", map[string]any{"product": theirs.ID, "platform": "ios"}, &theirVar)
	var upBody bytes.Buffer
	mw := multipart.NewWriter(&upBody)
	_ = mw.WriteField("variant_id", theirVar.ID)
	part, _ := mw.CreateFormFile("app_file", "WrongInstaller.exe")
	_, _ = part.Write([]byte("not-an-ipa"))
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/upload", &upBody)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("X-Auth-Token", "test-admin-secret")
	upW := httptest.NewRecorder()
	router.ServeHTTP(upW, upReq)
	if upW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on file extension mismatch, got %d body=%s", upW.Code, upW.Body.String())
	}

	// 4. `aota_inspect_product` proactively surfaces the failed upload for "mine".
	var inspectOut struct {
		DetectedIssues []struct {
			ID           string `json:"id"`
			Operation    string `json:"operation"`
			ErrorCode    string `json:"error_code"`
			ErrorMessage string `json:"error_message"`
		} `json:"detected_issues"`
		IssueReportHint string `json:"issue_report_hint"`
	}
	callOK(adminSess, "aota_inspect_product", map[string]any{"product": "mine"}, &inspectOut)
	if len(inspectOut.DetectedIssues) != 1 || inspectOut.DetectedIssues[0].ErrorCode != "SIGNING_FAILED" || inspectOut.IssueReportHint == "" {
		t.Fatalf("expected inspect to surface failed upload issue, got: %+v", inspectOut)
	}
	mineUploadIssueID := inspectOut.DetectedIssues[0].ID
	if strings.Contains(inspectOut.DetectedIssues[0].ErrorMessage, "test-admin-secret") {
		t.Fatalf("detected issue leaked admin secret: %q", inspectOut.DetectedIssues[0].ErrorMessage)
	}

	// 5. `aota_publish_product` fails because no release exists, links the failed upload, and attaches [AOTA_DETECTED_ISSUE].
	pubRes, err := adminSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_publish_product", Arguments: map[string]any{"product": "mine"}})
	if err != nil || !pubRes.IsError {
		t.Fatalf("expected publish error, got res=%+v err=%v", pubRes, err)
	}
	if len(pubRes.Content) < 2 {
		t.Fatalf("expected [AOTA_DETECTED_ISSUE] feedback content on publish failure, got: %+v", pubRes.Content)
	}
	secondText := pubRes.Content[1].(*mcp.TextContent).Text
	if !strings.HasPrefix(secondText, "[AOTA_DETECTED_ISSUE]\n") {
		t.Fatalf("unexpected second content block: %q", secondText)
	}
	var fb issuereport.Feedback
	if err := json.Unmarshal([]byte(strings.TrimPrefix(secondText, "[AOTA_DETECTED_ISSUE]\n")), &fb); err != nil {
		t.Fatalf("unmarshal feedback: %v", err)
	}
	if !fb.Detected || !fb.AskUserToReport || fb.Operation != issuereport.OperationPublish || !slices.Contains(fb.RelatedIssueIDs, mineUploadIssueID) {
		t.Fatalf("unexpected MCP publish feedback: %+v", fb)
	}
	if pubRes.Meta == nil || pubRes.Meta["aota_issue_report"] == nil {
		t.Fatalf("expected _meta.aota_issue_report on tool error result")
	}
	// Repeating the same failing publish dedupes onto fb.IssueID and must not list itself in RelatedIssueIDs.
	pubRes2, err := adminSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_publish_product", Arguments: map[string]any{"product": "mine"}})
	if err != nil || !pubRes2.IsError || len(pubRes2.Content) < 2 {
		t.Fatalf("expected second publish error with feedback, got res=%+v err=%v", pubRes2, err)
	}
	var fb2 issuereport.Feedback
	if err := json.Unmarshal([]byte(strings.TrimPrefix(pubRes2.Content[1].(*mcp.TextContent).Text, "[AOTA_DETECTED_ISSUE]\n")), &fb2); err != nil {
		t.Fatalf("unmarshal second feedback: %v", err)
	}
	if fb2.IssueID != fb.IssueID || slices.Contains(fb2.RelatedIssueIDs, fb2.IssueID) {
		t.Fatalf("repeated publish feedback should dedupe and exclude self from RelatedIssueIDs: %+v", fb2)
	}

	// 6. Personal token scoped to "mine" sees "mine" issues, NEVER "theirs".
	tokReq := httptest.NewRequest(http.MethodPost, "/admin/api/tokens", strings.NewReader(`{"name":"Dev","product_ids":["`+mine.ID+`"]}`))
	tokReq.Header.Set("X-Auth-Token", "test-admin-secret")
	tokReq.Header.Set("Content-Type", "application/json")
	tokW := httptest.NewRecorder()
	router.ServeHTTP(tokW, tokReq)
	var tokEnv struct {
		Data struct {
			Token struct {
				Token string `json:"token"`
			} `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(tokW.Body.Bytes(), &tokEnv); err != nil || tokEnv.Data.Token.Token == "" {
		t.Fatalf("create personal token: %s", tokW.Body.String())
	}
	personalSess := connectMCP(tokEnv.Data.Token.Token)

	var adminIssues, personalIssues struct {
		Items []struct {
			ID        string `json:"id"`
			ProductID string `json:"product_id"`
		} `json:"items"`
	}
	callOK(adminSess, "aota_list_detected_issues", nil, &adminIssues)
	callOK(personalSess, "aota_list_detected_issues", nil, &personalIssues)
	theirIssueID := ""
	for _, it := range adminIssues.Items {
		if it.ProductID == theirs.ID {
			theirIssueID = it.ID
		}
	}
	if theirIssueID == "" {
		t.Fatalf("expected admin to see theirs upload mismatch issue in %+v", adminIssues.Items)
	}
	for _, it := range personalIssues.Items {
		if it.ProductID == theirs.ID || it.ID == theirIssueID {
			t.Fatalf("personal token leaked theirs issue: %+v", personalIssues.Items)
		}
	}
	// Personal token attempting to prepare/dismiss theirs issue must fail.
	unauthPrep, err := personalSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_prepare_issue_report", Arguments: map[string]any{"issue_id": theirIssueID}})
	if err != nil || !unauthPrep.IsError {
		t.Fatalf("personal token must not access theirs issue: res=%+v err=%v", unauthPrep, err)
	}

	// 7. `aota_prepare_issue_report` + `aota_report_issue` confirm guard + fallback URL mode (no AOTA_GITHUB_TOKEN).
	var prep struct {
		Draft           issuereport.Draft `json:"draft"`
		ConfirmValue    string            `json:"confirm_value"`
		ServerCanSubmit bool              `json:"server_can_submit"`
	}
	callOK(personalSess, "aota_prepare_issue_report", map[string]any{"issue_id": mineUploadIssueID}, &prep)
	if prep.ConfirmValue != mineUploadIssueID || prep.ServerCanSubmit {
		t.Fatalf("unexpected prepare result: %+v", prep)
	}
	badConfirm, err := personalSess.CallTool(t.Context(), &mcp.CallToolParams{Name: "aota_report_issue", Arguments: map[string]any{"issue_id": mineUploadIssueID, "confirm": "wrong"}})
	if err != nil || !badConfirm.IsError {
		t.Fatalf("expected confirm guard rejection: res=%+v err=%v", badConfirm, err)
	}
	var manualReport struct {
		Submitted         bool   `json:"submitted"`
		Method            string `json:"method"`
		GitHubNewIssueURL string `json:"github_new_issue_url"`
		CLIReportCommand  string `json:"cli_report_command"`
	}
	callOK(personalSess, "aota_report_issue", map[string]any{"issue_id": mineUploadIssueID, "confirm": mineUploadIssueID}, &manualReport)
	if manualReport.Submitted || manualReport.Method != "url_or_cli" || !strings.Contains(manualReport.GitHubNewIssueURL, "github.com/Ahua9527/AOTA/issues/new?") {
		t.Fatalf("unexpected fallback report result: %+v", manualReport)
	}

	// 8. When AOTA_GITHUB_TOKEN is set on server, `aota_report_issue` submits directly and marks issue reported.
	cfg.Server.GitHubToken = "ghp_server_submit_token_12345"
	var apiReport struct {
		Submitted   bool   `json:"submitted"`
		Method      string `json:"method"`
		IssueNumber int    `json:"issue_number"`
		IssueURL    string `json:"issue_url"`
	}
	callOK(personalSess, "aota_report_issue", map[string]any{
		"issue_id": mineUploadIssueID,
		"confirm":  mineUploadIssueID,
		"note":     "user confirmed with personal token ffp_private_abc123",
	}, &apiReport)
	if !apiReport.Submitted || apiReport.Method != "api" || apiReport.IssueNumber != 77 || apiReport.IssueURL != "https://github.com/Ahua9527/AOTA/issues/77" {
		t.Fatalf("unexpected direct API report result: %+v", apiReport)
	}
	if strings.Contains(receivedGHBody, "ffp_private_abc123") || strings.Contains(receivedGHBody, "test-admin-secret") || strings.Contains(receivedGHBody, "ghp_server_submit_token_12345") {
		t.Fatalf("submitted GitHub issue leaked secret:\n%s", receivedGHBody)
	}
	// Re-reporting an already reported issue returns already_reported=true instead of filing a duplicate.
	var dupReport struct {
		Submitted       bool   `json:"submitted"`
		AlreadyReported bool   `json:"already_reported"`
		IssueURL        string `json:"issue_url"`
	}
	callOK(personalSess, "aota_report_issue", map[string]any{"issue_id": mineUploadIssueID, "confirm": mineUploadIssueID}, &dupReport)
	if dupReport.Submitted || !dupReport.AlreadyReported || dupReport.IssueURL != "https://github.com/Ahua9527/AOTA/issues/77" {
		t.Fatalf("expected already_reported guard in MCP, got: %+v", dupReport)
	}

	// 9. Dismiss remaining publish issue and verify `aota_inspect_product` becomes clean again.
	var dismissed struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	callOK(adminSess, "aota_dismiss_detected_issue", map[string]any{"issue_id": fb.IssueID}, &dismissed)
	if dismissed.Status != issuereport.StatusDismissed {
		t.Fatalf("unexpected dismiss status: %+v", dismissed)
	}
	var cleanInspect struct {
		DetectedIssues []any `json:"detected_issues"`
	}
	callOK(adminSess, "aota_inspect_product", map[string]any{"product": "mine"}, &cleanInspect)
	if len(cleanInspect.DetectedIssues) != 0 {
		t.Fatalf("expected 0 open detected_issues after report + dismiss, got: %+v", cleanInspect.DetectedIssues)
	}
}
