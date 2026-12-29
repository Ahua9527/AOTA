package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

// errDirectUnavailable means the server cannot take direct uploads: it is an
// older version or does not store packages in S3.
var errDirectUnavailable = errors.New("direct upload unavailable")

const (
	directPartWorkers      = 6
	directPartAttempts     = 3
	directCompleteAttempts = 3
	// directPollRetries rides out about two minutes of failed status checks,
	// such as a server restart while it processes the package.
	directPollRetries = 40
)

var (
	directPollInitialInterval = 150 * time.Millisecond
	directPollMaxInterval     = 3 * time.Second
	directPartStallTimeout    = 30 * time.Second
	directPartRetryBase       = 2 * time.Second
	directCompleteRetryBase   = 500 * time.Millisecond
)

type directUploadStart struct {
	Upload struct {
		ID       string `json:"id"`
		PartSize int64  `json:"part_size"`
		Parts    []struct {
			Number int    `json:"number"`
			URL    string `json:"url"`
		} `json:"parts"`
	} `json:"upload"`
}

type directUploadStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Status  int    `json:"status"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result *UploadResult `json:"result"`
}

// directUpload sends the package straight to the server's S3 bucket, then
// waits while the server processes it.
func (c *Client) directUpload(ctx context.Context, req UploadRequest) (*UploadResult, error) {
	if c.BaseURL == "" {
		return nil, errDirectUnavailable
	}
	f, err := os.Open(req.FilePath)
	if err != nil {
		return nil, fmt.Errorf("open file %s: %w", req.FilePath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file %s: %w", req.FilePath, err)
	}
	body := map[string]any{
		"variant_id": req.VariantID, "file_name": filepath.Base(req.FilePath), "size": st.Size(), "smart": req.Smart,
		"version": req.Version, "build": req.Build, "channel": req.Channel, "min_os": req.MinOS, "changelog": req.Changelog,
	}
	if req.SparkleEdSignature != "" {
		body["sparkle_ed_signature"] = req.SparkleEdSignature
	}
	if req.UpdateIcon {
		body["update_icon"] = true
	}
	if req.RequestKey != "" {
		body["request_key"], body["source_sha256"] = req.RequestKey, req.SourceSHA256
	}
	// A request key that already has a release gets that release back instead
	// of an upload to start.
	var start struct {
		directUploadStart
		UploadResult
	}
	err = c.doJSON(ctx, http.MethodPost, "/admin/api/uploads", nil, body, &start)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.Code == "DIRECT_UPLOAD_UNAVAILABLE") {
		return nil, errDirectUnavailable
	}
	if err != nil {
		return nil, err
	}
	if start.Replayed {
		return &start.UploadResult, nil
	}
	up := start.Upload
	etags, err := c.UploadParts(ctx, f, st.Size(), up.PartSize, len(up.Parts), func(i int) string { return up.Parts[i].URL }, req.OnProgress)
	if err != nil {
		return nil, err
	}
	parts := make([]map[string]any, len(etags))
	for i, etag := range etags {
		parts[i] = map[string]any{"number": i + 1, "etag": etag}
	}
	status, err := c.completeDirectUpload(ctx, up.ID, parts)
	if err != nil {
		return nil, err
	}
	return c.waitDirectUpload(ctx, status)
}

// completeDirectUpload completes an S3 multipart upload on the server, retrying
// transient network errors and 5xx responses because the endpoint is idempotent.
func (c *Client) completeDirectUpload(ctx context.Context, uploadID string, parts []map[string]any) (directUploadStatus, error) {
	path := "/admin/api/uploads/" + url.PathEscape(uploadID) + "/complete"
	payload := map[string]any{"parts": parts}
	var lastErr error
	for attempt := range directCompleteAttempts {
		if attempt > 0 {
			delay := directCompleteRetryBase << (attempt - 1)
			select {
			case <-ctx.Done():
				return directUploadStatus{}, ctx.Err()
			case <-time.After(delay):
			}
		}
		var status directUploadStatus
		err := c.doJSON(ctx, http.MethodPost, path, nil, payload, &status)
		if err == nil {
			return status, nil
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || (apiErr.StatusCode != 0 && apiErr.StatusCode < 500) {
			return directUploadStatus{}, err
		}
		lastErr = err
	}
	return directUploadStatus{}, lastErr
}

// UploadParts PUTs each part to its presigned URL, a few at a time, and
// returns the ETags in part order.
func (c *Client) UploadParts(ctx context.Context, f *os.File, size, partSize int64, count int, partURL func(int) string, onProgress func(sent, total int64)) ([]string, error) {
	var sent atomic.Int64
	var lastReported atomic.Int64
	var cbMu sync.Mutex
	var report func(int64)
	if onProgress != nil {
		reportStep := max(size/100, int64(256<<10))
		report = func(delta int64) {
			totalSent := sent.Add(delta)
			if delta < 0 || totalSent >= size || totalSent-lastReported.Load() >= reportStep {
				cbMu.Lock()
				cur := sent.Load()
				if delta < 0 || cur >= size || cur-lastReported.Load() >= reportStep {
					lastReported.Store(cur)
					onProgress(cur, size)
				}
				cbMu.Unlock()
			}
		}
	}
	etags := make([]string, count)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(directPartWorkers)
	for i := range count {
		g.Go(func() error {
			offset := int64(i) * partSize
			etag, err := c.putPart(ctx, io.NewSectionReader(f, offset, min(partSize, size-offset)), partURL(i), report)
			if err != nil {
				return &APIError{Code: "S3_UPLOAD_FAILED", Message: fmt.Sprintf("upload part %d of %d: %v", i+1, count, err)}
			}
			etags[i] = etag
			return nil
		})
	}
	return etags, g.Wait()
}

// putPart uploads one part, retrying a failed attempt twice.
func (c *Client) putPart(ctx context.Context, part *io.SectionReader, partURL string, report func(int64)) (string, error) {
	hc := c.UploadHTTP
	if hc == nil {
		hc = c.HTTP
	}
	attemptTimeout := max(90*time.Second, time.Duration(part.Size()/(64*1024))*time.Second)
	var lastErr error
	for attempt := range directPartAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * directPartRetryBase):
			}
		}
		body := &countingReader{r: io.NewSectionReader(part, 0, part.Size()), size: part.Size(), report: report}
		attemptCtx, stopWatchdog, stalled := startStallWatchdog(ctx, attemptTimeout, directPartStallTimeout, body.n.Load, body.done)
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPut, partURL, body)
		if err != nil {
			stopWatchdog()
			return "", err
		}
		req.ContentLength = part.Size()
		resp, err := hc.Do(req)
		if err == nil {
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if etag := resp.Header.Get("ETag"); resp.StatusCode == http.StatusOK && etag != "" {
				stopWatchdog()
				return etag, nil
			}
			err = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
		} else if stalled.Load() {
			err = fmt.Errorf("upload stalled for %s: %w", directPartStallTimeout, err)
		}
		stopWatchdog()
		if report != nil {
			if n := body.n.Load(); n > 0 {
				report(-n)
			}
		}
		lastErr = err
	}
	return "", lastErr
}

// startStallWatchdog wraps parent with an overall attempt timeout and cancels
// the attempt early if bytesRead makes no forward progress for stallTimeout
// while the request body is still being transmitted (bodyDone() == false).
// Once all body bytes have been delivered to the transport, the watchdog
// disarms so Transport.ResponseHeaderTimeout governs waiting for the server
// response.
func startStallWatchdog(parent context.Context, timeout, stallTimeout time.Duration, bytesRead func() int64, bodyDone func() bool) (context.Context, func(), *atomic.Bool) {
	attemptCtx, cancel := context.WithTimeout(parent, timeout)
	var stalled atomic.Bool
	if stallTimeout <= 0 || bodyDone() {
		return attemptCtx, cancel, &stalled
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		checkEvery := min(stallTimeout/4, time.Second)
		if checkEvery < 10*time.Millisecond {
			checkEvery = 10 * time.Millisecond
		}
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		lastBytes := bytesRead()
		lastProgress := time.Now()
		for {
			select {
			case <-done:
				return
			case <-attemptCtx.Done():
				return
			case now := <-ticker.C:
				if bodyDone() {
					return
				}
				cur := bytesRead()
				if cur != lastBytes {
					lastBytes = cur
					lastProgress = now
				} else if now.Sub(lastProgress) >= stallTimeout {
					stalled.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	stop := func() {
		close(done)
		cancel()
		wg.Wait()
	}
	return attemptCtx, stop, &stalled
}

// waitDirectUpload polls until the server has processed the package, starting
// with short exponential backoff so fast server processing completes promptly.
func (c *Client) waitDirectUpload(ctx context.Context, s directUploadStatus) (*UploadResult, error) {
	retries := 0
	interval := directPollInitialInterval
	for {
		switch s.Status {
		case "done":
			if s.Result == nil {
				return nil, &APIError{StatusCode: http.StatusNotFound, Code: "RELEASE_NOT_FOUND", Message: "the release was deleted after it was processed"}
			}
			return s.Result, nil
		case "failed":
			return nil, &APIError{StatusCode: s.Error.Status, Code: s.Error.Code, Message: s.Error.Message}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		interval = min(interval*2, directPollMaxInterval)
		var next directUploadStatus
		err := c.doJSON(ctx, http.MethodGet, "/admin/api/uploads/"+url.PathEscape(s.ID), nil, nil, &next)
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 0 || apiErr.StatusCode >= 500) && retries < directPollRetries {
			retries++
			continue
		}
		if err != nil {
			return nil, err
		}
		retries, s = 0, next
	}
}

type countingReader struct {
	r      io.Reader
	size   int64
	n      atomic.Int64
	eof    atomic.Bool
	report func(int64)
}

func (r *countingReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	if n > 0 {
		r.n.Add(int64(n))
		if r.report != nil {
			r.report(int64(n))
		}
	}
	if errors.Is(err, io.EOF) {
		r.eof.Store(true)
	}
	return n, err
}

func (r *countingReader) done() bool {
	return r.eof.Load() || r.n.Load() >= r.size
}
