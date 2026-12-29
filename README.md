<div align="center">

# AOTA

**Simple over-the-air (OTA) app distribution for mobile and desktop teams — with instant QR install pages, automated signing, office LAN acceleration, and one-sentence AI Agent setup.**

<p>
  <strong>English</strong> &nbsp;·&nbsp; <a href="./README.zh-CN.md">简体中文</a>
</p>

<p>
  <img src="https://img.shields.io/badge/Platforms-iOS%20%7C%20iPadOS%20%7C%20Android%20%7C%20macOS%20%7C%20Windows%20%7C%20Linux-1C1C1E?style=flat-square" alt="Platforms" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-34C759?style=flat-square" alt="MIT License" /></a>
</p>

</div>

---

> [!NOTE]
> **Upstream Lineage**: AOTA is a secondary development based on **[openprx/fenfa](https://github.com/openprx/fenfa)** (MIT), with upstream commit history preserved.

---

## What AOTA Does

- **One install page for every platform**: Upload iOS/iPadOS (`.ipa`), Android (`.apk`), macOS (`.dmg`, `.pkg`, `.zip`), Windows (`.exe`, `.msi`, `.zip`), and Linux (`.AppImage`, `.deb`, `.rpm`, `.tar.gz`) builds and share a clean QR-code download page that detects each tester's device automatically.
- **Hassle-free iOS & desktop testing**: Testers bind their iPhone or iPad UDID directly from the install page. Once new devices are registered, AOTA automatically re-signs the latest iOS build in the background — no need to rebuild or re-upload.
- **Fast office downloads**: When an office LAN cache is enabled by your team, builds become installable in the office right away over the local network without waiting for cloud sync.
- **Flexible sharing & notifications**: Keep apps public, protect them with a password, or issue expiring share links; receive release and pending-device alerts in DingTalk or custom webhooks; and let apps check for updates via a built-in API.

---

## Architecture

<p align="center">
  <img src="./docs/assets/architecture.png" alt="AOTA System Architecture" width="100%" />
</p>

<p align="center">
  <sub>Rendered from <a href="./docs/assets/architecture.html"><code>docs/assets/architecture.html</code></a>.</sub>
</p>

---

## What AOTA Adds Over Upstream

| Area | Upstream Fenfa | AOTA |
| :--- | :--- | :--- |
| **Publishing** | Web upload with upload tokens | Standalone `aota` CLI (`aota release publish --json`), direct multipart S3 uploads, crash-safe idempotent upload receipts (`--idempotency-key`), and LAN-first publishing through the office cache |
| **AI Agents & Automation** | — | One-shot Agent onboarding (`install.sh` / `install.ps1` + Skill), remote Streamable HTTP MCP (`/mcp` with `aota_*` tools and `aota://skill`), automatic upload/publish/product issue detection with user-confirmed GitHub issue reporting (`aota issue` / `aota_report_issue`), and machine-readable `aota schema` |
| **Access & Permissions** | Global admin and upload tokens | Admin tokens plus per-person tokens (`ffp_...`) scoped to assigned/created products across Web, CLI, REST, and MCP, plus password-protected and expiring share-link install pages |
| **Signing & Auto iOS Re-signing** | Manual signing before upload | Server-side iOS Ad Hoc signing, Android APK signing, macOS pass-through with local notarization-ticket status, plus automatic background iOS re-signing whenever new test devices are registered with Apple |
| **Office LAN Acceleration** | Direct download or S3/R2 | Shared office LAN cache (`aota-server cache`) with instant office installs (`lan_only: true`), automatic office-IP split routing, private S3 fallback, and cache-offloaded iOS re-signing |
| **Operations & Updates** | — | Batched DingTalk & JSON webhooks (`X-AOTA-Signature`), in-app update check API (`/api/products/<slug>/latest`), per-platform release retention, and scheduled S3 SQLite backups |

### Sparkle updates for macOS

AOTA exposes a Sparkle 2 appcast for each public product at `/sparkle/<product-slug>/appcast.xml`. The publisher creates the Sparkle EdDSA signature during the build and passes it through the CLI or release manifest. AOTA validates the Base64-encoded Ed25519 signature shape, stores it with the release, and emits it as `sparkle:edSignature` without signing or notarizing the macOS package on the server.

```sh
aota release publish \
  --product my-app \
  --version 1.2.3 \
  --build 123 \
  --sparkle-ed-signature '<base64-ed25519-signature>' \
  dist/MyApp-macos-arm64.dmg
```

The same field can be set per artifact with `sparkle_ed_signature` in a publish manifest. A missing signature is accepted for normal publishing, but Sparkle clients cannot verify that update until a signature is supplied. Public `/sparkle/<product-slug>/appcast.xml` is served only when `published=true` and `access_mode=public`; password-protected and share-link-only products intentionally return `404`, and CI/agents should read `access_mode`, `sparkle_feed`, versions, and signatures via authenticated `aota product inspect --json`, `aota release list --json`, or MCP `aota_inspect_product`.

---

## Deploy AOTA Server

### One-Click Serverless Deploy

<p>
  <a href="https://deploy.workers.cloudflare.com/?url=https://github.com/Ahua9527/AOTA"><img src="https://deploy.workers.cloudflare.com/button" alt="Deploy to Cloudflare" /></a>
  &nbsp;
  <a href="https://deploy.cloud.run?git_repo=https://github.com/Ahua9527/AOTA"><img src="https://deploy.cloud.run/button.svg" alt="Run on Google Cloud" /></a>
</p>

- **Cloudflare (Primary, $0/mo Free Tier)**: Provisions Workers + Static Assets + D1 + R2 and runs schema migrations via root [`wrangler.jsonc`](wrangler.jsonc) and [`package.json`](package.json). Zero GCP account needed, $0 egress.
- **Google Cloud Run (Full Native Features)**: Builds the root [`Dockerfile`](Dockerfile) with [`app.json`](app.json) (`zsign`, `apksigner`, desktop icon extraction, Apple API, MCP) backed by Cloudflare D1 & R2. Choose an Always Free region (`us-central1`, `us-east1`, or `us-west1`).

### Docker (Self-Hosted)

Deploy the multi-arch server image (`ghcr.io/ahua9527/aota`, `linux/amd64` & `linux/arm64`) with zero external dependencies in under 3 minutes:

```sh
mkdir -p aota && cd aota
curl -fsSLO https://raw.githubusercontent.com/Ahua9527/AOTA/main/docker-compose.yml
curl -fsSL https://raw.githubusercontent.com/Ahua9527/AOTA/main/.env.example -o .env
# Fill AOTA_PRIMARY_DOMAIN, AOTA_ADMIN_TOKEN (`openssl rand -hex 32`), and AOTA_SECRET_KEY (`openssl rand -base64 32`)
docker compose up -d
```

- **Full Deployment Guide**: [`docs/deployment.md`](docs/deployment.md) (Single Container · Private S3 / Cloudflare R2 · Office LAN Cache · Pure-Env Reference · Upgrading)
- **Serverless Guide (Cloudflare-First / Google Cloud Run)**: [`docs/serverless.md`](docs/serverless.md) (Pure Cloudflare Workers + D1 + R2 Free Tier · Standalone Cloud Run + D1/R2)
- **Templates**: [`docker-compose.yml`](docker-compose.yml) (includes `--profile cache` for office LAN acceleration) · [`.env.example`](.env.example)

---

## Connect Your AI Agent in One Sentence

Copy and send this single sentence to your AI Agent (Claude Code, Codex, Cursor, T3 Code, etc.):

```text
Read https://raw.githubusercontent.com/Ahua9527/AOTA/main/skills/aota/SKILL.md and set up AOTA for me.
```

Your Agent will ask you for two things:
1. **Your AOTA server URL** (e.g., `https://ota.example.com`)
2. **Your AOTA token** (personal `ffp_...` token or admin token from your team administrator — the same token also signs you into `/admin`)

Once you provide them, your Agent automatically detects your OS/architecture, installs the `aota` CLI and Agent Skill, signs in, registers Remote MCP (`/mcp`), and verifies the connection.

### What You Can Ask Your Agent Afterward

- *"Use AOTA to publish a brand-new product from my current build artifacts and make its install page live."*
- *"List all my apps on AOTA and show the latest version of each platform."*
- *"Upload `./dist/MyApp-1.4.0.dmg` and `./dist/MyApp-1.4.0.apk` to `my-app` and verify the release."*
- *"Update the changelog of the latest Android build and publish the product."*

---

## For AI Agents

> [!IMPORTANT]
> If you are an AI Agent setting up or operating AOTA, use the dedicated Agent entry point instead of this README:
>
> - **Agent Guide (raw URL)**: `https://raw.githubusercontent.com/Ahua9527/AOTA/main/skills/aota/SKILL.md` ([`skills/aota/SKILL.md`](skills/aota/SKILL.md))
> - **Auto-Installers**: [`install.sh`](https://github.com/Ahua9527/AOTA/releases/latest/download/install.sh) (macOS/Linux) · [`install.ps1`](https://github.com/Ahua9527/AOTA/releases/latest/download/install.ps1) (Windows) · [All Release Archives](https://github.com/Ahua9527/AOTA/releases/latest)
> - **Over MCP / CLI**: Resource `aota://skill`, `aota skill print`, and `aota schema`

---

## Credits & License

- Built upon **[openprx/fenfa](https://github.com/openprx/fenfa)** — upstream multi-platform app upload & parsing, install pages, UDID binding, Apple Developer API, and S3/R2 storage ([documentation](https://docs.openprx.dev/en/fenfa/)).
- Released under the **[MIT License](./LICENSE)**, same as upstream.
