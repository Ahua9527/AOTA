package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	"github.com/Ahua9527/AOTA/internal/store"
)

// fakeLANOrigin is the server as the cache's publish handler sees it.
type fakeLANOrigin struct {
	mu            sync.Mutex
	receipts      bool // upload-config says upload_receipts
	prepareReplay bool
	commitReplay  bool
	paths         []string
	bodies        map[string]map[string]any // last JSON body by path
}

func (f *fakeLANOrigin) start(t *testing.T) *httptest.Server {
	t.Helper()
	product := store.Product{ID: "prd_linux", Slug: "linux"}
	variant := store.Variant{ID: "var_linux", ProductID: product.ID, Platform: "linux"}
	replayed := `{"ok":true,"data":{"release":{"id":"rel_first","lan_only":true},"replayed":true}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paths = append(f.paths, r.URL.Path)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.bodies[r.URL.Path] = body
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/admin/api/upload-config" && f.receipts:
			_, _ = io.WriteString(w, `{"ok":true,"data":{"storage_type":"s3","upload_receipts":true}}`)
		case r.URL.Path == "/admin/api/upload-config":
			_, _ = io.WriteString(w, `{"ok":true,"data":{"storage_type":"s3"}}`)
		case r.URL.Path == "/admin/api/lan-publish/prepare" && f.prepareReplay,
			r.URL.Path == "/admin/api/lan-publish/commit" && f.commitReplay:
			_, _ = io.WriteString(w, replayed)
		case r.URL.Path == "/admin/api/lan-publish/prepare":
			_ = json.NewEncoder(w).Encode(gin.H{"ok": true, "data": lanPublishPrepared{Target: uploadTarget{Product: product, Variant: variant}}})
		case r.URL.Path == "/admin/api/lan-publish/commit":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ok":true,"data":{"release":{"id":"rel_new","lan_only":true}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// reset forgets the calls so far.
func (f *fakeLANOrigin) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths, f.bodies = nil, map[string]map[string]any{}
}

func (f *fakeLANOrigin) called(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if p == path {
			return true
		}
	}
	return false
}

func (f *fakeLANOrigin) request(path string) (map[string]any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.bodies[path]["request"].(map[string]any)
	return req, ok
}

func cacheUpload(t *testing.T, h http.Handler, path string, fields map[string]string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := makeMultipartRequest(t, path, fields, "app.tar.gz", content)
	req.Header.Set("X-Auth-Token", "token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func pendingIDs(t *testing.T, dir string) []string {
	t.Helper()
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, p := range pending {
		ids = append(ids, p.ReleaseID)
	}
	return ids
}

// The cache passes the uploader's request key and fields on to the server as
// the uploader sent them, after checking the package against source_sha256,
// and only when the server keeps upload receipts.
func TestLANPublishCachePassesOnRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := &fakeLANOrigin{receipts: true}
	f.reset()
	origin := f.start(t)
	dir := t.TempDir()
	h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 1), http.NotFoundHandler())
	sha := receiptSHA(receiptPackage)
	keyed := func(extra map[string]string) map[string]string {
		fields := map[string]string{"variant_id": "var_linux", "version": "1.0", "channel": "beta", "changelog": "notes", "request_key": "op-1", "source_sha256": sha}
		for k, v := range extra {
			fields[k] = v
		}
		return fields
	}

	// No build sent: the request has none, so the server takes the package's.
	rr := cacheUpload(t, h, "/smart-upload", keyed(nil), receiptPackage)
	if rr.Code != http.StatusCreated {
		t.Fatalf("smart upload: %d %s", rr.Code, rr.Body)
	}
	want := map[string]any{"request_key": "op-1", "source_sha256": sha, "smart": true, "version": "1.0", "channel": "beta", "min_os": "", "changelog": "notes"}
	for _, path := range []string{"/admin/api/lan-publish/prepare", "/admin/api/lan-publish/commit"} {
		got, ok := f.request(path)
		if !ok || len(got) != len(want) {
			t.Fatalf("%s request = %v, want %v", path, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s request = %v, want %v", path, got, want)
			}
		}
	}
	// A sent build is passed on, even 0.
	f.reset()
	if rr := cacheUpload(t, h, "/upload", keyed(map[string]string{"build": "0"}), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload with build 0: %d %s", rr.Code, rr.Body)
	}
	for _, path := range []string{"/admin/api/lan-publish/prepare", "/admin/api/lan-publish/commit"} {
		if got, _ := f.request(path); got["build"] != float64(0) || got["smart"] != false {
			t.Fatalf("%s request = %v, want build 0 and smart false", path, got)
		}
	}

	// A package that is not the one source_sha256 names is refused before anything is asked of the server.
	f.reset()
	rr = cacheUpload(t, h, "/upload", keyed(map[string]string{"source_sha256": receiptSHA([]byte("other"))}), receiptPackage)
	if rr.Code != http.StatusBadRequest || errorCode(t, rr) != "SOURCE_SHA256_MISMATCH" || f.called("/admin/api/lan-publish/prepare") {
		t.Fatalf("wrong package: %d %s", rr.Code, rr.Body)
	}
	rr = cacheUpload(t, h, "/upload", keyed(map[string]string{"request_key": "not a key"}), receiptPackage)
	if rr.Code != http.StatusBadRequest || f.called("/admin/api/lan-publish/prepare") {
		t.Fatalf("invalid request key: %d %s", rr.Code, rr.Body)
	}

	// Without a request key, as an older CLI uploads: as before.
	f.reset()
	if rr := cacheUpload(t, h, "/upload", map[string]string{"variant_id": "var_linux"}, receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload without key: %d %s", rr.Code, rr.Body)
	}
	if _, ok := f.request("/admin/api/lan-publish/commit"); ok || f.called("/admin/api/upload-config") {
		t.Fatal("upload without key passed on a request or asked for the upload config")
	}

	// A server without receipts gets no request and the package is not checked.
	f.reset()
	f.receipts = false
	hNoReceipts := LANPublishHandler(t.TempDir(), origin.URL, []byte("key"), make(chan struct{}, 1), http.NotFoundHandler())
	if rr := cacheUpload(t, hNoReceipts, "/upload", keyed(map[string]string{"source_sha256": receiptSHA([]byte("other"))}), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload to a server without receipts: %d %s", rr.Code, rr.Body)
	}
	_, inPrepare := f.request("/admin/api/lan-publish/prepare")
	_, inCommit := f.request("/admin/api/lan-publish/commit")
	if inPrepare || inCommit {
		t.Fatal("request passed on to a server without receipts")
	}

	// The uploader's probe learns that this cache passes request keys on.
	probe := httptest.NewRecorder()
	h.ServeHTTP(probe, httptest.NewRequest(http.MethodHead, "/", nil))
	if probe.Header().Get("X-AOTA-Upload-Receipts") != "1" {
		t.Fatalf("probe headers: %v", probe.Header())
	}
}

// When the server answers with the release an earlier upload of the same
// request recorded, the uploader gets that release and this cache queues
// nothing: its own signed file is not the one that release was recorded with.
func TestLANPublishCacheReplayQueuesNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fields := map[string]string{"variant_id": "var_linux", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}
	for _, tc := range []struct {
		name string
		f    *fakeLANOrigin
	}{
		{"commit", &fakeLANOrigin{receipts: true, commitReplay: true}},
		{"prepare", &fakeLANOrigin{receipts: true, prepareReplay: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.f.reset()
			origin := tc.f.start(t)
			dir := t.TempDir()
			wake := make(chan struct{}, 1)
			rr := cacheUpload(t, LANPublishHandler(dir, origin.URL, []byte("key"), wake, http.NotFoundHandler()), "/upload", fields, receiptPackage)
			if id, replayed := responseRelease(t, rr); rr.Code != http.StatusOK || id != "rel_first" || !replayed {
				t.Fatalf("got %d %s, want the replayed release", rr.Code, rr.Body)
			}
			if ids := pendingIDs(t, dir); len(ids) != 0 || len(wake) != 0 {
				t.Fatalf("queued %v after a replay", ids)
			}
			if tc.name == "prepare" && tc.f.called("/admin/api/lan-publish/commit") {
				t.Fatal("committed after prepare answered with the earlier release")
			}
		})
	}
}

// The server records a release published through the cache, but the cache
// never gets the reply. Retrying with the same request key gets that release
// and records no second one; the cache's sync then queues the recorded file,
// with the digest the server has, for S3. A LAN-only release whose file here
// does not match is not queued.
func TestLANPublishLostReplyIsQueuedAgain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	cfg.Server.LANCache.Key = []byte("key")
	v := seedVariant(t, db, "linux", "com.example.linux")
	// LAN publishing needs private S3 settings; these calls do not reach S3.
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": "https://s3.example.invalid", "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	})
	server := gin.New()
	member := server.Group("/admin/api")
	member.GET("/upload-config", GetUploadConfig(db, cfg))
	lan := member.Group("/lan-publish", RequireLANCache(cfg))
	lan.POST("/prepare", LANPublishPrepare(db, cfg))
	lan.POST("/commit", LANPublishCommit(db, cfg))
	internal := server.Group("/internal/lan-cache", RequireLANCache(cfg))
	internal.GET(strings.TrimPrefix(lancache.FeedPath, "/internal/lan-cache"), LANCacheReleases(db))
	internal.GET(strings.TrimPrefix(lancache.LANOnlyPath, "/internal/lan-cache"), LANCacheLANOnly(db))
	var dropped atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/lan-publish/commit" && dropped.CompareAndSwap(false, true) {
			server.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler) // the reply is lost
		}
		server.ServeHTTP(w, r)
	}))
	defer origin.Close()
	dir := t.TempDir()
	cache := LANPublishHandler(dir, origin.URL, cfg.Server.LANCache.Key, make(chan struct{}, 1), http.NotFoundHandler())
	fields := map[string]string{"variant_id": v.ID, "version": "1.0", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}

	if rr := cacheUpload(t, cache, "/upload", fields, receiptPackage); rr.Code != http.StatusBadGateway {
		t.Fatalf("upload whose reply is lost: %d %s", rr.Code, rr.Body)
	}
	var rel store.Release
	if err := db.Where("variant_id = ?", v.ID).First(&rel).Error; err != nil || !rel.LANOnly {
		t.Fatalf("recorded release: %+v %v", rel, err)
	}
	retry := cacheUpload(t, cache, "/upload", fields, receiptPackage)
	if id, replayed := responseRelease(t, retry); retry.Code != http.StatusOK || id != rel.ID || !replayed {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 1 {
		t.Fatalf("releases = %d, want 1", n)
	}
	if n := countRows(t, db, &store.Event{}, "type = ?", "upload"); n != 1 {
		t.Fatalf("upload events = %d, want 1", n)
	}
	if ids := pendingIDs(t, dir); len(ids) != 0 {
		t.Fatalf("queued %v before the sync", ids)
	}
	// Another LAN-only release, whose file here holds other bytes than it should.
	other := store.Release{ID: "rel_other", VariantID: v.ID, Version: "0.9", SHA256: receiptSHA([]byte("what the server has")), SizeBytes: 5, LANOnly: true, StoragePath: "s3://other", CreatedAt: time.Now().Add(-time.Hour)}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, other.SHA256), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		lancache.RunSync(ctx, dir, origin.URL, cfg.Server.LANCache.Key, 10)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(pendingIDs(t, dir)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ReleaseID != rel.ID || pending[0].SHA256 != rel.SHA256 {
		t.Fatalf("pending = %+v, want %s with its digest %s", pending, rel.ID, rel.SHA256)
	}
	if got, _, err := hashReleaseFile(filepath.Join(dir, rel.SHA256)); err != nil || got != rel.SHA256 {
		t.Fatalf("queued file digest %s, %v", got, err)
	}
}

// R1-1: the cache queued a release's file, then re-signing replaced the file
// on the server (its reply to the cache lost, so its commit came late). The
// server refuses the upload of the old file, of the same size, and the
// release stays LAN-only until the cache queues its current file.
func TestLANCacheUploadOfReplacedFileIsRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	cfg.Server.LANCache.Key = []byte("key")
	v := seedVariant(t, db, "linux", "com.example.linux")
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": "https://s3.example.invalid", "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	})
	old, cur := []byte("signed for old devices"), []byte("signed for new devices")
	rel := store.Release{ID: "rel_resigned", VariantID: v.ID, Version: "1.0", SHA256: receiptSHA(old), SizeBytes: int64(len(old)), LANOnly: true, StoragePath: "s3://uploads/rel_resigned/app.tar.gz"}
	if err := db.Create(&rel).Error; err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, b := range [][]byte{old, cur} {
		if err := os.WriteFile(filepath.Join(dir, receiptSHA(b)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := gin.New()
	internal := server.Group("/internal/lan-cache", RequireLANCache(cfg))
	internal.GET(strings.TrimPrefix(lancache.FeedPath, "/internal/lan-cache"), LANCacheReleases(db))
	internal.GET(strings.TrimPrefix(lancache.LANOnlyPath, "/internal/lan-cache"), LANCacheLANOnly(db))
	internal.POST("/uploads/start", LANCacheUploadStart(db))
	origin := httptest.NewServer(server)
	defer origin.Close()
	sync := func(want string) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { lancache.RunSync(ctx, dir, origin.URL, cfg.Server.LANCache.Key, 10); close(done) }()
		deadline := time.Now().Add(10 * time.Second)
		for !hasPending(t, dir, rel.ID, want) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		<-done
		if !hasPending(t, dir, rel.ID, want) {
			t.Fatalf("pending = %+v, want %s with %s", pendingIDs(t, dir), rel.ID, want)
		}
	}

	// The record is written while the server still has the old file ...
	sync(receiptSHA(old))
	// ... and the re-signed file is recorded after.
	db.Model(&store.Release{}).Where("id = ?", rel.ID).Updates(map[string]any{"sha256": receiptSHA(cur), "size_bytes": len(cur)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { lancache.RunUploads(ctx, dir, origin.URL, cfg.Server.LANCache.Key, nil); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(pendingIDs(t, dir)) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if ids := pendingIDs(t, dir); len(ids) != 0 {
		t.Fatalf("record of the old file kept: %v", ids)
	}
	if db.First(&rel, "id = ?", rel.ID); !rel.LANOnly {
		t.Fatal("release left LAN-only with the old file")
	}
	// The next sync queues the current file.
	sync(receiptSHA(cur))

	// The file can also change between start and complete.
	rr := postReceiptJSON(t, LANCacheUploadComplete(db), gin.H{"release_id": rel.ID, "sha256": receiptSHA(old), "key": "k", "upload_id": "u", "etags": []string{`"e"`}})
	if rr.Code != http.StatusGone || errorCode(t, rr) != "FILE_CHANGED" {
		t.Fatalf("complete with the old file: %d %s", rr.Code, rr.Body)
	}
	if db.First(&rel, "id = ?", rel.ID); !rel.LANOnly {
		t.Fatal("complete with the old file made the release public")
	}
}

func hasPending(t *testing.T, dir, id, sha string) bool {
	t.Helper()
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(pending) == 1 && pending[0].ReleaseID == id && pending[0].SHA256 == sha
}

// Single-pass multipart streaming works regardless of part order (including
// app_file before form fields), writes zero spool files to TMPDIR, and cleans
// up temp workspaces on validation errors.
func TestLANPublishCacheStreamsSinglePassAnyFieldOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	emptyTmp := t.TempDir()
	t.Setenv("TMPDIR", emptyTmp)

	f := &fakeLANOrigin{receipts: true}
	f.reset()
	origin := f.start(t)
	dir := t.TempDir()
	h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 2), http.NotFoundHandler())

	payload := bytes.Repeat([]byte("single-pass-stream-data-"), 4096) // ~96KB
	sha := receiptSHA(payload)

	// Put app_file FIRST, before variant_id / request_key / source_sha256 / version.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("app_file", "release.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{
		{"variant_id", "var_linux"},
		{"version", "2.1.0"},
		{"version", "ignored-duplicate"},
		{"build", "42"},
		{"channel", "stable"},
		{"request_key", "stream-order-1"},
		{"source_sha256", sha},
	} {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Auth-Token", "token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("file-first upload failed: %d %s", rr.Code, rr.Body)
	}
	if gotReq, ok := f.request("/admin/api/lan-publish/commit"); !ok || gotReq["version"] != "2.1.0" || gotReq["build"] != float64(42) || gotReq["source_sha256"] != sha {
		t.Fatalf("unexpected commit request: %v", gotReq)
	}
	if commitBody := f.bodies["/admin/api/lan-publish/commit"]; commitBody["sha256"] != sha || commitBody["size"] != float64(len(payload)) {
		t.Fatalf("unexpected commit sha/size: %v", commitBody)
	}
	if stored, err := os.ReadFile(filepath.Join(dir, sha)); err != nil || !bytes.Equal(stored, payload) {
		t.Fatalf("cached artifact mismatch: err=%v len=%d", err, len(stored))
	}
	if tmpEntries, err := os.ReadDir(emptyTmp); err != nil || len(tmpEntries) != 0 {
		t.Fatalf("TMPDIR should remain unused, got entries=%v err=%v", tmpEntries, err)
	}

	// Verify cleanup on source_sha256 mismatch leaves no .publish-* dirs.
	badRR := cacheUpload(t, h, "/upload", map[string]string{
		"variant_id":    "var_linux",
		"request_key":   "stream-bad-1",
		"source_sha256": receiptSHA([]byte("mismatch")),
	}, payload)
	if badRR.Code != http.StatusBadRequest || errorCode(t, badRR) != "SOURCE_SHA256_MISMATCH" {
		t.Fatalf("mismatch upload: %d %s", badRR.Code, badRR.Body)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".publish-") {
			t.Fatalf("leftover temp dir %s after mismatch", e.Name())
		}
	}
}

// Verify multipart field ordering parity (fields before app_file vs app_file
// before trailing fields) across all fields on both /upload and /smart-upload,
// and verify early client disconnects/aborts leak zero temp files.
func TestLANPublishCacheFieldOrderParityAndEarlyDisconnectCleanup(t *testing.T) {
	gin.SetMode(gin.TestMode)

	payload := bytes.Repeat([]byte("multipart-order-parity-"), 4096)
	sha := receiptSHA(payload)
	edSig := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 64))

	orderedFields := [][2]string{
		{"variant_id", "var_linux"},
		{"version", "3.4.5"},
		{"build", "99"},
		{"channel", "canary"},
		{"min_os", "linux-6.1"},
		{"changelog", "release notes line 1\nline 2"},
		{"update_icon", "true"},
		{"sparkle_ed_signature", edSig},
		{"request_key", "parity-key"},
		{"source_sha256", sha},
	}

	buildBody := func(fileFirst bool, reqKey string) (*bytes.Buffer, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		writeFields := func() {
			for _, kv := range orderedFields {
				val := kv[1]
				if kv[0] == "request_key" {
					val = reqKey
				}
				if err := mw.WriteField(kv[0], val); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeFile := func() {
			fw, err := mw.CreateFormFile("app_file", "pkg.tar.gz")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fw.Write(payload); err != nil {
				t.Fatal(err)
			}
		}
		if fileFirst {
			writeFile()
			writeFields()
		} else {
			writeFields()
			writeFile()
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		return &buf, mw.FormDataContentType()
	}

	for _, endpoint := range []string{"/upload", "/smart-upload"} {
		t.Run("parity_"+strings.TrimPrefix(endpoint, "/"), func(t *testing.T) {
			f := &fakeLANOrigin{receipts: true}
			f.reset()
			origin := f.start(t)
			dir := t.TempDir()
			h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 4), http.NotFoundHandler())

			runOne := func(fileFirst bool, key string) (map[string]any, map[string]any) {
				f.reset()
				body, ct := buildBody(fileFirst, key)
				req := httptest.NewRequest(http.MethodPost, endpoint, body)
				req.Header.Set("Content-Type", ct)
				req.Header.Set("X-Auth-Token", "token")
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if rr.Code != http.StatusCreated {
					t.Fatalf("endpoint=%s fileFirst=%v: %d %s", endpoint, fileFirst, rr.Code, rr.Body)
				}
				f.mu.Lock()
				prepCopy := map[string]any{}
				for k, v := range f.bodies["/admin/api/lan-publish/prepare"] {
					prepCopy[k] = v
				}
				commitCopy := map[string]any{}
				for k, v := range f.bodies["/admin/api/lan-publish/commit"] {
					commitCopy[k] = v
				}
				f.mu.Unlock()
				return prepCopy, commitCopy
			}

			prepBefore, commitBefore := runOne(false, "order-key-same")
			prepAfter, commitAfter := runOne(true, "order-key-same")

			// Normalize timing fields and smart timestamped filename before comparing.
			for _, m := range []map[string]any{commitBefore, commitAfter} {
				delete(m, "duration_ms")
				delete(m, "transfer_ms")
				if endpoint == "/smart-upload" {
					if fn, _ := m["file_name"].(string); !strings.HasPrefix(fn, "pkg") || !strings.HasSuffix(fn, "_3.4.5.tar.gz") {
						t.Fatalf("unexpected smart file_name: %q", fn)
					}
					delete(m, "file_name")
				}
			}

			b1, _ := json.Marshal(prepBefore)
			b2, _ := json.Marshal(prepAfter)
			if !bytes.Equal(b1, b2) {
				t.Fatalf("prepare mismatch between field orders:\nfields-first: %s\nfile-first:   %s", b1, b2)
			}
			c1, _ := json.Marshal(commitBefore)
			c2, _ := json.Marshal(commitAfter)
			if !bytes.Equal(c1, c2) {
				t.Fatalf("commit mismatch between field orders:\nfields-first: %s\nfile-first:   %s", c1, c2)
			}
			gotSmart, _ := commitAfter["smart"].(bool)
			// Explicitly confirm key fields were not silently dropped.
			if commitAfter["version"] != "3.4.5" || commitAfter["build"] != float64(99) ||
				commitAfter["channel"] != "canary" || commitAfter["min_os"] != "linux-6.1" ||
				commitAfter["changelog"] != "release notes line 1\nline 2" ||
				commitAfter["update_icon"] != true ||
				commitAfter["sparkle_ed_signature"] != edSig ||
				gotSmart != (endpoint == "/smart-upload") {
				t.Fatalf("missing or corrupted fields in file-first commit: %s", c2)
			}
		})
	}

	t.Run("early_client_disconnect_leaks_no_temp_files", func(t *testing.T) {
		f := &fakeLANOrigin{receipts: true}
		f.reset()
		origin := f.start(t)
		dir := t.TempDir()
		emptyTmp := t.TempDir()
		t.Setenv("TMPDIR", emptyTmp)
		h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 2), http.NotFoundHandler())

		fullBody, ct := buildBody(true, "abort-key")
		raw := fullBody.Bytes()

		// Case A: client disconnects midway through streaming app_file bytes.
		midFileCut := len(payload) / 2
		errReader := io.MultiReader(bytes.NewReader(raw[:midFileCut]), &failingReader{err: errors.New("connection reset by peer")})
		reqA := httptest.NewRequest(http.MethodPost, "/upload", errReader)
		reqA.Header.Set("Content-Type", ct)
		reqA.Header.Set("X-Auth-Token", "token")
		rrA := httptest.NewRecorder()
		h.ServeHTTP(rrA, reqA)
		if rrA.Code == http.StatusCreated || rrA.Code == http.StatusOK {
			t.Fatalf("mid-file abort unexpectedly succeeded: %d %s", rrA.Code, rrA.Body)
		}

		// Case B: app_file completes, then client disconnects while sending trailing form fields.
		trailingCut := len(raw) - 40
		reqB := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(raw[:trailingCut]))
		reqB.Header.Set("Content-Type", ct)
		reqB.Header.Set("X-Auth-Token", "token")
		rrB := httptest.NewRecorder()
		h.ServeHTTP(rrB, reqB)
		if rrB.Code != http.StatusBadRequest {
			t.Fatalf("truncated trailing fields: got %d %s, want 400", rrB.Code, rrB.Body)
		}

		if f.called("/admin/api/lan-publish/prepare") || f.called("/admin/api/lan-publish/commit") {
			t.Fatal("aborted upload should not have called origin prepare/commit")
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("cache dir leaked files after aborted uploads: entries=%v err=%v", entries, err)
		}
		if tmpEntries, err := os.ReadDir(emptyTmp); err != nil || len(tmpEntries) != 0 {
			t.Fatalf("TMPDIR should remain empty after aborted uploads: entries=%v err=%v", tmpEntries, err)
		}
	})
}

type failingReader struct {
	err error
}

func (f *failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

func TestLANPublishCacheUploadConfigCachingAndExpiry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origNow := lanPublishNow
	origTTL := lanPublishUploadConfigTTL
	cur := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	lanPublishNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	lanPublishUploadConfigTTL = 5 * time.Minute
	t.Cleanup(func() {
		lanPublishNow = origNow
		lanPublishUploadConfigTTL = origTTL
	})

	f := &fakeLANOrigin{receipts: true}
	f.reset()
	origin := f.start(t)
	h := LANPublishHandler(t.TempDir(), origin.URL, []byte("key"), make(chan struct{}, 4), http.NotFoundHandler())

	sha := receiptSHA(receiptPackage)
	fields := func(key string) map[string]string {
		return map[string]string{"variant_id": "var_linux", "request_key": key, "source_sha256": sha}
	}
	countConfigCalls := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := 0
		for _, p := range f.paths {
			if p == "/admin/api/upload-config" {
				n++
			}
		}
		return n
	}

	// First keyed upload fetches /admin/api/upload-config once.
	if rr := cacheUpload(t, h, "/upload", fields("k1"), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload 1: %d %s", rr.Code, rr.Body)
	}
	if n := countConfigCalls(); n != 1 {
		t.Fatalf("config calls after upload 1 = %d, want 1", n)
	}

	// Subsequent keyed uploads within 5 minutes use the cached flag (0 origin calls).
	mu.Lock()
	cur = cur.Add(4 * time.Minute)
	mu.Unlock()
	if rr := cacheUpload(t, h, "/upload", fields("k2"), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload 2: %d %s", rr.Code, rr.Body)
	}
	if n := countConfigCalls(); n != 1 {
		t.Fatalf("config calls after cached upload 2 = %d, want 1", n)
	}

	// After 5-minute TTL expires, the cache refreshes and picks up updated config.
	f.mu.Lock()
	f.receipts = false
	f.mu.Unlock()
	mu.Lock()
	cur = cur.Add(2 * time.Minute)
	mu.Unlock()
	badFields := map[string]string{"variant_id": "var_linux", "request_key": "k3", "source_sha256": receiptSHA([]byte("other"))}
	if rr := cacheUpload(t, h, "/upload", badFields, receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload 3 after TTL expiry: %d %s", rr.Code, rr.Body)
	}
	if n := countConfigCalls(); n != 2 {
		t.Fatalf("config calls after TTL expiry = %d, want 2", n)
	}
}

func TestAfterBenchmarksLANPublish(t *testing.T) {
	if os.Getenv("RUN_10WH_BENCH") != "1" {
		t.Skip("set RUN_10WH_BENCH=1 to run")
	}
	gin.SetMode(gin.TestMode)

	const size = 100 << 20 // 100MB
	payload := make([]byte, size)
	_, _ = rand.Read(payload)
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])

	emptyTmp := t.TempDir()
	t.Setenv("TMPDIR", emptyTmp)

	product := store.Product{ID: "prd_linux", Slug: "linux"}
	variant := store.Variant{ID: "var_linux", ProductID: product.ID, Platform: "linux"}
	var uploadConfigCalls atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/api/upload-config":
			uploadConfigCalls.Add(1)
			_, _ = io.WriteString(w, `{"ok":true,"data":{"storage_type":"s3","upload_receipts":true}}`)
		case "/admin/api/lan-publish/prepare":
			_ = json.NewEncoder(w).Encode(gin.H{"ok": true, "data": lanPublishPrepared{Target: uploadTarget{Product: product, Variant: variant}}})
		case "/admin/api/lan-publish/commit":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ok":true,"data":{"release":{"id":"rel_bench","lan_only":true}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	dir := t.TempDir()
	cacheSrv := httptest.NewServer(LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 4), http.NotFoundHandler()))
	defer cacheSrv.Close()

	sendUpload := func(reqKey string) time.Duration {
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			_ = mw.WriteField("variant_id", "var_linux")
			_ = mw.WriteField("version", "1.0.0")
			_ = mw.WriteField("request_key", reqKey)
			_ = mw.WriteField("source_sha256", sha)
			fw, err := mw.CreateFormFile("app_file", "big.tar.gz")
			if err == nil {
				_, _ = io.Copy(fw, bytes.NewReader(payload))
			}
			_ = mw.Close()
			_ = pw.Close()
		}()
		req, _ := http.NewRequest(http.MethodPost, cacheSrv.URL+"/upload", pr)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-Auth-Token", "token")
		t0 := time.Now()
		resp, err := http.DefaultClient.Do(req)
		dur := time.Since(t0)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload failed: %d %s", resp.StatusCode, body)
		}
		return dur
	}

	d1 := sendUpload("req-1")
	c1 := uploadConfigCalls.Load()
	d2 := sendUpload("req-2")
	c2 := uploadConfigCalls.Load() - c1
	tmpEntries, _ := os.ReadDir(emptyTmp)
	t.Logf("BENCH LANPublish_100MB: run1=%v (upload_config_calls=%d) run2=%v (upload_config_calls=%d) tmp_files=%d", d1, c1, d2, c2, len(tmpEntries))
}
