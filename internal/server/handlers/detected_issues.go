package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	maxStoredDetectedIssues = 200
	maxSyncedUploadSessions = 512
	storedDraftMaxTitleLen  = 140
	storedDraftMaxMsgLen    = 1200
	storedDraftMaxURLBody   = 3600
)

var (
	detectedIssueMu      sync.Mutex
	detectedIssueSyncMu  sync.Mutex
	syncedUploadSessions sync.Map // *sql.DB -> *syncedUploadSessionCache
)

type syncedUploadSessionCache struct {
	mu  sync.Mutex
	ids map[string]int64 // upload_session_id -> UpdatedAt.UnixNano()
}

func syncedUploadsFor(db *gorm.DB) *syncedUploadSessionCache {
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil
	}
	if v, ok := syncedUploadSessions.Load(sqlDB); ok {
		return v.(*syncedUploadSessionCache)
	}
	c := &syncedUploadSessionCache{ids: make(map[string]int64)}
	actual, _ := syncedUploadSessions.LoadOrStore(sqlDB, c)
	return actual.(*syncedUploadSessionCache)
}

func (c *syncedUploadSessionCache) isSynced(id string, updatedAt int64) bool {
	c.mu.Lock()
	ts, ok := c.ids[id]
	c.mu.Unlock()
	return ok && ts == updatedAt
}

func (c *syncedUploadSessionCache) markSynced(id string, updatedAt int64) {
	c.mu.Lock()
	if len(c.ids) >= maxSyncedUploadSessions {
		c.ids = make(map[string]int64)
	}
	c.ids[id] = updatedAt
	c.mu.Unlock()
}

type detectedIssueInput struct {
	Source       string
	Operation    string
	Code         string
	Message      string
	StatusCode   int
	ProductID    string
	VariantID    string
	ReleaseID    string
	OwnerTokenID string
	Context      map[string]string
	HasRelated   bool
	ToolName     string
}

type detectedIssueFilter struct {
	ProductID string
	Operation string
	Status    string
	Limit     int
	SkipCount bool
}

func serverRedactionHints(db *gorm.DB, cfg *config.Config) issuereport.RedactionHints {
	var secrets []string
	var serverURL, uploadURL string
	if cfg != nil {
		serverURL = cfg.GetPrimaryDomain()
		secrets = append(secrets, cfg.Auth.AdminTokens...)
		secrets = append(secrets, cfg.Server.Database.RedactionSecrets()...)
		if cfg.Server.GitHubToken != "" {
			secrets = append(secrets, cfg.Server.GitHubToken)
		}
		if len(cfg.Server.ServerlessSecret) > 0 {
			secrets = append(secrets, string(cfg.Server.ServerlessSecret))
		}
	}
	if db != nil {
		if s, ok := getCachedSettings(db); ok {
			if s.PrimaryDomain != "" {
				serverURL = s.PrimaryDomain
			}
			uploadURL = s.UploadDomain
			for _, sec := range []string{s.S3AccessKey, s.S3SecretKey, s.ApplePrivateKey} {
				if strings.TrimSpace(sec) != "" {
					secrets = append(secrets, sec)
				}
			}
		}
	}
	return issuereport.RedactionHints{
		Secrets:   secrets,
		ServerURL: serverURL,
		UploadURL: uploadURL,
	}
}

func recordServerDetectedIssue(db *gorm.DB, cfg *config.Config, in detectedIssueInput) (issuereport.Record, bool) {
	if db == nil {
		return issuereport.Record{}, false
	}
	var cls issuereport.Classification
	op := in.Operation
	if in.ToolName != "" {
		op, cls = issuereport.ClassifyMCPError(in.ToolName, in.Message, in.HasRelated)
	} else {
		cls = issuereport.ClassifyServerError(op, in.Code, in.Message, in.StatusCode)
	}
	if !cls.Reportable {
		return issuereport.Record{}, false
	}
	hints := serverRedactionHints(db, cfg)
	rec := issuereport.BuildRecord(in.Source, op, cls, in.Code, in.Message, hints, in.Context)
	rec.ProductID = strings.TrimSpace(in.ProductID)
	rec.VariantID = strings.TrimSpace(in.VariantID)
	rec.ReleaseID = strings.TrimSpace(in.ReleaseID)
	return persistDetectedIssue(db, rec, strings.TrimSpace(in.OwnerTokenID))
}

func persistDetectedIssue(db *gorm.DB, rec issuereport.Record, ownerTokenID string) (issuereport.Record, bool) {
	detectedIssueMu.Lock()
	defer detectedIssueMu.Unlock()

	ctxBytes, _ := json.Marshal(rec.Context)
	ctxJSON := ""
	if len(rec.Context) > 0 {
		ctxJSON = string(ctxBytes)
	}
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	var existing store.DetectedIssue
	err := db.Where(
		"status = ? AND fingerprint = ? AND owner_token_id = ? AND product_id = ? AND last_seen_at >= ?",
		issuereport.StatusOpen, rec.Fingerprint, ownerTokenID, rec.ProductID, cutoff,
	).Order("last_seen_at desc").First(&existing).Error
	if err == nil {
		existing.Occurrences++
		existing.LastSeenAt = rec.LastSeenAt
		if rec.ErrorMessage != "" {
			existing.ErrorMessage = rec.ErrorMessage
		}
		if ctxJSON != "" {
			existing.ContextJSON = ctxJSON
		}
		if rec.VariantID != "" && existing.VariantID == "" {
			existing.VariantID = rec.VariantID
		}
		if rec.ReleaseID != "" && existing.ReleaseID == "" {
			existing.ReleaseID = rec.ReleaseID
		}
		if err := db.Save(&existing).Error; err == nil {
			return modelToIssueRecord(existing), true
		}
	}

	row := store.DetectedIssue{
		ID:             rec.ID,
		Fingerprint:    rec.Fingerprint,
		Source:         rec.Source,
		Operation:      rec.Operation,
		Category:       rec.Category,
		Severity:       rec.Severity,
		ErrorCode:      rec.ErrorCode,
		ErrorMessage:   rec.ErrorMessage,
		Summary:        rec.Summary,
		SuggestedTitle: rec.SuggestedTitle,
		Labels:         strings.Join(rec.Labels, ","),
		ProductID:      rec.ProductID,
		VariantID:      rec.VariantID,
		ReleaseID:      rec.ReleaseID,
		OwnerTokenID:   ownerTokenID,
		ContextJSON:    ctxJSON,
		Occurrences:    1,
		Status:         issuereport.StatusOpen,
		FirstSeenAt:    rec.FirstSeenAt,
		LastSeenAt:     rec.LastSeenAt,
	}
	if err := db.Create(&row).Error; err != nil {
		return issuereport.Record{}, false
	}
	pruneDetectedIssues(db)
	return modelToIssueRecord(row), true
}

func pruneDetectedIssues(db *gorm.DB) {
	var total int64
	if err := db.Model(&store.DetectedIssue{}).Count(&total).Error; err != nil || total <= maxStoredDetectedIssues {
		return
	}
	var dropIDs []string
	if err := db.Model(&store.DetectedIssue{}).Order("last_seen_at asc").Limit(int(total-maxStoredDetectedIssues)).Pluck("id", &dropIDs).Error; err == nil && len(dropIDs) > 0 {
		_ = db.Where("id IN ?", dropIDs).Delete(&store.DetectedIssue{}).Error
	}
}

func modelToIssueRecord(row store.DetectedIssue) issuereport.Record {
	var labels []string
	for _, part := range strings.Split(row.Labels, ",") {
		if t := strings.TrimSpace(part); t != "" {
			labels = append(labels, t)
		}
	}
	var ctxMap map[string]string
	if strings.TrimSpace(row.ContextJSON) != "" {
		_ = json.Unmarshal([]byte(row.ContextJSON), &ctxMap)
	}
	return issuereport.Record{
		ID:             row.ID,
		Fingerprint:    row.Fingerprint,
		Source:         row.Source,
		Operation:      row.Operation,
		Category:       row.Category,
		Severity:       row.Severity,
		ErrorCode:      row.ErrorCode,
		ErrorMessage:   row.ErrorMessage,
		Summary:        row.Summary,
		SuggestedTitle: row.SuggestedTitle,
		Labels:         labels,
		ProductID:      row.ProductID,
		VariantID:      row.VariantID,
		ReleaseID:      row.ReleaseID,
		Context:        ctxMap,
		Occurrences:    row.Occurrences,
		Status:         row.Status,
		ReportedURL:    row.ReportedURL,
		FirstSeenAt:    row.FirstSeenAt,
		LastSeenAt:     row.LastSeenAt,
	}
}

// syncFailedUploadSessionsToIssues discovers failed UploadSession rows (such as
// async direct S3 uploads that failed during server processing) and ensures they
// are represented in detected_issues.
func syncFailedUploadSessionsToIssues(db *gorm.DB, cfg *config.Config, productID string) {
	if db == nil {
		return
	}
	pid := strings.TrimSpace(productID)
	syncCacheKey := "sync_failed_uploads:" + pid
	if synced, _, ok := cacheGet[bool](db, syncCacheKey); ok && synced {
		return
	}

	detectedIssueSyncMu.Lock()
	defer detectedIssueSyncMu.Unlock()

	synced, gen, ok := cacheGet[bool](db, syncCacheKey)
	if ok && synced {
		return
	}

	q := db.Select("id, product_id, variant_id, release_id, file_name, smart, version, error_status, error_code, error_message, updated_at").
		Where("status = ? AND updated_at >= ?", directFailed, time.Now().Add(-7*24*time.Hour))
	if pid != "" {
		q = q.Where("product_id = ?", pid)
	}
	var sessions []store.UploadSession
	if err := q.Order("updated_at desc").Limit(20).Find(&sessions).Error; err != nil {
		return
	}
	if len(sessions) == 0 {
		cachePut(db, syncCacheKey, gen, true)
		return
	}

	sc := syncedUploadsFor(db)
	var pending []store.UploadSession
	for _, s := range sessions {
		if sc != nil && sc.isSynced(s.ID, s.UpdatedAt.UnixNano()) {
			continue
		}
		pending = append(pending, s)
	}
	if len(pending) == 0 {
		cachePut(db, syncCacheKey, gen, true)
		return
	}

	// Fetch existing upload_session_id values in ONE query instead of running
	// 20 separate `context_json LIKE '%...'` full-table scans.
	existingIDs := loadSyncedUploadSessionIDs(db, pid)
	recordedAny := false
	for _, s := range pending {
		if existingIDs[s.ID] {
			if sc != nil {
				sc.markSynced(s.ID, s.UpdatedAt.UnixNano())
			}
			continue
		}
		_, recorded := recordServerDetectedIssue(db, cfg, detectedIssueInput{
			Source:     "upload",
			Operation:  issuereport.OperationUpload,
			Code:       s.ErrorCode,
			Message:    coalesceFirstNonEmpty(s.ErrorMessage, "direct upload processing failed"),
			StatusCode: s.ErrorStatus,
			ProductID:  s.ProductID,
			VariantID:  s.VariantID,
			ReleaseID:  s.ReleaseID,
			Context: map[string]string{
				"upload_session_id": s.ID,
				"file_ext":          detectFileExt(s.FileName),
				"smart_upload":      strconv.FormatBool(s.Smart),
				"version":           s.Version,
			},
		})
		if recorded {
			recordedAny = true
		}
		if sc != nil {
			sc.markSynced(s.ID, s.UpdatedAt.UnixNano())
		}
	}
	if !recordedAny {
		cachePut(db, syncCacheKey, gen, true)
	}
}

func loadSyncedUploadSessionIDs(db *gorm.DB, productID string) map[string]bool {
	out := make(map[string]bool)
	q := db.Model(&store.DetectedIssue{}).
		Where("operation = ? AND context_json <> ''", issuereport.OperationUpload)
	if productID != "" {
		q = q.Where("product_id = ?", productID)
	}
	var contexts []string
	if err := q.Order("last_seen_at desc").Limit(maxStoredDetectedIssues*2).Pluck("context_json", &contexts).Error; err != nil {
		return out
	}
	var parsed struct {
		UploadSessionID string `json:"upload_session_id"`
	}
	for _, raw := range contexts {
		if !strings.Contains(raw, `"upload_session_id"`) {
			continue
		}
		parsed.UploadSessionID = ""
		if json.Unmarshal([]byte(raw), &parsed) == nil && parsed.UploadSessionID != "" {
			out[parsed.UploadSessionID] = true
		}
	}
	return out
}

func detectedIssueScope(q *gorm.DB, principal *middleware.Principal) *gorm.DB {
	if principal == nil || principal.Admin {
		return q
	}
	ids := make([]string, 0, len(principal.Products))
	for id := range principal.Products {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return q.Where("owner_token_id = ?", principal.TokenID)
	}
	return q.Where("owner_token_id = ? OR (product_id IN ? AND owner_token_id IN ?)", principal.TokenID, ids, []string{"", principal.TokenID})
}

func canAccessDetectedIssue(principal *middleware.Principal, row store.DetectedIssue) bool {
	if principal == nil || principal.Admin {
		return true
	}
	if row.OwnerTokenID != "" && row.OwnerTokenID == principal.TokenID {
		return true
	}
	return row.ProductID != "" && principal.CanAccessProduct(row.ProductID) && (row.OwnerTokenID == "" || row.OwnerTokenID == principal.TokenID)
}

func listDetectedIssuesForPrincipal(db *gorm.DB, cfg *config.Config, principal *middleware.Principal, f detectedIssueFilter) ([]issuereport.Record, int64, error) {
	syncFailedUploadSessionsToIssues(db, cfg, f.ProductID)
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	status := strings.ToLower(strings.TrimSpace(f.Status))
	if status == "" {
		status = issuereport.StatusOpen
	}
	q := detectedIssueScope(db.Model(&store.DetectedIssue{}), principal)
	if f.ProductID != "" {
		q = q.Where("product_id = ?", f.ProductID)
	}
	if op := strings.ToLower(strings.TrimSpace(f.Operation)); op != "" {
		q = q.Where("operation = ?", op)
	}
	if status != "all" {
		q = q.Where("status = ?", status)
	}
	var rows []store.DetectedIssue
	if err := q.Session(&gorm.Session{}).Order("last_seen_at desc").Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	var total int64
	if f.SkipCount || len(rows) < limit {
		total = int64(len(rows))
	} else {
		if err := q.Session(&gorm.Session{}).Count(&total).Error; err != nil {
			return nil, 0, err
		}
	}
	out := make([]issuereport.Record, 0, len(rows))
	for _, row := range rows {
		out = append(out, modelToIssueRecord(row))
	}
	return out, total, nil
}

func getDetectedIssueForPrincipal(db *gorm.DB, cfg *config.Config, principal *middleware.Principal, issueID string) (issuereport.Record, error) {
	syncFailedUploadSessionsToIssues(db, cfg, "")
	var row store.DetectedIssue
	err := db.Where("id = ?", strings.TrimSpace(issueID)).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !canAccessDetectedIssue(principal, row)) {
		return issuereport.Record{}, errors.New("detected issue not found")
	}
	if err != nil {
		return issuereport.Record{}, err
	}
	return modelToIssueRecord(row), nil
}

func updateDetectedIssueStatusForPrincipal(db *gorm.DB, principal *middleware.Principal, issueID, status, reportedURL string) (issuereport.Record, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case issuereport.StatusOpen, issuereport.StatusReported, issuereport.StatusDismissed:
	default:
		return issuereport.Record{}, errors.New("status must be open, reported, or dismissed")
	}
	var row store.DetectedIssue
	err := db.Where("id = ?", strings.TrimSpace(issueID)).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !canAccessDetectedIssue(principal, row)) {
		return issuereport.Record{}, errors.New("detected issue not found")
	}
	if err != nil {
		return issuereport.Record{}, err
	}
	updates := map[string]any{"status": status}
	if u := strings.TrimSpace(reportedURL); u != "" {
		parsed, uErr := url.Parse(u)
		if uErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return issuereport.Record{}, errors.New("reported_url must be a valid http or https URL")
		}
		updates["reported_url"] = u
	}
	if err := db.Model(&row).Updates(updates).Error; err != nil {
		return issuereport.Record{}, err
	}
	if err := db.Where("id = ?", row.ID).First(&row).Error; err != nil {
		return issuereport.Record{}, err
	}
	return modelToIssueRecord(row), nil
}

func recordUploadFailureIssue(c *gin.Context, db *gorm.DB, cfg *config.Config, status int, code, msg, productID, variantID, releaseID string, extra map[string]string) {
	owner := ""
	if c != nil {
		if p := middleware.PrincipalFrom(c); p != nil {
			owner = p.TokenID
		}
	}
	recordServerDetectedIssue(db, cfg, detectedIssueInput{
		Source:       "upload",
		Operation:    issuereport.OperationUpload,
		Code:         code,
		Message:      msg,
		StatusCode:   status,
		ProductID:    productID,
		VariantID:    variantID,
		ReleaseID:    releaseID,
		OwnerTokenID: owner,
		Context:      extra,
	})
}

func AdminListDetectedIssues(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal := middleware.PrincipalFrom(c)
		productID := strings.TrimSpace(c.Query("product"))
		if productID != "" {
			p, err := findAdminProduct(db, productID)
			if err != nil || !principal.CanAccessProduct(p.ID) {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
				return
			}
			productID = p.ID
		}
		limit, _ := parseLimitOffset(c, 20, 100)
		items, total, err := listDetectedIssuesForPrincipal(db, cfg, principal, detectedIssueFilter{
			ProductID: productID,
			Operation: c.Query("operation"),
			Status:    c.Query("status"),
			Limit:     limit,
		})
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		repo := cfg.GetGitHubIssueRepo()
		resolvedRepo := issuereport.ResolveRepo(repo)
		enriched := make([]gin.H, 0, len(items))
		for _, item := range items {
			draft := buildStoredIssueDraft(item, resolvedRepo)
			enriched = append(enriched, gin.H{
				"issue":                item,
				"github_repo":          draft.Repo,
				"github_new_issue_url": draft.GitHubNewIssueURL,
			})
		}
		okJSON(c, http.StatusOK, gin.H{"items": enriched, "total": total, "github_repo": repo})
	}
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func containsDingSecretPrefix(s string) bool {
	for i := 0; i+19 <= len(s); {
		idx := strings.Index(s[i:], "SEC")
		if idx < 0 {
			return false
		}
		pos := i + idx
		if pos+19 <= len(s) {
			ok := true
			for j := pos + 3; j < pos+19; j++ {
				if !isASCIIAlphaNum(s[j]) {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		i = pos + 3
	}
	return false
}

func hasCaseInsensitiveASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for i := 0; i <= len(s)-n; i++ {
		if s[i] != first && s[i] != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// needsSanitizePass checks whether s could possibly be altered by
// issuereport.Sanitize(s, RedactionHints{}). Stored detected_issues fields are
// already sanitized on write, so this avoids running 12 regex passes per field
// when no redaction trigger is present while preserving byte-for-byte parity.
func needsSanitizePass(s string) bool {
	if s == "" {
		return false
	}
	if len(s) > storedDraftMaxMsgLen {
		return true
	}
	if s[0] <= ' ' || s[len(s)-1] <= ' ' {
		return true
	}
	if (s[0] >= 0x80 || s[len(s)-1] >= 0x80) && strings.TrimSpace(s) != s {
		return true
	}
	hasColon := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '=', '@', '\\':
			return true
		case ':':
			hasColon = true
		}
	}
	if strings.Contains(s, "-----BEGIN ") ||
		strings.Contains(s, "ffp_") ||
		strings.Contains(s, "github_pat_") ||
		strings.Contains(s, "ghp_") ||
		strings.Contains(s, "gho_") ||
		strings.Contains(s, "ghu_") ||
		strings.Contains(s, "ghs_") ||
		strings.Contains(s, "ghr_") ||
		strings.Contains(s, "AKIA") ||
		strings.Contains(s, "ASIA") ||
		strings.Contains(s, "/Users/") ||
		strings.Contains(s, "/home/") ||
		containsDingSecretPrefix(s) {
		return true
	}
	if hasCaseInsensitiveASCII(s, "bearer") ||
		(hasColon && (hasCaseInsensitiveASCII(s, "authorization") || hasCaseInsensitiveASCII(s, "x-auth-token"))) {
		return true
	}
	return false
}

func fastSanitizeStored(s string) string {
	if !needsSanitizePass(s) {
		return s
	}
	return issuereport.Sanitize(s, issuereport.RedactionHints{})
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func nonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// buildStoredIssueDraft produces the exact same Draft as
// issuereport.BuildDraft(rec, repo, "", "", nil, issuereport.RedactionHints{})
// while reusing the pre-resolved repository slug and skipping redundant
// 12-regex Sanitize passes on already-sanitized DB fields.
func buildStoredIssueDraft(rec issuereport.Record, resolvedRepo string) issuereport.Draft {
	title := rec.SuggestedTitle
	if title == "" {
		title = fmt.Sprintf("[%s] %s", nonEmptyTrimmed(rec.Operation, "aota"), nonEmptyTrimmed(rec.Summary, "Unexpected issue"))
	}
	if len(title) > storedDraftMaxTitleLen {
		title = truncateUTF8Bytes(title, storedDraftMaxTitleLen-3) + "..."
	}

	labels := append([]string(nil), rec.Labels...)

	var b strings.Builder
	b.Grow(512)
	b.WriteString("## Summary\n\n")
	b.WriteString(nonEmptyTrimmed(rec.Summary, rec.ErrorMessage))
	b.WriteString("\n\n## Environment\n\n")
	b.WriteString("- **Source**: `")
	b.WriteString(nonEmptyTrimmed(rec.Source, "unknown"))
	b.WriteString("`\n- **Operation**: `")
	b.WriteString(nonEmptyTrimmed(rec.Operation, "unknown"))
	b.WriteString("`\n")
	if rec.Category != "" {
		b.WriteString("- **Category**: `")
		b.WriteString(rec.Category)
		b.WriteString("` (severity: `")
		b.WriteString(nonEmptyTrimmed(rec.Severity, "medium"))
		b.WriteString("`)\n")
	}
	if rec.Version != "" {
		b.WriteString("- **Version**: `")
		b.WriteString(rec.Version)
		b.WriteString("`\n")
	}
	if rec.OS != "" || rec.Arch != "" {
		b.WriteString("- **OS / Arch**: `")
		b.WriteString(nonEmptyTrimmed(rec.OS, runtime.GOOS))
		b.WriteByte('/')
		b.WriteString(nonEmptyTrimmed(rec.Arch, runtime.GOARCH))
		b.WriteString("`\n")
	}
	if !rec.LastSeenAt.IsZero() {
		b.WriteString("- **Observed At (UTC)**: `")
		b.WriteString(rec.LastSeenAt.UTC().Format(time.RFC3339))
		b.WriteByte('`')
		if rec.Occurrences > 1 {
			b.WriteString(" (occurrences: ")
			b.WriteString(strconv.Itoa(rec.Occurrences))
			b.WriteByte(')')
		}
		b.WriteByte('\n')
	}

	b.WriteString("\n## Error Details\n\n")
	if rec.ErrorCode != "" {
		b.WriteString("- **Error Code**: `")
		b.WriteString(rec.ErrorCode)
		b.WriteString("`\n")
	}
	if rec.Command != "" {
		b.WriteString("- **Sanitized Command**: `")
		b.WriteString(fastSanitizeStored(rec.Command))
		b.WriteString("`\n")
	}
	b.WriteString("\n```text\n")
	b.WriteString(fastSanitizeStored(rec.ErrorMessage))
	b.WriteString("\n```\n")

	if len(rec.Context) > 0 {
		keys := make([]string, 0, len(rec.Context))
		for k := range rec.Context {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("\n## Context (Sanitized)\n\n")
		for _, k := range keys {
			b.WriteString("- **")
			b.WriteString(k)
			b.WriteString("**: `")
			b.WriteString(fastSanitizeStored(rec.Context[k]))
			b.WriteString("`\n")
		}
	}

	b.WriteString("\n---\n")
	b.WriteString("_Auto-detected by AOTA issue diagnostics. Tokens, private keys, presigned query strings, private server domains, and home paths were redacted before generating this report._\n")

	body := b.String()
	webBase := strings.TrimRight(strings.TrimSpace(os.Getenv("AOTA_GITHUB_WEB_BASE_URL")), "/")
	if webBase == "" {
		webBase = issuereport.DefaultGitHubWebBase
	}
	q := url.Values{}
	if title != "" {
		q.Set("title", title)
	}
	if body != "" {
		trimmed := body
		if len(trimmed) > storedDraftMaxURLBody {
			trimmed = truncateUTF8Bytes(trimmed, storedDraftMaxURLBody) + "\n\n_(truncated for URL length)_"
		}
		q.Set("body", trimmed)
	}
	if len(labels) > 0 {
		q.Set("labels", strings.Join(labels, ","))
	}
	return issuereport.Draft{
		IssueID:           rec.ID,
		Repo:              resolvedRepo,
		Title:             title,
		Body:              body,
		Labels:            labels,
		GitHubNewIssueURL: webBase + "/" + resolvedRepo + "/issues/new?" + q.Encode(),
	}
}

func AdminGetDetectedIssue(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		rec, err := getDetectedIssueForPrincipal(db, cfg, middleware.PrincipalFrom(c), c.Param("issueID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "detected issue not found")
			return
		}
		draft := issuereport.BuildDraft(rec, cfg.GetGitHubIssueRepo(), "", "", nil, issuereport.RedactionHints{})
		okJSON(c, http.StatusOK, gin.H{"issue": rec, "draft": draft})
	}
}

func AdminUpdateDetectedIssueStatus(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body struct {
			Status      string `json:"status"`
			ReportedURL string `json:"reported_url"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid payload")
			return
		}
		rec, err := updateDetectedIssueStatusForPrincipal(db, middleware.PrincipalFrom(c), c.Param("issueID"), body.Status, body.ReportedURL)
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				errJSON(c, http.StatusNotFound, "NOT_FOUND", "detected issue not found")
				return
			}
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		draft := issuereport.BuildDraft(rec, cfg.GetGitHubIssueRepo(), "", "", nil, issuereport.RedactionHints{})
		okJSON(c, http.StatusOK, gin.H{"issue": rec, "draft": draft})
	}
}
