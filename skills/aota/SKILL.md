---
name: aota
description: Complete onboarding and operating guide for AI Agents using AOTA (multi-platform app distribution). Follow the One-Shot Setup section to automatically install the CLI, install this Skill, authenticate, and configure Remote MCP (/mcp) in a single flow; then use MCP for product/release management and the aota CLI on build hosts to upload binaries.
---

# AOTA Agent Guide

AOTA splits automation across two surfaces:
- **Remote MCP (`/mcp`)** — Streamable HTTP endpoint for creating/inspecting products and variants, updating metadata, configuring/testing DingTalk & JSON notification webhooks, publishing/unpublishing, deleting with confirmation, automatic issue detection & user-confirmed GitHub issue reporting, and (with admin tokens) managing the global admin UDID webhook, renaming registered iOS devices (`aota_update_device`), and listing iOS devices and events. **Binaries cannot be sent over MCP.**
- **Standalone CLI (`aota`)** — Run on the build machine to parse and upload installers, run multi-platform batch publishes, update or refresh product icons (`aota product icon`), trigger manual iOS re-signing (`aota release resign`), configure/test webhooks (`aota webhook`), review/report auto-detected issues (`aota issue`), verify connectivity, self-upgrade (`aota update`), and run admin tasks (`device`, `settings`, `token`).

## 0. One-Shot Setup Flow (CLI + Skill + Login + Remote MCP)

When a user asks you to connect or set up AOTA, complete **all 4 steps below in one seamless flow** without asking the user to manually pick an OS/architecture or run separate install steps:

### Step 1: Ask the User for Server URL and Token
- Before running setup commands, ask the user for the two missing values (if not already provided):
  1. **AOTA Server URL** (e.g., `https://ota.example.com`)
  2. **AOTA Token** — **both personal tokens (`ffp_...`) and arbitrary-format admin tokens work identically across the CLI (`aota`), REST API, and Remote MCP (`/mcp`).**
- **Keep secrets out of chat, prompts, and command history.** If your host supports a secure secret prompt (such as `request_secret`), collect the token through it instead of plain chat (use file delivery for CLI login and `secretRef` for MCP headers when supported); otherwise ask the user to export `AOTA_TOKEN` or supply it once. Never echo the token back.

### Step 2: Auto-Install `aota` CLI, Install Skill, and Log In (Auto OS/Arch)
Run the platform installer — it automatically detects OS (`darwin`/`linux`/`windows`) and CPU architecture (`arm64`/`amd64`), downloads the matching archive from [GitHub Releases](https://github.com/Ahua9527/AOTA/releases/latest), verifies its SHA-256 against `SHA256SUMS`, installs `aota`, installs this Skill into all detected agent directories (`aota skill install --target auto --force`), and (when `AOTA_SERVER` and `AOTA_TOKEN` are set in the process environment) signs in via stdin and runs `aota doctor --json`:

- **macOS / Linux**:
  ```sh
  curl -fsSL https://github.com/Ahua9527/AOTA/releases/latest/download/install.sh | sh
  ```
- **Windows (PowerShell)**:
  ```powershell
  irm https://github.com/Ahua9527/AOTA/releases/latest/download/install.ps1 | iex
  ```

If `AOTA_SERVER` / `AOTA_TOKEN` were not passed in the environment during install, sign in afterwards from a secret file or stdin (never pass the raw token as a CLI flag, never hand-write `~/.config/aota/config.json`, and do not assume `export` persists across separate shell calls):
```sh
# Preferred when your host delivered the token to a file (e.g. request_secret delivery="file"):
aota auth login --server "$AOTA_SERVER" --token-file "$SECRET_FILE"
# Or via stdin redirection / pipe in the same command:
aota auth login --server "$AOTA_SERVER" --token-stdin < "$SECRET_FILE"
printf '%s' "$AOTA_TOKEN" | aota auth login --server "$AOTA_SERVER" --token-stdin
```

*(Fallback manual downloads if needed: `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-<darwin|linux>-<arm64|amd64>.tar.gz`, `aota-windows-<amd64|arm64>.zip`, `aota-skill.zip`, and `SHA256SUMS`.)*

### Step 3: Register Remote MCP (`/mcp`) for Your Current Agent Host
Configure Streamable HTTP MCP pointing to `<AOTA_SERVER>/mcp` with header `Authorization: Bearer <token>`:

- **T3 Code**: Call `t3_mcp_server_update` with `name: "aota"`, `server: { enabled: true, url: "<AOTA_SERVER>/mcp", headers: { Authorization: { secretRef: "<ref>", prefix: "Bearer " } } }` (or `"Bearer ${AOTA_TOKEN}"` / stored secret — never edit `settings.json` directly).
- **Claude Code**:
  ```sh
  claude mcp add --transport http aota "${AOTA_SERVER%/}/mcp" --header "Authorization: Bearer ${AOTA_TOKEN}"
  ```
- **Codex**: Add to `~/.codex/config.toml`:
  ```toml
  [mcp_servers.aota]
  url = "https://<your-aota-domain>/mcp"
  bearer_token_env_var = "AOTA_TOKEN"
  ```
- **Cursor / Generic MCP JSON** (`~/.cursor/mcp.json` or `.mcp.json`):
  ```json
  {
    "mcpServers": {
      "aota": {
        "url": "https://<your-aota-domain>/mcp",
        "headers": { "Authorization": "Bearer <token>" }
      }
    }
  }
  ```

### Step 4: Verify End-to-End
1. Run `aota doctor --json` and confirm `config.server`, `config.token`, `server.healthz`, and `auth.whoami` are all `ok: true`.
2. If MCP is already loaded in this session, call `aota_list_products` (otherwise note that MCP tools activate in the next session/reload).
3. Report concise status to the user (CLI version, skill path(s), token scope, server health, and MCP registration) without printing any secret.

**Auth troubleshooting:**
- If `aota doctor --json` fails `config.token`, the CLI received an **empty** token — it **never** rejects a token by format. Check that you ran `aota auth login` (not a hand-edited `config.json`), used `AOTA_TOKEN` (not `AOTA_ADMIN_TOKEN`), and that your secret file/variable is non-empty (e.g. `wc -c < "$SECRET_FILE"` — never print the secret).
- If `/mcp` returns `401`, verify the request sends `Authorization: Bearer <token>` (or `X-Auth-Token: <token>`) and that the shell or MCP host actually interpolated a non-empty token.

---

## 1. Live Discovery & Schemas

Always inspect live schemas instead of guessing flags or payloads:
- **CLI contract**: Run `aota schema` for the authoritative JSON catalog of commands, flags, exit codes (`0` OK, `1` general error, `2` usage, `3` auth, `4` not found, `5` server error, `6` partial failure), artifact detection extensions, and release manifest fields.
- **MCP tools & skill**: Inspect `tools/list` on `/mcp`, or read the `aota://skill` resource (`aota skill print` in CLI).

## 2. Token Scope & Permissions

- **Verify active credentials before operating**: Run `aota auth status --json` or `aota doctor --json`.
- **Personal token (`ffp_...`)**: Sees and fully controls only its assigned products and products it creates (unassigned products return `not found`). Works across MCP, CLI, REST API, and `/admin`.
- **Admin token**: Required for system settings, global admin UDID notification webhook (`webhook * --admin`, `aota_*_admin_webhook`), bound iOS devices (`device *`, `aota_list_devices`, `aota_update_device`), distribution events (`event *`, `aota_list_events`), install telemetry & traces (`telemetry funnel|issues|delivery|trace`), Apple Developer registration, and personal token management (`token *`). Never print a secret returned by `aota token create` except once to the person it belongs to.

To discover new UDID submissions, poll `aota_list_events` with `type: "device.pending"` and then read the matching pending records with `aota_list_devices` and `unregistered: true`. The CLI equivalent is `aota device list --unregistered`. This polling contract works with Muse Bot without depending on a vendor-specific push channel.

## 3. MCP Tools Quick Reference

| Action | Tool | Notes |
| :--- | :--- | :--- |
| Find products | `aota_list_products` | Supports `q`, `published`, `limit`, `offset`; includes `access_mode` and `sparkle_feed` summary |
| Inspect product | `aota_inspect_product` | Returns `product.access_mode`, `sparkle_feed` status, variants, releases, install page URLs (`page_url` and per-release `release_url`), `sparkle_ed_signature`, and `lan_only` status |
| Create product | `aota_create_product` | Creates unpublished product (`prd_...`) |
| Update product | `aota_update_product` | Name, slug, description, `retain_releases` |
| Ensure variant | `aota_ensure_variant` | Idempotently finds or creates platform/arch/installer variant (`var_...`) |
| Update variant | `aota_update_variant` | Display name, `min_os`, `published`, `sort_order` |
| Update release | `aota_update_release` | Changelog, channel, `min_os`, `sparkle_ed_signature` (omitted unchanged; empty clears) |
| Re-sign iOS release | `aota_resign_release` | Manually queue an iOS release to re-sign with the latest Ad Hoc profile |
| Publish / unpublish | `aota_publish_product`, `aota_unpublish_product` | Refuses publish if no published variant has a release |
| Delete resources | `aota_delete_product`, `aota_delete_variant`, `aota_delete_release` | Requires `confirm` repeating the exact `prd_`/`var_`/`rel_` ID |
| Product webhook | `aota_get_product_webhook`, `aota_set_product_webhook`, `aota_test_product_webhook`, `aota_delete_product_webhook` | Configure/test/remove per-product DingTalk or JSON notifications; delete requires `confirm` == exact `prd_...` ID |
| Admin webhook | `aota_get_admin_webhook`, `aota_set_admin_webhook`, `aota_test_admin_webhook`, `aota_delete_admin_webhook` | Admin token required; global DingTalk/JSON webhook for pending iOS UDID alerts; delete requires `confirm` == `"admin-webhook"` |
| Detected issues | `aota_list_detected_issues`, `aota_prepare_issue_report`, `aota_report_issue`, `aota_dismiss_detected_issue` | Auto-detected upload/publish/product issues (scoped to accessible products); `aota_report_issue` requires explicit user approval and `confirm` == `issue_id` (or `"confirm-github-issue"`) |
| Admin devices | `aota_list_devices`, `aota_update_device` | Admin token required; `aota_update_device` renames AOTA's local display name (shown in device lists, events, and telemetry) without modifying Apple Developer Portal |
| Admin events | `aota_list_events` | Admin token required; includes live `device_name` for bound devices |

Also available: prompt template `aota_release_workflow` and resource `aota://skill`.

CLI equivalent for webhooks (prefer `--webhook-url-file` / `--secret-file` so DingTalk access tokens and signing secrets stay out of command history):
```sh
aota webhook set <product> --kind dingtalk --webhook-url-file "$URL_FILE" --secret-file "$SECRET_FILE" --json
aota webhook test <product> --json
aota webhook set --admin --kind dingtalk --webhook-url-file "$URL_FILE" --secret-file "$SECRET_FILE" --json
aota webhook test --admin --json
```

Product icon management via CLI (uploads to the same owning variant auto-refresh the icon unless a custom icon is pinned; pass `--update-icon` on `release upload`/`publish` to force-replace):
```sh
aota product icon <product> --file ./AppIcon.png --json
aota product icon <product> --refresh --json
aota product icon <product> --refresh --release <rel_id> --json
```

Renaming registered iOS devices (admin token required; updates AOTA's local display name in device lists, events, and telemetry — **Apple Developer Portal's device name is not synced automatically and may differ**):
```sh
# CLI (positional or --name; `update` is an alias for `rename`):
aota device rename <dev_id> "Alice's iPhone" --json
aota device rename <dev_id> --name "Alice's iPhone" --json
# Admin REST API (PATCH or PUT; accepts {"device_name": "..."} or {"name": "..."}):
# PATCH /admin/api/devices/<dev_id>
# MCP: aota_update_device(device_id="<dev_id>", device_name="Alice's iPhone")
```

## 4. Standard Workflows

### Workflow A: Publish a Brand-New Product from Scratch
When the user asks to publish a brand-new product (e.g., *"Use AOTA to publish a brand-new product"*):
1. Locate the build artifacts in the workspace (or ask which files to ship) and confirm the product display name, URL slug, and whether to publish publicly immediately. Note that personal tokens (`ffp_...`) can create new products and automatically gain full control over them.
2. **Preview first** with `--create-missing --dry-run --json` so the product, platform variants, and detected versions/architectures are verified before uploading:
   ```sh
   aota release publish --product <slug> --product-name "<Product Name>" --version <ver> --create-missing --dry-run --json <files...>
   ```
3. Run without `--dry-run` (add `--public` only when the user explicitly wants the install page public right away):
   ```sh
   aota release publish --product <slug> --product-name "<Product Name>" --version <ver> --create-missing --public --json <files...>
   ```
4. Verify with `aota_inspect_product` (or `aota product inspect <slug> --json` / `aota product get <slug> --json`) and share **only** the install page URL (`<AOTA_SERVER>/products/<slug>`, or `<AOTA_SERVER>/products/<slug>?r=<release_id>` for a specific build) plus release details — never construct or return `/d/<release_id>` direct download links.

### Workflow B: MCP + Build-Host Single Upload (Existing Product)
1. Locate the product over MCP (`aota_list_products`, or `aota_create_product`).
2. Ensure the target platform variant exists (`aota_ensure_variant`).
3. Upload the binary from the build host with CLI:
   ```sh
   aota release upload <file> --variant <var_id> --version <ver> --changelog "<notes>" --json
   ```
4. Verify with `aota_inspect_product`, then call `aota_publish_product` only when the user intends the product to be live. Share **only** the install page URL (`page_url` or `release_url`) — never construct or return `/d/<release_id>` direct links.

### Workflow C: Multi-Platform Batch Publish via CLI
1. **Preview first** with `--dry-run --json` before sending any binaries:
   ```sh
   aota release publish --product <slug> --version 1.4.0 --create-missing --dry-run --json ./dist/*
   ```
   Supported artifact detection includes `.ipa`, `.apk`, `.dmg`, `.pkg`, `.exe`, `.msi`, `.AppImage`, `.deb`, `.rpm`, `.tar.gz`, and `.zip` (override via `--artifact <platform>[:<arch>[:<type>]]=<file>` or `--manifest`).
2. Run without `--dry-run` (pass `--public` only if requested to publish immediately):
   ```sh
   aota release publish --product <slug> --version 1.4.0 --create-missing --json ./dist/*
   ```
3. Return **only** the install page URL (`page_url` = `<AOTA_SERVER>/products/<slug>`, or per-release `release_url` = `<AOTA_SERVER>/products/<slug>?r=<release_id>`) — never return `/d/<release_id>` direct links.

### Workflow D: macOS Sparkle 2 Auto-Updates
AOTA serves a standard Sparkle 2 Appcast **only when `published=true` AND `access_mode="public"`** and the product has at least one published `macos` variant:
```text
<AOTA_SERVER>/sparkle/<product-slug>/appcast.xml
```
Optional query parameters: `variant=<var_id>`, `arch=<arm64|x86_64|universal>`, `channel=<name>`, `limit=<1-100>` (default `20`). Releases that are still `lan_only: true` appear automatically once cloud storage sync finishes.

**Access control & protected distribution (`access_mode: "password"` or `"link"`):**
- Public `/sparkle/<product-slug>/appcast.xml` **intentionally returns HTTP `404` (`NOT_FOUND`)** whenever a product is unpublished (`published=false`), protected (`access_mode="password"` or `"link"`), or has no published `macos` variant, so protected artifacts and download URLs are never exposed publicly.
- Do **not** assume a `404` from `appcast.xml` means the product does not exist, and do **not** poll `/sparkle/<slug>/appcast.xml` in CI for version planning or post-upload verification on protected products.
- Instead, read `product.access_mode`, `sparkle_feed` (`status`: `"available" | "access_restricted" | "unpublished" | "no_macos_variant"`, `public_available`, `feed_url`, `reason`), existing macOS versions/builds, and stored `sparkle_ed_signature` values through authenticated metadata:
  - **CLI**: `aota product inspect <slug> --json` (alias for `aota product get <slug> --json`) or `aota release list <slug> --platform macos --json`
  - **MCP**: `aota_inspect_product` (and `aota_list_products` for summary visibility)

**Signing boundary:** AOTA preserves macOS artifacts byte-for-byte — it does **not** perform macOS Apple Developer ID signing, notarization, or Sparkle private-key signing. It only inspects local stapled notarization tickets read-only and validates publisher-provided base64 64-byte Ed25519 signatures.

1. **Configure the macOS app (once)**:
   - Integrate [Sparkle 2](https://github.com/sparkle-project/Sparkle) and run Sparkle's `generate_keys` on the build host (keep the private key in Keychain / CI secrets; never send it to AOTA).
   - Set `SUPublicEDKey` (base64 public key) and `SUFeedURL` (`<AOTA_SERVER>/sparkle/<product-slug>/appcast.xml`) in `Info.plist`. Do **not** enable `SURequireSignedFeed` (AOTA generates dynamic unsigned appcast XML).
   - If the product ships separate `arm64` and `x86_64` builds or multiple macOS installer types (e.g. `.dmg` and `.pkg`), pin `?arch=<arm64|x86_64>` or `?variant=<var_id>` in each build's `SUFeedURL`; otherwise `appcast.xml` merges releases across all published `macos` variants.
2. **Generate the EdDSA signature on the build host** strictly **after** all Apple Developer ID signing, notarization, `xcrun stapler staple`, and final archive creation (any later byte change invalidates the signature). Pass `-p` so `sign_update` prints only the bare base64 64-byte signature (without `-p`, the `sparkle:edSignature="..." length="..."` XML fragment is rejected with HTTP `400`):
   ```sh
   # Local macOS login Keychain:
   ED_SIG=$(<sparkle-bin>/sign_update -p ./dist/MyApp.dmg)
   # Headless CI / key file (never use Sparkle's deprecated -s flag):
   ED_SIG=$(<sparkle-bin>/sign_update --ed-key-file "$SPARKLE_KEY_FILE" -p ./dist/MyApp.dmg)
   # Or via stdin from a CI secret:
   ED_SIG=$(printf '%s' "$SPARKLE_PRIVATE_KEY" | <sparkle-bin>/sign_update --ed-key-file - -p ./dist/MyApp.dmg)
   ```
3. **Upload with `--sparkle-ed-signature`** (single archive):
   ```sh
   aota release upload ./dist/MyApp.dmg \
     --variant <macos_var_id> \
     --version 1.4.0 \
     --build 140 \
     --min-os 14.0 \
     --changelog "Release notes" \
     --sparkle-ed-signature "$ED_SIG" \
     --json
   ```
   - **Default channel rule:** Omit `--channel` for standard/production Sparkle releases (do **not** pass `--channel stable`). Setting any non-empty `--channel <name>` emits `<sparkle:channel><name></sparkle:channel>`, which Sparkle 2's default `SPUStandardUpdaterController` silently ignores unless the macOS app also implements `SPUUpdaterDelegate.allowedChannels(for:)` (appending `?channel=<name>` to `SUFeedURL` alone only filters the server feed).
   - **Batch publishes:** For multi-artifact publishes (`aota release publish --manifest <file>`), each archive has distinct bytes and its own Ed25519 signature — set `"sparkle_ed_signature"` per macOS artifact entry in the manifest rather than a shared top-level `--sparkle-ed-signature` flag.
   - **Version & XML mapping:** `--build` must be a strictly increasing positive integer matching an integer `CFBundleVersion` (`sparkle:version`), while `--version` matches `CFBundleShortVersionString` (`sparkle:shortVersionString`). `.pkg` installers automatically emit the `<enclosure sparkle:installationType="package">` attribute, and `arch=arm64` variants emit the `<sparkle:hardwareRequirements>arm64</sparkle:hardwareRequirements>` item element (Sparkle 2.9+).
   - Releases uploaded without a signature remain publishable (omitting `sparkle:edSignature`); backfill or fix a signature afterwards via `aota release update <rel_id> --sparkle-ed-signature "$ED_SIG" --json` or MCP `aota_update_release`.
4. **Verify**:
   - Always check the stored release version, build, `sparkle_ed_signature`, `product.access_mode`, and `sparkle_feed` via `aota_inspect_product`, `aota product inspect <product-slug> --json`, or `aota release list <product-slug> --platform macos --json` (works for both public and protected products, and even while `lan_only: true`).
   - Only when `sparkle_feed.public_available` is `true` (i.e. `published=true` and `access_mode="public"`) and `lan_only` has cleared, verify the live public feed:
     ```sh
     curl -fsS "<AOTA_SERVER>/sparkle/<product-slug>/appcast.xml"
     ```
   - When `sparkle_feed.status` is `"access_restricted"`, expect `/sparkle/<product-slug>/appcast.xml` to return `404` and rely on the authenticated CLI/MCP inspection above for CI verification and next-build version planning.

## 5. Irreducible Operational Rules

1. **Always pass `--json` on CLI commands** for deterministic structured parsing. On partial batch failures (exit `6` or `PRODUCT_PUBLISH_FAILED`), preserve any returned release IDs and retry only failed uploads or `aota product publish <id> --json`.
2. **Expect LAN-first uploads (`lan_only: true`).** When `aota doctor --json` reports a reachable `upload.lan_cache`, `aota release upload` and `aota release publish` submit through the office cache first. The returned release immediately has `lan_only: true` — office networks can install right away while public downloads and update checks wait until the cache finishes uploading to cloud storage, when `lan_only` clears automatically. Inform the user it is office-only for now and **do not re-upload it**. Pass `--no-lan-cache` only when the user explicitly asks to bypass the cache.
3. **Recover safely using upload receipts.** Once the cache or server accepts a file, network errors (such as `ORIGIN_UNREACHABLE`) may still mean the release was recorded. When upload receipts are active, the CLI stores request keys locally in `pending-uploads/` until confirmed: **rerun the exact same command** (in CI, pass the same `--idempotency-key` across retries) so AOTA replays the recorded release instead of creating duplicates. Otherwise inspect `aota release list <product> --json` or `aota_inspect_product` before retrying.
4. **Destructive & visibility changes require explicit user intent.** Never pass `--yes` to `product|variant|release|token|webhook delete`, never call `aota_delete_*`, and never publish/unpublish unless the user explicitly asked.
5. **Auto-detected issues require explicit user approval before reporting to GitHub.** When upload, publish, product/variant creation, or re-signing encounters a problem, the CLI attaches `issue_report` to stderr (and partial-publish JSON) and saves a sanitized draft locally, while MCP attaches `[AOTA_DETECTED_ISSUE]` to failed tool calls and surfaces open `detected_issues` on `aota_inspect_product`. Explain the issue to the user and **always ask whether they want to report it to GitHub Issues (`Ahua9527/AOTA`)** — never pass `aota issue report --yes` or call `aota_report_issue` without explicit approval. If the user agrees, preview with `aota issue show <id> --json` / `aota_prepare_issue_report` if helpful, then submit via `aota issue report <id> --yes --json` (uses `GITHUB_TOKEN`/`GH_TOKEN`, local `gh` CLI, or returns a pre-filled `github_new_issue_url`) or `aota_report_issue` (`confirm` == `<id>`). If the user declines, dismiss it via `aota issue dismiss <id> --json` or `aota_dismiss_detected_issue`.
6. **Keep macOS Sparkle private keys on the build host.** Never ask for or pass a Sparkle EdDSA private key to AOTA; generate signatures locally with `sign_update` and send only the base64 64-byte signature via `--sparkle-ed-signature` or `sparkle_ed_signature`.
7. **Share only install page URLs, never direct download links.** After publishing, uploading, updating, re-signing, or inspecting products/releases, return **only** the install page URL (`<AOTA_SERVER>/products/<slug>` or `<AOTA_SERVER>/products/<slug>?r=<release_id>` from `page_url` / `release_url`). Never construct or share `/d/<release_id>`, `/ios/<release_id>/manifest.plist`, or `itms-services://` links — direct links bypass release notes, version selection, and install-page access controls.
