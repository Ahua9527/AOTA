package handlers

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/lancache"
)

const (
	maxLANPublishFormFieldBytes = 16 << 20
	maxLANPublishTotalFormBytes = 32 << 20
)

// lanPublishUploadConfigTTL and lanPublishNow are variables so tests can verify
// upload-config caching and expiration deterministically.
var (
	lanPublishUploadConfigTTL = 5 * time.Minute
	lanPublishNow             = time.Now
)

// LANPublishHandler runs on the office cache. It takes the same /upload and
// /smart-upload requests as the server, processes the package here with the
// server's signing materials, stores it in dir and records it on the server
// as a LAN-only release; the upload to S3 follows in the background (wake).
// Other requests go to files.
func LANPublishHandler(dir, origin string, key []byte, wake chan<- struct{}, files http.Handler) http.Handler {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 16
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 90 * time.Second
	pub := &lanPublisher{
		dir:    dir,
		origin: origin,
		key:    key,
		wake:   wake,
		hc:     &http.Client{Timeout: 2 * time.Minute, Transport: tr},
	}
	r := gin.New()
	r.Use(gin.Recovery(), func(c *gin.Context) {
		// Answers the uploader's probe (HEAD /) too: this cache passes on
		// request_key and source_sha256 when the server keeps upload receipts.
		c.Header("X-AOTA-Upload-Receipts", "1")
	})
	r.POST("/upload", pub.upload(false))
	r.POST("/smart-upload", pub.upload(true))
	r.NoRoute(gin.WrapH(files))
	return r
}

type lanPublisher struct {
	dir, origin string
	key         []byte
	wake        chan<- struct{}
	hc          *http.Client

	cfgMu             sync.RWMutex
	cfgCached         bool
	cfgUploadReceipts bool
	cfgExpiresAt      time.Time
}

// cacheRequeueStatus is a variable so tests can exercise all three states.
var cacheRequeueStatus = lancache.RequeueStatus

// call posts to the server for the uploader (a GET when body is nil). On
// failure it answers the uploader with the server's error, or with failStatus
// and failCode when the server could not be reached.
func (p *lanPublisher) call(c *gin.Context, path string, body, out any, failStatus int, failCode string) bool {
	ctx, token := c.Request.Context(), c.GetHeader("X-Auth-Token")
	var err error
	if body == nil {
		err = lancache.GetJSON(ctx, p.hc, p.origin, p.key, token, path, out)
	} else {
		err = lancache.PostJSON(ctx, p.hc, p.origin, p.key, token, path, body, out)
	}
	var origin *lancache.OriginError
	switch {
	case err == nil:
		return true
	case errors.As(err, &origin):
		c.Data(origin.Status, "application/json", origin.Body)
	default:
		log.Printf("[lan-publish] %s: %v", path, err)
		errJSON(c, failStatus, failCode, "could not reach the AOTA server")
	}
	return false
}

type streamedMultipartUpload struct {
	work         string
	path         string
	origFilename string
	ext          string
	name         string
	size         int64
	sha256       string
	fields       map[string]string
}

func (u *streamedMultipartUpload) cleanup() {
	if u != nil && u.work != "" {
		_ = os.RemoveAll(u.work)
	}
}

// streamMultipart reads a multipart upload in a single pass, writing app_file
// directly into a temp directory under p.dir while computing its SHA-256 and
// collecting form fields in any part order.
func (p *lanPublisher) streamMultipart(c *gin.Context) (*streamedMultipartUpload, bool) {
	mr, err := c.Request.MultipartReader()
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing app_file")
		return nil, false
	}
	up := &streamedMultipartUpload{fields: make(map[string]string, 12)}
	ok := false
	defer func() {
		if !ok {
			up.cleanup()
		}
	}()
	var (
		gotFile   bool
		totalForm int64
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid multipart upload")
			return nil, false
		}
		formName := part.FormName()
		if formName == "app_file" && part.FileName() != "" {
			if !gotFile {
				work, err := os.MkdirTemp(p.dir, ".publish-")
				if err != nil {
					_ = part.Close()
					errJSON(c, http.StatusInternalServerError, "IO", err.Error())
					return nil, false
				}
				up.work = work
				up.origFilename = part.FileName()
				up.ext = detectFileExt(up.origFilename)
				up.name = safeUploadFilename(up.origFilename, up.ext)
				up.path = filepath.Join(work, up.name)
				dst, err := os.OpenFile(up.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
				if err != nil {
					_ = part.Close()
					errJSON(c, http.StatusInternalServerError, "IO", err.Error())
					return nil, false
				}
				hasher := sha256.New()
				buf := make([]byte, 128<<10)
				n, copyErr := io.CopyBuffer(io.MultiWriter(dst, hasher), part, buf)
				closeErr := dst.Close()
				_ = part.Close()
				if copyErr != nil {
					errJSON(c, http.StatusInternalServerError, "IO", copyErr.Error())
					return nil, false
				}
				if closeErr != nil {
					errJSON(c, http.StatusInternalServerError, "IO", closeErr.Error())
					return nil, false
				}
				up.size = n
				up.sha256 = hex.EncodeToString(hasher.Sum(nil))
				gotFile = true
			} else {
				_, _ = io.Copy(io.Discard, part)
				_ = part.Close()
			}
			continue
		}
		if part.FileName() != "" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		remaining := maxLANPublishTotalFormBytes - totalForm
		if remaining <= 0 {
			_ = part.Close()
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "form fields too large")
			return nil, false
		}
		limit := min(int64(maxLANPublishFormFieldBytes), remaining)
		raw, readErr := io.ReadAll(io.LimitReader(part, limit+1))
		_ = part.Close()
		if readErr != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid multipart upload")
			return nil, false
		}
		if int64(len(raw)) > limit {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "form field too large")
			return nil, false
		}
		totalForm += int64(len(raw))
		if _, exists := up.fields[formName]; !exists {
			up.fields[formName] = string(raw)
		}
	}
	if !gotFile {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing app_file")
		return nil, false
	}
	ok = true
	return up, true
}

func uploadFieldsFromMap(fields map[string]string) uploadFields {
	return uploadFields{
		Version:            fields["version"],
		Build:              fields["build"],
		Channel:            fields["channel"],
		MinOS:              fields["min_os"],
		Changelog:          fields["changelog"],
		IconBase64:         fields["icon_base64"],
		SparkleEdSignature: fields["sparkle_ed_signature"],
		UpdateIcon:         parseBoolFormField(fields["update_icon"]),
	}
}

func uploadRequestFromMap(fields map[string]string, smart bool) uploadRequest {
	f := uploadFieldsFromMap(fields)
	r := uploadRequest{
		RequestKey:         fields["request_key"],
		SourceSHA256:       fields["source_sha256"],
		Smart:              smart,
		Version:            f.Version,
		Channel:            f.Channel,
		MinOS:              f.MinOS,
		Changelog:          f.Changelog,
		SparkleEdSignature: f.SparkleEdSignature,
	}
	if f.Build != "" {
		build, _ := strconv.ParseInt(f.Build, 10, 64)
		r.Build = &build
	}
	return r
}

func (p *lanPublisher) upload(smart bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		startedAt := time.Now()
		if c.GetHeader("X-Auth-Token") == "" {
			errJSON(c, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		up, ok := p.streamMultipart(c)
		if !ok {
			return
		}
		defer up.cleanup()
		transferMs := time.Since(startedAt).Milliseconds()
		ctx := c.Request.Context()
		request, ok := p.request(c, smart, up.fields, up.sha256)
		if !ok {
			return
		}
		body := gin.H{"variant_id": up.fields["variant_id"], "file_name": up.origFilename}
		if request != nil {
			body["request"] = request
		}
		var answer json.RawMessage
		var prep lanPublishPrepared
		// Nothing is recorded yet, so the uploader can still upload another way.
		if !p.call(c, "/admin/api/lan-publish/prepare", body, &answer, http.StatusConflict, lanPublishUnavailable) {
			return
		}
		if replayed(answer) {
			okJSON(c, http.StatusOK, answer)
			return
		}
		if err := json.Unmarshal(answer, &prep); err != nil {
			errJSON(c, http.StatusConflict, lanPublishUnavailable, "invalid answer from the AOTA server")
			return
		}
		ext, name, path := up.ext, up.name, up.path
		if requiresZipMagic(ext) && !hasZipMagicFile(path) {
			errJSON(c, http.StatusBadRequest, "BAD_FILE", "invalid archive")
			return
		}
		formFields := uploadFieldsFromMap(up.fields)
		params := plainUploadParams(prep.Target, formFields)
		if smart {
			parsed, err := parsePackage(ext, path, up.origFilename, up.size)
			if err != nil {
				errJSON(c, http.StatusBadRequest, "PARSE_ERROR", err.Error())
				return
			}
			params = smartUploadParams(prep.Target, formFields, parsed)
			name = smartUploadFilename(up.origFilename, params.Version, ext)
		}
		var err error
		params.SparkleEdSignature, err = normalizeSparkleEdSignature(params.SparkleEdSignature)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}

		modified, notarized, err := p.sign(c, prep, params, path)
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		sha, size := up.sha256, up.size
		if modified {
			sha, size, err = hashReleaseFile(path)
			if err != nil {
				errJSON(c, http.StatusInternalServerError, "IO", err.Error())
				return
			}
		}
		durMs := time.Since(startedAt).Milliseconds()
		if durMs <= 0 {
			durMs = 1
		}
		commit := lanPublishCommit{
			VariantID: params.VariantID, FileName: name, Identifier: params.Identifier, Version: params.Version,
			Build: params.Build, Channel: params.Channel, MinOS: params.MinOS, Changelog: params.Changelog, SparkleEdSignature: params.SparkleEdSignature,
			SHA256: sha, Size: size, Notarized: notarized, Icon: extractUploadIcon(ctx, params, path, ext),
			IconExplicit: params.IconBase64 != "",
			ClientIP:     c.ClientIP(), UserAgent: c.Request.UserAgent(), Smart: smart, UpdateIcon: params.UpdateIcon,
			DurationMs: durMs, TransferMs: transferMs, Request: request,
		}
		if params.Platform == "ios" {
			commit.Profile, commit.DeviceFamily = readEmbeddedProfile(path), readIPADeviceFamily(path)
		}
		// Keep the file before recording the release, so a recorded release is
		// always here. A file no release uses is removed by the next sync.
		dst := filepath.Join(p.dir, sha)
		now := time.Now()
		if err := os.Rename(path, dst); err != nil || os.Chtimes(dst, now, now) != nil {
			errJSON(c, http.StatusInternalServerError, "IO", "could not store the package in the cache")
			return
		}
		var result json.RawMessage
		// The release may have been recorded even if the reply was lost, so
		// the uploader must not upload it again another way.
		if !p.call(c, "/admin/api/lan-publish/commit", commit, &result, http.StatusBadGateway, "ORIGIN_UNREACHABLE") {
			return
		}
		if replayed(result) {
			// The release is an earlier upload of this request, recorded with
			// its own signed file; queueing this one would make S3 get other
			// bytes. A lost record of that upload is queued again by the sync.
			okJSON(c, http.StatusOK, result)
			return
		}
		var created struct {
			Release struct {
				ID string `json:"id"`
			} `json:"release"`
		}
		err = json.Unmarshal(result, &created)
		if err == nil {
			err = lancache.AddPending(p.dir, lancache.Pending{ReleaseID: created.Release.ID, SHA256: sha})
		}
		if err != nil {
			// The release is recorded but will not reach S3, so it stays
			// office-only. Not an answer the uploader falls back on, as
			// uploading again would record a second release.
			log.Printf("[lan-publish] could not queue %s for S3: %v", created.Release.ID, err)
			var msg string
			switch cacheRequeueStatus() {
			case lancache.RequeueSupported:
				msg = "release %[1]s was recorded and can be installed in the office, but the office cache could not queue its upload to S3 (%[2]v), so it is not public yet. Do not upload it again or delete it: once the cache's storage works, the cache queues it by itself on its next sync, and its log shows \"queued %[1]s for S3 again\""
			case lancache.RequeueUnsupported:
				msg = "release %[1]s was recorded and can be installed in the office, but the office cache could not queue its upload to S3 (%[2]v), so it will not become public. Do not upload it again: fix the cache's storage, then delete the release and upload it again"
			default:
				msg = "release %[1]s was recorded and can be installed in the office, but the office cache could not queue its upload to S3 (%[2]v), so it is not public yet. Keep the release and do not upload it again: fix the cache's storage, then check the cache log for \"queued %[1]s for S3 again\" (or check whether it becomes public); only delete and re-upload it if the server does not support automatic recovery"
			}
			errJSON(c, http.StatusInternalServerError, "LAN_QUEUE_FAILED", fmt.Sprintf(msg, created.Release.ID, err))
			return
		}
		select {
		case p.wake <- struct{}{}:
		default:
		}
		okJSON(c, http.StatusCreated, result)
	}
}

func (p *lanPublisher) uploadReceiptsEnabled(c *gin.Context) (bool, bool) {
	now := lanPublishNow()
	p.cfgMu.RLock()
	if p.cfgCached && now.Before(p.cfgExpiresAt) {
		enabled := p.cfgUploadReceipts
		p.cfgMu.RUnlock()
		return enabled, true
	}
	p.cfgMu.RUnlock()

	var cfg struct {
		UploadReceipts bool `json:"upload_receipts"`
	}
	if !p.call(c, "/admin/api/upload-config", nil, &cfg, http.StatusConflict, lanPublishUnavailable) {
		return false, false
	}
	p.cfgMu.Lock()
	p.cfgCached = true
	p.cfgUploadReceipts = cfg.UploadReceipts
	p.cfgExpiresAt = lanPublishNow().Add(lanPublishUploadConfigTTL)
	p.cfgMu.Unlock()
	return cfg.UploadReceipts, true
}

// request returns what the uploader asked for when it sent a request key and
// the server keeps upload receipts, after checking that the package is the one
// it names. It is nil otherwise, and the upload works as before.
func (p *lanPublisher) request(c *gin.Context, smart bool, fields map[string]string, sourceSHA string) (*uploadRequest, bool) {
	req := uploadRequestFromMap(fields, smart)
	if req.RequestKey == "" {
		return nil, true
	}
	enabled, ok := p.uploadReceiptsEnabled(c)
	if !ok {
		return nil, false
	}
	if !enabled {
		return nil, true
	}
	if _, err := req.receipt(""); err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return nil, false
	}
	if sourceSHA != req.SourceSHA256 {
		errJSON(c, http.StatusBadRequest, "SOURCE_SHA256_MISMATCH", "the uploaded file does not match source_sha256")
		return nil, false
	}
	return &req, true
}

// replayed reports whether the server answered with the release already
// recorded for the request key, which goes to the uploader as it is.
func replayed(answer json.RawMessage) bool {
	var out struct {
		Replayed bool `json:"replayed"`
	}
	return json.Unmarshal(answer, &out) == nil && out.Replayed
}

// sign processes packages that have a server-side signing policy and reports
// whether path was modified on disk. macOS packages pass through unchanged.
func (p *lanPublisher) sign(c *gin.Context, prep lanPublishPrepared, params uploadParams, path string) (bool, bool, error) {
	if params.Platform == "macos" {
		return false, detectMacNotarization(path), nil
	}
	kit := prep.Signing
	if kit == nil {
		return false, false, nil
	}
	var fetch func(string, *x509.Certificate, []byte) ([]byte, error)
	if params.Platform == "ios" {
		fetch = func(id string, cert *x509.Certificate, current []byte) ([]byte, error) {
			var out struct {
				Profile []byte `json:"profile"`
			}
			err := lancache.PostJSON(c.Request.Context(), p.hc, p.origin, p.key, c.GetHeader("X-Auth-Token"), "/admin/api/lan-publish/profile",
				gin.H{"variant_id": params.VariantID, "bundle_id": id, "certificate": cert.Raw, "current": current}, &out)
			return out.Profile, err
		}
	}
	beforeInfo, beforeErr := os.Stat(path)
	stage := func(dir string) error { return writeMaterialFiles(dir, kit.Files) }
	_, notarized, err := signPackage(c.Request.Context(), params.Platform, path, kit.Policy, "", stage, fetch)
	if err != nil {
		return true, notarized, err
	}
	afterInfo, afterErr := os.Stat(path)
	unchanged := beforeErr == nil && afterErr == nil &&
		os.SameFile(beforeInfo, afterInfo) &&
		beforeInfo.Size() == afterInfo.Size() &&
		beforeInfo.ModTime().Equal(afterInfo.ModTime())
	return !unchanged, notarized, nil
}
