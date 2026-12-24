# Serverless 部署指南（Cloudflare 优先，Google Cloud 其次）

AOTA 支持完整的 Serverless 化部署，并围绕 **Cloudflare 免费额度** 与 **Google Cloud Always Free 免费额度** 进行深度优化。Cloudflare 承担 95%–99% 的访问流量、全部数据库存储以及全部安装包与图标的存储和分发（$0 流量费）；Google Cloud Run 仅在需要原生签名工具（`zsign`、`apksigner`、JRE 21）、桌面图标提取（`7zz`、`wrestool`、`icotool`）或 MCP 服务时按需唤醒并在空闲时缩容至 0。

---

## 三种部署模式对比

| 模式 | 技术栈 | 成本目标 | 功能完整度 | 适用场景 |
| :--- | :--- | :--- | :--- | :--- |
| **Tier 1：混合模式（推荐）** | **Cloudflare**（Workers + Static Assets + D1 + R2 + Cron）+ **Google Cloud Run**（`min-instances=0`） | 免费额度内 **$0/月** | **100%**（含 iOS 自动重签、APK 签名、包解析、MCP） | 完整生产功能且零闲置服务器成本 |
| **Tier 2：纯 Cloudflare 独立模式** | 仅 **Cloudflare**（Workers + Static Assets + D1 + R2 + Cron，`COMPUTE_ORIGIN=""`） | **$0/月**（无需 GCP 账号） | 桌面端与已签名移动端 CRUD、R2 直传、Sparkle、UDID、Webhook、分享链接、密码访问 | 无需服务端签名与包解析的团队 |
| **Tier 3：独立 Cloud Run 模式** | **Google Cloud Run** + **Cloudflare D1 REST API** + **Cloudflare R2**（可选 Cloud Tasks 与 Cloud Scheduler） | Always Free 内 **$0/月** | **100%** | 希望由 Cloud Run 统一承接入口的团队 |

---

## 免费额度预算与控制策略

| 组件 | 免费额度 | AOTA 的控制设计 |
| :--- | :--- | :--- |
| **Cloudflare Workers Static Assets** | 请求不限量、0 CPU ms、单文件上限 25 MiB | 未开启 `run_worker_first`，`/static/front/*` 和 `/static/admin/*` 不消耗 Workers 每日 10 万次配额 |
| **Cloudflare Workers** | 100,000 次请求/天、10 ms CPU/次、128 MB 内存 | 零运行时 npm 依赖，纯 WebCrypto 实现；下载采用 `302` 跳转至 SigV4 预签名 R2 地址；独立模式 PBKDF2 限制在 `100,000` 次迭代以内 |
| **Cloudflare D1** | 500 万行读/天、10 万行写/天、5 GB 存储、7 天 Time Travel | 完整索引 Schema（`deploy/cloudflare/migrations/0001_init.sql`）；`/api/products/:slug` 使用 `Cache-Control: no-store` 确保自动重签轮询及时生效，图标使用 `ETag` 缓存、Sparkle appcast 缓存 `max-age=60`；遥测事件通过 `ctx.waitUntil` 异步写入 |
| **Cloudflare R2** | 10 GB-月标准存储、100 万次 A 类/月、1 亿次 B 类/月、**$0 出站流量** | 安装包与产品图标（`s3://uploads/<productID>/icon.png`）全部存储在 R2 |
| **Cloudflare Cron Triggers** | 5 个/账号 | 单个 `*/5 * * * *` 定时任务直接在 Worker 内投递 Webhook、清理过期上传，**仅在 D1 存在重计算任务时才唤醒 Cloud Run** |
| **Google Cloud Run** | 200 万次请求/月、36 万 vCPU-秒/月、18 万 GiB-秒/月、1 GiB 出站/月（`us-central1`/`us-east1`/`us-west1`） | `min-instances=0`、`max-instances=2`、`cpu-throttling=true`、`1 vCPU / 1 GiB`；下载直跳 R2，避免占用 GCP 出站流量 |
| **Google Cloud Tasks**（可选） | 100 万次操作/月 Always Free | 用于直传后处理与 iOS 自动重签任务的可靠异步投递 |
| **Google Cloud Scheduler**（可选） | 3 个任务/月 Always Free | 仅 Tier 3（独立 Cloud Run）需要定时调用 `/internal/serverless/tick` |

> [!WARNING]
> **出站流量提示（Tier 1 与 Tier 3）：** Cloud Run 从 R2 拉取数据免费，R2 出站也免费；但 Cloud Run 将重签后的 IPA 重新上传至 R2 时，超出 **1 GiB/月** 后会计入 Google Cloud 公网出站流量费用。高频重签大体积 IPA 时建议结合局域网缓存节点或控制包体大小。

---

## 快速部署（Tier 1：Cloudflare + Cloud Run 混合模式）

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

### 2. 生成共享密钥

```sh
openssl rand -hex 32     # AOTA_ADMIN_TOKEN / ADMIN_TOKEN
openssl rand -base64 32  # AOTA_SECRET_KEY / SECRET_KEY（32 字节签名证书加密密钥）
openssl rand -hex 32     # AOTA_D1_PROXY_SECRET / D1_PROXY_SECRET
openssl rand -hex 32     # AOTA_SERVERLESS_SECRET / SERVERLESS_SECRET
openssl rand -hex 32     # AOTA_EDGE_SECRET / EDGE_SECRET
```

### 3. 构建前端资源并部署 Cloudflare Worker

```sh
# 在仓库根目录执行
make cf-assets

cd deploy/cloudflare
npx wrangler secret put ADMIN_TOKEN
npx wrangler secret put D1_PROXY_SECRET
npx wrangler secret put SERVERLESS_SECRET
npx wrangler secret put EDGE_SECRET
npx wrangler secret put R2_ACCESS_KEY_ID
npx wrangler secret put R2_SECRET_ACCESS_KEY
npx wrangler deploy
```

> [!TIP]
> 若只需要 **Tier 2（纯 Cloudflare 独立模式）**，至此即可结束，保持 `wrangler.toml` 中 `COMPUTE_ORIGIN = ""`。依赖原生二进制工具的接口（`/upload`、`/smart-upload`、`/admin/api/parse-app`、`/admin/api/releases/:id/resign`、`/admin/api/products/:id/icon/refresh`、`/mcp`）会明确返回 `501 COMPUTE_BACKEND_REQUIRED`。

### 4. 部署 Google Cloud Run 计算后端

```sh
export AOTA_PRIMARY_DOMAIN="https://ota.example.com"
export AOTA_ADMIN_TOKEN="<与 Worker 相同>"
export AOTA_SECRET_KEY="<与 Worker 相同>"
export AOTA_D1_PROXY_URL="https://ota.example.com/_internal/d1"
export AOTA_D1_PROXY_SECRET="<与 Worker 相同>"
export AOTA_SERVERLESS_SECRET="<与 Worker 相同>"
export AOTA_EDGE_SECRET="<与 Worker 相同>"
export AOTA_S3_ENDPOINT="https://<account-id>.r2.cloudflarestorage.com"
export AOTA_S3_BUCKET="aota-releases"
export AOTA_S3_ACCESS_KEY="<r2-access-key-id>"
export AOTA_S3_SECRET_KEY="<r2-secret-access-key>"

./deploy/gcp/deploy.sh --with-cloud-tasks
```

使用 `--with-cloud-tasks` 时，请确保为 Cloud Run 运行时服务账号授予 `roles/cloudtasks.enqueuer` IAM 角色，以便正常投递异步上传和重签任务。

将输出的 Cloud Run 服务地址填入 `deploy/cloudflare/wrangler.toml` 的 `COMPUTE_ORIGIN`，再次执行 `npx wrangler deploy` 即可完成联调。

### 5. 验证健康状态

```sh
curl -fsS https://ota.example.com/healthz
```

正常返回包含 `"edge": true` 以及 `"mode": "hybrid"`（或 `"cloudflare-standalone"`）。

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

Worker 测试套件直接运行在 Node 26 内置的 `node:sqlite` 上并加载真实的 `deploy/cloudflare/migrations/0001_init.sql`；Go 端 `internal/store/d1` 测试会验证 Schema 一致性并与真实的 TypeScript D1 桥接代码进行跨运行时联调。

---

## 安全检查清单

- **禁止提交密钥**：`deploy/cloudflare/wrangler.toml` 已加入 `.gitignore`，敏感变量统一使用 `wrangler secret put` 与 Google Secret Manager。
- **保护 Cloud Run 源站**：配置 `EDGE_SECRET` / `AOTA_EDGE_SECRET` 后，绕过 Cloudflare 直连 Cloud Run 的业务请求将返回 `403`。
- **隔离内部接口**：Worker 在公网域名屏蔽 `/internal/serverless/*`，内部任务仅接受合法 HMAC 或共享密钥调用。
- **数据备份**：远程 D1 环境下备份会生成带版本号的 JSON 压缩快照（`backups/aota-<timestamp>.json.gz`）上传至 R2，可与 D1 自带的 7 天 Time Travel 互补。
- **PBKDF2 兼容**：Docker 版默认使用 600,000 次迭代，而 Cloudflare Workers WebCrypto 硬性限制为 100,000 次；混合模式下会自动由 Cloud Run 完成旧哈希校验。
