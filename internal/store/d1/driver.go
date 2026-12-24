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

// Config selects either the Cloudflare Worker D1 bridge (ProxyURL + ProxySecret)
// or direct Cloudflare D1 REST API access (AccountID + DatabaseID + APIToken).
type Config struct {
	ProxyURL    string
	ProxySecret []byte
	AccountID   string
	DatabaseID  string
	APIToken    string
	APIBaseURL  string // optional override for tests
	HTTPClient  *http.Client
}

type queryResult struct {
	columns      []string
	rows         [][]driver.Value
	lastInsertID int64
	rowsAffected int64
}

type connector struct {
	cfg       Config
	useProxy  bool
	proxyBase string
	proxyPath string
	restURL   string
	client    *http.Client
}

// NewConnector builds a database/sql driver.Connector backed by Cloudflare D1.
func NewConnector(cfg Config) (driver.Connector, error) {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	c := &connector{cfg: cfg, client: hc}
	if raw := strings.TrimRight(strings.TrimSpace(cfg.ProxyURL), "/"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return nil, errors.New("d1: invalid proxy URL")
		}
		if len(cfg.ProxySecret) == 0 {
			return nil, errors.New("d1: proxy secret is required")
		}
		c.useProxy = true
		c.proxyBase = raw
		c.proxyPath = u.EscapedPath()
		return c, nil
	}
	if cfg.AccountID == "" || cfg.DatabaseID == "" || cfg.APIToken == "" {
		return nil, errors.New("d1: account ID, database ID, and API token are required")
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = defaultAPIBaseURL
	}
	c.restURL = fmt.Sprintf("%s/accounts/%s/d1/database/%s/query",
		apiBase, url.PathEscape(cfg.AccountID), url.PathEscape(cfg.DatabaseID))
	return c, nil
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

func (c *connector) execute(ctx context.Context, query string, args []driver.NamedValue, mode string) (*queryResult, error) {
	if c.useProxy {
		return c.executeProxy(ctx, query, args, mode)
	}
	return c.executeREST(ctx, query, args)
}

func (c *connector) executeProxy(ctx context.Context, query string, args []driver.NamedValue, mode string) (*queryResult, error) {
	params, err := encodeProxyParams(args)
	if err != nil {
		return nil, err
	}
	payload := struct {
		SQL    string `json:"sql"`
		Params []any  `json:"params,omitempty"`
		Mode   string `json:"mode"`
	}{
		SQL:    query,
		Params: params,
		Mode:   mode,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("d1: marshal query: %w", err)
	}
	endpoint := c.proxyBase + "/query"
	signPath := c.proxyPath + "/query"
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := SignProxyRequest(c.cfg.ProxySecret, ts, http.MethodPost, signPath, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("d1: failed to build proxy request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AOTA-D1-Timestamp", ts)
	req.Header.Set("X-AOTA-D1-Signature", sig)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("d1: proxy request failed: %s", sanitizeErr(err, c.cfg))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("d1: read proxy response: %w", err)
	}
	var env struct {
		OK      bool     `json:"ok"`
		Columns []string `json:"columns"`
		Rows    [][]any  `json:"rows"`
		Meta    struct {
			Changes   int64 `json:"changes"`
			LastRowID int64 `json:"last_row_id"`
		} `json:"meta"`
		Error string `json:"error"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("d1: proxy HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("d1: decode proxy response: %w", err)
	}
	if resp.StatusCode >= 400 || !env.OK {
		msg := strings.TrimSpace(env.Error)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("d1: %s", msg)
	}
	return buildQueryResult(env.Columns, env.Rows, env.Meta.LastRowID, env.Meta.Changes)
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("d1: read REST response: %w", err)
	}
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result []struct {
			Success bool             `json:"success"`
			Results []map[string]any `json:"results"`
			Meta    struct {
				Changes   int64 `json:"changes"`
				LastRowID int64 `json:"last_row_id"`
			} `json:"meta"`
		} `json:"result"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("d1: REST HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("d1: decode REST response: %w", err)
	}
	if resp.StatusCode >= 400 || !env.Success {
		if len(env.Errors) > 0 && env.Errors[0].Message != "" {
			return nil, fmt.Errorf("d1: %s", env.Errors[0].Message)
		}
		return nil, fmt.Errorf("d1: REST HTTP %d", resp.StatusCode)
	}
	if len(env.Result) == 0 {
		return &queryResult{}, nil
	}
	r := env.Result[0]
	var cols []string
	var rows [][]driver.Value
	if len(r.Results) > 0 {
		// Determine columns from the first row. Since Go maps iterate randomly,
		// parse keys in wire order directly from the raw JSON.
		cols = extractFirstObjectKeys(raw)
		if len(cols) == 0 {
			for k := range r.Results[0] {
				cols = append(cols, k)
			}
		}
		rows = make([][]driver.Value, len(r.Results))
		for i, obj := range r.Results {
			row := make([]driver.Value, len(cols))
			for j, col := range cols {
				dv, err := decodeCellValue(obj[col])
				if err != nil {
					return nil, err
				}
				row[j] = dv
			}
			rows[i] = row
		}
	}
	return &queryResult{
		columns:      cols,
		rows:         rows,
		lastInsertID: r.Meta.LastRowID,
		rowsAffected: r.Meta.Changes,
	}, nil
}

// extractFirstObjectKeys preserves column order from result[0].results[0] when
// Cloudflare's REST API returns row objects instead of column/row arrays.
func extractFirstObjectKeys(raw []byte) []string {
	var top struct {
		Result []struct {
			Results []json.RawMessage `json:"results"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &top) != nil || len(top.Result) == 0 || len(top.Result[0].Results) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(top.Result[0].Results[0]))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil
		}
		ks, ok := k.(string)
		if !ok {
			return nil
		}
		keys = append(keys, ks)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
	}
	return keys
}

func buildQueryResult(cols []string, rawRows [][]any, lastID, changes int64) (*queryResult, error) {
	rows := make([][]driver.Value, len(rawRows))
	for i, rr := range rawRows {
		row := make([]driver.Value, len(rr))
		for j, cell := range rr {
			dv, err := decodeCellValue(cell)
			if err != nil {
				return nil, err
			}
			row[j] = dv
		}
		rows[i] = row
	}
	return &queryResult{
		columns:      cols,
		rows:         rows,
		lastInsertID: lastID,
		rowsAffected: changes,
	}, nil
}

func sanitizeErr(err error, cfg Config) string {
	msg := err.Error()
	if cfg.APIToken != "" {
		msg = strings.ReplaceAll(msg, cfg.APIToken, "[redacted]")
	}
	if len(cfg.ProxySecret) > 0 {
		msg = strings.ReplaceAll(msg, string(cfg.ProxySecret), "[redacted]")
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
	_, err := cn.c.execute(ctx, "SELECT 1", nil, "query")
	return err
}

func (cn *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := cn.c.execute(ctx, query, args, "exec")
	if err != nil {
		return nil, err
	}
	return d1Result{lastInsertID: res.lastInsertID, rowsAffected: res.rowsAffected}, nil
}

func (cn *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	res, err := cn.c.execute(ctx, query, args, "query")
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
	res, err := cn.c.execute(ctx, `PRAGMA table_info("`+table+`")`, nil, "query")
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
