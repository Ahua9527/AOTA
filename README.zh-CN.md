<div align="center">

# AOTA

**面向研发与测试团队的应用内测分发平台 —— 扫码即装、全平台支持、iOS 新设备自动重签、办公室局域网加速，一句话让你的 AI Agent 自动接入。**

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

## 系统架构

<p align="center">
  <img src="./docs/assets/architecture.zh-CN.png" alt="AOTA 系统架构" width="100%" />
</p>

<p align="center">
  <sub>由 <a href="./docs/assets/architecture.zh-CN.html"><code>docs/assets/architecture.zh-CN.html</code></a> 渲染生成。</sub>
</p>

---

## 相比上游新增的功能

| 方面 | 上游 Fenfa | AOTA |
| :--- | :--- | :--- |
| **发布方式** | 网页上传，使用上传 Token | 独立 `aota` CLI（`aota release publish --json`）、分片直传 S3、重跑/断网不重复的幂等上传回执（`--idempotency-key`）、经办公室缓存优先发布 |
| **AI Agent 与自动化** | — | 一键自动接入（`install.sh` / `install.ps1` + Skill）、远程 Streamable HTTP MCP（`/mcp`，提供 `aota_*` 工具与 `aota://skill`）、上传/发布/创建产品异常自动发现与经用户确认后一键上报 GitHub Issue（`aota issue` / `aota_report_issue`）、机器可读的 `aota schema` |
| **权限与访问控制** | 全局管理员与上传 Token | 管理员 Token 加按产品授权的个人 Token（`ffp_...`），打通 Web、CLI、REST 与 MCP；下载页支持密码保护与有时效的分享链接 |
| **签名与自动重签** | 上传前自行签名 | 服务端 iOS Ad Hoc 自动签名、Android APK 签名；macOS 安装包原样发布并显示本地公证票据检测结果；登记新 iOS 设备后自动在后台重签最新版本 |
| **办公室局域网加速** | 直接下载或 S3/R2 | 共享办公室局域网缓存（`aota-server cache`）：发布即刻内网可装（`lan_only: true`）、按办公室出口 IP 自动分流下载与私有 S3 兜底、缓存侧接管 iOS 重签 |
| **运维与集成** | — | 钉钉 / JSON 合并更新通知与新设备提醒（`X-AOTA-Signature`）、应用内更新检查 API（`/api/products/<slug>/latest`）、按平台保留最近 N 个版本、定时 S3 SQLite 备份 |

### macOS 的 Sparkle 更新

每个公开产品都提供 Sparkle 2 Appcast，地址为 `/sparkle/<product-slug>/appcast.xml`。发布者在构建阶段生成 Sparkle EdDSA 签名，再通过 CLI 或发布清单传入。AOTA 只校验 Base64 编码的 Ed25519 签名格式，将签名随版本保存并原样写入 `sparkle:edSignature`，服务端不会为 macOS 安装包签名或公证。

```sh
aota release publish \
  --product my-app \
  --version 1.2.3 \
  --build 123 \
  --sparkle-ed-signature '<base64-ed25519-signature>' \
  dist/MyApp-macos-arm64.dmg
```

发布清单也可以在单个 artifact 上设置 `sparkle_ed_signature`。没有提供签名时仍允许正常发布，但 Sparkle 客户端无法验证该更新，直到发布者补充签名。公开的 `/sparkle/<product-slug>/appcast.xml` 仅在产品已发布且 `access_mode=public` 时可用；启用密码或分享链接保护后会刻意返回 `404`，CI 与 Agent 请改用已授权的 `aota product inspect --json`、`aota release list --json` 或 MCP `aota_inspect_product` 读取 `access_mode`、`sparkle_feed` 及版本签名元数据。

---

## 快速部署服务端

### Serverless 一键部署

<p>
  <a href="https://deploy.workers.cloudflare.com/?url=https://github.com/Ahua9527/AOTA"><img src="https://deploy.workers.cloudflare.com/button" alt="Deploy to Cloudflare" /></a>
  &nbsp;
  <a href="https://deploy.cloud.run?git_repo=https://github.com/Ahua9527/AOTA"><img src="https://deploy.cloud.run/button.svg" alt="Run on Google Cloud" /></a>
</p>

- **Cloudflare（优先推荐，免费额度 $0/月）**：基于根目录 [`wrangler.jsonc`](wrangler.jsonc) 与 [`package.json`](package.json) 自动创建 D1 与 R2、构建前端资源、执行迁移并部署，无需 GCP 账号且 $0 出站流量。
- **Google Cloud Run（完整原生功能）**：基于根目录 [`Dockerfile`](Dockerfile) 与 [`app.json`](app.json) 构建部署（含 `zsign`、`apksigner`、桌面端图标提取、Apple API、MCP），直连 Cloudflare D1 与 R2；建议选择 Always Free 区域（`us-central1`、`us-east1` 或 `us-west1`）。

### Docker（自托管）

使用官方多架构镜像（`ghcr.io/ahua9527/aota`，支持 `linux/amd64` 与 `linux/arm64`），3 分钟即可完成自托管部署：

```sh
mkdir -p aota && cd aota
curl -fsSLO https://raw.githubusercontent.com/Ahua9527/AOTA/main/docker-compose.yml
curl -fsSL https://raw.githubusercontent.com/Ahua9527/AOTA/main/.env.example -o .env
# 编辑 .env，填写 AOTA_PRIMARY_DOMAIN、AOTA_ADMIN_TOKEN（openssl rand -hex 32）与 AOTA_SECRET_KEY（openssl rand -base64 32）
docker compose up -d
```

- **完整部署文档**：[`docs/deployment.zh-CN.md`](docs/deployment.zh-CN.md)（单机极简 · 私有 S3 / Cloudflare R2 · 办公室局域网缓存 · 纯环境变量配置 · 升级流程）
- **Serverless 部署文档（Cloudflare 优先 / Google Cloud Run）**：[`docs/serverless.zh-CN.md`](docs/serverless.zh-CN.md)（纯 Cloudflare Workers + D1 + R2 免费额度 · 独立 Cloud Run + D1/R2）
- **部署模板**：[`docker-compose.yml`](docker-compose.yml)（内置 `--profile cache` 办公室缓存节点）· [`.env.example`](.env.example) · [`docs/shared-lan-cache.zh-CN.md`](docs/shared-lan-cache.zh-CN.md)

---

## 一句话让你的 AI Agent 自动接入

直接把下面这一句话发给你的 AI Agent（Claude Code、Codex、Cursor、T3 Code 等）：

```text
请阅读 https://raw.githubusercontent.com/Ahua9527/AOTA/main/skills/aota/SKILL.md ，帮我一次性完成 AOTA 接入。
```

发送后，Agent 会向你询问两项信息：
1. **你的 AOTA 服务地址**（例如 `https://ota.example.com`）
2. **你的 AOTA Token**（向团队管理员获取的 `ffp_...` 个人 Token 或管理员 Token；同一个 Token 也可用于登录 `/admin`）

填写完成后，Agent 会自动识别当前系统与 CPU 架构，一并完成 CLI 安装、登录、远程 MCP（`/mcp`）配置、Skill 安装与连通性校验。

### 接入后你可以这样直接指挥 Agent

- 「使用 AOTA 帮我发布一个全新的产品，把当前构建好的安装包上传并公开下载页。」
- 「查看我在 AOTA 上有哪些应用，以及各平台最新版本。」
- 「帮我把 `./dist/MyApp-1.4.0.dmg` 和 `.apk` 上传到 `my-app` 的新版本，并检查结果。」
- 「修改最新 Android 版本的更新日志，确认无误后公开发布。」

---

## Agent 专用入口

> [!IMPORTANT]
> 本 README 仅面向普通使用者。如果你是要接入或操作 AOTA 的 **AI Agent**，请直接从以下入口开始：
>
> - **Agent 完整指南（直链）**：`https://raw.githubusercontent.com/Ahua9527/AOTA/main/skills/aota/SKILL.md`（[`skills/aota/SKILL.md`](skills/aota/SKILL.md)）
> - **自动安装脚本**：[`install.sh`](https://github.com/Ahua9527/AOTA/releases/latest/download/install.sh)（macOS / Linux）· [`install.ps1`](https://github.com/Ahua9527/AOTA/releases/latest/download/install.ps1)（Windows）· [全部 Release 产物](https://github.com/Ahua9527/AOTA/releases/latest)
> - **经由 MCP / CLI**：资源 `aota://skill`、`aota skill print` 与 `aota schema`

---

## 致谢与开源协议

- 基于 **[openprx/fenfa](https://github.com/openprx/fenfa)** 二次开发 —— 上游提供多平台上传与解析、安装页、UDID 绑定、Apple 开发者 API 与 S3/R2 存储（[文档](https://docs.openprx.dev/en/fenfa/)）。
- 基于 **[MIT 协议](./LICENSE)** 开源，与上游一致。
