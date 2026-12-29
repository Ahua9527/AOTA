package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

const minGzipBytes = 256

type cachedStaticAsset struct {
	raw          []byte
	gzipped      []byte
	contentType  string
	etag         string
	weakETag     string
	cacheControl string
}

var spaCache sync.Map

func isCompressibleExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".js", ".mjs", ".css", ".html", ".htm", ".svg", ".json", ".txt", ".xml":
		return true
	default:
		return false
	}
}

func assetContentType(name string, raw []byte) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".xml":
		return "application/xml; charset=utf-8"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return http.DetectContentType(raw)
}

func assetCacheControl(name string) string {
	if strings.HasPrefix(name, "assets/") {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

func buildStaticAsset(name string, raw []byte) *cachedStaticAsset {
	sum := sha256.Sum256(raw)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	asset := &cachedStaticAsset{
		raw:          raw,
		contentType:  assetContentType(name, raw),
		etag:         tag,
		weakETag:     "W/" + tag,
		cacheControl: assetCacheControl(name),
	}
	if len(raw) >= minGzipBytes && isCompressibleExt(filepath.Ext(name)) {
		var buf bytes.Buffer
		if zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression); err == nil {
			if _, err := zw.Write(raw); err == nil && zw.Close() == nil && buf.Len() < len(raw) {
				asset.gzipped = buf.Bytes()
			}
		}
	}
	return asset
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		if params == "" {
			return true
		}
		rejected := false
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}

func stripWeakETagPrefix(tag string) string {
	t := strings.TrimSpace(tag)
	if strings.HasPrefix(t, "W/") || strings.HasPrefix(t, "w/") {
		return strings.TrimSpace(t[2:])
	}
	return t
}

func etagMatches(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "" || etag == "" {
		return false
	}
	target := stripWeakETagPrefix(etag)
	for _, part := range strings.Split(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" || stripWeakETagPrefix(cand) == target {
			return true
		}
	}
	return false
}

func writeCachedAsset(c *gin.Context, asset *cachedStaticAsset) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.Header("Allow", "GET, HEAD")
		c.Status(http.StatusMethodNotAllowed)
		return
	}
	useGzip := len(asset.gzipped) > 0 && acceptsGzip(c.GetHeader("Accept-Encoding"))
	etag := asset.etag
	body := asset.raw
	if useGzip {
		etag = asset.weakETag
		body = asset.gzipped
	}

	h := c.Writer.Header()
	h.Set("Vary", "Accept-Encoding")
	h.Set("Cache-Control", asset.cacheControl)
	h.Set("ETag", etag)

	if etagMatches(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}

	if useGzip {
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if c.Request.Method == http.MethodHead {
		h.Set("Content-Type", asset.contentType)
		c.Status(http.StatusOK)
		return
	}
	c.Data(http.StatusOK, asset.contentType, body)
}

// StaticAssets returns a Gin handler that serves files from root with
// per-handler in-memory caching, pre-compressed gzip bytes, ETag / 304
// conditional responses, and immutable cache headers for content-hashed assets
// under /assets/. Cache entries are keyed by clean file path inside the handler
// closure so unhashable fs.FS implementations (such as fstest.MapFS) never panic.
func StaticAssets(root fs.FS) gin.HandlerFunc {
	var cache sync.Map // clean relative file path (string) -> *cachedStaticAsset
	return func(c *gin.Context) {
		if root == nil {
			c.Status(http.StatusNotFound)
			return
		}
		rawPath := c.Param("filepath")
		if rawPath == "" {
			rawPath = c.Request.URL.Path
		}
		clean := path.Clean("/" + rawPath)
		name := strings.TrimPrefix(clean, "/")
		if name == "" || name == "." {
			name = "index.html"
		}
		if !fs.ValidPath(name) {
			c.Status(http.StatusNotFound)
			return
		}
		if cached, ok := cache.Load(name); ok {
			writeCachedAsset(c, cached.(*cachedStaticAsset))
			return
		}
		data, err := fs.ReadFile(root, name)
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		asset := buildStaticAsset(name, data)
		actual, _ := cache.LoadOrStore(name, asset)
		writeCachedAsset(c, actual.(*cachedStaticAsset))
	}
}

// SPAHandler returns a Gin handler that serves root's index.html with
// per-handler caching, pre-gzip, ETag / 304 support, and no-cache headers.
func SPAHandler(root fs.FS) gin.HandlerFunc {
	var (
		once    sync.Once
		asset   *cachedStaticAsset
		loadErr error
	)
	return func(c *gin.Context) {
		if root == nil {
			c.String(http.StatusInternalServerError, "frontend build missing")
			return
		}
		once.Do(func() {
			data, err := fs.ReadFile(root, "index.html")
			if err != nil {
				loadErr = err
				return
			}
			asset = buildStaticAsset("index.html", data)
		})
		if loadErr != nil || asset == nil {
			c.String(http.StatusInternalServerError, "frontend build missing")
			return
		}
		writeCachedAsset(c, asset)
	}
}

// spaCacheKey returns a guaranteed-hashable map key for root, or false when
// root's concrete type (such as fstest.MapFS) cannot safely be used as a map key.
func spaCacheKey(root fs.FS) (any, bool) {
	if root == nil {
		return nil, false
	}
	if _, ok := root.(embed.FS); ok {
		return root, true
	}
	if reflect.ValueOf(root).Kind() == reflect.Pointer {
		return root, true
	}
	return nil, false
}

func serveSPA(root fs.FS, c *gin.Context) {
	if root == nil {
		c.String(http.StatusInternalServerError, "frontend build missing")
		return
	}
	key, cacheable := spaCacheKey(root)
	if cacheable {
		if cached, ok := spaCache.Load(key); ok {
			writeCachedAsset(c, cached.(*cachedStaticAsset))
			return
		}
	}
	data, err := fs.ReadFile(root, "index.html")
	if err != nil {
		c.String(http.StatusInternalServerError, "frontend build missing")
		return
	}
	asset := buildStaticAsset("index.html", data)
	if cacheable {
		actual, _ := spaCache.LoadOrStore(key, asset)
		asset = actual.(*cachedStaticAsset)
	}
	writeCachedAsset(c, asset)
}
