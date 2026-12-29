package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	walBusyTimeoutParams = "_busy_timeout=5000&_synchronous=NORMAL&_cache_size=-64000"
	walWriteDSNParams    = "_journal_mode=WAL&_txlock=immediate&" + walBusyTimeoutParams
	// readDB relies on the persistent WAL header established by writeDB and enforces
	// query_only=1 as defense-in-depth so opening new reader connections never
	// attempts a write lock even while a write transaction is active.
	walReadDSNParams      = "_query_only=1&_busy_timeout=5000&_cache_size=-64000"
	walReadConnIdleTime   = 5 * time.Second
	walDefaultStmtCap     = 512
	walReadMmapSizePragma = "PRAGMA mmap_size = 268435456"
	walTempStorePragma    = "PRAGMA temp_store = MEMORY"
)

var (
	sqliteDriverOnce sync.Once
	sqliteDriverInst driver.Driver
	sqliteDriverErr  error
)

func registeredSQLiteDriver() (driver.Driver, error) {
	sqliteDriverOnce.Do(func() {
		tmp, err := sql.Open(sqlite.DriverName, "")
		if err != nil {
			sqliteDriverErr = err
			return
		}
		sqliteDriverInst = tmp.Driver()
		_ = tmp.Close()
	})
	return sqliteDriverInst, sqliteDriverErr
}

// isMemoryDSN reports whether dsn refers to a non-file / in-memory SQLite
// database that cannot be shared across separate read and write pools.
func isMemoryDSN(dsn string) bool {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, ":memory:") || strings.Contains(lower, "mode=memory")
}

func appendDSNParams(dsn, params string) string {
	if strings.TrimSpace(dsn) == "" {
		return ""
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + params
}

// pragmaConnector wraps the registered sqlite3 driver so connection-level
// PRAGMAs that have no DSN option (temp_store, mmap_size) run on every new
// physical connection outside any prepared-statement cache, draining and
// closing any returned rows immediately.
type pragmaConnector struct {
	drv     driver.Driver
	dsn     string
	pragmas []string
}

func (c *pragmaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	for _, p := range c.pragmas {
		if err := execInitPragma(ctx, conn, p); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func (c *pragmaConnector) Driver() driver.Driver {
	return c.drv
}

func execInitPragma(ctx context.Context, conn driver.Conn, query string) error {
	if q, ok := conn.(driver.QueryerContext); ok {
		rows, err := q.QueryContext(ctx, query, nil)
		if err != nil {
			return err
		}
		dest := make([]driver.Value, len(rows.Columns()))
		for {
			if err := rows.Next(dest); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				_ = rows.Close()
				return err
			}
		}
		return rows.Close()
	}
	if e, ok := conn.(driver.ExecerContext); ok {
		_, err := e.ExecContext(ctx, query, nil)
		return err
	}
	return nil
}

// stmtCache holds a bounded, lock-free-on-hit prepared statement cache for one
// *sql.DB. Live statements are never closed while reachable from concurrent
// readers, avoiding "sql: statement is closed" races; retired and cached
// statements are closed when the pool closes.
type stmtCache struct {
	maxSize int64
	stmts   sync.Map // string -> *sql.Stmt
	count   atomic.Int64

	mu      sync.Mutex
	closed  bool
	retired []*sql.Stmt
}

func newStmtCache(maxSize int) *stmtCache {
	return &stmtCache{maxSize: int64(maxSize)}
}

func (c *stmtCache) getOrPrepare(ctx context.Context, db *sql.DB, query string) (*sql.Stmt, error) {
	if v, ok := c.stmts.Load(query); ok {
		return v.(*sql.Stmt), nil
	}
	if c.count.Load() >= c.maxSize {
		return nil, nil
	}
	stmt, err := db.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = stmt.Close()
		return nil, nil
	}
	if v, ok := c.stmts.Load(query); ok {
		c.mu.Unlock()
		_ = stmt.Close()
		return v.(*sql.Stmt), nil
	}
	if c.count.Load() >= c.maxSize {
		c.mu.Unlock()
		_ = stmt.Close()
		return nil, nil
	}
	c.stmts.Store(query, stmt)
	c.count.Add(1)
	c.mu.Unlock()
	return stmt, nil
}

func (c *stmtCache) drop(query string) {
	c.mu.Lock()
	if v, loaded := c.stmts.LoadAndDelete(query); loaded {
		c.count.Add(-1)
		if !c.closed {
			c.retired = append(c.retired, v.(*sql.Stmt))
		} else {
			_ = v.(*sql.Stmt).Close()
		}
	}
	c.mu.Unlock()
}

// retireAll clears cached lookup entries after schema DDL so subsequent queries
// prepare against the new table metadata without closing statements that may
// still be in flight.
func (c *stmtCache) retireAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.stmts.Range(func(k, v any) bool {
		c.stmts.Delete(k)
		c.retired = append(c.retired, v.(*sql.Stmt))
		return true
	})
	c.count.Store(0)
}

func (c *stmtCache) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	var toClose []*sql.Stmt
	c.stmts.Range(func(k, v any) bool {
		c.stmts.Delete(k)
		toClose = append(toClose, v.(*sql.Stmt))
		return true
	})
	toClose = append(toClose, c.retired...)
	c.retired = nil
	c.count.Store(0)
	c.mu.Unlock()

	for _, s := range toClose {
		_ = s.Close()
	}
}

// walSplitPool splits a file-backed WAL SQLite database into a single-writer
// pool (MaxOpenConns=1, _txlock=immediate) and a concurrent query-only read
// pool (MaxOpenConns=max(4, NumCPU), _query_only=1, mmap_size=256MiB).
type walSplitPool struct {
	writeDB    *sql.DB
	readDB     *sql.DB
	readConns  int
	writeStmts *stmtCache
	readStmts  *stmtCache

	ddlMu     sync.Mutex
	cleanup   runtime.Cleanup
	closeOnce sync.Once
}

var (
	_ gorm.ConnPool         = (*walSplitPool)(nil)
	_ gorm.ConnPoolBeginner = (*walSplitPool)(nil)
	_ gorm.GetDBConnector   = (*walSplitPool)(nil)
	_ gorm.Tx               = (*walTx)(nil)
	_ gorm.GetDBConnector   = (*walTx)(nil)
)

type walReadCleanup struct {
	readDB     *sql.DB
	readStmts  *stmtCache
	writeStmts *stmtCache
}

func openWALSplitPool(dsn string) (*walSplitPool, error) {
	drv, err := registeredSQLiteDriver()
	if err != nil {
		return nil, err
	}

	writeDB := sql.OpenDB(&pragmaConnector{
		drv:     drv,
		dsn:     appendDSNParams(dsn, walWriteDSNParams),
		pragmas: []string{walTempStorePragma},
	})
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	if err := writeDB.Ping(); err != nil {
		_ = writeDB.Close()
		return nil, err
	}

	readConns := max(4, runtime.NumCPU())
	readDB := sql.OpenDB(&pragmaConnector{
		drv:     drv,
		dsn:     appendDSNParams(dsn, walReadDSNParams),
		pragmas: []string{walTempStorePragma, walReadMmapSizePragma},
	})
	readDB.SetMaxOpenConns(readConns)
	readDB.SetMaxIdleConns(readConns)
	readDB.SetConnMaxIdleTime(walReadConnIdleTime)
	if err := readDB.Ping(); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, err
	}

	writeStmts := newStmtCache(walDefaultStmtCap)
	readStmts := newStmtCache(walDefaultStmtCap)
	pool := &walSplitPool{
		writeDB:    writeDB,
		readDB:     readDB,
		readConns:  readConns,
		writeStmts: writeStmts,
		readStmts:  readStmts,
	}
	pool.cleanup = runtime.AddCleanup(pool, func(res walReadCleanup) {
		res.readStmts.close()
		res.writeStmts.close()
		_ = res.readDB.Close()
	}, walReadCleanup{
		readDB:     readDB,
		readStmts:  readStmts,
		writeStmts: writeStmts,
	})
	return pool, nil
}

// Close closes cached statements, the read pool, and the write pool.
func (p *walSplitPool) Close() error {
	var firstErr error
	p.closeOnce.Do(func() {
		p.cleanup.Stop()
		p.readStmts.close()
		p.writeStmts.close()
		if err := p.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := p.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	})
	return firstErr
}

// GetDBConn returns the single-writer *sql.DB so callers using db.DB() (such as
// /healthz pings, read-cache keying, and shutdown Close) keep existing behavior.
func (p *walSplitPool) GetDBConn() (*sql.DB, error) {
	return p.writeDB, nil
}

func (p *walSplitPool) Ping() error {
	if err := p.writeDB.Ping(); err != nil {
		return err
	}
	return p.readDB.Ping()
}

// BeginTx always starts transactions on writeDB so all reads and writes inside
// a transaction observe uncommitted writes and serialize cleanly with
// _txlock=immediate.
func (p *walSplitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.writeDB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &walTx{Tx: tx, pool: p}, nil
}

// walTx wraps *sql.Tx from writeDB so transactional DDL (such as GORM's
// SQLite DropColumn table-rebuild) invalidates readDB's cached in-memory
// SQLite schema upon Commit.
type walTx struct {
	*sql.Tx
	pool   *walSplitPool
	hasDDL atomic.Bool
}

func (t *walTx) GetDBConn() (*sql.DB, error) {
	return t.pool.writeDB, nil
}

func (t *walTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if isSchemaDDL(query) {
		t.hasDDL.Store(true)
	}
	return t.Tx.ExecContext(ctx, query, args...)
}

func (t *walTx) Commit() error {
	err := t.Tx.Commit()
	if err == nil && t.hasDDL.Load() {
		t.pool.invalidateSchema()
	}
	return err
}

// invalidateSchema retires cached prepared statements and recycles idle readDB
// connections after DDL so go-sqlite3 never reads a stale pre-DDL column count
// from a connection's cached SQLite schema.
func (p *walSplitPool) invalidateSchema() {
	p.ddlMu.Lock()
	defer p.ddlMu.Unlock()
	p.readStmts.retireAll()
	p.writeStmts.retireAll()
	p.readDB.SetMaxIdleConns(0)
	p.readDB.SetMaxIdleConns(p.readConns)
}

// PrepareContext delegates to writeDB so any explicit GORM PrepareStmt session
// that reuses a prepared statement inside a writeDB transaction never mixes
// statements across distinct *sql.DB pools.
func (p *walSplitPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.writeDB.PrepareContext(ctx, query)
}

func (p *walSplitPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if isSchemaDDL(query) {
		res, err := p.writeDB.ExecContext(ctx, query, args...)
		p.invalidateSchema()
		return res, err
	}
	if isCacheableWriteExec(query) {
		stmt, err := p.writeStmts.getOrPrepare(ctx, p.writeDB, query)
		if err != nil {
			return nil, err
		}
		if stmt != nil {
			res, err := stmt.ExecContext(ctx, args...)
			if errors.Is(err, driver.ErrBadConn) {
				p.writeStmts.drop(query)
			}
			return res, err
		}
	}
	return p.writeDB.ExecContext(ctx, query, args...)
}

func (p *walSplitPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if isReadOnlySelect(query) {
		stmt, err := p.readStmts.getOrPrepare(ctx, p.readDB, query)
		if err != nil {
			return nil, err
		}
		if stmt != nil {
			rows, err := stmt.QueryContext(ctx, args...)
			if errors.Is(err, driver.ErrBadConn) {
				p.readStmts.drop(query)
			}
			return rows, err
		}
		return p.readDB.QueryContext(ctx, query, args...)
	}
	if isCacheableWriteQuery(query) {
		stmt, err := p.writeStmts.getOrPrepare(ctx, p.writeDB, query)
		if err != nil {
			return nil, err
		}
		if stmt != nil {
			rows, err := stmt.QueryContext(ctx, args...)
			if errors.Is(err, driver.ErrBadConn) {
				p.writeStmts.drop(query)
			}
			return rows, err
		}
	}
	return p.writeDB.QueryContext(ctx, query, args...)
}

func (p *walSplitPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if isReadOnlySelect(query) {
		if stmt, err := p.readStmts.getOrPrepare(ctx, p.readDB, query); err == nil && stmt != nil {
			return stmt.QueryRowContext(ctx, args...)
		}
		return p.readDB.QueryRowContext(ctx, query, args...)
	}
	if isCacheableWriteQuery(query) {
		if stmt, err := p.writeStmts.getOrPrepare(ctx, p.writeDB, query); err == nil && stmt != nil {
			return stmt.QueryRowContext(ctx, args...)
		}
	}
	return p.writeDB.QueryRowContext(ctx, query, args...)
}

// CloseDB closes the underlying database pool(s) associated with db, including
// both the read and write pools for file-backed WAL SQLite databases.
func CloseDB(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	if pool := walPoolFromDB(db); pool != nil {
		return pool.Close()
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return err
	}
	return sqlDB.Close()
}

func walPoolFromDB(db *gorm.DB) *walSplitPool {
	if db == nil || db.Config == nil {
		return nil
	}
	cp := db.Config.ConnPool
	if prep, ok := cp.(*gorm.PreparedStmtDB); ok && prep != nil {
		cp = prep.ConnPool
	}
	pool, _ := cp.(*walSplitPool)
	return pool
}

// isReadOnlySelect reports whether query is a single read-only SELECT or
// WITH ... SELECT statement safe to execute on the query-only WAL read pool.
// Quoted identifiers, string literals, and SQL comments are skipped so column
// names like updated_at or table-valued functions like pragma_table_info do not
// trigger false negatives. Any multi-statement query, write/DDL/PRAGMA keyword,
// or connection-local write-state function routes conservatively to writeDB.
func isReadOnlySelect(query string) bool {
	n := len(query)
	i := 0
	seenFirst := false
	hasSelect := false
	seenSemicolon := false

	for i < n {
		c := query[i]
		// Skip ASCII whitespace.
		if isASCIIWhitespace(c) {
			i++
			continue
		}
		// Skip single-line comments: -- ... \n
		if c == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}
			continue
		}
		// Skip block comments: /* ... */
		if c == '/' && i+1 < n && query[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if query[i] == '*' && query[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return false
			}
			continue
		}
		// Any token after a semicolon means multi-statement SQL -> writeDB.
		if seenSemicolon {
			return false
		}
		if c == ';' {
			if !seenFirst {
				return false
			}
			seenSemicolon = true
			i++
			continue
		}
		// Skip quoted string literals and quoted identifiers.
		if c == '\'' || c == '"' || c == '`' {
			if !seenFirst {
				return false
			}
			end := skipQuoted(query, i, c)
			if end < 0 {
				return false
			}
			i = end
			continue
		}
		if c == '[' {
			if !seenFirst {
				return false
			}
			end := strings.IndexByte(query[i+1:], ']')
			if end < 0 {
				return false
			}
			i = i + 1 + end + 1
			continue
		}
		// Scan unquoted SQL identifier / keyword.
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentPart(query[i]) {
				i++
			}
			tok := query[start:i]
			if !seenFirst {
				seenFirst = true
				if strings.EqualFold(tok, "SELECT") {
					hasSelect = true
					continue
				}
				if strings.EqualFold(tok, "WITH") {
					continue
				}
				return false
			}
			if strings.EqualFold(tok, "SELECT") {
				hasSelect = true
				continue
			}
			if isWriteOrStatefulToken(tok) {
				return false
			}
			continue
		}
		// Leading punctuation/digits before SELECT/WITH (e.g. "(SELECT ...)") -> writeDB.
		if !seenFirst {
			return false
		}
		i++
	}
	return hasSelect
}

func isWriteOrStatefulToken(tok string) bool {
	switch len(tok) {
	case 4:
		return strings.EqualFold(tok, "DROP")
	case 5:
		return strings.EqualFold(tok, "ALTER") || strings.EqualFold(tok, "BEGIN")
	case 6:
		return strings.EqualFold(tok, "INSERT") ||
			strings.EqualFold(tok, "UPDATE") ||
			strings.EqualFold(tok, "DELETE") ||
			strings.EqualFold(tok, "ATTACH") ||
			strings.EqualFold(tok, "DETACH") ||
			strings.EqualFold(tok, "VACUUM") ||
			strings.EqualFold(tok, "PRAGMA") ||
			strings.EqualFold(tok, "CREATE") ||
			strings.EqualFold(tok, "COMMIT")
	case 7:
		return strings.EqualFold(tok, "REPLACE") ||
			strings.EqualFold(tok, "REINDEX") ||
			strings.EqualFold(tok, "RELEASE") ||
			strings.EqualFold(tok, "ANALYZE") ||
			strings.EqualFold(tok, "CHANGES")
	case 8:
		return strings.EqualFold(tok, "ROLLBACK")
	case 9:
		return strings.EqualFold(tok, "RETURNING") || strings.EqualFold(tok, "SAVEPOINT")
	case 13:
		return strings.EqualFold(tok, "TOTAL_CHANGES")
	case 17:
		return strings.EqualFold(tok, "LAST_INSERT_ROWID")
	default:
		return false
	}
}

func firstSQLKeyword(query string) (keyword string, multiStmt bool) {
	n := len(query)
	i := 0
	for i < n {
		c := query[i]
		if isASCIIWhitespace(c) {
			i++
			continue
		}
		if c == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && query[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if query[i] == '*' && query[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", true
			}
			continue
		}
		if !isIdentStart(c) {
			return "", true
		}
		start := i
		i++
		for i < n && isIdentPart(query[i]) {
			i++
		}
		keyword = query[start:i]
		break
	}
	if keyword == "" {
		return "", false
	}
	// Check whether any non-trailing semicolon appears outside quotes/comments.
	seenSemi := false
	for i < n {
		c := query[i]
		if isASCIIWhitespace(c) {
			i++
			continue
		}
		if c == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && query[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if query[i] == '*' && query[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return keyword, true
			}
			continue
		}
		if seenSemi {
			return keyword, true
		}
		if c == ';' {
			seenSemi = true
			i++
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			end := skipQuoted(query, i, c)
			if end < 0 {
				return keyword, true
			}
			i = end
			continue
		}
		if c == '[' {
			end := strings.IndexByte(query[i+1:], ']')
			if end < 0 {
				return keyword, true
			}
			i = i + 1 + end + 1
			continue
		}
		i++
	}
	return keyword, false
}

func isSchemaDDL(query string) bool {
	kw, _ := firstSQLKeyword(query)
	return strings.EqualFold(kw, "CREATE") ||
		strings.EqualFold(kw, "ALTER") ||
		strings.EqualFold(kw, "DROP") ||
		strings.EqualFold(kw, "ATTACH") ||
		strings.EqualFold(kw, "DETACH")
}

func isCacheableWriteExec(query string) bool {
	kw, multi := firstSQLKeyword(query)
	if multi {
		return false
	}
	return strings.EqualFold(kw, "INSERT") ||
		strings.EqualFold(kw, "UPDATE") ||
		strings.EqualFold(kw, "DELETE") ||
		strings.EqualFold(kw, "REPLACE")
}

func isCacheableWriteQuery(query string) bool {
	kw, multi := firstSQLKeyword(query)
	if multi {
		return false
	}
	return strings.EqualFold(kw, "SELECT") ||
		strings.EqualFold(kw, "WITH") ||
		strings.EqualFold(kw, "INSERT") ||
		strings.EqualFold(kw, "UPDATE") ||
		strings.EqualFold(kw, "DELETE") ||
		strings.EqualFold(kw, "REPLACE")
}

func skipQuoted(s string, start int, quote byte) int {
	n := len(s)
	i := start + 1
	for i < n {
		if s[i] == quote {
			if i+1 < n && s[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return -1
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}
