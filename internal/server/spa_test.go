package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/web"
)

func findEmbeddedJS(tb testing.TB, fsys fs.FS) string {
	tb.Helper()
	entries, err := fs.ReadDir(fsys, "assets")
	if err != nil {
		tb.Fatalf("read assets dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".js") {
			return "/assets/" + e.Name()
		}
	}
	tb.Fatalf("no .js bundle found in embedded assets")
	return ""
}

func TestStaticAssetsEmbeddedFrontAndAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	frontJS := findEmbeddedJS(t, web.Front())
	adminJS := findEmbeddedJS(t, web.Admin())

	g := gin.New()
	frontHandler := StaticAssets(web.Front())
	g.GET("/static/front/*filepath", frontHandler)
	g.HEAD("/static/front/*filepath", frontHandler)
	adminHandler := StaticAssets(web.Admin())
	g.GET("/static/admin/*filepath", adminHandler)
	g.HEAD("/static/admin/*filepath", adminHandler)
	g.GET("/spa-front", SPAHandler(web.Front()))
	g.GET("/spa-front-direct", func(c *gin.Context) { serveSPA(web.Front(), c) })

	for _, tc := range []struct {
		name      string
		path      string
		fsys      fs.FS
		fsPath    string
		wantCache string
	}{
		{"front_js", "/static/front" + frontJS, web.Front(), strings.TrimPrefix(frontJS, "/"), "public, max-age=31536000, immutable"},
		{"admin_js", "/static/admin" + adminJS, web.Admin(), strings.TrimPrefix(adminJS, "/"), "public, max-age=31536000, immutable"},
		{"front_index", "/static/front/index.html", web.Front(), "index.html", "no-cache"},
		{"front_spa_handler", "/spa-front", web.Front(), "index.html", "no-cache"},
		{"front_spa_direct", "/spa-front-direct", web.Front(), "index.html", "no-cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := fs.ReadFile(tc.fsys, tc.fsPath)
			if err != nil {
				t.Fatal(err)
			}

			// 1. Gzip request
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", "br, gzip, deflate")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status=%d", w.Code)
			}
			if got := w.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding=%q, want gzip", got)
			}
			if got := w.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("Cache-Control=%q, want %q", got, tc.wantCache)
			}
			if got := w.Header().Get("Vary"); got != "Accept-Encoding" {
				t.Fatalf("Vary=%q, want Accept-Encoding", got)
			}
			etag := w.Header().Get("ETag")
			if etag == "" {
				t.Fatalf("missing ETag")
			}
			gzBytes := w.Body.Bytes()
			if len(gzBytes) >= len(raw) {
				t.Fatalf("expected gzip shrinkage: gz=%d raw=%d", len(gzBytes), len(raw))
			}
			if gotCL := w.Header().Get("Content-Length"); gotCL != strconv.Itoa(len(gzBytes)) {
				t.Fatalf("Content-Length=%q, want %d", gotCL, len(gzBytes))
			}
			gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
			if err != nil {
				t.Fatal(err)
			}
			plain, err := io.ReadAll(gr)
			_ = gr.Close()
			if err != nil || !bytes.Equal(plain, raw) {
				t.Fatalf("decompressed mismatch: err=%v len=%d want=%d", err, len(plain), len(raw))
			}

			// 2. Conditional 304 (exact ETag and comma-separated ETag list)
			for _, inm := range []string{etag, `"stale-tag", ` + etag, "*"} {
				req304 := httptest.NewRequest(http.MethodGet, tc.path, nil)
				req304.Header.Set("Accept-Encoding", "gzip")
				req304.Header.Set("If-None-Match", inm)
				w304 := httptest.NewRecorder()
				g.ServeHTTP(w304, req304)
				if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
					t.Fatalf("If-None-Match=%q: got status=%d bodyLen=%d", inm, w304.Code, w304.Body.Len())
				}
				if w304.Header().Get("ETag") == "" || w304.Header().Get("Cache-Control") != tc.wantCache {
					t.Fatalf("304 missing cache headers: etag=%q cache=%q", w304.Header().Get("ETag"), w304.Header().Get("Cache-Control"))
				}
			}

			// 3. Uncompressed request (no Accept-Encoding or gzip;q=0)
			for _, ae := range []string{"", "gzip;q=0", "gzip;q=0.000"} {
				reqRaw := httptest.NewRequest(http.MethodGet, tc.path, nil)
				if ae != "" {
					reqRaw.Header.Set("Accept-Encoding", ae)
				}
				wRaw := httptest.NewRecorder()
				g.ServeHTTP(wRaw, reqRaw)
				if wRaw.Code != http.StatusOK {
					t.Fatalf("Accept-Encoding=%q: status=%d", ae, wRaw.Code)
				}
				if got := wRaw.Header().Get("Content-Encoding"); got != "" {
					t.Fatalf("Accept-Encoding=%q: unexpected Content-Encoding=%q", ae, got)
				}
				if !bytes.Equal(wRaw.Body.Bytes(), raw) {
					t.Fatalf("Accept-Encoding=%q: raw body mismatch", ae)
				}
			}

			t.Logf("AFTER static %s: raw=%dB gzip=%dB (%.1f%% reduction) cache=%q etag=%s",
				tc.name, len(raw), len(gzBytes), 100*(1-float64(len(gzBytes))/float64(len(raw))), tc.wantCache, etag)
		})
	}

	// HEAD, 404, and path traversal checks
	headReq := httptest.NewRequest(http.MethodHead, "/static/front"+frontJS, nil)
	headReq.Header.Set("Accept-Encoding", "gzip")
	hw := httptest.NewRecorder()
	g.ServeHTTP(hw, headReq)
	if hw.Code != http.StatusOK || hw.Body.Len() != 0 || hw.Header().Get("Content-Encoding") != "gzip" || hw.Header().Get("Content-Length") == "" {
		t.Fatalf("HEAD static asset: status=%d bodyLen=%d enc=%q cl=%q", hw.Code, hw.Body.Len(), hw.Header().Get("Content-Encoding"), hw.Header().Get("Content-Length"))
	}

	for _, missing := range []string{"/static/front/nope.js", "/static/front/../../etc/passwd", "/static/front/assets/"} {
		mw := httptest.NewRecorder()
		g.ServeHTTP(mw, httptest.NewRequest(http.MethodGet, missing, nil))
		if mw.Code != http.StatusNotFound {
			t.Fatalf("GET %s: got %d, want 404", missing, mw.Code)
		}
	}
}

func TestStaticAssetsAndServeSPAWithUnhashableMapFS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	bigJS := strings.Repeat("console.log('aota-static-asset-test');\n", 40)
	smallTXT := "tiny"
	pngStub := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x42}, 512)...)

	// fstest.MapFS is a map type (unhashable in Go) and previously panicked in spaCache.Load(root).
	mfs := fstest.MapFS{
		"index.html":          {Data: []byte("<!doctype html><html><body>" + strings.Repeat("hello ", 80) + "</body></html>")},
		"assets/app-12345.js": {Data: []byte(bigJS)},
		"small.txt":           {Data: []byte(smallTXT)},
		"logo.png":            {Data: pngStub},
	}

	g := gin.New()
	st := StaticAssets(mfs)
	g.GET("/static/*filepath", st)
	g.HEAD("/static/*filepath", st)
	g.GET("/spa-serve", func(c *gin.Context) { serveSPA(mfs, c) })
	g.GET("/spa-handler", SPAHandler(mfs))

	// serveSPA on unhashable fstest.MapFS must NOT panic and must return ETag + gzip + 304.
	for _, path := range []string{"/spa-serve", "/spa-handler"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("ETag") == "" {
			t.Fatalf("%s: status=%d enc=%q cache=%q etag=%q", path, w.Code, w.Header().Get("Content-Encoding"), w.Header().Get("Cache-Control"), w.Header().Get("ETag"))
		}
		req304 := httptest.NewRequest(http.MethodGet, path, nil)
		req304.Header.Set("Accept-Encoding", "gzip")
		req304.Header.Set("If-None-Match", w.Header().Get("ETag"))
		w304 := httptest.NewRecorder()
		g.ServeHTTP(w304, req304)
		if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
			t.Fatalf("%s 304: status=%d bodyLen=%d", path, w304.Code, w304.Body.Len())
		}
	}

	// Hashed asset under /assets/ gets immutable cache + gzip.
	wJS := httptest.NewRecorder()
	reqJS := httptest.NewRequest(http.MethodGet, "/static/assets/app-12345.js", nil)
	reqJS.Header.Set("Accept-Encoding", "gzip")
	g.ServeHTTP(wJS, reqJS)
	if wJS.Code != http.StatusOK || wJS.Header().Get("Content-Encoding") != "gzip" || wJS.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("assets js: status=%d enc=%q cache=%q", wJS.Code, wJS.Header().Get("Content-Encoding"), wJS.Header().Get("Cache-Control"))
	}

	// Small file (< 256 bytes) and PNG binary must NOT be gzipped.
	for _, p := range []string{"/static/small.txt", "/static/logo.png"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		g.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s: status=%d unexpected Content-Encoding=%q", p, w.Code, w.Header().Get("Content-Encoding"))
		}
	}
}

func TestSPAOrProxyKeepsDevRedirectBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mfs := fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}}

	g := gin.New()
	g.GET("/products/:productID", spaOrProxy("http://localhost:5173", mfs, true))
	g.GET("/admin", spaOrProxy("http://localhost:5174", mfs, false))

	w1 := httptest.NewRecorder()
	g.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/products/demo?r=rel_1", nil))
	if w1.Code != http.StatusTemporaryRedirect || w1.Header().Get("Location") != "http://localhost:5173/products/demo?r=rel_1" {
		t.Fatalf("keepPath redirect: code=%d loc=%q", w1.Code, w1.Header().Get("Location"))
	}

	w2 := httptest.NewRecorder()
	g.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/admin?foo=bar", nil))
	if w2.Code != http.StatusTemporaryRedirect || w2.Header().Get("Location") != "http://localhost:5174/" {
		t.Fatalf("root redirect: code=%d loc=%q", w2.Code, w2.Header().Get("Location"))
	}
}

func BenchmarkStaticAssetsFrontJS(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	frontJS := findEmbeddedJS(b, web.Front())
	g := gin.New()
	h := StaticAssets(web.Front())
	g.GET("/static/front/*filepath", h)

	// Warm once to obtain ETag
	warm := httptest.NewRecorder()
	wreq := httptest.NewRequest(http.MethodGet, "/static/front"+frontJS, nil)
	wreq.Header.Set("Accept-Encoding", "gzip")
	g.ServeHTTP(warm, wreq)
	etag := warm.Header().Get("ETag")

	b.Run("gzip_200", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/static/front"+frontJS, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			g.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})

	b.Run("etag_304", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/static/front"+frontJS, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("If-None-Match", etag)
			g.ServeHTTP(w, req)
			if w.Code != http.StatusNotModified {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})
}

func BenchmarkStaticAssetsAdminJS(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	adminJS := findEmbeddedJS(b, web.Admin())
	g := gin.New()
	h := StaticAssets(web.Admin())
	g.GET("/static/admin/*filepath", h)

	warm := httptest.NewRecorder()
	wreq := httptest.NewRequest(http.MethodGet, "/static/admin"+adminJS, nil)
	wreq.Header.Set("Accept-Encoding", "gzip")
	g.ServeHTTP(warm, wreq)
	etag := warm.Header().Get("ETag")

	b.Run("gzip_200", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/static/admin"+adminJS, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			g.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})

	b.Run("etag_304", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/static/admin"+adminJS, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("If-None-Match", etag)
			g.ServeHTTP(w, req)
			if w.Code != http.StatusNotModified {
				b.Fatalf("code=%d", w.Code)
			}
		}
	})
}
