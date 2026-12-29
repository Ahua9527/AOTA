# AGENTS.md — AOTA 工程入口与协作规范

## 1. 项目定位与既有核心约束

- **项目定位**：AOTA 是基于 `openprx/fenfa` 二次开发的多平台 OTA 应用分发平台，包含纯 Go 客户端 CLI（`cmd/aota`）、Go 服务端与局域网缓存节点（`cmd/server`，支持 SQLite 与 Cloudflare D1）、双前端 SPA（`web/front` 安装页、`web/admin` 管理台）以及 Cloudflare Workers / Google Cloud Run Serverless 部署方案。
- **核心架构与既有约定（完整保留并扩展 `CLAUDE.md` 规范）**：
  - 执行 `go test ./...` 或 `go vet ./...` 之前，必须先运行 `make front admin`（`internal/web/embed.go` 通过 `//go:embed` 嵌入 `internal/web/dist/`）。
  - 始终通过 `go vet ./...` 校验，并确保 `cmd/aota` 在 `CGO_ENABLED=0` 下保持纯 Go 构建（严禁引入 `internal/web`、`internal/server`、`internal/store` 或 SQLite/CGO 依赖，由 `cmd/aota/boundary_test.go` 与 CI 强制守护）。
  - 保持 `cmd/`、`internal/`、`skills/` 下的 Go 源码 `gofmt` 整洁（`internal/config/repo_lint_test.go` 的 `TestGoFmtClean`）。
  - 保持所有 Markdown 文件中的相对链接及反引号引用的 `docs/`、`skills/` 路径真实存在（`TestMarkdownLinksAndDocPathsValid`）；根目录 `CLAUDE.md` 保持精简（<= 512 字节，`TestRootAgentInstructionsConcise`）。
  - 变更数据表或字段时，必须同步维护 Go GORM 模型（`internal/store/models.go`、`internal/store/migrations.go`）与 Cloudflare D1 迁移脚本（`deploy/cloudflare/migrations/0001_init.sql`），保持 schema 一致性（`internal/store/d1_schema_test.go`）。

### Orca 通用工作流入口

```yaml
# BEGIN ORCA-WORKFLOW v1
schema: 1
project: Ahua9527/AOTA
default_branch: main
object_format: sha1
requirements: [README.md, docs/deployment.md, docs/serverless.md]
lessons: [CLAUDE.md]
commands:
  # 仅从受信默认分支读取命令；每条命令均对照 Makefile / package.json / .github/workflows/release.yml 核实。
  cwd: .
  bootstrap: make front admin
  build: make client && make server
  incremental: >-
    CGO_ENABLED=0 go build -o /dev/null ./cmd/aota &&
    CGO_ENABLED=0 go test ./cmd/aota ./internal/config ./internal/client ./internal/apple ./internal/s3 ./internal/lancache ./internal/issuereport &&
    npm --prefix web/front test &&
    npm --prefix web/admin run check:guards &&
    make cf-test
  full: make client && make front admin && make lint && make test && make cf-test
  package_check: >-
    CGO_ENABLED=0 go build -trimpath -o /dev/null ./cmd/aota &&
    make cf-assets &&
    make cf-test
risk:
  # 从仓库根匹配；改名检查新旧路径，删除也计入；单文件与批次均取最高风险级别。
  low:
    - "docs/**"
    - "*.md"
    - "skills/aota/**"
    - ".env.example"
  medium:
    - "cmd/aota/**"
    - "cmd/server/**"
    - "internal/cli/**"
    - "internal/client/**"
    - "internal/config/**"
    - "internal/issuereport/**"
    - "internal/server/handlers/**"
    - "internal/server/spa.go"
    - "internal/web/**"
    - "skills/embed.go"
    - "web/front/**"
    - "web/admin/**"
    - "deploy/cloudflare/src/edge_public.ts"
    - "deploy/cloudflare/src/edge_standalone.ts"
    - "deploy/cloudflare/src/cron.ts"
    - "deploy/cloudflare/src/index.ts"
    - "deploy/cloudflare/src/env.ts"
    - "deploy/cloudflare/src/test/**"
    - "deploy/cloudflare/scripts/prepare-assets.mjs"
    - "deploy/cloudflare/scripts/ensure-assets.mjs"
  high:
    - ".github/workflows/**"
    - "internal/server/middleware/**"
    - "internal/server/router.go"
    - "internal/server/mcp_http.go"
    - "internal/server/handlers/access_tokens.go"
    - "internal/server/handlers/product_access.go"
    - "internal/server/handlers/mcp_tools.go"
    - "internal/server/handlers/signing_profiles.go"
    - "internal/server/handlers/signing_secrets.go"
    - "internal/server/handlers/release_signing.go"
    - "internal/server/handlers/ios_resign.go"
    - "internal/server/handlers/lan_resign.go"
    - "internal/server/handlers/lan_resign_cache.go"
    - "internal/server/handlers/lan_cache.go"
    - "internal/server/handlers/lan_publish.go"
    - "internal/server/handlers/lan_publish_cache.go"
    - "internal/server/handlers/webhook.go"
    - "internal/server/handlers/serverless.go"
    - "internal/server/handlers/backup.go"
    - "internal/server/handlers/direct_upload.go"
    - "internal/server/handlers/udid.go"
    - "internal/server/handlers/system_settings.go"
    - "internal/apple/**"
    - "internal/lancache/**"
    - "internal/s3/**"
    - "internal/store/**"
    - "deploy/cloudflare/migrations/**"
    - "deploy/cloudflare/src/crypto.ts"
    - "deploy/cloudflare/src/webhooks.ts"
    - "deploy/cloudflare/scripts/export-sqlite-to-d1.sh"
    - "deploy/cloudflare/wrangler.toml.example"
    - "deploy/gcp/**"
    - "wrangler.jsonc"
    - "app.json"
    - "Dockerfile"
    - "docker-compose.yml"
    - "Makefile"
    - "package.json"
    - "go.mod"
    - "go.sum"
    - "scripts/**"
  unknown: high
validation:
  # 避免在共享开发机执行重负载全量冷编译（如多架构 Docker/QEMU 镜像构建）或抢占前台 GUI 焦点。
  background_required: true
  no_focus: true
  preflight: []
  smoke: null
  exclusive_resources: []
  evidence: [commit, commands, results, skipped_reasons]
queue:
  # 基于 main 分支采用独立扁平 PR；合并前须通过 Build and release 工作流的 build 检查与代码审查。
  strategy: pr-flat
  required_checks: ["build"]
  require_review: true
  manual_paths:
    - ".github/workflows/**"
    - "deploy/cloudflare/migrations/**"
    - "Dockerfile"
    - "wrangler.jsonc"
    - "deploy/gcp/**"
  allow_direct_merge: false
  release_gate: "AGENTS.md#5-发布分发与生产部署门禁"
# END ORCA-WORKFLOW v1
```

## 2. 本地轻量校验 vs 完整 CI / 构建命令

### 2.1 本地轻量校验（不重编前端、不构建容器、不触及线上服务）

适用于日常快速迭代、文档与配置改动、CLI 或 Worker 局部变更；在共享开发机上优先使用以下命令，避免重负载全量冷编译或抢占前台 GUI 焦点：

```bash
# 1. Go 代码格式检查（无输出即通过）
gofmt -l cmd internal skills

# 2. 纯 Go CLI 构建与依赖边界校验（无需 internal/web/dist/）
CGO_ENABLED=0 go build -o /dev/null ./cmd/aota
CGO_ENABLED=0 go test ./cmd/aota

# 3. 无需嵌入前端产物的纯 Go 包单测（含文档路径与 CLAUDE.md 精简度检查）
CGO_ENABLED=0 go test ./internal/config ./internal/client ./internal/apple ./internal/s3 ./internal/lancache ./internal/issuereport

# 4. 前端轻量守卫与单测（不执行完整 Vite 打包）
npm --prefix web/front test
npm --prefix web/admin run check:guards

# 5. Cloudflare Worker 单测（基于 Node 26 内置 node:sqlite，无需构建）
make cf-test
# 等价命令：npm run test:cf
# 若已安装 deploy/cloudflare 依赖，可补充类型检查：
# npm --prefix deploy/cloudflare run typecheck
```

> 说明：`internal/cli` 的集成测试、`internal/server`、`internal/web` 以及 `go vet ./...` 会编译 `internal/web/embed.go`，因此需要 `internal/web/dist/` 已生成；仅改动文档或上述纯 Go / Worker / 守卫范围时无需先跑完整前端构建。

### 2.2 完整 CI / 构建命令（PR 合入前与发版前基准）

对照 `.github/workflows/release.yml` 与 `Makefile`：

```bash
# 1. 先单独构建纯 Go CLI，确保不意外依赖前端生成物
make client

# 2. 构建双前端 SPA（含 web/front tsc + 单测、web/admin 守卫 + tsc + Vite 打包）
make front admin

# 3. 全仓库 Go 格式检查、go vet 与全部 Go 单测（含 SQLite/CGO 与 D1 schema 一致性测试）
make lint
make test

# 4. 可选：构建服务端二进制（CGO_ENABLED=1，产物 bin/aota-server）
make server

# 5. 若改动 Cloudflare Workers / 静态资源 / 数据库表结构，补充 Worker 资产准备与测试
make cf-assets
make cf-test
```

## 3. 三级风险分级与高敏感路径

风险判定遵循**从高原则**（改名同时检查新旧路径，删除文件计入，未匹配路径按 `unknown: high` 处理）：

| 风险级别 | 典型路径范围 | 最低验证与审查要求 |
| :--- | :--- | :--- |
| **Low** | `docs/**`、根目录 `*.md`、`skills/aota/**`、`.env.example` | 至少执行 `CGO_ENABLED=0 go test ./internal/config` 确认 Markdown 链接、`docs/` / `skills/` 引用与 `CLAUDE.md` 约束通过 |
| **Medium** | `cmd/aota/**`、`cmd/server/**`、`internal/cli/**`、`internal/client/**`、`internal/config/**`、`internal/issuereport/**`、常规 `internal/server/handlers/**`、`web/front/**`、`web/admin/**`、Worker 常规路由与测试 | 执行受影响模块的轻量校验 + 完整 CI（`make client && make front admin && make lint && make test`，涉及 Worker 时加 `make cf-test`） |
| **High** | 下列高敏感路径与所有未归类路径 | 必须人工/同伴重点审查安全边界、向后兼容性与回滚路径，并跑通对应全量回归测试 |

**高敏感路径清单**：
- **CI/CD、构建与依赖**：`.github/workflows/**`、`Makefile`、`Dockerfile`、`docker-compose.yml`、`package.json`、`go.mod`、`go.sum`、`scripts/**`。
- **鉴权、访问控制与远程 MCP**：`internal/server/middleware/**`、`internal/server/router.go`、`internal/server/mcp_http.go`、`internal/server/handlers/access_tokens.go`、`internal/server/handlers/product_access.go`、`internal/server/handlers/mcp_tools.go`、`internal/server/handlers/serverless.go`、`internal/server/handlers/system_settings.go`。
- **签名、加密、Apple 设备与 Webhook**：`internal/apple/**`、`internal/server/handlers/signing_profiles.go`、`internal/server/handlers/signing_secrets.go`、`internal/server/handlers/release_signing.go`、`internal/server/handlers/ios_resign.go`、`internal/server/handlers/udid.go`、`internal/server/handlers/webhook.go`、`deploy/cloudflare/src/crypto.ts`、`deploy/cloudflare/src/webhooks.ts`。
- **存储、对象清理、备份与局域网缓存**：`internal/s3/**`、`internal/lancache/**`、`internal/server/handlers/direct_upload.go`、`internal/server/handlers/backup.go`、`internal/server/handlers/lan_cache.go`、`internal/server/handlers/lan_publish.go`、`internal/server/handlers/lan_publish_cache.go`、`internal/server/handlers/lan_resign.go`、`internal/server/handlers/lan_resign_cache.go`。
- **数据库与迁移**：`internal/store/**`、`deploy/cloudflare/migrations/**`、`deploy/cloudflare/scripts/export-sqlite-to-d1.sh`。
- **Serverless 与云端部署配置**：`wrangler.jsonc`、`app.json`、`deploy/cloudflare/wrangler.toml.example`、`deploy/gcp/**`。

## 4. PR 审查与合并规范

- **分支策略**：默认分支为 `main`，使用独立、扁平的主题分支提交 PR，避免多层堆叠依赖分支。
- **必需检查**：每个 PR 会自动触发 `.github/workflows/release.yml` 中的 `build` 作业（先以 `CGO_ENABLED=0` 交叉编译六平台 `cmd/aota` 并打包 `skills/aota`，再执行 `make front admin`、`make lint`、`make test`）。改动涉及 `deploy/cloudflare/**`、`wrangler.jsonc` 或 `internal/store/**` 时，须在 PR 描述中补充本地 `make cf-test` 验证记录（当前 CI 工作流未自动运行 Worker 测试）。
- **合并纪律**：禁止未经审查直接合并或强推 `main`；涉及 `manual_paths`（`.github/workflows/**`、`deploy/cloudflare/migrations/**`、`Dockerfile`、`wrangler.jsonc`、`deploy/gcp/**`）或任意 `high` 风险路径时，必须由维护者显式确认后方可合入。
- **公开仓库脱敏规范**：严禁在源码、文档、配置示例、提交信息或 PR 描述中写入私人主机名、内网或 VPN IP/域名、个人本机绝对路径、个人邮箱、真实密钥/Token、证书私钥或未脱敏的生产环境配置（本地配置如 `.env`、`config.json`、`deploy/cloudflare/wrangler.toml` 均由 `.gitignore` 忽略）。

## 5. 发布、分发与生产部署门禁

**总原则：未经项目维护者明确授权，严禁执行发版、推送 Release 标签、线上服务部署、远端数据库迁移或任何破坏性数据变更。**

1. **GitHub Release（CLI / 安装脚本 / Agent Skill）**：
   - 推送 `v*` 标签会自动触发 `.github/workflows/release.yml` 的 `publish-release` 作业，发布六平台 `aota` 压缩包、`aota-skill.zip`、`scripts/install.sh`、`scripts/install.ps1` 与 `SHA256SUMS`。
   - 未获明确授权禁止创建或推送 `v*` 标签，禁止手工修改已发布的 Release 资产。
2. **多架构容器镜像发布**：
   - 向 `main` 或 `v*` 标签推送代码会自动触发 `publish-image` 作业，构建并推送 `linux/amd64`、`linux/arm64` 镜像至 GHCR（`main`、`main-<sha>`、标签及稳定版 `latest`）。
   - 因此合入 `main` 即面向镜像拉取方生效，必须先完成完整校验与审查。
3. **Cloudflare Workers / D1 生产部署与迁移**：
   - 根目录 `npm run predeploy` 会执行 `wrangler d1 migrations apply DB --remote`，`npm run deploy` / `wrangler deploy` 会直接覆盖线上 Worker；`deploy/cloudflare/scripts/export-sqlite-to-d1.sh` 配合 `wrangler d1 execute --remote` 会直接写入远端 D1。
   - 未获明确授权严禁执行任何带 `--remote` 的 `wrangler` 迁移、导入或部署命令，也严禁在无备份和回滚预案下执行破坏性 DDL。
4. **Google Cloud Run 与自托管生产变更**：
   - `deploy/gcp/deploy.sh` 会直接更新线上 Cloud Run 服务、Cloud Tasks 队列与 Cloud Scheduler 任务；`docker compose up -d` 等线上运维命令及生产 `AOTA_SECRET_KEY` 变更（丢失或误轮换会导致已加密签名证书与个人令牌无法解密）均须经维护者明确授权并在备份后执行。
   - 参考部署手册：[`docs/deployment.md`](docs/deployment.md)、[`docs/serverless.md`](docs/serverless.md)。
