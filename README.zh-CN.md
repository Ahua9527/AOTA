<div align="center">

# AOTA

**面向研发与测试团队的应用内测分发平台 —— 扫码即装、全平台支持、iOS 新设备自动重签、办公室局域网加速，并支持接入你的 AI Agent。**

<p>
  <a href="./README.md">English</a> &nbsp;·&nbsp; <strong>简体中文</strong>
</p>

<p>
  <img src="https://img.shields.io/badge/Platforms-iOS%20%7C%20iPadOS%20%7C%20Android%20%7C%20macOS%20%7C%20Windows%20%7C%20Linux-1C1C1E?style=flat-square" alt="Platforms" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-34C759?style=flat-square" alt="MIT License" /></a>
</p>

</div>

---

> [!NOTE]
> **上游来源**：AOTA 是基于 **[openprx/fenfa](https://github.com/openprx/fenfa)**（MIT）的二次开发项目，完整保留了上游的提交历史。

---

## AOTA 能做什么

- **一个页面覆盖全平台分发**：支持上传 iOS/iPadOS（`.ipa`）、Android（`.apk`）、macOS（`.dmg`、`.pkg`、`.zip`）、Windows（`.exe`、`.msi`、`.zip`）和 Linux（`.AppImage`、`.deb`、`.rpm`、`.tar.gz`）安装包，生成统一的二维码下载页，自动识别测试人员的设备平台。
- **省心的 iOS 测试体验**：测试人员可在安装页直接自助绑定 iPhone / iPad 的 UDID；管理员将新设备登记到 Apple 后，AOTA 会在后台自动为最新 iOS 版本重签，无需研发重新打包上传。
- **办公室局域网极速安装**：当团队启用了办公室局域网缓存时，发包后办公室设备可立即走内网高速下载安装，无需等待云端同步完成。
- **可控的分享与通知**：支持公开访问、密码保护或带有效期的分享链接；支持新版本发布与待登记 iOS 设备的钉钉 / JSON Webhook 通知，并内置应用内更新检查接口。

---

## 相比上游新增的功能

| 方面 | 上游 Fenfa | AOTA |
| :--- | :--- | :--- |
| **发布方式** | 网页上传，使用上传 Token | 独立 `aota` CLI（`aota release publish --json`）、分片直传 S3、重跑/断网不重复的幂等上传回执（`--idempotency-key`）、经办公室缓存优先发布 |
| **AI Agent 与自动化** | — | 内置 Agent Skill（`aota skill install`）、远程 Streamable HTTP MCP（`/mcp`，提供 `aota_*` 工具与 `aota://skill`）、机器可读的 `aota schema` |
| **权限与访问控制** | 全局管理员与上传 Token | 管理员 Token 加按产品授权的个人 Token（`ffp_...`），打通 Web、CLI、REST 与 MCP；下载页支持密码保护与有时效的分享链接 |
| **签名与自动重签** | 上传前自行签名 | 服务端 iOS Ad Hoc 自动签名、Android APK 签名、macOS 签名与 Apple 公证；登记新 iOS 设备后自动在后台重签最新版本 |
| **办公室局域网加速** | 直接下载或 S3/R2 | 共享办公室局域网缓存（`aota-server cache`）：发布即刻内网可装（`lan_only: true`）、按办公室出口 IP 自动分流下载与私有 S3 兜底、缓存侧接管 iOS 重签 |
| **运维与集成** | — | 钉钉 / JSON 合并更新通知与新设备提醒（`X-AOTA-Signature`）、应用内更新检查 API（`/api/products/<slug>/latest`）、按平台保留最近 N 个版本、定时 S3 SQLite 备份 |

---

## 如何接入你的 AI Agent

向团队管理员获取你的 AOTA 服务地址（例如 `https://ota.example.com`）和专属的个人 Token（`ffp_...` 开头，按授权产品隔离权限）。同一个 Token 既可登录网页管理后台 `/admin`，也可直接用于接入你的 AI Agent。

### 1. 通过远程 MCP 接入

在你的 AI 客户端（Claude Code、Codex、Cursor、T3 Code 等）中配置 Streamable HTTP 类型的 MCP 服务：

- **服务地址（URL）**：`https://<你的 AOTA 域名>/mcp`
- **认证请求头（Header）**：`Authorization: Bearer <你的 Token>`

接入后，Agent 即可直接帮你查看应用和版本、管理平台、修改更新日志以及控制上架/下架。

### 2. 下载并配置 `aota` CLI 与 Agent Skill（用于上传安装包）

MCP 负责应用管理与发布控制，实际安装包二进制需要在构建机通过独立的 `aota` CLI 上传：

#### 一键下载安装（macOS / Linux）

```bash
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in x86_64|amd64) ARCH=amd64 ;; arm64|aarch64) ARCH=arm64 ;; esac

mkdir -p ~/.local/bin
curl -fsSL "https://github.com/Ahua9527/AOTA/releases/latest/download/aota-${OS}-${ARCH}.tar.gz" \
  | tar -xz -C ~/.local/bin aota
chmod +x ~/.local/bin/aota
```

#### 各平台直链下载（[GitHub Releases](https://github.com/Ahua9527/AOTA/releases/latest)）

| 平台 / 产物 | 下载链接 |
| :--- | :--- |
| macOS（Apple Silicon `arm64`） | [`aota-darwin-arm64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-arm64.tar.gz) |
| macOS（Intel `amd64`） | [`aota-darwin-amd64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-darwin-amd64.tar.gz) |
| Linux（`arm64`） | [`aota-linux-arm64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-arm64.tar.gz) |
| Linux（`amd64`） | [`aota-linux-amd64.tar.gz`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-linux-amd64.tar.gz) |
| Windows（`amd64` / `arm64`） | [`aota-windows-amd64.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-amd64.zip) · [`aota-windows-arm64.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-windows-arm64.zip) |
| 独立 Agent Skill 压缩包 | [`aota-skill.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-skill.zip) |
| SHA-256 校验文件 | [`SHA256SUMS`](https://github.com/Ahua9527/AOTA/releases/latest/download/SHA256SUMS) |

#### 登录与安装 Skill

```bash
# 登录并保存服务地址与 Token
printf '%s' "$AOTA_TOKEN" | aota auth login --server https://<你的 AOTA 域名> --token-stdin

# 验证连接状态与当前 Token 权限
aota doctor --json

# 为你的 Agent 工具安装内置的 AOTA Skill
# --target 支持: agents | claude | codex | cursor
aota skill install --target agents
```

### 你可以这样让 Agent 帮你工作

- 「查看我在 AOTA 上有哪些应用，以及各平台最新版本。」
- 「帮我把 `./dist/MyApp-1.4.0.dmg` 和 `.apk` 上传到 `my-app` 的新版本，并检查结果。」
- 「修改最新 Android 版本的更新日志，确认无误后公开发布。」

---

## Agent 专用文档入口

> [!IMPORTANT]
> 本 README 仅面向普通使用者。如果你是要操作 AOTA 的 **AI Agent**，请直接阅读以下入口获取完整的工具规范、命令契约与安全约束：
>
> - **仓库文档**：**[`skills/aota/SKILL.md`](skills/aota/SKILL.md)**
> - **独立安装包**：[`aota-skill.zip`](https://github.com/Ahua9527/AOTA/releases/latest/download/aota-skill.zip)
> - **经由 MCP**：读取资源 `aota://skill` 或拉取 `/mcp` 的 `tools/list`
> - **经由 CLI**：运行 `aota skill print` 或 `aota schema` 获取实时命令、参数、退出码与上传规则

---

## 致谢与开源协议

- 基于 **[openprx/fenfa](https://github.com/openprx/fenfa)** 二次开发 —— 上游提供多平台上传与解析、安装页、UDID 绑定、Apple 开发者 API 与 S3/R2 存储（[文档](https://docs.openprx.dev/en/fenfa/)）。
- 基于 **[MIT 协议](./LICENSE)** 开源，与上游一致。
