# Deploying AOTA Serverless (Cloudflare-First, Google Cloud Second)

AOTA supports full serverless deployment designed to stay inside **Cloudflare Free Tier** and **Google Cloud Always Free Tier**. Cloudflare absorbs 95–99% of requests, 100% of database storage, and 100% of binary storage & egress ($0/GB). Google Cloud Run is only woken on demand when native signing tools (`zsign`, `apksigner`, JRE 21), desktop icon extractors (`7zz`, `wrestool`, `icotool`), or MCP run.

---

## Architecture Tiers

| Tier | Stack | Cost Target | Feature Parity | Best For |
| :--- | :--- | :--- | :--- | :--- |
| **Tier 1: Hybrid (Recommended)** | **Cloudflare** (Workers + Static Assets + D1 + R2 + Cron) + **Google Cloud Run** (`min-instances=0`) | **$0/mo** within free tiers | **100%** (incl. auto iOS re-signing, APK signing, package parsing, MCP) | Full production with zero idle server cost |
| **Tier 2: Pure Cloudflare Standalone** | **Cloudflare** only (Workers + Static Assets + D1 + R2 + Cron, `COMPUTE_ORIGIN=""`) | **$0/mo** (no GCP account needed) | Desktop + pre-signed mobile CRUD, direct R2 multipart uploads, Sparkle, UDID, webhooks, share links, password gates | Teams without server-side signing/parsing needs |
| **Tier 3: Standalone Cloud Run** | **Google Cloud Run** + **Cloudflare D1 REST API** + **Cloudflare R2** (+ optional Cloud Tasks & Cloud Scheduler) | **$0/mo** within Always Free | **100%** | Teams preferring Cloud Run as the single ingress |

---

## Free-Tier Quota Budget & Guardrails

| Component | Free Tier Allowance | AOTA Guardrail |
| :--- | :--- | :--- |
| **Cloudflare Workers Static Assets** | Unlimited requests, 0 CPU ms, 25 MiB/file | `run_worker_first` is **not** set — `/static/front/*` and `/static/admin/*` never invoke Worker code |
| **Cloudflare Workers** | 100,000 req/day, 10 ms CPU/invocation, 128 MB RAM | Edge handlers use zero-dependency WebCrypto; downloads issue `302` SigV4 presigned R2 URLs; PBKDF2 in standalone mode is capped at `100,000` iterations |
| **Cloudflare D1** | 5M rows read/day, 100k rows written/day, 5 GB storage, 7-day Time Travel | Indexed schema (`deploy/cloudflare/migrations/0001_init.sql`); `/api/products/:slug` uses `Cache-Control: no-store` for fresh auto-resign polling while icons use `ETag` and Sparkle appcast uses `max-age=60`; non-blocking `ctx.waitUntil` telemetry |
| **Cloudflare R2** | 10 GB-month Standard, 1M Class A/mo, 100M Class B/mo, **$0 egress** | Both release binaries and product icons (`s3://uploads/<productID>/icon.png`) live in R2 |
| **Cloudflare Cron Triggers** | 5 triggers/account | Single `*/5 * * * *` cron delivers webhooks directly in the Worker and **skips waking Cloud Run when no heavy jobs exist** |
| **Google Cloud Run** | 2M req/mo, 360k vCPU-sec/mo, 180k GiB-sec/mo, 1 GiB egress/mo (`us-central1`/`us-east1`/`us-west1`) | `min-instances=0`, `max-instances=2`, `cpu-throttling=true`, `1 vCPU / 1 GiB`; Cloud Run returns `302` to R2 so large binaries bypass GCP egress |
| **Google Cloud Tasks** *(optional)* | 1M ops/mo Always Free | Async dispatch for direct upload processing and iOS re-signing |
| **Google Cloud Scheduler** *(optional)* | 3 jobs/mo Always Free | Only needed in Tier 3 (standalone Cloud Run) for `*/5 * * * *` `/internal/serverless/tick` |

> [!WARNING]
> **Egress caveat (Tier 1 & Tier 3):** Pulling bytes from R2 into Cloud Run is free, and R2 egress is $0. Uploading a newly re-signed IPA back from Cloud Run to R2 counts as Google Cloud internet egress after the first **1 GiB/month**. If you re-sign large IPAs frequently, attach an office LAN cache or keep builds compact.

---

## Step-by-Step Setup (Tier 1: Hybrid Cloudflare + Cloud Run)

### 1. Create Cloudflare D1 & R2 Resources

```sh
cd deploy/cloudflare
cp wrangler.toml.example wrangler.toml

# Create D1 database and apply schema
npx wrangler d1 create aota-db
# Copy the printed database_id into wrangler.toml
npx wrangler d1 migrations apply aota-db --remote

# Create R2 bucket (and create an R2 S3 API token with Object Read & Write)
npx wrangler r2 bucket create aota-releases
```

Configure CORS on your R2 bucket (`aota-releases`) so browser/CLI direct multipart uploads succeed and expose `ETag`.

### 2. Generate Shared Secrets

```sh
openssl rand -hex 32     # AOTA_ADMIN_TOKEN / ADMIN_TOKEN
openssl rand -base64 32  # AOTA_SECRET_KEY / SECRET_KEY (32-byte key for signing certs)
openssl rand -hex 32     # AOTA_D1_PROXY_SECRET / D1_PROXY_SECRET
openssl rand -hex 32     # AOTA_SERVERLESS_SECRET / SERVERLESS_SECRET
openssl rand -hex 32     # AOTA_EDGE_SECRET / EDGE_SECRET
```

### 3. Build Frontend Assets & Deploy Cloudflare Worker

```sh
# From repository root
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
> To run **Tier 2 (Pure Cloudflare Standalone)**, stop right here and leave `COMPUTE_ORIGIN = ""` in `wrangler.toml`. Endpoints requiring native binaries (`/upload`, `/smart-upload`, `/admin/api/parse-app`, `/admin/api/releases/:id/resign`, `/admin/api/products/:id/icon/refresh`, `/mcp`) will explicitly return `501 COMPUTE_BACKEND_REQUIRED`.

### 4. Deploy Google Cloud Run Compute Backend

```sh
export AOTA_PRIMARY_DOMAIN="https://ota.example.com"
export AOTA_ADMIN_TOKEN="<same-admin-token>"
export AOTA_SECRET_KEY="<same-secret-key>"
export AOTA_D1_PROXY_URL="https://ota.example.com/_internal/d1"
export AOTA_D1_PROXY_SECRET="<same-d1-proxy-secret>"
export AOTA_SERVERLESS_SECRET="<same-serverless-secret>"
export AOTA_EDGE_SECRET="<same-edge-secret>"
export AOTA_S3_ENDPOINT="https://<account-id>.r2.cloudflarestorage.com"
export AOTA_S3_BUCKET="aota-releases"
export AOTA_S3_ACCESS_KEY="<r2-access-key-id>"
export AOTA_S3_SECRET_KEY="<r2-secret-access-key>"

./deploy/gcp/deploy.sh --with-cloud-tasks
```

When using `--with-cloud-tasks`, grant the Cloud Run runtime service account the `roles/cloudtasks.enqueuer` IAM role so it can enqueue background upload and re-sign jobs.

Copy the printed Cloud Run service URL into `COMPUTE_ORIGIN` in `deploy/cloudflare/wrangler.toml` and run `npx wrangler deploy` once more.

### 5. Verify

```sh
curl -fsS https://ota.example.com/healthz
```

Expected response includes `"edge": true` and `"mode": "hybrid"` (or `"cloudflare-standalone"`).

---

## Migrating from Docker / Local SQLite

1. Export existing data without transaction statements:
   ```sh
   ./deploy/cloudflare/scripts/export-sqlite-to-d1.sh /path/to/aota.db aota-d1-import.sql
   cd deploy/cloudflare
   npx wrangler d1 migrations apply aota-db --remote
   npx wrangler d1 execute aota-db --remote --file=../../aota-d1-import.sql
   ```
2. Sync local files in `uploads/` to R2 at the matching keys (`uploads/<productID>/icon.png`, `uploads/<productID>/<variantID>/<releaseID>/...`) and update `products.icon_path` / `releases.storage_path` to use the `s3://` prefix if they were previously stored locally.
3. Keep the exact same `AOTA_SECRET_KEY` so encrypted signing certificates and personal tokens remain readable.

---

## Local Verification

```sh
make cf-assets
make cf-test
```

The Worker test suite runs directly on Node 26's built-in `node:sqlite` emulator loaded with `deploy/cloudflare/migrations/0001_init.sql`, and Go's `internal/store/d1` tests verify schema parity and cross-runtime wire compatibility against the real TypeScript D1 bridge.

---

## Security Checklist

- **Keep secrets out of git**: `deploy/cloudflare/wrangler.toml` is gitignored; upload secrets with `wrangler secret put` and Google Secret Manager.
- **Protect Cloud Run**: Set `EDGE_SECRET` / `AOTA_EDGE_SECRET` so direct calls bypassing Cloudflare are rejected with `403`.
- **Internal endpoints**: The Worker blocks `/internal/serverless/*` on the public domain; only authenticated HMAC/secret requests to Cloud Run succeed.
- **Backups**: Remote D1 backups write versioned gzipped JSON snapshots (`backups/aota-<timestamp>.json.gz`) to R2 in addition to D1's built-in 7-day Time Travel.
- **PBKDF2 compatibility**: Passwords hashed on the Docker server use 600,000 iterations; Cloudflare Workers WebCrypto caps PBKDF2 at 100,000 iterations. Hybrid mode transparently proxies verification to Cloud Run when needed.
