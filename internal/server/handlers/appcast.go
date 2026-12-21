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

const sparkleNamespace = "http://www.andymatuschak.org/xml-namespaces/sparkle"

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

type appcastItem struct {
	Title                string           `xml:"title"`
	Link                 string           `xml:"link"`
	Description          string           `xml:"description,omitempty"`
	PubDate              string           `xml:"pubDate"`
	Version              string           `xml:"sparkle:version"`
	ShortVersion         string           `xml:"sparkle:shortVersionString,omitempty"`
	MinimumSystemVersion string           `xml:"sparkle:minimumSystemVersion,omitempty"`
	Channel              string           `xml:"sparkle:channel,omitempty"`
	HardwareRequirements string           `xml:"sparkle:hardwareRequirements,omitempty"`
	Enclosure            appcastEnclosure `xml:"enclosure"`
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
		product, err := findProductForKey(db, c.Param("productID"))
		if err != nil || !product.Published || productAccessMode(product) != "public" {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}

		variantsQuery := db.Where("product_id = ? AND platform = ? AND published = ?", product.ID, "macos", true)
		if variantID := strings.TrimSpace(c.Query("variant")); variantID != "" {
			variantsQuery = variantsQuery.Where("id = ?", variantID)
		}
		if arch := strings.TrimSpace(c.Query("arch")); arch != "" {
			variantsQuery = variantsQuery.Where("arch = ?", arch)
		}
		var variants []store.Variant
		if err := variantsQuery.Order("sort_order asc, created_at asc").Find(&variants).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load macOS variants")
			return
		}
		if len(variants) == 0 {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "no matching macOS variant")
			return
		}
		variantIDs := make([]string, len(variants))
		variantByID := make(map[string]store.Variant, len(variants))
		for i, variant := range variants {
			variantIDs[i] = variant.ID
			variantByID[variant.ID] = variant
		}

		releasesQuery := db.Where("variant_id IN ? AND lan_only = ?", variantIDs, false)
		if channel := strings.TrimSpace(c.Query("channel")); channel != "" {
			releasesQuery = releasesQuery.Where("channel = ?", channel)
		}
		var releases []store.Release
		if err := releasesQuery.Order("build desc, created_at desc, id desc").Limit(limit).Find(&releases).Error; err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", "failed to load Sparkle releases")
			return
		}

		domains := resolvePublicDomains(c, db, cfg)
		productKey := productPathKey(product)
		feedURL := domains.Primary + "/sparkle/" + productKey + "/appcast.xml"
		if rawQuery := c.Request.URL.RawQuery; rawQuery != "" {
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
				Description:          release.Changelog,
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
			errJSON(c, http.StatusInternalServerError, "ENCODE", "failed to encode appcast")
			return
		}
		body = append([]byte(xml.Header), body...)
		hash := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(hash[:]) + `"`
		c.Header("Content-Type", "application/rss+xml; charset=utf-8")
		c.Header("Cache-Control", "public, max-age=60, must-revalidate")
		c.Header("ETag", etag)
		if c.GetHeader("If-None-Match") == etag {
			c.AbortWithStatus(http.StatusNotModified)
			return
		}
		c.Data(http.StatusOK, "application/rss+xml; charset=utf-8", body)
	}
}
