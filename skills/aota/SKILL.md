---
name: aota
description: Complete operating guide for AI Agents using AOTA (multi-platform app distribution). Use Remote MCP (/mcp) to manage products, variants, releases, events, and devices, and the standalone aota CLI on build hosts to upload binaries, check server health, register iOS devices, and manage tokens.
---

# AOTA Agent Guide

AOTA splits automation across two surfaces:
- **Remote MCP (`/mcp`)** — Streamable HTTP endpoint for creating/inspecting products and variants, updating metadata, publishing/unpublishing, deleting with confirmation, and (with admin tokens) listing iOS devices and events. **Binaries cannot be sent over MCP.**
- **Standalone CLI (`aota`)** — Run on the build machine to parse and upload installers, run multi-platform batch publishes, verify connectivity, and run admin tasks (`device`, `settings`, `token`).

## 0. Bootstrap / Download `aota` CLI & Skill

If the build host does not have `aota` installed yet, download the prebuilt standalone binary (`CGO_ENABLED=0`) from [GitHub Releases](https://github.com/Ahua9527/AOTA/releases/latest):

### Quick Install (macOS / Linux)

```sh
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
esac
mkdir -p ~/.local/bin
curl -fsSL "https://github.com/Ahua9527/AOTA/releases/latest/download/aota-${OS}-${ARCH}.tar.gz" \
  | tar -xz -C ~/.local/bin aota
chmod +x ~/.local/bin/aota
```

### Direct Release Asset URLs

| Asset | Download URL |
| :--- | :--- |
| macOS (Apple Silicon `arm64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-arm64.tar.gz` |
| macOS (Intel `amd64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-amd64.tar.gz` |
| Linux (`arm64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-arm64.tar.gz` |
| Linux (`amd64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-amd64.tar.gz` |
| Windows (`amd64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-amd64.zip` |
| Windows (`arm64`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-arm64.zip` |
| Standalone Agent Skill (`aota/SKILL.md`) | `https://github.com/Ahua9527/AOTA/releases/latest/download/aota-skill.zip` |
| SHA-256 Checksums | `https://github.com/Ahua9527/AOTA/releases/latest/download/SHA256SUMS` |

Install the Agent Skill directly with the CLI (`aota skill install --target agents|claude|codex|cursor`), or extract `aota-skill.zip` into your agent's skills directory (e.g., `~/.agents/skills/`).

## 1. Live Discovery & Schemas

Always inspect live schemas instead of guessing flags or payloads:
- **CLI contract**: Run `aota schema` for the authoritative JSON catalog of commands, flags, exit codes (`0` OK, `1` general error, `2` usage, `3` auth, `4` not found, `5` server error, `6` partial failure), artifact detection extensions, and release manifest fields.
- **MCP tools & skill**: Inspect `tools/list` on `/mcp`, or read the `aota://skill` resource (`aota skill print` in CLI).

## 2. Authentication & Token Scope

- **Keep secrets out of prompts, logs, and MCP arguments.** Supply MCP credentials via your client's HTTP header (`Authorization: Bearer <token>`), and pass CLI credentials via `aota auth login --server https://<domain> --token-stdin`, `AOTA_TOKEN`, or saved profiles (`~/.config/aota/config.json`). Never print a secret returned by `aota token create` except once to the person it belongs to.
- **Verify active credentials first**: Run `aota auth status --json` and `aota doctor --json` before uploading.
- **Understand token permissions**:
  - **Personal token (`ffp_...`)**: Sees and fully controls only its assigned products and products it creates (unassigned products return `not found`). Works across MCP, CLI, REST API, and `/admin`.
  - **Admin token**: Required for system settings, bound iOS devices (`device *`, `aota_list_devices`), distribution events (`event *`, `aota_list_events`), Apple Developer registration, and personal token management (`token *`).

## 3. MCP Tools Quick Reference

| Action | Tool | Notes |
| :--- | :--- | :--- |
| Find products | `aota_list_products` | Supports `q`, `published`, `limit`, `offset` |
| Inspect product | `aota_inspect_product` | Returns variants, releases, download URLs, and `lan_only` status |
| Create product | `aota_create_product` | Creates unpublished product (`prd_...`) |
| Update product | `aota_update_product` | Name, slug, description, `retain_releases` |
| Ensure variant | `aota_ensure_variant` | Idempotently finds or creates platform/arch/installer variant (`var_...`) |
| Update variant | `aota_update_variant` | Display name, `min_os`, `published`, `sort_order` |
| Update release | `aota_update_release` | Changelog, channel, `min_os` (omitted unchanged; empty clears) |
| Publish / unpublish | `aota_publish_product`, `aota_unpublish_product` | Refuses publish if no published variant has a release |
| Delete resources | `aota_delete_product`, `aota_delete_variant`, `aota_delete_release` | Requires `confirm` repeating the exact `prd_`/`var_`/`rel_` ID |
| Admin read-only | `aota_list_events`, `aota_list_devices` | Admin token required |

Also available: prompt template `aota_release_workflow` and resource `aota://skill`.

## 4. Standard Workflows

### Workflow A: MCP + Build-Host Single Upload
1. Locate or create the product over MCP (`aota_list_products`, or `aota_create_product`).
2. Ensure the target platform variant exists (`aota_ensure_variant`).
3. Upload the binary from the build host with CLI:
   ```sh
   aota release upload <file> --variant <var_id> --version <ver> --changelog "<notes>" --json
   ```
4. Verify with `aota_inspect_product`, then call `aota_publish_product` only when the user intends the product to be live.

### Workflow B: Multi-Platform Batch Publish via CLI
1. **Preview first** with `--dry-run --json` before sending any binaries:
   ```sh
   aota release publish --product <slug> --version 1.4.0 --create-missing --dry-run --json ./dist/*
   ```
   Supported artifact detection includes `.ipa`, `.apk`, `.dmg`, `.pkg`, `.exe`, `.msi`, `.AppImage`, `.deb`, `.rpm`, `.tar.gz`, and `.zip` (override via `--artifact <platform>[:<arch>[:<type>]]=<file>` or `--manifest`).
2. Run without `--dry-run` (pass `--public` only if requested to publish immediately):
   ```sh
   aota release publish --product <slug> --version 1.4.0 --create-missing --json ./dist/*
   ```

## 5. Irreducible Operational Rules

1. **Always pass `--json` on CLI commands** for deterministic structured parsing. On partial batch failures (exit `6` or `PRODUCT_PUBLISH_FAILED`), preserve any returned release IDs and retry only failed uploads or `aota product publish <id> --json`.
2. **Expect LAN-first uploads (`lan_only: true`).** When `aota doctor --json` reports a reachable `upload.lan_cache`, `aota release upload` and `aota release publish` submit through the office cache first. The returned release immediately has `lan_only: true` — office networks can install right away while public downloads and update checks wait until the cache finishes uploading to cloud storage, when `lan_only` clears automatically. Inform the user it is office-only for now and **do not re-upload it**. Pass `--no-lan-cache` only when the user explicitly asks to bypass the cache.
3. **Recover safely using upload receipts.** Once the cache or server accepts a file, network errors (such as `ORIGIN_UNREACHABLE`) may still mean the release was recorded. When upload receipts are active, the CLI stores request keys locally in `pending-uploads/` until confirmed: **rerun the exact same command** (in CI, pass the same `--idempotency-key` across retries) so AOTA replays the recorded release instead of creating duplicates. Otherwise inspect `aota release list <product> --json` or `aota_inspect_product` before retrying.
4. **Destructive & visibility changes require explicit user intent.** Never pass `--yes` to `product|variant|release|token delete`, never call `aota_delete_*`, and never publish/unpublish unless the user explicitly asked.
