package handlers

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	sparkleNamespace = "http://www.andymatuschak.org/xml-namespaces/sparkle"

	sparkleFeedStatusAvailable        = "available"
	sparkleFeedStatusAccessRestricted = "access_restricted"
	sparkleFeedStatusUnpublished      = "unpublished"
	sparkleFeedStatusNoMacOSVariant   = "no_macos_variant"
)

// SparkleFeedStatus summarizes whether the public Sparkle 2 appcast endpoint
// (/sparkle/<slug>/appcast.xml) is available for a product.
type SparkleFeedStatus struct {
	PublicAvailable bool   `json:"public_available"`
	Status          string `json:"status"`
	FeedURL         string `json:"feed_url,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

func buildSparkleFeedStatus(p store.Product, hasAnyMacOS, hasPublishedMacOS bool, baseURL string) SparkleFeedStatus {
	mode := productAccessMode(p)
	key := productPathKey(p)
	feedPath := "/sparkle/" + key + "/appcast.xml"
	if !hasAnyMacOS {
		return SparkleFeedStatus{
			PublicAvailable: false,
			Status:          sparkleFeedStatusNoMacOSVariant,
			Reason:          "Product has no macOS variant; Sparkle appcast is only generated for macOS variants.",
		}
	}
	if !p.Published {
		reason := fmt.Sprintf("Product is unpublished; public Sparkle appcast (%s) returns 404 until the product is published. Use authenticated CLI (`aota product inspect --json` / `aota release list --json`) or MCP (`aota_inspect_product`) to inspect release versions, builds, and Sparkle EdDSA signatures.", feedPath)
		if mode != accessPublic {
			reason = fmt.Sprintf("Product is unpublished and access_mode is %q; public Sparkle appcast (%s) returns 404 until the product is published with access_mode \"public\". Use authenticated CLI (`aota product inspect --json` / `aota release list --json`) or MCP (`aota_inspect_product`) to inspect release versions, builds, and Sparkle EdDSA signatures.", mode, feedPath)
		}
		return SparkleFeedStatus{
			PublicAvailable: false,
			Status:          sparkleFeedStatusUnpublished,
			Reason:          reason,
		}
	}
	if mode != accessPublic {
		return SparkleFeedStatus{
			PublicAvailable: false,
			Status:          sparkleFeedStatusAccessRestricted,
			Reason:          fmt.Sprintf("Public Sparkle appcast (%s) returns 404 while access_mode is %q so protected artifacts and metadata are never exposed publicly. Use authenticated CLI (`aota product inspect --json` / `aota release list --json`) or MCP (`aota_inspect_product`) to inspect macOS versions, builds, and Sparkle EdDSA signatures.", feedPath, mode),
		}
	}
	if !hasPublishedMacOS {
		return SparkleFeedStatus{
			PublicAvailable: false,
			Status:          sparkleFeedStatusNoMacOSVariant,
			Reason:          fmt.Sprintf("No published macOS variant; public Sparkle appcast (%s) returns 404 until a macOS variant is published.", feedPath),
		}
	}
	feedURL := feedPath
	if base := strings.TrimRight(strings.TrimSpace(baseURL), "/"); base != "" {
		feedURL = base + feedPath
	}
	return SparkleFeedStatus{
		PublicAvailable: true,
		Status:          sparkleFeedStatusAvailable,
		FeedURL:         feedURL,
	}
}

func productSparkleFeedStatus(p store.Product, variants []store.Variant, baseURL string) SparkleFeedStatus {
	var hasAnyMacOS, hasPublishedMacOS bool
	for _, v := range variants {
		if strings.EqualFold(v.Platform, "macos") {
			hasAnyMacOS = true
			if v.Published {
				hasPublishedMacOS = true
				break
			}
		}
	}
	return buildSparkleFeedStatus(p, hasAnyMacOS, hasPublishedMacOS, baseURL)
}

type appcastRSS struct {
	XMLName    xml.Name       `xml:"rss"`
	Version    string         `xml:"version,attr"`
	Sparkle    string         `xml:"xmlns:sparkle,attr"`
	DublinCore string         `xml:"xmlns:dc,attr"`
	Channel    appcastChannel `xml:"channel"`
}

type appcastChannel struct {
	Title       string        `xml:"title"`
	Link        string        `xml:"link"`
	Description string        `xml:"description"`
	Language    string        `xml:"language,omitempty"`
	Items       []appcastItem `xml:"item"`
}

type appcastDescription struct {
	HTML string `xml:",cdata"`
}

type appcastItem struct {
	Title                string              `xml:"title"`
	Link                 string              `xml:"link"`
	Description          *appcastDescription `xml:"description,omitempty"`
	PubDate              string              `xml:"pubDate"`
	Version              string              `xml:"sparkle:version"`
	ShortVersion         string              `xml:"sparkle:shortVersionString,omitempty"`
	MinimumSystemVersion string              `xml:"sparkle:minimumSystemVersion,omitempty"`
	Channel              string              `xml:"sparkle:channel,omitempty"`
	HardwareRequirements string              `xml:"sparkle:hardwareRequirements,omitempty"`
	Enclosure            appcastEnclosure    `xml:"enclosure"`
}

type appcastEnclosure struct {
	URL              string `xml:"url,attr"`
	Length           int64  `xml:"length,attr"`
	Type             string `xml:"type,attr"`
	EdSignature      string `xml:"sparkle:edSignature,attr,omitempty"`
	Version          string `xml:"sparkle:version,attr,omitempty"`
	ShortVersion     string `xml:"sparkle:shortVersionString,attr,omitempty"`
	InstallationType string `xml:"sparkle:installationType,attr,omitempty"`
}

func normalizeSparkleEdSignature(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err != nil || len(decoded) != 64 {
		return "", fmt.Errorf("sparkle_ed_signature must be a base64-encoded 64-byte Ed25519 signature")
	}
	return base64.StdEncoding.EncodeToString(decoded), nil
}

func appcastLimit(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 20, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 100 {
		return 0, fmt.Errorf("limit must be an integer from 1 to 100")
	}
	return n, nil
}

var appcastHTMLReplacer = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&#39;",
)

func stripInvalidXMLChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xFFFE || r == 0xFFFF {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func escapeAppcastHTML(s string) string {
	return appcastHTMLReplacer.Replace(s)
}

func parseAppcastHeading(line string) (int, string, bool) {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n < 1 || n > 6 || n >= len(line) || (line[n] != ' ' && line[n] != '\t') {
		return 0, "", false
	}
	content := strings.TrimSpace(line[n:])
	if content == "" {
		return 0, "", false
	}
	return n, content, true
}

func parseAppcastBullet(line string) (string, bool) {
	if strings.HasPrefix(line, "-") || strings.HasPrefix(line, "*") {
		if len(line) > 1 && (line[1] == ' ' || line[1] == '\t') {
			if content := strings.TrimSpace(line[1:]); content != "" {
				return content, true
			}
		}
		return "", false
	}
	if strings.HasPrefix(line, "•") {
		if content := strings.TrimSpace(strings.TrimPrefix(line, "•")); content != "" {
			return content, true
		}
		return "", false
	}
	return "", false
}

func parseAppcastOrderedItem(line string) (string, bool) {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 || i > 9 || i+1 >= len(line) || line[i] != '.' || (line[i+1] != ' ' && line[i+1] != '\t') {
		return "", false
	}
	content := strings.TrimSpace(line[i+1:])
	if content == "" {
		return "", false
	}
	return content, true
}

func formatAppcastCodeOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '`' {
			rel := strings.IndexByte(s[i+1:], '`')
			if rel == 0 {
				b.WriteString("``")
				i += 2
				continue
			}
			if rel > 0 {
				end := i + 1 + rel
				b.WriteString("<code>")
				b.WriteString(s[i+1 : end])
				b.WriteString("</code>")
				i = end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func formatAppcastInline(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '`' {
			rel := strings.IndexByte(s[i+1:], '`')
			if rel == 0 {
				b.WriteString("``")
				i += 2
				continue
			}
			if rel > 0 {
				end := i + 1 + rel
				b.WriteString("<code>")
				b.WriteString(s[i+1 : end])
				b.WriteString("</code>")
				i = end + 1
				continue
			}
		}
		if i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			k := i + 2
			closeIdx := -1
			for k < len(s) {
				if s[k] == '`' {
					rel := strings.IndexByte(s[k+1:], '`')
					if rel == 0 {
						k += 2
						continue
					}
					if rel > 0 {
						k = k + 1 + rel + 1
						continue
					}
				}
				if k+1 < len(s) && s[k] == '*' && s[k+1] == '*' {
					closeIdx = k
					break
				}
				k++
			}
			if closeIdx >= i+2 {
				if strings.TrimSpace(s[i+2:closeIdx]) != "" {
					b.WriteString("<strong>")
					b.WriteString(formatAppcastCodeOnly(s[i+2 : closeIdx]))
					b.WriteString("</strong>")
				} else {
					b.WriteString(s[i : closeIdx+2])
				}
				i = closeIdx + 2
				continue
			}
			b.WriteString("**")
			i += 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// renderAppcastChangelogHTML converts a plain-text or lightweight Markdown
// release changelog into XSS-safe HTML suitable for Sparkle <description> CDATA.
// Stored changelogs remain untouched for web pages; empty/whitespace-only input returns "".
func renderAppcastChangelogHTML(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = stripInvalidXMLChars(normalized)
	if strings.TrimSpace(normalized) == "" {
		return ""
	}

	escaped := escapeAppcastHTML(normalized)
	lines := strings.Split(escaped, "\n")

	var blocks []string
	var paraLines []string
	var listItems []string
	listTag := ""

	flushPara := func() {
		if len(paraLines) == 0 {
			return
		}
		blocks = append(blocks, "<p>"+strings.Join(paraLines, "<br/>")+"</p>")
		paraLines = nil
	}
	flushList := func() {
		if len(listItems) == 0 {
			listTag = ""
			return
		}
		var sb strings.Builder
		sb.WriteString("<")
		sb.WriteString(listTag)
		sb.WriteString(">")
		for _, item := range listItems {
			sb.WriteString("<li>")
			sb.WriteString(item)
			sb.WriteString("</li>")
		}
		sb.WriteString("</")
		sb.WriteString(listTag)
		sb.WriteString(">")
		blocks = append(blocks, sb.String())
		listItems = nil
		listTag = ""
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flushPara()
			flushList()
			continue
		}
		if level, content, ok := parseAppcastHeading(trimmed); ok {
			flushPara()
			flushList()
			tag := "h4"
			if level <= 2 {
				tag = "h3"
			}
			blocks = append(blocks, "<"+tag+">"+formatAppcastInline(content)+"</"+tag+">")
			continue
		}
		if content, ok := parseAppcastBullet(trimmed); ok {
			flushPara()
			if listTag != "" && listTag != "ul" {
				flushList()
			}
			listTag = "ul"
			listItems = append(listItems, formatAppcastInline(content))
			continue
		}
		if content, ok := parseAppcastOrderedItem(trimmed); ok {
			flushPara()
			if listTag != "" && listTag != "ol" {
				flushList()
			}
			listTag = "ol"
			listItems = append(listItems, formatAppcastInline(content))
			continue
		}
		flushList()
		paraLines = append(paraLines, formatAppcastInline(trimmed))
	}
	flushPara()
	flushList()

	return strings.Join(blocks, "\n")
}

type cachedAppcast struct {
	body []byte
	etag string
}

type appcastLoadResult struct {
	status  int
	errCode string
	errMsg  string
	data    cachedAppcast
}

// SparkleAppcast serves a public Sparkle 2 appcast. The optional variant or
// arch query selects a macOS variant, and channel filters releases by channel.
// The server emits publisher-provided EdDSA signatures and never creates them.
func SparkleAppcast(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, err := appcastLimit(c.Query("limit"))
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		productParam := c.Param("productID")
		variantID := strings.TrimSpace(c.Query("variant"))
		arch := strings.TrimSpace(c.Query("arch"))
		channel := strings.TrimSpace(c.Query("channel"))
		rawQuery := c.Request.URL.RawQuery
		domains := resolvePublicDomains(c, db, cfg)
		cacheKey := "appcast:" + productParam + "\x00" + domains.Primary + "\x00" + domains.DownloadBase + "\x00" + rawQuery

		writeAppcast := func(ca cachedAppcast) {
			c.Header("Content-Type", "application/rss+xml; charset=utf-8")
			c.Header("Cache-Control", "public, max-age=60, must-revalidate")
			c.Header("ETag", ca.etag)
			if c.GetHeader("If-None-Match") == ca.etag {
				c.AbortWithStatus(http.StatusNotModified)
				return
			}
			c.Data(http.StatusOK, "application/rss+xml; charset=utf-8", ca.body)
		}

		ca, gen, ok := cacheGet[cachedAppcast](db, cacheKey)
		if ok {
			writeAppcast(ca)
			return
		}

		res, _ := cacheDo(db, cacheKey, gen, func() (appcastLoadResult, error) {
			if cached, _, hit := cacheGet[cachedAppcast](db, cacheKey); hit {
				return appcastLoadResult{status: http.StatusOK, data: cached}, nil
			}
			product, err := findProductForKey(db, productParam)
			if err != nil || !product.Published || productAccessMode(product) != "public" {
				return appcastLoadResult{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "product not found"}, nil
			}

			variantsQuery := db.Where("product_id = ? AND platform = ? AND published = ?", product.ID, "macos", true)
			if variantID != "" {
				variantsQuery = variantsQuery.Where("id = ?", variantID)
			}
			if arch != "" {
				variantsQuery = variantsQuery.Where("arch = ?", arch)
			}
			var variants []store.Variant
			if err := variantsQuery.Order("sort_order asc, created_at asc").Find(&variants).Error; err != nil {
				return appcastLoadResult{status: http.StatusInternalServerError, errCode: "DB", errMsg: "failed to load macOS variants"}, nil
			}
			if len(variants) == 0 {
				return appcastLoadResult{status: http.StatusNotFound, errCode: "NOT_FOUND", errMsg: "no matching macOS variant"}, nil
			}
			variantIDs := make([]string, len(variants))
			variantByID := make(map[string]store.Variant, len(variants))
			for i, variant := range variants {
				variantIDs[i] = variant.ID
				variantByID[variant.ID] = variant
			}

			// Unary + disqualifies idx_releases_lan_only so SQLite indexes by variant_id.
			releasesQuery := db.Where("variant_id IN ? AND (+lan_only = 0)", variantIDs)
			if channel != "" {
				releasesQuery = releasesQuery.Where("channel = ?", channel)
			}
			var releases []store.Release
			if err := releasesQuery.Order("build desc, created_at desc, id desc").Limit(limit).Find(&releases).Error; err != nil {
				return appcastLoadResult{status: http.StatusInternalServerError, errCode: "DB", errMsg: "failed to load Sparkle releases"}, nil
			}

			productKey := productPathKey(product)
			feedURL := domains.Primary + "/sparkle/" + productKey + "/appcast.xml"
			if rawQuery != "" {
				feedURL += "?" + rawQuery
			}
			items := make([]appcastItem, 0, len(releases))
			for _, release := range releases {
				variant := variantByID[release.VariantID]
				version := release.Version
				if version == "" && release.Build > 0 {
					version = strconv.FormatInt(release.Build, 10)
				}
				machineVersion := version
				if release.Build > 0 {
					machineVersion = strconv.FormatInt(release.Build, 10)
				}
				downloadURL := domains.DownloadBase + "/d/" + release.ID
				item := appcastItem{
					Title:                release.Version,
					Link:                 domains.Primary + "/products/" + productKey + "?r=" + release.ID + "&variant=" + variant.ID,
					PubDate:              release.CreatedAt.UTC().Format(http.TimeFormat),
					Version:              machineVersion,
					ShortVersion:         version,
					MinimumSystemVersion: release.MinOS,
					Channel:              release.Channel,
					Enclosure: appcastEnclosure{
						URL: downloadURL, Length: release.SizeBytes, Type: release.MimeType,
						EdSignature: release.SparkleEdSignature, Version: machineVersion, ShortVersion: version,
					},
				}
				if descHTML := renderAppcastChangelogHTML(release.Changelog); descHTML != "" {
					item.Description = &appcastDescription{HTML: descHTML}
				}
				if strings.EqualFold(release.FileExt, ".pkg") || strings.EqualFold(variant.InstallerType, "pkg") {
					item.Enclosure.InstallationType = "package"
				}
				if item.Title == "" {
					item.Title = "Version " + version
				}
				if variant.Arch == "arm64" {
					item.HardwareRequirements = "arm64"
				}
				items = append(items, item)
			}

			feed := appcastRSS{
				Version: "2.0", Sparkle: sparkleNamespace, DublinCore: "http://purl.org/dc/elements/1.1/",
				Channel: appcastChannel{Title: product.Name, Link: feedURL, Description: product.Description, Language: "en-us", Items: items},
			}
			body, err := xml.MarshalIndent(feed, "", "  ")
			if err != nil {
				return appcastLoadResult{status: http.StatusInternalServerError, errCode: "ENCODE", errMsg: "failed to encode appcast"}, nil
			}
			body = append([]byte(xml.Header), body...)
			hash := sha256.Sum256(body)
			etag := `"` + hex.EncodeToString(hash[:]) + `"`
			built := cachedAppcast{body: body, etag: etag}
			cachePut(db, cacheKey, gen, built)
			return appcastLoadResult{status: http.StatusOK, data: built}, nil
		})
		if res.status != http.StatusOK {
			errJSON(c, res.status, res.errCode, res.errMsg)
			return
		}
		writeAppcast(res.data)
	}
}
