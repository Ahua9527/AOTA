#!/bin/sh
set -eu

# Guided Cloud Run deployment helper for AOTA (Always Free tier defaults).
# Requires: gcloud CLI authenticated against your GCP project.

SERVICE_NAME="${SERVICE_NAME:-aota-compute}"
REGION="${REGION:-us-central1}"
IMAGE="${IMAGE:-ghcr.io/ahua9527/aota:latest}"
WITH_CLOUD_TASKS=0
WITH_SCHEDULER=0
ALLOW_NON_FREE_REGION=0

for arg in "$@"; do
  case "$arg" in
    --with-cloud-tasks) WITH_CLOUD_TASKS=1 ;;
    --with-scheduler) WITH_SCHEDULER=1 ;;
    --allow-non-free-region) ALLOW_NON_FREE_REGION=1 ;;
    --help|-h)
      cat <<'EOF'
Usage: ./deploy/gcp/deploy.sh [--with-cloud-tasks] [--with-scheduler] [--allow-non-free-region]

Environment variables:
  SERVICE_NAME                 Cloud Run service name (default: aota-compute)
  REGION                       GCP region (Always Free: us-central1, us-east1, us-west1)
  IMAGE                        Container image (default: ghcr.io/ahua9527/aota:latest)
  AOTA_PRIMARY_DOMAIN          Public HTTPS origin (required)
  AOTA_ADMIN_TOKEN             Admin token (required)
  AOTA_SECRET_KEY              32-byte base64 encryption key (recommended)
  AOTA_D1_PROXY_URL            Worker D1 bridge URL (recommended for Hybrid mode)
  AOTA_D1_PROXY_SECRET         Shared HMAC secret for D1 bridge
  AOTA_D1_ACCOUNT_ID           Cloudflare Account ID (for direct D1 REST API mode)
  AOTA_D1_DATABASE_ID          Cloudflare D1 Database ID (for direct D1 REST API mode)
  AOTA_D1_API_TOKEN            Cloudflare API token (for direct D1 REST API mode)
  AOTA_S3_ENDPOINT             R2 S3 endpoint URL (required)
  AOTA_S3_BUCKET               R2 bucket name (required)
  AOTA_S3_ACCESS_KEY           R2 S3 access key ID (required)
  AOTA_S3_SECRET_KEY           R2 S3 secret access key (required)
  AOTA_SERVERLESS_SECRET       Shared secret for /internal/serverless/* (min 16 chars)
  AOTA_EDGE_SECRET             Optional shared secret expected in X-AOTA-Edge-Secret
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 2
      ;;
  esac
done

case "$REGION" in
  us-central1|us-east1|us-west1) ;;
  *)
    if [ "$ALLOW_NON_FREE_REGION" -ne 1 ]; then
      echo "Region '$REGION' is outside the Cloud Run Always Free regions (us-central1, us-east1, us-west1)." >&2
      echo "Re-run with --allow-non-free-region to proceed anyway." >&2
      exit 1
    fi
    ;;
esac

if ! command -v gcloud >/dev/null 2>&1; then
  echo "gcloud CLI is required." >&2
  exit 1
fi

require_env() {
  var_name="$1"
  eval "var_val=\${$var_name:-}"
  if [ -z "$var_val" ]; then
    echo "Missing required environment variable: $var_name" >&2
    exit 1
  fi
}

require_env AOTA_PRIMARY_DOMAIN
require_env AOTA_ADMIN_TOKEN
require_env AOTA_S3_ENDPOINT
require_env AOTA_S3_BUCKET
require_env AOTA_S3_ACCESS_KEY
require_env AOTA_S3_SECRET_KEY
require_env AOTA_SERVERLESS_SECRET

ENV_PAIRS="AOTA_SERVERLESS=true|AOTA_AUTO_MIGRATE=false|AOTA_READ_CACHE_TTL_SECONDS=0|AOTA_DB_DRIVER=d1|AOTA_PRIVATE_S3=true|AOTA_S3_REGION=auto|AOTA_STORAGE_TYPE=s3|AOTA_TRUSTED_PROXIES=0.0.0.0/0,::/0"
ENV_PAIRS="${ENV_PAIRS}|AOTA_PRIMARY_DOMAIN=${AOTA_PRIMARY_DOMAIN}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_ADMIN_TOKEN=${AOTA_ADMIN_TOKEN}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_S3_ENDPOINT=${AOTA_S3_ENDPOINT}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_S3_BUCKET=${AOTA_S3_BUCKET}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_S3_ACCESS_KEY=${AOTA_S3_ACCESS_KEY}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_S3_SECRET_KEY=${AOTA_S3_SECRET_KEY}"
ENV_PAIRS="${ENV_PAIRS}|AOTA_SERVERLESS_SECRET=${AOTA_SERVERLESS_SECRET}"

if [ -n "${AOTA_SECRET_KEY:-}" ]; then
  ENV_PAIRS="${ENV_PAIRS}|AOTA_SECRET_KEY=${AOTA_SECRET_KEY}"
fi
if [ -n "${AOTA_EDGE_SECRET:-}" ]; then
  ENV_PAIRS="${ENV_PAIRS}|AOTA_EDGE_SECRET=${AOTA_EDGE_SECRET}"
fi

if [ -n "${AOTA_D1_PROXY_URL:-}" ]; then
  require_env AOTA_D1_PROXY_SECRET
  ENV_PAIRS="${ENV_PAIRS}|AOTA_D1_PROXY_URL=${AOTA_D1_PROXY_URL}|AOTA_D1_PROXY_SECRET=${AOTA_D1_PROXY_SECRET}"
else
  require_env AOTA_D1_ACCOUNT_ID
  require_env AOTA_D1_DATABASE_ID
  require_env AOTA_D1_API_TOKEN
  ENV_PAIRS="${ENV_PAIRS}|AOTA_D1_ACCOUNT_ID=${AOTA_D1_ACCOUNT_ID}|AOTA_D1_DATABASE_ID=${AOTA_D1_DATABASE_ID}|AOTA_D1_API_TOKEN=${AOTA_D1_API_TOKEN}"
fi

gcloud run deploy "$SERVICE_NAME" \
  --image="$IMAGE" \
  --region="$REGION" \
  --platform=managed \
  --port=8000 \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=2 \
  --cpu=1 \
  --memory=1Gi \
  --concurrency=20 \
  --timeout=900 \
  --cpu-throttling \
  --set-env-vars="^|^${ENV_PAIRS}"

SERVICE_URL="$(gcloud run services describe "$SERVICE_NAME" --region="$REGION" --format='value(status.url)')"
echo "Deployed $SERVICE_NAME at $SERVICE_URL"

PROJECT_ID="$(gcloud config get-value project)"
if [ "$WITH_CLOUD_TASKS" -eq 1 ]; then
  QUEUE_NAME="aota-jobs"
  gcloud tasks queues describe "$QUEUE_NAME" --location="$REGION" >/dev/null 2>&1 || \
    gcloud tasks queues create "$QUEUE_NAME" --location="$REGION" --max-concurrent-dispatches=2 --max-attempts=5
  gcloud run services update "$SERVICE_NAME" \
    --region="$REGION" \
    --update-env-vars="AOTA_GCP_CLOUD_TASKS_QUEUE=projects/${PROJECT_ID}/locations/${REGION}/queues/${QUEUE_NAME},AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN=${SERVICE_URL}"
  echo "Configured Cloud Tasks queue projects/${PROJECT_ID}/locations/${REGION}/queues/${QUEUE_NAME}"
  echo "Reminder: ensure the Cloud Run runtime service account has the IAM role roles/cloudtasks.enqueuer."
fi

if [ "$WITH_SCHEDULER" -eq 1 ]; then
  JOB_NAME="${SERVICE_NAME}-tick"
  if gcloud scheduler jobs describe "$JOB_NAME" --location="$REGION" >/dev/null 2>&1; then
    gcloud scheduler jobs update http "$JOB_NAME" \
      --location="$REGION" \
      --schedule="*/5 * * * *" \
      --uri="${SERVICE_URL}/internal/serverless/tick" \
      --http-method=POST \
      --headers="X-AOTA-Serverless-Secret=${AOTA_SERVERLESS_SECRET}"
  else
    gcloud scheduler jobs create http "$JOB_NAME" \
      --location="$REGION" \
      --schedule="*/5 * * * *" \
      --uri="${SERVICE_URL}/internal/serverless/tick" \
      --http-method=POST \
      --headers="X-AOTA-Serverless-Secret=${AOTA_SERVERLESS_SECRET}"
  fi
  echo "Configured Cloud Scheduler job $JOB_NAME (every 5 min)"
fi
