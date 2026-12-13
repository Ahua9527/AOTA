<div align="center">

# AOTA

**Simple over-the-air (OTA) app distribution for mobile and desktop teams — with instant QR install pages, automated signing, office LAN acceleration, and AI Agent support.**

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

## What AOTA Adds Over Upstream

| Area | Upstream Fenfa | AOTA |
| :--- | :--- | :--- |
| **Publishing** | Web upload with upload tokens | Standalone `aota` CLI (`aota release publish --json`), direct multipart S3 uploads, crash-safe idempotent upload receipts (`--idempotency-key`), and LAN-first publishing through the office cache |
| **AI Agents & Automation** | — | Built-in Agent Skill (`aota skill install`), remote Streamable HTTP MCP (`/mcp` with `aota_*` tools and `aota://skill`), and machine-readable `aota schema` |
| **Access & Permissions** | Global admin and upload tokens | Admin tokens plus per-person tokens (`ffp_...`) scoped to assigned/created products across Web, CLI, REST, and MCP, plus password-protected and expiring share-link install pages |
| **Signing & Auto iOS Re-signing** | Manual signing before upload | Server-side iOS Ad Hoc signing, Android APK signing, macOS signing & Apple notarization, plus automatic background iOS re-signing whenever new test devices are registered with Apple |
| **Office LAN Acceleration** | Direct download or S3/R2 | Shared office LAN cache (`aota-server cache`) with instant office installs (`lan_only: true`), automatic office-IP split routing, private S3 fallback, and cache-offloaded iOS re-signing |
| **Operations & Updates** | — | Batched DingTalk & JSON webhooks (`X-AOTA-Signature`), in-app update check API (`/api/products/<slug>/latest`), per-platform release retention, and scheduled S3 SQLite backups |

---

## Connect Your AI Agent

Ask your team administrator for your AOTA server URL (for example `https://ota.example.com`) and a personal token (`ffp_...`) scoped to your apps — the same token lets you sign in at `/admin` and connect your AI Agent.

### 1. Connect via Remote MCP

Configure your AI client (Claude Code, Codex, Cursor, T3 Code, etc.) to connect to your AOTA server's Streamable HTTP MCP endpoint:

- **URL**: `https://<your-aota-domain>/mcp`
- **Header**: `Authorization: Bearer <your-token>`

Once connected, your Agent can list and inspect your apps, create platform variants, edit changelogs, check release status, and publish builds.

### 2. Install `aota` CLI & Agent Skill (for Uploading Builds)

MCP manages app metadata and publishing, while binary installers are uploaded from your build machine using the standalone `aota` CLI:

#### Quick Install (macOS / Linux)

```bash
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in x86_64|amd64) ARCH=amd64 ;; arm64|aarch64) ARCH=arm64 ;; esac

mkdir -p ~/.local/bin
curl -fsSL "https://github.com/Ahua9527/AOTA/releases/latest/download/aota-${OS}-${ARCH}.tar.gz" \
  | tar -xz -C ~/.local/bin aota
chmod +x ~/.local/bin/aota
```

#### Direct Downloads ([GitHub Releases](https://github.com/Ahua9527/AOTA/releases/latest))

| Target | Download Link |
| :--- | :--- |
| macOS (Apple Silicon `arm64`) | [`aota-darwin-arm64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-arm64.tar.gz) |
| macOS (Intel `amd64`) | [`aota-darwin-amd64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-amd64.tar.gz) |
| Linux (`arm64`) | [`aota-linux-arm64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-arm64.tar.gz) |
| Linux (`amd64`) | [`aota-linux-amd64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-amd64.tar.gz) |
| Windows (`amd64` / `arm64`) | [`aota-windows-amd64.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-amd64.zip) · [`aota-windows-arm64.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-arm64.zip) |
| Standalone Agent Skill Package | [`aota-skill.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-skill.zip) |
| SHA-256 Checksums | [`SHA256SUMS`](https://github.com/Ahua9527/AOTA/releases/latest/download/SHA256SUMS) |

#### Sign In & Install the Skill

```bash
# Sign in once with your server URL and token
printf '%s' "$AOTA_TOKEN" | aota auth login --server https://<your-aota-domain> --token-stdin

# Verify connectivity and token permissions
aota doctor --json

# Install the AOTA Agent Skill into your local agent environment
# Supported --target values: agents | claude | codex | cursor
aota skill install --target agents
```

### Example Requests You Can Give Your Agent

- *"List all my apps on AOTA and show the latest version of each platform."*
- *"Create a variant for macOS arm64, upload `./dist/MyApp-1.4.0.dmg`, and check the release status."*
- *"Update the changelog of the latest Android build and publish the product."*

---

## For AI Agents

> [!IMPORTANT]
> If you are an AI Agent operating AOTA, read the dedicated Agent guide instead of this README:
>
> - **Repository file**: **[`skills/aota/SKILL.md`](skills/aota/SKILL.md)**
> - **Downloadable archive**: [`aota-skill.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-skill.zip)
> - **Over MCP**: Read resource `aota://skill` or inspect `tools/list` on `/mcp`
> - **Via CLI**: Run `aota skill print` or `aota schema` for live commands, flags, exit codes, and upload rules

---

## Credits & License

- Built upon **[openprx/fenfa](https://github.com/openprx/fenfa)** — upstream multi-platform app upload & parsing, install pages, UDID binding, Apple Developer API, and S3/R2 storage ([documentation](https://docs.openprx.dev/en/fenfa/)).
- Released under the **[MIT License](./LICENSE)**, same as upstream.
