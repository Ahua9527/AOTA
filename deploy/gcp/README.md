# Standalone Google Cloud Run Deployment

This directory contains the Always-Free-tuned manifests for running the full AOTA Go server (`aota-server`, including `zsign`, `apksigner` + JRE 21, `7zz`, `wrestool`, `icotool`, `openssl`, and MCP) standalone on **Google Cloud Run** with either:

- **Pure GCP**: **Cloud SQL for PostgreSQL** (`DATABASE_URL` + `CLOUDSQL_INSTANCE`) + **Google Cloud Storage** (via GCS S3-compatible HMAC endpoint `https://storage.googleapis.com`), with multi-instance safe startup migrations via PostgreSQL advisory locks (`pg_advisory_lock`).
- **Hybrid Cloudflare Storage**: **Cloudflare D1 (REST API)** + **Cloudflare R2** (plus optional Google Cloud Tasks and Cloud Scheduler).

Files:

- `service.yaml`: Knative Service manifest (`minScale: 0`, `maxScale: 2`, `cpu-throttling: true`, `1 vCPU / 1 GiB`, `containerPort: 8000`) with commented Cloud SQL annotation and `DATABASE_URL` settings.
- `deploy.sh`: Guided `gcloud run deploy` script with Always Free region guardrails, automatic PostgreSQL / Cloud SQL (`DATABASE_URL`, `--add-cloudsql-instances`) or Cloudflare D1 configuration, and optional Cloud Tasks / Cloud Scheduler setup.

For full architecture, Hybrid Cloud Run + Cloudflare D1/R2 setup, Pure GCP Cloud Run + Cloud SQL setup, free-tier quotas, and migration instructions, see [`docs/serverless.md`](../../docs/serverless.md).
