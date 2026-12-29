# Deploying AOTA

AOTA ships as a multi-architecture container image (`ghcr.io/ahua9527/aota`, supporting `linux/amd64` and `linux/arm64`) with embedded web apps, SQLite, iOS/Android signing tools (`zsign`, `apksigner`, JRE 21), and read-only local macOS notarization-ticket detection. The exact same image runs both the **primary server** and the optional **office LAN cache node**.

---

## Deployment Modes at a Glance

| Mode | Best For | Components | Storage |
| :--- | :--- | :--- | :--- |
| **1. Single Container** | Small teams, quick self-hosting | 1 container (`aota`) + HTTPS reverse proxy | Local Docker volume |
| **2. Cloud Object Storage** | Production teams, low VPS bandwidth | 1 lightweight VPS (`aota`) + S3 / Cloudflare R2 / Google Cloud Storage | Private S3 / R2 / GCS + scheduled SQLite backups |
| **3. Office LAN Acceleration** | Multi-device QA & large mobile/desktop builds | Public VPS (`aota`) + S3 / R2 + Office Cache (`aota-cache`) | S3 / R2 + local office cache |
| **4. Serverless (Cloudflare or Pure GCP)** | Zero idle cost, global edge downloads, or no VM ops | Cloudflare Workers + D1 + R2, or Google Cloud Run + Cloud SQL for PostgreSQL + GCS | D1 + R2, or Cloud SQL + GCS |

For full Serverless setup (Pure Cloudflare Serverless, Pure GCP Cloud Run + Cloud SQL for PostgreSQL + GCS, and Hybrid Cloud Run + Cloudflare D1/R2), see [`docs/serverless.md`](serverless.md).

---

## 1. Quick Start (Single Container)

Download [`docker-compose.yml`](../docker-compose.yml) and [`.env.example`](../.env.example):

```sh
mkdir -p aota && cd aota
curl -fsSLO https://raw.githubusercontent.com/Ahua9527/AOTA/main/docker-compose.yml
curl -fsSL https://raw.githubusercontent.com/Ahua9527/AOTA/main/.env.example -o .env
```

Generate secrets and fill `.env`:

```sh
# 1) Admin token (used to sign into /admin and CLI)
openssl rand -hex 32

# 2) Encryption key for automated iOS/Android signing certificates (32-byte base64)
openssl rand -base64 32
```

Set at minimum `AOTA_PRIMARY_DOMAIN`, `AOTA_ADMIN_TOKEN`, and `AOTA_SECRET_KEY` in `.env`, then start:

```sh
docker compose up -d
```

Verify health:

```sh
curl -fsS http://127.0.0.1:8000/healthz
```

### Sparkle appcast for macOS

AOTA serves a public Sparkle 2 appcast at `https://your-domain.example/sparkle/<product-slug>/appcast.xml` **only when `published=true`, `access_mode=public`, and at least one `macos` variant is published**. Generate the EdDSA signature on the build host and pass it with `--sparkle-ed-signature` or `sparkle_ed_signature` in the release manifest. The server preserves the package and publisher-provided signature, and does not perform macOS signing, notarization, or Sparkle private-key signing. Releases without a Sparkle signature remain publishable and are listed without `sparkle:edSignature`.

When password (`password`) or share-link (`link`) access protection is enabled, `/sparkle/<product-slug>/appcast.xml` intentionally returns HTTP `404` so protected artifacts and release metadata are never exposed publicly (unauthenticated Sparkle client update checks and CI polling `appcast.xml` will not work). Under protected distribution, inspect `access_mode`, `sparkle_feed`, existing macOS versions/builds, and `sparkle_ed_signature` via authenticated CLI (`aota product inspect <slug> --json`, `aota release list <slug> --platform macos --json`) or MCP (`aota_inspect_product`).

### Reverse Proxy (HTTPS Required for iOS OTA)

iOS `itms-services://` OTA installation requires a valid HTTPS certificate. Example Caddyfile:

```caddyfile
ota.example.com {
    request_body {
        max_size 2GB
    }
    reverse_proxy 127.0.0.1:8000
}
```

Open `https://ota.example.com/admin` and sign in with `AOTA_ADMIN_TOKEN`.

---

## 2. Production Setup with S3 / Cloudflare R2 / Google Cloud Storage

For production traffic, store build packages in S3-compatible object storage (Cloudflare R2, Google Cloud Storage via S3 HMAC, AWS S3, or MinIO) so downloads bypass your VPS:

1. Enable private S3 mode in `.env` (recommended):
   ```env
   AOTA_PRIVATE_S3=true
   # Set AOTA_S3_REGION=us-east-1 for AWS S3, or leave unset / `auto` for Cloudflare R2 and Google Cloud Storage (or set your GCS bucket region such as `us-central1`).
   AOTA_S3_REGION=auto
   ```
2. Restart the container (`docker compose up -d`).
3. Open **Admin Console → Settings → Storage Service**, switch to **Object Storage (S3 / R2 / GCS)**, enter your Endpoint, Bucket, Access Key ID, and Secret Access Key, and click **Save Settings**.
4. In **Settings → Data Backups**, enable **Scheduled Backups** to automatically back up SQLite metadata to the same bucket.

> [!TIP]
> You do not need to mount a `config.json` file. All server settings—including `private_s3`, declarative S3 bootstrap (`AOTA_STORAGE_TYPE`, `AOTA_S3_*`), and `lan_cache`—can be configured purely via environment variables, making AOTA compatible with Docker Compose, Sealos, Coolify, and other container PaaS platforms.

### Google Cloud Storage (S3 HMAC)

AOTA works directly with **Google Cloud Storage** through its S3-compatible XML API and HMAC keys—no separate GCS SDK or cross-cloud storage is required.

#### 1. Create a Bucket & Service Account HMAC Key

1. Create a GCS bucket (for example, `aota-releases`) in the Google Cloud Console or with `gcloud storage buckets create gs://aota-releases --location=us-central1 --uniform-bucket-level-access`.
2. Create (or pick) a dedicated service account and grant it **`Storage Object Admin`** (`roles/storage.objectAdmin`) on that bucket.
3. In Google Cloud Console, open **Cloud Storage → Settings → Interoperability → Access keys for service accounts**, click **Create a key for a service account**, and save the generated **Access key** (`GOOG1E...`) and **Secret**.

#### 2. Configure AOTA Settings or Environment Variables

| Setting | Env Var | Value |
| :--- | :--- | :--- |
| Storage Type | `AOTA_STORAGE_TYPE` | `s3` |
| Endpoint URL | `AOTA_S3_ENDPOINT` | `https://storage.googleapis.com` |
| Bucket Name | `AOTA_S3_BUCKET` | `<your-gcs-bucket>` |
| Access Key ID | `AOTA_S3_ACCESS_KEY` | `<service-account-hmac-access-key>` (`GOOG1E...`) |
| Secret Access Key | `AOTA_S3_SECRET_KEY` | `<service-account-hmac-secret>` |
| Signing Region | `AOTA_S3_REGION` | `auto` (default) or your bucket region (e.g. `us-central1`) |

#### 3. Public Bucket vs. Private Bucket Mode

| Mode | Configuration | Access Control & Trade-offs |
| :--- | :--- | :--- |
| **Private Bucket (Recommended)** | `AOTA_PRIVATE_S3=true`, leave **Public CDN Domain** (`AOTA_S3_PUBLIC_URL`) empty, do **not** grant `allUsers` | Downloads redirect (`302`) to short-lived (15 min) SigV4 presigned `https://storage.googleapis.com/<bucket>/<key>` URLs with `response-content-disposition`. Works with password-gated products, share links, and office LAN cache. |
| **Public Bucket** | `AOTA_PRIVATE_S3=false`, grant `allUsers` **`Storage Object Viewer`** (`roles/storage.objectViewer`) on the bucket, and set **Public CDN Domain** (`AOTA_S3_PUBLIC_URL`) to `https://storage.googleapis.com/<bucket>` (or a Cloud Load Balancer + Cloud CDN custom domain) | Downloads redirect (`302`) directly to `<s3_public_url>/<object_key>`. Simpler for public open-source releases and Cloud CDN caching, but object URLs are publicly reachable if guessed. |

#### 4. Configure Bucket CORS for Browser Direct Uploads

If you upload packages through the Admin Web UI directly to GCS presigned URLs, configure CORS on the bucket so browsers can issue `PUT` requests and read the `ETag` response header:

```json
[
  {
    "origin": ["https://ota.example.com"],
    "method": ["GET", "HEAD", "PUT", "OPTIONS"],
    "responseHeader": ["Content-Type", "ETag", "Content-Length"],
    "maxAgeSeconds": 3600
  }
]
```

Apply the CORS policy with `gcloud` (or `gsutil`):

```sh
gcloud storage buckets update gs://<your-gcs-bucket> --cors-file=cors.json
# Legacy alternative:
# gsutil cors set cors.json gs://<your-gcs-bucket>
```

> [!NOTE]
> GCS XML API does not implement S3 multi-object `DeleteObjects` (`POST /?delete`) and returns `404 NoSuchKey` on single `DELETE` of an absent key. AOTA automatically detects `storage.googleapis.com` (and caches fallback for custom domains), skips batch `POST /?delete`, performs bounded concurrent single `DELETE` requests for `retain_releases` pruning and orphan cleanup, and handles `404 NoSuchKey` idempotently.

---

## 3. Office LAN Cache Acceleration (Optional)

When publishing large builds or testing across many office devices, run a cache node on an always-on office machine (Mac, Linux mini-PC, or NAS) using the same Docker image:

1. Generate a shared cache key with `openssl rand -base64 32`.
2. On the **primary VPS**, add these variables to `.env` and restart:
   ```env
   AOTA_PRIVATE_S3=true
   AOTA_LAN_CACHE_ORIGIN=https://lan-ota.example.com
   AOTA_LAN_CACHE_KEY=<shared-base64-key>
   AOTA_OFFICE_NETWORKS=203.0.113.10/32
   AOTA_TRUSTED_PROXIES=127.0.0.1,172.16.0.0/12
   ```
3. On the **office cache host**, set `AOTA_PRIMARY_DOMAIN`, `AOTA_LAN_CACHE_KEY`, and `AOTA_IMAGE_TAG` in `.env`, and start the cache profile:
   ```sh
   docker compose --profile cache up -d aota-cache
   ```
4. Terminate HTTPS for `https://lan-ota.example.com` (e.g., via Caddy with DNS-01 ACME challenge) forwarding to `127.0.0.1:8081`.

For detailed routing, iOS re-signing offload, and verification steps, see [`docs/shared-lan-cache.zh-CN.md`](shared-lan-cache.zh-CN.md).

---

## Image Tags & Upgrading

GitHub Actions automatically publishes multi-arch (`linux/amd64`, `linux/arm64`) images to `ghcr.io/ahua9527/aota`:

| Tag | Meaning | Recommended For |
| :--- | :--- | :--- |
| `vX.Y.Z` (e.g. `v0.4.0`) | Pinned release version | Production primary server & LAN cache (keeps both versions locked together) |
| `latest` | Latest stable release | Simple single-node self-hosting |
| `main` / `main-<sha>` | Latest build from `main` branch | Staging / early testing |

### Upgrade Procedure

```sh
# Pull the target tag configured in .env (AOTA_IMAGE_TAG) and recreate cleanly:
docker compose pull
docker compose up -d
```

If you run an office LAN cache node, **upgrade both the primary server and `aota-cache` to the same image tag** so upload receipts and re-signing contracts stay in sync.

### CLI & Skill Updates

Release publishers using the `aota` CLI can self-update at any time:

```sh
aota update
```

### Upgrading from Fenfa

AOTA no longer reads any Fenfa names. Before starting AOTA on an existing Fenfa deployment:

1. **Database file**: the server opens `aota.db` in the data directory and never `fenfa.db`. If the data directory has `fenfa.db` but no `aota.db` and no database path is set, the server refuses to start rather than create an empty database. Stop the server, rename `fenfa.db` to `aota.db` together with `fenfa.db-wal` and `fenfa.db-shm` if they exist (to `aota.db-wal`, `aota.db-shm`), or set `AOTA_DB_PATH` (or `-db-path`) to the old file.
2. **Environment variables**: rename every `FENFA_*` variable to `AOTA_*` (for example `FENFA_ADMIN_TOKEN` → `AOTA_ADMIN_TOKEN`, `FENFA_DATA_DIR` → `AOTA_DATA_DIR`), including on office cache machines; old names are ignored. Give `AOTA_SECRET_KEY` the exact value of your old `FENFA_SECRET_KEY`, otherwise stored signing secrets and personal token plaintexts can no longer be decrypted.
3. **CLI**: the config file is now `~/.config/aota/config.json` (or `$XDG_CONFIG_HOME/aota/config.json`, or the path in `AOTA_CONFIG`); `~/.config/fenfa/config.json` is no longer read. Move it there or run `aota auth login` again. CLI variables such as `FENFA_SERVER`, `FENFA_TOKEN`, and `FENFA_PROFILE` become `AOTA_SERVER`, `AOTA_TOKEN`, and `AOTA_PROFILE`.

---

## Environment Variables Reference

All environment variables override corresponding keys in `config.json` (see [`docs/config.example.json`](config.example.json)).

| Variable | Required | Default | Description |
| :--- | :---: | :--- | :--- |
| `AOTA_ADMIN_TOKEN` | Yes* | — | Primary administrator token (or set `auth.admin_tokens` in `config.json`) |
| `AOTA_PRIMARY_DOMAIN` | Yes | `http://localhost:8000` | Public HTTPS origin of the server (e.g., `https://ota.example.com`) |
| `AOTA_SECRET_KEY` | Recommended | — | 32-byte base64 key encrypting iOS/Android signing credentials in SQLite |
| `AOTA_PORT` | No | `8000` | HTTP listen port |
| `AOTA_ORGANIZATION` | No | `AOTA Distribution` | Default organization display name |
| `AOTA_MCP_ENABLED` | No | `false` | Enable Remote Streamable HTTP MCP endpoint at `/mcp` |
| `AOTA_PRIVATE_S3` | No | `false` | Issue presigned S3 / R2 / GCS download URLs instead of public bucket URLs |
| `AOTA_S3_REGION` | No | `auto` | S3 signing region (`auto` for Cloudflare R2 / GCS, or an explicit region such as `us-central1` / `us-east-1`) |
| `AOTA_LAN_CACHE_ORIGIN` | No | — | Public HTTPS origin of the office LAN cache node |
| `AOTA_LAN_CACHE_KEY` | If cache enabled | — | 32-byte base64 shared key between primary server and cache node |
| `AOTA_OFFICE_NETWORKS` | If cache enabled | — | Comma-separated CIDR list of office egress IPs |
| `AOTA_TRUSTED_PROXIES` | No | *(empty)* | Comma-separated reverse proxy IPs/CIDRs trusted for `X-Forwarded-For` |
| `AOTA_DATA_DIR` | No | `data` | Directory holding `aota.db` (`/data` in Docker) when using SQLite |
| `AOTA_DB_PATH` | No | `<data_dir>/aota.db` | Explicit SQLite database file path |
| `DATABASE_URL` | No | — | PostgreSQL / Cloud SQL DSN (`postgres://...`, `postgresql://...`, or libpq `host=...`); auto-selects `postgres` driver when `AOTA_DB_DRIVER` is unset |
| `AOTA_DATABASE_URL` | No | — | Alternative PostgreSQL / Cloud SQL DSN used when `DATABASE_URL` is unset |
| `AOTA_DB_DRIVER` | No | `sqlite` | Database backend: `sqlite`, `postgres`, or `d1` |
| `AOTA_SERVERLESS` | No | `false` | Serverless runtime mode (disables in-process background loops/read cache and tunes Postgres pool limits) |
| `AOTA_AUTO_MIGRATE` | No | `true` | Run startup schema migrations (multi-instance safe on PostgreSQL via `pg_advisory_lock`) |
| `AOTA_SECONDARY_DOMAINS` | No | — | Comma-separated alternate download origins |
| `AOTA_BUNDLE_ID_PREFIX` | No | `com.aota.profile` | Prefix used for generated UDID enrollment profiles |
| `AOTA_SIGNING_DIR` | No | — | Optional host directory for file-based iOS/Android signing policies |

---

## Security & Backup Checklist

- **Protect secrets**: Never commit `.env` or `config.json`. Back up `AOTA_SECRET_KEY` safely—losing it makes stored signing certificates unreadable.
- **Avoid Watchtower auto-restarts during heavy signing**: In-memory re-signing queues are cleared on container restart; prefer deliberate `docker compose pull && docker compose up -d` upgrades.
- **Sanitize reverse proxy access logs**: Strip `a`, `lan`, and `ticket` query parameters in Caddy/Nginx access logs if you log full query strings.
- **Configure `AOTA_TRUSTED_PROXIES` accurately**: When behind Caddy, Nginx, or Cloudflare, list only your actual proxy IPs/CIDRs so office-IP detection cannot be spoofed.
