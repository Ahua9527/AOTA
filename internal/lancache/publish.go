package lancache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Ahua9527/AOTA/internal/client"
)

// Pending is a release published through this cache that is not in S3 yet.
// Its record stays until the upload succeeds or the server drops the release.
type Pending struct {
	ReleaseID string `json:"release_id"`
	SHA256    string `json:"sha256"`
}

func pendingPath(dir, releaseID string) (string, error) {
	if !strings.HasPrefix(releaseID, "rel_") || filepath.Base(releaseID) != releaseID {
		return "", fmt.Errorf("invalid release ID %q", releaseID)
	}
	return filepath.Join(dir, ".pending", releaseID+".json"), nil
}

// pendingDirMu serializes only fast local .pending directory operations so
// concurrent AddPending, RemovePending, and ListPending calls never race on
// metadata files. It is never held across network I/O.
var pendingDirMu sync.Mutex

func AddPending(dir string, p Pending) error {
	path, err := pendingPath(dir, p.ReleaseID)
	if err != nil {
		return err
	}
	pendingDirMu.Lock()
	defer pendingDirMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(p)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func RemovePending(dir, releaseID string) error {
	path, err := pendingPath(dir, releaseID)
	if err != nil {
		return err
	}
	pendingDirMu.Lock()
	defer pendingDirMu.Unlock()
	return os.Remove(path)
}

func ListPending(dir string) ([]Pending, error) {
	pendingDirMu.Lock()
	defer pendingDirMu.Unlock()
	paths, err := filepath.Glob(filepath.Join(dir, ".pending", "rel_*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]Pending, 0, len(paths))
	for _, path := range paths {
		p, err := readPending(path)
		if err != nil {
			log.Printf("[lan-cache] skip unreadable upload record %s", filepath.Base(path))
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func hasPendingFile(dir, releaseID string) bool {
	path, err := pendingPath(dir, releaseID)
	if err != nil {
		return false
	}
	pendingDirMu.Lock()
	_, err = os.Stat(path)
	pendingDirMu.Unlock()
	return err == nil
}

func readPendingByID(dir, releaseID string) (Pending, error) {
	path, err := pendingPath(dir, releaseID)
	if err != nil {
		return Pending{}, err
	}
	pendingDirMu.Lock()
	defer pendingDirMu.Unlock()
	return readPending(path)
}

func readPending(path string) (Pending, error) {
	var p Pending
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err == nil && !ValidDigest(p.SHA256) {
		err = errors.New("invalid digest")
	}
	return p, err
}

// OriginError is an error response from the AOTA server.
type OriginError struct {
	Status int
	Body   []byte
}

func (e *OriginError) Error() string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &env) == nil && env.Error.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, env.Error.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// PostJSON calls a cache endpoint of the AOTA server and decodes the data of
// a successful response into out. token, when set, is the uploader's own
// AOTA token. Errors from the server are *OriginError.
func PostJSON(ctx context.Context, hc *http.Client, origin string, key []byte, token, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return doJSON(hc, req, key, token, out)
}

// GetJSON is PostJSON for a GET request.
func GetJSON(ctx context.Context, hc *http.Client, origin string, key []byte, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil)
	if err != nil {
		return err
	}
	return doJSON(hc, req, key, token, out)
}

func doJSON(hc *http.Client, req *http.Request, key []byte, token string, out any) error {
	req.Header.Set("Authorization", "Bearer "+FeedToken(key))
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &OriginError{Status: resp.StatusCode, Body: raw}
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, out)
}

// maxReleaseTouchEntries caps mid-scan touch tracking so even an extreme burst
// during a single queueLANOnly call stays strictly memory-bounded.
var maxReleaseTouchEntries = 4096

type releaseLockEntry struct {
	mu      sync.Mutex
	waiters int
}

type releaseLockTable struct {
	mu          sync.Mutex
	clock       uint64
	minTouch    uint64
	activeScans int
	active      map[string]*releaseLockEntry
	lastTouch   map[string]uint64
}

func (t *releaseLockTable) initLocked() {
	if t.active == nil {
		t.active = make(map[string]*releaseLockEntry)
		t.lastTouch = make(map[string]uint64)
	}
}

func (t *releaseLockTable) recordTouchLocked(id string, seq uint64) {
	// Historical touch tracking is only needed while at least one queueLANOnly
	// scan is in flight; when idle, keep lastTouch completely empty.
	if t.activeScans == 0 {
		return
	}
	limit := max(maxReleaseTouchEntries, 4)
	if _, exists := t.lastTouch[id]; !exists && len(t.lastTouch) >= limit {
		keep := uint64(limit / 4)
		var cutoff uint64
		if seq > keep {
			cutoff = seq - keep
		}
		for k, v := range t.lastTouch {
			if v <= cutoff {
				delete(t.lastTouch, k)
			}
		}
		if cutoff > t.minTouch {
			t.minTouch = cutoff
		}
	}
	t.lastTouch[id] = seq
}

func (t *releaseLockTable) lock(id string) {
	t.mu.Lock()
	t.initLocked()
	e := t.active[id]
	if e == nil {
		e = &releaseLockEntry{}
		t.active[id] = e
	}
	e.waiters++
	t.mu.Unlock()

	e.mu.Lock()

	t.mu.Lock()
	t.clock++
	t.recordTouchLocked(id, t.clock)
	t.mu.Unlock()
}

func (t *releaseLockTable) unlock(id string) {
	t.mu.Lock()
	e := t.active[id]
	if e == nil {
		t.mu.Unlock()
		panic("lancache: unlock of unlocked release " + id)
	}
	t.clock++
	t.recordTouchLocked(id, t.clock)
	e.waiters--
	if e.waiters == 0 {
		delete(t.active, id)
	}
	t.mu.Unlock()

	e.mu.Unlock()
}

func (t *releaseLockTable) beginScan() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.initLocked()
	t.activeScans++
	return t.clock
}

func (t *releaseLockTable) endScan() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.activeScans--
	if t.activeScans == 0 {
		clear(t.lastTouch)
		t.minTouch = 0
	}
}

func (t *releaseLockTable) sizes() (activeLen, touchLen int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active), len(t.lastTouch)
}

// tryLockIfUnchanged locks id only if it is not currently held and has not
// been locked or unlocked since the given clock snapshot.
func (t *releaseLockTable) tryLockIfUnchanged(id string, since uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.initLocked()
	if _, busy := t.active[id]; busy {
		return false
	}
	if since < t.minTouch || t.lastTouch[id] > since {
		return false
	}
	e := &releaseLockEntry{waiters: 1}
	e.mu.Lock()
	t.active[id] = e
	t.clock++
	t.recordTouchLocked(id, t.clock)
	return true
}

var releaseLocks releaseLockTable

// LockRelease acquires the per-release lock for releaseID so S3 uploads,
// LAN-only re-sign transitions, and lost-record requeueing for that release do
// not overlap, without blocking operations on any other release.
func LockRelease(releaseID string) { releaseLocks.lock(releaseID) }

// UnlockRelease releases the per-release lock for releaseID.
func UnlockRelease(releaseID string) { releaseLocks.unlock(releaseID) }

// NewUploadHTTPClient returns an HTTP client tuned for parallel S3 multipart
// part uploads, using HTTP/1.1 multi-connection keep-alive pooling to avoid
// TLS handshake churn and HTTP/2 single-connection head-of-line blocking.
func NewUploadHTTPClient(maxIdlePerHost int) *http.Client {
	if maxIdlePerHost < 8 {
		maxIdlePerHost = 8
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	tr.MaxIdleConns = max(maxIdlePerHost*2, 32)
	tr.MaxIdleConnsPerHost = maxIdlePerHost
	tr.ResponseHeaderTimeout = 60 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: tr}
}

// uploadWorkers bounds how many pending releases upload to S3 concurrently.
var uploadWorkers = 4

// RunUploads uploads pending releases to S3 with bounded concurrency, on wake
// and every minute, until each succeeds or the server no longer needs it.
func RunUploads(ctx context.Context, dir, origin string, key []byte, wake <-chan struct{}) {
	originTransport := http.DefaultTransport.(*http.Transport).Clone()
	originTransport.MaxIdleConns = 16
	originTransport.MaxIdleConnsPerHost = 8
	originTransport.IdleConnTimeout = 90 * time.Second
	hc := &http.Client{Timeout: 2 * time.Minute, Transport: originTransport}
	parts := &client.Client{UploadHTTP: NewUploadHTTPClient(24)}
	for {
		pending, err := ListPending(dir)
		if err != nil {
			log.Printf("[lan-cache] list uploads: %v", err)
		}
		if len(pending) > 0 {
			runUploadBatch(ctx, hc, parts, dir, origin, key, pending)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(time.Minute):
		}
	}
}

func runUploadBatch(ctx context.Context, hc *http.Client, parts *client.Client, dir, origin string, key []byte, pending []Pending) {
	// Upload smaller packages first so mobile/desktop releases become publicly
	// downloadable quickly instead of waiting behind much larger artifacts.
	if len(pending) > 1 {
		sizes := make(map[string]int64, len(pending))
		for _, p := range pending {
			if st, err := os.Stat(filepath.Join(dir, p.SHA256)); err == nil {
				sizes[p.ReleaseID] = st.Size()
			}
		}
		sort.SliceStable(pending, func(i, j int) bool {
			return sizes[pending[i].ReleaseID] < sizes[pending[j].ReleaseID]
		})
	}
	workers := max(uploadWorkers, 1)
	if workers > len(pending) {
		workers = len(pending)
	}
	jobs := make(chan Pending, len(pending))
	for _, p := range pending {
		jobs <- p
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				if ctx.Err() != nil {
					return
				}
				LockRelease(p.ReleaseID)
				err := uploadPending(ctx, hc, parts, dir, origin, key, p)
				UnlockRelease(p.ReleaseID)
				if err != nil {
					log.Printf("[lan-cache] upload %s to S3: %v", p.ReleaseID, err)
				}
			}
		}()
	}
	wg.Wait()
}

func uploadPending(ctx context.Context, hc *http.Client, parts *client.Client, dir, origin string, key []byte, p Pending) error {
	// Read the record again: re-signing may have replaced the file since it was listed.
	p, err := readPendingByID(dir, p.ReleaseID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var start struct {
		Key      string `json:"key"`
		UploadID string `json:"upload_id"`
		PartSize int64  `json:"part_size"`
		Parts    []struct {
			URL string `json:"url"`
		} `json:"parts"`
	}
	// The server takes the upload only while sha256 is the release's file,
	// so a record left with a file the release no longer has cannot make it
	// public. It answers 410 then, and the sync queues the current file.
	err = PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/uploads/start", map[string]string{"release_id": p.ReleaseID, "sha256": p.SHA256}, &start)
	if gone(err) {
		log.Printf("[lan-cache] %s no longer waits for file %s: %v", p.ReleaseID, p.SHA256, err)
		return RemovePending(dir, p.ReleaseID)
	}
	if err != nil {
		return err
	}
	ref := map[string]any{"release_id": p.ReleaseID, "sha256": p.SHA256, "key": start.Key, "upload_id": start.UploadID}
	f, err := os.Open(filepath.Join(dir, p.SHA256))
	var etags []string
	if err == nil {
		var st os.FileInfo
		if st, err = f.Stat(); err == nil {
			etags, err = parts.UploadParts(ctx, f, st.Size(), start.PartSize, len(start.Parts), func(i int) string { return start.Parts[i].URL }, nil)
		}
		f.Close()
	}
	if err != nil {
		abortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		abortErr := PostJSON(abortCtx, hc, origin, key, "", "/internal/lan-cache/uploads/abort", ref, nil)
		cancel()
		if abortErr != nil {
			log.Printf("[lan-cache] abort upload of %s: %v", p.ReleaseID, abortErr)
		}
		return err
	}
	ref["etags"] = etags
	err = PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/uploads/complete", ref, nil)
	if err != nil && !gone(err) {
		return err
	}
	if err == nil {
		log.Printf("[lan-cache] %s is in S3", p.ReleaseID)
	}
	return RemovePending(dir, p.ReleaseID)
}

func gone(err error) bool {
	var origin *OriginError
	return errors.As(err, &origin) && origin.Status == http.StatusGone
}

// LANOnlyPath lists the server's LAN-only releases, LANOnlyPageSize at a time
// in ID order: GET LANOnlyPath?after=<last release ID of the previous page>.
const LANOnlyPath = "/internal/lan-cache/lan-only"

const LANOnlyPageSize = 500

// LANOnly is a release published through the cache and not in S3 yet, with
// the digest and size of its current signed file.
type LANOnly struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// errNoLANOnlyList means the server is older than LANOnlyPath.
var errNoLANOnlyList = errors.New("the server cannot list LAN-only releases")

// RequeueState describes whether the origin server is known to support
// listing LAN-only releases so this cache can automatically requeue lost
// upload records.
type RequeueState int32

const (
	// RequeueUnknown means the cache has not yet received a definitive answer
	// from LANOnlyPath (for example, during cold start or after transient errors).
	RequeueUnknown RequeueState = iota
	// RequeueUnsupported means the server answered 404 to LANOnlyPath.
	RequeueUnsupported
	// RequeueSupported means the server answered LANOnlyPath successfully.
	RequeueSupported
)

var requeueState atomic.Int32

// RequeueStatus reports whether the server is known to support listing
// LAN-only releases, known not to support it (404), or not yet confirmed.
func RequeueStatus() RequeueState { return RequeueState(requeueState.Load()) }

// queueLANOnly gives an upload record back to each LAN-only release that has
// none, when this cache holds its file with the digest the server has now: the
// server recorded the release but its reply to the cache was lost. It returns
// the digests of all LAN-only releases, whose files must stay.
func queueLANOnly(ctx context.Context, hc *http.Client, dir, origin string, key []byte) (map[string]bool, error) {
	// Record the per-release lock clock before listing: any release touched by
	// an upload or re-sign while we fetch the list is skipped for requeueing on
	// this cycle so stale server snapshots cannot overwrite or revive records,
	// while untouched releases can still be queued without waiting.
	startClock := releaseLocks.beginScan()
	defer releaseLocks.endScan()
	var all []LANOnly
	for after := ""; ; {
		var page struct {
			Releases []LANOnly `json:"releases"`
		}
		pageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := GetJSON(pageCtx, hc, origin, key, "", LANOnlyPath+"?after="+url.QueryEscape(after), &page)
		cancel()
		var originErr *OriginError
		if errors.As(err, &originErr) && originErr.Status == http.StatusNotFound {
			requeueState.Store(int32(RequeueUnsupported))
			return nil, errNoLANOnlyList
		}
		if err != nil {
			return nil, err
		}
		all = append(all, page.Releases...)
		if len(page.Releases) < LANOnlyPageSize {
			break
		}
		after = page.Releases[len(page.Releases)-1].ID
	}
	requeueState.Store(int32(RequeueSupported))
	pending, err := ListPending(dir)
	if err != nil {
		return nil, err
	}
	queued := make(map[string]bool, len(pending))
	for _, p := range pending {
		queued[p.ReleaseID] = true
	}
	keep := make(map[string]bool, len(all))
	for _, r := range all {
		if !ValidDigest(r.SHA256) {
			continue
		}
		keep[r.SHA256] = true
		if queued[r.ID] {
			continue
		}
		if !releaseLocks.tryLockIfUnchanged(r.ID, startClock) {
			continue
		}
		if !hasPendingFile(dir, r.ID) && holdsFile(dir, r) {
			if err := AddPending(dir, Pending{ReleaseID: r.ID, SHA256: r.SHA256}); err != nil {
				log.Printf("[lan-cache] queue %s for S3: %v", r.ID, err)
			} else {
				log.Printf("[lan-cache] queued %s for S3 again", r.ID)
			}
		}
		releaseLocks.unlock(r.ID)
	}
	return keep, nil
}

// maxFileHashCacheEntries caps the in-memory holdsFile SHA-256 verification
// cache so long-running nodes handling 100k+ releases stay strictly bounded.
var maxFileHashCacheEntries = 4096

type cachedFileHash struct {
	size    int64
	modTime int64
	sha256  string
}

var fileHashCache = struct {
	mu      sync.RWMutex
	entries map[string]cachedFileHash
}{entries: make(map[string]cachedFileHash)}

// holdsFileBytesHashed counts bytes actually read from disk by holdsFile (used
// by tests and benchmarks to verify zero repeated disk reads on unchanged files).
var holdsFileBytesHashed atomic.Int64

func forgetFileHash(path string) {
	fileHashCache.mu.RLock()
	_, exists := fileHashCache.entries[path]
	fileHashCache.mu.RUnlock()
	if !exists {
		return
	}
	fileHashCache.mu.Lock()
	delete(fileHashCache.entries, path)
	fileHashCache.mu.Unlock()
}

func fileHashCacheLen() int {
	fileHashCache.mu.RLock()
	defer fileHashCache.mu.RUnlock()
	return len(fileHashCache.entries)
}

func hasCachedFileHash(path string) bool {
	fileHashCache.mu.RLock()
	defer fileHashCache.mu.RUnlock()
	_, ok := fileHashCache.entries[path]
	return ok
}

func lookupFileHash(path string, size, modTime int64) (string, bool) {
	fileHashCache.mu.RLock()
	entry, ok := fileHashCache.entries[path]
	fileHashCache.mu.RUnlock()
	if ok && entry.size == size && entry.modTime == modTime {
		return entry.sha256, true
	}
	return "", false
}

func storeFileHash(path string, size, modTime int64, sum string) {
	limit := max(maxFileHashCacheEntries, 1)
	fileHashCache.mu.Lock()
	defer fileHashCache.mu.Unlock()
	if _, exists := fileHashCache.entries[path]; !exists && len(fileHashCache.entries) >= limit {
		// Evict down to half capacity to keep the cache strictly bounded while
		// avoiding cold-cliff thrashing on active files.
		target := limit / 2
		for k := range fileHashCache.entries {
			delete(fileHashCache.entries, k)
			if len(fileHashCache.entries) <= target {
				break
			}
		}
	}
	fileHashCache.entries[path] = cachedFileHash{size: size, modTime: modTime, sha256: sum}
}

// holdsFile reports whether the cache has r's file with r's size and digest.
// Results are cached in memory keyed by (path, size, modTimeUnixNano) so
// unchanged mismatching files are not re-read from disk on every sync cycle.
func holdsFile(dir string, r LANOnly) bool {
	path := filepath.Join(dir, r.SHA256)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
		forgetFileHash(path)
		return false
	}
	if cached, ok := lookupFileHash(path, info.Size(), info.ModTime().UnixNano()); ok {
		return cached == r.SHA256
	}
	f, err := os.Open(path)
	if err != nil {
		forgetFileHash(path)
		return false
	}
	defer f.Close()
	openInfo, err := f.Stat()
	if err != nil || !openInfo.Mode().IsRegular() || openInfo.Size() != r.Size {
		forgetFileHash(path)
		return false
	}
	hash := sha256.New()
	buf := make([]byte, 128<<10)
	n, err := io.CopyBuffer(hash, f, buf)
	if err != nil {
		forgetFileHash(path)
		return false
	}
	holdsFileBytesHashed.Add(n)
	sum := hex.EncodeToString(hash.Sum(nil))
	if afterInfo, err := f.Stat(); err == nil && afterInfo.Size() == openInfo.Size() && afterInfo.ModTime().Equal(openInfo.ModTime()) {
		storeFileHash(path, openInfo.Size(), openInfo.ModTime().UnixNano(), sum)
	} else {
		forgetFileHash(path)
	}
	if sum != r.SHA256 {
		log.Printf("[lan-cache] file of %s does not match its SHA-256; not queued for S3", r.ID)
		return false
	}
	return true
}
