package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/issuereport"
)

const maxLocalDetectedIssues = 20

type cliIssueContext struct {
	Operation     string
	ProductID     string
	VariantID     string
	ReleaseID     string
	Extra         map[string]string
	SavedFeedback *issuereport.Feedback
}

func (a *App) beginIssueWatch(operation string) {
	a.issueCtx = &cliIssueContext{
		Operation: operation,
		Extra:     map[string]string{},
	}
}

func (a *App) noteIssueContext(k, v string) {
	if a.issueCtx == nil {
		return
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	if a.issueCtx.Extra == nil {
		a.issueCtx.Extra = map[string]string{}
	}
	a.issueCtx.Extra[k] = v
}

func (a *App) redactionHints() issuereport.RedactionHints {
	hints := issuereport.RedactionHints{}
	addSecret := func(s string) {
		if t := strings.TrimSpace(s); len(t) >= 4 {
			hints.Secrets = append(hints.Secrets, t)
		}
	}
	addSecret(a.Global.Token)
	addSecret(os.Getenv("AOTA_TOKEN"))
	addSecret(os.Getenv("GITHUB_TOKEN"))
	addSecret(os.Getenv("GH_TOKEN"))
	if res, err := a.resolveConfig(); err == nil && res != nil {
		hints.ServerURL = res.Server
		hints.UploadURL = res.UploadServer
		addSecret(res.Token)
	} else {
		hints.ServerURL = firstNonEmpty(a.Global.Server, os.Getenv("AOTA_SERVER"), os.Getenv("AOTA_URL"))
		hints.UploadURL = firstNonEmpty(a.Global.UploadServer, os.Getenv("AOTA_UPLOAD_URL"))
	}
	return hints
}

func (a *App) detectedIssuesDir() (string, error) {
	cfgPath := strings.TrimSpace(a.Global.ConfigPath)
	if cfgPath == "" {
		if res, err := a.resolveConfig(); err == nil && res != nil && res.ConfigPath != "" {
			cfgPath = res.ConfigPath
		}
	}
	if cfgPath == "" {
		var err error
		if cfgPath, err = client.DefaultConfigPath(); err != nil {
			return "", err
		}
	}
	return filepath.Join(filepath.Dir(cfgPath), "detected-issues"), nil
}

func (a *App) detectAndRecordCLIIssue(code, msg string, statusCode, exitCode int, isUsageErr bool) *issuereport.Feedback {
	if a.issueCtx == nil || strings.TrimSpace(os.Getenv("AOTA_DISABLE_ISSUE_DETECTION")) == "1" {
		return nil
	}
	if a.issueCtx.SavedFeedback != nil {
		return a.issueCtx.SavedFeedback
	}
	cls := issuereport.ClassifyCLIError(a.issueCtx.Operation, code, msg, statusCode, exitCode, isUsageErr)
	if !cls.Reportable {
		return nil
	}
	hints := a.redactionHints()
	rec := issuereport.BuildRecord("cli", a.issueCtx.Operation, cls, code, msg, hints, a.issueCtx.Extra)
	rec.ProductID = a.issueCtx.ProductID
	rec.VariantID = a.issueCtx.VariantID
	rec.ReleaseID = a.issueCtx.ReleaseID
	rec.Version = a.Version
	if len(a.rawArgs) > 0 {
		rec.Command = issuereport.SanitizeCLIArgs(a.rawArgs, hints)
	}
	if saved, err := a.saveLocalDetectedIssue(rec); err == nil {
		rec = saved
	}
	fb := issuereport.BuildFeedback(rec, issuereport.ResolveRepo(""), false, nil)
	a.issueCtx.SavedFeedback = &fb
	return &fb
}

func (a *App) loadLocalDetectedIssues() ([]issuereport.Record, error) {
	dir, err := a.detectedIssuesDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	records := make([]issuereport.Record, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var rec issuereport.Record
		if json.Unmarshal(raw, &rec) == nil && rec.ID != "" {
			records = append(records, rec)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].LastSeenAt.After(records[j].LastSeenAt)
	})
	return records, nil
}

func (a *App) writeLocalDetectedIssue(dir string, rec issuereport.Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(dir, rec.ID+".json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (a *App) saveLocalDetectedIssue(rec issuereport.Record) (issuereport.Record, error) {
	dir, err := a.detectedIssuesDir()
	if err != nil {
		return rec, err
	}
	existing, _ := a.loadLocalDetectedIssues()
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	for _, item := range existing {
		if item.Status == issuereport.StatusOpen && item.Fingerprint == rec.Fingerprint && item.LastSeenAt.After(cutoff) {
			item.Occurrences++
			item.LastSeenAt = rec.LastSeenAt
			if rec.ErrorMessage != "" {
				item.ErrorMessage = rec.ErrorMessage
			}
			if len(rec.Context) > 0 {
				item.Context = rec.Context
			}
			if rec.Command != "" {
				item.Command = rec.Command
			}
			if err := a.writeLocalDetectedIssue(dir, item); err != nil {
				return rec, err
			}
			return item, nil
		}
	}
	if err := a.writeLocalDetectedIssue(dir, rec); err != nil {
		return rec, err
	}
	// Prune oldest records past maxLocalDetectedIssues.
	all, err := a.loadLocalDetectedIssues()
	if err == nil && len(all) > maxLocalDetectedIssues {
		for _, old := range all[maxLocalDetectedIssues:] {
			_ = os.Remove(filepath.Join(dir, old.ID+".json"))
		}
	}
	return rec, nil
}

func isSafeLocalIssueID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (a *App) getLocalDetectedIssue(id string) (issuereport.Record, bool, error) {
	dir, err := a.detectedIssuesDir()
	if err != nil {
		return issuereport.Record{}, false, err
	}
	cleanID := strings.TrimSpace(id)
	if !isSafeLocalIssueID(cleanID) {
		return issuereport.Record{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, cleanID+".json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return issuereport.Record{}, false, nil
		}
		return issuereport.Record{}, false, err
	}
	var rec issuereport.Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return issuereport.Record{}, false, err
	}
	return rec, true, nil
}

func (a *App) updateLocalDetectedIssue(rec issuereport.Record) error {
	dir, err := a.detectedIssuesDir()
	if err != nil {
		return err
	}
	return a.writeLocalDetectedIssue(dir, rec)
}

func (a *App) runIssue(ctx context.Context, args []string) error {
	return a.dispatch(args, "issue", "aota issue <list|show|report|dismiss> [flags]", map[string]func([]string) error{
		"list":    func(r []string) error { return a.runIssueList(ctx, r) },
		"ls":      func(r []string) error { return a.runIssueList(ctx, r) },
		"show":    func(r []string) error { return a.runIssueShow(ctx, r) },
		"get":     func(r []string) error { return a.runIssueShow(ctx, r) },
		"report":  func(r []string) error { return a.runIssueReport(ctx, r) },
		"submit":  func(r []string) error { return a.runIssueReport(ctx, r) },
		"dismiss": func(r []string) error { return a.runIssueDismiss(ctx, r) },
		"clear":   func(r []string) error { return a.runIssueDismiss(ctx, r) },
	})
}

func (a *App) runIssueList(ctx context.Context, args []string) error {
	const usage = "aota issue list [--status open|reported|dismissed|all] [--limit <n>] [--include-server] [--product <id|slug>] [--repo <owner/repo>] [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("issue list", flag.ContinueOnError)
	status := fs.String("status", issuereport.StatusOpen, "")
	limit := fs.Int("limit", 20, "")
	includeServer := fs.Bool("include-server", false, "")
	productRef := fs.String("product", "", "")
	repoFlag := fs.String("repo", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	normStatus := strings.ToLower(strings.TrimSpace(*status))
	switch normStatus {
	case "", issuereport.StatusOpen, issuereport.StatusReported, issuereport.StatusDismissed, "all":
	default:
		return &UsageError{Code: "INVALID_FLAGS", Message: "--status must be open, reported, dismissed, or all"}
	}
	if *limit < 1 || *limit > 100 {
		return &UsageError{Code: "INVALID_FLAGS", Message: "--limit must be 1-100"}
	}
	repo := issuereport.ResolveRepo("")
	if strings.TrimSpace(*repoFlag) != "" {
		normRepo, rErr := issuereport.NormalizeRepo(*repoFlag)
		if rErr != nil {
			return &UsageError{Code: "INVALID_FLAGS", Message: rErr.Error()}
		}
		repo = normRepo
	}

	type listedIssue struct {
		Record   issuereport.Record
		Location string
	}
	seen := map[string]bool{}
	var combined []listedIssue

	localRecs, err := a.loadLocalDetectedIssues()
	if err != nil {
		return err
	}
	for _, rec := range localRecs {
		if normStatus != "" && normStatus != "all" && rec.Status != normStatus {
			continue
		}
		if p := strings.TrimSpace(*productRef); p != "" && rec.ProductID != p && rec.Context["product"] != p && rec.Context["product_slug"] != p {
			continue
		}
		seen[rec.ID] = true
		combined = append(combined, listedIssue{Record: rec, Location: "local"})
	}
	if *includeServer {
		c, _, err := a.newClient(true)
		if err != nil {
			return err
		}
		srvList, err := c.ListDetectedIssues(ctx, client.ListDetectedIssuesOptions{
			Product: strings.TrimSpace(*productRef),
			Status:  normStatus,
			Limit:   *limit,
		})
		if err != nil {
			return err
		}
		if srvList.GitHubRepo != "" && strings.TrimSpace(*repoFlag) == "" {
			repo = srvList.GitHubRepo
		}
		for _, it := range srvList.Items {
			if seen[it.Issue.ID] {
				continue
			}
			seen[it.Issue.ID] = true
			combined = append(combined, listedIssue{Record: it.Issue, Location: "server"})
		}
	}
	sort.Slice(combined, func(i, j int) bool {
		return combined[i].Record.LastSeenAt.After(combined[j].Record.LastSeenAt)
	})
	if len(combined) > *limit {
		combined = combined[:*limit]
	}

	items := make([]map[string]any, 0, len(combined))
	rows := make([][]any, 0, len(combined))
	for _, entry := range combined {
		rec := entry.Record
		draft := issuereport.BuildDraft(rec, repo, "", "", nil, issuereport.RedactionHints{})
		items = append(items, map[string]any{
			"issue":                rec,
			"location":             entry.Location,
			"github_repo":          draft.Repo,
			"github_new_issue_url": draft.GitHubNewIssueURL,
			"report_command":       fmt.Sprintf("aota issue report %s --yes --json", rec.ID),
		})
		rows = append(rows, []any{
			rec.ID, entry.Location, rec.Operation, rec.Severity, rec.Status, rec.Occurrences,
			rec.LastSeenAt.Format("2006-01-02 15:04"), rec.Summary,
		})
	}
	return a.emitTable(
		map[string]any{"items": items, "total": len(items), "github_repo": repo},
		"No detected issues found.",
		"ISSUE ID\tLOC\tOPERATION\tSEVERITY\tSTATUS\tCOUNT\tLAST SEEN\tSUMMARY",
		rows,
		"%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s",
	)
}

func (a *App) loadIssueByIDOrLatest(ctx context.Context, id string) (rec issuereport.Record, fromServer bool, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		recs, err := a.loadLocalDetectedIssues()
		if err != nil {
			return issuereport.Record{}, false, err
		}
		for _, r := range recs {
			if r.Status == issuereport.StatusOpen {
				return r, false, nil
			}
		}
		return issuereport.Record{}, false, &client.APIError{StatusCode: 404, Code: "NO_DETECTED_ISSUES", Message: "no open locally detected issues found"}
	}
	if local, ok, err := a.getLocalDetectedIssue(id); err != nil {
		return issuereport.Record{}, false, err
	} else if ok {
		return local, false, nil
	}
	// Fallback: check the AOTA server if configured (bridges MCP/server issues -> CLI).
	if c, _, cErr := a.newClient(true); cErr == nil {
		if detail, gErr := c.GetDetectedIssue(ctx, id); gErr == nil {
			return detail.Issue, true, nil
		}
	}
	return issuereport.Record{}, false, &client.APIError{StatusCode: 404, Code: "ISSUE_NOT_FOUND", Message: fmt.Sprintf("detected issue %q not found locally or on server", id)}
}

func (a *App) runIssueShow(ctx context.Context, args []string) error {
	const usage = "aota issue show [<issue-id>] [--repo <owner/repo>] [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("issue show", flag.ContinueOnError)
	repoFlag := fs.String("repo", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}
	rec, fromServer, err := a.loadIssueByIDOrLatest(ctx, id)
	if err != nil {
		return err
	}
	repo, err := issuereport.NormalizeRepo(*repoFlag)
	if err != nil {
		return &UsageError{Code: "INVALID_FLAGS", Message: err.Error()}
	}
	if strings.TrimSpace(*repoFlag) == "" {
		repo = issuereport.ResolveRepo("")
	}
	draft := issuereport.BuildDraft(rec, repo, "", "", nil, a.redactionHints())
	loc := "local"
	if fromServer {
		loc = "server"
	}
	payload := map[string]any{
		"issue":          rec,
		"location":       loc,
		"draft":          draft,
		"report_command": fmt.Sprintf("aota issue report %s --yes --json", rec.ID),
	}
	if a.Global.JSON {
		a.writeJSON(payload)
		return nil
	}
	fmt.Fprintf(a.Stdout, "Issue ID:   %s (%s, %s)\nOperation:  %s | Category: %s | Severity: %s\nRepo:       %s\nTitle:      %s\nLabels:     %s\nNew URL:    %s\n\n%s\n",
		rec.ID, loc, rec.Status, rec.Operation, rec.Category, rec.Severity,
		draft.Repo, draft.Title, strings.Join(draft.Labels, ", "), draft.GitHubNewIssueURL, draft.Body)
	return nil
}

func (a *App) runIssueReport(ctx context.Context, args []string) error {
	const usage = "aota issue report [<issue-id>] [--yes] [--force] [--dry-run] [--method auto|api|gh|url] [--title <title>] [--note <text>] [--labels <csv>] [--repo <owner/repo>] [--github-token-file <path|->] [--operation <op>] [--summary <text>] [--details <text>] [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("issue report", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "")
	force := fs.Bool("force", false, "")
	dryRun := fs.Bool("dry-run", false, "")
	method := fs.String("method", "auto", "")
	title := fs.String("title", "", "")
	note := fs.String("note", "", "")
	labelsRaw := fs.String("labels", "", "")
	repoFlag := fs.String("repo", "", "")
	tokenFile := fs.String("github-token-file", "", "")
	operation := fs.String("operation", "", "")
	summary := fs.String("summary", "", "")
	details := fs.String("details", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	normMethod := strings.ToLower(strings.TrimSpace(*method))
	switch normMethod {
	case "", "auto", "api", "gh", "url":
		if normMethod == "" {
			normMethod = "auto"
		}
	default:
		return &UsageError{Code: "INVALID_FLAGS", Message: "--method must be auto, api, gh, or url"}
	}
	repo := issuereport.ResolveRepo("")
	if strings.TrimSpace(*repoFlag) != "" {
		normRepo, rErr := issuereport.NormalizeRepo(*repoFlag)
		if rErr != nil {
			return &UsageError{Code: "INVALID_FLAGS", Message: rErr.Error()}
		}
		repo = normRepo
	}

	hints := a.redactionHints()
	var rec issuereport.Record
	var fromServer, hasStoredRecord bool
	if len(pos) == 1 || strings.TrimSpace(*summary) == "" {
		id := ""
		if len(pos) == 1 {
			id = pos[0]
		}
		rec, fromServer, err = a.loadIssueByIDOrLatest(ctx, id)
		if err != nil {
			return err
		}
		hasStoredRecord = true
	} else {
		op := strings.ToLower(strings.TrimSpace(*operation))
		if op == "" {
			op = issuereport.OperationUpload
		}
		msg := strings.TrimSpace(*summary)
		if d := strings.TrimSpace(*details); d != "" {
			msg += "\n\n" + d
		}
		cls := issuereport.Classification{
			Reportable: true,
			Category:   "user_reported",
			Severity:   "medium",
			Labels:     []string{"bug", "agent-reported"},
		}
		rec = issuereport.BuildRecord("cli", op, cls, "", msg, hints, nil)
		rec.ID = ""
		rec.Version = a.Version
	}

	var labelOverrides []string
	for _, part := range strings.Split(*labelsRaw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			labelOverrides = append(labelOverrides, t)
		}
	}
	draft := issuereport.BuildDraft(rec, repo, *title, *note, labelOverrides, hints)

	if *dryRun {
		payload := map[string]any{
			"dry_run":              true,
			"submitted":            false,
			"method":               normMethod,
			"draft":                draft,
			"github_new_issue_url": draft.GitHubNewIssueURL,
		}
		return a.emit(payload, "[dry-run] Would report issue to %s\nTitle: %s\nURL:   %s\n", draft.Repo, draft.Title, draft.GitHubNewIssueURL)
	}

	if normMethod == "url" {
		payload := map[string]any{
			"submitted":            false,
			"method":               "url",
			"repo":                 draft.Repo,
			"issue_id":             draft.IssueID,
			"title":                draft.Title,
			"issue_url":            draft.GitHubNewIssueURL,
			"github_new_issue_url": draft.GitHubNewIssueURL,
			"draft":                draft,
		}
		return a.emit(payload, "Open this pre-filled URL to submit the GitHub issue:\n%s\n", draft.GitHubNewIssueURL)
	}

	if !*yes {
		return &UsageError{
			Code:    "CONFIRMATION_REQUIRED",
			Message: "submitting a GitHub issue requires --yes after asking the user for approval (use --dry-run or --method url to preview)",
		}
	}

	if hasStoredRecord && !*force && rec.Status == issuereport.StatusReported && strings.TrimSpace(rec.ReportedURL) != "" {
		payload := map[string]any{
			"submitted":            false,
			"already_reported":     true,
			"method":               "already_reported",
			"repo":                 draft.Repo,
			"issue_id":             rec.ID,
			"issue_url":            rec.ReportedURL,
			"github_new_issue_url": draft.GitHubNewIssueURL,
			"title":                draft.Title,
		}
		return a.emit(payload, "Issue %s was already reported: %s (pass --force to submit a new issue)\n", rec.ID, rec.ReportedURL)
	}

	ghToken, err := a.resolveGitHubToken(*tokenFile)
	if err != nil {
		return err
	}

	var submitRes *issuereport.SubmitResult
	switch normMethod {
	case "api":
		if ghToken == "" {
			return &UsageError{Code: "MISSING_GITHUB_TOKEN", Message: "--method api requires GITHUB_TOKEN, GH_TOKEN, or --github-token-file"}
		}
		submitRes, err = issuereport.SubmitViaGitHubAPI(ctx, &http.Client{Timeout: 30 * time.Second}, a.issueGitHubAPIBase, ghToken, "aota-cli/"+a.Version, draft)
		if err != nil {
			return err
		}
	case "gh":
		submitRes, err = a.submitViaGHCLI(ctx, draft)
		if err != nil {
			return err
		}
	case "auto":
		if ghToken != "" {
			submitRes, err = issuereport.SubmitViaGitHubAPI(ctx, &http.Client{Timeout: 30 * time.Second}, a.issueGitHubAPIBase, ghToken, "aota-cli/"+a.Version, draft)
			if err != nil {
				return err
			}
		} else if res, ghErr := a.submitViaGHCLI(ctx, draft); ghErr == nil {
			submitRes = res
		} else {
			submitRes = &issuereport.SubmitResult{
				Submitted: false,
				Method:    "url",
				Repo:      draft.Repo,
				IssueURL:  draft.GitHubNewIssueURL,
				Title:     draft.Title,
				IssueID:   draft.IssueID,
			}
		}
	}

	if submitRes.Submitted && hasStoredRecord {
		rec.Status = issuereport.StatusReported
		rec.ReportedURL = submitRes.IssueURL
		if fromServer {
			if c, _, cErr := a.newClient(true); cErr == nil {
				_, _ = c.UpdateDetectedIssueStatus(ctx, rec.ID, issuereport.StatusReported, submitRes.IssueURL)
			}
		} else {
			_ = a.updateLocalDetectedIssue(rec)
		}
	}

	payload := map[string]any{
		"submitted":            submitRes.Submitted,
		"method":               submitRes.Method,
		"repo":                 submitRes.Repo,
		"issue_id":             submitRes.IssueID,
		"issue_number":         submitRes.IssueNumber,
		"issue_url":            submitRes.IssueURL,
		"github_new_issue_url": draft.GitHubNewIssueURL,
		"title":                submitRes.Title,
	}
	if !submitRes.Submitted {
		payload["hint"] = "Neither GITHUB_TOKEN/GH_TOKEN nor an authenticated `gh` CLI is available locally. Share github_new_issue_url with the user so they can file the issue in one click."
		return a.emit(payload, "No GitHub token or authenticated `gh` CLI found; open this pre-filled URL to submit:\n%s\n", submitRes.IssueURL)
	}
	if submitRes.IssueNumber > 0 {
		return a.emit(payload, "Reported GitHub issue #%d: %s\n", submitRes.IssueNumber, submitRes.IssueURL)
	}
	return a.emit(payload, "Reported GitHub issue: %s\n", submitRes.IssueURL)
}

func (a *App) resolveGitHubToken(tokenFile string) (string, error) {
	if p := strings.TrimSpace(tokenFile); p != "" {
		var raw []byte
		var err error
		if p == "-" {
			raw, err = io.ReadAll(a.Stdin)
		} else {
			raw, err = os.ReadFile(p)
		}
		if err != nil {
			return "", &UsageError{Code: "FILE_READ_ERROR", Message: fmt.Sprintf("read --github-token-file: %v", err)}
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", &UsageError{Code: "EMPTY_VALUE", Message: "--github-token-file is empty"}
		}
		return tok, nil
	}
	return firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN")), nil
}

func (a *App) submitViaGHCLI(ctx context.Context, draft issuereport.Draft) (*issuereport.SubmitResult, error) {
	runGH := a.issueGHRunner
	if runGH == nil {
		ghPath, err := exec.LookPath("gh")
		if err != nil {
			return nil, errors.New("gh CLI not found in PATH")
		}
		runGH = func(ctx context.Context, args []string, stdin string) (string, error) {
			cmd := exec.CommandContext(ctx, ghPath, args...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			var out, errBuf bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err != nil {
				detail := strings.TrimSpace(errBuf.String())
				if detail == "" {
					detail = err.Error()
				}
				return "", errors.New(detail)
			}
			return strings.TrimSpace(out.String()), nil
		}
	}

	buildArgs := func(labels []string) []string {
		args := []string{"issue", "create", "--repo", draft.Repo, "--title", draft.Title, "--body-file", "-"}
		for _, l := range labels {
			if t := strings.TrimSpace(l); t != "" {
				args = append(args, "--label", t)
			}
		}
		return args
	}

	out, err := runGH(ctx, buildArgs(draft.Labels), draft.Body)
	if err != nil && len(draft.Labels) > 0 {
		if retryOut, retryErr := runGH(ctx, buildArgs(nil), draft.Body); retryErr == nil {
			out, err = retryOut, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("gh issue create: %w", err)
	}
	issueURL := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "https://") || strings.HasPrefix(line, "http://") {
			issueURL = line
			break
		}
	}
	if issueURL == "" {
		issueURL = strings.TrimSpace(out)
	}
	issueNum := 0
	if idx := strings.LastIndex(issueURL, "/issues/"); idx >= 0 {
		tail := strings.Trim(issueURL[idx+len("/issues/"):], "/")
		if n, parseErr := strconv.Atoi(tail); parseErr == nil && n > 0 {
			issueNum = n
		}
	}
	return &issuereport.SubmitResult{
		Submitted:   true,
		Method:      "gh",
		Repo:        draft.Repo,
		IssueNumber: issueNum,
		IssueURL:    issueURL,
		Title:       draft.Title,
		IssueID:     draft.IssueID,
	}, nil
}

func (a *App) runIssueDismiss(ctx context.Context, args []string) error {
	const usage = "aota issue dismiss (<issue-id> | --all) [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("issue dismiss", flag.ContinueOnError)
	all := fs.Bool("all", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if *all {
		if len(pos) > 0 {
			return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
		}
		recs, err := a.loadLocalDetectedIssues()
		if err != nil {
			return err
		}
		dismissed := []string{}
		for _, rec := range recs {
			if rec.Status == issuereport.StatusOpen {
				rec.Status = issuereport.StatusDismissed
				if err := a.updateLocalDetectedIssue(rec); err == nil {
					dismissed = append(dismissed, rec.ID)
				}
			}
		}
		return a.emit(map[string]any{"dismissed": dismissed, "count": len(dismissed)}, "Dismissed %d detected issue(s).\n", len(dismissed))
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	id := strings.TrimSpace(pos[0])
	if rec, ok, err := a.getLocalDetectedIssue(id); err != nil {
		return err
	} else if ok {
		rec.Status = issuereport.StatusDismissed
		if err := a.updateLocalDetectedIssue(rec); err != nil {
			return err
		}
		return a.emit(map[string]any{"id": rec.ID, "status": rec.Status}, "Dismissed detected issue %s.\n", rec.ID)
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return &client.APIError{StatusCode: 404, Code: "ISSUE_NOT_FOUND", Message: fmt.Sprintf("detected issue %q not found", id)}
	}
	detail, err := c.UpdateDetectedIssueStatus(ctx, id, issuereport.StatusDismissed, "")
	if err != nil {
		return err
	}
	return a.emit(map[string]any{"id": detail.Issue.ID, "status": detail.Issue.Status}, "Dismissed detected issue %s.\n", detail.Issue.ID)
}
