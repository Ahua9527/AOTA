package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
)

const (
	// postgresMigrationAdvisoryLockKey is a stable 64-bit key ("aota_mig" in ASCII)
	// used with pg_advisory_lock / pg_advisory_unlock to serialize startup schema
	// migrations across concurrent Cloud Run / multi-instance deployments.
	postgresMigrationAdvisoryLockKey int64 = 0x616f74615f6d6967

	postgresPingTimeout   = 15 * time.Second
	postgresUnlockTimeout = 5 * time.Second

	// Serverless connection pool limits keep per-container Cloud SQL connections
	// small so concurrent scale-out instances never exhaust the instance limit.
	postgresServerlessMaxOpenConns    = 5
	postgresServerlessMaxIdleConns    = 2
	postgresServerlessConnMaxLifetime = 30 * time.Minute
	postgresServerlessConnMaxIdleTime = 5 * time.Minute

	postgresDefaultMaxOpenConns    = 25
	postgresDefaultMaxIdleConns    = 10
	postgresDefaultConnMaxLifetime = time.Hour
	postgresDefaultConnMaxIdleTime = 10 * time.Minute
)

var (
	pgSchemaFingerprintOnce sync.Once
	pgSchemaFingerprintVal  string
	pgSchemaFingerprintErr  error
)

// postgresCustomSchemaIndexes mirrors customSchemaIndexes with PostgreSQL DDL
// (double-quoted identifiers and explicit boolean partial-index predicate).
var postgresCustomSchemaIndexes = []customSchemaIndex{
	{
		name: "idx_ios_devices_ud_id_lower",
		ddl:  `CREATE INDEX IF NOT EXISTS "idx_ios_devices_ud_id_lower" ON "ios_devices" (LOWER("ud_id"))`,
	},
	{
		name: "idx_releases_lan_only_active",
		ddl:  `CREATE INDEX IF NOT EXISTS "idx_releases_lan_only_active" ON "releases" ("id", "sha256", "size_bytes", "lan_only") WHERE "lan_only" = TRUE`,
	},
}

// IsPostgresDB reports whether db uses the PostgreSQL GORM dialector.
func IsPostgresDB(db *gorm.DB) bool {
	return db != nil && db.Dialector != nil && db.Dialector.Name() == "postgres"
}

// IsD1DB reports whether db is backed by Cloudflare D1 (remote SQLite over REST).
func IsD1DB(db *gorm.DB) bool {
	if db == nil || IsPostgresDB(db) {
		return false
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return false
	}
	if v, ok := remoteDBs.Load(sqlDB); ok && v.(bool) {
		return true
	}
	if rd, ok := sqlDB.Driver().(interface{ IsRemoteDriver() bool }); ok && rd.IsRemoteDriver() {
		return true
	}
	return false
}

// IsSQLiteDB reports whether db is backed by a local SQLite database
// (file-backed or in-memory), excluding remote Cloudflare D1 and PostgreSQL.
func IsSQLiteDB(db *gorm.DB) bool {
	return db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite" && !IsD1DB(db)
}

// OpenPostgresDB opens a PostgreSQL or Cloud SQL database using the pure-Go
// pgx/v5 driver, configures connection pooling (with conservative limits when
// serverless is true), and verifies connectivity with a bounded ping.
func OpenPostgresDB(dsn string, serverless bool) (*gorm.DB, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, errors.New("postgres DSN is required")
	}
	lg := logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
	})
	db, err := gorm.Open(postgres.New(postgres.Config{
		DSN: dsn,
	}), &gorm.Config{
		PrepareStmt:            false,
		SkipDefaultTransaction: true,
		Logger:                 lg,
	})
	if err != nil {
		return nil, redactPostgresError(err, dsn)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, redactPostgresError(err, dsn)
	}
	configurePostgresPool(sqlDB, serverless)
	pingCtx, cancel := context.WithTimeout(context.Background(), postgresPingTimeout)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, redactPostgresError(err, dsn)
	}
	return db, nil
}

// openPostgresDBWithConnPool opens a GORM PostgreSQL handle over an existing
// *sql.DB (used by unit tests with a mock database/sql/driver).
func openPostgresDBWithConnPool(sqlDB *sql.DB, serverless bool) (*gorm.DB, error) {
	if sqlDB == nil {
		return nil, errors.New("postgres sql.DB is nil")
	}
	configurePostgresPool(sqlDB, serverless)
	lg := logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
	})
	return gorm.Open(postgres.New(postgres.Config{
		Conn: sqlDB,
	}), &gorm.Config{
		PrepareStmt:            false,
		SkipDefaultTransaction: true,
		Logger:                 lg,
	})
}

func configurePostgresPool(sqlDB *sql.DB, serverless bool) {
	if sqlDB == nil {
		return
	}
	if serverless {
		sqlDB.SetMaxOpenConns(postgresServerlessMaxOpenConns)
		sqlDB.SetMaxIdleConns(postgresServerlessMaxIdleConns)
		sqlDB.SetConnMaxLifetime(postgresServerlessConnMaxLifetime)
		sqlDB.SetConnMaxIdleTime(postgresServerlessConnMaxIdleTime)
		return
	}
	sqlDB.SetMaxOpenConns(postgresDefaultMaxOpenConns)
	sqlDB.SetMaxIdleConns(postgresDefaultMaxIdleConns)
	sqlDB.SetConnMaxLifetime(postgresDefaultConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(postgresDefaultConnMaxIdleTime)
}

func redactPostgresError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range (config.DatabaseConfig{DSN: dsn}).RedactionSecrets() {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
		}
	}
	return errors.New(msg)
}

func currentPostgresSchemaFingerprint() (string, error) {
	pgSchemaFingerprintOnce.Do(func() {
		pgSchemaFingerprintVal, pgSchemaFingerprintErr = computeSchemaFingerprintWithIndexSpecs(
			migratedModels(), schemaMigrationVersion, legacyDroppedIndexes, postgresCustomSchemaIndexes,
		)
	})
	return pgSchemaFingerprintVal, pgSchemaFingerprintErr
}

// pinnedConnPool binds a *gorm.DB session to a single dedicated *sql.Conn while
// still satisfying gorm.TxBeginner and gorm.GetDBConnector so nested
// transactions, Migrator queries, and db.DB() calls never leave the locked
// PostgreSQL session or deadlock when MaxOpenConns=1.
type pinnedConnPool struct {
	*sql.Conn
	db *sql.DB
}

func (p *pinnedConnPool) GetDBConn() (*sql.DB, error) { return p.db, nil }

var (
	_ gorm.ConnPool       = (*pinnedConnPool)(nil)
	_ gorm.TxBeginner     = (*pinnedConnPool)(nil)
	_ gorm.GetDBConnector = (*pinnedConnPool)(nil)
)

// withPostgresMigrationLock pins one PostgreSQL session from db's pool,
// acquires a session-level advisory lock, executes fn against a *gorm.DB bound
// to that exact session, and guarantees pg_advisory_unlock on the same session
// before returning the connection to the pool.
//
// Using a session-level lock (rather than pg_advisory_xact_lock) avoids
// PostgreSQL's aborted-transaction state when fast-skip probes query tables
// that do not exist yet on a fresh database.
func withPostgresMigrationLock(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("acquire postgres connection pool for migration lock: %w", err)
	}
	ctx := context.Background()
	if db.Statement != nil && db.Statement.Context != nil {
		ctx = db.Statement.Context
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin postgres connection for migration lock: %w", err)
	}
	defer func() {
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", postgresMigrationAdvisoryLockKey); err != nil {
		return fmt.Errorf("acquire postgres migration advisory lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), postgresUnlockTimeout)
		defer cancel()
		if _, unlockErr := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", postgresMigrationAdvisoryLockKey); unlockErr != nil {
			log.Printf("[store] release postgres migration advisory lock: %v", unlockErr)
		}
	}()

	pool := &pinnedConnPool{Conn: conn, db: sqlDB}
	// Passing Context: ctx forces GORM Session to clone Statement so mutating
	// pinned.Statement.ConnPool never races with concurrent callers sharing db.
	pinned := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	pinned.Config.ConnPool = pool
	pinned.Statement.ConnPool = pool
	return fn(pinned)
}
