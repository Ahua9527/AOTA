package handlers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/issuereport"
	"github.com/Ahua9527/AOTA/internal/server/middleware"
	"github.com/Ahua9527/AOTA/internal/store"
	"github.com/Ahua9527/AOTA/skills"
)

type mcpCreateProductInput struct {
	Name        string `json:"name" jsonschema:"Product display name"`
	Slug        string `json:"slug,omitempty" jsonschema:"Optional public URL slug"`
	Description string `json:"description,omitempty" jsonschema:"Optional product description"`
}

type mcpProductReceipt struct {
	ID         string `json:"id"`
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Published  bool   `json:"published"`
	AccessMode string `json:"access_mode"`
	PageURL    string `json:"page_url"`
}

type mcpEnsureVariantInput struct {
	Product       string `json:"product" jsonschema:"Product ID or slug"`
	Platform      string `json:"platform" jsonschema:"ios, android, macos, windows, or linux"`
	Arch          string `json:"arch,omitempty"`
	InstallerType string `json:"installer_type,omitempty"`
	Identifier    string `json:"identifier,omitempty"`
	DisplayName   string `json:"display_name,omitempty"`
	MinOS         string `json:"min_os,omitempty"`
}

type mcpVariantOutput struct {
	ID            string `json:"id"`
	ProductID     string `json:"product_id"`
	Platform      string `json:"platform"`
	Identifier    string `json:"identifier,omitempty"`
	DisplayName   string `json:"display_name,omitempty"`
	Arch          string `json:"arch,omitempty"`
	InstallerType string `json:"installer_type,omitempty"`
	MinOS         string `json:"min_os,omitempty"`
	Published     bool   `json:"published"`
	SortOrder     int    `json:"sort_order"`
}

type mcpProductInput struct {
	Product string `json:"product" jsonschema:"Product ID or slug"`
}

type mcpReleaseOutput struct {
	ID                 string    `json:"id"`
	VariantID          string    `json:"variant_id"`
	Version            string    `json:"version"`
	Build              int64     `json:"build"`
	Channel            string    `json:"channel,omitempty"`
	MinOS              string    `json:"min_os,omitempty"`
	Changelog          string    `json:"changelog,omitempty"`
	SparkleEdSignature string    `json:"sparkle_ed_signature,omitempty"`
	DownloadCount      int64     `json:"download_count"`
	SizeBytes          int64     `json:"size_bytes"`
	CreatedAt          time.Time `json:"created_at"`
	PageURL            string    `json:"page_url,omitempty"`
	ReleaseURL         string    `json:"release_url,omitempty"`
	LANOnly            bool      `json:"lan_only,omitempty" jsonschema:"Published through the office cache and still uploading to S3: only office networks can download it until it turns false on its own. Do not upload it again"`
}

type mcpInspectVariant struct {
	mcpVariantOutput
	Releases []mcpReleaseOutput `json:"releases"`
}

type mcpInspectOutput struct {
	Product         mcpProductReceipt      `json:"product"`
	SparkleFeed     SparkleFeedStatus      `json:"sparkle_feed"`
	Variants        []mcpInspectVariant    `json:"variants"`
	DetectedIssues  []mcpDetectedIssueItem `json:"detected_issues,omitempty"`
	IssueReportHint string                 `json:"issue_report_hint,omitempty"`
}

type mcpListProductsInput struct {
	Query     string `json:"q,omitempty" jsonschema:"Optional substring of the product name or slug"`
	Published string `json:"published,omitempty" jsonschema:"Optional filter: true or false"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Page size, 1-200 (default 50)"`
	Offset    int    `json:"offset,omitempty"`
}

type mcpListOutput struct {
	Items []gin.H `json:"items"`
	Total int64   `json:"total"`
}

type mcpUpdateProductInput struct {
	Product        string  `json:"product" jsonschema:"Product ID or slug"`
	Name           string  `json:"name,omitempty"`
	Slug           string  `json:"slug,omitempty" jsonschema:"New public URL slug; must be unused"`
	Description    *string `json:"description,omitempty" jsonschema:"New description; an empty string clears it"`
	RetainReleases *int    `json:"retain_releases,omitempty" jsonschema:"Keep only the newest N releases per variant (0-1000; 0 keeps all). Older releases are deleted after the next upload"`
}

type mcpUpdateVariantInput struct {
	Variant     string `json:"variant" jsonschema:"Variant ID"`
	DisplayName string `json:"display_name,omitempty"`
	MinOS       string `json:"min_os,omitempty"`
	Published   *bool  `json:"published,omitempty" jsonschema:"false hides this variant from the public page"`
	SortOrder   *int   `json:"sort_order,omitempty"`
}

type mcpUpdateReleaseInput struct {
	Release            string  `json:"release" jsonschema:"Release ID"`
	Changelog          *string `json:"changelog,omitempty" jsonschema:"Omit to keep; an empty string clears"`
	Channel            *string `json:"channel,omitempty" jsonschema:"Omit to keep; an empty string clears"`
	MinOS              *string `json:"min_os,omitempty" jsonschema:"Omit to keep; an empty string clears"`
	SparkleEdSignature *string `json:"sparkle_ed_signature,omitempty" jsonschema:"Publisher-provided Base64 Ed25519 Sparkle signature; omit to keep, empty string clears"`
}

type mcpDeleteInput struct {
	Target  string `json:"target" jsonschema:"ID of the resource to delete (a product also accepts its slug)"`
	Confirm string `json:"confirm" jsonschema:"Repeat the resource's exact ID (prd_/var_/rel_...) as returned by aota_inspect_product, only after the user explicitly asked to delete it"`
}

type mcpDeleteOutput struct {
	Deleted string `json:"deleted"`
}

type mcpListEventsInput struct {
	Type      string `json:"type,omitempty" jsonschema:"Event type, such as download or install"`
	VariantID string `json:"variant_id,omitempty"`
	ReleaseID string `json:"release_id,omitempty"`
	From      string `json:"from,omitempty" jsonschema:"Start date YYYY-MM-DD (inclusive)"`
	To        string `json:"to,omitempty" jsonschema:"End date YYYY-MM-DD (inclusive)"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Page size, 1-200 (default 50)"`
	Offset    int    `json:"offset,omitempty"`
}

type mcpListDevicesInput struct {
	VariantID    string `json:"variant_id,omitempty" jsonschema:"Only devices bound to this iOS variant"`
	Query        string `json:"q,omitempty" jsonschema:"Substring of the UDID, device name, model, or OS version"`
	From         string `json:"from,omitempty" jsonschema:"Bound on or after YYYY-MM-DD"`
	To           string `json:"to,omitempty" jsonschema:"Bound on or before YYYY-MM-DD"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Page size, 1-200 (default 50)"`
	Offset       int    `json:"offset,omitempty"`
	Unregistered bool   `json:"unregistered,omitempty" jsonschema:"Only devices awaiting Apple Developer registration"`
}

type mcpUpdateDeviceInput struct {
	DeviceID   string `json:"device_id" jsonschema:"Registered iOS device ID (dev_...)"`
	DeviceName string `json:"device_name" jsonschema:"New local display name in AOTA (1-128 characters, no control characters)"`
}

type mcpDeviceOutput struct {
	ID                string     `json:"id"`
	UDID              string     `json:"udid"`
	DeviceName        string     `json:"device_name"`
	Model             string     `json:"model,omitempty"`
	ModelName         string     `json:"model_name,omitempty"`
	OSVersion         string     `json:"os_version,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	VerifiedAt        *time.Time `json:"verified_at,omitempty"`
	AppleRegistered   bool       `json:"apple_registered"`
	AppleRegisteredAt *time.Time `json:"apple_registered_at,omitempty"`
	AppleDeviceID     string     `json:"apple_device_id,omitempty"`
	ApplePortalSynced *bool      `json:"apple_portal_synced,omitempty"`
	Note              string     `json:"note,omitempty"`
}

type mcpEmptyInput struct{}

type mcpSetProductWebhookInput struct {
	Product string `json:"product" jsonschema:"Product ID or slug"`
	Kind    string `json:"kind" jsonschema:"Notification channel kind: dingtalk or json"`
	URL     string `json:"url,omitempty" jsonschema:"Webhook endpoint URL (http or https). Required on first setup; omit to keep the stored URL on update"`
	Secret  string `json:"secret,omitempty" jsonschema:"Optional DingTalk signing secret (SEC...) or JSON HMAC secret. Omit to keep the stored secret on update"`
}

type mcpDeleteProductWebhookInput struct {
	Product string `json:"product" jsonschema:"Product ID or slug"`
	Confirm string `json:"confirm" jsonschema:"Repeat the product's exact ID (prd_...) as returned by aota_inspect_product, only after the user explicitly asked to remove the webhook"`
}

type mcpSetAdminWebhookInput struct {
	Kind   string `json:"kind" jsonschema:"Notification channel kind: dingtalk or json"`
	URL    string `json:"url,omitempty" jsonschema:"Webhook endpoint URL (http or https). Required on first setup; omit to keep the stored URL on update"`
	Secret string `json:"secret,omitempty" jsonschema:"Optional DingTalk signing secret (SEC...) or JSON HMAC secret. Omit to keep the stored secret on update"`
}

type mcpDeleteAdminWebhookInput struct {
	Confirm string `json:"confirm" jsonschema:"Must exactly equal \"admin-webhook\", only after the user explicitly asked to remove the global admin notification webhook"`
}

type mcpWebhookTestOutput struct {
	Sent bool `json:"sent"`
}

const mcpInstructions = `AOTA distributes app builds. Find products with aota_list_products, then read one with aota_inspect_product.
Binaries cannot be uploaded over MCP: create the product and variant here, upload from the build host with
"aota release upload <file> --variant <id> --json", then verify with aota_inspect_product.
When the build host can reach the office cache, the CLI publishes through it: the release is listed at once with
lan_only true, office networks can install it, and it becomes public by itself when the cache finishes uploading it
to S3. Do not upload such a release again.
Publishing, unpublishing, and deleting change what testers see; do them only when the user asks.
Sharing links: after publishing, updating, re-signing, or inspecting products/releases, share only the install page
URL (<server>/products/<slug> or <server>/products/<slug>?r=<release_id>, returned as page_url / release_url).
Never construct or return /d/<release_id>, /ios/<release_id>/manifest.plist, or itms-services:// direct links.
Public macOS Sparkle feeds (/sparkle/<slug>/appcast.xml) are served only when a product is published with
access_mode "public" and has a published macOS variant. When access_mode is "password" or "link", unauthenticated
appcast.xml intentionally returns HTTP 404 to protect artifacts and metadata: inspect product.access_mode and
sparkle_feed from aota_inspect_product, and read macOS versions, builds, and sparkle_ed_signature values via
authenticated aota_inspect_product or CLI (aota product inspect --json / aota release list --json) instead of
polling public appcast.xml.
Notification webhooks (DingTalk robot or generic JSON) can be configured and tested per product with
aota_get_product_webhook, aota_set_product_webhook, aota_test_product_webhook, and aota_delete_product_webhook,
and (with an admin token) globally for pending iOS UDID alerts with aota_get_admin_webhook, aota_set_admin_webhook,
aota_test_admin_webhook, and aota_delete_admin_webhook. Webhook URLs and secrets are write-only and redacted to host/secret_set.
For UDID intake, poll aota_list_events with type "device.pending" and a recent from/to window, then call
aota_list_devices with unregistered=true to retrieve the pending records. This is the supported read-only
discovery path for an agent such as Muse Bot; the server does not assume a vendor-specific push channel.
Automatic issue detection: when product creation, variant setup, upload, publishing, or re-signing hits an
operational problem, AOTA attaches sanitized issue feedback ([AOTA_DETECTED_ISSUE] or detected_issues on
aota_inspect_product) and records it for aota_list_detected_issues / aota_prepare_issue_report. Explain the
problem to the user and ask whether they want to report it to GitHub Issues. Never call aota_report_issue or
"aota issue report --yes" without explicit user approval; if the user declines, call aota_dismiss_detected_issue.
Read the aota://skill resource for the complete operating rules.`

const releaseWorkflowPrompt = `Publish a new build of the AOTA product %q%s.

1. Call aota_list_products to check whether the product exists; create it with aota_create_product only if it does not.
2. For each build file, call aota_ensure_variant with the platform, architecture, and installer type, and note the returned variant ID.
3. On the build host, upload each file with: aota release upload <file> --variant <variant-id> --json
   (or preview a whole batch with: aota release publish <files...> --product <slug> --dry-run --json).
4. Call aota_inspect_product and confirm every variant has the expected version and build.
   A release with lan_only true is still uploading from the office cache; tell the user that only office networks
   can download it for now, and do not upload it again.
   If any step returns an auto-detected issue ([AOTA_DETECTED_ISSUE], CLI issue_report, or detected_issues), explain
   the failure and ask the user whether they want to report it to GitHub Issues before submitting.
5. Ask the user before calling aota_publish_product; share only the install page URL it returns (<server>/products/<slug>,
   or <server>/products/<slug>?r=<release_id> for a specific release) — never construct or return /d/<release_id> direct links.`

// mcpCreateMu serializes find-or-create so concurrent calls cannot create
// duplicate variants.
var mcpCreateMu sync.Mutex

type mcpPrincipalContextKey struct{}

// WithMCPPrincipal attaches an authenticated Principal to ctx so a shared
// member MCP server created with NewMCPServer(db, cfg, nil) can resolve the
// caller on each request without rebuilding tool schemas per HTTP call.
func WithMCPPrincipal(ctx context.Context, principal *middleware.Principal) context.Context {
	return context.WithValue(ctx, mcpPrincipalContextKey{}, principal)
}

// MCPPrincipalFromContext returns the Principal attached via WithMCPPrincipal.
func MCPPrincipalFromContext(ctx context.Context) (*middleware.Principal, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Value(mcpPrincipalContextKey{}).(*middleware.Principal)
	return p, ok && p != nil
}

// NewMCPServer builds the tool set for one caller. Admin tokens also get the
// device and event tools; personal tokens see only their granted products.
// Passing principal == nil creates a shared member-only server that reads the
// authenticated Principal from each request's context (fail-closed if absent).
func NewMCPServer(db *gorm.DB, cfg *config.Config, principal *middleware.Principal) *mcp.Server {
	t := &mcpProductTools{db: db, cfg: cfg, principal: principal}
	srv := mcp.NewServer(&mcp.Implementation{Name: "aota", Title: "AOTA Distribution", Version: "2"},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}, Instructions: mcpInstructions})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	isDestructive := true
	destructive := &mcp.ToolAnnotations{DestructiveHint: &isDestructive}
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_list_products", Description: "List or search products you can access, with access_mode, Sparkle feed status, variant counts, platforms, downloads, and the latest version.", Annotations: readOnly}, t.list)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_inspect_product", Description: "Inspect a product, including access_mode, public Sparkle appcast availability (sparkle_feed), empty variants, and every release with download counts, channel, changelog, Sparkle EdDSA signatures, and install page links (page_url and release_url).", Annotations: readOnly}, t.inspect)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_create_product", Description: "Create a new unpublished product. An occupied slug receives a numeric suffix; use the returned slug."}, t.create)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_ensure_variant", Description: "Find or create a platform variant keyed by platform, architecture, installer type, and identifier. Use the returned ID to upload an artifact with the AOTA CLI.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.ensureVariant)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_update_product", Description: "Change a product's name, slug, description, or release retention. Omitted fields are kept.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.updateProduct)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_update_variant", Description: "Change a variant's display name, minimum OS, visibility, or sort order. Omitted fields are kept.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.updateVariant)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_update_release", Description: "Change a release's changelog, channel, minimum OS, or publisher-provided Sparkle Ed25519 signature. Omitted fields are kept; an empty string clears a field.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.updateRelease)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_resign_release", Description: "Manually queue an iOS release for re-signing with the latest Ad Hoc provisioning profile (including newly registered devices). Uses the office cache for S3 builds unless no_lan_cache is true.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.resignRelease)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_publish_product", Description: "Make the product's install page public; it lists published variants that have at least one release. Fails when no such variant exists. Call only after the user authorizes it.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.publish)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_unpublish_product", Description: "Hide the product's install page from the public. Releases are kept.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.unpublish)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_delete_product", Description: "Permanently delete a product with all variants, releases, and stored files. Irreversible: call only when the user explicitly asked, and pass the product ID again as confirm.", Annotations: destructive}, t.deleteProduct)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_delete_variant", Description: "Permanently delete a variant with all its releases and stored files. Irreversible: call only when the user explicitly asked, and pass the variant ID again as confirm.", Annotations: destructive}, t.deleteVariant)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_delete_release", Description: "Permanently delete one release and its stored file. Irreversible: call only when the user explicitly asked, and pass the release ID again as confirm.", Annotations: destructive}, t.deleteRelease)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_get_product_webhook", Description: "Inspect a product's notification webhook status (DingTalk or JSON). URL tokens and secrets are never returned; only configured, kind, host, and secret_set.", Annotations: readOnly}, t.getProductWebhook)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_set_product_webhook", Description: "Configure or update a product's DingTalk or JSON notification webhook for release announcements and tester iOS device notices. Omitting url or secret keeps the stored value.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.setProductWebhook)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_test_product_webhook", Description: "Send a test notification to the product's configured webhook using the newest release of each published variant without moving the announcement cursor."}, t.testProductWebhook)
	mcp.AddTool(srv, &mcp.Tool{Name: "aota_delete_product_webhook", Description: "Remove a product's notification webhook and its stored credentials. Call only when the user explicitly asked, and pass the product ID (prd_...) as confirm.", Annotations: destructive}, t.deleteProductWebhook)
	t.registerIssueTools(srv, readOnly)
	if principal != nil && principal.Admin {
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_list_events", Description: "List distribution events (views, downloads, installs), newest first. Results include client IP and user agent.", Annotations: readOnly}, t.listEvents)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_list_devices", Description: "List iOS devices that bound a UDID, newest first, with Apple registration status.", Annotations: readOnly}, t.listDevices)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_update_device", Description: "Rename a registered iOS device's display name in AOTA (reflected in device lists, telemetry, and events). Updates AOTA's local display name only and does not modify the device name in Apple Developer Portal.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.updateDevice)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_get_admin_webhook", Description: "Inspect the global admin notification webhook used for pending iOS UDID registration alerts (DingTalk or JSON). URL tokens and secrets are redacted.", Annotations: readOnly}, t.getAdminWebhook)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_set_admin_webhook", Description: "Configure or update the global admin DingTalk or JSON webhook for pending iOS UDID registration alerts. Omitting url or secret keeps the stored value.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.setAdminWebhook)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_test_admin_webhook", Description: "Send a test pending-device alert to the configured global admin notification webhook."}, t.testAdminWebhook)
		mcp.AddTool(srv, &mcp.Tool{Name: "aota_delete_admin_webhook", Description: "Remove the global admin notification webhook and its stored credentials. Call only when the user explicitly asked, and pass \"admin-webhook\" as confirm.", Annotations: destructive}, t.deleteAdminWebhook)
	}
	srv.AddResource(&mcp.Resource{URI: "aota://skill", Name: "aota-skill", Title: "AOTA Agent Skill", Description: "Operating rules for AOTA agents (SKILL.md)", MIMEType: "text/markdown"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			data, err := fs.ReadFile(skills.FS, "aota/SKILL.md")
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "aota://skill", MIMEType: "text/markdown", Text: string(data)}}}, nil
		})
	srv.AddPrompt(&mcp.Prompt{Name: "aota_release_workflow", Title: "Publish a build", Description: "Step-by-step plan to create, upload, verify, and publish a build with MCP and the AOTA CLI.",
		Arguments: []*mcp.PromptArgument{{Name: "product", Description: "Product name or slug", Required: true}, {Name: "version", Description: "Version being released"}}},
		func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			product := strings.TrimSpace(req.Params.Arguments["product"])
			if product == "" {
				return nil, errors.New("product is required")
			}
			version := ""
			if v := strings.TrimSpace(req.Params.Arguments["version"]); v != "" {
				version = " (version " + v + ")"
			}
			return &mcp.GetPromptResult{Description: "Publish an AOTA build", Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: fmt.Sprintf(releaseWorkflowPrompt, product, version)}},
			}}, nil
		})
	return srv
}

type mcpProductTools struct {
	db        *gorm.DB
	cfg       *config.Config
	principal *middleware.Principal
}

func mcpPage(limit, offset int) (int, int, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 || offset < 0 {
		return 0, 0, errors.New("limit must be 1-200 and offset must not be negative")
	}
	return limit, offset, nil
}

func (t *mcpProductTools) requestPrincipal(ctx context.Context) (*middleware.Principal, error) {
	if t.principal != nil {
		return t.principal, nil
	}
	if p, ok := MCPPrincipalFromContext(ctx); ok {
		return p, nil
	}
	return nil, errors.New("valid AOTA credentials required")
}

func (t *mcpProductTools) requireAdminPrincipal(ctx context.Context) (*middleware.Principal, error) {
	p, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if !p.Admin {
		return nil, errors.New("admin credentials required")
	}
	return p, nil
}

func (t *mcpProductTools) domains() publicDomains { return publicDomainsForRequest(t.db, t.cfg, nil) }

// loadProductVariantsAndReleases loads a product's variants and releases without
// querying provisioning_profiles (which aota_inspect_product does not return).
func loadProductVariantsAndReleases(db *gorm.DB, productID string) ([]store.Variant, map[string][]store.Release, error) {
	var variants []store.Variant
	if err := db.Where("product_id = ?", productID).Order("sort_order asc, created_at asc").Find(&variants).Error; err != nil {
		return nil, nil, err
	}
	byVariant := make(map[string][]store.Release, len(variants))
	if len(variants) == 0 {
		return variants, byVariant, nil
	}
	vids := make([]string, len(variants))
	for i, v := range variants {
		vids[i] = v.ID
	}
	const maxVariantBatch = 90
	for start := 0; start < len(vids); start += maxVariantBatch {
		end := start + maxVariantBatch
		if end > len(vids) {
			end = len(vids)
		}
		var releases []store.Release
		if err := db.Where("variant_id IN ?", vids[start:end]).Order("build desc, created_at desc").Find(&releases).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range releases {
			byVariant[r.VariantID] = append(byVariant[r.VariantID], r)
		}
	}
	return variants, byVariant, nil
}

func (t *mcpProductTools) list(ctx context.Context, _ *mcp.CallToolRequest, in mcpListProductsInput) (*mcp.CallToolResult, mcpListOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	limit, offset, err := mcpPage(in.Limit, in.Offset)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	items, total, err := listAdminProducts(t.db.WithContext(ctx), principal, productListFilter{Query: strings.TrimSpace(in.Query), Published: in.Published, Limit: limit, Offset: offset})
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	primary := t.domains().Primary
	for _, item := range items {
		item["page_url"] = primary + "/products/" + coalesceFirstNonEmpty(item["slug"].(string), item["id"].(string))
		if sf, ok := item["sparkle_feed"].(SparkleFeedStatus); ok && sf.PublicAvailable && strings.HasPrefix(sf.FeedURL, "/") {
			sf.FeedURL = primary + sf.FeedURL
			item["sparkle_feed"] = sf
		}
		delete(item, "icon_url")
	}
	return nil, mcpListOutput{Items: items, Total: total}, nil
}

func (t *mcpProductTools) create(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateProductInput) (*mcp.CallToolResult, mcpProductReceipt, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, mcpProductReceipt{}, errors.New("name is required")
	}
	db := t.db.WithContext(ctx)
	mcpCreateMu.Lock()
	p, err := createAdminProduct(db, adminProductInput{Name: name, Slug: in.Slug, Description: &in.Description}, false, principal.TokenID)
	if err == nil && principal.TokenID != "" {
		if principal.Products == nil {
			principal.Products = map[string]bool{}
		}
		principal.Products[p.ID] = true
	}
	mcpCreateMu.Unlock()
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	return nil, productReceipt(t.domains(), p), nil
}

func (t *mcpProductTools) ensureVariant(ctx context.Context, _ *mcp.CallToolRequest, in mcpEnsureVariantInput) (*mcp.CallToolResult, mcpVariantOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpVariantOutput{}, err
	}
	input := adminVariantInput{
		Platform: strings.ToLower(strings.TrimSpace(in.Platform)), Arch: strings.ToLower(strings.TrimSpace(in.Arch)),
		InstallerType: strings.ToLower(strings.TrimSpace(in.InstallerType)), Identifier: strings.TrimSpace(in.Identifier),
		DisplayName: strings.TrimSpace(in.DisplayName), MinOS: strings.TrimSpace(in.MinOS),
	}
	if !isValidPlatform(input.Platform) {
		return nil, mcpVariantOutput{}, errors.New("platform must be ios, android, macos, windows, or linux")
	}
	var v store.Variant
	mcpCreateMu.Lock()
	defer mcpCreateMu.Unlock()
	err = t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p, err := t.product(tx, principal, in.Product)
		if err != nil {
			return err
		}
		err = tx.Where("product_id = ? AND lower(platform) = ? AND lower(COALESCE(arch, '')) = ? AND lower(COALESCE(installer_type, '')) = ? AND COALESCE(identifier, '') = ?",
			p.ID, input.Platform, input.Arch, input.InstallerType, input.Identifier).
			Order("created_at asc, id asc").First(&v).Error
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		v, err = createAdminVariant(tx, p, input, true)
		return err
	})
	if err != nil {
		return nil, mcpVariantOutput{}, err
	}
	return nil, variantOutput(v), nil
}

func (t *mcpProductTools) inspect(ctx context.Context, _ *mcp.CallToolRequest, in mcpProductInput) (*mcp.CallToolResult, mcpInspectOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpInspectOutput{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, mcpInspectOutput{}, err
	}
	variants, releases, err := loadProductVariantsAndReleases(db, p.ID)
	if err != nil {
		return nil, mcpInspectOutput{}, err
	}
	domains := t.domains()
	out := mcpInspectOutput{
		Product:     productReceipt(domains, p),
		SparkleFeed: productSparkleFeedStatus(p, variants, domains.Primary),
		Variants:    make([]mcpInspectVariant, 0, len(variants)),
	}
	for _, v := range variants {
		item := mcpInspectVariant{mcpVariantOutput: variantOutput(v), Releases: []mcpReleaseOutput{}}
		for _, r := range releases[v.ID] {
			rel := releaseOutput(r)
			rel.ReleaseURL = releasePageURL(domains, p, r.ID)
			item.Releases = append(item.Releases, rel)
		}
		out.Variants = append(out.Variants, item)
	}
	if openIssues, _, listErr := listDetectedIssuesForPrincipal(db, t.cfg, principal, detectedIssueFilter{
		ProductID: p.ID,
		Status:    issuereport.StatusOpen,
		Limit:     10,
		SkipCount: true,
	}); listErr == nil && len(openIssues) > 0 {
		resolvedRepo := issuereport.ResolveRepo(t.cfg.GetGitHubIssueRepo())
		out.DetectedIssues = make([]mcpDetectedIssueItem, 0, len(openIssues))
		for _, rec := range openIssues {
			out.DetectedIssues = append(out.DetectedIssues, detectedIssueItemWithRepo(rec, resolvedRepo))
		}
		out.IssueReportHint = fmt.Sprintf(
			"Detected %d open issue(s) for this product (for example a failed upload, signing, or publish error). Explain the issue(s) to the user and ask whether they want to report them to GitHub (%s) via aota_report_issue / `aota issue report` / github_new_issue_url, or dismiss via aota_dismiss_detected_issue. Never report without explicit user approval.",
			len(openIssues), t.cfg.GetGitHubIssueRepo(),
		)
	}
	return nil, out, nil
}

func (t *mcpProductTools) updateProduct(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateProductInput) (*mcp.CallToolResult, mcpProductReceipt, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	if strings.TrimSpace(in.Name) == "" && in.Slug == "" && in.Description == nil && in.RetainReleases == nil {
		return nil, mcpProductReceipt{}, errors.New("specify at least one of name, slug, description, retain_releases")
	}
	if err := updateProductFields(db, &p, adminProductInput{Name: in.Name, Slug: in.Slug, Description: in.Description, RetainReleases: in.RetainReleases}); err != nil {
		return nil, mcpProductReceipt{}, err
	}
	return nil, productReceipt(t.domains(), p), nil
}

func (t *mcpProductTools) updateVariant(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateVariantInput) (*mcp.CallToolResult, mcpVariantOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpVariantOutput{}, err
	}
	db := t.db.WithContext(ctx)
	v, err := t.variant(db, principal, in.Variant)
	if err != nil {
		return nil, mcpVariantOutput{}, err
	}
	updates := variantFieldUpdates(adminVariantInput{DisplayName: strings.TrimSpace(in.DisplayName), MinOS: strings.TrimSpace(in.MinOS), Published: in.Published, SortOrder: in.SortOrder})
	if len(updates) == 0 {
		return nil, mcpVariantOutput{}, errors.New("specify at least one of display_name, min_os, published, sort_order")
	}
	if err := db.Model(&v).Updates(updates).Error; err != nil {
		return nil, mcpVariantOutput{}, err
	}
	if err := db.Where("id = ?", v.ID).First(&v).Error; err != nil {
		return nil, mcpVariantOutput{}, err
	}
	return nil, variantOutput(v), nil
}

func (t *mcpProductTools) updateRelease(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateReleaseInput) (*mcp.CallToolResult, mcpReleaseOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpReleaseOutput{}, err
	}
	db := t.db.WithContext(ctx)
	r, err := t.release(db, principal, in.Release)
	if err != nil {
		return nil, mcpReleaseOutput{}, err
	}
	updates, err := releaseFieldUpdates(adminReleaseUpdateInput{Changelog: in.Changelog, Channel: in.Channel, MinOS: in.MinOS, SparkleEdSignature: in.SparkleEdSignature})
	if err != nil {
		return nil, mcpReleaseOutput{}, err
	}
	if err := db.Model(&r).Updates(updates).Error; err != nil {
		return nil, mcpReleaseOutput{}, err
	}
	if err := db.Where("id = ?", r.ID).First(&r).Error; err != nil {
		return nil, mcpReleaseOutput{}, err
	}
	rel := releaseOutput(r)
	var p store.Product
	if err := db.Select("products.id, products.slug").
		Joins("INNER JOIN variants ON variants.product_id = products.id").
		Where("variants.id = ?", r.VariantID).First(&p).Error; err == nil {
		domains := t.domains()
		rel.PageURL = productPageURL(domains, p)
		rel.ReleaseURL = releasePageURL(domains, p, r.ID)
	}
	return nil, rel, nil
}

type mcpResignReleaseInput struct {
	Release    string `json:"release" jsonschema:"Release ID (rel_...) of the iOS build to re-sign"`
	NoLANCache bool   `json:"no_lan_cache,omitempty" jsonschema:"Set true to re-sign directly on the server instead of queuing on the office LAN cache"`
}

func (t *mcpProductTools) resignRelease(ctx context.Context, _ *mcp.CallToolRequest, in mcpResignReleaseInput) (*mcp.CallToolResult, ManualResignResult, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, ManualResignResult{}, err
	}
	db := t.db.WithContext(ctx)
	r, err := t.release(db, principal, in.Release)
	if err != nil {
		return nil, ManualResignResult{}, err
	}
	v, err := t.variant(db, principal, r.VariantID)
	if err != nil {
		return nil, ManualResignResult{}, err
	}
	res, err := triggerManualIOSResign(t.db, t.cfg, r, v, in.NoLANCache)
	if err != nil {
		return nil, ManualResignResult{}, err
	}
	attachResignInstallURLs(db, t.domains(), &res)
	return nil, res, nil
}

func (t *mcpProductTools) publish(ctx context.Context, _ *mcp.CallToolRequest, in mcpProductInput) (*mcp.CallToolResult, mcpProductReceipt, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	var installable int64
	if err := db.Model(&store.Release{}).Joins("INNER JOIN variants ON variants.id = releases.variant_id").
		Where("variants.product_id = ? AND variants.published = ?", p.ID, true).Count(&installable).Error; err != nil {
		return nil, mcpProductReceipt{}, err
	}
	if installable == 0 {
		return nil, mcpProductReceipt{}, errors.New("product has no published variant with a release; upload a build before publishing")
	}
	return t.setPublished(db, p, true)
}

func (t *mcpProductTools) unpublish(ctx context.Context, _ *mcp.CallToolRequest, in mcpProductInput) (*mcp.CallToolResult, mcpProductReceipt, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, mcpProductReceipt{}, err
	}
	return t.setPublished(db, p, false)
}

func (t *mcpProductTools) setPublished(db *gorm.DB, p store.Product, published bool) (*mcp.CallToolResult, mcpProductReceipt, error) {
	if p.Published != published {
		if err := updateAdminProduct(db, &p, map[string]any{"published": published}); err != nil {
			return nil, mcpProductReceipt{}, err
		}
	}
	return nil, productReceipt(t.domains(), p), nil
}

func checkConfirm(id, confirm string) error {
	if strings.TrimSpace(confirm) != id {
		return fmt.Errorf("confirm must exactly equal the resource ID %q; ask the user before deleting", id)
	}
	return nil
}

func (t *mcpProductTools) deleteProduct(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteInput) (*mcp.CallToolResult, mcpDeleteOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Target)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := checkConfirm(p.ID, in.Confirm); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := deleteProductCascade(db, p); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	return nil, mcpDeleteOutput{Deleted: p.ID}, nil
}

func (t *mcpProductTools) deleteVariant(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteInput) (*mcp.CallToolResult, mcpDeleteOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	db := t.db.WithContext(ctx)
	v, err := t.variant(db, principal, in.Target)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := checkConfirm(v.ID, in.Confirm); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := deleteVariantCascade(db, v); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	return nil, mcpDeleteOutput{Deleted: v.ID}, nil
}

func (t *mcpProductTools) deleteRelease(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteInput) (*mcp.CallToolResult, mcpDeleteOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	db := t.db.WithContext(ctx)
	r, err := t.release(db, principal, in.Target)
	if err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := checkConfirm(r.ID, in.Confirm); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	if err := deleteReleaseCascade(db, r); err != nil {
		return nil, mcpDeleteOutput{}, err
	}
	return nil, mcpDeleteOutput{Deleted: r.ID}, nil
}

func (t *mcpProductTools) listEvents(ctx context.Context, _ *mcp.CallToolRequest, in mcpListEventsInput) (*mcp.CallToolResult, mcpListOutput, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, mcpListOutput{}, err
	}
	limit, offset, err := mcpPage(in.Limit, in.Offset)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	items, total, err := listEvents(t.db.WithContext(ctx), eventFilter{VariantID: in.VariantID, ReleaseID: in.ReleaseID, Type: in.Type, From: in.From, To: in.To}, limit, offset)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	return nil, mcpListOutput{Items: items, Total: total}, nil
}

func (t *mcpProductTools) listDevices(ctx context.Context, _ *mcp.CallToolRequest, in mcpListDevicesInput) (*mcp.CallToolResult, mcpListOutput, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, mcpListOutput{}, err
	}
	limit, offset, err := mcpPage(in.Limit, in.Offset)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	items, total, err := listIOSDevices(t.db.WithContext(ctx), deviceFilter{VariantID: in.VariantID, Query: in.Query, From: in.From, To: in.To, Unregistered: in.Unregistered}, limit, offset)
	if err != nil {
		return nil, mcpListOutput{}, err
	}
	return nil, mcpListOutput{Items: items, Total: total}, nil
}

func (t *mcpProductTools) updateDevice(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateDeviceInput) (*mcp.CallToolResult, mcpDeviceOutput, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, mcpDeviceOutput{}, err
	}
	dev, err := renameIOSDeviceByID(t.db.WithContext(ctx), in.DeviceID, in.DeviceName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, mcpDeviceOutput{}, errors.New("device not found")
		}
		return nil, mcpDeviceOutput{}, err
	}
	out := mcpDeviceOutput{
		ID:                dev.ID,
		UDID:              dev.UDID,
		DeviceName:        dev.DeviceName,
		Model:             dev.Model,
		ModelName:         apple.ModelName(dev.Model),
		OSVersion:         dev.OSVersion,
		CreatedAt:         dev.CreatedAt,
		VerifiedAt:        dev.VerifiedAt,
		AppleRegistered:   dev.AppleRegistered,
		AppleRegisteredAt: dev.AppleRegisteredAt,
		AppleDeviceID:     dev.AppleDeviceID,
	}
	if dev.AppleDeviceID != "" || dev.AppleRegistered {
		synced := false
		out.ApplePortalSynced = &synced
		out.Note = applePortalNameSyncNote
	}
	return nil, out, nil
}

func (t *mcpProductTools) getProductWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpProductInput) (*mcp.CallToolResult, productWebhookView, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	view, err := getProductWebhook(db, p.ID)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

func (t *mcpProductTools) setProductWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpSetProductWebhookInput) (*mcp.CallToolResult, productWebhookView, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	view, err := putProductWebhook(db, p.ID, in.Kind, in.URL, in.Secret)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

func (t *mcpProductTools) testProductWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpProductInput) (*mcp.CallToolResult, mcpWebhookTestOutput, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, mcpWebhookTestOutput{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, mcpWebhookTestOutput{}, err
	}
	if err := testProductWebhook(ctx, db, t.cfg, p); err != nil {
		return nil, mcpWebhookTestOutput{}, err
	}
	return nil, mcpWebhookTestOutput{Sent: true}, nil
}

func (t *mcpProductTools) deleteProductWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteProductWebhookInput) (*mcp.CallToolResult, productWebhookView, error) {
	principal, err := t.requestPrincipal(ctx)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	db := t.db.WithContext(ctx)
	p, err := t.product(db, principal, in.Product)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	if err := checkConfirm(p.ID, in.Confirm); err != nil {
		return nil, productWebhookView{}, err
	}
	view, err := deleteProductWebhook(db, p.ID)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

func (t *mcpProductTools) getAdminWebhook(ctx context.Context, _ *mcp.CallToolRequest, _ mcpEmptyInput) (*mcp.CallToolResult, productWebhookView, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, productWebhookView{}, err
	}
	view, err := getAdminWebhook(t.db.WithContext(ctx))
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

func (t *mcpProductTools) setAdminWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpSetAdminWebhookInput) (*mcp.CallToolResult, productWebhookView, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, productWebhookView{}, err
	}
	view, err := putAdminWebhook(t.db.WithContext(ctx), in.Kind, in.URL, in.Secret)
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

func (t *mcpProductTools) testAdminWebhook(ctx context.Context, _ *mcp.CallToolRequest, _ mcpEmptyInput) (*mcp.CallToolResult, mcpWebhookTestOutput, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, mcpWebhookTestOutput{}, err
	}
	if err := testAdminWebhook(ctx, t.db.WithContext(ctx), t.cfg); err != nil {
		return nil, mcpWebhookTestOutput{}, err
	}
	return nil, mcpWebhookTestOutput{Sent: true}, nil
}

func (t *mcpProductTools) deleteAdminWebhook(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteAdminWebhookInput) (*mcp.CallToolResult, productWebhookView, error) {
	if _, err := t.requireAdminPrincipal(ctx); err != nil {
		return nil, productWebhookView{}, err
	}
	if strings.TrimSpace(in.Confirm) != "admin-webhook" {
		return nil, productWebhookView{}, errors.New(`confirm must exactly equal "admin-webhook"; ask the user before deleting`)
	}
	view, err := deleteAdminWebhook(t.db.WithContext(ctx))
	if err != nil {
		return nil, productWebhookView{}, err
	}
	return nil, view, nil
}

// product finds a product the caller may access. Inaccessible products are
// reported as not found so their existence is not revealed.
func (t *mcpProductTools) product(db *gorm.DB, principal *middleware.Principal, key string) (store.Product, error) {
	if principal == nil {
		return store.Product{}, errors.New("valid AOTA credentials required")
	}
	if strings.TrimSpace(key) == "" {
		return store.Product{}, errors.New("product ID or slug is required")
	}
	p, err := findAdminProduct(db, key)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !principal.CanAccessProduct(p.ID)) {
		return store.Product{}, errors.New("product not found")
	}
	return p, err
}

func (t *mcpProductTools) variant(db *gorm.DB, principal *middleware.Principal, id string) (store.Variant, error) {
	if principal == nil {
		return store.Variant{}, errors.New("valid AOTA credentials required")
	}
	var v store.Variant
	err := db.Where("id = ?", strings.TrimSpace(id)).First(&v).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !principal.CanAccessProduct(v.ProductID)) {
		return store.Variant{}, errors.New("variant not found")
	}
	return v, err
}

func (t *mcpProductTools) release(db *gorm.DB, principal *middleware.Principal, id string) (store.Release, error) {
	if principal == nil {
		return store.Release{}, errors.New("valid AOTA credentials required")
	}
	var r store.Release
	if err := db.Where("id = ?", strings.TrimSpace(id)).First(&r).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return store.Release{}, errors.New("release not found")
		}
		return store.Release{}, err
	}
	if _, err := t.variant(db, principal, r.VariantID); err != nil {
		return store.Release{}, errors.New("release not found")
	}
	return r, nil
}

func productReceipt(domains publicDomains, p store.Product) mcpProductReceipt {
	return mcpProductReceipt{
		ID:         p.ID,
		Slug:       p.Slug,
		Name:       p.Name,
		Published:  p.Published,
		AccessMode: productAccessMode(p),
		PageURL:    productPageURL(domains, p),
	}
}

func variantOutput(v store.Variant) mcpVariantOutput {
	return mcpVariantOutput{
		ID: v.ID, ProductID: v.ProductID, Platform: v.Platform, Identifier: v.Identifier,
		DisplayName: v.DisplayName, Arch: v.Arch, InstallerType: v.InstallerType, MinOS: v.MinOS, Published: v.Published, SortOrder: v.SortOrder,
	}
}

func releaseOutput(r store.Release) mcpReleaseOutput {
	return mcpReleaseOutput{
		ID: r.ID, VariantID: r.VariantID, Version: r.Version, Build: r.Build, Channel: r.Channel, MinOS: r.MinOS,
		Changelog: r.Changelog, SparkleEdSignature: r.SparkleEdSignature, DownloadCount: r.DownloadCount, SizeBytes: r.SizeBytes, CreatedAt: r.CreatedAt, LANOnly: r.LANOnly,
	}
}
