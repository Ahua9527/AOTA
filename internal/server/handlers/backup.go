package handlers

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	backupKeyPrefix             = "backups/aota-"
	backupKeySuffix             = ".db.gz"
	backupJSONSuffix            = ".json.gz"
	backupPollInterval          = 5 * time.Minute
	backupRetryInterval         = time.Hour
	scheduledBackupTimeout      = 15 * time.Minute
	defaultBackupHours          = 24
	defaultBackupKeep           = 7
	backupCopyBufSize           = 256 * 1024
	backupJSONBufSize           = 64 * 1024
	backupLogicalChunkSize      = 500
	backupLogicalLargeChunkSize = 100
)

var (
	backupMu         sync.Mutex
	errBackupRunning = errors.New("a backup is already running")
	errBackupNoS3    = errors.New("backups need S3/R2 credentials in system settings")
)

type backupResult struct {
	Key       string    `json:"key"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
	Deleted   int       `json:"deleted"`
}

// backupSchedule returns the interval and copies to keep, using the defaults
// when the settings row predates these columns or was saved without them.
func backupSchedule(s store.SystemSettings) (time.Duration, int) {
	hours, keep := s.BackupIntervalHours, s.BackupKeep
	if hours <= 0 {
		hours = defaultBackupHours
	}
	if keep <= 0 {
		keep = defaultBackupKeep
	}
	return time.Duration(hours) * time.Hour, keep
}

// RunBackupScheduler starts a backup whenever one is due. A failed attempt is
// retried after backupRetryInterval rather than on every poll.
func RunBackupScheduler(db *gorm.DB) {
	var lastAttempt time.Time
	ticker := time.NewTicker(backupPollInterval)
	defer ticker.Stop()
	for range ticker.C {
		var s store.SystemSettings
		if err := db.Where("id = ?", "default").First(&s).Error; err != nil {
			log.Printf("[backup] load settings: %v", err)
			continue
		}
		interval, _ := backupSchedule(s)
		if !s.BackupEnabled || time.Since(lastAttempt) < backupRetryInterval || (s.LastBackupAt != nil && time.Since(*s.LastBackupAt) < interval) {
			continue
		}
		lastAttempt = time.Now()
		if _, err := runScheduledBackup(db, scheduledBackupTimeout); err != nil && !errors.Is(err, errBackupRunning) {
			log.Printf("[backup] %v", err)
		}
	}
}

// runScheduledBackup executes a backup with a bounded context deadline so a
// hung S3/storage endpoint cannot hold backupMu indefinitely.
func runScheduledBackup(db *gorm.DB, timeout time.Duration) (backupResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return runBackup(ctx, db)
}

// runBackup uploads a gzipped snapshot of the database to S3, deletes copies
// beyond the configured count, and records the outcome in system settings.
func runBackup(ctx context.Context, db *gorm.DB) (backupResult, error) {
	if !backupMu.TryLock() {
		return backupResult{}, errBackupRunning
	}
	defer backupMu.Unlock()
	var s store.SystemSettings
	if err := db.WithContext(ctx).Where("id = ?", "default").First(&s).Error; err != nil {
		return backupResult{}, err
	}
	res, err := uploadBackup(ctx, db, s)
	status := map[string]any{"last_backup_error": ""}
	if err != nil {
		status["last_backup_error"] = err.Error()
	}
	if res.Key != "" { // uploaded, even if deleting old copies failed
		status["last_backup_at"], status["last_backup_key"] = res.CreatedAt, res.Key
	}
	// Record status with a fresh bounded context so a timed-out upload still
	// persists last_backup_error without hanging if the DB is remote.
	recordCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if dbErr := db.WithContext(recordCtx).Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(status).Error; dbErr != nil && err == nil {
		err = dbErr
	}
	return res, err
}

func uploadBackup(ctx context.Context, db *gorm.DB, s store.SystemSettings) (backupResult, error) {
	if s.S3Endpoint == "" || s.S3Bucket == "" || s.S3AccessKey == "" || s.S3SecretKey == "" {
		return backupResult{}, errBackupNoS3
	}
	dir, err := os.MkdirTemp("", "aota-backup-")
	if err != nil {
		return backupResult{}, err
	}
	defer os.RemoveAll(dir)
	now := time.Now().UTC()
	isRemote := store.IsRemoteDB(db)
	archiveName := "aota.db.gz"
	suffix := backupKeySuffix
	if isRemote {
		archiveName = "aota.json.gz"
		suffix = backupJSONSuffix
	}
	archive := filepath.Join(dir, archiveName)
	if isRemote {
		if err := snapshotLogicalJSONContext(ctx, db, archive); err != nil {
			return backupResult{}, err
		}
	} else {
		rawDB := filepath.Join(dir, "aota.db")
		if err := snapshotDatabaseContext(ctx, db, rawDB, archive); err != nil {
			return backupResult{}, err
		}
		_ = os.Remove(rawDB)
	}
	f, err := os.Open(archive)
	if err != nil {
		return backupResult{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return backupResult{}, err
	}
	res := backupResult{Key: backupKeyPrefix + now.Format("20060102T150405Z") + suffix, SizeBytes: info.Size(), CreatedAt: now}
	client := s3client.NewClient(s.S3Endpoint, s.S3Bucket, s.S3AccessKey, s.S3SecretKey)
	if err := client.Upload(ctx, res.Key, f, "application/gzip"); err != nil {
		return backupResult{}, err
	}
	keys, err := client.List(ctx, backupKeyPrefix)
	if err != nil {
		return res, err
	}
	_, keep := backupSchedule(s)
	for _, k := range backupKeysToDelete(keys, keep) {
		if err := client.Delete(ctx, k); err != nil {
			return res, errors.New("backup uploaded but deleting old copy " + k + " failed: " + err.Error())
		}
		res.Deleted++
	}
	return res, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr *ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

// snapshotDatabase writes a consistent copy of the live database to dbPath
// with VACUUM INTO and gzips it to archive.
func snapshotDatabase(db *gorm.DB, dbPath, archive string) error {
	return snapshotDatabaseContext(context.Background(), db, dbPath, archive)
}

func snapshotDatabaseContext(ctx context.Context, db *gorm.DB, dbPath, archive string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := vacuumDatabaseInto(ctx, db, dbPath); err != nil {
		return errors.New("database snapshot failed: " + err.Error())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.Open(dbPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(archive)
	if err != nil {
		return err
	}
	zw, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	if err != nil {
		dst.Close()
		_ = os.Remove(archive)
		return err
	}
	buf := make([]byte, backupCopyBufSize)
	if _, err := io.CopyBuffer(zw, &ctxReader{ctx: ctx, r: src}, buf); err != nil {
		zw.Close()
		dst.Close()
		_ = os.Remove(archive)
		return err
	}
	if err := zw.Close(); err != nil {
		dst.Close()
		_ = os.Remove(archive)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(archive)
		return err
	}
	return nil
}

// vacuumDatabaseInto runs VACUUM INTO on a dedicated short-lived SQLite
// connection for file-backed databases so WAL readers and writers on the main
// server connection pool remain unblocked. In-memory databases fall back to db.
func vacuumDatabaseInto(ctx context.Context, db *gorm.DB, dbPath string) error {
	if mainFile := sqliteMainFilePath(ctx, db); mainFile != "" {
		snapDB, err := sql.Open(sqlite.DriverName, sqliteSnapshotDSN(mainFile))
		if err != nil {
			return err
		}
		defer snapDB.Close()
		snapDB.SetMaxOpenConns(1)
		_, err = snapDB.ExecContext(ctx, "VACUUM INTO ?", dbPath)
		return err
	}
	return db.WithContext(ctx).Exec("VACUUM INTO ?", dbPath).Error
}

func sqliteMainFilePath(ctx context.Context, db *gorm.DB) string {
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return ""
	}
	rows, err := sqlDB.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return ""
		}
		if name == "main" {
			file = strings.TrimSpace(file)
			if file == "" || strings.EqualFold(file, ":memory:") {
				return ""
			}
			return file
		}
	}
	return ""
}

func sqliteSnapshotDSN(mainFile string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(mainFile),
		RawQuery: "_journal_mode=WAL&_busy_timeout=15000",
	}
	return u.String()
}

type logicalJSONWriter struct {
	bw         *bufio.Writer
	rowBuf     bytes.Buffer
	rowEnc     *json.Encoder
	tableCount int
}

func newLogicalJSONWriter(w io.Writer) *logicalJSONWriter {
	lw := &logicalJSONWriter{
		bw: bufio.NewWriterSize(w, backupJSONBufSize),
	}
	lw.rowEnc = json.NewEncoder(&lw.rowBuf)
	return lw
}

func (w *logicalJSONWriter) startDocument(exportedAt time.Time) error {
	if _, err := w.bw.WriteString(`{"version":1,"exported_at":`); err != nil {
		return err
	}
	ts, err := json.Marshal(exportedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	if _, err := w.bw.Write(ts); err != nil {
		return err
	}
	_, err = w.bw.WriteString(`,"tables":{`)
	return err
}

func (w *logicalJSONWriter) startTable(name string) error {
	if w.tableCount > 0 {
		if err := w.bw.WriteByte(','); err != nil {
			return err
		}
	}
	w.tableCount++
	if err := w.bw.WriteByte('"'); err != nil {
		return err
	}
	if _, err := w.bw.WriteString(name); err != nil {
		return err
	}
	_, err := w.bw.WriteString(`":[`)
	return err
}

func (w *logicalJSONWriter) writeRow(row any, firstRow bool) error {
	if !firstRow {
		if err := w.bw.WriteByte(','); err != nil {
			return err
		}
	}
	w.rowBuf.Reset()
	if err := w.rowEnc.Encode(row); err != nil {
		return err
	}
	encoded := bytes.TrimSuffix(w.rowBuf.Bytes(), []byte{'\n'})
	_, err := w.bw.Write(encoded)
	if w.rowBuf.Cap() > 1<<20 {
		w.rowBuf = bytes.Buffer{}
		w.rowEnc = json.NewEncoder(&w.rowBuf)
	}
	return err
}

func (w *logicalJSONWriter) endTable() error {
	return w.bw.WriteByte(']')
}

func (w *logicalJSONWriter) endDocument() error {
	if _, err := w.bw.WriteString("}}\n"); err != nil {
		return err
	}
	return w.bw.Flush()
}

func streamTableKeyset[T any](
	ctx context.Context,
	db *gorm.DB,
	w *logicalJSONWriter,
	tableName string,
	pkCols []string,
	chunkSize int,
	cursorFn func(*T) []any,
) error {
	if err := w.startTable(tableName); err != nil {
		return err
	}

	var orderClause, whereClause string
	if len(pkCols) == 1 {
		orderClause = pkCols[0] + " ASC"
		whereClause = pkCols[0] + " > ?"
	} else {
		orderParts := make([]string, len(pkCols))
		placeholders := make([]string, len(pkCols))
		for i, col := range pkCols {
			orderParts[i] = col + " ASC"
			placeholders[i] = "?"
		}
		orderClause = strings.Join(orderParts, ", ")
		whereClause = "(" + strings.Join(pkCols, ", ") + ") > (" + strings.Join(placeholders, ", ") + ")"
	}

	chunk := make([]T, 0, chunkSize)
	var cursor []any
	hasCursor := false
	firstRow := true

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		clear(chunk)
		chunk = chunk[:0]

		q := db.WithContext(ctx).Order(orderClause).Limit(chunkSize)
		if hasCursor {
			q = q.Where(whereClause, cursor...)
		}
		if err := q.Find(&chunk).Error; err != nil {
			return errors.New("logical backup failed on " + tableName + ": " + err.Error())
		}
		if len(chunk) == 0 {
			break
		}
		for i := range chunk {
			if err := w.writeRow(&chunk[i], firstRow); err != nil {
				return err
			}
			firstRow = false
		}
		cursor = cursorFn(&chunk[len(chunk)-1])
		hasCursor = true
		if len(chunk) < chunkSize {
			break
		}
	}
	return w.endTable()
}

// snapshotLogicalJSON exports all application tables from a remote database
// (such as PostgreSQL / Cloud SQL or Cloudflare D1, where SQLite VACUUM INTO a
// local path is unsupported) into a versioned gzipped JSON archive by streaming
// keyset-paginated chunks.
func snapshotLogicalJSON(db *gorm.DB, archive string) error {
	return snapshotLogicalJSONContext(context.Background(), db, archive)
}

func snapshotLogicalJSONContext(ctx context.Context, db *gorm.DB, archive string) error {
	return snapshotLogicalJSONChunked(ctx, db, archive, backupLogicalChunkSize, backupLogicalLargeChunkSize)
}

func snapshotLogicalJSONChunked(ctx context.Context, db *gorm.DB, archive string, chunkSize, largeChunkSize int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if chunkSize <= 0 {
		chunkSize = backupLogicalChunkSize
	}
	if largeChunkSize <= 0 {
		largeChunkSize = backupLogicalLargeChunkSize
	}

	dst, err := os.Create(archive)
	if err != nil {
		return err
	}
	cleanup := func(retErr error) error {
		_ = dst.Close()
		_ = os.Remove(archive)
		return retErr
	}

	zw, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	if err != nil {
		return cleanup(err)
	}
	cleanupAll := func(retErr error) error {
		_ = zw.Close()
		return cleanup(retErr)
	}

	lw := newLogicalJSONWriter(zw)
	if err := lw.startDocument(time.Now().UTC()); err != nil {
		return cleanupAll(err)
	}

	steps := []func() error{
		func() error {
			return streamTableKeyset(ctx, db, lw, "access_token_products", []string{"token_id", "product_id"}, chunkSize,
				func(r *store.AccessTokenProduct) []any { return []any{r.TokenID, r.ProductID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "access_tokens", []string{"id"}, chunkSize,
				func(r *store.AccessToken) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "admin_webhooks", []string{"id"}, chunkSize,
				func(r *store.AdminWebhook) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "apps", []string{"id"}, chunkSize,
				func(r *store.App) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "detected_issues", []string{"id"}, chunkSize,
				func(r *store.DetectedIssue) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "device_app_bindings", []string{"id"}, chunkSize,
				func(r *store.DeviceAppBinding) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "device_sessions", []string{"token_hash"}, chunkSize,
				func(r *store.DeviceSession) []any { return []any{r.TokenHash} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "events", []string{"id"}, chunkSize,
				func(r *store.Event) []any { return []any{int64(r.ID)} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "ios_devices", []string{"id"}, chunkSize,
				func(r *store.IOSDevice) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "object_cleanup_tasks", []string{"object_key", "s3_endpoint", "s3_bucket"}, chunkSize,
				func(r *store.ObjectCleanup) []any { return []any{r.ObjectKey, r.S3Endpoint, r.S3Bucket} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "product_webhooks", []string{"product_id"}, chunkSize,
				func(r *store.ProductWebhook) []any { return []any{r.ProductID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "products", []string{"id"}, chunkSize,
				func(r *store.Product) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "provisioning_profiles", []string{"id"}, largeChunkSize,
				func(r *store.ProvisioningProfile) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "releases", []string{"id"}, chunkSize,
				func(r *store.Release) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "resign_jobs", []string{"id"}, chunkSize,
				func(r *store.ResignJob) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "server_keys", []string{"name"}, chunkSize,
				func(r *store.ServerKey) []any { return []any{r.Name} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "share_links", []string{"id"}, chunkSize,
				func(r *store.ShareLink) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "signing_policies", []string{"variant_id"}, chunkSize,
				func(r *store.SigningPolicy) []any { return []any{r.VariantID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "signing_secrets", []string{"scope", "name"}, largeChunkSize,
				func(r *store.SigningSecret) []any { return []any{r.Scope, r.Name} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "system_settings", []string{"id"}, chunkSize,
				func(r *store.SystemSettings) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "ud_id_nonces", []string{"nonce"}, chunkSize,
				func(r *store.UDIDNonce) []any { return []any{r.Nonce} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "upload_receipts", []string{"variant_id", "request_key"}, chunkSize,
				func(r *store.UploadReceipt) []any { return []any{r.VariantID, r.RequestKey} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "upload_sessions", []string{"id"}, chunkSize,
				func(r *store.UploadSession) []any { return []any{r.ID} })
		},
		func() error {
			return streamTableKeyset(ctx, db, lw, "variants", []string{"id"}, chunkSize,
				func(r *store.Variant) []any { return []any{r.ID} })
		},
	}

	for _, step := range steps {
		if err := step(); err != nil {
			return cleanupAll(err)
		}
	}

	if err := lw.endDocument(); err != nil {
		return cleanupAll(err)
	}
	if err := zw.Close(); err != nil {
		return cleanup(err)
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(archive)
		return err
	}
	return nil
}

// backupKeysToDelete returns the backup keys beyond the newest keep. Keys
// embed a UTC timestamp, so they sort by age; other objects are ignored.
func backupKeysToDelete(keys []string, keep int) []string {
	var backups []string
	for _, k := range keys {
		if strings.HasPrefix(k, backupKeyPrefix) && (strings.HasSuffix(k, backupKeySuffix) || strings.HasSuffix(k, backupJSONSuffix)) {
			backups = append(backups, k)
		}
	}
	if len(backups) <= keep {
		return nil
	}
	sort.Strings(backups)
	return backups[:len(backups)-keep]
}

// AdminRunBackup runs one backup now.
func AdminRunBackup(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		res, err := runBackup(c.Request.Context(), db)
		switch {
		case errors.Is(err, errBackupRunning):
			errJSON(c, http.StatusConflict, "BACKUP_RUNNING", err.Error())
		case errors.Is(err, errBackupNoS3):
			errJSON(c, http.StatusBadRequest, "S3_NOT_CONFIGURED", err.Error())
		case err != nil:
			errJSON(c, http.StatusBadGateway, "BACKUP_FAILED", err.Error())
		default:
			okJSON(c, http.StatusOK, res)
		}
	}
}
