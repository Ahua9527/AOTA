package main

import (
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/web"
)

// An upgraded instance whose data directory still holds only fenfa.db must
// refuse to start instead of opening a new, empty aota.db (PR #53 FAIL).
func TestDefaultDBPathRefusesLegacyOnlyDataDir(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "fenfa.db")
	if err := os.WriteFile(legacy, []byte("old data"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := defaultDBPath(dir)
	if err == nil || !strings.Contains(err.Error(), "rename fenfa.db to aota.db") || !strings.Contains(err.Error(), "AOTA_DB_PATH") {
		t.Fatalf("want refusal with migration steps, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "aota.db")); !os.IsNotExist(err) {
		t.Fatalf("aota.db must not be created: %v", err)
	}
	if b, err := os.ReadFile(legacy); err != nil || string(b) != "old data" {
		t.Fatalf("fenfa.db changed: %q, %v", b, err)
	}
}

func TestConfigureGinModeDefaultsToRelease(t *testing.T) {
	prevMode := gin.Mode()
	t.Cleanup(func() { gin.SetMode(prevMode) })

	gin.SetMode(gin.DebugMode)
	t.Setenv("GIN_MODE", "")
	configureGinMode()
	if got := gin.Mode(); got != gin.ReleaseMode {
		t.Fatalf("configureGinMode() with empty GIN_MODE = %q, want %q", got, gin.ReleaseMode)
	}

	gin.SetMode(gin.DebugMode)
	t.Setenv("GIN_MODE", gin.DebugMode)
	configureGinMode()
	if got := gin.Mode(); got != gin.DebugMode {
		t.Fatalf("configureGinMode() with explicit GIN_MODE=debug = %q, want %q", got, gin.DebugMode)
	}
}

func TestMountStaticAssetsServesCompressedImmutableAssets(t *testing.T) {
	prevMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(prevMode) })

	g := gin.New()
	mountStaticAssets(g)

	for _, tc := range []struct {
		prefix string
		fsys   fs.FS
	}{
		{"/static/front", web.Front()},
		{"/static/admin", web.Admin()},
	} {
		entries, err := fs.ReadDir(tc.fsys, "assets")
		if err != nil {
			t.Fatalf("read %s assets: %v", tc.prefix, err)
		}
		var jsName string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".js") {
				jsName = e.Name()
				break
			}
		}
		if jsName == "" {
			t.Fatalf("no js bundle found under %s/assets", tc.prefix)
		}
		raw, err := fs.ReadFile(tc.fsys, "assets/"+jsName)
		if err != nil {
			t.Fatal(err)
		}

		assetURL := tc.prefix + "/assets/" + jsName
		req := httptest.NewRequest(http.MethodGet, assetURL, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d", assetURL, w.Code)
		}
		if got := w.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("GET %s: Content-Encoding=%q, want gzip", assetURL, got)
		}
		if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("GET %s: Cache-Control=%q", assetURL, got)
		}
		if got := w.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Fatalf("GET %s: Vary=%q", assetURL, got)
		}
		etag := w.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s: missing ETag", assetURL)
		}
		if w.Body.Len() >= len(raw) {
			t.Fatalf("GET %s: gzipped len %d >= raw len %d", assetURL, w.Body.Len(), len(raw))
		}
		gr, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatalf("gunzip %s: %v", assetURL, err)
		}
		unzipped, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil || len(unzipped) != len(raw) {
			t.Fatalf("gunzip %s: err=%v len=%d want=%d", assetURL, err, len(unzipped), len(raw))
		}

		// Conditional 304
		req304 := httptest.NewRequest(http.MethodGet, assetURL, nil)
		req304.Header.Set("Accept-Encoding", "gzip")
		req304.Header.Set("If-None-Match", etag)
		w304 := httptest.NewRecorder()
		g.ServeHTTP(w304, req304)
		if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
			t.Fatalf("GET %s If-None-Match: status=%d bodyLen=%d", assetURL, w304.Code, w304.Body.Len())
		}

		// HEAD
		headReq := httptest.NewRequest(http.MethodHead, assetURL, nil)
		headReq.Header.Set("Accept-Encoding", "gzip")
		hw := httptest.NewRecorder()
		g.ServeHTTP(hw, headReq)
		if hw.Code != http.StatusOK || hw.Body.Len() != 0 || hw.Header().Get("ETag") != etag {
			t.Fatalf("HEAD %s: status=%d bodyLen=%d etag=%q", assetURL, hw.Code, hw.Body.Len(), hw.Header().Get("ETag"))
		}
	}
}
