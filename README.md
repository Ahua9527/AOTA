<div align="center">

# AOTA

**Self-hosted multi-platform over-the-air (OTA) build distribution — with server-side signing, shared office LAN caching, and an agent-ready CLI & MCP server**

<p>
  <strong>English</strong> &nbsp;·&nbsp; <a href="./README.zh-CN.md">简体中文</a>
</p>

<p>
  <img src="https://img.shields.io/badge/Platform-iOS%20%7C%20iPadOS%20%7C%20Android%20%7C%20macOS%20%7C%20Windows%20%7C%20Linux-1C1C1E?style=flat-square" alt="Platforms" />
  <img src="https://img.shields.io/badge/Go-1.25-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.25" />
  <img src="https://img.shields.io/badge/React-TypeScript-3178C6?style=flat-square&logo=typescript&logoColor=white" alt="React + TypeScript" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-34C759?style=flat-square" alt="MIT License" /></a>
</p>

<p>
  <a href="#features">Features</a> &nbsp;·&nbsp;
  <a href="#quick-start">Quick Start</a> &nbsp;·&nbsp;
  <a href="#guides">Guides</a> &nbsp;·&nbsp;
  <a href="#configuration">Configuration</a> &nbsp;·&nbsp;
  <a href="#architecture">Architecture</a>
</p>

</div>

---

**AOTA** is a self-hosted application distribution server designed for mobile and desktop teams. Upload an installer once and share a clean QR-code download page with testers across iOS, iPadOS, Android, macOS, Windows, and Linux.

It ships as a single Go binary (`aota-server`) embedding a React + TypeScript install portal and admin console, backed by SQLite (`aota.db`) and optional S3/R2 object storage. Beyond basic hosting, AOTA handles server-side signing and Apple notarization, automates iOS UDID enrollment and Ad Hoc re-signing, accelerates office downloads and CI uploads via a shared LAN cache, and gives CI pipelines and AI agents first-class automation through the standalone `aota` CLI, an embedded Agent Skill, and a Streamable HTTP MCP server.

---

## Features

| Capability | Details |
| :--- | :--- |
| **Multi-platform OTA** | iOS/iPadOS (`.ipa` over `itms-services://` + UDID `.mobileconfig`), Android (`.apk`), macOS (`.dmg`, `.pkg`, `.zip`), Windows (`.exe`, `.msi`, `.zip`), Linux (`.AppImage`, `.deb`, `.rpm`, `.tar.gz`). |
| **Server & Cache Signing** | Automatic iOS Ad Hoc provisioning & signing (`zsign`), Android APK signing (`apksigner`), macOS Developer ID signing + Apple notarization & stapling (`rcodesign`), with signing materials encrypted at rest via `AOTA_SECRET_KEY`. |
| **Auto iOS Re-signing** | Registering new iOS devices with Apple automatically triggers background re-signing of the latest iOS builds whose provisioning profile lacked them — on the office cache when present, or on the server otherwise. |
| **Office LAN Cache** | Run `aota-server cache` on an office host for instant LAN installs (`lan_only: true`) while S3 uploads finish in the background, automatic office-IP split routing with private S3 fallback, and cache-offloaded iOS re-signing. |
| **Standalone `aota` CLI** | Pure-Go (`CGO_ENABLED=0`) client with automatic platform/arch detection, direct multipart S3 uploads, batch `release publish`, and crash-safe upload receipts (`--idempotency-key` / `pending-uploads/`). |
| **AI Agent Skill & MCP** | Embedded Agent Skill (`aota skill install --target agents`), machine-readable `aota schema`, and remote Streamable HTTP MCP (`/mcp`) exposing `aota_*` tools, `aota://skill`, and `aota_release_workflow`. |
| **Access Control & Tokens** | Public, password-protected (PBKDF2), or expiring share-link install pages; admin tokens plus per-person tokens (`ffp_...`) scoped to assigned/created products across CLI, REST, MCP, and the admin console. |
| **Operations** | Batched DingTalk & JSON webhooks (`X-AOTA-Signature`), unauthenticated in-app update check API, per-variant release retention, and scheduled SQLite snapshots (`VACUUM INTO`) to S3/R2. |

---

## Quick Start

### 1. Server (Docker)

```bash
docker build -t aota:local .

docker run -d \
  --name aota \
  --restart unless-stopped \
  -p 127.0.0.1:8000:8000 \
  -e AOTA_ADMIN_TOKEN="$(openssl rand -hex 32)" \
  -e AOTA_SECRET_KEY="$(openssl rand -base64 32)" \
  -e AOTA_PRIMARY_DOMAIN="https://ota.example.com" \
  -e AOTA_MCP_ENABLED="true" \
  -v aota-data:/data \
  -v aota-uploads:/app/uploads \
  aota:local
```

Open `/admin` with your `AOTA_ADMIN_TOKEN` (or mount a configured [`docs/config.example.json`](docs/config.example.json) read-only at `/app/config.json`).

### 2. Standalone CLI (`aota`) & Agent Skill

Build the pure-Go CLI with `make client` (Go 1.25.8+; `make server` or `make run` also requires Node.js and a C compiler for SQLite CGO):

```bash
make client

printf '%s' "$AOTA_TOKEN" | ./aota auth login --server https://ota.example.com --token-stdin
./aota doctor --json
./aota release publish \
  --product my-app \
  --product-name "My App" \
  --version 1.4.0 \
  --create-missing \
  --public \
  --json ./dist/*

./aota skill install --target agents
./aota schema
```

### 3. Shared Office LAN Cache (Optional)

When storing packages in private S3/R2, run the same version of `aota-server` in cache mode inside your office network (behind a TLS reverse proxy such as Caddy):

```bash
export AOTA_LAN_CACHE_KEY="<same-32-byte-base64-key-as-vps>"
aota-server cache \
  --origin https://ota.example.com \
  --listen 127.0.0.1:8081 \
  --dir /data/lan-cache
```

See [`docs/shared-lan-cache.zh-CN.md`](docs/shared-lan-cache.zh-CN.md) for the complete dual-office cache, firewall, Caddy, and LAN-first upload setup guide.

---

## Guides

### Server-Side Signing & Auto iOS Re-Signing

- **Encrypted Signing Secrets**: Set `AOTA_SECRET_KEY` (32 random bytes, base64-encoded via `openssl rand -base64 32`) to encrypt signing keys, certificates, and provisioning profiles inside SQLite under `/admin/api/signing/secrets`. Database-stored policies and materials take precedence over `AOTA_SIGNING_DIR` (see [`internal/server/handlers/release_signing.go`](internal/server/handlers/release_signing.go)).
- **iOS Ad Hoc & Apple Developer Integration**: Configure App Store Connect API credentials under System Settings. You can generate an Apple Distribution certificate directly via System Settings / Signing (`POST /admin/api/signing/ios-certificate`), which uses one team certificate slot. When testers enroll new iOS/iPadOS devices via `/udid/profile.mobileconfig` and an admin registers them with Apple, AOTA automatically re-signs the newest release of every server-signed iOS variant whose Ad Hoc profile lacks the new devices (and cleans up older AOTA-created profiles for that bundle ID).
- **Android & macOS**: Android `.apk` builds are signed with `apksigner`. macOS variants with automatic signing enabled are signed and notarized with Apple; when automatic signing is off, AOTA verifies notarization online via `rcodesign staple` (DMGs and PKGs must themselves be signed and notarized, ZIPs must contain a single notarized `.app`; anything else is rejected with `422 NOT_NOTARIZED`).

### Office LAN Cache & Idempotent Upload Receipts

- **LAN-First Publishing**: When S3 storage is active and the server advertises a reachable `lan_cache.origin`, `aota release upload` and `aota release publish` send artifacts to the office cache first. The cache parses and signs the build locally, saves it to disk, and commits a `lan_only: true` release (`uploading (office only)` in `aota release list`) so office testers can install immediately. In the background, the cache uploads the package to S3 and flips the release to `public` automatically. Pass `--no-lan-cache` to bypass the cache and upload straight to S3.
- **Direct Multipart S3 Uploads**: When the office cache is not used (or for `AOTA_SIGNING_DIR` / macOS notarization variants), CLI uploads stream parts directly to S3, after which the server processes, signs, or staples as needed.
- **Idempotent Upload Receipts**: When the server reports `upload_receipts: true` (`/admin/api/upload-config`, `X-AOTA-Upload-Receipts: 1`), the CLI persists request keys in `pending-uploads/` under `~/.config/aota/` until upload (and batch `--public`) confirmation completes. Rerunning an interrupted command queries `/admin/api/upload-receipts` and replays the recorded release instead of uploading a duplicate; CI jobs can supply a deterministic `--idempotency-key`.
- **Download Split Routing**: Office IPs listed in `server.lan_cache.office_networks` probe the cache over HTTPS (2s timeout, verified against `X-AOTA-SHA256`) and download via 5-minute signed cache tickets, seamlessly falling back to 15-minute presigned S3 URLs outside the office or when a build is not yet cached.

### Remote MCP (`/mcp`) & Agent Skill

Enable MCP with `AOTA_MCP_ENABLED=true` (or `server.mcp_enabled`) and a valid HTTP/HTTPS `AOTA_PRIMARY_DOMAIN`, then connect any Streamable HTTP MCP client to `/mcp` with `Authorization: Bearer <admin or personal token>`:

- **Tools**: `aota_list_products`, `aota_inspect_product`, `aota_create_product`, `aota_ensure_variant`, `aota_update_product`, `aota_update_variant`, `aota_update_release`, `aota_publish_product`, `aota_unpublish_product`, `aota_delete_product`, `aota_delete_variant`, `aota_delete_release` (plus admin-only `aota_list_events` and `aota_list_devices`). Delete tools require `confirm` to match the exact `prd_` / `var_` / `rel_` ID.
- **Resources & Prompts**: Resource `aota://skill` (the embedded Agent Skill from [`skills/aota/SKILL.md`](skills/aota/SKILL.md)) and prompt `aota_release_workflow`.
- **Workflow**: Binaries are never sent over MCP — create/inspect products and variants over MCP, upload binaries from the build host with `aota release upload --variant <id> --json`, inspect via `aota_inspect_product`, and publish when ready.
- **Proxy Note**: MCP validates the `Host` header against `primary_domain`, `secondary_domains`, and loopback; reverse proxies must forward the original `Host` header (HTTP `403` otherwise).

### Personal Tokens & Install Page Access Control

- **Scoped Personal Tokens (`ffp_...`)**: Admins can create per-person tokens on the admin **Tokens** page or via `aota token create|update|rotate|delete`. A holder sees and controls only assigned products and products they create across the CLI, REST API, MCP, and admin UI; system settings, devices, events, Apple API registration, and token management remain admin-only. When `AOTA_SECRET_KEY` is configured, token plaintexts are stored encrypted so admins can copy them again later; without it, plaintext is shown once on creation or rotation.
- **Install Page Access Control**: Products default to public, or can be restricted to **Password** (salted PBKDF2 hash) or **Share Link Only** (`/products/<slug>?s=<token>`, 1-, 7-, or 30-day expiry). Authenticated browsers receive an `HttpOnly` product cookie (`aota_access_*`); product JSON download and iOS manifest URLs carry a 24-hour signed `a` query parameter so `itms-services://` can fetch them without cookies. Enable `server.private_s3: true` to serve expiring S3 presigned URLs only after access checks pass.

### Webhooks, Update Checks, Retention & Backups

- **Release & Device Webhooks**: Configure a DingTalk custom bot or generic JSON endpoint per product. Uploads within a 2-minute window are batched into a single `release.published` notification; unbound iOS registrations emit a one-time `device.pending` reminder. JSON webhooks include `User-Agent: AOTA-Webhook`, `X-AOTA-Event`, and (when a secret is set) `X-AOTA-Signature: sha256=<hex HMAC-SHA256(secret, body)>`.
- **In-App Update Check API**: Unauthenticated endpoint for client apps:
  `GET /api/products/<id or slug>/latest?platform=ios|android|macos|windows|linux&arch=...&channel=...&build=...`
  Returns metadata for the highest build (then newest upload) across published variants, with `update_available` when `build` is supplied and `download_url` for public products (`404` if none match).
- **Release Retention**: Set `retain_releases` per product (`0` keeps all) to prune older releases and their artifacts per variant automatically on upload.
- **SQLite Backup & Restore**: Enable scheduled S3/R2 backups (`1–168` hours, keep `1–365` copies) or run one on demand (`POST /admin/api/backup/run`). Snapshots are created consistently via `VACUUM INTO`, gzipped, and uploaded as `backups/aota-<UTC>.db.gz` (note: S3/R2 keys and the Apple private key reside inside SQLite, so keep backup buckets private). To restore:
  1. Download and decompress: `gunzip aota-<timestamp>.db.gz`.
  2. Stop the server container: `docker stop aota`.
  3. Replace `aota.db` in `/data` with the restored file and delete any adjacent `aota.db-wal` and `aota.db-shm`.
  4. Start the container with the exact same `AOTA_SECRET_KEY`: `docker start aota`.

---

## Configuration

See [`docs/config.example.json`](docs/config.example.json) for full JSON config options and [`internal/server/router.go`](internal/server/router.go) for all HTTP routes.

### Server Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `AOTA_ADMIN_TOKEN` | — | Primary admin token (required unless `auth.admin_tokens` is set in `config.json`). |
| `AOTA_SECRET_KEY` | — | 32-byte base64 key (`openssl rand -base64 32`) encrypting DB signing materials & token copies. |
| `AOTA_PRIMARY_DOMAIN` | `http://localhost:8000` | Public canonical origin (required when `AOTA_MCP_ENABLED=true`). |
| `AOTA_PORT` | `8000` | HTTP listen port (`--port` overrides). |
| `AOTA_DATA_DIR` | `data` (Docker: `/data`) | Directory holding `aota.db` (`--data-dir` overrides). |
| `AOTA_DB_PATH` | `<data_dir>/aota.db` | Explicit SQLite file path override (`--db-path` overrides). |
| `AOTA_MCP_ENABLED` | `false` | Set `true` to expose Streamable HTTP MCP at `/mcp`. |
| `AOTA_SIGNING_DIR` | — | Optional directory-based signing fallback layout (`<variant_id>/policy.json`). |
| `AOTA_LAN_CACHE_KEY` | — | 32-byte base64 shared key (`openssl rand -base64 32`) authenticating the office LAN cache. |
| `AOTA_S3_REGION` | `auto` | AWS S3 region override for S3-compatible clients (`auto` fits Cloudflare R2). |

### CLI Configuration & Environment Variables

Resolution order: **CLI flags** → **`AOTA_*` environment variables** → **`~/.config/aota/config.json` (`0600`)**.

- `AOTA_SERVER` / `AOTA_URL`: Server base URL (`--server` / `--url`).
- `AOTA_TOKEN`: Admin or personal (`ffp_...`) token (`--token`).
- `AOTA_UPLOAD_URL`: Optional dedicated upload origin (`--upload-server`).
- `AOTA_PROFILE`: Named profile inside `config.json` (`--profile`).
- `AOTA_CONFIG`: Explicit path to CLI config JSON (`--config`).

---

## Architecture

```text
cmd/
  aota/                  Pure-Go CLI entrypoint (CGO_ENABLED=0)
  server/                Server & office cache entrypoint (aota-server [serve|cache|version])
internal/
  apple/                 App Store Connect API client & signing helpers
  cli/                   CLI commands, artifact detection, schema, upload receipts
  client/                HTTP SDK & CLI profile config resolver
  config/                Server config & environment loader
  lancache/              Office cache sync, HMAC tickets, background S3 upload & re-sign
  s3/                    S3/R2 presigning & multipart upload client
  server/                Gin router, auth middleware, Streamable HTTP MCP & handlers
  store/                 GORM models & SQLite schema migrations
  web/                   Embedded front & admin production assets
web/
  front/                 React + TypeScript public install portal
  admin/                 React + TypeScript admin console
skills/
  aota/                  Embedded Agent Skill (SKILL.md)
docs/
  config.example.json    Annotated server config template
  shared-lan-cache.zh-CN.md  Dual-office shared LAN cache guide
```

### Development & Testing

```bash
# Build web SPAs + Go server & CLI
make build

# Run formatting, go vet, and full Go test suite
make front admin
make lint
make test
```

---

## License

Released under the **[MIT License](./LICENSE)**.
