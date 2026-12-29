package handlers

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/lancache"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

// multipartS3 is enough of S3 for a cache upload and a server re-signing:
// completing an upload stores parts under its key, and onComplete runs first.
type multipartS3 struct {
	mu         sync.Mutex
	objects    map[string][]byte
	gets       []string
	parts      []byte
	onComplete func()
}

func newMultipartS3(t *testing.T) *multipartS3 {
	t.Helper()
	f := &multipartS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			f.mu.Lock()
			hook := f.onComplete
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			f.mu.Lock()
			f.objects[key] = f.parts
			f.mu.Unlock()
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>`+key+`</Key><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		b, ok := f.objects[key]
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			if r.Method == http.MethodGet {
				f.gets = append(f.gets, key)
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.objects, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	orig := privateS3Client
	privateS3Client = func(store.SystemSettings) (*s3client.Client, error) {
		return s3client.NewClient(srv.URL, "bucket", "ak", "sk"), nil
	}
	t.Cleanup(func() { privateS3Client = orig })
	return f
}

func (f *multipartS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[key]
	return b, ok
}

// A LAN-only build re-signed on the cache while the cache uploads its old
// file: whichever is recorded first wins, and the record matches S3.
func TestLANResignRacesWithPublish(t *testing.T) {
	gin.SetMode(gin.TestMode)
	old, resigned := []byte("signed for old devices"), []byte("signed for the new devices too")
	setup := func(t *testing.T) (*gorm.DB, *multipartS3, store.Release, func() *httptest.ResponseRecorder, func() *httptest.ResponseRecorder) {
		db := openHandlerTestDB(t)
		cfg := config.Default()
		cfg.Server.PrivateS3 = true
		v := seedVariant(t, db, "ios", "com.example.ios")
		s3 := newMultipartS3(t)
		s3.parts = old
		rel := store.Release{ID: "rel_lan", VariantID: v.ID, Version: "1.0", SHA256: receiptSHA(old), SizeBytes: int64(len(old)), LANOnly: true, StoragePath: "s3://uploads/rel_lan/app.ipa"}
		if err := db.Create(&rel).Error; err != nil {
			t.Fatal(err)
		}
		// The cache has claimed the re-signing job.
		lanResign.Lock()
		lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: time.Now(), claimed: time.Now()}
		lanResign.Unlock()
		t.Cleanup(func() {
			lanResign.Lock()
			delete(lanResign.jobs, rel.ID)
			lanResign.Unlock()
		})
		finish := func() *httptest.ResponseRecorder {
			return postReceiptJSON(t, LANResignFinish(db, cfg), gin.H{"release_id": rel.ID, "sha256": receiptSHA(resigned), "size": len(resigned)})
		}
		complete := func() *httptest.ResponseRecorder {
			return postReceiptJSON(t, LANCacheUploadComplete(db), gin.H{"release_id": rel.ID, "sha256": receiptSHA(old), "key": "k", "upload_id": "u", "etags": []string{`"e"`}})
		}
		return db, s3, rel, finish, complete
	}

	t.Run("re-signing recorded first", func(t *testing.T) {
		db, s3, rel, finish, complete := setup(t)
		var fin *httptest.ResponseRecorder
		// The re-signing is recorded after the upload was checked, before it is made public.
		s3.onComplete = func() { fin = finish() }
		rr := complete()
		if fin == nil || fin.Code != http.StatusOK {
			t.Fatalf("finish: %v", fin)
		}
		if rr.Code != http.StatusGone || errorCode(t, rr) != "FILE_CHANGED" {
			t.Fatalf("complete: %d %s", rr.Code, rr.Body)
		}
		var got store.Release
		db.First(&got, "id = ?", rel.ID)
		if !got.LANOnly || got.SHA256 != receiptSHA(resigned) {
			t.Fatalf("release = lan_only %v sha %s, want LAN-only with the re-signed file", got.LANOnly, got.SHA256)
		}
		if _, ok := s3.object("uploads/rel_lan/app.ipa"); ok {
			t.Fatal("the old file was left in S3")
		}
	})

	t.Run("publish recorded first", func(t *testing.T) {
		db, s3, rel, finish, complete := setup(t)
		// Hold the re-signing at its write, after it has seen the build LAN-only.
		dc := cacheFor(db)
		dc.writeMu.Lock()
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- finish() }()
		time.Sleep(200 * time.Millisecond)
		rr := complete()
		dc.writeMu.Unlock()
		fin := <-done
		if rr.Code != http.StatusOK {
			t.Fatalf("complete: %d %s", rr.Code, rr.Body)
		}
		if fin.Code != http.StatusConflict {
			t.Fatalf("finish: %d %s", fin.Code, fin.Body)
		}
		var got store.Release
		db.First(&got, "id = ?", rel.ID)
		obj, _ := s3.object("uploads/rel_lan/app.ipa")
		if got.LANOnly || got.SHA256 != receiptSHA(obj) || got.StoragePath != rel.StoragePath {
			t.Fatalf("release = lan_only %v sha %s path %s, want public with the file in S3 (%s)", got.LANOnly, got.SHA256, got.StoragePath, receiptSHA(obj))
		}
		// The server re-signs from S3 instead; this build cannot be re-signed, which is recorded.
		deadline := time.Now().Add(10 * time.Second)
		for countRows(t, db, &store.Event{}, "type = ? AND release_id = ?", "resign_failed", rel.ID) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if countRows(t, db, &store.Event{}, "type = ? AND release_id = ?", "resign_failed", rel.ID) != 1 {
			t.Fatal("the server did not take over the re-signing")
		}
		s3.mu.Lock()
		gets := s3.gets
		s3.mu.Unlock()
		if len(gets) != 1 || gets[0] != "uploads/rel_lan/app.ipa" {
			t.Fatalf("S3 downloads = %v, want the public build's file", gets)
		}
		// A server re-signing of the public build still saves.
		if err := saveResignedRelease(db, got, map[string]any{"sha256": receiptSHA(resigned)}, nil, func() error { return nil }); err != nil {
			t.Fatalf("server re-signing: %v", err)
		}
	})
}

func TestLANResignClaimBoundedBatchAndSingleP12Decrypt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	cfg.Server.SecretKey = bytes.Repeat([]byte{0x42}, 32)

	p12 := make([]byte, 12<<10)
	_, _ = rand.Read(p12)
	if _, err := saveSigningSecret(db, cfg.Server.SecretKey, teamSigningScope, "ios-distribution.p12", p12); err != nil {
		t.Fatal(err)
	}
	if _, err := saveSigningSecret(db, cfg.Server.SecretKey, teamSigningScope, "ios-distribution.password", []byte("secret-pass")); err != nil {
		t.Fatal(err)
	}

	var p12Decrypts atomic.Int64
	origOpen := claimOpenSigningSecret
	claimOpenSigningSecret = func(key []byte, s store.SigningSecret) ([]byte, error) {
		if s.Scope == teamSigningScope && s.Name == "ios-distribution.p12" {
			p12Decrypts.Add(1)
		}
		return origOpen(key, s)
	}
	t.Cleanup(func() { claimOpenSigningSecret = origOpen })

	lanResign.Lock()
	origJobs := lanResign.jobs
	lanResign.jobs = map[string]*lanResignJob{}
	lanResign.Unlock()
	t.Cleanup(func() {
		lanResign.Lock()
		lanResign.jobs = origJobs
		lanResign.Unlock()
	})

	prod := store.Product{ID: "prd_ios_batch", Slug: "ios-batch", Name: "iOS Batch", Published: true}
	if err := db.Create(&prod).Error; err != nil {
		t.Fatal(err)
	}
	const numJobs = 50
	baseTime := time.Now().Add(-2 * time.Minute)
	for i := range numJobs {
		v := store.Variant{
			ID:         fmt.Sprintf("var_batch_%02d", i),
			ProductID:  prod.ID,
			Platform:   "ios",
			Identifier: fmt.Sprintf("com.example.batch%02d", i),
			Published:  true,
		}
		if err := db.Create(&v).Error; err != nil {
			t.Fatal(err)
		}
		rel := store.Release{
			ID:          fmt.Sprintf("rel_batch_%02d", i),
			VariantID:   v.ID,
			Version:     "1.0",
			SHA256:      receiptSHA([]byte(fmt.Sprintf("ipa-%02d", i))),
			SizeBytes:   1024,
			StoragePath: fmt.Sprintf("s3://uploads/rel_batch_%02d/app.ipa", i),
		}
		if err := db.Create(&rel).Error; err != nil {
			t.Fatal(err)
		}
		lanResign.Lock()
		lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: baseTime.Add(time.Duration(i) * time.Millisecond)}
		lanResign.Unlock()
	}

	callClaim := func(query string) *httptest.ResponseRecorder {
		r := gin.New()
		r.POST("/claim", LANResignClaim(db, cfg))
		req := httptest.NewRequest(http.MethodPost, "/claim"+query, bytes.NewReader([]byte("{}")))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}

	// Default batch size is 4, FIFO order, single team .p12 decrypt.
	rr := callClaim("")
	if rr.Code != http.StatusOK {
		t.Fatalf("default claim: %d %s", rr.Code, rr.Body)
	}
	var env struct {
		Data struct {
			Jobs []lanResignClaim `json:"jobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Jobs) != lanResignDefaultClaimBatch {
		t.Fatalf("claimed %d jobs, want %d", len(env.Data.Jobs), lanResignDefaultClaimBatch)
	}
	for i, job := range env.Data.Jobs {
		wantID := fmt.Sprintf("rel_batch_%02d", i)
		if job.ReleaseID != wantID {
			t.Fatalf("job[%d] = %s, want FIFO %s", i, job.ReleaseID, wantID)
		}
		if !bytes.Equal(job.Signing.Files["distribution.p12"], p12) {
			t.Fatalf("job[%d] missing decrypted p12", i)
		}
	}
	if got := p12Decrypts.Load(); got != 1 {
		t.Fatalf("team .p12 decrypted %d times in one claim response, want 1", got)
	}

	// Only 4 jobs have active 30m clocks; remaining 46 stay unclaimed with refreshed queued time.
	lanResign.Lock()
	claimedCount := 0
	for _, j := range lanResign.jobs {
		if !j.claimed.IsZero() {
			claimedCount++
		}
	}
	unclaimedSample := lanResign.jobs["rel_batch_49"]
	lanResign.Unlock()
	if claimedCount != 4 {
		t.Fatalf("active claimed clocks = %d, want 4", claimedCount)
	}
	if time.Since(unclaimedSample.queued) > 5*time.Second {
		t.Fatalf("unclaimed job queued timestamp was not refreshed: %v", unclaimedSample.queued)
	}

	// checkLANResign must NOT trigger server-side resign on an expired unclaimed job
	// while the office cache is actively processing a claimed batch.
	lanResign.Lock()
	lanResign.jobs["rel_batch_49"].queued = time.Now().Add(-10 * time.Minute)
	lanResign.Unlock()
	checkLANResign(db, cfg, "rel_batch_49")
	lanResign.Lock()
	stillQueued := lanResign.jobs["rel_batch_49"] != nil && lanResign.jobs["rel_batch_49"].claimed.IsZero()
	lanResign.Unlock()
	if !stillQueued {
		t.Fatal("unclaimed job was prematurely evicted to server resign while cache was busy with claimed batch")
	}

	// ?limit=6 returns 6 jobs with 1 .p12 decrypt; ?limit=99 caps at lanResignMaxClaimBatch (8).
	p12Decrypts.Store(0)
	rr6 := callClaim("?limit=6")
	if rr6.Code != http.StatusOK {
		t.Fatalf("limit=6 claim: %d %s", rr6.Code, rr6.Body)
	}
	var env6 struct {
		Data struct {
			Jobs []lanResignClaim `json:"jobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr6.Body.Bytes(), &env6); err != nil {
		t.Fatal(err)
	}
	if len(env6.Data.Jobs) != 6 || p12Decrypts.Load() != 1 {
		t.Fatalf("limit=6: jobs=%d p12Decrypts=%d, want 6 and 1", len(env6.Data.Jobs), p12Decrypts.Load())
	}

	p12Decrypts.Store(0)
	rrCap := callClaim("?limit=99")
	if rrCap.Code != http.StatusOK {
		t.Fatalf("limit=99 claim: %d %s", rrCap.Code, rrCap.Body)
	}
	var envCap struct {
		Data struct {
			Jobs []lanResignClaim `json:"jobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrCap.Body.Bytes(), &envCap); err != nil {
		t.Fatal(err)
	}
	if len(envCap.Data.Jobs) != lanResignMaxClaimBatch || p12Decrypts.Load() != 1 {
		t.Fatalf("limit=99: jobs=%d p12Decrypts=%d, want %d and 1", len(envCap.Data.Jobs), p12Decrypts.Load(), lanResignMaxClaimBatch)
	}

	// Invalid limit returns 400.
	for _, bad := range []string{"?limit=0", "?limit=-1", "?limit=abc"} {
		if rrBad := callClaim(bad); rrBad.Code != http.StatusBadRequest {
			t.Fatalf("claim %s: got %d, want 400", bad, rrBad.Code)
		}
	}
}

func TestCommitResignedBuildLockDiscipline(t *testing.T) {
	t.Run("public S3 resign unlocks before UploadParts and never blocks pending", func(t *testing.T) {
		dir := t.TempDir()
		payload := bytes.Repeat([]byte("P"), 128<<10)
		sha := receiptSHA(payload)
		dst := filepath.Join(dir, sha)
		if err := os.WriteFile(dst, payload, 0o600); err != nil {
			t.Fatal(err)
		}

		uploadEntered := make(chan struct{})
		releaseUpload := make(chan struct{})
		s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-uploadEntered:
			default:
				close(uploadEntered)
			}
			<-releaseUpload
			w.Header().Set("ETag", `"e"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer s3.Close()

		var finishCalled atomic.Bool
		post := func(path string, body, out any) error {
			switch path {
			case "start":
				raw, _ := json.Marshal(gin.H{
					"lan_only":  false,
					"key":       "uploads/resigned/rel_pub/x.ipa",
					"upload_id": "up_1",
					"part_size": len(payload),
					"parts":     []gin.H{{"url": s3.URL + "/part/0"}},
				})
				return json.Unmarshal(raw, out)
			case "finish":
				finishCalled.Store(true)
				return nil
			default:
				return fmt.Errorf("unexpected path %s", path)
			}
		}
		fail := func(err error) error { return err }
		uploader := &client.Client{UploadHTTP: lancache.NewUploadHTTPClient(16)}

		done := make(chan error, 1)
		go func() {
			done <- commitResignedBuild(t.Context(), uploader, dir, "rel_pub", sha, int64(len(payload)), nil, dst, post, fail)
		}()

		<-uploadEntered
		// During S3 upload of !start.LANOnly, neither rel_pub nor any other release nor .pending may be locked!
		checkDone := make(chan struct{})
		go func() {
			lancache.LockRelease("rel_pub")
			lancache.UnlockRelease("rel_pub")
			lancache.LockRelease("rel_other")
			lancache.UnlockRelease("rel_other")
			_ = lancache.AddPending(dir, lancache.Pending{ReleaseID: "rel_other", SHA256: sha})
			_, _ = lancache.ListPending(dir)
			close(checkDone)
		}()
		select {
		case <-checkDone:
		case <-time.After(time.Second):
			close(releaseUpload)
			t.Fatal("locks or .pending were blocked during !start.LANOnly S3 upload")
		}
		close(releaseUpload)
		if err := <-done; err != nil {
			t.Fatalf("commitResignedBuild failed: %v", err)
		}
		if !finishCalled.Load() {
			t.Fatal("finish was not called")
		}
		// rel_pub itself must not have been added to .pending.
		pending, _ := lancache.ListPending(dir)
		for _, p := range pending {
			if p.ReleaseID == "rel_pub" {
				t.Fatal("public resign should not add a .pending record")
			}
		}
	})

	t.Run("LAN-only resign serializes per-release across finish and AddPending", func(t *testing.T) {
		dir := t.TempDir()
		payload := []byte("resigned lan-only ipa")
		sha := receiptSHA(payload)
		dst := filepath.Join(dir, sha)
		if err := os.WriteFile(dst, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		inFinish := make(chan struct{})
		releaseFinish := make(chan struct{})
		post := func(path string, body, out any) error {
			switch path {
			case "start":
				raw, _ := json.Marshal(gin.H{"lan_only": true})
				return json.Unmarshal(raw, out)
			case "finish":
				close(inFinish)
				<-releaseFinish
				return nil
			default:
				return fmt.Errorf("unexpected path %s", path)
			}
		}
		fail := func(err error) error { return err }

		done := make(chan error, 1)
		go func() {
			done <- commitResignedBuild(t.Context(), nil, dir, "rel_lan_only", sha, int64(len(payload)), nil, dst, post, fail)
		}()
		<-inFinish
		// Another release is NOT blocked while rel_lan_only is finishing!
		otherDone := make(chan struct{})
		go func() {
			lancache.LockRelease("rel_unrelated")
			lancache.UnlockRelease("rel_unrelated")
			close(otherDone)
		}()
		select {
		case <-otherDone:
		case <-time.After(time.Second):
			close(releaseFinish)
			t.Fatal("unrelated release blocked by LAN-only resign")
		}
		// Same release IS serialized until commitResignedBuild finishes AddPending!
		sameDone := make(chan struct{})
		go func() {
			lancache.LockRelease("rel_lan_only")
			lancache.UnlockRelease("rel_lan_only")
			close(sameDone)
		}()
		select {
		case <-sameDone:
			close(releaseFinish)
			t.Fatal("same release was not serialized during LAN-only resign")
		case <-time.After(50 * time.Millisecond):
		}
		close(releaseFinish)
		if err := <-done; err != nil {
			t.Fatalf("commitResignedBuild LAN-only failed: %v", err)
		}
		<-sameDone
		pending, err := lancache.ListPending(dir)
		if err != nil || len(pending) != 1 || pending[0].ReleaseID != "rel_lan_only" || pending[0].SHA256 != sha {
			t.Fatalf("pending = %+v err=%v, want rel_lan_only with %s", pending, err, sha)
		}
	})
}

func TestAfterBenchmarksLANResign(t *testing.T) {
	if os.Getenv("RUN_10WH_BENCH") != "1" {
		t.Skip("set RUN_10WH_BENCH=1 to run")
	}
	gin.SetMode(gin.TestMode)

	t.Run("LANResignClaim_50BackloggedJobs", func(t *testing.T) {
		db := openHandlerTestDB(t)
		cfg := config.Default()
		cfg.Server.SecretKey = bytes.Repeat([]byte{0x42}, 32)
		p12 := make([]byte, 12<<10)
		_, _ = rand.Read(p12)
		if _, err := saveSigningSecret(db, cfg.Server.SecretKey, teamSigningScope, "ios-distribution.p12", p12); err != nil {
			t.Fatal(err)
		}
		if _, err := saveSigningSecret(db, cfg.Server.SecretKey, teamSigningScope, "ios-distribution.password", []byte("secret-pass")); err != nil {
			t.Fatal(err)
		}
		var p12Decrypts atomic.Int64
		origOpen := claimOpenSigningSecret
		claimOpenSigningSecret = func(key []byte, s store.SigningSecret) ([]byte, error) {
			if s.Scope == teamSigningScope && s.Name == "ios-distribution.p12" {
				p12Decrypts.Add(1)
			}
			return origOpen(key, s)
		}
		t.Cleanup(func() { claimOpenSigningSecret = origOpen })

		lanResign.Lock()
		origJobs := lanResign.jobs
		lanResign.jobs = map[string]*lanResignJob{}
		lanResign.Unlock()
		t.Cleanup(func() {
			lanResign.Lock()
			lanResign.jobs = origJobs
			lanResign.Unlock()
		})

		prod := store.Product{ID: "prd_ios_bench", Slug: "ios-bench", Name: "iOS Bench", Published: true}
		if err := db.Create(&prod).Error; err != nil {
			t.Fatal(err)
		}
		baseTime := time.Now().Add(-time.Minute)
		var ids []string
		for i := range 50 {
			v := store.Variant{ID: fmt.Sprintf("var_ios_%02d", i), ProductID: prod.ID, Platform: "ios", Identifier: fmt.Sprintf("com.example.app%02d", i), Published: true}
			if err := db.Create(&v).Error; err != nil {
				t.Fatal(err)
			}
			rel := store.Release{ID: fmt.Sprintf("rel_backlog_%02d", i), VariantID: v.ID, Version: "1.0", SHA256: receiptSHA([]byte(fmt.Sprintf("ipa-%02d", i))), SizeBytes: 1024, StoragePath: fmt.Sprintf("s3://uploads/rel_backlog_%02d/app.ipa", i)}
			if err := db.Create(&rel).Error; err != nil {
				t.Fatal(err)
			}
			ids = append(ids, rel.ID)
			lanResign.Lock()
			lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: baseTime.Add(time.Duration(i) * time.Millisecond)}
			lanResign.Unlock()
		}

		t0 := time.Now()
		rr := postReceiptJSON(t, LANResignClaim(db, cfg), gin.H{})
		dur := time.Since(t0)
		var env struct {
			Data struct {
				Jobs []lanResignClaim `json:"jobs"`
			} `json:"data"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &env)
		lanResign.Lock()
		claimedCount := 0
		for _, id := range ids {
			if j := lanResign.jobs[id]; j != nil && !j.claimed.IsZero() {
				claimedCount++
			}
		}
		lanResign.Unlock()
		t.Logf("BENCH LANResignClaim_50Jobs: dur=%v returned_jobs=%d claimed_clocks=%d p12_decrypts=%d payload_bytes=%d",
			dur, len(env.Data.Jobs), claimedCount, p12Decrypts.Load(), rr.Body.Len())
	})

	t.Run("ResignUploadParts_TLSHandshakes", func(t *testing.T) {
		var newConns atomic.Int64
		s3 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("ETag", `"e"`)
			w.WriteHeader(http.StatusOK)
		}))
		s3.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				newConns.Add(1)
			}
		}
		s3.StartTLS()
		defer s3.Close()

		hc := lancache.NewUploadHTTPClient(16)
		hc.Transport.(*http.Transport).TLSClientConfig = s3.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		uploader := &client.Client{UploadHTTP: hc}

		fPath := filepath.Join(t.TempDir(), "signed.ipa")
		const partSize = 64 << 10
		const partCount = 12
		if err := os.WriteFile(fPath, make([]byte, partSize*partCount), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f, err := os.Open(fPath)
			if err != nil {
				t.Fatal(err)
			}
			_, err = uploader.UploadParts(t.Context(), f, partSize*partCount, partSize, partCount, func(i int) string {
				return fmt.Sprintf("%s/part/%d", s3.URL, i)
			}, nil)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("BENCH ResignUploadParts_3x12Parts: tls_conns=%d", newConns.Load())
	})
}
