package d1

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TimestampLayout matches JavaScript Date.prototype.toISOString() so SQLite
// lexicographical ordering matches chronological ordering across Go and Worker.
const TimestampLayout = "2006-01-02T15:04:05.000Z"

var (
	timestampRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?$`)

	timestampLayouts = []string{
		TimestampLayout,
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
)

// FormatTimestamp renders t as fixed-width UTC ISO-8601 with milliseconds.
func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(TimestampLayout)
}

// ParseTimestamp parses ISO-8601 / SQLite datetime strings back into time.Time.
func ParseTimestamp(raw string) (time.Time, bool) {
	if len(raw) < 19 || len(raw) > 40 || !timestampRe.MatchString(raw) {
		return time.Time{}, false
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// SignProxyRequest computes the HMAC-SHA256 header signature expected by the
// Cloudflare Worker D1 bridge (/_internal/d1/query and /_internal/d1/batch).
func SignProxyRequest(secret []byte, timestamp, method, path string, body []byte) string {
	bodySum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.ToUpper(method)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(path))
	mac.Write([]byte("\n"))
	mac.Write([]byte(hex.EncodeToString(bodySum[:])))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func encodeProxyParams(args []driver.NamedValue) ([]any, error) {
	out := make([]any, len(args))
	for i, arg := range args {
		switch v := arg.Value.(type) {
		case nil:
			out[i] = nil
		case []byte:
			out[i] = map[string]any{"t": "blob", "v": base64.StdEncoding.EncodeToString(v)}
		case bool:
			if v {
				out[i] = int64(1)
			} else {
				out[i] = int64(0)
			}
		case time.Time:
			out[i] = FormatTimestamp(v)
		case int64, float64, string:
			out[i] = v
		default:
			return nil, fmt.Errorf("d1: unsupported parameter type %T", v)
		}
	}
	return out, nil
}

// inlineBlobParams rewrites positional `?` placeholders bound to []byte values
// into SQLite X'<hex>' literals for direct Cloudflare D1 REST API calls, which
// do not accept raw binary arrays natively inside JSON parameter lists.
func inlineBlobParams(sqlText string, args []driver.NamedValue) (string, []any, error) {
	if len(args) == 0 {
		return sqlText, nil, nil
	}
	hasBlob := false
	for _, a := range args {
		if _, ok := a.Value.([]byte); ok {
			hasBlob = true
			break
		}
	}
	if !hasBlob {
		out := make([]any, len(args))
		for i, a := range args {
			switch v := a.Value.(type) {
			case nil, int64, float64, string:
				out[i] = v
			case bool:
				if v {
					out[i] = int64(1)
				} else {
					out[i] = int64(0)
				}
			case time.Time:
				out[i] = FormatTimestamp(v)
			default:
				return "", nil, fmt.Errorf("d1: unsupported parameter type %T", v)
			}
		}
		return sqlText, out, nil
	}

	var b strings.Builder
	b.Grow(len(sqlText) + 32)
	remaining := make([]any, 0, len(args))
	argIdx := 0

	for i := 0; i < len(sqlText); {
		ch := sqlText[i]
		// Line comment: -- ... \n
		if ch == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-' {
			end := strings.IndexByte(sqlText[i:], '\n')
			if end < 0 {
				b.WriteString(sqlText[i:])
				break
			}
			b.WriteString(sqlText[i : i+end+1])
			i += end + 1
			continue
		}
		// Block comment: /* ... */
		if ch == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*' {
			end := strings.Index(sqlText[i+2:], "*/")
			if end < 0 {
				b.WriteString(sqlText[i:])
				break
			}
			b.WriteString(sqlText[i : i+2+end+2])
			i += 2 + end + 2
			continue
		}
		// Single-, double-, or backtick-quoted string/identifier
		if ch == '\'' || ch == '"' || ch == '`' {
			quote := ch
			b.WriteByte(quote)
			i++
			for i < len(sqlText) {
				c := sqlText[i]
				b.WriteByte(c)
				i++
				if c == quote {
					if i < len(sqlText) && sqlText[i] == quote {
						b.WriteByte(sqlText[i])
						i++
						continue
					}
					break
				}
			}
			continue
		}
		// Bracket-quoted identifier: [...]
		if ch == '[' {
			end := strings.IndexByte(sqlText[i:], ']')
			if end < 0 {
				b.WriteString(sqlText[i:])
				break
			}
			b.WriteString(sqlText[i : i+end+1])
			i += end + 1
			continue
		}
		if ch == '?' && argIdx < len(args) {
			arg := args[argIdx]
			argIdx++
			switch v := arg.Value.(type) {
			case []byte:
				b.WriteString("X'")
				b.WriteString(strings.ToUpper(hex.EncodeToString(v)))
				b.WriteByte('\'')
			case bool:
				b.WriteByte('?')
				if v {
					remaining = append(remaining, int64(1))
				} else {
					remaining = append(remaining, int64(0))
				}
			case time.Time:
				b.WriteByte('?')
				remaining = append(remaining, FormatTimestamp(v))
			case nil, int64, float64, string:
				b.WriteByte('?')
				remaining = append(remaining, v)
			default:
				return "", nil, fmt.Errorf("d1: unsupported parameter type %T", v)
			}
			i++
			continue
		}
		b.WriteByte(ch)
		i++
	}
	if argIdx < len(args) {
		return "", nil, errors.New("d1: more bind parameters than placeholders")
	}
	return b.String(), remaining, nil
}

func decodeCellValue(raw any) (driver.Value, error) {
	switch v := raw.(type) {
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
	case float64:
		if math.Trunc(v) == v && v >= math.MinInt64 && v <= math.MaxInt64 {
			return int64(v), nil
		}
		return v, nil
	case int64:
		return v, nil
	case string:
		if t, ok := ParseTimestamp(v); ok {
			return t, nil
		}
		return v, nil
	case map[string]any:
		if tag, _ := v["t"].(string); tag == "blob" {
			enc, ok := v["v"].(string)
			if !ok {
				return nil, errors.New("d1: malformed blob envelope")
			}
			b, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return nil, fmt.Errorf("d1: decode blob base64: %w", err)
			}
			return b, nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case []any:
		out := make([]byte, len(v))
		for i, item := range v {
			var n int64
			switch x := item.(type) {
			case json.Number:
				parsed, err := x.Int64()
				if err != nil {
					return nil, fmt.Errorf("d1: blob byte not integer: %w", err)
				}
				n = parsed
			case float64:
				if math.Trunc(x) != x {
					return nil, errors.New("d1: blob byte not integer")
				}
				n = int64(x)
			case string:
				parsed, err := strconv.ParseInt(x, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("d1: blob byte not integer: %w", err)
				}
				n = parsed
			default:
				return nil, fmt.Errorf("d1: unexpected blob array element %T", item)
			}
			if n < 0 || n > 255 {
				return nil, fmt.Errorf("d1: blob byte out of range: %d", n)
			}
			out[i] = byte(n)
		}
		return out, nil
	default:
		return fmt.Sprint(v), nil
	}
}
