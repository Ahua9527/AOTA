<div align="center">

# AOTA

**自托管多平台应用内测分发平台 —— 内置服务端签名、办公室局域网缓存，以及面向 CI 与 AI Agent 的 CLI 与 MCP 服务**

<p>
  <a href="./README.md">English</a> &nbsp;·&nbsp; <strong>简体中文</strong>
</p>

<p>
  <img src="https://img.shields.io/badge/Platform-iOS%20%7C%20iPadOS%20%7C%20Android%20%7C%20macOS%20%7C%20Windows%20%7C%20Linux-1C1C1E?style=flat-square" alt="Platforms" />
  <img src="https://img.shields.io/badge/Go-1.25-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.25" />
  <img src="https://img.shields.io/badge/React-TypeScript-3178C6?style=flat-square&logo=typescript&logoColor=white" alt="React + TypeScript" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-34C759?style=flat-square" alt="MIT License" /></a>
</p>

<p>
  <a href="#核心能力">核心能力</a> &nbsp;·&nbsp;
  <a href="#快速开始">快速开始</a> &nbsp;·&nbsp;
  <a href="#功能指南">功能指南</a> &nbsp;·&nbsp;
  <a href="#配置说明">配置说明</a> &nbsp;·&nbsp;
  <a href="#项目架构">项目架构</a>
</p>

</div>

---

**AOTA** 是面向移动端与桌面端研发团队的自托管应用分发平台。安装包只需上传一次，测试人员通过手机或电脑打开二维码下载页即可一键安装，支持 iOS、iPadOS、Android、macOS、Windows 和 Linux。

服务端（`aota-server`）是单个 Go 可执行程序，内嵌 React + TypeScript 下载前台与管理后台，数据存储在 SQLite（`aota.db`），安装包支持本地卷或 S3/R2 对象存储。在此基础上，AOTA 集成了服务端签名与 Apple 公证、iOS UDID 绑定与新设备自动重签、办公室局域网加速缓存，以及面向 CI Runner 和 AI Agent 的独立 CLI（`aota`）、Agent Skill 和远程 Streamable HTTP MCP 服务。

---

## 核心能力

| 模块 | 能力说明 |
| :--- | :--- |
| **多平台 OTA 分发** | 支持 iOS/iPadOS（`.ipa`、`itms-services://` 在线安装与 UDID `.mobileconfig` 绑定）、Android（`.apk`）、macOS（`.dmg`、`.pkg`、`.zip`）、Windows（`.exe`、`.msi`、`.zip`）、Linux（`.AppImage`、`.deb`、`.rpm`、`.tar.gz`）。 |
| **服务端与缓存侧签名** | iOS Ad Hoc 自动申请描述文件并签名（`zsign`）、Android APK 签名（`apksigner`）、macOS Developer ID 签名及 Apple 公证装订（`rcodesign`），签名私钥与证书通过 `AOTA_SECRET_KEY` 加密落盘。 |
| **iOS 新设备自动重签** | 管理员将新设备登记到 Apple 后，自动在后台为缺少该设备的 iOS 最新版本重新签名——启用了办公室缓存时由缓存机就近重签，否则在服务端完成。 |
| **办公室共享局域网缓存** | 在办公室运行 `aota-server cache`，支持局域网优先发布（`lan_only: true`，办公室即刻安装，后台异步传 S3）、按办公室出口 IP 自动分流（短时缓存票据 + 私有 S3 兜底）以及缓存侧 iOS 重签。 |
| **独立纯 Go CLI（`aota`）** | `CGO_ENABLED=0` 零依赖客户端，自动识别产物平台与架构、分片直传 S3、支持批量发布，并提供崩溃/重跑安全的上传回执（`pending-uploads/` 与 `--idempotency-key`）。 |
| **Agent Skill 与远程 MCP** | 内置 Agent Skill（`aota skill install --target agents`）、机器可读的 `aota schema`，以及 Streamable HTTP `/mcp` 接口（`aota_*` 工具、资源 `aota://skill` 与提示词 `aota_release_workflow`）。 |
| **访问控制与个人 Token** | 下载页支持公开、访问密码（PBKDF2）与有时效的分享链接；除全局管理员 Token 外，支持按产品授权的个人 Token（`ffp_...`），打通 CLI、REST、MCP 与管理后台。 |
| **运维与集成** | 钉钉机器人与通用 JSON 更新/新设备通知（`X-AOTA-Signature`）、应用内无鉴权更新检查接口、按平台保留最近 N 个版本、以及定时一致 SQLite 快照备份（`VACUUM INTO` → S3/R2）。 |

---

## 快速开始

### 1. 启动服务端（Docker）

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

浏览器打开 `/admin` 并输入 `AOTA_ADMIN_TOKEN` 即可登录；也可以将填写好的 [`docs/config.example.json`](docs/config.example.json) 只读挂载到 `/app/config.json`。

### 2. 独立客户端（`aota`）与 Agent Skill

使用 `make client` 构建纯 Go 客户端（需 Go 1.25.8+；使用 `make server` 或 `make run` 构建完整服务端另需 Node.js 与 C 编译器）：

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

### 3. 启动办公室局域网缓存（可选）

当安装包存放在私有 S3/R2 时，可以在办公室机器（前置 TLS 反代如 Caddy）用同一版本的 `aota-server` 运行缓存模式：

```bash
export AOTA_LAN_CACHE_KEY="<与 VPS 相同的 32 字节 base64 密钥>"
aota-server cache \
  --origin https://ota.example.com \
  --listen 127.0.0.1:8081 \
  --dir /data/lan-cache
```

详细的多办公室缓存、Caddy 反代、防火墙与局域网优先发布流程见 [`docs/shared-lan-cache.zh-CN.md`](docs/shared-lan-cache.zh-CN.md)。

---

## 功能指南

### 服务端签名与 iOS 自动重签

- **加密存储签名材料**：设置 `AOTA_SECRET_KEY`（用 `openssl rand -base64 32` 生成 32 字节随机值）后，管理后台 `/admin/api/signing/secrets` 上传的证书、密钥与描述文件都会加密存在 SQLite 中；数据库里的签名配置优先于文件目录配置 `AOTA_SIGNING_DIR`（参见 [`internal/server/handlers/release_signing.go`](internal/server/handlers/release_signing.go)）。
- **iOS Ad Hoc 与 Apple 开发者 API**：在「系统设置」配置 App Store Connect API 密钥，可直接通过接口 `POST /admin/api/signing/ios-certificate` 申请 Apple Distribution 证书（会占用团队一个证书名额）。测试人员通过 `/udid/profile.mobileconfig` 绑定设备并由管理员在后台登记到 Apple 后，AOTA 会自动重签所有启用服务端签名、且 Ad Hoc 描述文件尚未包含该设备的 iOS 平台最新版本，并自动清理 AOTA 此前为同一 Bundle ID 创建的旧 Ad Hoc 描述文件。
- **Android 与 macOS 公证**：Android `.apk` 在服务端使用 `apksigner` 签名；开启自动签名公证的 macOS 平台由服务端或构建链完成签名与公证；未开启自动签名的 macOS 平台上传时强制通过 `rcodesign staple` 在线校验 Apple 公证记录（dmg / pkg 须本身已完成 Developer ID 签名与公证，zip 须包含单个已公证的 `.app`），未公证直接返回 `422 NOT_NOTARIZED`。

### 办公室局域网缓存与幂等上传回执

- **局域网优先发布**：配置 S3 存储且服务端返回可达的 `lan_cache.origin` 时，`aota release upload` / `aota release publish` 会先把包传给办公室缓存机。缓存机本地解析并签名后落盘，向 VPS 登记为 `lan_only: true`（`aota release list` 显示 `uploading (office only)`），办公室设备立刻可以安装；缓存随后在后台将文件上传到 S3（断点状态保存在 `.pending/`），上传完成后版本自动变为 `public`。需要跳过缓存直传 S3 时传入 `--no-lan-cache`。
- **分片直传 S3**：不经过缓存时（或使用 `AOTA_SIGNING_DIR` / macOS 签名策略的变体），CLI 将安装包分片直接传到 S3，服务端随后在后台按需完成解析、签名或公证。
- **幂等上传回执**：当服务端 `/admin/api/upload-config` 返回 `upload_receipts: true`（缓存返回 `X-AOTA-Upload-Receipts: 1`）时，CLI 上传前会在 `~/.config/aota/pending-uploads/` 记下请求号，待整次上传（含批量发布时的 `--public`）确认成功后清除。网络中断或报错后原样重跑同一命令，CLI 会先向 `/admin/api/upload-receipts` 查询并直接回放已登记的版本，不会重复登记；CI 流水线也可用 `--idempotency-key` 显式指定固定请求号。
- **分流下载**：来自 `server.lan_cache.office_networks` 网段的请求会先探测缓存（2 秒超时，并校验 `X-AOTA-SHA256` 响应头），通过后签发 5 分钟有效期的缓存票据实现内网高速下载；外网或缓存未就绪时自动签发 15 分钟有效的私有 S3 地址兜底。

### 远程 MCP（`/mcp`）与 Agent Skill

设置 `AOTA_MCP_ENABLED=true`（或 `server.mcp_enabled`）并配置有效的 HTTP/HTTPS `AOTA_PRIMARY_DOMAIN` 后，即可通过 Streamable HTTP 连接 `/mcp`（请求头带 `Authorization: Bearer <管理员或个人 Token>`）：

- **可用工具**：`aota_list_products`、`aota_inspect_product`、`aota_create_product`、`aota_ensure_variant`、`aota_update_product`、`aota_update_variant`、`aota_update_release`、`aota_publish_product`、`aota_unpublish_product`、`aota_delete_product`、`aota_delete_variant`、`aota_delete_release`；管理员 Token 额外提供 `aota_list_events` 和 `aota_list_devices`。所有删除工具都要求 `confirm` 参数精确重复资源的 `prd_` / `var_` / `rel_` ID。
- **资源与提示词**：资源 `aota://skill`（对应 [`skills/aota/SKILL.md`](skills/aota/SKILL.md) 全文）与提示词模板 `aota_release_workflow`。
- **协作流程**：安装包二进制不经 MCP 传输 —— 通过 MCP 创建或查找产品/平台后，在构建机用 `aota release upload --variant <id> --json` 上传安装包，再经 `aota_inspect_product` 确认并按需执行 `aota_publish_product`。
- **反向代理注意**：MCP 校验请求的 `Host` 必须匹配 `primary_domain`、`secondary_domains` 或环回地址，反向代理务必保留原始 `Host` 头，否则会返回 HTTP `403`。

### 个人 Token 与下载页访问控制

- **按产品授权的个人 Token（`ffp_...`）**：管理员可在后台「Token」页或通过 `aota token create|update|rotate|delete` 为成员签发个人 Token。持有人仅能查看和管理被分配给自己的产品以及自己新建的产品，在 CLI、REST、MCP 和管理后台保持一致；系统设置、设备、分发记录、Apple 注册与 Token 管理仍仅对管理员 Token 开放。服务端设置 `AOTA_SECRET_KEY` 时会在库中加密保存一份明文以便日后再次复制；未设置时仅在创建或轮转时返回一次明文。
- **下载页访问控制**：每个产品安装页默认公开，也可设为 **需要密码**（加盐 PBKDF2 哈希存储）或 **仅限分享链接**（`/products/<slug>?s=<token>`，支持 1 / 7 / 30 天有效期）。验证通过后浏览器下发 `HttpOnly` Cookie（`aota_access_*`）；产品 JSON 中的下载与 iOS 清单地址附带 24 小时有效的签名参数 `a`，以适配 iOS 系统安装器不带 Cookie 请求的场景。开启 `server.private_s3: true` 可保证私有产品在鉴权通过后才签发限时 S3 下载 URL。

### 更新通知、更新检查、版本保留与备份恢复

- **Webhook 通知**：按产品配置钉钉自定义机器人或通用 JSON Webhook。同一产品 2 分钟内的连续上传会合并为一条 `release.published` 通知；未登记到 Apple 的新 iOS 设备会触发一次 `device.pending` 提醒。JSON 请求头附带 `User-Agent: AOTA-Webhook`、`X-AOTA-Event`，设置密钥后携带 `X-AOTA-Signature: sha256=<HMAC-SHA256(secret, body) 十六进制>`。
- **应用内更新检查 API**：免鉴权查询最新版本：
  `GET /api/products/<产品 ID 或路径别名>/latest?platform=ios|android|macos|windows|linux&arch=...&channel=...&build=...`
  在已上架平台中返回构建号最高（其次上传最新）的版本，传入 `build` 时包含 `update_available`，公开产品附带 `download_url`（无匹配返回 `404`）。
- **按平台版本保留**：在产品设置 `retain_releases`（`0` 表示全部保留），每次上传后自动清理超出数量的旧版本记录及对应安装包。
- **SQLite 定时备份与恢复**：在后台启用定时 S3/R2 备份（间隔 `1–168` 小时、保留 `1–365` 份）或调用 `POST /admin/api/backup/run` 手动备份。服务端通过 `VACUUM INTO` 生成一致性快照并 gzip 上传为 `backups/aota-<UTC>.db.gz`（库内含 S3 凭据与 Apple 私钥，存储桶务必设为私有）。恢复步骤：
  1. 下载并解压备份文件：`gunzip aota-<时间>.db.gz`。
  2. 停止服务端容器：`docker stop aota`。
  3. 用解压出的文件替换 `/data/aota.db`，并删除同目录下的 `aota.db-wal` 和 `aota.db-shm`（如有）。
  4. 使用**相同的 `AOTA_SECRET_KEY`** 启动容器（解密库内签名材料必需）：`docker start aota`。

---

## 配置说明

完整 JSON 配置文件结构参见 [`docs/config.example.json`](docs/config.example.json)，全部 HTTP 路由见 [`internal/server/router.go`](internal/server/router.go)。

### 服务端环境变量

| 变量名 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `AOTA_ADMIN_TOKEN` | — | 管理员 Token（未在 `config.json` 中配置 `auth.admin_tokens` 时必填）。 |
| `AOTA_SECRET_KEY` | — | 32 字节随机值 base64（`openssl rand -base64 32`），用于加密库内签名材料与 Token 明文副本。 |
| `AOTA_PRIMARY_DOMAIN` | `http://localhost:8000` | 服务主域名 Origin（开启 `AOTA_MCP_ENABLED=true` 时须为有效 HTTP/HTTPS Origin）。 |
| `AOTA_PORT` | `8000` | HTTP 监听端口（可用 `--port` 覆盖）。 |
| `AOTA_DATA_DIR` | `data`（容器内 `/data`） | SQLite 数据目录，存放 `aota.db`（可用 `--data-dir` 覆盖）。 |
| `AOTA_DB_PATH` | `<data_dir>/aota.db` | 显式指定 SQLite 数据库文件路径（可用 `--db-path` 覆盖）。 |
| `AOTA_MCP_ENABLED` | `false` | 设为 `true` 时启用 `/mcp` Streamable HTTP 服务。 |
| `AOTA_SIGNING_DIR` | — | 可选文件目录签名配置回退路径（`<variant_id>/policy.json`）。 |
| `AOTA_LAN_CACHE_KEY` | — | 32 字节 base64 共享密钥（`openssl rand -base64 32`），用于服务端与办公室缓存双向鉴权。 |
| `AOTA_S3_REGION` | `auto` | S3 Region（Cloudflare R2 保持默认 `auto`，AWS S3 填写对应桶区域）。 |

### CLI 配置与环境变量

优先级：**命令行参数** → **`AOTA_*` 环境变量** → **`~/.config/aota/config.json`（`0600`）**。

- `AOTA_SERVER` / `AOTA_URL`：服务端地址（对应 `--server` / `--url`）。
- `AOTA_TOKEN`：管理员或个人 Token（`ffp_...`，对应 `--token`）。
- `AOTA_UPLOAD_URL`：可选独立上传域名（对应 `--upload-server`）。
- `AOTA_PROFILE`：指定使用的 Profile 名称（对应 `--profile`）。
- `AOTA_CONFIG`：显式指定 CLI 配置文件路径（对应 `--config`）。

---

## 项目架构

```text
cmd/
  aota/                  纯 Go CLI 入口（CGO_ENABLED=0）
  server/                服务端与局域网缓存入口（aota-server [serve|cache|version]）
internal/
  apple/                 App Store Connect API 客户端与证书/描述文件工具
  cli/                   CLI 子命令、安装包解析检测、schema 与上传回执
  client/                HTTP SDK 与 CLI 多环境配置解析
  config/                服务端配置与环境变量加载
  lancache/              办公室缓存同步、HMAC 下载票据、后台 S3 上传与重签调度
  s3/                    S3/R2 预签名与分片直传客户端
  server/                Gin 路由、鉴权中间件、Streamable HTTP MCP 与各业务处理器
  store/                 GORM 数据模型与 SQLite 表迁移
  web/                   内嵌的前台与后台构建产物
web/
  front/                 React + TypeScript 公网下载安装页
  admin/                 React + TypeScript 管理后台
skills/
  aota/                  内嵌 Agent Skill（SKILL.md）
docs/
  config.example.json    服务端配置模板
  shared-lan-cache.zh-CN.md  多办公室共享局域网缓存配置指南
```

### 本地开发与测试

```bash
# 构建前后端静态资源、服务端与 CLI
make build

# 运行格式检查、go vet 与全部单元测试
make front admin
make lint
make test
```

---

## 开源协议

本项目基于 **[MIT License](./LICENSE)** 开源。
