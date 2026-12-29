# AOTA 部署指南

AOTA 提供开箱即用的多架构 Docker 镜像（`ghcr.io/ahua9527/aota`，支持 `linux/amd64` 与 `linux/arm64`），内置前后端静态资源、SQLite、iOS/Android 服务端签名工具（`zsign`、`apksigner`、JRE 21）以及只读的 macOS 本地公证票据检测。**主服务端**与可选的**办公室局域网缓存节点**共用同一份镜像。

---

## 部署模式总览

| 模式 | 适用场景 | 组件构成 | 存储方式 |
| :--- | :--- | :--- | :--- |
| **1. 单容器极简版** | 小团队、3 分钟快速自托管 | 1 个容器（`aota`）+ HTTPS 反向代理 | 本地 Docker 卷 |
| **2. 云端对象存储版** | 正式生产环境、低带宽 VPS | 轻量公网 VPS（`aota`）+ S3 / Cloudflare R2 / Google Cloud Storage | 私有 S3 / R2 / GCS + 定时 SQLite 备份 |
| **3. 办公网加速版** | 高频内测、大体积移动端/桌面端安装包 | 公网 VPS（`aota`）+ S3 / R2 + 办公室缓存机（`aota-cache`） | S3 / R2 + 办公室本地高速缓存 |
| **4. Serverless 版（Cloudflare 或纯 GCP）** | 零闲置成本、全球边缘分发或免维护虚拟机 | Cloudflare Workers + D1 + R2，或 Google Cloud Run + Cloud SQL for PostgreSQL + GCS | D1 + R2 或 Cloud SQL + GCS |

完整的 Serverless 部署方案（纯 Cloudflare Serverless 模式、纯 GCP Cloud Run + Cloud SQL + GCS 模式、混合 Cloud Run + Cloudflare D1/R2 模式）请参阅 [`docs/serverless.zh-CN.md`](serverless.zh-CN.md)。

---

## 一、快速部署（单容器极简版）

下载仓库根目录的 [`docker-compose.yml`](../docker-compose.yml) 与 [`.env.example`](../.env.example)：

```sh
mkdir -p aota && cd aota
curl -fsSLO https://raw.githubusercontent.com/Ahua9527/AOTA/main/docker-compose.yml
curl -fsSL https://raw.githubusercontent.com/Ahua9527/AOTA/main/.env.example -o .env
```

生成管理员令牌与签名加密密钥：

```sh
# 1) 管理员访问令牌（用于登录 /admin 与 CLI）
openssl rand -hex 32

# 2) iOS/Android 签名证书加密密钥（32 字节 Base64，启用自动签名必填）
openssl rand -base64 32
```

编辑 `.env`，至少填写 `AOTA_PRIMARY_DOMAIN`、`AOTA_ADMIN_TOKEN` 与 `AOTA_SECRET_KEY`，然后启动：

```sh
docker compose up -d
```

验证服务健康状态：

```sh
curl -fsS http://127.0.0.1:8000/healthz
```

### macOS 的 Sparkle Appcast

仅当产品处于**已发布（`published=true`）、公开访问（`access_mode=public`）**且至少有一个已上架的 `macos` 变体时，AOTA 才对外提供 `https://your-domain.example/sparkle/<product-slug>/appcast.xml`。请在构建机生成 EdDSA 签名，再通过 `--sparkle-ed-signature` 或发布清单中的 `sparkle_ed_signature` 传入。服务端会保留安装包和发布者提供的签名，不执行 macOS 签名、公证或 Sparkle 私钥签名。没有 Sparkle 签名的版本仍可发布，Appcast 中不会包含 `sparkle:edSignature`。

当安装页启用密码（`password`）或仅限分享链接（`link`）保护时，`/sparkle/<product-slug>/appcast.xml` 会刻意返回 HTTP `404`，避免公开泄露受保护的安装包地址与版本元数据（未鉴权的客户端自动更新及轮询 `appcast.xml` 的外部 CI 将不可用）。在受保护分发模式下，请改用已授权的 CLI（`aota product inspect <slug> --json`、`aota release list <slug> --platform macos --json`）或 MCP（`aota_inspect_product`）查看 `access_mode`、`sparkle_feed` 及 macOS 版本、构建号和 `sparkle_ed_signature` 完成版本规划与发布校验。

### 配置 HTTPS 反向代理（iOS 安装必需）

iOS `itms-services://` 在线安装必须通过有效 HTTPS 域名提供服务。以 Caddy 为例：

```caddyfile
ota.example.com {
    request_body {
        max_size 2GB
    }
    reverse_proxy 127.0.0.1:8000
}
```

浏览器访问 `https://ota.example.com/admin`，输入 `AOTA_ADMIN_TOKEN` 即可登录管理控制台。

---

## 二、生产环境推荐（VPS + S3 / Cloudflare R2 / Google Cloud Storage）

将安装包托管到 S3 兼容对象存储（Cloudflare R2、Google Cloud Storage S3 HMAC、AWS S3 或 MinIO），公网 VPS 仅处理网页、权限与签名调度，大幅节省服务器流量与磁盘：

1. 在 `.env` 中开启私有 S3 模式并重启容器（推荐）：
   ```env
   AOTA_PRIVATE_S3=true
   # AWS S3 请填写对应区域（如 ap-southeast-1），Cloudflare R2 与 Google Cloud Storage 保持默认 auto（GCS 也可填桶所在区域如 us-central1）
   AOTA_S3_REGION=auto
   ```
2. 登录 **管理控制台 → 系统设置 → 存储服务**，切换为 **对象存储 (S3 / R2 / GCS)**，填入 Endpoint、Bucket、Access Key ID 与 Secret Access Key 后点击 **保存设置**。
3. 在 **系统设置 → 数据备份** 中开启 **自动定时备份**，将 SQLite 业务元数据定期加密备份到同一存储桶。

> [!TIP]
> **纯环境变量零配置部署**：AOTA 已支持将 `private_s3`、对象存储初始化（`AOTA_STORAGE_TYPE`、`AOTA_S3_*`）与 `lan_cache` 全部通过环境变量配置，无需额外挂载 `config.json`，可直接用于 Docker Compose、Sealos、Coolify 等容器平台。现有 `config.json` 部署方式完全向后兼容。

### Google Cloud Storage（S3 HMAC）配置示例

AOTA 可直接通过 **Google Cloud Storage XML API + HMAC 密钥** 读写 GCS 存储桶，纯 GCP 架构无需再跨云使用 R2。

#### 1. 创建存储桶与服务账号 HMAC 密钥

1. 在 Google Cloud 控制台或使用命令行创建存储桶（例如 `aota-releases`）：
   ```sh
   gcloud storage buckets create gs://aota-releases --location=us-central1 --uniform-bucket-level-access
   ```
2. 创建（或选择）专用服务账号，并在该存储桶上授予 **`Storage Object Admin`**（`roles/storage.objectAdmin`）角色。
3. 在 Google Cloud 控制台进入 **Cloud Storage → 设置（Settings）→ 互操作性（Interoperability）→ 服务账号的访问密钥（Access keys for service accounts）**，点击 **为服务账号创建密钥**，保存生成的 **访问密钥**（`GOOG1E...`）与 **Secret**。

#### 2. 配置 AOTA 参数或环境变量

| 管理台字段 | 环境变量 | 配置值 |
| :--- | :--- | :--- |
| 存储引擎类型 | `AOTA_STORAGE_TYPE` | `s3` |
| 服务端点 (Endpoint) | `AOTA_S3_ENDPOINT` | `https://storage.googleapis.com` |
| 存储桶 (Bucket) | `AOTA_S3_BUCKET` | `<你的 GCS 桶名>` |
| Access Key ID | `AOTA_S3_ACCESS_KEY` | `<服务账号 HMAC Access Key>`（`GOOG1E...`） |
| Secret Access Key | `AOTA_S3_SECRET_KEY` | `<服务账号 HMAC Secret>` |
| 签名区域 | `AOTA_S3_REGION` | `auto`（默认）或桶所在区域（如 `us-central1`、`asia-east1`） |

#### 3. 私有桶 vs. 公开桶两种模式的区别

| 模式 | 配置要点 | 权限与适用场景 |
| :--- | :--- | :--- |
| **私有桶模式（推荐）** | 设置 `AOTA_PRIVATE_S3=true`，**公开访问域名**（`AOTA_S3_PUBLIC_URL`）留空，**不要**给 `allUsers` 授公开读权限 | 下载请求会 `302` 跳转到 15 分钟有效的 SigV4 预签名地址（`https://storage.googleapis.com/<bucket>/<key>`，自动附带 `response-content-disposition` 下载文件名）。完整支持密码访问、临时分享链接与办公室局域网缓存。 |
| **公开桶模式** | 设置 `AOTA_PRIVATE_S3=false`，在桶权限中为 `allUsers` 授予 **`Storage Object Viewer`**（`roles/storage.objectViewer`），并在 **公开访问域名**（`AOTA_S3_PUBLIC_URL`）填写 `https://storage.googleapis.com/<bucket>`（或绑定 Cloud Load Balancer + Cloud CDN 的自定义域名） | 下载请求直接 `302` 跳转到 `<s3_public_url>/<object_key>`，适合公开分发或配合 Cloud CDN 缓存；但对象路径一旦泄露即可绕过安装页直接下载。 |

#### 4. 配置存储桶 CORS（浏览器直传必需）

如通过管理台 Web 界面直传安装包到 GCS 预签名 URL，需为存储桶配置 CORS，允许 `PUT` 请求并暴露 `ETag` 响应头：

```json
[
  {
    "origin": ["https://ota.example.com"],
    "method": ["GET", "HEAD", "PUT", "OPTIONS"],
    "responseHeader": ["Content-Type", "ETag", "Content-Length"],
    "maxAgeSeconds": 3600
  }
]
```

使用 `gcloud`（或 `gsutil`）应用规则：

```sh
gcloud storage buckets update gs://<你的 GCS 桶名> --cors-file=cors.json
# 旧版兼容命令：
# gsutil cors set cors.json gs://<你的 GCS 桶名>
```

> [!NOTE]
> GCS XML API 不支持 S3 批量删除接口（`POST /?delete`），且对不存在对象执行单键 `DELETE` 会返回 `404 NoSuchKey`。AOTA 已自动识别 `storage.googleapis.com`（自定义域名也会在首次回退后缓存），跳过无效批量删除、改用并发限流的单键 `DELETE` 完成 `retain_releases` 保留策略清理与孤儿对象清理，并幂等处理 `404 NoSuchKey`。

---

## 三、办公室局域网缓存加速（可选）

如果团队常在办公室高频发包与装机，可在办公室一台常开设备（Mac、Linux 小主机或 NAS）上使用**同一镜像**启动缓存节点：

1. 使用 `openssl rand -base64 32` 生成主站与缓存共享的 `AOTA_LAN_CACHE_KEY`。
2. 在**公网主站**的 `.env` 中补充以下变量并执行 `docker compose up -d`：
   ```env
   AOTA_PRIVATE_S3=true
   AOTA_LAN_CACHE_ORIGIN=https://lan-ota.example.com
   AOTA_LAN_CACHE_KEY=<共享 Base64 密钥>
   AOTA_OFFICE_NETWORKS=203.0.113.10/32
   AOTA_TRUSTED_PROXIES=127.0.0.1,172.16.0.0/12
   ```
3. 在**办公室缓存机**的 `.env` 中配置 `AOTA_PRIMARY_DOMAIN`、`AOTA_LAN_CACHE_KEY` 与 `AOTA_IMAGE_TAG`，启动 `cache` profile：
   ```sh
   docker compose --profile cache up -d aota-cache
   ```
4. 为 `https://lan-ota.example.com` 配置 HTTPS 反向代理（推荐使用 Caddy + DNS-01 申请公信证书）转发至 `127.0.0.1:8081`。

更详细的跨办公室路由分流、局域网优先发布、iOS 增量重签卸载与验收步骤，请参考 [`docs/shared-lan-cache.zh-CN.md`](shared-lan-cache.zh-CN.md)。

---

## 四、镜像标签与升级流程

GitHub Actions 会自动构建并推送 `linux/amd64` 与 `linux/arm64` 双架构镜像至 `ghcr.io/ahua9527/aota`：

| 镜像标签 | 含义 | 适用场景 |
| :--- | :--- | :--- |
| `vX.Y.Z`（如 `v0.4.0`） | 锁定正式版本 | 生产主站与办公室缓存节点（推荐锁定同一版本） |
| `latest` | 最新正式版本 | 单机自托管快速跟进 |
| `main` / `main-<sha>` | 主分支最新构建 | 测试环境与开发尝鲜 |

### 升级步骤（约 10 秒完成）

```sh
# 修改 .env 中的 AOTA_IMAGE_TAG（如保持 latest 则直接拉取）
docker compose pull
docker compose up -d
```

若启用了办公室缓存节点，**请同步将主站与 `aota-cache` 升级至相同镜像版本**，以确保上传回执与重签协议一致。

### 升级发布端 CLI 与 Agent Skill

```sh
aota update
```

### 从 Fenfa 升级

AOTA 不再读取任何 Fenfa 命名。已有部署在启动新版本前先完成以下几步：

1. **数据库文件**：服务端只打开数据目录里的 `aota.db`，不会打开 `fenfa.db`。数据目录里有 `fenfa.db`、没有 `aota.db`，又没有指定数据库路径时，服务端拒绝启动，不会新建空库。请先停止服务，把 `fenfa.db` 改名为 `aota.db`，旁边的 `fenfa.db-wal`、`fenfa.db-shm`（如有）一并改为 `aota.db-wal`、`aota.db-shm`；或者用 `AOTA_DB_PATH`（或 `-db-path`）指向旧文件。
2. **环境变量**：所有 `FENFA_*` 改为 `AOTA_*`（如 `FENFA_ADMIN_TOKEN` → `AOTA_ADMIN_TOKEN`、`FENFA_DATA_DIR` → `AOTA_DATA_DIR`），办公室缓存机器上的也要改；旧名字不再生效。`AOTA_SECRET_KEY` 必须沿用原来 `FENFA_SECRET_KEY` 的值，否则已保存的签名密钥和个人 Token 明文无法解密。
3. **CLI**：配置文件改为 `~/.config/aota/config.json`（或 `$XDG_CONFIG_HOME/aota/config.json`，或 `AOTA_CONFIG` 指定的路径），不再读取 `~/.config/fenfa/config.json`。把旧文件移过去，或重新运行 `aota auth login`。`FENFA_SERVER`、`FENFA_TOKEN`、`FENFA_PROFILE` 等 CLI 变量也改为 `AOTA_SERVER`、`AOTA_TOKEN`、`AOTA_PROFILE`。

---

## 五、环境变量完整参考

所有环境变量均优先于 `config.json` 中的对应字段（完整 JSON 结构见 [`docs/config.example.json`](config.example.json)）：

| 变量名 | 是否必填 | 默认值 | 说明 |
| :--- | :---: | :--- | :--- |
| `AOTA_ADMIN_TOKEN` | 是* | — | 主管理员令牌（或在 `config.json` 的 `auth.admin_tokens` 中配置） |
| `AOTA_PRIMARY_DOMAIN` | 是 | `http://localhost:8000` | 主站对外 HTTPS 地址（如 `https://ota.example.com`） |
| `AOTA_SECRET_KEY` | 推荐 | — | 32 字节 Base64 密钥，用于加密存储 iOS/Android 签名证书与私钥 |
| `AOTA_PORT` | 否 | `8000` | 服务监听端口 |
| `AOTA_ORGANIZATION` | 否 | `AOTA Distribution` | 组织名称默认值 |
| `AOTA_MCP_ENABLED` | 否 | `false` | 是否开启 `/mcp` 远程 Streamable HTTP MCP 接口 |
| `AOTA_PRIVATE_S3` | 否 | `false` | 开启后对 S3 / R2 / GCS 私有桶签发短效预签名下载链接 |
| `AOTA_S3_REGION` | 否 | `auto` | 对象存储签名区域（Cloudflare R2 与 GCS 保持默认 `auto`，或填桶区域如 `us-central1` / `ap-southeast-1`） |
| `AOTA_LAN_CACHE_ORIGIN` | 否 | — | 办公室缓存节点的 HTTPS 域名 |
| `AOTA_LAN_CACHE_KEY` | 启用缓存时必填 | — | 32 字节 Base64 密钥，用于主站与缓存节点双向鉴权 |
| `AOTA_OFFICE_NETWORKS` | 启用缓存时必填 | — | 逗号分隔的办公室公网出口 CIDR（如 `192.0.2.10/32`） |
| `AOTA_TRUSTED_PROXIES` | 否 | *（空，不信任任意代理）* | 逗号分隔的可信反向代理 IP/CIDR 列表（如 Caddy、Cloudflare 网段） |
| `AOTA_DATA_DIR` | 否 | `data` | SQLite 模式下的数据目录（Docker 内默认 `/data`） |
| `AOTA_DB_PATH` | 否 | `<data_dir>/aota.db` | 显式指定 SQLite 数据库文件路径 |
| `DATABASE_URL` | 否 | — | PostgreSQL / Cloud SQL 连接串（`postgres://...`、`postgresql://...` 或 libpq `host=...`）；未显式设置 `AOTA_DB_DRIVER` 时自动切换为 `postgres` 驱动 |
| `AOTA_DATABASE_URL` | 否 | — | 当 `DATABASE_URL` 未设置时使用的备选 PostgreSQL / Cloud SQL 连接串 |
| `AOTA_DB_DRIVER` | 否 | `sqlite` | 数据库后端驱动：`sqlite`、`postgres` 或 `d1` |
| `AOTA_SERVERLESS` | 否 | `false` | 开启 Serverless 运行模式（默认关闭进程内后台循环与读缓存，并收敛 PostgreSQL 连接池上限） |
| `AOTA_AUTO_MIGRATE` | 否 | `true` | 启动时自动执行 Schema 迁移（PostgreSQL 下通过 `pg_advisory_lock` 支持多实例并发安全启动） |
| `AOTA_SECONDARY_DOMAINS` | 否 | — | 逗号分隔的备用分发域名 |
| `AOTA_BUNDLE_ID_PREFIX` | 否 | `com.aota.profile` | UDID 登记描述文件标识符前缀 |
| `AOTA_SIGNING_DIR` | 否 | — | 可选的宿主机 iOS/Android 签名策略目录 |

---

## 六、运维与安全建议

- **妥善备份密钥**：严禁将 `.env` 或 `config.json` 提交到代码仓库；请安全备份 `AOTA_SECRET_KEY`，一旦遗失将无法解密数据库中已托管的签名证书。
- **避免自动重启打断重签队列**：建议关闭对 `aota` 容器的 Watchtower 自动升级，在业务低峰通过 `docker compose pull && docker compose up -d` 主动发布。
- **反代日志脱敏**：若 Caddy / Nginx 记录完整请求路径与参数，请过滤含凭据的 `a`、`lan`、`ticket` 查询参数。
- **准确配置 `AOTA_TRUSTED_PROXIES`**：位于 Caddy、Nginx 或 Cloudflare 之后时，务必仅填写实际反代地址或网段，防止伪造 `X-Forwarded-For` 绕过办公室出口 IP 判定。
