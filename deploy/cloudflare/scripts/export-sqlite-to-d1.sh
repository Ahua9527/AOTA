#!/bin/sh
set -eu

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "Usage: $0 <path-to-aota.db> [output.sql]" >&2
  exit 1
fi

DB_PATH="$1"
OUT_SQL="${2:-aota-d1-import.sql}"

if [ ! -f "$DB_PATH" ]; then
  echo "Database file not found: $DB_PATH" >&2
  exit 1
fi

if ! command -v sqlite3 >/dev/null 2>&1; then
  echo "sqlite3 CLI is required" >&2
  exit 1
fi

TMP_SQL="$(mktemp)"
trap 'rm -f "$TMP_SQL"' EXIT

# Export data-only INSERT statements after 0001_init.sql has been applied.
# Strip transaction statements (BEGIN/COMMIT/ROLLBACK/PRAGMA), which D1 rejects.
sqlite3 "$DB_PATH" ".dump --data-only" > "$TMP_SQL"

{
  echo "-- Data export from $DB_PATH for Cloudflare D1"
  echo "-- Apply migrations/0001_init.sql first via: wrangler d1 migrations apply <db> --remote"
  grep -Ev '^(PRAGMA |BEGIN TRANSACTION;|COMMIT;|ROLLBACK;|DELETE FROM sqlite_sequence;|INSERT INTO sqlite_sequence )' "$TMP_SQL" \
    | sed -E 's/^INSERT INTO /INSERT OR REPLACE INTO /'
} > "$OUT_SQL"

echo "Wrote D1-compatible SQL export to $OUT_SQL"
echo "Import with: wrangler d1 execute <db-name> --remote --file=$OUT_SQL"
