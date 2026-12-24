# Google Cloud Run Deployment (Secondary Compute Backend)

This directory contains the Always-Free-tuned manifests for running the AOTA Go backend (`aota-server`, including `zsign`, `apksigner` + JRE 21, `7zz`, `wrestool`, `icotool`, and `openssl`) on **Google Cloud Run** while keeping all data, binaries, icons, and edge traffic on **Cloudflare (Workers + D1 + R2)**.

- `service.yaml`: Knative Service manifest (`minScale: 0`, `maxScale: 2`, `cpu-throttling: true`, `1 vCPU / 1 GiB`).
- `deploy.sh`: Guided `gcloud run deploy` script with Always Free region guardrails and optional Cloud Tasks / Cloud Scheduler setup.

For full architecture, Cloudflare setup, free-tier quotas, and migration instructions, see [`docs/serverless.md`](../../docs/serverless.md).
