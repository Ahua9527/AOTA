package lancache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Handler serves only verified files already committed to the cache directory.
func Handler(dir, origin string, key []byte) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/files/{digest}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Origin")
		if r.Header.Get("Origin") == origin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "X-AOTA-SHA256")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD")
				if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
					w.Header().Set("Access-Control-Allow-Private-Network", "true")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		digest := r.PathValue("digest")
		query := r.URL.Query()
		name := query.Get("name")
		if !ValidDigest(digest) || !ValidTicket(key, digest, name, query.Get("ticket"), time.Now()) {
			http.Error(w, "invalid cache download link", http.StatusForbidden)
			return
		}
		file, err := os.Open(filepath.Join(dir, digest))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-AOTA-SHA256", digest)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		http.ServeContent(w, r, name, info.ModTime(), file)
	})
	return mux
}

// syncWorkers bounds concurrent S3 file downloads during a sync cycle.
var syncWorkers = 6

// syncTimeBudget caps how long a single sync cycle spends downloading missing
// S3 releases, staying well below the 1-hour presigned URL TTL so stale URLs
// do not cascade-fail and cache eviction still runs on schedule.
var syncTimeBudget = 35 * time.Minute

func newSyncHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 16
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 90 * time.Second
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func RunSync(ctx context.Context, dir, origin string, key []byte, keep int) {
	// No overall timeout: large builds on slow links must be able to finish.
	// The feed request has its own deadline, each sync cycle enforces a
	// download time budget, and individual file downloads stop when stalled.
	client := newSyncHTTPClient()
	for {
		if err := syncFiles(ctx, client, dir, origin, key, keep); err != nil {
			log.Printf("[lan-cache] %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func syncFiles(ctx context.Context, client *http.Client, dir, origin string, key []byte, keep int) error {
	feedCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(feedCtx, http.MethodGet, origin+FeedPath+"?limit="+strconv.Itoa(keep), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+FeedToken(key))
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not fetch release list")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("release list returned HTTP %d", resp.StatusCode)
	}
	var feed struct {
		OK   bool `json:"ok"`
		Data struct {
			Files []File `json:"files"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&feed); err != nil || !feed.OK || feed.Data.Files == nil || len(feed.Data.Files) > keep {
		return errors.New("invalid release list")
	}
	files := feed.Data.Files
	wanted := make(map[string]bool, len(files))
	for _, file := range files {
		u, err := url.Parse(file.URL)
		// An empty URL is a LAN-only release: published here and not in S3 yet.
		if !ValidDigest(file.SHA256) || file.Size <= 0 || err != nil || file.URL != "" && (u.Scheme != "https" || u.Hostname() == "" || u.User != nil) {
			return errors.New("invalid file in release list")
		}
		wanted[file.SHA256] = true
	}
	// Before the downloads below, which can take long, so a release whose
	// upload record was lost is queued again at once.
	if _, err := queueLANOnly(ctx, client, dir, origin, key); err != nil && !errors.Is(err, errNoLANOnlyList) {
		log.Printf("[lan-cache] list LAN-only releases: %v", err)
	}
	missing := make([]File, 0, len(files))
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if seen[file.SHA256] {
			continue
		}
		seen[file.SHA256] = true
		dst := filepath.Join(dir, file.SHA256)
		if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() && info.Size() == file.Size {
			continue
		}
		if file.URL == "" {
			log.Printf("[lan-cache] LAN-only file %s is missing from the cache", file.SHA256)
			continue
		}
		missing = append(missing, file)
	}
	if len(missing) > 0 {
		budget := syncTimeBudget
		dlCtx := ctx
		var cancelBudget context.CancelFunc
		if budget > 0 {
			dlCtx, cancelBudget = context.WithTimeout(ctx, budget)
		} else {
			dlCtx, cancelBudget = context.WithCancel(ctx)
		}
		workers := max(syncWorkers, 1)
		if workers > len(missing) {
			workers = len(missing)
		}
		jobs := make(chan File, len(missing))
		for _, file := range missing {
			jobs <- file
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for file := range jobs {
					if dlCtx.Err() != nil {
						return
					}
					dst := filepath.Join(dir, file.SHA256)
					if err := syncFile(dlCtx, client, dir, dst, file); err != nil {
						if dlCtx.Err() != nil && ctx.Err() == nil {
							log.Printf("[lan-cache] sync %s: download time budget reached; resuming next cycle", file.SHA256)
							return
						}
						log.Printf("[lan-cache] sync %s: %v", file.SHA256, err)
					}
				}
			}()
		}
		wg.Wait()
		cancelBudget()
	}
	// The files to keep are read after the downloads, as releases may have been
	// published here meanwhile. LAN-only releases beyond the list above still
	// need their files here.
	lanOnly, err := queueLANOnly(ctx, client, dir, origin, key)
	if err != nil && !errors.Is(err, errNoLANOnlyList) {
		// Without the list, any file may still be a LAN-only release's.
		return fmt.Errorf("list LAN-only releases: %w", err)
	}
	for digest := range lanOnly {
		wanted[digest] = true
	}
	pending, err := ListPending(dir)
	if err != nil {
		return err
	}
	for _, p := range pending {
		wanted[p.SHA256] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && ValidDigest(entry.Name()) && !wanted[entry.Name()] {
			// A package published here a moment ago may not be in the list yet.
			if info, err := entry.Info(); err != nil || time.Since(info.ModTime()) < time.Hour {
				continue
			}
			fullPath := filepath.Join(dir, entry.Name())
			if err := os.Remove(fullPath); err != nil {
				return err
			}
			forgetFileHash(fullPath)
		}
	}
	return nil
}

// stallTimeout cancels a file download that receives no data for this long.
var stallTimeout = time.Minute

type stallReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (s stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(s.timeout)
	}
	return n, err
}

func syncFile(ctx context.Context, client *http.Client, dir, dst string, file File) error {
	timeout := stallTimeout
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(timeout, cancel)
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return errors.New("invalid S3 download URL")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not download from S3")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("S3 returned HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	sr := stallReader{r: resp.Body, timer: stall, timeout: timeout}
	buf := make([]byte, 128<<10)
	written, err := io.CopyBuffer(io.MultiWriter(tmp, hash), io.LimitReader(sr, file.Size), buf)
	var endErr error
	if err == nil {
		_, endErr = io.CopyN(io.Discard, sr, 1)
	}
	closeErr := tmp.Close()
	if err != nil || closeErr != nil || !errors.Is(endErr, io.EOF) || written != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return errors.New("could not verify the downloaded file size and SHA-256")
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	forgetFileHash(dst)
	return nil
}
