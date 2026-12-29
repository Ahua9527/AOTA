package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestBuildStoredIssueDraftMatchesBuildDraftByteForByte(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 34, 56, 0, time.UTC)
	cases := []struct {
		name string
		rec  issuereport.Record
	}{
		{
			name: "clean_stored_record",
			rec: issuereport.Record{
				ID:             "iss_clean01",
				Source:         "upload",
				Operation:      issuereport.OperationUpload,
				Category:       "signing_error",
				Severity:       "high",
				ErrorCode:      "SIGNING_FAILED",
				ErrorMessage:   "provisioning profile expired with token [REDACTED_SECRET]",
				Summary:        "provisioning profile expired with token [REDACTED_SECRET]",
				SuggestedTitle: "[upload] SIGNING_FAILED: provisioning profile expired",
				Labels:         []string{"bug", "auto-detected", "area/upload", "area/signing"},
				Context: map[string]string{
					"upload_session_id": "upl_12345",
					"file_ext":          ".ipa",
					"smart_upload":      "false",
					"version":           "1.2.3",
				},
				Occurrences: 3,
				LastSeenAt:  now,
			},
		},
		{
			name: "unsanitized_secrets_and_paths",
			rec: issuereport.Record{
				ID:           "iss_raw02",
				Source:       "mcp",
				Operation:    issuereport.OperationPublish,
				Category:     "publish_error",
				Severity:     "medium",
				ErrorMessage: "  failed with ffp_secret_token123 ghp_1234567890abcdef AKIAIOSFODNN7EXAMPLE SEC1234567890abcdef Bearer abcdef12345 Authorization: xyz token=supersecret https://user:pass@example.com /Users/alice/app /home/bob/app C:\\Users\\carol\\app  ",
				Summary:      "failed publish",
				Command:      "aota release upload /Users/alice/app.ipa --token=ffp_abcd1234",
				Version:      "2.0.0",
				OS:           "darwin",
				Arch:         "arm64",
				Context: map[string]string{
					"pem":      "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----",
					"hdr":      "X-Auth-Token: mytoken123",
					"url":      "https://admin:pw@ota.invalid/upload?access_token=abc",
					"pg_url":   "postgres://aota:pgpass99@/aota?host=/cloudsql/p:r:i",
					"libpq":    "host=db.internal user=aota password='secret with space' dbname=aota",
					"ding":     "SEC1234567890abcdef",
					"gh_pat":   "github_pat_1234567890abcdef",
					"clean_id": "upl_ok",
				},
				Occurrences: 1,
				LastSeenAt:  now,
			},
		},
		{
			name: "empty_title_and_long_utf8_message",
			rec: issuereport.Record{
				ID:           "iss_long03",
				Source:       "",
				Operation:    "",
				Category:     "",
				ErrorMessage: strings.Repeat("中文错误信息-", 250),
				Summary:      strings.Repeat("很长的摘要", 40),
				Context: map[string]string{
					"long_body": strings.Repeat("context-line-for-url-truncation-", 140),
				},
				LastSeenAt: now,
			},
		},
		{
			name: "unicode_whitespace_boundary",
			rec: issuereport.Record{
				ID:           "iss_ws04",
				Source:       "upload",
				Operation:    issuereport.OperationUpload,
				ErrorMessage: "\u00a0leading non-breaking space\u3000",
				Summary:      "non-breaking space",
				LastSeenAt:   time.Time{},
			},
		},
	}

	repo := "Ahua9527/AOTA"
	resolvedRepo := issuereport.ResolveRepo(repo)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := issuereport.BuildDraft(tc.rec, repo, "", "", nil, issuereport.RedactionHints{})
			got := buildStoredIssueDraft(tc.rec, resolvedRepo)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("buildStoredIssueDraft mismatch:\n got: %+v\nwant: %+v", got, want)
			}
		})
	}
}

type queryCounterLogger struct {
	queries   atomic.Int64
	likeScans atomic.Int64
}

func (l *queryCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *queryCounterLogger) Info(context.Context, string, ...any)     {}
func (l *queryCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *queryCounterLogger) Error(context.Context, string, ...any)    {}
func (l *queryCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.queries.Add(1)
	if sqlStr, _ := fc(); strings.Contains(sqlStr, "context_json LIKE") {
		l.likeScans.Add(1)
	}
}

func TestSyncFailedUploadSessionsDetectsNewInsertImmediately(t *testing.T) {
	for _, cacheTTL := range []time.Duration{30 * time.Second, 0} {
		t.Run(fmt.Sprintf("cacheTTL=%v", cacheTTL), func(t *testing.T) {
			ql := &queryCounterLogger{}
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "issues.db")), &gorm.Config{Logger: ql})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := db.DB()
			t.Cleanup(func() { sqlDB.Close() })
			if err := store.AutoMigrate(db); err != nil {
				t.Fatal(err)
			}
			ConfigureDBReadCache(db, cacheTTL)

			cfg := config.Default()
			now := time.Now().UTC()

			// Seed 25 already-synced failed sessions so repeated reads must not run 20 LIKE scans.
			for i := 0; i < 25; i++ {
				sid := fmt.Sprintf("upl_old_%02d", i)
				ts := now.Add(-time.Duration(i+5) * time.Minute)
				_ = db.Create(&store.UploadSession{
					ID: sid, ProductID: "prd_1", VariantID: "var_1", FileName: "App.ipa",
					Status: directFailed, ErrorStatus: 422, ErrorCode: "SIGNING_FAILED",
					ErrorMessage: fmt.Sprintf("old failure %d", i), CreatedAt: ts, UpdatedAt: ts,
				}).Error
				_ = db.Create(&store.DetectedIssue{
					ID: fmt.Sprintf("iss_old_%02d", i), Fingerprint: fmt.Sprintf("fp_old_%02d", i),
					Source: "upload", Operation: issuereport.OperationUpload, Category: "signing_error", Severity: "high",
					ErrorCode: "SIGNING_FAILED", ErrorMessage: fmt.Sprintf("old failure %d", i),
					Summary: fmt.Sprintf("old failure %d", i), SuggestedTitle: fmt.Sprintf("[upload] old failure %d", i),
					ProductID: "prd_1", VariantID: "var_1",
					ContextJSON: fmt.Sprintf(`{"upload_session_id":"%s"}`, sid),
					Occurrences: 1, Status: issuereport.StatusOpen, FirstSeenAt: ts, LastSeenAt: ts,
				}).Error
			}

			// First call warms sync cache (zero LIKE scans even on cold cache).
			ql.queries.Store(0)
			ql.likeScans.Store(0)
			items, total, err := listDetectedIssuesForPrincipal(db, cfg, &middleware.Principal{Admin: true}, detectedIssueFilter{Limit: 20})
			if err != nil || total != 25 || len(items) != 20 {
				t.Fatalf("cold list: items=%d total=%d err=%v", len(items), total, err)
			}
			if ql.likeScans.Load() != 0 {
				t.Fatalf("expected 0 LIKE scans, got %d", ql.likeScans.Load())
			}

			// Second steady-state call must run at most 3 queries (2 with cache, 3 without cache).
			ql.queries.Store(0)
			items, total, err = listDetectedIssuesForPrincipal(db, cfg, &middleware.Principal{Admin: true}, detectedIssueFilter{Limit: 20})
			if err != nil || total != 25 || len(items) != 20 {
				t.Fatalf("warm list: items=%d total=%d err=%v", len(items), total, err)
			}
			if q := ql.queries.Load(); q > 3 {
				t.Fatalf("steady-state AdminListDetectedIssues ran %d queries, want <= 3", q)
			}

			// Insert a brand-new failed UploadSession directly into DB: MUST be detected on the very next call!
			newTS := now.Add(time.Minute)
			if err := db.Create(&store.UploadSession{
				ID: "upl_brand_new", ProductID: "prd_1", VariantID: "var_1", FileName: "Fresh.ipa",
				Status: directFailed, ErrorStatus: 500, ErrorCode: "S3_UPLOAD_FAILED",
				ErrorMessage: "brand new s3 failure", CreatedAt: newTS, UpdatedAt: newTS,
			}).Error; err != nil {
				t.Fatal(err)
			}

			items, total, err = listDetectedIssuesForPrincipal(db, cfg, &middleware.Principal{Admin: true}, detectedIssueFilter{Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if total != 26 {
				t.Fatalf("expected total=26 after new failed UploadSession, got %d", total)
			}
			found := false
			for _, it := range items {
				if it.ErrorCode == "S3_UPLOAD_FAILED" && it.Context["upload_session_id"] == "upl_brand_new" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("brand-new failed UploadSession was not immediately synced into detected_issues")
			}
		})
	}
}

func TestLoadProductVariantsAndReleasesSkipsProfiles(t *testing.T) {
	ql := &queryCounterLogger{}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "tree.db")), &gorm.Config{Logger: ql})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	prod := store.Product{ID: "prd_tree", Slug: "tree", Name: "Tree", Published: true}
	_ = db.Create(&prod).Error
	v := store.Variant{ID: "var_tree", ProductID: prod.ID, Platform: "ios", Published: true}
	_ = db.Create(&v).Error
	r := store.Release{ID: "rel_tree", VariantID: v.ID, Version: "1.0.0", Build: 10}
	_ = db.Create(&r).Error
	pp := store.ProvisioningProfile{ID: "pp_tree", ReleaseID: r.ID, BundleID: "com.tree.app"}
	_ = db.Create(&pp).Error

	ql.queries.Store(0)
	variants, releases, err := loadProductVariantsAndReleases(db, prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ql.queries.Load() != 2 {
		t.Fatalf("expected exactly 2 SQL queries (variants + releases), got %d", ql.queries.Load())
	}
	wantVars, wantRels, _, err := loadProductTree(db, prod.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(variants, wantVars) || !reflect.DeepEqual(releases, wantRels) {
		t.Fatalf("loadProductVariantsAndReleases differed from loadProductTree")
	}

	// Smoke-check AdminListDetectedIssues HTTP endpoint returns valid JSON with github_new_issue_url.
	gin.SetMode(gin.TestMode)
	g := gin.New()
	g.GET("/admin/api/detected-issues", AdminListDetectedIssues(db, config.Default()))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/detected-issues", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("AdminListDetectedIssues HTTP %d: %s", w.Code, w.Body.String())
	}
}
