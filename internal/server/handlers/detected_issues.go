package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

const maxStoredDetectedIssues = 200

var (
	detectedIssueMu     sync.Mutex
	detectedIssueSyncMu sync.Mutex
)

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
}

func serverRedactionHints(db *gorm.DB, cfg *config.Config) issuereport.RedactionHints {
	var secrets []string
	var serverURL, uploadURL string
	if cfg != nil {
		serverURL = cfg.GetPrimaryDomain()
		secrets = append(secrets, cfg.Auth.AdminTokens...)
		if cfg.Server.GitHubToken != "" {
			secrets = append(secrets, cfg.Server.GitHubToken)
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
	detectedIssueSyncMu.Lock()
	defer detectedIssueSyncMu.Unlock()

	q := db.Where("status = ? AND updated_at >= ?", directFailed, time.Now().Add(-7*24*time.Hour))
	if strings.TrimSpace(productID) != "" {
		q = q.Where("product_id = ?", strings.TrimSpace(productID))
	}
	var sessions []store.UploadSession
	if err := q.Order("updated_at desc").Limit(20).Find(&sessions).Error; err != nil || len(sessions) == 0 {
		return
	}
	for _, s := range sessions {
		// Skip if already synced (whether open, reported, or dismissed).
		var count int64
		needle := `%"upload_session_id":"` + s.ID + `"%`
		if err := db.Model(&store.DetectedIssue{}).Where("context_json LIKE ?", needle).Count(&count).Error; err == nil && count > 0 {
			continue
		}
		recordServerDetectedIssue(db, cfg, detectedIssueInput{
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
	}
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
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []store.DetectedIssue
	if err := q.Order("last_seen_at desc").Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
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
		enriched := make([]gin.H, 0, len(items))
		for _, item := range items {
			draft := issuereport.BuildDraft(item, repo, "", "", nil, issuereport.RedactionHints{})
			enriched = append(enriched, gin.H{
				"issue":                item,
				"github_repo":          draft.Repo,
				"github_new_issue_url": draft.GitHubNewIssueURL,
			})
		}
		okJSON(c, http.StatusOK, gin.H{"items": enriched, "total": total, "github_repo": repo})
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
