# Deploying AOTA Serverless (Google Cloud Run)

AOTA's Serverless deployment runs the full native Go server image (`aota-server`, including `zsign`, `apksigner` + JRE 21, `7zz`, `wrestool`, `icotool`, Apple Developer API, and MCP) on **Google Cloud Run** (`min-instances=0`) with two database and object-storage options:

1. **Hybrid Cloud Run + Cloudflare D1 & R2** — **$0/mo** within Google Cloud Always Free + Cloudflare Free Tier ($0 end-user download egress).
2. **Pure GCP (Cloud Run + Cloud SQL for PostgreSQL + GCS)** — single-cloud stack with multi-instance safe startup migrations (`pg_advisory_lock`).

---

## Deployment Modes

| Mode | Stack | Cost Target | Feature Parity | Best For |
| :--- | :--- | :--- | :--- | :--- |
| **1. Hybrid Cloud Run + Cloudflare D1 & R2 (Recommended for $0/mo)** | **Google Cloud Run** (`min-instances=0`) + **Cloudflare D1 REST API** + **Cloudflare R2** (+ optional Cloud Tasks & Cloud Scheduler) | **$0/mo** within Always Free + Cloudflare Free | **100%** (auto iOS re-signing, APK signing, package parsing, desktop icon extraction, Apple API, MCP) | Teams wanting full native features at $0/mo compute, DB, and download egress cost |
| **2. Pure GCP (Cloud Run + Cloud SQL + GCS)** | **Google Cloud Run** (`min-instances=0`) + **Cloud SQL for PostgreSQL** (`DATABASE_URL`) + **Google Cloud Storage (S3 HMAC)** (+ optional Cloud Tasks & Cloud Scheduler) | Cloud Run Always Free + Cloud SQL instance | **100%** (incl. multi-instance safe auto-migrations via `pg_advisory_lock`) | Teams standardizing on pure GCP with scale-to-zero compute |

---

## Free-Tier Quota Budget & Guardrails

| Component | Free Tier Allowance | AOTA Guardrail |
| :--- | :--- | :--- |
| **Google Cloud Run** | 2M req/mo, 360k vCPU-sec/mo, 180k GiB-sec/mo, 1 GiB egress/mo (`us-central1`/`us-east1`/`us-west1`) | `min-instances=0`, `max-instances=2`, `cpu-throttling=true`, `1 vCPU / 1 GiB`, `--port=8000`; downloads redirect `302` to presigned R2/GCS URLs to avoid Cloud Run egress |
| **Cloudflare D1** | 5M rows read/day, 100k rows written/day, 5 GB storage, 7-day Time Travel | Indexed schema (`deploy/cloudflare/migrations/0001_init.sql`, `0002_perf_indexes.sql`); direct D1 REST API driver in `aota-server` |
| **Cloudflare R2** | 10 GB-month Standard, 1M Class A/mo, 100M Class B/mo, **$0 egress** | Both release binaries and product icons (`s3://uploads/<productID>/icon.png`) live in R2 |
| **Google Cloud Tasks** *(optional)* | 1M ops/mo Always Free | Async dispatch for direct upload processing and iOS re-signing |
| **Google Cloud Scheduler** *(optional)* | 3 jobs/mo Always Free | Calls `*/5 * * * *` `/internal/serverless/tick` to deliver webhooks, expire stale uploads, drain cleanup tasks, and run scheduled backups |

> [!WARNING]
> **GCP egress caveat (R2 mode):** Pulling bytes from R2 into Cloud Run is free, and R2 egress is $0. Uploading a newly re-signed IPA back from Cloud Run to R2 counts as Google Cloud internet egress after the first **1 GiB/month**. If you re-sign large IPAs frequently, attach an office LAN cache, use same-region GCS, or keep builds compact.

---

## Option 1: Hybrid Cloud Run (+ Cloudflare D1 & R2)

[![Run on Google Cloud](https://deploy.cloud.run/button.svg)](https://deploy.cloud.run?git_repo=https://github.com/Ahua9527/AOTA)

Clicking the button builds the root [`Dockerfile`](../Dockerfile) using [`app.json`](../app.json), auto-generates `AOTA_ADMIN_TOKEN` and `AOTA_SERVERLESS_SECRET`, and prompts for your Cloudflare D1 & R2 settings. Pick an Always Free region (`us-central1`, `us-east1`, or `us-west1`). To optionally enable Google Cloud Tasks or Cloud Scheduler afterward, run [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh) with `--with-cloud-tasks` / `--with-scheduler`.

### 1. Create Cloudflare D1 & R2 Resources

```sh
cd deploy/cloudflare
cp wrangler.toml.example wrangler.toml

# Create D1 database and apply migrations
npx wrangler d1 create aota-db
# Copy the printed database_id into deploy/cloudflare/wrangler.toml
npx wrangler d1 migrations apply aota-db --remote

# Create R2 bucket (and create an R2 S3 API token with Object Read & Write)
npx wrangler r2 bucket create aota-releases
```

Configure CORS on your R2 bucket (`aota-releases`) so browser/CLI direct multipart uploads succeed and expose `ETag`. Then create a Cloudflare API Token with **D1 Edit** permission for the target database and note your `ACCOUNT_ID` and `DATABASE_ID`.

### 2. Deploy Cloud Run Service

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

When using `--with-cloud-tasks`, grant the Cloud Run runtime service account the `roles/cloudtasks.enqueuer` IAM role so it can enqueue background upload and re-sign jobs.

---

## Option 2: Pure GCP (Cloud Run + Cloud SQL for PostgreSQL + GCS)

Run the entire stack inside Google Cloud with no always-on VM:

1. **Create Cloud SQL for PostgreSQL instance, database, and user** (in the same region as Cloud Run, e.g. `us-central1`):
   ```sh
   gcloud sql instances create aota-pg \
     --database-version=POSTGRES_16 \
     --tier=db-f1-micro \
     --region=us-central1

   gcloud sql databases create aota --instance=aota-pg
   gcloud sql users create aota --instance=aota-pg --password="<strong-password>"
   ```
   Retrieve the connection name (`<project>:<region>:aota-pg`):
   ```sh
   gcloud sql instances describe aota-pg --format='value(connectionName)'
   ```
2. **Create a GCS bucket and HMAC credentials** (for S3-compatible presigned downloads and direct uploads at `https://storage.googleapis.com`), and configure bucket CORS to allow browser/CLI uploads and expose `ETag`.
3. **Grant IAM permissions** to the Cloud Run runtime service account:
   - `roles/cloudsql.client` (required for `/cloudsql/<project>:<region>:<instance>` Unix socket connections)
   - `roles/cloudtasks.enqueuer` (when using `--with-cloud-tasks`)
4. **Deploy with [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh)** (for production, prefer mounting `DATABASE_URL` and tokens via Google Secret Manager instead of plain env vars):
   ```sh
   export AOTA_PRIMARY_DOMAIN="https://ota.example.com"
   export AOTA_ADMIN_TOKEN="$(openssl rand -hex 32)"
   export AOTA_SECRET_KEY="$(openssl rand -base64 32)"
   export AOTA_SERVERLESS_SECRET="$(openssl rand -hex 32)"
   export CLOUDSQL_INSTANCE="<project>:us-central1:aota-pg"
   export DATABASE_URL="postgres://aota:<url-encoded-password>@/aota?host=/cloudsql/${CLOUDSQL_INSTANCE}&sslmode=disable"
   export AOTA_S3_ENDPOINT="https://storage.googleapis.com"
   export AOTA_S3_BUCKET="aota-releases"
   export AOTA_S3_ACCESS_KEY="<gcs-hmac-access-id>"
   export AOTA_S3_SECRET_KEY="<gcs-hmac-secret>"

   ./deploy/gcp/deploy.sh --with-cloud-tasks --with-scheduler
   ```

> [!NOTE]
> **Multi-instance safe migrations & connection pooling:** Setting `DATABASE_URL` automatically selects `AOTA_DB_DRIVER=postgres` (when `AOTA_DB_DRIVER` is unset). On startup, `AutoMigrate` acquires a PostgreSQL session advisory lock (`pg_advisory_lock`) on a pinned connection so concurrent Cloud Run cold starts never race on DDL, and subsequent restarts fast-skip in a single catalog probe. With `AOTA_SERVERLESS=true`, AOTA automatically caps per-instance PostgreSQL pooling (`MaxOpenConns=5`, `MaxIdleConns=2`) so scale-out containers do not exhaust Cloud SQL connection limits.

---

### Verify Cloud Run Deployment

```sh
curl -fsS https://<cloud-run-service-url>/healthz
```

### Using Google Cloud Storage (S3 HMAC) Instead of R2

For GCP-centric Cloud Run deployments, you can store installers directly in **Google Cloud Storage** in the same region as your Cloud Run service (avoiding cross-cloud transfers when Cloud Run downloads, parses, or re-signs IPAs):

1. Create a GCS bucket in the same region as Cloud Run (e.g., `us-central1`) and generate a **Service Account HMAC key** in **Cloud Storage → Settings → Interoperability → Access keys for service accounts** (with `roles/storage.objectAdmin` on the bucket).
2. Point the standard `AOTA_S3_*` variables to GCS before running [`deploy/gcp/deploy.sh`](../deploy/gcp/deploy.sh):
   ```sh
   export AOTA_S3_ENDPOINT="https://storage.googleapis.com"
   export AOTA_S3_BUCKET="<your-gcs-bucket>"
   export AOTA_S3_ACCESS_KEY="<gcs-hmac-access-key>"
   export AOTA_S3_SECRET_KEY="<gcs-hmac-secret-key>"
   export AOTA_S3_REGION="auto" # or your bucket region, e.g. us-central1
   ```
3. Choose **Private bucket mode** (`AOTA_PRIVATE_S3=true`, default in `deploy/gcp/deploy.sh`, no `allUsers` permission, downloads redirect `302` to 15-minute SigV4 presigned URLs) or **Public bucket mode** (`AOTA_PRIVATE_S3=false`, grant `allUsers` `roles/storage.objectViewer`, and set `AOTA_S3_PUBLIC_URL="https://storage.googleapis.com/<your-gcs-bucket>"` or your Cloud CDN domain).
4. Configure bucket CORS with `gcloud storage buckets update gs://<your-gcs-bucket> --cors-file=cors.json` (allowing `PUT` and exposing `ETag`) if using browser direct uploads. See the [Google Cloud Storage (S3 HMAC)](deployment.md#google-cloud-storage-s3-hmac) section in [`docs/deployment.md`](deployment.md) for the full CORS template and GCS compatibility details.

> [!NOTE]
> Traffic between Cloud Run and a GCS bucket in the same GCP region stays inside Google's network with $0 inter-region transfer cost, while end-user downloads still incur standard GCS internet egress (whereas Cloudflare R2 offers $0 internet egress).

---

## Migrating from Docker / Local SQLite to Cloudflare D1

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
go test ./internal/store/...
```

Go's `internal/store` and `internal/store/d1` tests verify schema parity against `deploy/cloudflare/migrations/*.sql`, PostgreSQL migration safety, and D1 REST API wire compatibility.

---

## Security Checklist

- **Keep secrets out of git**: `deploy/cloudflare/wrangler.toml` is gitignored; store production credentials in Google Secret Manager.
- **Internal endpoints**: `/internal/serverless/*` requires `X-AOTA-Serverless-Secret` or HMAC-SHA256 signed timestamps (`AOTA_SERVERLESS_SECRET`, min 16 bytes).
- **Backups**: Remote PostgreSQL / Cloud SQL and D1 backups in `aota-server` write versioned gzipped JSON snapshots (`backups/aota-<timestamp>.json.gz`) to object storage in addition to Cloud SQL automated backups or D1's built-in 7-day Time Travel.
