package handlers

import (
	"encoding/base64"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestSparkleAppcastPublishesMacOSReleases(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"

	product := store.Product{ID: "prd_sparkle", Slug: "sparkle-app", Name: "Sparkle App", Description: "Desktop releases", Published: true}
	variant := store.Variant{ID: "var_macos_arm64", ProductID: product.ID, Platform: "macos", Arch: "arm64", InstallerType: "dmg", Published: true}
	otherVariant := store.Variant{ID: "var_windows", ProductID: product.ID, Platform: "windows", Arch: "x64", InstallerType: "msi", Published: true}
	for _, row := range []any{&product, &variant, &otherVariant} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create fixture: %v", err)
		}
	}
	signature := base64.StdEncoding.EncodeToString(make([]byte, 64))
	release := store.Release{
		ID:                 "rel_sparkle",
		VariantID:          variant.ID,
		Version:            "1.2.3",
		Build:              123,
		Changelog:          "Bug fixes",
		MinOS:              "13.0",
		SizeBytes:          456,
		FileName:           "SparkleApp-1.2.3-arm64.dmg",
		MimeType:           "application/x-apple-diskimage",
		SparkleEdSignature: signature,
		Channel:            "stable",
		CreatedAt:          time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC),
	}
	lanOnly := store.Release{ID: "rel_lan", VariantID: variant.ID, Version: "9.9.9", Build: 999, LANOnly: true, CreatedAt: time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)}
	pkgRelease := store.Release{ID: "rel_pkg", VariantID: variant.ID, Version: "1.2.4", Build: 124, FileExt: ".pkg", MimeType: "application/octet-stream", Channel: "stable", CreatedAt: time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)}
	windowsRelease := store.Release{ID: "rel_windows", VariantID: otherVariant.ID, Version: "2.0.0", Build: 200, CreatedAt: time.Now()}
	for _, row := range []any{&release, &lanOnly, &pkgRelease, &windowsRelease} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create release fixture: %v", err)
		}
	}

	handler := SparkleAppcast(db, cfg)
	req := httptest.NewRequest(http.MethodGet, "/sparkle/sparkle-app/appcast.xml?arch=arm64&channel=stable", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = req
	c.Params = gin.Params{{Key: "productID", Value: "sparkle-app"}}
	handler(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	decoder := xml.NewDecoder(strings.NewReader(body))
	for {
		if _, err := decoder.Token(); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("invalid appcast XML: %v", err)
		}
	}
	for _, want := range []string{
		`xmlns:sparkle="http://www.andymatuschak.org/xml-namespaces/sparkle"`,
		`<description>Desktop releases</description>`,
		`<description><![CDATA[<p>Bug fixes</p>]]></description>`,
		`sparkle:edSignature="` + signature + `"`,
		`sparkle:version="123"`,
		`sparkle:shortVersionString="1.2.3"`,
		`sparkle:minimumSystemVersion>13.0</sparkle:minimumSystemVersion>`,
		`sparkle:channel>stable</sparkle:channel>`,
		`https://download.example.com/d/rel_sparkle`,
		`rel_pkg`,
		`sparkle:installationType="package"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("appcast missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "rel_lan") || strings.Contains(body, "rel_windows") {
		t.Fatalf("appcast included an excluded release\n%s", body)
	}

	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag")
	}
	req = httptest.NewRequest(http.MethodGet, "/sparkle/sparkle-appcast.xml?arch=arm64&channel=stable", nil)
	req.Header.Set("If-None-Match", etag)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	rr = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rr)
	c.Request = req
	c.Params = gin.Params{{Key: "productID", Value: product.ID}}
	handler(c)
	if rr.Code != http.StatusNotModified || rr.Body.Len() != 0 {
		t.Fatalf("expected 304 with empty body, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSparkleAppcastRejectsPrivateAndUnpublishedProducts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	variant := store.Variant{ID: "var_private_macos", ProductID: "prd_private", Platform: "macos", Published: true}
	products := []store.Product{
		{ID: "prd_private", Slug: "private-app", Name: "Private", Published: true, AccessMode: "password"},
		{ID: "prd_hidden", Slug: "hidden-app", Name: "Hidden", Published: false},
	}
	for i := range products {
		if err := db.Create(&products[i]).Error; err != nil {
			t.Fatalf("create product: %v", err)
		}
	}
	if err := db.Create(&variant).Error; err != nil {
		t.Fatalf("create variant: %v", err)
	}
	handler := SparkleAppcast(db, cfg)
	for _, key := range []string{"private-app", "hidden-app"} {
		req := httptest.NewRequest(http.MethodGet, "/sparkle/"+key+"/appcast.xml", nil)
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = req
		c.Params = gin.Params{{Key: "productID", Value: key}}
		handler(c)
		if rr.Code != http.StatusNotFound {
			t.Errorf("product %s: got %d, want 404", key, rr.Code)
		}
	}
}

func TestNormalizeSparkleEdSignature(t *testing.T) {
	want := base64.StdEncoding.EncodeToString(make([]byte, 64))
	for _, input := range []string{want, strings.TrimRight(want, "=")} {
		got, err := normalizeSparkleEdSignature(input)
		if err != nil || got != want {
			t.Errorf("normalize %q: got %q, err %v", input, got, err)
		}
	}
	if _, err := normalizeSparkleEdSignature("not-a-signature"); err == nil {
		t.Fatal("expected invalid Sparkle signature to fail")
	}
}

func TestRenderAppcastChangelogHTML(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace only", input: "  \r\n\t \n ", want: ""},
		{name: "control chars only", input: "\x00\x07\x1b", want: ""},
		{name: "single line", input: "Bug fixes", want: "<p>Bug fixes</p>"},
		{
			name:  "multiline plain text preserves newlines",
			input: "Line one\nLine two\r\nLine three\rLine four",
			want:  "<p>Line one<br/>Line two<br/>Line three<br/>Line four</p>",
		},
		{
			name:  "blank-line separated paragraphs",
			input: "First line 1\nFirst line 2\n\nSecond paragraph",
			want:  "<p>First line 1<br/>First line 2</p>\n<p>Second paragraph</p>",
		},
		{
			name:  "markdown headings lists and inline",
			input: "# Release 1.2.3\n\n## Highlights\n- **Fast startup**: reduced launch time\n* Added `appcast.xml` formatting\n• 中文更新日志\n\n### Steps\n1. Download\n2. Restart\n\nNotes:\nSee #86 and **check `appcast.xml`**",
			want: strings.Join([]string{
				"<h3>Release 1.2.3</h3>",
				"<h3>Highlights</h3>",
				"<ul><li><strong>Fast startup</strong>: reduced launch time</li><li>Added <code>appcast.xml</code> formatting</li><li>中文更新日志</li></ul>",
				"<h4>Steps</h4>",
				"<ol><li>Download</li><li>Restart</li></ol>",
				"<p>Notes:<br/>See #86 and <strong>check <code>appcast.xml</code></strong></p>",
			}, "\n"),
		},
		{
			name:  "inline edge cases",
			input: "Use `**not bold**` and **bold `a**b` ok** with **** and `` and **unclosed `code`",
			want:  "<p>Use <code>**not bold**</code> and <strong>bold <code>a**b</code> ok</strong> with **** and `` and **unclosed <code>code</code></p>",
		},
		{
			name:  "non-list and non-heading lines stay paragraphs",
			input: "#86 issue fix\n1.2.3 released\n-10% memory\n**Important**",
			want:  "<p>#86 issue fix<br/>1.2.3 released<br/>-10% memory<br/><strong>Important</strong></p>",
		},
		{
			name:  "paragraph directly before lists",
			input: "What's new:\n- Alpha\n- Beta\n1. First\n2. Second\nDone",
			want: strings.Join([]string{
				"<p>What&#39;s new:</p>",
				"<ul><li>Alpha</li><li>Beta</li></ul>",
				"<ol><li>First</li><li>Second</li></ol>",
				"<p>Done</p>",
			}, "\n"),
		},
		{
			name:  "xss and html escaping",
			input: "<script>alert(\"xss\")</script>\n- <img src=x onerror=alert('1')>\n**<b>bold</b>** & `<svg onload=alert(1)>`",
			want: strings.Join([]string{
				"<p>&lt;script&gt;alert(&quot;xss&quot;)&lt;/script&gt;</p>",
				"<ul><li>&lt;img src=x onerror=alert(&#39;1&#39;)&gt;</li></ul>",
				"<p><strong>&lt;b&gt;bold&lt;/b&gt;</strong> &amp; <code>&lt;svg onload=alert(1)&gt;</code></p>",
			}, "\n"),
		},
		{
			name:  "cdata breakout and control chars",
			input: "Fix ]]> sequence\x00 and ]]><script>x</script>",
			want:  "<p>Fix ]]&gt; sequence and ]]&gt;&lt;script&gt;x&lt;/script&gt;</p>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderAppcastChangelogHTML(tc.input)
			if got != tc.want {
				t.Errorf("renderAppcastChangelogHTML(%q)\ngot:  %q\nwant: %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestAppcastDescriptionCDATASplitsEndSequence(t *testing.T) {
	type wrapper struct {
		XMLName     xml.Name            `xml:"item"`
		Description *appcastDescription `xml:"description,omitempty"`
	}
	raw, err := xml.Marshal(wrapper{Description: &appcastDescription{HTML: "before]]>middle]]>after"}})
	if err != nil {
		t.Fatalf("xml.Marshal failed: %v", err)
	}
	xmlStr := string(raw)
	if !strings.Contains(xmlStr, "<![CDATA[before]]]]><![CDATA[>middle]]]]><![CDATA[>after]]>") {
		t.Fatalf("expected CDATA split for ]]>, got %s", xmlStr)
	}

	var decoded struct {
		Description string `xml:"description"`
	}
	if err := xml.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("xml.Unmarshal failed: %v", err)
	}
	if decoded.Description != "before]]>middle]]>after" {
		t.Fatalf("decoded description mismatch: got %q", decoded.Description)
	}
}

func TestSparkleAppcastDescriptionHTMLAndCDATA(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openProductsAPITestDB(t)
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://download.example.com"

	product := store.Product{
		ID:          "prd_notes",
		Slug:        "notes-app",
		Name:        "Notes App",
		Description: "Plain <product> & description",
		Published:   true,
	}
	variant := store.Variant{
		ID:            "var_notes_mac",
		ProductID:     product.ID,
		Platform:      "macos",
		Arch:          "arm64",
		InstallerType: "dmg",
		Published:     true,
	}
	mdChangelog := "## What's New\n- **Faster** `sync`\n- Safe ]]> & <script>alert(1)</script>\n\nLine 1\nLine 2"
	releases := []store.Release{
		{
			ID:        "rel_md",
			VariantID: variant.ID,
			Version:   "2.0.0",
			Build:     200,
			Changelog: mdChangelog,
			Channel:   "stable",
			CreatedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
		},
		{
			ID:        "rel_ws",
			VariantID: variant.ID,
			Version:   "1.9.0",
			Build:     190,
			Changelog: "   \n\t\r\n  ",
			Channel:   "stable",
			CreatedAt: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
		},
		{
			ID:        "rel_empty",
			VariantID: variant.ID,
			Version:   "1.8.0",
			Build:     180,
			Changelog: "",
			Channel:   "stable",
			CreatedAt: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		},
	}
	for _, row := range []any{&product, &variant} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create fixture: %v", err)
		}
	}
	for i := range releases {
		if err := db.Create(&releases[i]).Error; err != nil {
			t.Fatalf("create release: %v", err)
		}
	}

	handler := SparkleAppcast(db, cfg)
	req := httptest.NewRequest(http.MethodGet, "/sparkle/notes-app/appcast.xml", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "download.example.com"
	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = req
	c.Params = gin.Params{{Key: "productID", Value: "notes-app"}}
	handler(c)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()

	// Channel description remains plain XML-escaped text (no CDATA).
	if !strings.Contains(body, "<description>Plain &lt;product&gt; &amp; description</description>") {
		t.Fatalf("channel description should remain plain XML-escaped text:\n%s", body)
	}
	// Item description uses CDATA and does not double-escape HTML tags.
	if !strings.Contains(body, "<description><![CDATA[<h3>What&#39;s New</h3>") {
		t.Fatalf("item description should be CDATA-wrapped HTML:\n%s", body)
	}
	if strings.Contains(body, "<script>") {
		t.Fatalf("raw script tag leaked into appcast XML:\n%s", body)
	}

	// Must parse cleanly as XML and round-trip decoded item descriptions.
	var parsed struct {
		Channel struct {
			Description string `xml:"description"`
			Items       []struct {
				Title       string  `xml:"title"`
				Description *string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(rr.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("xml.Unmarshal failed: %v\n%s", err, body)
	}
	if parsed.Channel.Description != "Plain <product> & description" {
		t.Errorf("channel description decoded = %q", parsed.Channel.Description)
	}
	if len(parsed.Channel.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(parsed.Channel.Items))
	}
	wantHTML := "<h3>What&#39;s New</h3>\n<ul><li><strong>Faster</strong> <code>sync</code></li><li>Safe ]]&gt; &amp; &lt;script&gt;alert(1)&lt;/script&gt;</li></ul>\n<p>Line 1<br/>Line 2</p>"
	if parsed.Channel.Items[0].Description == nil || *parsed.Channel.Items[0].Description != wantHTML {
		t.Errorf("item 0 description = %v, want %q", parsed.Channel.Items[0].Description, wantHTML)
	}
	if parsed.Channel.Items[1].Description != nil {
		t.Errorf("whitespace-only changelog should omit <description>, got %q", *parsed.Channel.Items[1].Description)
	}
	if parsed.Channel.Items[2].Description != nil {
		t.Errorf("empty changelog should omit <description>, got %q", *parsed.Channel.Items[2].Description)
	}

	// Stored release changelog remains untouched plain text/Markdown.
	var stored store.Release
	if err := db.First(&stored, "id = ?", "rel_md").Error; err != nil {
		t.Fatalf("reload release: %v", err)
	}
	if stored.Changelog != mdChangelog {
		t.Errorf("stored changelog mutated: got %q, want %q", stored.Changelog, mdChangelog)
	}
}
