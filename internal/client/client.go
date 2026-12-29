package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ExitOK       = 0
	ExitGeneral  = 1
	ExitUsage    = 2
	ExitAuth     = 3
	ExitNotFound = 4
	ExitServer   = 5
	ExitPartial  = 6
)

type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	switch {
	case e.Code != "" && e.Message != "":
		return e.Code + ": " + e.Message
	case e.Message != "":
		return e.Message
	case e.Code != "":
		return e.Code
	default:
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
}

func (e *APIError) ExitCode() int {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ExitAuth
	case http.StatusNotFound:
		return ExitNotFound
	case http.StatusBadRequest:
		return ExitUsage
	case http.StatusUnprocessableEntity:
		if e.Code == "SIGNING_FAILED" {
			return ExitGeneral
		}
		return ExitUsage
	default:
		if e.StatusCode >= 500 || e.StatusCode == 0 {
			return ExitServer
		}
		return ExitGeneral
	}
}

type Client struct {
	BaseURL, UploadURL, Token, UserAgent string
	HTTP, UploadHTTP                     *http.Client

	cacheMu       sync.Mutex
	ucInFlight    chan struct{}
	ucCachedURL   string
	ucCached      *UploadConfigData
	lanInFlight   chan struct{}
	lanCached     bool
	lanCachedURL  string
	lanOrigin     string
	lanHTTP       *http.Client
	lanPassesKeys bool
	lanErr        error
}

var (
	lanProbeDialTimeout  = 600 * time.Millisecond
	lanProbeTimeout      = 1200 * time.Millisecond
	multipartMaxAttempts = 3
	multipartRetryBase   = 500 * time.Millisecond
)

func newUploadTransport() *http.Transport {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	// Disable HTTP/2 ALPN for large parallel uploads so concurrent part PUTs
	// use independent TCP connections instead of collapsing onto a single H2
	// connection against R2/CloudFront/H2 endpoints.
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	tr.WriteBufferSize = 256 << 10
	tr.ReadBufferSize = 64 << 10
	tr.ResponseHeaderTimeout = 60 * time.Second
	return tr
}

func newLANTransport() *http.Transport {
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: lanProbeDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: lanProbeTimeout,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		WriteBufferSize:     256 << 10,
		ReadBufferSize:      64 << 10,
	}
}

func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: NormalizeServerURL(baseURL), Token: strings.TrimSpace(token), UserAgent: "aota-cli",
		HTTP:       &http.Client{Timeout: 30 * time.Second},
		UploadHTTP: &http.Client{Timeout: 0, Transport: newUploadTransport()},
	}
}

func (c *Client) setHeaders(req *http.Request, contentType string) {
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if c.Token != "" {
		req.Header.Set("X-Auth-Token", c.Token)
	}
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, body, out any) error {
	if c.BaseURL == "" {
		return &APIError{StatusCode: http.StatusUnauthorized, Code: "NO_SERVER", Message: "server URL not configured"}
	}
	endpoint := c.BaseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reqBody io.Reader
	ct := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		reqBody, ct = bytes.NewReader(b), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return err
	}
	c.setHeaders(req, ct)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &APIError{StatusCode: 0, Code: "NETWORK_ERROR", Message: err.Error()}
	}
	defer resp.Body.Close()
	return decodeEnvelope(resp, out)
}

func doReq[T any](c *Client, ctx context.Context, method, path string, q url.Values, body any) (*T, error) {
	var out T
	return &out, c.doJSON(ctx, method, path, q, body, &out)
}

func buildQuery(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func intStr(n int) string {
	if n > 0 {
		return strconv.Itoa(n)
	}
	return ""
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return ""
}

func decodeEnvelope(resp *http.Response, out any) error {
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return &APIError{StatusCode: resp.StatusCode, Code: "READ_ERROR", Message: err.Error()}
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode >= 400 {
			return &APIError{StatusCode: resp.StatusCode, Code: "HTTP_ERROR", Message: strings.TrimSpace(string(raw))}
		}
		return fmt.Errorf("decode server response: %w", err)
	}
	if !env.OK || resp.StatusCode >= 400 {
		code, msg := "API_ERROR", http.StatusText(resp.StatusCode)
		if env.Error != nil {
			if env.Error.Code != "" {
				code = env.Error.Code
			}
			if env.Error.Message != "" {
				msg = env.Error.Message
			}
		}
		return &APIError{StatusCode: resp.StatusCode, Code: code, Message: msg}
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode response data: %w", err)
		}
	}
	return nil
}

type productWrap struct {
	Product ProductSummary `json:"product"`
}
type variantWrap struct {
	Variant Variant `json:"variant"`
}
type releaseWrap struct {
	Release Release `json:"release"`
}

func (c *Client) Health(ctx context.Context) (*HealthData, error) {
	return doReq[HealthData](c, ctx, http.MethodGet, "/healthz", nil, nil)
}
func (c *Client) WhoAmI(ctx context.Context) (*WhoAmIData, error) {
	return doReq[WhoAmIData](c, ctx, http.MethodGet, "/api/whoami", nil, nil)
}
func (c *Client) UploadConfig(ctx context.Context) (*UploadConfigData, error) {
	baseURL := c.BaseURL
	for {
		c.cacheMu.Lock()
		if c.ucCached != nil && c.ucCachedURL == baseURL {
			cp := *c.ucCached
			c.cacheMu.Unlock()
			return &cp, nil
		}
		if ch := c.ucInFlight; ch != nil {
			c.cacheMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.ucInFlight = ch
		c.cacheMu.Unlock()

		var (
			cfg       *UploadConfigData
			err       error
			completed bool
		)
		func() {
			defer func() {
				c.cacheMu.Lock()
				if completed && err == nil && cfg != nil {
					cp := *cfg
					c.ucCached = &cp
					c.ucCachedURL = baseURL
				}
				c.ucInFlight = nil
				close(ch)
				c.cacheMu.Unlock()
			}()
			cfg, err = doReq[UploadConfigData](c, ctx, http.MethodGet, "/admin/api/upload-config", nil, nil)
			completed = true
		}()
		if err != nil {
			return nil, err
		}
		cp := *cfg
		return &cp, nil
	}
}

type ListProductsOptions struct {
	Query, Published string
	Limit, Offset    int
}

func (c *Client) ListProducts(ctx context.Context, o ListProductsOptions) (*ProductListData, error) {
	pub := o.Published
	if pub == "all" {
		pub = ""
	}
	return doReq[ProductListData](c, ctx, http.MethodGet, "/admin/api/products", buildQuery("q", o.Query, "published", pub, "limit", intStr(o.Limit), "offset", intStr(o.Offset)), nil)
}
func (c *Client) GetProduct(ctx context.Context, idOrSlug string) (*ProductDetail, error) {
	return doReq[ProductDetail](c, ctx, http.MethodGet, "/admin/api/products/"+url.PathEscape(idOrSlug), nil, nil)
}
func (c *Client) CreateProduct(ctx context.Context, in ProductCreateInput) (*ProductSummary, error) {
	w, err := doReq[productWrap](c, ctx, http.MethodPost, "/admin/api/products", nil, in)
	return &w.Product, err
}
func (c *Client) UpdateProduct(ctx context.Context, idOrSlug string, in ProductUpdateInput) (*ProductSummary, error) {
	w, err := doReq[productWrap](c, ctx, http.MethodPut, "/admin/api/products/"+url.PathEscape(idOrSlug), nil, in)
	return &w.Product, err
}
func (c *Client) DeleteProduct(ctx context.Context, idOrSlug string) error {
	return c.doJSON(ctx, http.MethodDelete, "/admin/api/products/"+url.PathEscape(idOrSlug), nil, nil, nil)
}
func (c *Client) UploadProductIcon(ctx context.Context, idOrSlug, filePath string) (*ProductIconResult, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read icon file %s: %w", filePath, err)
	}
	if len(raw) == 0 || len(raw) > 5<<20 {
		return nil, fmt.Errorf("icon file must be between 1 byte and 5 MB")
	}
	body := map[string]any{"icon_base64": base64.StdEncoding.EncodeToString(raw)}
	return doReq[ProductIconResult](c, ctx, http.MethodPut, "/admin/api/products/"+url.PathEscape(idOrSlug)+"/icon", nil, body)
}
func (c *Client) RefreshProductIcon(ctx context.Context, idOrSlug, releaseID, variantID string) (*ProductIconResult, error) {
	body := map[string]any{}
	if releaseID != "" {
		body["release_id"] = releaseID
	}
	if variantID != "" {
		body["variant_id"] = variantID
	}
	return doReq[ProductIconResult](c, ctx, http.MethodPost, "/admin/api/products/"+url.PathEscape(idOrSlug)+"/icon/refresh", nil, body)
}
func (c *Client) ListVariants(ctx context.Context) ([]Variant, error) {
	var w struct {
		Items []Variant `json:"items"`
	}
	return w.Items, c.doJSON(ctx, http.MethodGet, "/admin/api/variants", nil, nil, &w)
}
func (c *Client) CreateVariant(ctx context.Context, productIDOrSlug string, in VariantInput) (*Variant, error) {
	w, err := doReq[variantWrap](c, ctx, http.MethodPost, "/admin/api/products/"+url.PathEscape(productIDOrSlug)+"/variants", nil, in)
	return &w.Variant, err
}
func (c *Client) UpdateVariant(ctx context.Context, variantID string, in VariantInput) (*Variant, error) {
	w, err := doReq[variantWrap](c, ctx, http.MethodPut, "/admin/api/variants/"+url.PathEscape(variantID), nil, in)
	return &w.Variant, err
}
func (c *Client) DeleteVariant(ctx context.Context, variantID string) error {
	return c.doJSON(ctx, http.MethodDelete, "/admin/api/variants/"+url.PathEscape(variantID), nil, nil, nil)
}
func (c *Client) GetVariantStats(ctx context.Context, variantID string) (*VariantStatsData, error) {
	return doReq[VariantStatsData](c, ctx, http.MethodGet, "/admin/api/variants/"+url.PathEscape(variantID)+"/stats", nil, nil)
}
func (c *Client) UpdateRelease(ctx context.Context, releaseID string, in ReleaseUpdateInput) (*Release, error) {
	w, err := doReq[releaseWrap](c, ctx, http.MethodPut, "/admin/api/releases/"+url.PathEscape(releaseID), nil, in)
	return &w.Release, err
}
func (c *Client) ResignRelease(ctx context.Context, releaseID string, noLANCache bool) (*ResignReleaseResult, error) {
	body := map[string]any{"no_lan_cache": noLANCache}
	return doReq[ResignReleaseResult](c, ctx, http.MethodPost, "/admin/api/releases/"+url.PathEscape(releaseID)+"/resign", nil, body)
}
func (c *Client) DeleteRelease(ctx context.Context, releaseID string) error {
	return c.doJSON(ctx, http.MethodDelete, "/admin/api/releases/"+url.PathEscape(releaseID), nil, nil, nil)
}
func (c *Client) ParseApp(ctx context.Context, filePath string) (map[string]any, error) {
	base, err := c.uploadBase(ctx)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	return result, c.doMultipart(ctx, base+"/admin/api/parse-app", "app_file", filePath, nil, nil, &result)
}

// Upload publishes the package through the office cache when this machine
// can reach it, else sends it straight to S3 when the server supports it, and
// otherwise through the server.
func (c *Client) Upload(ctx context.Context, req UploadRequest) (*UploadResult, error) {
	if res, err := c.lanUpload(ctx, req); !errors.Is(err, errLANUnavailable) {
		return res, err
	}
	if res, err := c.directUpload(ctx, req); !errors.Is(err, errDirectUnavailable) {
		return res, err
	}
	base, err := c.uploadBase(ctx)
	if err != nil {
		return nil, err
	}
	var result UploadResult
	return &result, c.doMultipart(ctx, base+uploadPath(req), "app_file", req.FilePath, uploadFields(req), req.OnProgress, &result)
}

// errLANUnavailable means the office cache cannot take this upload: the
// server has none, it is out of reach, or the variant is signed on the server.
var errLANUnavailable = errors.New("LAN publish unavailable")

// lanUpload sends the package to the office cache, which signs it, makes it
// available in the office at once and uploads it to S3 afterwards. Once the
// upload has started, errors are final: the cache may already have published it.
// An upload with a request key skips a cache that does not pass keys on.
func (c *Client) lanUpload(ctx context.Context, req UploadRequest) (*UploadResult, error) {
	if req.NoLANCache || c.UploadURL != "" || c.BaseURL == "" {
		return nil, errLANUnavailable
	}
	origin, hc, passesKeys, err := c.LANCache(ctx)
	if origin == "" || err != nil || (req.RequestKey != "" && !passesKeys) {
		return nil, errLANUnavailable
	}
	var result UploadResult
	err = c.doMultipartWithClient(ctx, hc, origin+uploadPath(req), "app_file", req.FilePath, uploadFields(req), req.OnProgress, &result)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.Code == "LAN_PUBLISH_UNAVAILABLE") {
		return nil, errLANUnavailable
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// LANCache returns the office cache the server names, or "" when it names
// none, an HTTP client for it, and whether it passes request keys on to the
// server. err is set when this machine cannot reach it, or when it answers
// with a server error, as a reverse proxy does (502) while the cache behind it
// is down. Results are single-flighted and cached for the lifetime of Client.
func (c *Client) LANCache(ctx context.Context) (string, *http.Client, bool, error) {
	cfg, err := c.UploadConfig(ctx)
	if err != nil || cfg.LANCacheOrigin == "" {
		return "", nil, false, err
	}
	origin := NormalizeServerURL(cfg.LANCacheOrigin)
	for {
		c.cacheMu.Lock()
		if c.lanCached && c.lanCachedURL == origin {
			o, hc, pk, lErr := c.lanOrigin, c.lanHTTP, c.lanPassesKeys, c.lanErr
			c.cacheMu.Unlock()
			return o, hc, pk, lErr
		}
		if ch := c.lanInFlight; ch != nil {
			c.cacheMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return "", nil, false, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.lanInFlight = ch
		c.cacheMu.Unlock()

		var (
			hc         *http.Client
			passesKeys bool
			probeErr   error
			completed  bool
		)
		func() {
			defer func() {
				c.cacheMu.Lock()
				if completed && ctx.Err() == nil {
					c.lanCached = true
					c.lanCachedURL = origin
					c.lanOrigin = origin
					c.lanHTTP = hc
					c.lanPassesKeys = passesKeys
					c.lanErr = probeErr
				}
				c.lanInFlight = nil
				close(ch)
				c.cacheMu.Unlock()
			}()

			tr := newLANTransport()
			hc = &http.Client{Transport: tr}
			probeCtx, cancel := context.WithTimeout(ctx, lanProbeTimeout)
			defer cancel()
			var probe *http.Request
			probe, probeErr = http.NewRequestWithContext(probeCtx, http.MethodHead, origin, nil)
			if probeErr == nil {
				var resp *http.Response
				if resp, probeErr = hc.Do(probe); probeErr == nil {
					resp.Body.Close()
					passesKeys = resp.Header.Get("X-AOTA-Upload-Receipts") == "1"
					if resp.StatusCode >= 500 {
						probeErr = fmt.Errorf("HEAD %s answered %s", origin, resp.Status)
					}
				}
			}
			if probeErr != nil {
				tr.CloseIdleConnections()
				hc = nil
			}
			completed = true
		}()
		return origin, hc, passesKeys, probeErr
	}
}

func uploadPath(req UploadRequest) string {
	if req.Smart {
		return "/smart-upload"
	}
	return "/upload"
}

func uploadFields(req UploadRequest) map[string]string {
	fields := map[string]string{"variant_id": req.VariantID}
	for k, v := range map[string]string{"version": req.Version, "channel": req.Channel, "min_os": req.MinOS, "changelog": req.Changelog} {
		if v != "" {
			fields[k] = v
		}
	}
	if req.SparkleEdSignature != "" {
		fields["sparkle_ed_signature"] = req.SparkleEdSignature
	}
	if req.Build > 0 {
		fields["build"] = strconv.FormatInt(req.Build, 10)
	}
	if req.RequestKey != "" {
		fields["request_key"], fields["source_sha256"] = req.RequestKey, req.SourceSHA256
	}
	if req.UpdateIcon {
		fields["update_icon"] = "true"
	}
	return fields
}

// UploadReceipt returns the release recorded for an upload's request key. It
// fails with 404 when the server recorded none, so the upload may be sent again
// with the same key, and with 410 when that release has been deleted since.
func (c *Client) UploadReceipt(ctx context.Context, variantID, requestKey string) (*UploadResult, error) {
	var w struct {
		Result UploadResult `json:"result"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/admin/api/upload-receipts", buildQuery("variant_id", variantID, "request_key", requestKey), nil, &w); err != nil {
		return nil, err
	}
	w.Result.Replayed = true
	return &w.Result, nil
}

// uploadBase picks where file uploads go: the explicit upload URL, else the
// upload domain set in the server's settings, else the server itself.
func (c *Client) uploadBase(ctx context.Context) (string, error) {
	if c.UploadURL != "" || c.BaseURL == "" {
		return NormalizeServerURL(c.UploadURL), nil
	}
	cfg, err := c.UploadConfig(ctx)
	if err != nil {
		return "", err
	}
	if d := NormalizeServerURL(cfg.UploadDomain); d != "" {
		return d, nil
	}
	return c.BaseURL, nil
}

func (c *Client) doMultipart(ctx context.Context, endpoint, fileField, filePath string, fields map[string]string, onProgress func(sent, total int64), out any) error {
	hc := c.UploadHTTP
	if hc == nil {
		hc = c.HTTP
	}
	return c.doMultipartWithClient(ctx, hc, endpoint, fileField, filePath, fields, onProgress, out)
}

func (c *Client) doMultipartWithClient(ctx context.Context, hc *http.Client, endpoint, fileField, filePath string, fields map[string]string, onProgress func(sent, total int64), out any) error {
	if c.BaseURL == "" && c.UploadURL == "" {
		return &APIError{StatusCode: http.StatusUnauthorized, Code: "NO_SERVER", Message: "server URL not configured"}
	}
	if hc == nil {
		hc = c.HTTP
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	maxAttempts := 1
	if fields["request_key"] != "" {
		maxAttempts = multipartMaxAttempts
	}

	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			delay := multipartRetryBase << (attempt - 1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		sent, total, err := c.sendMultipartOnce(ctx, hc, endpoint, fileField, filePath, keys, fields, onProgress, out)
		if err == nil {
			return nil
		}
		lastErr = err
		var apiErr *APIError
		if attempt+1 < maxAttempts && ctx.Err() == nil && errors.As(err, &apiErr) && apiErr.StatusCode == 0 && sent < total {
			continue
		}
		return err
	}
	return lastErr
}

func (c *Client) sendMultipartOnce(ctx context.Context, hc *http.Client, endpoint, fileField, filePath string, fieldKeys []string, fields map[string]string, onProgress func(sent, total int64), out any) (int64, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, 0, fmt.Errorf("open file %s: %w", filePath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, 0, fmt.Errorf("stat file %s: %w", filePath, err)
	}
	fileSize := st.Size()

	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	for _, k := range fieldKeys {
		if err := mw.WriteField(k, fields[k]); err != nil {
			return 0, 0, err
		}
	}
	if _, err := mw.CreateFormFile(fileField, filepath.Base(filePath)); err != nil {
		return 0, 0, err
	}
	footer := []byte("\r\n--" + mw.Boundary() + "--\r\n")
	totalLen := int64(head.Len()) + fileSize + int64(len(footer))

	var fileReader io.Reader = io.LimitReader(f, fileSize)
	if onProgress != nil {
		fileReader = &progressReader{r: fileReader, total: fileSize, cb: onProgress}
	}
	body := &byteCountReader{r: io.MultiReader(bytes.NewReader(head.Bytes()), fileReader, bytes.NewReader(footer))}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return 0, totalLen, err
	}
	req.ContentLength = totalLen
	c.setHeaders(req, mw.FormDataContentType())
	resp, err := hc.Do(req)
	if err != nil {
		return body.n.Load(), totalLen, &APIError{StatusCode: 0, Code: "NETWORK_ERROR", Message: err.Error()}
	}
	defer resp.Body.Close()
	return body.n.Load(), totalLen, decodeEnvelope(resp, out)
}

type byteCountReader struct {
	r io.Reader
	n atomic.Int64
}

func (r *byteCountReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.n.Add(int64(n))
	}
	return n, err
}

type progressReader struct {
	r           io.Reader
	sent, total int64
	cb          func(sent, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.sent += int64(n)
		p.cb(p.sent, p.total)
	}
	return n, err
}

type ListDevicesOptions struct {
	VariantID, AppID, Query, From, To string
	Limit, Offset                     int
	Unregistered                      bool
}

func (c *Client) ListDevices(ctx context.Context, o ListDevicesOptions) (*IOSDeviceListData, error) {
	return doReq[IOSDeviceListData](c, ctx, http.MethodGet, "/admin/api/ios_devices",
		buildQuery("variant_id", o.VariantID, "app_id", o.AppID, "q", o.Query, "from", o.From, "to", o.To, "limit", intStr(o.Limit), "offset", intStr(o.Offset), "unregistered", boolStr(o.Unregistered)), nil)
}
func (c *Client) UpdateDevice(ctx context.Context, deviceID, deviceName string) (*IOSDevice, error) {
	return doReq[IOSDevice](c, ctx, http.MethodPatch, "/admin/api/devices/"+url.PathEscape(deviceID), nil, map[string]any{"device_name": deviceName})
}
func (c *Client) RegisterDevice(ctx context.Context, deviceID string) (map[string]any, error) {
	var data map[string]any
	return data, c.doJSON(ctx, http.MethodPost, "/admin/api/devices/"+url.PathEscape(deviceID)+"/register-apple", nil, nil, &data)
}
func (c *Client) BatchRegisterDevices(ctx context.Context, deviceIDs []string) (*BatchRegisterResult, error) {
	return doReq[BatchRegisterResult](c, ctx, http.MethodPost, "/admin/api/devices/register-apple", nil, map[string]any{"device_ids": deviceIDs})
}
func (c *Client) AppleStatus(ctx context.Context) (*AppleStatusData, error) {
	return doReq[AppleStatusData](c, ctx, http.MethodGet, "/admin/api/apple/status", nil, nil)
}
func (c *Client) AppleListDevices(ctx context.Context) ([]map[string]any, error) {
	var data []map[string]any
	return data, c.doJSON(ctx, http.MethodGet, "/admin/api/apple/devices", nil, nil, &data)
}

type ListEventsOptions struct {
	Type, ProductID, AppID, VariantID, ReleaseID, SessionID, DeviceID, Status, ErrorCode, From, To string
	Limit, Offset                                                                                  int
}

func (c *Client) ListEvents(ctx context.Context, o ListEventsOptions) (*EventListData, error) {
	return doReq[EventListData](c, ctx, http.MethodGet, "/admin/api/events",
		buildQuery(
			"type", o.Type, "product_id", o.ProductID, "app_id", o.AppID, "variant_id", o.VariantID, "release_id", o.ReleaseID,
			"session_id", o.SessionID, "device_id", o.DeviceID, "status", o.Status, "error_code", o.ErrorCode,
			"from", o.From, "to", o.To, "limit", intStr(o.Limit), "offset", intStr(o.Offset),
		), nil)
}

type TelemetrySummaryOptions struct {
	ProductID, VariantID, ReleaseID, Platform, From, To, Days string
}

func (c *Client) TelemetrySummary(ctx context.Context, o TelemetrySummaryOptions) (*TelemetrySummaryData, error) {
	return doReq[TelemetrySummaryData](c, ctx, http.MethodGet, "/admin/api/telemetry/summary",
		buildQuery("product_id", o.ProductID, "variant_id", o.VariantID, "release_id", o.ReleaseID,
			"platform", o.Platform, "from", o.From, "to", o.To, "days", o.Days), nil)
}

type TelemetryTraceOptions struct {
	SessionID, DeviceID, UDID string
	Limit                     int
}

func (c *Client) TelemetryTrace(ctx context.Context, o TelemetryTraceOptions) (*TelemetryTraceData, error) {
	return doReq[TelemetryTraceData](c, ctx, http.MethodGet, "/admin/api/telemetry/trace",
		buildQuery("session_id", o.SessionID, "device_id", o.DeviceID, "udid", o.UDID, "limit", intStr(o.Limit)), nil)
}

func (c *Client) ExportCSV(ctx context.Context, kind string, params url.Values, w io.Writer) error {
	if c.BaseURL == "" {
		return &APIError{StatusCode: http.StatusUnauthorized, Code: "NO_SERVER", Message: "server URL not configured"}
	}
	path, ok := map[string]string{"releases": "/admin/exports/releases.csv", "events": "/admin/exports/events.csv", "devices": "/admin/exports/ios_devices.csv", "ios_devices": "/admin/exports/ios_devices.csv"}[kind]
	if !ok {
		return &APIError{StatusCode: http.StatusBadRequest, Code: "INVALID_EXPORT", Message: "export kind must be releases, events, or devices"}
	}
	endpoint := c.BaseURL + path
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	c.setHeaders(req, "")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &APIError{StatusCode: 0, Code: "NETWORK_ERROR", Message: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return decodeEnvelope(resp, nil)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

func (c *Client) ListTokens(ctx context.Context) ([]AccessToken, error) {
	var w struct {
		Items []AccessToken `json:"items"`
	}
	return w.Items, c.doJSON(ctx, http.MethodGet, "/admin/api/tokens", nil, nil, &w)
}
func (c *Client) CreateToken(ctx context.Context, in AccessTokenInput) (*AccessToken, error) {
	w, err := doReq[struct {
		Token AccessToken `json:"token"`
	}](c, ctx, http.MethodPost, "/admin/api/tokens", nil, in)
	if err != nil {
		return nil, err
	}
	return &w.Token, nil
}
func (c *Client) UpdateToken(ctx context.Context, id string, in AccessTokenInput) (*AccessToken, error) {
	w, err := doReq[struct {
		Token AccessToken `json:"token"`
	}](c, ctx, http.MethodPut, "/admin/api/tokens/"+url.PathEscape(id), nil, in)
	if err != nil {
		return nil, err
	}
	return &w.Token, nil
}
func (c *Client) RotateToken(ctx context.Context, id string) (*AccessToken, error) {
	w, err := doReq[struct {
		Token AccessToken `json:"token"`
	}](c, ctx, http.MethodPost, "/admin/api/tokens/"+url.PathEscape(id)+"/rotate", nil, nil)
	if err != nil {
		return nil, err
	}
	return &w.Token, nil
}
func (c *Client) DeleteToken(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/admin/api/tokens/"+url.PathEscape(id), nil, nil, nil)
}

func (c *Client) GetSettings(ctx context.Context) (*SystemSettings, error) {
	return doReq[SystemSettings](c, ctx, http.MethodGet, "/admin/api/settings", nil, nil)
}
func (c *Client) UpdateSettings(ctx context.Context, in SystemSettingsUpdate) (*SystemSettings, error) {
	return doReq[SystemSettings](c, ctx, http.MethodPut, "/admin/api/settings", nil, in)
}

func (c *Client) GetProductWebhook(ctx context.Context, productIDOrSlug string) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodGet, "/admin/api/products/"+url.PathEscape(productIDOrSlug)+"/webhook", nil, nil)
}
func (c *Client) SetProductWebhook(ctx context.Context, productIDOrSlug string, in WebhookInput) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodPut, "/admin/api/products/"+url.PathEscape(productIDOrSlug)+"/webhook", nil, in)
}
func (c *Client) DeleteProductWebhook(ctx context.Context, productIDOrSlug string) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodDelete, "/admin/api/products/"+url.PathEscape(productIDOrSlug)+"/webhook", nil, nil)
}
func (c *Client) TestProductWebhook(ctx context.Context, productIDOrSlug string) (*WebhookTestResult, error) {
	return doReq[WebhookTestResult](c, ctx, http.MethodPost, "/admin/api/products/"+url.PathEscape(productIDOrSlug)+"/webhook/test", nil, nil)
}

func (c *Client) GetAdminWebhook(ctx context.Context) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodGet, "/admin/api/admin-webhook", nil, nil)
}
func (c *Client) SetAdminWebhook(ctx context.Context, in WebhookInput) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodPut, "/admin/api/admin-webhook", nil, in)
}
func (c *Client) DeleteAdminWebhook(ctx context.Context) (*WebhookConfig, error) {
	return doReq[WebhookConfig](c, ctx, http.MethodDelete, "/admin/api/admin-webhook", nil, nil)
}
func (c *Client) TestAdminWebhook(ctx context.Context) (*WebhookTestResult, error) {
	return doReq[WebhookTestResult](c, ctx, http.MethodPost, "/admin/api/admin-webhook/test", nil, nil)
}

type ListDetectedIssuesOptions struct {
	Product, Operation, Status string
	Limit                      int
}

func (c *Client) ListDetectedIssues(ctx context.Context, o ListDetectedIssuesOptions) (*DetectedIssueListData, error) {
	return doReq[DetectedIssueListData](c, ctx, http.MethodGet, "/admin/api/detected-issues",
		buildQuery("product", o.Product, "operation", o.Operation, "status", o.Status, "limit", intStr(o.Limit)), nil)
}

func (c *Client) GetDetectedIssue(ctx context.Context, issueID string) (*DetectedIssueDetail, error) {
	return doReq[DetectedIssueDetail](c, ctx, http.MethodGet, "/admin/api/detected-issues/"+url.PathEscape(issueID), nil, nil)
}

func (c *Client) UpdateDetectedIssueStatus(ctx context.Context, issueID, status, reportedURL string) (*DetectedIssueDetail, error) {
	body := map[string]any{"status": status}
	if strings.TrimSpace(reportedURL) != "" {
		body["reported_url"] = strings.TrimSpace(reportedURL)
	}
	return doReq[DetectedIssueDetail](c, ctx, http.MethodPost, "/admin/api/detected-issues/"+url.PathEscape(issueID)+"/status", nil, body)
}
