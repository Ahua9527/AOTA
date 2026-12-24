# Standalone Google Cloud Run Deployment

This directory contains the Always-Free-tuned manifests for running the full AOTA Go server (`aota-server`, including `zsign`, `apksigner` + JRE 21, `7zz`, `wrestool`, `icotool`, `openssl`, and MCP) standalone on **Google Cloud Run**, backed directly by **Cloudflare D1 (REST API)** and **Cloudflare R2** (plus optional Google Cloud Tasks and Cloud Scheduler).

- `service.yaml`: Knative Service manifest (`minScale: 0`, `maxScale: 2`, `cpu-throttling: true`, `1 vCPU / 1 GiB`, `containerPort: 8000`).
- `deploy.sh`: Guided `gcloud run deploy` script with Always Free region guardrails and optional Cloud Tasks / Cloud Scheduler setup.

For full architecture, Pure Cloudflare Serverless setup, free-tier quotas, and migration instructions, see [`docs/serverless.md`](../../docs/serverless.md).
