package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store/d1"
)

const (
	schemaFingerprintKey   = "schema_fingerprint"
	schemaMigrationVersion = "v1"
)

var (
	remoteDBs sync.Map // *sql.DB -> bool

	schemaFingerprintOnce sync.Once
	schemaFingerprintVal  string
	schemaFingerprintErr  error
)

// IsRemoteDB reports whether db is backed by a remote database driver (such as
// PostgreSQL / Cloud SQL or Cloudflare D1) rather than a local SQLite file.
func IsRemoteDB(db *gorm.DB) bool {
	if IsPostgresDB(db) {
		return true
	}
	return IsD1DB(db)
}

// OpenDBFromConfig is an alias for OpenDBWithConfig.
func OpenDBFromConfig(cfg *config.Config) (*gorm.DB, error) {
	return OpenDBWithConfig(cfg)
}

// OpenDBWithConfig opens local SQLite, PostgreSQL / Cloud SQL, or Cloudflare D1
// according to cfg.
func OpenDBWithConfig(cfg *config.Config) (*gorm.DB, error) {
	if cfg != nil {
		switch cfg.Server.Database.Driver {
		case "postgres":
			return OpenPostgresDB(cfg.Server.Database.DSN, cfg.Server.Serverless)
		case "d1":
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
	return OpenDB("")
}

// OpenDB opens SQLite with WAL, busy_timeout, prepared statements, and tuned PRAGMAs.
//
// File-backed databases use a split WAL pool (single writer with
// _txlock=immediate + concurrent query-only readers with mmap) so slow reads
// never block writes, /healthz pings, or concurrent point reads. In-memory
// databases keep a single connection because separate pools cannot share one
// private :memory: database.
//
// Connection PRAGMAs go in the DSN or connection-init hook so the driver
// applies them when it opens each connection. Running row-returning PRAGMAs
// through a prepared-statement cache breaks the database: go-sqlite3 leaves a
// statement that returned a row (busy_timeout, journal_mode) active, the cache
// never closes it, and the connection then holds an open transaction, so no
// write ever commits.
func OpenDB(dsn string) (*gorm.DB, error) {
	lg := logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
	})
	if !isMemoryDSN(dsn) {
		pool, err := openWALSplitPool(dsn)
		if err != nil {
			return nil, err
		}
		db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: pool}), &gorm.Config{
			PrepareStmt:            false,
			SkipDefaultTransaction: true,
			Logger:                 lg,
		})
		if err != nil {
			_ = pool.Close()
			return nil, err
		}
		return db, nil
	}
	params := "_busy_timeout=5000&_synchronous=NORMAL&_cache_size=-64000"
	db, err := gorm.Open(sqlite.Open(appendDSNParams(dsn, params)), &gorm.Config{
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

func migratedModels() []any {
	return []any{
		&Product{}, &Variant{}, &App{}, &Release{}, &AuthToken{},
		&Event{}, &IOSDevice{}, &DeviceAppBinding{}, &SystemSettings{},
		&UDIDNonce{}, &DeviceSession{}, &ProvisioningProfile{}, &AccessToken{}, &AccessTokenProduct{},
		&SigningPolicy{}, &SigningSecret{}, &ProductWebhook{}, &AdminWebhook{}, &ShareLink{}, &ServerKey{}, &UploadSession{}, &UploadReceipt{}, &ObjectCleanup{}, &DetectedIssue{}, &ResignJob{},
	}
}

func currentSchemaFingerprint() (string, error) {
	schemaFingerprintOnce.Do(func() {
		schemaFingerprintVal, schemaFingerprintErr = computeSchemaFingerprint(migratedModels(), schemaMigrationVersion)
	})
	return schemaFingerprintVal, schemaFingerprintErr
}

// computeSchemaFingerprint hashes the reflected GORM schemas (tables, columns,
// types, sizes, nullability, defaults, tags, indexes, constraints) of all
// migrated models together with the migration logic version and custom/dropped
// index reconciliation specs. Any future model, tag, index, or migration change
// automatically alters the digest and forces full AutoMigrate +
// reconcileSchemaIndexes to run.
func computeSchemaFingerprint(models []any, version string) (string, error) {
	return computeSchemaFingerprintWithIndexSpecs(models, version, legacyDroppedIndexes, customSchemaIndexes)
}

func computeSchemaFingerprintWithIndexSpecs(models []any, version string, droppedIndexes []string, customIndexes []customSchemaIndex) (string, error) {
	cache := &sync.Map{}
	ns := schema.NamingStrategy{}
	schemas := make([]*schema.Schema, 0, len(models))
	for _, m := range models {
		s, err := schema.Parse(m, cache, ns)
		if err != nil {
			return "", fmt.Errorf("parse schema for %T: %w", m, err)
		}
		schemas = append(schemas, s)
	}
	sort.Slice(schemas, func(i, j int) bool {
		return schemas[i].Table < schemas[j].Table
	})

	h := sha256.New()
	fmt.Fprintf(h, "version=%s\n", version)
	for _, s := range schemas {
		fmt.Fprintf(h, "table=%s\n", s.Table)

		fields := make([]*schema.Field, 0, len(s.Fields))
		for _, f := range s.Fields {
			if f.DBName == "" || f.IgnoreMigration {
				continue
			}
			fields = append(fields, f)
		}
		sort.Slice(fields, func(i, j int) bool {
			return fields[i].DBName < fields[j].DBName
		})
		for _, f := range fields {
			fmt.Fprintf(h, "col=%s|dt=%s|gdt=%s|pk=%t|ai=%t|nn=%t|u=%t|ui=%s|hd=%t|dv=%s|sz=%d|p=%d|sc=%d|tag=%s\n",
				f.DBName, f.DataType, f.GORMDataType,
				f.PrimaryKey, f.AutoIncrement, f.NotNull, f.Unique, f.UniqueIndex,
				f.HasDefaultValue, f.DefaultValue, f.Size, f.Precision, f.Scale,
				f.Tag.Get("gorm"),
			)
		}

		indexes := s.ParseIndexes()
		sort.Slice(indexes, func(i, j int) bool {
			return indexes[i].Name < indexes[j].Name
		})
		for _, idx := range indexes {
			fmt.Fprintf(h, "idx=%s|class=%s|type=%s|where=%s|opt=%s|",
				idx.Name, idx.Class, idx.Type, idx.Where, idx.Option,
			)
			for k, opt := range idx.Fields {
				if k > 0 {
					h.Write([]byte{','})
				}
				colName := ""
				if opt.Field != nil {
					colName = opt.Field.DBName
				}
				fmt.Fprintf(h, "%s:%s:%s:%s:%d:%d",
					colName, opt.Expression, opt.Sort, opt.Collate, opt.Length, opt.Priority,
				)
			}
			h.Write([]byte{'\n'})
		}

		checks := s.ParseCheckConstraints()
		checkKeys := make([]string, 0, len(checks))
		for k := range checks {
			checkKeys = append(checkKeys, k)
		}
		sort.Strings(checkKeys)
		for _, k := range checkKeys {
			c := checks[k]
			fmt.Fprintf(h, "chk=%s|%s\n", c.Name, c.Constraint)
		}

		uniques := s.ParseUniqueConstraints()
		uniqKeys := make([]string, 0, len(uniques))
		for k := range uniques {
			uniqKeys = append(uniqKeys, k)
		}
		sort.Strings(uniqKeys)
		for _, k := range uniqKeys {
			u := uniques[k]
			colName := ""
			if u.Field != nil {
				colName = u.Field.DBName
			}
			fmt.Fprintf(h, "uniq=%s|%s\n", u.Name, colName)
		}
	}

	dropped := append([]string(nil), droppedIndexes...)
	sort.Strings(dropped)
	for _, idx := range dropped {
		fmt.Fprintf(h, "drop_idx=%s\n", idx)
	}
	custom := append([]customSchemaIndex(nil), customIndexes...)
	sort.Slice(custom, func(i, j int) bool {
		if custom[i].name != custom[j].name {
			return custom[i].name < custom[j].name
		}
		return custom[i].ddl < custom[j].ddl
	})
	for _, idx := range custom {
		fmt.Fprintf(h, "custom_idx=%s|%s\n", idx.name, idx.ddl)
	}

	return version + ":" + hex.EncodeToString(h.Sum(nil)), nil
}

type schemaProbeResult struct {
	Fingerprint        []byte `gorm:"column:fp"`
	HasObjectCleanups  int64  `gorm:"column:has_cleanups"`
	HasLegacyApps      int64  `gorm:"column:has_apps"`
	HasDefaultSettings int64  `gorm:"column:has_settings"`
}

func probeSchemaState(db *gorm.DB) (schemaProbeResult, bool) {
	var res schemaProbeResult
	query := `SELECT
			(SELECT value FROM server_keys WHERE name = ?) AS fp,
			EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'object_cleanups') AS has_cleanups,
			EXISTS(SELECT 1 FROM apps) AS has_apps,
			EXISTS(SELECT 1 FROM system_settings WHERE id = 'default') AS has_settings`
	if IsPostgresDB(db) {
		query = `SELECT
			(SELECT value FROM server_keys WHERE name = ?) AS fp,
			CASE WHEN EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'object_cleanups') THEN 1 ELSE 0 END AS has_cleanups,
			CASE WHEN EXISTS(SELECT 1 FROM apps) THEN 1 ELSE 0 END AS has_apps,
			CASE WHEN EXISTS(SELECT 1 FROM system_settings WHERE id = 'default') THEN 1 ELSE 0 END AS has_settings`
	}
	tx := db.Session(&gorm.Session{Logger: logger.Discard, PrepareStmt: false}).Raw(
		query,
		schemaFingerprintKey,
	).Scan(&res)
	if tx.Error != nil || tx.RowsAffected == 0 {
		return schemaProbeResult{}, false
	}
	return res, true
}

func AutoMigrate(db *gorm.DB) error {
	if IsPostgresDB(db) {
		return withPostgresMigrationLock(db, autoMigrateUnlocked)
	}
	return autoMigrateUnlocked(db)
}

func autoMigrateUnlocked(db *gorm.DB) error {
	var (
		wantFP string
		err    error
	)
	if IsPostgresDB(db) {
		wantFP, err = currentPostgresSchemaFingerprint()
	} else {
		wantFP, err = currentSchemaFingerprint()
	}
	if err != nil {
		return err
	}
	if probe, ok := probeSchemaState(db); ok && string(probe.Fingerprint) == wantFP && probe.HasDefaultSettings != 0 {
		if probe.HasLegacyApps != 0 {
			if err := migrateLegacyApps(db); err != nil {
				return err
			}
		}
		if probe.HasObjectCleanups != 0 {
			if err := importObjectCleanups(db); err != nil {
				return err
			}
		}
		return nil
	}

	if err := db.AutoMigrate(migratedModels()...); err != nil {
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
		if err := db.Create(&SystemSettings{
			ID: "default", PrimaryDomain: "http://localhost:8000",
			SecondaryDomains: "[]", Organization: "AOTA Distribution", UpdatedAt: time.Now(),
		}).Error; err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ServerKey{
		Name:  schemaFingerprintKey,
		Value: []byte(wantFP),
	}).Error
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

type customSchemaIndex struct {
	name string
	ddl  string
}

// customSchemaIndexes lists expression and partial SQLite indexes that cannot
// be declared with portable GORM struct tags. Must stay in lockstep with
// deploy/cloudflare/migrations/0002_perf_indexes.sql (verified by
// TestD1MigrationSchemaMatchesAutoMigrate) and are hashed into
// schemaFingerprint so changes always trigger reconcileSchemaIndexes.
var customSchemaIndexes = []customSchemaIndex{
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
// upgraded databases and creates expression/partial indexes. It queries the
// dialect catalog once so warm restarts execute zero DDL write statements, and
// each DROP/CREATE INDEX statement invalidates walSplitPool's read statement
// cache automatically via isSchemaDDL on SQLite.
func reconcileSchemaIndexes(db *gorm.DB) error {
	if IsPostgresDB(db) {
		var names []string
		if err := db.Session(&gorm.Session{PrepareStmt: false}).
			Raw("SELECT indexname FROM pg_indexes WHERE schemaname = current_schema()").
			Scan(&names).Error; err != nil {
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
			if err := db.Exec(`DROP INDEX IF EXISTS "` + idx + `"`).Error; err != nil {
				return fmt.Errorf("drop legacy index %s: %w", idx, err)
			}
		}
		for _, idx := range postgresCustomSchemaIndexes {
			if _, ok := existing[idx.name]; ok {
				continue
			}
			if err := db.Exec(idx.ddl).Error; err != nil {
				return fmt.Errorf("create index %s: %w", idx.name, err)
			}
		}
		return nil
	}

	var names []string
	if err := db.Session(&gorm.Session{PrepareStmt: false}).
		Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_autoindex_%'").
		Scan(&names).Error; err != nil {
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
	if IsPostgresDB(db) {
		if err := db.Raw(
			"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'object_cleanups' AND column_name IN ('s3_endpoint', 's3_bucket')",
		).Scan(&targetColumns).Error; err != nil {
			return err
		}
	} else {
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('object_cleanups') WHERE name IN ('s3_endpoint', 's3_bucket')").Scan(&targetColumns).Error; err != nil {
			return err
		}
	}
	untargeted := "1 = 1"
	if targetColumns > 0 {
		untargeted = "COALESCE(s3_endpoint, '') = '' AND COALESCE(s3_bucket, '') = ''"
	}
	insertSQL := "INSERT OR IGNORE INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) SELECT object_key, '', '', created_at FROM object_cleanups WHERE " + untargeted
	if IsPostgresDB(db) {
		insertSQL = "INSERT INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) SELECT object_key, '', '', created_at FROM object_cleanups WHERE " + untargeted + " ON CONFLICT DO NOTHING"
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(insertSQL).Error; err != nil {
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

type legacyMigrationNeeds struct {
	Entities int64 `gorm:"column:needs_entities"`
	Releases int64 `gorm:"column:needs_releases"`
	Bindings int64 `gorm:"column:needs_bindings"`
	Nonces   int64 `gorm:"column:needs_nonces"`
}

func probeLegacyMigrationNeeds(db *gorm.DB) (legacyMigrationNeeds, error) {
	var needs legacyMigrationNeeds
	err := db.Session(&gorm.Session{PrepareStmt: false}).Raw(`SELECT
		CASE WHEN (EXISTS(SELECT 1 FROM apps a WHERE NOT EXISTS(SELECT 1 FROM products p WHERE p.legacy_app_id = a.id AND p.slug <> ''))
		 OR EXISTS(SELECT 1 FROM apps a WHERE NOT EXISTS(SELECT 1 FROM variants v WHERE v.legacy_app_id = a.id))) THEN 1 ELSE 0 END AS needs_entities,
		CASE WHEN (EXISTS(SELECT 1 FROM releases r WHERE r.variant_id = '' AND r.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = r.app_id))
		 OR EXISTS(SELECT 1 FROM releases r WHERE r.variant_id IS NULL AND r.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = r.app_id))) THEN 1 ELSE 0 END AS needs_releases,
		CASE WHEN (EXISTS(SELECT 1 FROM device_app_bindings b WHERE b.variant_id = '' AND b.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = b.app_id))
		 OR EXISTS(SELECT 1 FROM device_app_bindings b WHERE b.variant_id IS NULL AND b.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = b.app_id))) THEN 1 ELSE 0 END AS needs_bindings,
		CASE WHEN (EXISTS(SELECT 1 FROM ud_id_nonces n WHERE n.variant_id = '' AND n.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = n.app_id))
		 OR EXISTS(SELECT 1 FROM ud_id_nonces n WHERE n.variant_id IS NULL AND n.app_id <> '' AND EXISTS(SELECT 1 FROM apps a WHERE a.id = n.app_id))) THEN 1 ELSE 0 END AS needs_nonces`).Scan(&needs).Error
	if err != nil {
		return legacyMigrationNeeds{}, err
	}
	return needs, nil
}

func migrateLegacyApps(db *gorm.DB) error {
	needs, err := probeLegacyMigrationNeeds(db)
	if err != nil {
		return err
	}
	if needs.Entities == 0 && needs.Releases == 0 && needs.Bindings == 0 && needs.Nonces == 0 {
		return nil
	}

	// Cloudflare D1 enforces a 100 bind-parameter limit per query
	// (Product has 15 columns -> 6*15=90, Variant has 13 columns -> 7*13=91).
	productBatchSize := 50
	variantBatchSize := 50
	inChunkSize := 500
	if IsD1DB(db) {
		productBatchSize = 6
		variantBatchSize = 7
		inChunkSize = 90
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if needs.Entities != 0 {
			if err := migrateLegacyEntities(tx, productBatchSize, variantBatchSize, inChunkSize); err != nil {
				return err
			}
		}
		if needs.Releases != 0 {
			if err := tx.Exec(`UPDATE releases
				SET variant_id = (SELECT v.id FROM variants v WHERE v.legacy_app_id = releases.app_id)
				WHERE app_id <> '' AND (variant_id = '' OR variant_id IS NULL)
				  AND EXISTS (SELECT 1 FROM variants v WHERE v.legacy_app_id = releases.app_id)`).Error; err != nil {
				return err
			}
		}
		if needs.Bindings != 0 {
			if err := tx.Exec(`UPDATE device_app_bindings
				SET variant_id = (SELECT v.id FROM variants v WHERE v.legacy_app_id = device_app_bindings.app_id)
				WHERE app_id <> '' AND (variant_id = '' OR variant_id IS NULL)
				  AND EXISTS (SELECT 1 FROM variants v WHERE v.legacy_app_id = device_app_bindings.app_id)`).Error; err != nil {
				return err
			}
		}
		if needs.Nonces != 0 {
			if err := tx.Exec(`UPDATE ud_id_nonces
				SET variant_id = (SELECT v.id FROM variants v WHERE v.legacy_app_id = ud_id_nonces.app_id)
				WHERE app_id <> '' AND (variant_id = '' OR variant_id IS NULL)
				  AND EXISTS (SELECT 1 FROM variants v WHERE v.legacy_app_id = ud_id_nonces.app_id)`).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func migrateLegacyEntities(tx *gorm.DB, productBatchSize, variantBatchSize, inChunkSize int) error {
	var apps []App
	if err := tx.Where(
		`NOT EXISTS (SELECT 1 FROM products p WHERE p.legacy_app_id = apps.id AND p.slug <> '')
		 OR NOT EXISTS (SELECT 1 FROM variants v WHERE v.legacy_app_id = apps.id)`,
	).Find(&apps).Error; err != nil || len(apps) == 0 {
		return err
	}

	type productSlim struct {
		ID          string
		Slug        string
		Name        string
		LegacyAppID *string
	}
	var existingProducts []productSlim
	if err := tx.Model(&Product{}).Select("id, slug, name, legacy_app_id").Find(&existingProducts).Error; err != nil {
		return err
	}
	usedSlugs := make(map[string]struct{}, len(existingProducts)+len(apps))
	usedProductIDs := make(map[string]struct{}, len(existingProducts)+len(apps))
	productsByLegacyID := make(map[string]productSlim, len(existingProducts))
	for _, p := range existingProducts {
		usedProductIDs[p.ID] = struct{}{}
		if p.Slug != "" {
			usedSlugs[p.Slug] = struct{}{}
		}
		if p.LegacyAppID != nil && *p.LegacyAppID != "" {
			productsByLegacyID[*p.LegacyAppID] = p
		}
	}

	type variantSlim struct {
		ID          string
		LegacyAppID *string
	}
	var existingVariants []variantSlim
	if err := tx.Model(&Variant{}).Select("id, legacy_app_id").Where("legacy_app_id IS NOT NULL").Find(&existingVariants).Error; err != nil {
		return err
	}
	usedVariantIDs := make(map[string]struct{}, len(existingVariants)+len(apps))
	variantsByLegacyID := make(map[string]string, len(existingVariants))
	for _, v := range existingVariants {
		usedVariantIDs[v.ID] = struct{}{}
		if v.LegacyAppID != nil && *v.LegacyAppID != "" {
			variantsByLegacyID[*v.LegacyAppID] = v.ID
		}
	}

	type slugFix struct {
		ID   string
		Slug string
	}
	nextSuffix := make(map[string]int)
	var (
		newProducts           []Product
		unpublishedProductIDs []string
		slugFixes             []slugFix
		newVariants           []Variant
		unpublishedVariantIDs []string
	)

	for _, app := range apps {
		prod, hasProd := productsByLegacyID[app.ID]
		if !hasProd {
			legacyID := app.ID
			pid := nextUniqueID("prd_", usedProductIDs)
			slug := allocateProductSlug(usedSlugs, nextSuffix, app.Name, app.ID)
			name := firstNonEmpty(app.Name, app.BundleID, app.ApplicationID, app.ID)
			newProducts = append(newProducts, Product{
				ID:          pid,
				Slug:        slug,
				Name:        name,
				IconPath:    app.IconPath,
				Published:   app.Published,
				LegacyAppID: &legacyID,
			})
			if !app.Published {
				unpublishedProductIDs = append(unpublishedProductIDs, pid)
			}
			prod = productSlim{ID: pid, Slug: slug, Name: name, LegacyAppID: &legacyID}
			productsByLegacyID[app.ID] = prod
		} else if prod.Slug == "" {
			slug := allocateProductSlug(usedSlugs, nextSuffix, app.Name, app.ID)
			prod.Slug = slug
			productsByLegacyID[app.ID] = prod
			slugFixes = append(slugFixes, slugFix{ID: prod.ID, Slug: slug})
		}

		if _, hasVar := variantsByLegacyID[app.ID]; !hasVar {
			legacyID := app.ID
			vid := nextUniqueID("var_", usedVariantIDs)
			ident := firstNonEmpty(app.BundleID, app.ApplicationID, app.ID)
			newVariants = append(newVariants, Variant{
				ID:            vid,
				ProductID:     prod.ID,
				Platform:      app.Platform,
				Identifier:    ident,
				DisplayName:   firstNonEmpty(app.Name, prod.Name, ident),
				InstallerType: installerTypeForPlatform(app.Platform),
				Published:     app.Published,
				LegacyAppID:   &legacyID,
			})
			if !app.Published {
				unpublishedVariantIDs = append(unpublishedVariantIDs, vid)
			}
			variantsByLegacyID[app.ID] = vid
		}
	}

	for _, fix := range slugFixes {
		if err := tx.Model(&Product{}).Where("id = ?", fix.ID).Update("slug", fix.Slug).Error; err != nil {
			return err
		}
	}
	if len(newProducts) > 0 {
		if err := tx.Select("*").CreateInBatches(&newProducts, productBatchSize).Error; err != nil {
			return err
		}
		if err := markUnpublishedInChunks(tx, &Product{}, unpublishedProductIDs, inChunkSize); err != nil {
			return err
		}
	}
	if len(newVariants) > 0 {
		if err := tx.Select("*").CreateInBatches(&newVariants, variantBatchSize).Error; err != nil {
			return err
		}
		if err := markUnpublishedInChunks(tx, &Variant{}, unpublishedVariantIDs, inChunkSize); err != nil {
			return err
		}
	}
	return nil
}

func markUnpublishedInChunks(tx *gorm.DB, model any, ids []string, chunkSize int) error {
	for i := 0; i < len(ids); i += chunkSize {
		end := i + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		if err := tx.Model(model).Where("id IN ?", ids[i:end]).Update("published", false).Error; err != nil {
			return err
		}
	}
	return nil
}

func nextUniqueID(prefix string, used map[string]struct{}) string {
	for {
		id := prefix + randHexN(8)
		if _, ok := used[id]; !ok {
			used[id] = struct{}{}
			return id
		}
	}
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

func allocateProductSlug(used map[string]struct{}, nextSuffix map[string]int, name, fallback string) string {
	base := firstNonEmpty(slugify(name), slugify(fallback), "product")
	if _, ok := used[base]; !ok {
		used[base] = struct{}{}
		return base
	}
	i := nextSuffix[base]
	if i < 2 {
		i = 2
	}
	for ; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, ok := used[cand]; !ok {
			used[cand] = struct{}{}
			nextSuffix[base] = i + 1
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
