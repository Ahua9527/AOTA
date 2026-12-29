package cli

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/Ahua9527/AOTA/internal/client"
)

func structJSONFields(t reflect.Type) []map[string]any {
	fields := make([]map[string]any, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, rest, _ := strings.Cut(tag, ",")
		fields = append(fields, map[string]any{"name": name, "type": f.Type.String(), "required": rest != "omitempty"})
	}
	return fields
}

func (a *App) runSchema(_ []string) error {
	if a.Global.Help {
		fmt.Fprint(a.Stdout, "Usage: aota schema\n\nOutputs a machine-readable JSON schema of CLI commands, flags, exit codes, artifact rules, and manifest fields.\n")
		return nil
	}
	a.writeJSON(map[string]any{
		"name": "aota", "version": a.Version, "commit": a.Commit,
		"config_precedence": []string{
			"cli_flags (--server/--url, --token, --upload-server, --profile, --config)",
			"env (AOTA_SERVER/AOTA_URL, AOTA_TOKEN, AOTA_UPLOAD_URL, AOTA_PROFILE, AOTA_CONFIG)",
			"profile (~/.config/aota/config.json, 0600)",
		},
		"global_flags_note":    "Global flags may appear anywhere before '--'.",
		"upload_routing":       "Uploads try the office cache the server names first (when reachable from this machine and the variant is not signed on the server), then direct S3 upload, then the server. A release published through the cache has lan_only=true: office networks can install it at once, and it becomes public when the cache finishes uploading it to S3. After the cache accepted a file, errors are final. When the server reports upload_receipts, each upload carries a request key saved on this machine until the upload is confirmed (a batch publish: until the whole command, including --public, is): after an error, run the same command again; it reports the release already recorded instead of uploading it twice. --idempotency-key sets the key yourself (CI); release publish extends it per artifact path within the batch. Against an older server, check the product before uploading again; an upload whose key is still saved is refused there (UNCONFIRMED_UPLOAD). --no-lan-cache skips the cache.",
		"issue_detection":      "When upload, publish, product/variant creation, or re-sign commands fail with an operational error, the CLI automatically saves a sanitized diagnostic draft under detected-issues/ and attaches issue_report to error output. Agents should explain the issue and ask the user before running `aota issue report <id> --yes` (which submits via GITHUB_TOKEN/GH_TOKEN, local gh CLI, or returns a pre-filled GitHub new-issue URL). Set AOTA_DISABLE_ISSUE_DETECTION=1 to disable.",
		"artifact_flag_syntax": "--artifact <platform>[:<arch>[:<installer_type>]]=<file_path>",
		"artifact_detection":   ArtifactDetectionRules(),
		"manifest_schema": map[string]any{
			"fields":          structJSONFields(reflect.TypeOf(ReleaseManifest{})),
			"artifact_fields": structJSONFields(reflect.TypeOf(ManifestArtifact{})),
			"path_resolution": "Relative artifact file paths resolve relative to the manifest file directory; CLI flags override manifest defaults.",
		},
		"global_flags": []map[string]any{
			{"name": "--json", "short": "-j", "type": "bool", "description": "Emit deterministic JSON envelope {\"ok\": true, \"data\": ...}"},
			{"name": "--server", "alias": "--url", "env": "AOTA_SERVER|AOTA_URL", "type": "string", "description": "AOTA server base URL"},
			{"name": "--token", "env": "AOTA_TOKEN", "type": "string", "description": "Admin or personal (ffp_...) auth token"},
			{"name": "--upload-server", "env": "AOTA_UPLOAD_URL", "type": "string", "description": "Separate upload domain override"},
			{"name": "--profile", "env": "AOTA_PROFILE", "type": "string", "description": "Named profile from ~/.config/aota/config.json"},
			{"name": "--config", "env": "AOTA_CONFIG", "type": "string", "description": "Path to CLI config file"},
			{"name": "--quiet", "short": "-q", "type": "bool", "description": "Suppress upload progress output"},
			{"name": "--help", "short": "-h", "type": "bool", "description": "Show command help"},
		},
		"exit_codes": map[string]int{
			"ok": client.ExitOK, "general_error": client.ExitGeneral, "invalid_usage": client.ExitUsage,
			"auth_error": client.ExitAuth, "not_found": client.ExitNotFound, "server_error": client.ExitServer, "partial_failure": client.ExitPartial,
		},
		"commands": []map[string]any{
			{"path": "doctor", "description": "Check CLI config, server health, token scope, storage, and Apple API"},
			{"path": "version", "description": "Print version and commit info"},
			{"path": "schema", "description": "Output machine-readable CLI schema"},
			{"path": "help [command]", "description": "Show command help"},
			{"path": "auth login", "description": "Save and verify server URL + token profile", "flags": []string{"--server", "--token", "--token-stdin", "--token-file", "--upload-server", "--profile", "--no-verify", "--no-activate"}},
			{"path": "auth status", "description": "Show effective profile, sources, server health, and token scope"},
			{"path": "auth profiles", "description": "List saved profiles"},
			{"path": "auth use <profile>", "description": "Switch active profile"},
			{"path": "auth logout", "description": "Remove saved profile", "flags": []string{"--profile"}},
			{"path": "product list", "description": "List products", "flags": []string{"--q", "--published", "--limit", "--offset"}},
			{"path": "product get <id|slug>", "description": "Inspect product details (aliases: inspect, show), including access_mode, public Sparkle feed status, variants, and releases"},
			{"path": "product create", "description": "Create product", "flags": []string{"--name", "--slug", "--description", "--published", "--if-not-exists"}},
			{"path": "product update <id|slug>", "description": "Update product metadata", "flags": []string{"--name", "--slug", "--description", "--published"}},
			{"path": "product icon <id|slug>", "description": "Upload a custom product icon (--file) or re-extract from an existing release (--refresh)", "flags": []string{"--file", "--refresh", "--release", "--variant"}},
			{"path": "product publish <id|slug>", "description": "Publish product publicly"},
			{"path": "product unpublish <id|slug>", "description": "Unpublish product"},
			{"path": "product delete <id|slug>", "description": "Delete product and all variants/releases", "flags": []string{"--yes", "--force"}},
			{"path": "variant list [product]", "description": "List variants"},
			{"path": "variant create <product>", "description": "Create platform variant", "flags": []string{"--platform", "--arch", "--installer-type", "--identifier", "--name", "--min-os", "--sort-order", "--published"}},
			{"path": "variant ensure <product>", "description": "Idempotently find or create matching variant", "flags": []string{"--platform", "--arch", "--installer-type", "--identifier", "--name", "--min-os", "--sort-order", "--published"}},
			{"path": "variant update <variant-id>", "description": "Update variant", "flags": []string{"--platform", "--arch", "--installer-type", "--identifier", "--name", "--min-os", "--sort-order", "--published"}},
			{"path": "variant stats <variant-id>", "description": "Get download stats and releases for variant"},
			{"path": "variant delete <variant-id>", "description": "Delete variant and releases", "flags": []string{"--yes", "--force"}},
			{"path": "release list <product>", "description": "List releases for product", "flags": []string{"--platform", "--variant"}},
			{"path": "release parse <file>", "description": "Inspect package metadata", "flags": []string{"--local"}},
			{"path": "release upload <file>", "description": "Upload single artifact", "flags": []string{"--variant", "--product", "--platform", "--arch", "--installer-type", "--create-missing", "--version", "--build", "--channel", "--min-os", "--changelog", "--changelog-file", "--sparkle-ed-signature", "--no-smart", "--dry-run", "--no-lan-cache", "--update-icon", "--idempotency-key"}},
			{"path": "release publish [files...]", "description": "Multi-platform batch publish with auto-detection, auto-provisioning, and dry-run", "flags": []string{"--product", "--product-name", "--description", "--version", "--build", "--channel", "--min-os", "--changelog", "--changelog-file", "--sparkle-ed-signature", "--artifact", "--dir", "--manifest", "--create-missing", "--public", "--no-smart", "--dry-run", "--no-lan-cache", "--update-icon", "--idempotency-key"}},
			{"path": "release update <release-id>", "description": "Update release changelog, channel, min OS, or Sparkle EdDSA signature (omitted fields unchanged; empty value clears)", "flags": []string{"--changelog", "--changelog-file", "--channel", "--min-os", "--sparkle-ed-signature"}},
			{"path": "release resign [<release-id>]", "description": "Manually queue an iOS release for re-signing with the latest Ad Hoc profile (specify <release-id>, --variant, or --product)", "flags": []string{"--variant", "--product", "--no-lan-cache", "--wait", "--timeout"}},
			{"path": "release delete <release-id>", "description": "Delete release", "flags": []string{"--yes", "--force"}},
			{"path": "device list", "description": "List bound iOS devices", "flags": []string{"--variant", "--q", "--from", "--to", "--unregistered", "--limit", "--offset"}},
			{"path": "device rename <device-id> <new-name>", "description": "Rename a registered iOS device's local display name in AOTA (does not modify Apple Developer Portal)", "flags": []string{"--name"}},
			{"path": "device register [ids...]", "description": "Register iOS devices to Apple Developer Portal", "flags": []string{"--all-unregistered", "--variant"}},
			{"path": "device apple-status", "description": "Test Apple Developer API status"},
			{"path": "device apple-list", "description": "List Apple Developer Portal devices"},
			{"path": "device export", "description": "Export iOS devices CSV", "flags": []string{"--out", "--variant", "--from", "--to"}},
			{"path": "event list", "description": "List distribution events", "flags": []string{"--type", "--product", "--variant", "--release", "--session", "--device", "--status", "--error-code", "--from", "--to", "--limit", "--offset"}},
			{"path": "event export", "description": "Export events, releases, or devices CSV", "flags": []string{"--kind", "--out", "--type", "--variant", "--release", "--from", "--to"}},
			{"path": "telemetry funnel", "description": "Inspect end-to-end install funnel conversion rates and stage latencies", "flags": []string{"--product", "--variant", "--release", "--platform", "--days", "--from", "--to"}},
			{"path": "telemetry issues", "description": "Inspect install blockers, registration/signing failures, retries, and user issue feedback", "flags": []string{"--product", "--variant", "--release", "--platform", "--days", "--from", "--to"}},
			{"path": "telemetry delivery", "description": "Inspect upload channels, storage destinations (S3 vs LAN cache vs local), available download sources, and actual download channel breakdown", "flags": []string{"--product", "--variant", "--release", "--platform", "--days", "--from", "--to"}},
			{"path": "telemetry trace", "description": "Replay the chronological install timeline for a browser session, device ID, or UDID", "flags": []string{"--session", "--device", "--udid", "--limit"}},
			{"path": "settings get", "description": "Get system settings (secrets redacted)"},
			{"path": "settings set", "description": "Update system settings (merges partial fields)", "flags": []string{"--primary-domain", "--secondary-domains", "--organization", "--storage-type", "--upload-domain", "--s3-endpoint", "--s3-bucket", "--s3-access-key", "--s3-secret-key", "--s3-public-url", "--apple-key-id", "--apple-issuer-id", "--apple-team-id", "--apple-private-key-file"}},
			{"path": "token list", "description": "List personal access tokens and their products (admin token only)"},
			{"path": "token create", "description": "Create a personal token for one person; the plaintext is printed, and admins can copy it again in the admin console when the server has AOTA_SECRET_KEY. The token fully controls its products, may create products (auto-granted), and works for CLI, REST, and MCP", "flags": []string{"--name", "--products"}},
			{"path": "token update <token-id>", "description": "Rename a token or replace its products (--products \"\" removes all)", "flags": []string{"--name", "--products"}},
			{"path": "token rotate <token-id>", "description": "Replace a token's secret, keeping its name and products; the new plaintext is printed and the old token stops working at once", "flags": []string{"--yes"}},
			{"path": "token delete <token-id>", "description": "Revoke a personal token immediately", "flags": []string{"--yes", "--force"}},
			{"path": "webhook get [<product>]", "description": "Inspect notification webhook config (DingTalk or JSON) for a product or global admin UDID alerts (--admin); secrets and URL tokens are redacted", "flags": []string{"--admin"}},
			{"path": "webhook set [<product>]", "description": "Configure or update a DingTalk or JSON notification webhook for a product or global admin UDID alerts (--admin). Use --webhook-url-file / --secret-file to avoid putting secrets on the command line", "flags": []string{"--admin", "--kind", "--webhook-url", "--webhook-url-file", "--secret", "--secret-file"}},
			{"path": "webhook test [<product>]", "description": "Send a test notification to the configured product or admin webhook", "flags": []string{"--admin"}},
			{"path": "webhook delete [<product>]", "description": "Remove a product or admin notification webhook and its stored credentials", "flags": []string{"--admin", "--yes", "--force"}},
			{"path": "issue list", "description": "List issues automatically detected during upload, publish, product creation, or re-signing", "flags": []string{"--status", "--limit", "--include-server", "--product", "--repo"}},
			{"path": "issue show [<issue-id>]", "description": "Preview the sanitized GitHub issue draft and pre-filled web URL for a detected issue", "flags": []string{"--repo"}},
			{"path": "issue report [<issue-id>]", "description": "Report a sanitized detected or ad-hoc issue to GitHub Issues after explicit user approval (--yes required unless --dry-run or --method url)", "flags": []string{"--yes", "--force", "--dry-run", "--method", "--title", "--note", "--labels", "--repo", "--github-token-file", "--operation", "--summary", "--details"}},
			{"path": "issue dismiss (<issue-id> | --all)", "description": "Dismiss an auto-detected issue when the user declines reporting it", "flags": []string{"--all"}},
			{"path": "skill print", "description": "Print embedded AOTA Agent SKILL.md", "flags": []string{"--file"}},
			{"path": "skill install", "description": "Install embedded AOTA Agent Skill", "flags": []string{"--target", "--dir", "--force"}},
			{"path": "update", "description": "Upgrade the aota CLI from GitHub Releases (with SHA-256 verification) and refresh installed Agent skills", "flags": []string{"--version", "--check", "--force", "--skip-skill", "--skill-target", "--skill-dir", "--repo"}},
		},
	})
	return nil
}
