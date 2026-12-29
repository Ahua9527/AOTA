package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

const adHocIssueConfirmToken = "confirm-github-issue"

type mcpListDetectedIssuesInput struct {
	Product   string `json:"product,omitempty" jsonschema:"Optional product ID or slug to filter issues"`
	Operation string `json:"operation,omitempty" jsonschema:"Optional operation filter: upload, publish, product_create, variant_create, or resign"`
	Status    string `json:"status,omitempty" jsonschema:"Status filter: open (default), reported, dismissed, or all"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum number of issues to return, 1-100 (default 20)"`
}

type mcpDetectedIssueItem struct {
	ID                string    `json:"id"`
	Source            string    `json:"source"`
	Operation         string    `json:"operation"`
	Category          string    `json:"category"`
	Severity          string    `json:"severity"`
	ErrorCode         string    `json:"error_code,omitempty"`
	ErrorMessage      string    `json:"error_message"`
	Summary           string    `json:"summary"`
	SuggestedTitle    string    `json:"suggested_title"`
	Labels            []string  `json:"labels,omitempty"`
	ProductID         string    `json:"product_id,omitempty"`
	VariantID         string    `json:"variant_id,omitempty"`
	ReleaseID         string    `json:"release_id,omitempty"`
	Occurrences       int       `json:"occurrences"`
	Status            string    `json:"status"`
	ReportedURL       string    `json:"reported_url,omitempty"`
	GitHubRepo        string    `json:"github_repo"`
	GitHubNewIssueURL string    `json:"github_new_issue_url"`
	LastSeenAt        time.Time `json:"last_seen_at"`
}

type mcpListDetectedIssuesOutput struct {
	Items            []mcpDetectedIssueItem `json:"items"`
	Total            int64                  `json:"total"`
	GitHubRepo       string                 `json:"github_repo"`
	AgentInstruction string                 `json:"agent_instruction,omitempty"`
}

type mcpPrepareIssueReportInput struct {
	IssueID   string   `json:"issue_id,omitempty" jsonschema:"Detected issue ID (iss_...) to build a report from. Omit to prepare an ad-hoc report using operation and summary"`
	Product   string   `json:"product,omitempty" jsonschema:"Optional product ID or slug for ad-hoc issue context"`
	Operation string   `json:"operation,omitempty" jsonschema:"Operation for an ad-hoc report: upload, publish, product_create, variant_create, or resign"`
	Summary   string   `json:"summary,omitempty" jsonschema:"Short problem summary for an ad-hoc report when issue_id is omitted"`
	Details   string   `json:"details,omitempty" jsonschema:"Additional sanitized error details for an ad-hoc report"`
	Title     string   `json:"title,omitempty" jsonschema:"Optional custom GitHub issue title"`
	Note      string   `json:"note,omitempty" jsonschema:"Optional extra context from the user to include in the report"`
	Labels    []string `json:"labels,omitempty" jsonschema:"Optional GitHub labels override"`
	Repo      string   `json:"repo,omitempty" jsonschema:"Optional GitHub owner/repo override (default: Ahua9527/AOTA)"`
}

type mcpPrepareIssueReportOutput struct {
	Draft            issuereport.Draft `json:"draft"`
	ConfirmValue     string            `json:"confirm_value"`
	ServerCanSubmit  bool              `json:"server_can_submit"`
	CLIReportCommand string            `json:"cli_report_command,omitempty"`
	AgentInstruction string            `json:"agent_instruction"`
}

type mcpReportIssueInput struct {
	IssueID   string   `json:"issue_id,omitempty" jsonschema:"Detected issue ID (iss_...) to report. Omit to submit an ad-hoc report with operation and summary"`
	Confirm   string   `json:"confirm" jsonschema:"Required confirmation after the user explicitly approves filing a GitHub issue: repeat issue_id (iss_...) for a detected issue, or pass \"confirm-github-issue\" for an ad-hoc issue"`
	Product   string   `json:"product,omitempty" jsonschema:"Optional product ID or slug for ad-hoc issue context"`
	Operation string   `json:"operation,omitempty" jsonschema:"Operation for an ad-hoc report: upload, publish, product_create, variant_create, or resign"`
	Summary   string   `json:"summary,omitempty" jsonschema:"Short problem summary for an ad-hoc report when issue_id is omitted"`
	Details   string   `json:"details,omitempty" jsonschema:"Additional error details for an ad-hoc report"`
	Title     string   `json:"title,omitempty" jsonschema:"Optional custom GitHub issue title"`
	Note      string   `json:"note,omitempty" jsonschema:"Optional extra context from the user"`
	Labels    []string `json:"labels,omitempty" jsonschema:"Optional GitHub labels override"`
	Repo      string   `json:"repo,omitempty" jsonschema:"Optional GitHub owner/repo override (default: Ahua9527/AOTA)"`
}

type mcpReportIssueOutput struct {
	Submitted         bool              `json:"submitted"`
	AlreadyReported   bool              `json:"already_reported,omitempty"`
	Method            string            `json:"method"` // "api", "url_or_cli", or "already_reported"
	Repo              string            `json:"repo"`
	IssueID           string            `json:"issue_id,omitempty"`
	IssueNumber       int               `json:"issue_number,omitempty"`
	IssueURL          string            `json:"issue_url,omitempty"`
	GitHubNewIssueURL string            `json:"github_new_issue_url"`
	CLIReportCommand  string            `json:"cli_report_command,omitempty"`
	Draft             issuereport.Draft `json:"draft"`
	AgentInstruction  string            `json:"agent_instruction"`
}

type mcpDismissDetectedIssueInput struct {
	IssueID string `json:"issue_id" jsonschema:"Detected issue ID (iss_...) to dismiss when the user declines reporting it"`
}

type mcpDismissDetectedIssueOutput struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func (t *mcpProductTools) registerIssueTools(srv *mcp.Server, readOnly *mcp.ToolAnnotations) {
	srv.AddReceivingMiddleware(t.issueDetectionMiddleware())
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "aota_list_detected_issues",
		Description: "List issues automatically detected during product creation, variant setup, uploads, publishing, or re-signing. Use this to review recent problems and ask the user whether to report them to GitHub.",
		Annotations: readOnly,
	}, t.listDetectedIssues)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "aota_prepare_issue_report",
		Description: "Preview a sanitized GitHub issue draft (title, markdown body, labels, and pre-filled GitHub new-issue URL) for a detected or ad-hoc issue without submitting anything.",
		Annotations: readOnly,
	}, t.prepareIssueReport)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "aota_report_issue",
		Description: "Report a sanitized AOTA issue to GitHub Issues ONLY after the user has explicitly approved reporting it. Requires confirm matching issue_id (or \"confirm-github-issue\" for ad-hoc reports). Submits directly when AOTA_GITHUB_TOKEN is configured on the server; otherwise returns a pre-filled GitHub URL and CLI report command.",
	}, t.reportIssue)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "aota_dismiss_detected_issue",
		Description: "Dismiss an auto-detected issue when the user chooses not to report it to GitHub.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true},
	}, t.dismissDetectedIssue)
}

func (t *mcpProductTools) issueDetectionMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if err != nil || method != "tools/call" {
				return res, err
			}
			callReq, okReq := req.(*mcp.CallToolRequest)
			callRes, okRes := res.(*mcp.CallToolResult)
			if !okReq || !okRes || callReq == nil || callReq.Params == nil || callRes == nil || !callRes.IsError {
				return res, err
			}
			toolName := callReq.Params.Name
			if issuereport.OperationForMCPTool(toolName) == "" {
				return res, err
			}
			errMsg := extractMCPTextContent(callRes.Content)
			if errMsg == "" {
				return res, err
			}

			principal, pErr := t.requestPrincipal(ctx)
			if pErr != nil {
				return res, err
			}

			db := t.db.WithContext(ctx)
			op := issuereport.OperationForMCPTool(toolName)
			productID, variantID, releaseID, extraCtx := t.extractMCPCallContext(db, principal, toolName, callReq.Params.Arguments)
			var relatedIDs []string
			if productID != "" {
				if openItems, _, listErr := listDetectedIssuesForPrincipal(db, t.cfg, principal, detectedIssueFilter{
					ProductID: productID,
					Status:    issuereport.StatusOpen,
					Limit:     5,
					SkipCount: true,
				}); listErr == nil {
					for _, it := range openItems {
						relatedIDs = append(relatedIDs, it.ID)
						if it.Operation != op && extraCtx != nil && extraCtx["related_open_issue"] == "" {
							extraCtx["related_open_issue"] = it.ID + ": " + it.Summary
						}
					}
				}
			}

			rec, recorded := recordServerDetectedIssue(db, t.cfg, detectedIssueInput{
				Source:       "mcp",
				ToolName:     toolName,
				Message:      errMsg,
				ProductID:    productID,
				VariantID:    variantID,
				ReleaseID:    releaseID,
				OwnerTokenID: principal.TokenID,
				HasRelated:   len(relatedIDs) > 0,
				Context:      extraCtx,
			})
			if !recorded {
				return res, err
			}

			filteredRelated := make([]string, 0, len(relatedIDs))
			for _, id := range relatedIDs {
				if id != rec.ID {
					filteredRelated = append(filteredRelated, id)
				}
			}
			fb := issuereport.BuildFeedback(rec, t.cfg.GetGitHubIssueRepo(), true, filteredRelated)
			if callRes.Meta == nil {
				callRes.Meta = mcp.Meta{}
			}
			callRes.Meta["aota_issue_report"] = fb
			if rawFB, mErr := json.MarshalIndent(fb, "", "  "); mErr == nil {
				callRes.Content = append(callRes.Content, &mcp.TextContent{
					Text: "[AOTA_DETECTED_ISSUE]\n" + string(rawFB),
				})
			}
			return callRes, nil
		}
	}
}

func extractMCPTextContent(contents []mcp.Content) string {
	var parts []string
	for _, c := range contents {
		if tc, ok := c.(*mcp.TextContent); ok && strings.TrimSpace(tc.Text) != "" {
			parts = append(parts, strings.TrimSpace(tc.Text))
		}
	}
	return strings.Join(parts, "\n")
}

func (t *mcpProductTools) extractMCPCallContext(db *gorm.DB, principal *middleware.Principal, toolName string, rawArgs json.RawMessage) (productID, variantID, releaseID string, extra map[string]string) {
	extra = map[string]string{"mcp_tool": toolName}
	if len(rawArgs) == 0 {
		return "", "", "", extra
	}
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", "", "", extra
	}
	strArg := func(k string) string {
		if v, ok := args[k]; ok {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	for _, k := range []string{"platform", "arch", "installer_type"} {
		if v := strArg(k); v != "" {
			extra[k] = v
		}
	}
	if pRef := strArg("product"); pRef != "" {
		if p, err := t.product(db, principal, pRef); err == nil {
			productID = p.ID
			extra["product_slug"] = p.Slug
		}
	}
	if vRef := strArg("variant"); vRef != "" {
		if v, err := t.variant(db, principal, vRef); err == nil {
			variantID = v.ID
			if productID == "" {
				productID = v.ProductID
			}
			extra["platform"] = v.Platform
		}
	}
	if rRef := strArg("release"); rRef != "" {
		if r, err := t.release(db, principal, rRef); err == nil {
			releaseID = r.ID
			if variantID == "" {
				variantID = r.VariantID
			}
			var v store.Variant
			if productID == "" && db.Select("product_id, platform").Where("id = ?", r.VariantID).First(&v).Error == nil && principal.CanAccessProduct(v.ProductID) {
				productID = v.ProductID
				extra["platform"] = v.Platform
			}
		}
	}
	return productID, variantID, releaseID, extra
}

func detectedIssueItemWithRepo(rec issuereport.Record, resolvedRepo string) mcpDetectedIssueItem {
	draft := buildStoredIssueDraft(rec, resolvedRepo)
	return mcpDetectedIssueItem{
		ID:                rec.ID,
		Source:            rec.Source,
		Operation:         rec.Operation,
		Category:          rec.Category,
		Severity:          rec.Severity,
		ErrorCode:         rec.ErrorCode,
		ErrorMessage:      rec.ErrorMessage,
		Summary:           rec.Summary,
		SuggestedTitle:    draft.Title,
		Labels:            draft.Labels,
		ProductID:         rec.ProductID,
		VariantID:         rec.VariantID,
		ReleaseID:         rec.ReleaseID,
		Occurrences:       rec.Occurrences,
		Status:            rec.Status,
		ReportedURL:       rec.ReportedURL,
		GitHubRepo:        draft.Repo,
		GitHubNewIssueURL: draft.GitHubNewIssueURL,
		LastSeenAt:        rec.LastSeenAt,
	}
}

func (t *mcpProductTools) listDetectedIssues(ctx context.Context, _ *mcp.CallToolRequest, in mcpListDetectedIssuesInput) (*mcp.CallToolResult, mcpListDetectedIssuesOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpListDetectedIssuesOutput{}, err
	}
	db := t.db.WithContext(ctx)
	productID := ""
	if strings.TrimSpace(in.Product) != "" {
		p, err := t.product(db, principal, in.Product)
		if err != nil {
			return nil, mcpListDetectedIssuesOutput{}, err
		}
		productID = p.ID
	}
	limit := in.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return nil, mcpListDetectedIssuesOutput{}, errors.New("limit must be 1-100")
	}
	items, total, err := listDetectedIssuesForPrincipal(db, t.cfg, principal, detectedIssueFilter{
		ProductID: productID,
		Operation: in.Operation,
		Status:    in.Status,
		Limit:     limit,
	})
	if err != nil {
		return nil, mcpListDetectedIssuesOutput{}, err
	}
	resolvedRepo := issuereport.ResolveRepo(t.cfg.GetGitHubIssueRepo())
	out := mcpListDetectedIssuesOutput{
		Items:      make([]mcpDetectedIssueItem, 0, len(items)),
		Total:      total,
		GitHubRepo: t.cfg.GetGitHubIssueRepo(),
	}
	openCount := 0
	for _, rec := range items {
		out.Items = append(out.Items, detectedIssueItemWithRepo(rec, resolvedRepo))
		if rec.Status == issuereport.StatusOpen {
			openCount++
		}
	}
	if openCount > 0 {
		out.AgentInstruction = fmt.Sprintf(
			"Found %d open auto-detected issue(s). Summarize them for the user and ask whether they want to report any to GitHub (%s). Never call aota_report_issue without explicit user approval.",
			openCount, out.GitHubRepo,
		)
	}
	return nil, out, nil
}

func (t *mcpProductTools) resolveDraftForMCP(db *gorm.DB, principal *middleware.Principal, issueID, productRef, operation, summary, details, title, note, repo string, labels []string) (issuereport.Record, issuereport.Draft, string, error) {
	hints := serverRedactionHints(db, t.cfg)
	targetRepo := t.cfg.GetGitHubIssueRepo()
	if strings.TrimSpace(repo) != "" {
		norm, err := issuereport.NormalizeRepo(repo)
		if err != nil {
			return issuereport.Record{}, issuereport.Draft{}, "", err
		}
		targetRepo = norm
	}

	var rec issuereport.Record
	confirmVal := adHocIssueConfirmToken
	if id := strings.TrimSpace(issueID); id != "" {
		var err error
		rec, err = getDetectedIssueForPrincipal(db, t.cfg, principal, id)
		if err != nil {
			return issuereport.Record{}, issuereport.Draft{}, "", err
		}
		confirmVal = rec.ID
	} else {
		sum := strings.TrimSpace(summary)
		if sum == "" {
			return issuereport.Record{}, issuereport.Draft{}, "", errors.New("specify issue_id or provide summary for an ad-hoc report")
		}
		op := strings.ToLower(strings.TrimSpace(operation))
		if op == "" {
			op = issuereport.OperationUpload
		}
		extra := map[string]string{}
		if strings.TrimSpace(productRef) != "" {
			p, err := t.product(db, principal, productRef)
			if err != nil {
				return issuereport.Record{}, issuereport.Draft{}, "", err
			}
			extra["product_slug"] = p.Slug
		}
		msg := sum
		if d := strings.TrimSpace(details); d != "" {
			msg += "\n\n" + d
		}
		cls := issuereport.Classification{
			Reportable: true,
			Category:   "user_reported",
			Severity:   "medium",
			Labels:     []string{"bug", "agent-reported"},
		}
		rec = issuereport.BuildRecord("mcp", op, cls, "", msg, hints, extra)
		rec.ID = ""
	}
	draft := issuereport.BuildDraft(rec, targetRepo, title, note, labels, hints)
	return rec, draft, confirmVal, nil
}

func (t *mcpProductTools) prepareIssueReport(ctx context.Context, _ *mcp.CallToolRequest, in mcpPrepareIssueReportInput) (*mcp.CallToolResult, mcpPrepareIssueReportOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpPrepareIssueReportOutput{}, err
	}
	db := t.db.WithContext(ctx)
	rec, draft, confirmVal, err := t.resolveDraftForMCP(db, principal, in.IssueID, in.Product, in.Operation, in.Summary, in.Details, in.Title, in.Note, in.Repo, in.Labels)
	if err != nil {
		return nil, mcpPrepareIssueReportOutput{}, err
	}
	cliCmd := ""
	if rec.ID != "" {
		cliCmd = fmt.Sprintf("aota issue report %s --yes --json", rec.ID)
	}
	canSubmit := strings.TrimSpace(t.cfg.Server.GitHubToken) != ""
	out := mcpPrepareIssueReportOutput{
		Draft:            draft,
		ConfirmValue:     confirmVal,
		ServerCanSubmit:  canSubmit,
		CLIReportCommand: cliCmd,
		AgentInstruction: fmt.Sprintf(
			"Show the sanitized title and summary to the user and ask for explicit approval before reporting to GitHub (%s). Only after the user approves, call aota_report_issue with confirm=%q (or run `%s`, or give the user github_new_issue_url).",
			draft.Repo, confirmVal, coalesceFirstNonEmpty(cliCmd, "aota issue report --yes --json"),
		),
	}
	return nil, out, nil
}

func (t *mcpProductTools) reportIssue(ctx context.Context, _ *mcp.CallToolRequest, in mcpReportIssueInput) (*mcp.CallToolResult, mcpReportIssueOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpReportIssueOutput{}, err
	}
	db := t.db.WithContext(ctx)
	rec, draft, wantConfirm, err := t.resolveDraftForMCP(db, principal, in.IssueID, in.Product, in.Operation, in.Summary, in.Details, in.Title, in.Note, in.Repo, in.Labels)
	if err != nil {
		return nil, mcpReportIssueOutput{}, err
	}
	if strings.TrimSpace(in.Confirm) != wantConfirm {
		return nil, mcpReportIssueOutput{}, fmt.Errorf("confirm must exactly equal %q; ask the user for explicit approval before reporting an issue to GitHub", wantConfirm)
	}
	cliCmd := ""
	if rec.ID != "" {
		cliCmd = fmt.Sprintf("aota issue report %s --yes --json", rec.ID)
	}
	if rec.Status == issuereport.StatusReported && strings.TrimSpace(rec.ReportedURL) != "" {
		return nil, mcpReportIssueOutput{
			Submitted:         false,
			AlreadyReported:   true,
			Method:            "already_reported",
			Repo:              draft.Repo,
			IssueID:           rec.ID,
			IssueURL:          rec.ReportedURL,
			GitHubNewIssueURL: draft.GitHubNewIssueURL,
			CLIReportCommand:  cliCmd,
			Draft:             draft,
			AgentInstruction:  fmt.Sprintf("This detected issue (%s) was already reported at %s. Share the existing GitHub issue URL with the user instead of filing a duplicate.", rec.ID, rec.ReportedURL),
		}, nil
	}
	if tok := strings.TrimSpace(t.cfg.Server.GitHubToken); tok != "" {
		res, err := issuereport.SubmitViaGitHubAPI(ctx, &http.Client{Timeout: 30 * time.Second}, "", tok, "aota-mcp", draft)
		if err != nil {
			return nil, mcpReportIssueOutput{}, err
		}
		if rec.ID != "" {
			_, _ = updateDetectedIssueStatusForPrincipal(db, principal, rec.ID, issuereport.StatusReported, res.IssueURL)
		}
		return nil, mcpReportIssueOutput{
			Submitted:         true,
			Method:            res.Method,
			Repo:              res.Repo,
			IssueID:           rec.ID,
			IssueNumber:       res.IssueNumber,
			IssueURL:          res.IssueURL,
			GitHubNewIssueURL: draft.GitHubNewIssueURL,
			CLIReportCommand:  cliCmd,
			Draft:             draft,
			AgentInstruction:  fmt.Sprintf("GitHub issue #%d has been created at %s. Share the issue URL with the user.", res.IssueNumber, res.IssueURL),
		}, nil
	}

	instr := fmt.Sprintf(
		"The AOTA server does not have AOTA_GITHUB_TOKEN configured to submit directly. Because the user has approved reporting this issue, either run `%s` on the build host (which uses local GITHUB_TOKEN/gh CLI if available) or share github_new_issue_url so the user can submit it in one click.",
		coalesceFirstNonEmpty(cliCmd, "aota issue report --yes --json"),
	)
	return nil, mcpReportIssueOutput{
		Submitted:         false,
		Method:            "url_or_cli",
		Repo:              draft.Repo,
		IssueID:           rec.ID,
		GitHubNewIssueURL: draft.GitHubNewIssueURL,
		CLIReportCommand:  cliCmd,
		Draft:             draft,
		AgentInstruction:  instr,
	}, nil
}

func (t *mcpProductTools) dismissDetectedIssue(ctx context.Context, _ *mcp.CallToolRequest, in mcpDismissDetectedIssueInput) (*mcp.CallToolResult, mcpDismissDetectedIssueOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpDismissDetectedIssueOutput{}, err
	}
	id := strings.TrimSpace(in.IssueID)
	if id == "" {
		return nil, mcpDismissDetectedIssueOutput{}, errors.New("issue_id is required")
	}
	rec, err := updateDetectedIssueStatusForPrincipal(t.db.WithContext(ctx), principal, id, issuereport.StatusDismissed, "")
	if err != nil {
		return nil, mcpDismissDetectedIssueOutput{}, err
	}
	return nil, mcpDismissDetectedIssueOutput{ID: rec.ID, Status: rec.Status}, nil
}
