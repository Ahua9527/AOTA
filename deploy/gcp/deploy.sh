#!/bin/sh
set -eu

# Guided Cloud Run deployment helper for AOTA (Always Free tier defaults).
# Supports both:
#   - Pure GCP: Cloud Run + Cloud SQL for PostgreSQL (DATABASE_URL + CLOUDSQL_INSTANCE) + GCS/R2
#   - Hybrid:   Cloud Run + Cloudflare D1 REST API + Cloudflare R2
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
  AOTA_SERVERLESS_SECRET       Shared secret for /internal/serverless/* (min 16 chars, required)
  AOTA_DB_DRIVER               Database driver: postgres (auto when DATABASE_URL is set) or d1

PostgreSQL / Cloud SQL mode (pure GCP):
  DATABASE_URL                 PostgreSQL / Cloud SQL DSN (or AOTA_DATABASE_URL)
                               e.g. postgres://aota:<pass>@/aota?host=/cloudsql/<proj>:<reg>:<inst>&sslmode=disable
  CLOUDSQL_INSTANCE            Optional Cloud SQL connection name (<project>:<region>:<instance>)
                               passed to gcloud --add-cloudsql-instances
  AOTA_AUTO_MIGRATE            Defaults to true in postgres mode (safe via pg_advisory_lock)

Cloudflare D1 mode (default when DATABASE_URL is unset):
  AOTA_D1_ACCOUNT_ID           Cloudflare Account ID (required in d1 mode)
  AOTA_D1_DATABASE_ID          Cloudflare D1 Database ID (required in d1 mode)
  AOTA_D1_API_TOKEN            Cloudflare API token for D1 REST API (required in d1 mode)
  AOTA_AUTO_MIGRATE            Defaults to false in d1 mode (apply wrangler migrations first)

Object storage (GCS S3-compatible HMAC or Cloudflare R2):
  AOTA_S3_ENDPOINT             S3 endpoint URL (required; GCS: https://storage.googleapis.com)
  AOTA_S3_BUCKET               Bucket name (required)
  AOTA_S3_ACCESS_KEY           HMAC / S3 access key ID (required)
  AOTA_S3_SECRET_KEY           HMAC / S3 secret access key (required)
  AOTA_S3_REGION               S3 region (default: auto)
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

EFFECTIVE_DATABASE_URL="${DATABASE_URL:-${AOTA_DATABASE_URL:-}}"
DB_DRIVER="${AOTA_DB_DRIVER:-}"
if [ -z "$DB_DRIVER" ]; then
  if [ -n "$EFFECTIVE_DATABASE_URL" ]; then
    DB_DRIVER="postgres"
  else
    DB_DRIVER="d1"
  fi
fi
if [ "$DB_DRIVER" = "postgresql" ]; then
  DB_DRIVER="postgres"
fi

S3_REGION="${AOTA_S3_REGION:-auto}"

case "$DB_DRIVER" in
  postgres)
    if [ -z "$EFFECTIVE_DATABASE_URL" ]; then
      echo "Missing required environment variable: DATABASE_URL (or AOTA_DATABASE_URL) for AOTA_DB_DRIVER=postgres" >&2
      exit 1
    fi
    AUTO_MIGRATE="${AOTA_AUTO_MIGRATE:-true}"
    ENV_PAIRS="AOTA_SERVERLESS=true|AOTA_AUTO_MIGRATE=${AUTO_MIGRATE}|AOTA_READ_CACHE_TTL_SECONDS=0|AOTA_DB_DRIVER=postgres|AOTA_PRIVATE_S3=true|AOTA_S3_REGION=${S3_REGION}|AOTA_STORAGE_TYPE=s3|AOTA_TRUSTED_PROXIES=0.0.0.0/0,::/0"
    ENV_PAIRS="${ENV_PAIRS}|DATABASE_URL=${EFFECTIVE_DATABASE_URL}"
    ;;
  d1)
    require_env AOTA_D1_ACCOUNT_ID
    require_env AOTA_D1_DATABASE_ID
    require_env AOTA_D1_API_TOKEN
    AUTO_MIGRATE="${AOTA_AUTO_MIGRATE:-false}"
    ENV_PAIRS="AOTA_SERVERLESS=true|AOTA_AUTO_MIGRATE=${AUTO_MIGRATE}|AOTA_READ_CACHE_TTL_SECONDS=0|AOTA_DB_DRIVER=d1|AOTA_PRIVATE_S3=true|AOTA_S3_REGION=${S3_REGION}|AOTA_STORAGE_TYPE=s3|AOTA_TRUSTED_PROXIES=0.0.0.0/0,::/0"
    ENV_PAIRS="${ENV_PAIRS}|AOTA_D1_ACCOUNT_ID=${AOTA_D1_ACCOUNT_ID}"
    ENV_PAIRS="${ENV_PAIRS}|AOTA_D1_DATABASE_ID=${AOTA_D1_DATABASE_ID}"
    ENV_PAIRS="${ENV_PAIRS}|AOTA_D1_API_TOKEN=${AOTA_D1_API_TOKEN}"
    ;;
  *)
    echo "Unsupported AOTA_DB_DRIVER '$DB_DRIVER' for Cloud Run deployment (expected postgres or d1)." >&2
    exit 1
    ;;
esac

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

set -- \
  run deploy "$SERVICE_NAME" \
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

if [ -n "${CLOUDSQL_INSTANCE:-}" ]; then
  set -- "$@" --add-cloudsql-instances="${CLOUDSQL_INSTANCE}"
fi

gcloud "$@"

SERVICE_URL="$(gcloud run services describe "$SERVICE_NAME" --region="$REGION" --format='value(status.url)')"
echo "Deployed $SERVICE_NAME (db=$DB_DRIVER) at $SERVICE_URL"
if [ -n "${CLOUDSQL_INSTANCE:-}" ]; then
  echo "Attached Cloud SQL instance: ${CLOUDSQL_INSTANCE}"
  echo "Reminder: ensure the Cloud Run runtime service account has the IAM role roles/cloudsql.client."
fi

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
