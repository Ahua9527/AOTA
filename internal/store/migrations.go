package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store/d1"
)

var remoteDBs sync.Map // *sql.DB -> bool

// IsRemoteDB reports whether db is backed by a remote database driver (such as
// Cloudflare D1) rather than a local SQLite file.
func IsRemoteDB(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return false
	}
	v, ok := remoteDBs.Load(sqlDB)
	return ok && v.(bool)
}

// OpenDBWithConfig opens either local SQLite or Cloudflare D1 according to cfg.
func OpenDBWithConfig(cfg *config.Config) (*gorm.DB, error) {
	if cfg != nil && cfg.Server.Database.Driver == "d1" {
		conn, err := d1.NewConnector(d1.Config{
			AccountID:  cfg.Server.Database.D1AccountID,
			DatabaseID: cfg.Server.Database.D1DatabaseID,
			APIToken:   cfg.Server.Database.D1APIToken,
		})
		if err != nil {
			return nil, err
		}
		sqlDB := sql.OpenDB(conn)
		sqlDB.SetMaxOpenConns(8)
		lg := logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
			SlowThreshold:             500 * time.Millisecond,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
		})
		db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
			PrepareStmt:              false,
			SkipDefaultTransaction:   true,
			DisableNestedTransaction: true,
			Logger:                   lg,
		})
		if err != nil {
			_ = sqlDB.Close()
			return nil, err
		}
		remoteDBs.Store(sqlDB, true)
		return db, nil
	}
	return OpenDB(cfg.Server.DBPath)
}

// OpenDB opens SQLite with WAL, busy_timeout, prepared statements, and tuned PRAGMAs.
//
// Connection PRAGMAs go in the DSN so the driver applies them when it opens
// each connection. Running them through the prepared-statement cache breaks
// the database: go-sqlite3 leaves a statement that returned a row (busy_timeout,
// journal_mode) active, the cache never closes it, and the single connection
// then holds an open transaction, so no write ever commits.
func OpenDB(dsn string) (*gorm.DB, error) {
	lg := logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
	})
	params := "_busy_timeout=5000&_synchronous=NORMAL&_cache_size=-64000"
	if !strings.Contains(dsn, ":memory:") && !strings.Contains(dsn, "mode=memory") {
		params += "&_journal_mode=WAL"
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := gorm.Open(sqlite.Open(dsn+sep+params), &gorm.Config{
		PrepareStmt:            true,
		SkipDefaultTransaction: true,
		Logger:                 lg,
	})
	if err != nil {
		return nil, err
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	// The driver has no DSN option for temp_store. Setting it returns no row,
	// so the cached statement completes and holds no transaction.
	if err := db.Exec("PRAGMA temp_store = MEMORY").Error; err != nil {
		return nil, err
	}
	return db, nil
}

func AutoMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(
		&Product{}, &Variant{}, &App{}, &Release{}, &AuthToken{},
		&Event{}, &IOSDevice{}, &DeviceAppBinding{}, &SystemSettings{},
		&UDIDNonce{}, &DeviceSession{}, &ProvisioningProfile{}, &AccessToken{}, &AccessTokenProduct{},
		&SigningPolicy{}, &SigningSecret{}, &ProductWebhook{}, &AdminWebhook{}, &ShareLink{}, &ServerKey{}, &UploadSession{}, &UploadReceipt{}, &ObjectCleanup{}, &DetectedIssue{}, &ResignJob{},
	); err != nil {
		return err
	}
	if err := reconcileSchemaIndexes(db); err != nil {
		return err
	}
	if err := migrateLegacyApps(db); err != nil {
		return err
	}
	if err := importObjectCleanups(db); err != nil {
		return err
	}
	if db.Migrator().HasColumn(&SystemSettings{}, "bundle_id_prefix") {
		_ = db.Migrator().DropColumn(&SystemSettings{}, "bundle_id_prefix")
	}
	var settings SystemSettings
	if err := db.Where("id = ?", "default").First(&settings).Error; err == gorm.ErrRecordNotFound {
		return db.Create(&SystemSettings{
			ID: "default", PrimaryDomain: "http://localhost:8000",
			SecondaryDomains: "[]", Organization: "AOTA Distribution", UpdatedAt: time.Now(),
		}).Error
	}
	return nil
}

// legacyDroppedIndexes lists poisoned, superseded, and strictly redundant
// left-prefix indexes from earlier schemas. Dropping them is metadata-only,
// idempotent, and leaves all table rows untouched.
var legacyDroppedIndexes = []string{
	// Poisoned low-cardinality boolean index that caused SQLite/D1 to scan
	// all non-LAN releases across every product on /latest and /appcast.xml.
	"idx_releases_lan_only",
	// Upgraded to composite indexes with trailing sort/filter columns.
	"idx_events_status",
	"idx_events_error_code",
	"idx_releases_app_created",
	"idx_upload_sessions_status",
	// Strictly redundant single-column left-prefix indexes shadowed by composites.
	"idx_events_variant_id",
	"idx_releases_variant_id",
	"idx_releases_app_id",
	"idx_device_app_bindings_variant_id",
	"idx_ud_id_nonces_browser_token_hash",
	"idx_variants_platform",
	"idx_variants_product_id",
}

// customSchemaIndexes lists expression and partial SQLite indexes that cannot
// be declared with portable GORM struct tags. Must stay in lockstep with
// deploy/cloudflare/migrations/0002_perf_indexes.sql (verified by
// TestD1MigrationSchemaMatchesAutoMigrate).
var customSchemaIndexes = []struct {
	name string
	ddl  string
}{
	{
		name: "idx_ios_devices_ud_id_lower",
		ddl:  "CREATE INDEX IF NOT EXISTS `idx_ios_devices_ud_id_lower` ON `ios_devices`(LOWER(`ud_id`))",
	},
	{
		name: "idx_releases_lan_only_active",
		ddl:  "CREATE INDEX IF NOT EXISTS `idx_releases_lan_only_active` ON `releases`(`id`,`sha256`,`size_bytes`,`lan_only`) WHERE `lan_only`",
	},
}

// reconcileSchemaIndexes drops legacy poisoned/superseded/redundant indexes on
// upgraded databases and creates SQLite expression/partial indexes. It queries
// sqlite_master once so warm restarts execute zero DDL write statements.
func reconcileSchemaIndexes(db *gorm.DB) error {
	var names []string
	if err := db.Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_autoindex_%'").Scan(&names).Error; err != nil {
		return err
	}
	existing := make(map[string]struct{}, len(names))
	for _, n := range names {
		existing[n] = struct{}{}
	}
	for _, idx := range legacyDroppedIndexes {
		if _, ok := existing[idx]; !ok {
			continue
		}
		if err := db.Exec("DROP INDEX IF EXISTS `" + idx + "`").Error; err != nil {
			return fmt.Errorf("drop legacy index %s: %w", idx, err)
		}
	}
	for _, idx := range customSchemaIndexes {
		if _, ok := existing[idx.name]; ok {
			continue
		}
		if err := db.Exec(idx.ddl).Error; err != nil {
			return fmt.Errorf("create index %s: %w", idx.name, err)
		}
	}
	return nil
}

// ApplyStorageBootstrap ensures the default SystemSettings row exists and
// applies declarative storage/domain environment overrides for stateless deployments.
func ApplyStorageBootstrap(db *gorm.DB, cfg *config.Config) error {
	if db == nil || cfg == nil {
		return nil
	}
	var s SystemSettings
	err := db.Where("id = ?", "default").First(&s).Error
	if err == gorm.ErrRecordNotFound {
		s = SystemSettings{
			ID:               "default",
			PrimaryDomain:    firstNonEmpty(cfg.GetPrimaryDomain(), "http://localhost:8000"),
			SecondaryDomains: "[]",
			Organization:     firstNonEmpty(cfg.GetOrganization(), "AOTA Distribution"),
			StorageType:      firstNonEmpty(cfg.Server.Storage.Type, "local"),
			UpdatedAt:        time.Now(),
		}
		if err := db.Create(&s).Error; err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	updates := map[string]any{}
	st := cfg.Server.Storage
	if st.Type != "" && s.StorageType != st.Type {
		updates["storage_type"] = st.Type
	}
	if st.S3Endpoint != "" && s.S3Endpoint != st.S3Endpoint {
		updates["s3_endpoint"] = st.S3Endpoint
	}
	if st.S3Bucket != "" && s.S3Bucket != st.S3Bucket {
		updates["s3_bucket"] = st.S3Bucket
	}
	if st.S3AccessKey != "" && s.S3AccessKey != st.S3AccessKey {
		updates["s3_access_key"] = st.S3AccessKey
	}
	if st.S3SecretKey != "" && s.S3SecretKey != st.S3SecretKey {
		updates["s3_secret_key"] = st.S3SecretKey
	}
	if st.S3PublicURL != "" && s.S3PublicURL != st.S3PublicURL {
		updates["s3_public_url"] = st.S3PublicURL
	}
	if st.UploadDomain != "" && s.UploadDomain != st.UploadDomain {
		updates["upload_domain"] = st.UploadDomain
	}
	if (s.PrimaryDomain == "" || s.PrimaryDomain == "http://localhost:8000") &&
		cfg.GetPrimaryDomain() != "" && cfg.GetPrimaryDomain() != "http://localhost:8000" {
		updates["primary_domain"] = cfg.GetPrimaryDomain()
	}
	if (s.Organization == "" || s.Organization == "AOTA Distribution") &&
		cfg.GetOrganization() != "" && cfg.GetOrganization() != "AOTA Distribution" {
		updates["organization"] = cfg.GetOrganization()
	}
	if len(updates) == 0 {
		return nil
	}
	updates["updated_at"] = time.Now()
	return db.Model(&SystemSettings{}).Where("id = ?", "default").Updates(updates).Error
}

// importObjectCleanups moves the tasks earlier versions queued in
// object_cleanups without a target into object_cleanup_tasks, where they keep
// the old behavior. It runs at every start, so tasks queued during a rollback
// are picked up too. Tasks with a target stay: #43 stored the endpoint without
// its trailing slashes, and "/gateway//" and "/gateway/" can be different
// stores, so their route is unknown and deleting them could hit another store.
func importObjectCleanups(db *gorm.DB) error {
	if !db.Migrator().HasTable("object_cleanups") {
		return nil
	}
	// Migrator.HasColumn reports an error as "no column", which here would
	// move #43's targeted tasks, so read the columns directly.
	var targetColumns int64
	if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('object_cleanups') WHERE name IN ('s3_endpoint', 's3_bucket')").Scan(&targetColumns).Error; err != nil {
		return err
	}
	untargeted := "1 = 1"
	if targetColumns > 0 {
		untargeted = "COALESCE(s3_endpoint, '') = '' AND COALESCE(s3_bucket, '') = ''"
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT OR IGNORE INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) SELECT object_key, '', '', created_at FROM object_cleanups WHERE " + untargeted).Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM object_cleanups WHERE " + untargeted).Error
	})
	if err != nil {
		return err
	}
	var kept int64
	if err := db.Table("object_cleanups").Count(&kept).Error; err != nil {
		return err
	}
	if kept > 0 {
		log.Printf("[store] %d S3 objects queued for deletion by an earlier version stay in object_cleanups: their original route is unknown, delete them by hand", kept)
	}
	return nil
}

func migrateLegacyApps(db *gorm.DB) error {
	var apps []App
	if err := db.Find(&apps).Error; err != nil || len(apps) == 0 {
		return err
	}
	for _, app := range apps {
		product, err := ensureLegacyProduct(db, app)
		if err != nil {
			return err
		}
		variant, err := ensureLegacyVariant(db, product, app)
		if err != nil {
			return err
		}
		for _, m := range []any{&Release{}, &DeviceAppBinding{}, &UDIDNonce{}} {
			if err := db.Model(m).Where("app_id = ? AND (variant_id = '' OR variant_id IS NULL)", app.ID).
				Update("variant_id", variant.ID).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func ensureLegacyProduct(db *gorm.DB, app App) (Product, error) {
	var product Product
	err := db.Where("legacy_app_id = ?", app.ID).First(&product).Error
	if err == nil {
		if product.Slug == "" {
			product.Slug = nextProductSlug(db, app.Name, app.ID)
			if err := db.Model(&product).Update("slug", product.Slug).Error; err != nil {
				return Product{}, err
			}
		}
		return product, nil
	}
	if err != gorm.ErrRecordNotFound {
		return Product{}, err
	}
	legacyID := app.ID
	product = Product{
		ID: "prd_" + randHexN(8), Slug: nextProductSlug(db, app.Name, app.ID),
		Name:     firstNonEmpty(app.Name, app.BundleID, app.ApplicationID, app.ID),
		IconPath: app.IconPath, Published: app.Published, LegacyAppID: &legacyID,
	}
	if err := db.Select("*").Create(&product).Error; err != nil {
		return Product{}, err
	}
	if !app.Published {
		product.Published = false
		return product, db.Model(&product).Update("published", false).Error
	}
	return product, nil
}

func ensureLegacyVariant(db *gorm.DB, product Product, app App) (Variant, error) {
	var variant Variant
	err := db.Where("legacy_app_id = ?", app.ID).First(&variant).Error
	if err == nil {
		return variant, nil
	}
	if err != gorm.ErrRecordNotFound {
		return Variant{}, err
	}
	legacyID := app.ID
	ident := firstNonEmpty(app.BundleID, app.ApplicationID, app.ID)
	variant = Variant{
		ID: "var_" + randHexN(8), ProductID: product.ID, Platform: app.Platform,
		Identifier: ident, DisplayName: firstNonEmpty(app.Name, product.Name, ident),
		InstallerType: installerTypeForPlatform(app.Platform), Published: app.Published, LegacyAppID: &legacyID,
	}
	if err := db.Select("*").Create(&variant).Error; err != nil {
		return Variant{}, err
	}
	if !app.Published {
		variant.Published = false
		return variant, db.Model(&variant).Update("published", false).Error
	}
	return variant, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func installerTypeForPlatform(platform string) string {
	return map[string]string{"ios": "ipa", "android": "apk", "macos": "dmg", "windows": "exe", "linux": "appimage"}[strings.ToLower(platform)]
}

func nextProductSlug(db *gorm.DB, name, fallback string) string {
	base := firstNonEmpty(slugify(name), slugify(fallback), "product")
	var existing []string
	db.Model(&Product{}).Where("slug = ? OR slug LIKE ?", base, base+"-%").Pluck("slug", &existing)
	used := make(map[string]struct{}, len(existing))
	for _, s := range existing {
		used[s] = struct{}{}
	}
	if _, ok := used[base]; !ok {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, ok := used[cand]; !ok {
			return cand
		}
	}
}

func slugify(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func randHexN(n int) string {
	if n <= 0 {
		return ""
	}
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n)
	}
	return hex.EncodeToString(buf)[:n]
}
