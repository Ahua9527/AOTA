package d1

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultAPIBaseURL  = "https://api.cloudflare.com/client/v4"
	maxResponseBytes   = 32 << 20
	defaultHTTPTimeout = 30 * time.Second
)

var (
	selectTableRe = regexp.MustCompile(`(?is)^\s*SELECT\s+\*\s+FROM\s+([` + "`" + `"\[]?[A-Za-z0-9_]+[` + "`" + `"\]]?)(?:\s|$)`)
	safeIdentRe   = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// Config configures direct Cloudflare D1 REST API access
// (AccountID + DatabaseID + APIToken).
type Config struct {
	AccountID  string
	DatabaseID string
	APIToken   string
	APIBaseURL string // optional override for tests
	HTTPClient *http.Client
}

type queryResult struct {
	columns      []string
	rows         [][]driver.Value
	lastInsertID int64
	rowsAffected int64
}

type connector struct {
	cfg       Config
	restURL   string
	client    *http.Client
	tableCols sync.Map // lower(table) -> []string
	ddlGen    atomic.Uint64
}

// NewConnector builds a database/sql driver.Connector backed by the
// Cloudflare D1 REST API.
func NewConnector(cfg Config) (driver.Connector, error) {
	hc := cfg.HTTPClient
	if hc == nil {
		var transport http.RoundTripper
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			t := dt.Clone()
			t.MaxIdleConns = 32
			t.MaxIdleConnsPerHost = 16
			transport = t
		}
		hc = &http.Client{
			Timeout:   defaultHTTPTimeout,
			Transport: transport,
		}
	}
	if cfg.AccountID == "" || cfg.DatabaseID == "" || cfg.APIToken == "" {
		return nil, errors.New("d1: account ID, database ID, and API token are required")
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = defaultAPIBaseURL
	}
	return &connector{
		cfg:    cfg,
		client: hc,
		restURL: fmt.Sprintf("%s/accounts/%s/d1/database/%s/query",
			apiBase, url.PathEscape(cfg.AccountID), url.PathEscape(cfg.DatabaseID)),
	}, nil
}

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	return &conn{c: c}, nil
}

func (c *connector) Driver() driver.Driver {
	return d1Driver{}
}

type d1Driver struct{}

func (d1Driver) Open(string) (driver.Conn, error) {
	return nil, errors.New("d1: use sql.OpenDB(d1.NewConnector(...))")
}

// IsRemoteDriver marks d1Driver as a remote database backend for store.IsRemoteDB.
func (d1Driver) IsRemoteDriver() bool { return true }

func (c *connector) execute(ctx context.Context, query string, args []driver.NamedValue) (*queryResult, error) {
	ddl := isTableDDL(query)
	if ddl {
		c.ddlGen.Add(1)
	}
	res, err := c.executeREST(ctx, query, args)
	if ddl {
		c.ddlGen.Add(1)
		c.tableCols.Clear()
	}
	return res, err
}

func (c *connector) executeREST(ctx context.Context, query string, args []driver.NamedValue) (*queryResult, error) {
	rewritten, params, err := inlineBlobParams(query, args)
	if err != nil {
		return nil, err
	}
	payload := struct {
		SQL    string `json:"sql"`
		Params []any  `json:"params,omitempty"`
	}{
		SQL:    rewritten,
		Params: params,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("d1: marshal REST query: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.restURL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("d1: failed to build REST request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIToken)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("d1: REST request failed: %s", sanitizeErr(err, c.cfg))
	}
	defer resp.Body.Close()

	env, err := decodeRESTResponse(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("d1: REST HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("d1: decode REST response: %w", err)
	}
	// Drain any trailing bytes (e.g. newline) so net/http can reuse the keep-alive connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 400 || !env.success {
		if len(env.errors) > 0 && env.errors[0].Message != "" {
			return nil, fmt.Errorf("d1: %s", env.errors[0].Message)
		}
		return nil, fmt.Errorf("d1: REST HTTP %d", resp.StatusCode)
	}
	if !env.hasResult {
		return &queryResult{}, nil
	}
	return &env.result, nil
}

type restError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type restEnvelope struct {
	success   bool
	errors    []restError
	hasResult bool
	result    queryResult
}

// decodeRESTResponse streams Cloudflare D1's REST JSON payload in a single pass,
// capturing row-0 column order directly from wire tokens without double-unmarshaling
// or allocating per-row map[string]any objects.
func decodeRESTResponse(r io.Reader) (*restEnvelope, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, fmt.Errorf("expected JSON object, got %v", tok)
	}

	env := &restEnvelope{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected object key string, got %T", keyTok)
		}
		switch key {
		case "success":
			var v bool
			if err := dec.Decode(&v); err != nil {
				return nil, err
			}
			env.success = v
		case "errors":
			if err := dec.Decode(&env.errors); err != nil {
				return nil, err
			}
		case "result":
			if err := decodeResultArray(dec, env); err != nil {
				return nil, err
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				return nil, err
			}
		}
	}
	if _, err := dec.Token(); err != nil { // consume '}'
		return nil, err
	}
	return env, nil
}

func decodeResultArray(dec *json.Decoder, env *restEnvelope) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if tok != json.Delim('[') {
		return fmt.Errorf("expected result array, got %v", tok)
	}
	idx := 0
	for dec.More() {
		if idx == 0 {
			env.hasResult = true
			if err := decodeFirstResult(dec, &env.result); err != nil {
				return err
			}
		} else {
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		idx++
	}
	_, err = dec.Token() // consume ']'
	return err
}

func decodeFirstResult(dec *json.Decoder, out *queryResult) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if tok != json.Delim('{') {
		return fmt.Errorf("expected result object, got %v", tok)
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("expected result key string, got %T", keyTok)
		}
		switch key {
		case "results":
			cols, rows, err := decodeResultRows(dec)
			if err != nil {
				return err
			}
			out.columns = cols
			out.rows = rows
		case "meta":
			var meta struct {
				Changes   int64 `json:"changes"`
				LastRowID int64 `json:"last_row_id"`
			}
			if err := dec.Decode(&meta); err != nil {
				return err
			}
			out.rowsAffected = meta.Changes
			out.lastInsertID = meta.LastRowID
		default:
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // consume '}'
	return err
}

func decodeResultRows(dec *json.Decoder) ([]string, [][]driver.Value, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if tok == nil {
		return nil, nil, nil
	}
	if tok != json.Delim('[') {
		return nil, nil, fmt.Errorf("expected results array, got %v", tok)
	}
	if !dec.More() {
		if _, err := dec.Token(); err != nil { // consume ']'
			return nil, nil, err
		}
		return nil, nil, nil
	}

	// Row 0: record wire column order and values simultaneously.
	tok, err = dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if tok != json.Delim('{') {
		return nil, nil, fmt.Errorf("expected row object, got %v", tok)
	}
	var cols []string
	var firstRow []driver.Value
	colIndex := make(map[string]int, 16)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, fmt.Errorf("expected column key string, got %T", keyTok)
		}
		val, err := decodeJSONCellValue(dec)
		if err != nil {
			return nil, nil, err
		}
		if existingIdx, dup := colIndex[key]; dup {
			firstRow[existingIdx] = val
		} else {
			colIndex[key] = len(cols)
			cols = append(cols, key)
			firstRow = append(firstRow, val)
		}
	}
	if _, err := dec.Token(); err != nil { // consume '}'
		return nil, nil, err
	}

	ncols := len(cols)
	rows := make([][]driver.Value, 1, 16)
	rows[0] = firstRow

	const slabRows = 64
	var slab []driver.Value

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		if tok != json.Delim('{') {
			return nil, nil, fmt.Errorf("expected row object, got %v", tok)
		}
		var row []driver.Value
		if ncols > 0 {
			if len(slab) < ncols {
				slab = make([]driver.Value, ncols*slabRows)
			}
			row = slab[:ncols:ncols]
			slab = slab[ncols:]
		}
		pos := 0
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, nil, fmt.Errorf("expected column key string, got %T", keyTok)
			}
			var colIdx int
			var matched bool
			if pos < ncols && cols[pos] == key {
				colIdx = pos
				matched = true
			} else {
				colIdx, matched = colIndex[key]
			}
			pos++
			if !matched {
				if err := skipJSONValue(dec); err != nil {
					return nil, nil, err
				}
				continue
			}
			val, err := decodeJSONCellValue(dec)
			if err != nil {
				return nil, nil, err
			}
			row[colIdx] = val
		}
		if _, err := dec.Token(); err != nil { // consume '}'
			return nil, nil, err
		}
		rows = append(rows, row)
	}
	if _, err := dec.Token(); err != nil { // consume ']'
		return nil, nil, err
	}
	return cols, rows, nil
}

func decodeJSONCellValue(dec *json.Decoder) (driver.Value, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case nil:
		return nil, nil
	case bool:
		return v, nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, nil
		}
		f, err := v.Float64()
		if err != nil {
			return nil, fmt.Errorf("d1: invalid number %q: %w", v.String(), err)
		}
		return f, nil
	case string:
		if t, ok := ParseTimestamp(v); ok {
			return t, nil
		}
		return v, nil
	case json.Delim:
		switch v {
		case '[':
			out := make([]byte, 0)
			for dec.More() {
				elem, err := dec.Token()
				if err != nil {
					return nil, err
				}
				var n int64
				switch x := elem.(type) {
				case json.Number:
					parsed, err := x.Int64()
					if err != nil {
						return nil, fmt.Errorf("d1: blob byte not integer: %w", err)
					}
					n = parsed
				case string:
					parsed, err := strconv.ParseInt(x, 10, 64)
					if err != nil {
						return nil, fmt.Errorf("d1: blob byte not integer: %w", err)
					}
					n = parsed
				default:
					return nil, fmt.Errorf("d1: unexpected blob array element %T", elem)
				}
				if n < 0 || n > 255 {
					return nil, fmt.Errorf("d1: blob byte out of range: %d", n)
				}
				out = append(out, byte(n))
			}
			if _, err := dec.Token(); err != nil { // consume ']'
				return nil, err
			}
			return out, nil
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := kTok.(string)
				if !ok {
					return nil, fmt.Errorf("d1: expected object key string, got %T", kTok)
				}
				var val any
				if err := dec.Decode(&val); err != nil {
					return nil, err
				}
				obj[k] = val
			}
			if _, err := dec.Token(); err != nil { // consume '}'
				return nil, err
			}
			return decodeCellValue(obj)
		default:
			return nil, fmt.Errorf("d1: unexpected JSON delimiter %q", v)
		}
	default:
		return fmt.Sprint(v), nil
	}
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for dec.More() {
			if _, err := dec.Token(); err != nil {
				return err
			}
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// isTableDDL reports whether query executes CREATE TABLE, ALTER TABLE, or DROP TABLE.
func isTableDDL(query string) bool {
	s := skipLeadingSQLSpaceAndComments(query)
	if len(s) < 10 {
		return false
	}
	switch s[0] {
	case 'A', 'a', 'D', 'd', 'C', 'c':
	default:
		return false
	}
	kw, rest := nextSQLWord(s)
	switch {
	case strings.EqualFold(kw, "ALTER"), strings.EqualFold(kw, "DROP"):
		kw2, _ := nextSQLWord(rest)
		return strings.EqualFold(kw2, "TABLE")
	case strings.EqualFold(kw, "CREATE"):
		kw2, rest2 := nextSQLWord(rest)
		if strings.EqualFold(kw2, "TEMP") || strings.EqualFold(kw2, "TEMPORARY") {
			kw2, _ = nextSQLWord(rest2)
		}
		return strings.EqualFold(kw2, "TABLE")
	default:
		return false
	}
}

func skipLeadingSQLSpaceAndComments(s string) string {
	for len(s) > 0 {
		switch s[0] {
		case ' ', '\t', '\n', '\r', '\f':
			s = s[1:]
		case '-':
			if len(s) >= 2 && s[1] == '-' {
				if nl := strings.IndexByte(s, '\n'); nl >= 0 {
					s = s[nl+1:]
					continue
				}
				return ""
			}
			return s
		case '/':
			if len(s) >= 2 && s[1] == '*' {
				if end := strings.Index(s[2:], "*/"); end >= 0 {
					s = s[2+end+2:]
					continue
				}
				return ""
			}
			return s
		default:
			return s
		}
	}
	return s
}

func nextSQLWord(s string) (string, string) {
	s = skipLeadingSQLSpaceAndComments(s)
	i := 0
	for i < len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			i++
		} else {
			break
		}
	}
	return s[:i], s[i:]
}

func sanitizeErr(err error, cfg Config) string {
	msg := err.Error()
	if cfg.APIToken != "" {
		msg = strings.ReplaceAll(msg, cfg.APIToken, "[redacted]")
	}
	return msg
}

type conn struct {
	c *connector
}

func (cn *conn) Prepare(query string) (driver.Stmt, error) {
	return cn.PrepareContext(context.Background(), query)
}

func (cn *conn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	return &stmt{c: cn.c, query: query}, nil
}

func (cn *conn) Close() error { return nil }

func (cn *conn) Begin() (driver.Tx, error) {
	return d1Tx{}, nil
}

// BeginTx intentionally returns a no-op transaction because Cloudflare D1
// rejects explicit BEGIN / COMMIT / ROLLBACK statements.
func (cn *conn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return d1Tx{}, nil
}

func (cn *conn) Ping(ctx context.Context) error {
	_, err := cn.c.execute(ctx, "SELECT 1", nil)
	return err
}

func (cn *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := cn.c.execute(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return d1Result{lastInsertID: res.lastInsertID, rowsAffected: res.rowsAffected}, nil
}

func (cn *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	res, err := cn.c.execute(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if len(res.columns) == 0 && len(res.rows) == 0 {
		if tbl := matchSelectStarTable(query); tbl != "" {
			if cols, infoErr := cn.tableColumns(ctx, tbl); infoErr == nil && len(cols) > 0 {
				res.columns = cols
			}
		}
	}
	return &d1Rows{columns: res.columns, rows: res.rows}, nil
}

func (cn *conn) tableColumns(ctx context.Context, table string) ([]string, error) {
	key := strings.ToLower(table)
	if v, ok := cn.c.tableCols.Load(key); ok {
		return v.([]string), nil
	}
	gen := cn.c.ddlGen.Load()
	res, err := cn.c.execute(ctx, `PRAGMA table_info("`+table+`")`, nil)
	if err != nil {
		return nil, err
	}
	nameIdx := -1
	for i, col := range res.columns {
		if strings.EqualFold(col, "name") {
			nameIdx = i
			break
		}
	}
	if nameIdx < 0 {
		return nil, nil
	}
	cols := make([]string, 0, len(res.rows))
	for _, r := range res.rows {
		if nameIdx < len(r) {
			if name, ok := r[nameIdx].(string); ok && name != "" {
				cols = append(cols, name)
			}
		}
	}
	if len(cols) > 0 && cn.c.ddlGen.Load() == gen {
		cn.c.tableCols.Store(key, cols)
	}
	return cols, nil
}

func matchSelectStarTable(query string) string {
	m := selectTableRe.FindStringSubmatch(query)
	if len(m) < 2 {
		return ""
	}
	tbl := strings.Trim(m[1], "`\"[]")
	if !safeIdentRe.MatchString(tbl) {
		return ""
	}
	return tbl
}

type stmt struct {
	c     *connector
	query string
}

func (s *stmt) Close() error  { return nil }
func (s *stmt) NumInput() int { return -1 }

func toNamedValues(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), toNamedValues(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return (&conn{c: s.c}).ExecContext(ctx, s.query, args)
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), toNamedValues(args))
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return (&conn{c: s.c}).QueryContext(ctx, s.query, args)
}

type d1Tx struct{}

func (d1Tx) Commit() error   { return nil }
func (d1Tx) Rollback() error { return nil }

type d1Result struct {
	lastInsertID int64
	rowsAffected int64
}

func (r d1Result) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r d1Result) RowsAffected() (int64, error) { return r.rowsAffected, nil }

type d1Rows struct {
	columns []string
	rows    [][]driver.Value
	idx     int
}

func (r *d1Rows) Columns() []string { return r.columns }
func (r *d1Rows) Close() error      { return nil }

func (r *d1Rows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.idx]
	r.idx++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}

var (
	_ driver.Connector          = (*connector)(nil)
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.StmtExecContext    = (*stmt)(nil)
	_ driver.StmtQueryContext   = (*stmt)(nil)
	_ sql.Result                = d1Result{}
)
