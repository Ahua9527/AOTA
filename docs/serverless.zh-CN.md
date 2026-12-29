# Serverless 部署指南（Cloudflare 优先，Google Cloud Run 可选）

AOTA 支持两种独立的 Serverless 部署模式，围绕 **Cloudflare 免费额度** 与 **Google Cloud Always Free 免费额度** 设计。无需服务端签名与包解析时优先使用 **纯 Cloudflare 模式**（零 GCP 依赖、$0 出站流量）；需要完整原生签名（`zsign`、`apksigner`、JRE 21）、桌面端图标提取（`7zz`、`wrestool`、`icotool`）或 MCP 时选择 **独立 Google Cloud Run 模式**。

---

## 两种部署模式对比

| 模式 | 技术栈 | 成本目标 | 功能完整度 | 适用场景 |
| :--- | :--- | :--- | :--- | :--- |
| **1. 纯 Cloudflare 模式（优先推荐）** | 仅 **Cloudflare**（Workers + Static Assets + D1 + R2 + Cron） | **$0/月**（无需 GCP 账号） | 桌面端与已签名移动端 CRUD、R2 分片直传、R2 图标、Sparkle、UDID、Webhook、分享链接、密码访问、个人 Token、CSV 导出 | 无需服务端签名与包解析的团队 |
| **2. 独立 Google Cloud Run（纯 GCP）** | **Google Cloud Run**（`min-instances=0`）+ **Cloud SQL for PostgreSQL**（`DATABASE_URL`）+ **Google Cloud Storage（S3 HMAC）**（可选 Cloud Tasks 与 Cloud Scheduler） | Cloud Run Always Free + Cloud SQL 实例 | **100%**（含 iOS 自动重签、APK 签名、包解析、MCP、多实例安全自动迁移） | 希望全栈托管在 GCP、无需维护常开虚拟机的团队 |
| **3. 独立 Google Cloud Run（混合 D1 & R2/GCS）** | **Google Cloud Run**（`min-instances=0`）+ **Cloudflare D1 REST API** + **Cloudflare R2 或 Google Cloud Storage（S3 HMAC）**（可选 Cloud Tasks 与 Cloud Scheduler） | Always Free 内 **$0/月** | **100%**（含 iOS 自动重签、APK 签名、包解析、MCP） | 需要完整原生能力且希望数据库与存储保持 $0/月 的团队 |

---

## 免费额度预算与控制策略

| 组件 | 免费额度 | AOTA 的控制设计 |
| :--- | :--- | :--- |
| **Cloudflare Workers Static Assets** | 请求不限量、0 CPU ms、单文件上限 25 MiB | 未开启 `run_worker_first`，`/static/front/*` 和 `/static/admin/*` 不消耗 Workers 每日 10 万次配额 |
| **Cloudflare Workers** | 100,000 次请求/天、10 ms CPU/次、128 MB 内存 | 零运行时 npm 依赖，纯 WebCrypto 实现；下载采用 `302` 跳转至 SigV4 预签名 R2 地址；PBKDF2 限制在 `100,000` 次迭代以内 |
| **Cloudflare D1** | 500 万行读/天、10 万行写/天、5 GB 存储、7 天 Time Travel | 完整索引 Schema（`deploy/cloudflare/migrations/0001_init.sql`）；`/api/products/:slug` 使用 `Cache-Control: no-store` 保证轮询实时性，图标使用 `ETag` 缓存、Sparkle appcast 缓存 `max-age=60`；遥测事件通过 `ctx.waitUntil` 异步写入 |
| **Cloudflare R2** | 10 GB-月标准存储、100 万次 A 类/月、1 亿次 B 类/月、**$0 出站流量** | 安装包与产品图标（`s3://uploads/<productID>/icon.png`）全部存储在 R2 |
| **Cloudflare Cron Triggers** | 5 个/账号 | 单个 `*/5 * * * *` 定时任务在 Worker 内投递 Webhook、中止超时分片上传、清理 `object_cleanup_tasks` 并裁剪过期会话 |
| **Google Cloud Run** | 200 万次请求/月、36 万 vCPU-秒/月、18 万 GiB-秒/月、1 GiB 出站/月（`us-central1`/`us-east1`/`us-west1`） | `min-instances=0`、`max-instances=2`、`cpu-throttling=true`、`1 vCPU / 1 GiB`、`--port=8000`；下载直跳 R2，避免占用 GCP 出站流量 |
| **Google Cloud Tasks**（可选） | 100 万次操作/月 Always Free | Cloud Run 模式下用于直传后处理与 iOS 自动重签任务的可靠异步投递 |
| **Google Cloud Scheduler**（可选） | 3 个任务/月 Always Free | Cloud Run 模式下每 5 分钟调用 `/internal/serverless/tick` |

> [!WARNING]
> **GCP 出站流量提示（Cloud Run 模式）：** Cloud Run 从 R2 拉取数据免费，R2 出站也免费；但 Cloud Run 将重签后的 IPA 重新上传至 R2 时，超出 **1 GiB/月** 后会计入 Google Cloud 公网出站流量费用。高频重签大体积 IPA 时建议结合局域网缓存节点或控制包体大小。

---

## 方案一：纯 Cloudflare Serverless 模式（优先推荐）

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/Ahua9527/AOTA)

点击按钮会读取仓库根目录的 [`wrangler.jsonc`](../wrangler.jsonc) 与 [`package.json`](../package.json)，自动构建 `web/front` 与 `web/admin`、创建并绑定 D1（`DB`）和 R2（`BUCKET`）、应用 `deploy/cloudflare/migrations/0001_init.sql` 并完成上线。默认未写死 `PRIMARY_DOMAIN`，因此 `*.workers.dev` 地址开箱即用；绑定自定义域名或后续补充 `R2_ACCESS_KEY_ID` / `R2_SECRET_ACCESS_KEY` 后，即可从 R2 绑定直传切换为 SigV4 预签名下载与分片直传。

如需手动通过 CLI 部署：

### 1. 创建 Cloudflare D1 与 R2

```sh
cd deploy/cloudflare
cp wrangler.toml.example wrangler.toml

# 创建 D1 数据库并应用 Schema
npx wrangler d1 create aota-db
# 将输出的 database_id 填入 wrangler.toml
npx wrangler d1 migrations apply aota-db --remote

# 创建 R2 存储桶（并在控制台创建具备读写权限的 R2 S3 API Token）
npx wrangler r2 bucket create aota-releases
```

在 R2 存储桶上配置 CORS，允许管理端与 CLI 执行分片直传并暴露 `ETag` 响应头。

### 2. 生成密钥并部署

```sh
# 在仓库根目录执行
make cf-assets

cd deploy/cloudflare
openssl rand -hex 32     # ADMIN_TOKEN
openssl rand -base64 32  # SECRET_KEY（可选，32 字节密钥）

npx wrangler secret put ADMIN_TOKEN
npx wrangler secret put R2_ACCESS_KEY_ID
npx wrangler secret put R2_SECRET_ACCESS_KEY
npx wrangler deploy
```

依赖原生 Go / 二进制工具的接口（`/upload`、`/smart-upload`、`/admin/api/parse-app`、`/admin/api/releases/:id/resign`、`/admin/api/products/:id/icon/refresh`、`/admin/api/signing/ios-certificate`、`/mcp` 以及开启服务端签名的直传）会明确返回 `501 COMPUTE_BACKEND_REQUIRED`。

### 3. 验证健康状态

```sh
curl -fsS https://ota.example.com/healthz
```

正常返回包含 `"edge": true` 以及 `"mode": "cloudflare"`。

---

## 方案二：独立 Google Cloud Run 模式（纯 GCP 或混合 Cloudflare D1 & R2）

当需要完整的服务端签名（`zsign`、`apksigner`）、桌面端图标提取、Apple Developer API 或 MCP，并希望按需缩容至 0 时使用此模式。

### 方案 2A：纯 GCP 部署（Cloud Run + Cloud SQL for PostgreSQL + GCS）

无需维护任何常开虚拟机，全栈托管在 Google Cloud 内：

1. **创建 Cloud SQL for PostgreSQL 实例、数据库与账号**（与 Cloud Run 位于同一区域，例如 `us-central1`）：
   ```sh
   gcloud sql instances create aota-pg \
     --database-version=POSTGRES_16 \
     --tier=db-f1-micro \
     --region=us-central1

   gcloud sql databases create aota --instance=aota-pg
   gcloud sql users create aota --instance=aota-pg --password="<强密码>"
   ```
   获取实例连接名（`<project>:<region>:aota-pg`）：
   ```sh
   gcloud sql instances describe aota-pg --format='value(connectionName)'
   ```
2. **创建 GCS 存储桶与 HMAC 凭据**（用于 `https://storage.googleapis.com` 的 S3 兼容预签名下载与分片直传），并在存储桶上配置 CORS 允许管理端与 CLI 直传并暴露 `ETag`。
3. **为 Cloud Run 运行时服务账号授予 IAM 角色**：
   - `roles/cloudsql.client`（通过 `/cloudsql/<project>:<region>:<instance>` Unix Socket 连接 Cloud SQL 必需）
   - `roles/cloudtasks.enqueuer`（启用 `--with-cloud-tasks` 时需要）
4. **使用 [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh) 部署**（生产环境建议通过 Google Secret Manager 挂载 `DATABASE_URL` 及各类密钥）：
   ```sh
   export AOTA_PRIMARY_DOMAIN="https://ota.example.com"
   export AOTA_ADMIN_TOKEN="$(openssl rand -hex 32)"
   export AOTA_SECRET_KEY="$(openssl rand -base64 32)"
   export AOTA_SERVERLESS_SECRET="$(openssl rand -hex 32)"
   export CLOUDSQL_INSTANCE="<project>:us-central1:aota-pg"
   export DATABASE_URL="postgres://aota:<URL编码后的密码>@/aota?host=/cloudsql/${CLOUDSQL_INSTANCE}&sslmode=disable"
   export AOTA_S3_ENDPOINT="https://storage.googleapis.com"
   export AOTA_S3_BUCKET="aota-releases"
   export AOTA_S3_ACCESS_KEY="<gcs-hmac-access-id>"
   export AOTA_S3_SECRET_KEY="<gcs-hmac-secret>"

   ./deploy/gcp/deploy.sh --with-cloud-tasks --with-scheduler
   ```

> [!NOTE]
> **多实例安全迁移与连接池保护**：未显式设置 `AOTA_DB_DRIVER` 时，配置 `DATABASE_URL`（`postgres://`、`postgresql://` 或 libpq `host=...` 格式）会自动启用 `postgres` 驱动。启动阶段 `AutoMigrate` 会在固定连接上加 PostgreSQL 会话级咨询锁（`pg_advisory_lock`），确保 Cloud Run 多实例并发冷启动串行执行迁移且无 DDL 冲突；后续热启动仅需一次探针即可快速跳过。同时在 `AOTA_SERVERLESS=true` 模式下，AOTA 会自动收敛单实例连接池（`MaxOpenConns=5`、`MaxIdleConns=2`），避免扩容实例耗尽 Cloud SQL 连接数。

### 方案 2B：混合 Cloud Run 模式（+ Cloudflare D1 & R2）

[![Run on Google Cloud](https://deploy.cloud.run/button.svg)](https://deploy.cloud.run?git_repo=https://github.com/Ahua9527/AOTA)

点击按钮会使用根目录 [`Dockerfile`](../Dockerfile) 与 [`app.json`](../app.json) 构建镜像、自动生成 `AOTA_ADMIN_TOKEN` 与 `AOTA_SERVERLESS_SECRET`，并交互式引导填写 Cloudflare D1 / R2 参数。请选择 Always Free 区域（`us-central1`、`us-east1` 或 `us-west1`）。如需进一步启用 Cloud Tasks 或 Cloud Scheduler，可运行 [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh) 并传入 `--with-cloud-tasks` / `--with-scheduler`。

#### 1. 准备 Cloudflare D1 与 R2

按方案一创建 D1 数据库与 R2 存储桶，然后在 Cloudflare 控制台创建具备目标数据库 **D1 Edit** 权限的 API Token，记录 `ACCOUNT_ID` 与 `DATABASE_ID`。

#### 2. 部署 Cloud Run 服务

```sh
export AOTA_PRIMARY_DOMAIN="https://ota.example.com"
export AOTA_ADMIN_TOKEN="$(openssl rand -hex 32)"
export AOTA_SECRET_KEY="$(openssl rand -base64 32)"
export AOTA_SERVERLESS_SECRET="$(openssl rand -hex 32)"
export AOTA_D1_ACCOUNT_ID="<cloudflare-account-id>"
export AOTA_D1_DATABASE_ID="<cloudflare-d1-database-id>"
export AOTA_D1_API_TOKEN="<cloudflare-d1-api-token>"
export AOTA_S3_ENDPOINT="https://<account-id>.r2.cloudflarestorage.com"
export AOTA_S3_BUCKET="aota-releases"
export AOTA_S3_ACCESS_KEY="<r2-access-key-id>"
export AOTA_S3_SECRET_KEY="<r2-secret-access-key>"

./deploy/gcp/deploy.sh --with-cloud-tasks --with-scheduler
```

使用 `--with-cloud-tasks` 时，请确保为 Cloud Run 运行时服务账号授予 `roles/cloudtasks.enqueuer` IAM 角色，以便正常投递异步上传和重签任务。

### 验证 Cloud Run 健康状态

```sh
curl -fsS https://<cloud-run-service-url>/healthz
```

### 使用 Google Cloud Storage（S3 HMAC）替代 R2

在以 GCP 为主的 Cloud Run 部署中，可将安装包直接存入与 Cloud Run 同区域的 **Google Cloud Storage** 存储桶（Cloud Run 拉取、解析或重签 IPA 时走同区域内网，无需跨云传输）：

1. 在与 Cloud Run 相同的区域（如 `us-central1`）创建 GCS 存储桶，并在 **Cloud Storage → 设置 → 互操作性 → 服务账号的访问密钥** 为具备目标桶 `roles/storage.objectAdmin` 权限的服务账号生成 HMAC 密钥。
2. 运行 [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh) 前，将 `AOTA_S3_*` 指向 GCS：
   ```sh
   export AOTA_S3_ENDPOINT="https://storage.googleapis.com"
   export AOTA_S3_BUCKET="<你的 GCS 桶名>"
   export AOTA_S3_ACCESS_KEY="<GCS HMAC Access Key>"
   export AOTA_S3_SECRET_KEY="<GCS HMAC Secret>"
   export AOTA_S3_REGION="auto" # 或填桶所在区域，如 us-central1
   ```
3. 按需选择 **私有桶模式**（`AOTA_PRIVATE_S3=true`，`deploy/gcp/deploy.sh` 默认开启，无需授予 `allUsers`，下载 `302` 跳转至 15 分钟有效 SigV4 预签名链接）或 **公开桶模式**（`AOTA_PRIVATE_S3=false`，为 `allUsers` 授予 `roles/storage.objectViewer`，并将 `AOTA_S3_PUBLIC_URL` 设为 `https://storage.googleapis.com/<你的 GCS 桶名>` 或 Cloud CDN 自定义域名）。
4. 如需使用管理台浏览器直传，请通过 `gcloud storage buckets update gs://<你的 GCS 桶名> --cors-file=cors.json` 配置 CORS（允许 `PUT` 并暴露 `ETag`）。完整 CORS 模板与两种模式对比请参阅 [`docs/deployment.zh-CN.md`](deployment.zh-CN.md) 中的 [Google Cloud Storage（S3 HMAC）配置示例](deployment.zh-CN.md#google-cloud-storage-s3-hmac配置示例)。

> [!NOTE]
> Cloud Run 与同区域 GCS 桶之间的通信走 GCP 同区域内网，重签回传不产生跨云公网出站费用；终端用户直接从 GCS 下载仍按 GCS 公网出站流量计费（若更看重 $0 终端下载流量，可继续使用 Cloudflare R2）。

---

## 从 Docker / 本地 SQLite 迁移

1. 导出纯数据 SQL（自动剔除 D1 不支持的事务语句）：
   ```sh
   ./deploy/cloudflare/scripts/export-sqlite-to-d1.sh /path/to/aota.db aota-d1-import.sql
   cd deploy/cloudflare
   npx wrangler d1 migrations apply aota-db --remote
   npx wrangler d1 execute aota-db --remote --file=../../aota-d1-import.sql
   ```
2. 将本地 `uploads/` 中的文件按相同对象键同步至 R2（如 `uploads/<productID>/icon.png`），并将数据库中原本的本地路径更新为 `s3://` 前缀。
3. 保留原有 `AOTA_SECRET_KEY`，确保已加密的签名证书与个人 Token 可正常解密。

---

## 本地测试

```sh
make cf-assets
make cf-test
```

Worker 测试套件直接运行在 Node 26 内置的 `node:sqlite` 上并加载真实的 `deploy/cloudflare/migrations/0001_init.sql`；Go 端 `internal/store/d1` 测试会验证 Schema 一致性与 D1 REST API 协议兼容性。

---

## 安全检查清单

- **禁止提交密钥**：`deploy/cloudflare/wrangler.toml` 已加入 `.gitignore`，敏感变量统一使用 `wrangler secret put` 与 Google Secret Manager。
- **隔离内部接口**：Cloud Run 模式下，`/internal/serverless/*` 仅接受 `X-AOTA-Serverless-Secret` 或 HMAC-SHA256 签名时间戳鉴权（`AOTA_SERVERLESS_SECRET`，至少 16 字节）。
- **数据备份**：远程 PostgreSQL / Cloud SQL 或 D1 环境下，`aota-server` 备份会生成带版本号的 JSON 压缩快照（`backups/aota-<timestamp>.json.gz`）上传至对象存储，可与 Cloud SQL 自动备份或 D1 自带的 7 天 Time Travel 互补。
- **PBKDF2 兼容**：Go 服务端默认使用 600,000 次迭代，而 Cloudflare Workers WebCrypto 硬性限制为 100,000 次。
