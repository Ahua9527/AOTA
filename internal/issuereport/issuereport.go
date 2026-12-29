package issuereport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultRepo          = "Ahua9527/AOTA"
	DefaultGitHubAPIBase = "https://api.github.com"
	DefaultGitHubWebBase = "https://github.com"

	OperationUpload        = "upload"
	OperationPublish       = "publish"
	OperationProductCreate = "product_create"
	OperationVariantCreate = "variant_create"
	OperationResign        = "resign"

	StatusOpen      = "open"
	StatusReported  = "reported"
	StatusDismissed = "dismissed"

	maxWebURLBodyLen = 3600
	maxMessageLen    = 1200
	maxTitleLen      = 140
)

// RedactionHints supplies runtime values (tokens, private server URLs) that
// must be stripped before storing or formatting any issue report.
type RedactionHints struct {
	Secrets   []string
	ServerURL string
	UploadURL string
}

// Record represents a sanitized, auto-detected operational problem.
type Record struct {
	ID             string            `json:"id"`
	Fingerprint    string            `json:"fingerprint"`
	Source         string            `json:"source"`    // "cli", "mcp", "upload", "api"
	Operation      string            `json:"operation"` // "upload", "publish", "product_create", "variant_create", "resign"
	Category       string            `json:"category"`
	Severity       string            `json:"severity"` // "high", "medium"
	ErrorCode      string            `json:"error_code,omitempty"`
	ErrorMessage   string            `json:"error_message"`
	Summary        string            `json:"summary"`
	SuggestedTitle string            `json:"suggested_title"`
	Labels         []string          `json:"labels,omitempty"`
	ProductID      string            `json:"product_id,omitempty"`
	VariantID      string            `json:"variant_id,omitempty"`
	ReleaseID      string            `json:"release_id,omitempty"`
	Command        string            `json:"command,omitempty"`
	Version        string            `json:"version,omitempty"`
	OS             string            `json:"os,omitempty"`
	Arch           string            `json:"arch,omitempty"`
	Context        map[string]string `json:"context,omitempty"`
	Occurrences    int               `json:"occurrences"`
	Status         string            `json:"status"`
	ReportedURL    string            `json:"reported_url,omitempty"`
	FirstSeenAt    time.Time         `json:"first_seen_at"`
	LastSeenAt     time.Time         `json:"last_seen_at"`
}

// Feedback is the concise, actionable payload attached to CLI errors and MCP
// responses so an AI Agent immediately knows a problem was detected and should
// ask the user whether to report it to GitHub Issues.
type Feedback struct {
	Detected          bool     `json:"detected"`
	IssueID           string   `json:"issue_id"`
	Source            string   `json:"source"`
	Operation         string   `json:"operation"`
	Category          string   `json:"category"`
	Severity          string   `json:"severity"`
	Summary           string   `json:"summary"`
	SuggestedTitle    string   `json:"suggested_title"`
	Labels            []string `json:"labels,omitempty"`
	GitHubRepo        string   `json:"github_repo"`
	GitHubNewIssueURL string   `json:"github_new_issue_url"`
	AskUserToReport   bool     `json:"ask_user_to_report"`
	AgentInstruction  string   `json:"agent_instruction"`
	PreviewCommand    string   `json:"preview_command,omitempty"`
	ReportCommand     string   `json:"report_command,omitempty"`
	MCPReportTool     string   `json:"mcp_report_tool,omitempty"`
	RelatedIssueIDs   []string `json:"related_issue_ids,omitempty"`
}

// Draft is a complete, sanitized GitHub issue ready for preview or submission.
type Draft struct {
	IssueID           string   `json:"issue_id,omitempty"`
	Repo              string   `json:"repo"`
	Title             string   `json:"title"`
	Body              string   `json:"body"`
	Labels            []string `json:"labels,omitempty"`
	GitHubNewIssueURL string   `json:"github_new_issue_url"`
}

// SubmitResult describes the outcome of submitting (or preparing) a GitHub issue.
type SubmitResult struct {
	Submitted   bool   `json:"submitted"`
	Method      string `json:"method"` // "api", "gh", "url"
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issue_number,omitempty"`
	IssueURL    string `json:"issue_url"`
	Title       string `json:"title"`
	IssueID     string `json:"issue_id,omitempty"`
}

// Classification describes whether an error should be automatically detected as
// a reportable issue and how to categorize it.
type Classification struct {
	Reportable bool
	Category   string
	Severity   string
	Labels     []string
}

var (
	rePEMBlock      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?-----END [A-Z0-9 ]+-----`)
	rePersonalToken = regexp.MustCompile(`\bffp_[A-Za-z0-9_-]{4,}\b`)
	reGitHubToken   = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{10,}\b|\bgithub_pat_[A-Za-z0-9_]{10,}\b`)
	reAWSKey        = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	reDingSecret    = regexp.MustCompile(`\bSEC[A-Za-z0-9]{16,}\b`)
	reBearerHeader  = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	reAuthHeader    = regexp.MustCompile(`(?i)(X-Auth-Token|Authorization)\s*[:=]\s*[^\s,;'"}\]]+`)
	reSensitiveKV   = regexp.MustCompile(`(?i)\b(access_token|token|secret|sign|signature|password|passwd|api_key|apikey|x-amz-signature|x-amz-credential|x-amz-security-token|awsaccesskeyid)=('(?:\\.|[^'])*'|[^&\s'"}\]]+)`)
	reURLUserinfo   = regexp.MustCompile(`((?:https?|postgres(?:ql)?)://)([^/@\s]+)@`)
	reMacHomePath   = regexp.MustCompile(`/Users/[^/\s'"}\]]+`)
	reLinuxHomePath = regexp.MustCompile(`/home/[^/\s'"}\]]+`)
	reWinHomePath   = regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\\s'"}\]]+`)
	reRepoPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// NewID generates a random issue ID with the "iss_" prefix.
func NewID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("iss_%016x", time.Now().UnixNano())
	}
	return "iss_" + hex.EncodeToString(b)
}

// NormalizeRepo validates and normalizes an "owner/repo" slug.
func NormalizeRepo(raw string) (string, error) {
	r := strings.Trim(strings.TrimSpace(raw), "/")
	if r == "" {
		return DefaultRepo, nil
	}
	if !reRepoPattern.MatchString(r) {
		return "", fmt.Errorf("invalid GitHub repository %q (expected owner/repo)", raw)
	}
	return r, nil
}

// ResolveRepo returns the effective GitHub repository from override, env, or default.
func ResolveRepo(override string) string {
	for _, cand := range []string{override, os.Getenv("AOTA_GITHUB_ISSUE_REPO"), os.Getenv("AOTA_ISSUE_REPO"), DefaultRepo} {
		if r, err := NormalizeRepo(cand); err == nil && strings.TrimSpace(cand) != "" {
			return r
		}
	}
	return DefaultRepo
}

// Sanitize redacts tokens, credentials, presigned URL signatures, private URLs,
// and user home directories from raw text.
func Sanitize(raw string, hints RedactionHints) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, secret := range hints.Secrets {
		secret = strings.TrimSpace(secret)
		if len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "[REDACTED_SECRET]")
		}
	}
	if u := strings.TrimRight(strings.TrimSpace(hints.ServerURL), "/"); u != "" {
		s = strings.ReplaceAll(s, u, "<AOTA_SERVER>")
		if parsed, err := url.Parse(u); err == nil && len(parsed.Host) >= 4 {
			s = strings.ReplaceAll(s, parsed.Host, "<AOTA_SERVER_HOST>")
		}
	}
	if u := strings.TrimRight(strings.TrimSpace(hints.UploadURL), "/"); u != "" {
		s = strings.ReplaceAll(s, u, "<AOTA_UPLOAD_SERVER>")
		if parsed, err := url.Parse(u); err == nil && len(parsed.Host) >= 4 {
			s = strings.ReplaceAll(s, parsed.Host, "<AOTA_UPLOAD_HOST>")
		}
	}
	s = rePEMBlock.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = rePersonalToken.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = reGitHubToken.ReplaceAllString(s, "[REDACTED_GH_TOKEN]")
	s = reAWSKey.ReplaceAllString(s, "[REDACTED_AWS_KEY]")
	s = reDingSecret.ReplaceAllString(s, "[REDACTED_SECRET]")
	s = reBearerHeader.ReplaceAllString(s, "Bearer [REDACTED]")
	s = reAuthHeader.ReplaceAllString(s, "$1: [REDACTED]")
	s = reURLUserinfo.ReplaceAllString(s, "$1[REDACTED]@")
	s = reSensitiveKV.ReplaceAllString(s, "$1=[REDACTED]")
	s = reMacHomePath.ReplaceAllString(s, "/Users/[REDACTED]")
	s = reLinuxHomePath.ReplaceAllString(s, "/home/[REDACTED]")
	s = reWinHomePath.ReplaceAllString(s, `C:\Users\[REDACTED]`)
	if len(s) > maxMessageLen {
		s = truncateUTF8(s, maxMessageLen) + "...(truncated)"
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// SanitizeMap redacts every value in a key-value map, dropping empty values.
func SanitizeMap(in map[string]string, hints RedactionHints) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		if strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") || strings.Contains(lk, "dsn") || strings.Contains(lk, "database_url") || strings.Contains(lk, "key") && !strings.Contains(lk, "idempotency") {
			if strings.TrimSpace(v) != "" {
				out[k] = "[REDACTED]"
			}
			continue
		}
		if clean := Sanitize(v, hints); clean != "" {
			out[k] = clean
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeCLIArgs returns a redacted command string safe for public bug reports.
func SanitizeCLIArgs(args []string, hints RedactionHints) string {
	secretFlags := map[string]bool{
		"--token": true, "--token-file": true, "--secret": true, "--secret-file": true,
		"--webhook-url": true, "--webhook-url-file": true, "--s3-access-key": true,
		"--s3-secret-key": true, "--apple-private-key-file": true, "--github-token": true,
		"--github-token-file": true, "--server": true, "--url": true, "--upload-server": true,
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if secretFlags[arg] {
			placeholder := "[REDACTED]"
			if arg == "--server" || arg == "--url" {
				placeholder = "<AOTA_SERVER>"
			} else if arg == "--upload-server" {
				placeholder = "<AOTA_UPLOAD_SERVER>"
			}
			out = append(out, arg)
			if i+1 < len(args) {
				out = append(out, placeholder)
				i++
			}
			continue
		}
		if name, _, hasEq := strings.Cut(arg, "="); hasEq && secretFlags[name] {
			placeholder := "[REDACTED]"
			if name == "--server" || name == "--url" {
				placeholder = "<AOTA_SERVER>"
			} else if name == "--upload-server" {
				placeholder = "<AOTA_UPLOAD_SERVER>"
			}
			out = append(out, name+"="+placeholder)
			continue
		}
		out = append(out, Sanitize(arg, hints))
	}
	return strings.TrimSpace("aota " + strings.Join(out, " "))
}

// Fingerprint computes a stable deduplication key for a detected issue.
func Fingerprint(source, operation, category, code, message string) string {
	normMsg := truncateUTF8(strings.ToLower(strings.TrimSpace(message)), 160)
	sum := sha256.Sum256([]byte(strings.Join([]string{source, operation, category, code, normMsg}, "\x00")))
	return hex.EncodeToString(sum[:12])
}

var nonReportableCLICodes = map[string]bool{
	"UNKNOWN_COMMAND":       true,
	"UNKNOWN_SUBCOMMAND":    true,
	"MISSING_FLAG_VALUE":    true,
	"INVALID_FLAGS":         true,
	"INVALID_ARGS":          true,
	"MISSING_NAME":          true,
	"MISSING_PRODUCT":       true,
	"MISSING_TARGET":        true,
	"NO_ARTIFACTS":          true,
	"NO_UPDATES":            true,
	"CONFIRMATION_REQUIRED": true,
	"FILE_NOT_FOUND":        true,
	"IS_DIRECTORY":          true,
	"DIR_READ_ERROR":        true,
	"CHANGELOG_READ_ERROR":  true,
	"MANIFEST_READ_ERROR":   true,
	"MANIFEST_PARSE_ERROR":  true,
	"CONFLICTING_FLAGS":     true,
	"EMPTY_VALUE":           true,
	"NO_SERVER":             true,
	"NO_TOKEN":              true,
	"INVALID_PLATFORM":      true,
}

// ClassifyCLIError determines whether a CLI failure during upload, publish,
// product creation, or variant creation should be auto-detected and offered
// for GitHub issue reporting.
func ClassifyCLIError(operation, code, message string, statusCode, exitCode int, isUsageErr bool) Classification {
	if operation == "" {
		return Classification{}
	}
	upperCode := strings.ToUpper(strings.TrimSpace(code))
	lowerMsg := strings.ToLower(strings.TrimSpace(message))

	if nonReportableCLICodes[upperCode] {
		return Classification{}
	}
	// Missing --create-missing is an explicit user flag omission, not a bug.
	if (upperCode == "PRODUCT_NOT_FOUND" || upperCode == "VARIANT_NOT_FOUND") && strings.Contains(lowerMsg, "--create-missing") {
		return Classification{}
	}
	// Keep AMBIGUOUS_PLATFORM reportable (unknown installer naming/ext), ignore other local UsageErrors.
	if isUsageErr && upperCode != "AMBIGUOUS_PLATFORM" && upperCode != "IDEMPOTENCY_UNSUPPORTED" && upperCode != "DUPLICATE_IDEMPOTENCY_KEY" {
		return Classification{}
	}

	cat, sev := classifyByCodeAndStatus(operation, upperCode, lowerMsg, statusCode, exitCode)
	return Classification{
		Reportable: true,
		Category:   cat,
		Severity:   sev,
		Labels:     defaultLabels(operation, cat),
	}
}

// ClassifyMCPError determines whether an MCP tool error during product
// creation, variant setup, publish, or resign should be auto-detected.
func ClassifyMCPError(toolName, message string, hasRelatedFailure bool) (operation string, cls Classification) {
	op := OperationForMCPTool(toolName)
	if op == "" {
		return "", Classification{}
	}
	lowerMsg := strings.ToLower(strings.TrimSpace(message))
	if lowerMsg == "" {
		return op, Classification{}
	}
	// Skip explicit confirmation guards and basic missing-argument validations.
	skipPhrases := []string{
		"confirm must exactly equal",
		"name is required",
		"product id or slug is required",
		"specify at least one of",
		"platform must be ios, android, macos, windows, or linux",
		"limit must be 1-200",
	}
	for _, p := range skipPhrases {
		if strings.Contains(lowerMsg, p) {
			return op, Classification{}
		}
	}
	// Simple "not found" on a non-publish tool with no related failure is usually a typo or scope check.
	if (lowerMsg == "product not found" || lowerMsg == "variant not found" || lowerMsg == "release not found") && !hasRelatedFailure {
		return op, Classification{}
	}

	cat, sev := classifyByCodeAndStatus(op, "", lowerMsg, 0, 0)
	if strings.Contains(lowerMsg, "no published variant with a release") {
		cat = "publish_error"
		if hasRelatedFailure {
			sev = "high"
		} else {
			sev = "medium"
		}
	}
	return op, Classification{
		Reportable: true,
		Category:   cat,
		Severity:   sev,
		Labels:     defaultLabels(op, cat),
	}
}

// ClassifyServerError classifies HTTP upload / product / publish failures on the server.
func ClassifyServerError(operation, code, message string, statusCode int) Classification {
	if operation == "" {
		return Classification{}
	}
	upperCode := strings.ToUpper(strings.TrimSpace(code))
	lowerMsg := strings.ToLower(strings.TrimSpace(message))

	// Ignore expected protocol fallback codes and simple empty input checks.
	switch upperCode {
	case "DIRECT_UPLOAD_UNAVAILABLE", "LAN_PUBLISH_UNAVAILABLE", "UNAUTHORIZED", "FORBIDDEN", "NOT_FOUND":
		return Classification{}
	}
	if statusCode == http.StatusBadRequest && (strings.Contains(lowerMsg, "missing variant_id") ||
		strings.Contains(lowerMsg, "missing app_file") ||
		strings.Contains(lowerMsg, "invalid product payload") ||
		strings.Contains(lowerMsg, "variant_id, file_name and a positive size are required") ||
		strings.Contains(lowerMsg, "variant not found")) {
		return Classification{}
	}

	cat, sev := classifyByCodeAndStatus(operation, upperCode, lowerMsg, statusCode, 0)
	return Classification{
		Reportable: true,
		Category:   cat,
		Severity:   sev,
		Labels:     defaultLabels(operation, cat),
	}
}

// OperationForMCPTool maps watched MCP tools to their workflow operation name.
func OperationForMCPTool(toolName string) string {
	switch toolName {
	case "aota_create_product":
		return OperationProductCreate
	case "aota_ensure_variant", "aota_update_variant":
		return OperationVariantCreate
	case "aota_publish_product", "aota_update_product", "aota_update_release":
		return OperationPublish
	case "aota_resign_release":
		return OperationResign
	default:
		return ""
	}
}

func classifyByCodeAndStatus(operation, upperCode, lowerMsg string, statusCode, exitCode int) (category, severity string) {
	switch {
	case upperCode == "SIGNING_FAILED" || upperCode == "NOT_NOTARIZED" || upperCode == "RESIGN_TIMEOUT" || strings.Contains(lowerMsg, "sign") || strings.Contains(lowerMsg, "notariz") || strings.Contains(lowerMsg, "provisioning profile"):
		return "signing_error", "high"
	case upperCode == "PARSE_ERROR" || upperCode == "BAD_FILE" || strings.Contains(lowerMsg, "invalid archive") || strings.Contains(lowerMsg, "parse"):
		return "parse_error", "high"
	case upperCode == "S3" || upperCode == "S3_UPLOAD_FAILED" || strings.Contains(lowerMsg, "s3"):
		return "storage_error", "high"
	case upperCode == "PARTIAL_PUBLISH" || upperCode == "PRODUCT_PUBLISH_FAILED" || exitCode == 6:
		return "partial_failure", "high"
	case upperCode == "PUBLISH_FAILED":
		return "publish_error", "high"
	case upperCode == "UNCONFIRMED_UPLOAD" || upperCode == "IDEMPOTENCY_UNSUPPORTED" || upperCode == "DUPLICATE_IDEMPOTENCY_KEY" || upperCode == "SOURCE_SHA256_MISMATCH" || statusCode == http.StatusConflict || statusCode == http.StatusGone:
		return "idempotency_error", "high"
	case upperCode == "NETWORK_ERROR" || upperCode == "ORIGIN_UNREACHABLE" || upperCode == "LAN_QUEUE_FAILED" || upperCode == "READ_ERROR":
		return "network_error", "high"
	case upperCode == "DB" || upperCode == "IO" || upperCode == "ENCODE" || upperCode == "HTTP_ERROR" || statusCode >= 500:
		return "server_error", "high"
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || upperCode == "UNAUTHORIZED" || upperCode == "FORBIDDEN":
		return "auth_error", "medium"
	case upperCode == "AMBIGUOUS_PLATFORM" || strings.Contains(lowerMsg, "file extension mismatch"):
		return "upload_error", "medium"
	case operation == OperationProductCreate:
		return "product_error", "high"
	case operation == OperationVariantCreate:
		return "variant_error", "high"
	case operation == OperationPublish:
		return "publish_error", "high"
	case operation == OperationResign:
		return "signing_error", "high"
	default:
		return "upload_error", "high"
	}
}

func defaultLabels(operation, category string) []string {
	labels := []string{"bug", "auto-detected"}
	switch operation {
	case OperationUpload:
		labels = append(labels, "area/upload")
	case OperationPublish:
		labels = append(labels, "area/publish")
	case OperationProductCreate, OperationVariantCreate:
		labels = append(labels, "area/product")
	case OperationResign:
		labels = append(labels, "area/signing")
	}
	if category == "signing_error" && operation != OperationResign {
		labels = append(labels, "area/signing")
	}
	return labels
}

// BuildRecord creates a sanitized detected issue Record.
func BuildRecord(source, operation string, cls Classification, code, rawMessage string, hints RedactionHints, extra map[string]string) Record {
	cleanMsg := Sanitize(rawMessage, hints)
	if cleanMsg == "" {
		cleanMsg = "unexpected error during " + operation
	}
	summary := cleanMsg
	if idx := strings.IndexByte(summary, '\n'); idx >= 0 {
		summary = strings.TrimSpace(summary[:idx])
	}
	if len(summary) > 160 {
		summary = truncateUTF8(summary, 157) + "..."
	}
	titlePrefix := fmt.Sprintf("[%s]", operation)
	if code != "" {
		titlePrefix = fmt.Sprintf("[%s] %s:", operation, code)
	}
	title := strings.TrimSpace(titlePrefix + " " + summary)
	if len(title) > maxTitleLen {
		title = truncateUTF8(title, maxTitleLen-3) + "..."
	}
	now := time.Now().UTC()
	return Record{
		ID:             NewID(),
		Fingerprint:    Fingerprint(source, operation, cls.Category, code, cleanMsg),
		Source:         source,
		Operation:      operation,
		Category:       cls.Category,
		Severity:       cls.Severity,
		ErrorCode:      strings.TrimSpace(code),
		ErrorMessage:   cleanMsg,
		Summary:        summary,
		SuggestedTitle: title,
		Labels:         append([]string(nil), cls.Labels...),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Context:        SanitizeMap(extra, hints),
		Occurrences:    1,
		Status:         StatusOpen,
		FirstSeenAt:    now,
		LastSeenAt:     now,
	}
}

// BuildDraft renders a sanitized GitHub issue draft and pre-filled web URL.
func BuildDraft(rec Record, repo, titleOverride, userNote string, labelOverrides []string, hints RedactionHints) Draft {
	resolvedRepo := ResolveRepo(repo)
	title := rec.SuggestedTitle
	if t := Sanitize(titleOverride, hints); t != "" {
		title = t
	}
	if title == "" {
		title = fmt.Sprintf("[%s] %s", nonEmpty(rec.Operation, "aota"), nonEmpty(rec.Summary, "Unexpected issue"))
	}
	if len(title) > maxTitleLen {
		title = truncateUTF8(title, maxTitleLen-3) + "..."
	}

	labels := append([]string(nil), rec.Labels...)
	if len(labelOverrides) > 0 {
		labels = nil
		seen := map[string]bool{}
		for _, l := range labelOverrides {
			l = strings.TrimSpace(l)
			if l != "" && !seen[l] {
				seen[l] = true
				labels = append(labels, l)
			}
		}
	}

	var b strings.Builder
	b.WriteString("## Summary\n\n")
	b.WriteString(nonEmpty(rec.Summary, rec.ErrorMessage))
	b.WriteString("\n\n## Environment\n\n")
	fmt.Fprintf(&b, "- **Source**: `%s`\n", nonEmpty(rec.Source, "unknown"))
	fmt.Fprintf(&b, "- **Operation**: `%s`\n", nonEmpty(rec.Operation, "unknown"))
	if rec.Category != "" {
		fmt.Fprintf(&b, "- **Category**: `%s` (severity: `%s`)\n", rec.Category, nonEmpty(rec.Severity, "medium"))
	}
	if rec.Version != "" {
		fmt.Fprintf(&b, "- **Version**: `%s`\n", rec.Version)
	}
	if rec.OS != "" || rec.Arch != "" {
		fmt.Fprintf(&b, "- **OS / Arch**: `%s/%s`\n", nonEmpty(rec.OS, runtime.GOOS), nonEmpty(rec.Arch, runtime.GOARCH))
	}
	if !rec.LastSeenAt.IsZero() {
		fmt.Fprintf(&b, "- **Observed At (UTC)**: `%s`", rec.LastSeenAt.UTC().Format(time.RFC3339))
		if rec.Occurrences > 1 {
			fmt.Fprintf(&b, " (occurrences: %d)", rec.Occurrences)
		}
		b.WriteString("\n")
	}

	b.WriteString("\n## Error Details\n\n")
	if rec.ErrorCode != "" {
		fmt.Fprintf(&b, "- **Error Code**: `%s`\n", rec.ErrorCode)
	}
	if rec.Command != "" {
		fmt.Fprintf(&b, "- **Sanitized Command**: `%s`\n", Sanitize(rec.Command, hints))
	}
	b.WriteString("\n```text\n")
	b.WriteString(Sanitize(rec.ErrorMessage, hints))
	b.WriteString("\n```\n")

	if len(rec.Context) > 0 {
		keys := make([]string, 0, len(rec.Context))
		for k := range rec.Context {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("\n## Context (Sanitized)\n\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "- **%s**: `%s`\n", k, Sanitize(rec.Context[k], hints))
		}
	}

	if cleanNote := Sanitize(userNote, hints); cleanNote != "" {
		b.WriteString("\n## Additional User Context\n\n")
		b.WriteString(cleanNote)
		b.WriteString("\n")
	}

	b.WriteString("\n---\n")
	b.WriteString("_Auto-detected by AOTA issue diagnostics. Tokens, private keys, presigned query strings, private server domains, and home paths were redacted before generating this report._\n")

	body := b.String()
	return Draft{
		IssueID:           rec.ID,
		Repo:              resolvedRepo,
		Title:             title,
		Body:              body,
		Labels:            labels,
		GitHubNewIssueURL: BuildNewIssueURL(resolvedRepo, title, body, labels),
	}
}

// BuildNewIssueURL builds a pre-filled GitHub web URL for creating an issue,
// truncating the body parameter safely so browsers do not reject long URLs.
func BuildNewIssueURL(repo, title, body string, labels []string) string {
	webBase := strings.TrimRight(strings.TrimSpace(os.Getenv("AOTA_GITHUB_WEB_BASE_URL")), "/")
	if webBase == "" {
		webBase = DefaultGitHubWebBase
	}
	q := url.Values{}
	if title != "" {
		q.Set("title", title)
	}
	if body != "" {
		trimmed := body
		if len(trimmed) > maxWebURLBodyLen {
			trimmed = truncateUTF8(trimmed, maxWebURLBodyLen) + "\n\n_(truncated for URL length)_"
		}
		q.Set("body", trimmed)
	}
	if len(labels) > 0 {
		q.Set("labels", strings.Join(labels, ","))
	}
	return fmt.Sprintf("%s/%s/issues/new?%s", webBase, ResolveRepo(repo), q.Encode())
}

// BuildFeedback constructs the structured Agent feedback payload for a detected issue.
func BuildFeedback(rec Record, repo string, isMCP bool, relatedIDs []string) Feedback {
	draft := BuildDraft(rec, repo, "", "", nil, RedactionHints{})
	fb := Feedback{
		Detected:          true,
		IssueID:           rec.ID,
		Source:            rec.Source,
		Operation:         rec.Operation,
		Category:          rec.Category,
		Severity:          rec.Severity,
		Summary:           rec.Summary,
		SuggestedTitle:    draft.Title,
		Labels:            draft.Labels,
		GitHubRepo:        draft.Repo,
		GitHubNewIssueURL: draft.GitHubNewIssueURL,
		AskUserToReport:   true,
		PreviewCommand:    fmt.Sprintf("aota issue show %s --json", rec.ID),
		ReportCommand:     fmt.Sprintf("aota issue report %s --yes --json", rec.ID),
		RelatedIssueIDs:   relatedIDs,
	}
	if isMCP {
		fb.MCPReportTool = "aota_report_issue"
		fb.AgentInstruction = fmt.Sprintf(
			"AOTA automatically detected an issue during %s (%s). Briefly explain the issue to the user and ask whether they want to report this sanitized issue to GitHub (%s). NEVER submit without explicit user approval. If the user approves, call aota_report_issue with issue_id=%q and confirm=%q (or run `%s`, or share github_new_issue_url). If the user declines, call aota_dismiss_detected_issue with issue_id=%q.",
			rec.Operation, rec.ID, draft.Repo, rec.ID, rec.ID, fb.ReportCommand, rec.ID,
		)
	} else {
		fb.AgentInstruction = fmt.Sprintf(
			"AOTA automatically detected an issue during %s (%s). Briefly explain the issue to the user and ask whether they want to report this sanitized issue to GitHub (%s). NEVER submit without explicit user approval. If the user approves, run `%s` (or share github_new_issue_url). If the user declines, run `aota issue dismiss %s --json`.",
			rec.Operation, rec.ID, draft.Repo, fb.ReportCommand, rec.ID,
		)
	}
	return fb
}

// SubmitViaGitHubAPI creates a GitHub issue via the REST API using token.
// Labels that do not exist or fail permission checks are retried once without labels
// if GitHub responds with 422 Unprocessable Entity.
func SubmitViaGitHubAPI(ctx context.Context, httpClient *http.Client, apiBase, token, userAgent string, draft Draft) (*SubmitResult, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, errors.New("GitHub token is empty")
	}
	repo, err := NormalizeRepo(draft.Repo)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("AOTA_GITHUB_API_BASE_URL")), "/")
	}
	if base == "" {
		base = DefaultGitHubAPIBase
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(userAgent) == "" {
		userAgent = "aota-issue-reporter"
	}

	post := func(labels []string) (*SubmitResult, int, string, error) {
		payload := map[string]any{
			"title": draft.Title,
			"body":  draft.Body,
		}
		if len(labels) > 0 {
			payload["labels"] = labels
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/repos/%s/issues", base, repo), bytes.NewReader(raw))
		if err != nil {
			return nil, 0, "", err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", userAgent)

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, 0, "", fmt.Errorf("submit GitHub issue: %w", err)
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			var ghErr struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(respBody, &ghErr)
			msg := strings.TrimSpace(ghErr.Message)
			if msg == "" {
				msg = strings.TrimSpace(string(respBody))
			}
			return nil, resp.StatusCode, msg, fmt.Errorf("GitHub API returned HTTP %d: %s", resp.StatusCode, msg)
		}
		var created struct {
			Number  int    `json:"number"`
			HTMLURL string `json:"html_url"`
			Title   string `json:"title"`
		}
		if err := json.Unmarshal(respBody, &created); err != nil {
			return nil, resp.StatusCode, "", fmt.Errorf("decode GitHub issue response: %w", err)
		}
		return &SubmitResult{
			Submitted:   true,
			Method:      "api",
			Repo:        repo,
			IssueNumber: created.Number,
			IssueURL:    created.HTMLURL,
			Title:       nonEmpty(created.Title, draft.Title),
			IssueID:     draft.IssueID,
		}, resp.StatusCode, "", nil
	}

	res, status, _, err := post(draft.Labels)
	// Non-collaborator tokens sometimes get 422 when specifying labels; retry without labels.
	if err != nil && status == http.StatusUnprocessableEntity && len(draft.Labels) > 0 {
		if retryRes, _, _, retryErr := post(nil); retryErr == nil {
			return retryRes, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
