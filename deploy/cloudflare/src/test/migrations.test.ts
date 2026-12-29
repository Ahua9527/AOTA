import assert from 'node:assert/strict'
import fs from 'node:fs'
import path from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { test } from 'node:test'
import { MIGRATIONS_DIR, applyMigrations, listMigrationFiles } from './mock_env.ts'

const DROPPED_LEGACY_INDEXES = [
  'idx_releases_lan_only',
  'idx_events_status',
  'idx_events_error_code',
  'idx_releases_app_created',
  'idx_upload_sessions_status',
  'idx_events_variant_id',
  'idx_releases_variant_id',
  'idx_releases_app_id',
  'idx_device_app_bindings_variant_id',
  'idx_ud_id_nonces_browser_token_hash',
  'idx_variants_platform',
  'idx_variants_product_id',
]

const EXPECTED_NEW_INDEXES = [
  'idx_events_status_ts',
  'idx_events_error_code_ts',
  'idx_ios_devices_reg_created',
  'idx_ios_devices_ud_id_lower',
  'idx_releases_var_lan_build_created',
  'idx_releases_lan_only_active',
  'idx_releases_var_created',
  'idx_releases_var_dl',
  'idx_releases_app_build_created',
  'idx_upload_sessions_status_created',
  'idx_upload_sessions_status_updated',
  'idx_variants_prod_plat_pub_sort',
]

function userIndexes(db: DatabaseSync): Set<string> {
  const rows = db
    .prepare("SELECT name FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex_%'")
    .all() as Array<{ name: string }>
  return new Set(rows.map((r) => r.name))
}

function explain(db: DatabaseSync, sql: string, params: unknown[] = []): string {
  const rows = db.prepare(`EXPLAIN QUERY PLAN ${sql}`).all(...(params as [])) as Array<{ detail: string }>
  return rows.map((r) => r.detail).join(' | ')
}

test('0002_perf_indexes upgrades an existing 0001_init D1 database safely and idempotently', () => {
  const db = new DatabaseSync(':memory:')
  const initSQL = fs.readFileSync(path.join(MIGRATIONS_DIR, '0001_init.sql'), 'utf8')
  const perfSQL = fs.readFileSync(path.join(MIGRATIONS_DIR, '0002_perf_indexes.sql'), 'utf8')

  db.exec(initSQL)

  const before = userIndexes(db)
  for (const name of DROPPED_LEGACY_INDEXES) {
    assert.ok(before.has(name), `expected ${name} in 0001_init.sql`)
  }

  const now = '2026-06-01T12:00:00.000Z'
  db.prepare(
    "INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_1', 'demo', 'Demo', 1, ?, ?, 'public', 0)",
  ).run(now, now)
  db.prepare(
    "INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES ('var_1', 'prd_1', 'macos', 1, 0, ?, ?)",
  ).run(now, now)
  db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_1', 'app_1', 'var_1', '1.0.0', 10, 1024, 'aaa', 's3://a', 'a.dmg', '.dmg', 'application/octet-stream', 5, 0, ?)",
  ).run(now)
  db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_2', 'app_1', 'var_1', '1.0.1', 11, 2048, 'bbb', 's3://b', 'b.dmg', '.dmg', 'application/octet-stream', 0, 1, ?)",
  ).run(now)
  db.prepare(
    "INSERT INTO events (ts, type, product_id, variant_id, release_id, status, error_code) VALUES (?, 'download', 'prd_1', 'var_1', 'rel_1', 'failed', 'SIGN_TIMEOUT')",
  ).run(now)
  db.prepare(
    "INSERT INTO ios_devices (id, ud_id, device_name, apple_registered, created_at) VALUES ('dev_1', '00008130-ABCD1234', 'iPhone', 0, ?)",
  ).run(now)
  db.prepare(
    "INSERT INTO upload_sessions (id, product_id, variant_id, release_id, status, created_at, updated_at) VALUES ('upl_1', 'prd_1', 'var_1', 'rel_3', 'uploading', ?, ?)",
  ).run(now, now)

  // Apply upgrade migration twice to prove idempotency.
  for (let pass = 1; pass <= 2; pass++) {
    db.exec(perfSQL)
    const after = userIndexes(db)
    for (const dropped of DROPPED_LEGACY_INDEXES) {
      assert.equal(after.has(dropped), false, `pass ${pass}: ${dropped} should be dropped`)
    }
    for (const created of EXPECTED_NEW_INDEXES) {
      assert.equal(after.has(created), true, `pass ${pass}: ${created} should exist`)
    }
  }

  // Verify existing rows survived untouched.
  for (const [table, expected] of [
    ['products', 1],
    ['variants', 1],
    ['releases', 2],
    ['events', 1],
    ['ios_devices', 1],
    ['upload_sessions', 1],
  ] as const) {
    const row = db.prepare(`SELECT COUNT(*) AS cnt FROM ${table}`).get() as { cnt: number }
    assert.equal(row.cnt, expected, `${table} row count should survive migration`)
  }

  const dev = db
    .prepare('SELECT id FROM ios_devices WHERE LOWER(ud_id) = LOWER(?) LIMIT 1')
    .get('00008130-abcd1234') as { id: string } | undefined
  assert.equal(dev?.id, 'dev_1')
})

test('D1 migrations produce optimal EXPLAIN QUERY PLAN for hot Worker queries', () => {
  const db = new DatabaseSync(':memory:')
  assert.ok(listMigrationFiles().length >= 2)
  applyMigrations(db)

  const checks: Array<{ name: string; sql: string; params: unknown[]; mustHave: string[]; forbid: string[] }> = [
    {
      name: 'ProductLatest (lan_only=0)',
      sql: 'SELECT r.*, v.arch AS variant_arch FROM releases r JOIN variants v ON v.id = r.variant_id WHERE v.product_id = ? AND v.published = 1 AND v.platform = ? AND r.lan_only = 0 ORDER BY r.build DESC, r.created_at DESC LIMIT 1',
      params: ['prd_1', 'macos'],
      mustHave: ['idx_variants_prod_plat_pub_sort', 'idx_releases_var_lan_build_created'],
      forbid: ['idx_releases_lan_only', 'idx_variants_plat_created'],
    },
    {
      name: 'SparkleAppcast variants lookup',
      sql: 'SELECT * FROM variants WHERE product_id = ? AND platform = ? AND published = 1 ORDER BY sort_order ASC, created_at ASC',
      params: ['prd_1', 'macos'],
      mustHave: ['idx_variants_prod_plat_pub_sort'],
      forbid: ['USE TEMP B-TREE', 'idx_variants_plat_created'],
    },
    {
      name: 'SparkleAppcast (single variant)',
      sql: 'SELECT * FROM releases WHERE variant_id IN (?) AND lan_only = 0 ORDER BY build DESC, created_at DESC, id DESC LIMIT 20',
      params: ['var_1'],
      mustHave: ['idx_releases_var_lan_build_created'],
      forbid: ['idx_releases_lan_only', 'USE TEMP B-TREE'],
    },
    {
      name: 'SparkleAppcast (multi variant)',
      sql: 'SELECT * FROM releases WHERE variant_id IN (?, ?) AND lan_only = 0 ORDER BY build DESC, created_at DESC, id DESC LIMIT 20',
      params: ['var_1', 'var_2'],
      mustHave: ['idx_releases_var_lan_build_created'],
      forbid: ['idx_releases_lan_only'],
    },
    {
      name: 'LANCacheLANOnly partial covering index',
      sql: 'SELECT id, sha256, size_bytes FROM releases WHERE lan_only AND id > ? ORDER BY id LIMIT 500',
      params: [''],
      mustHave: ['COVERING INDEX idx_releases_lan_only_active'],
      forbid: ['USE TEMP B-TREE', 'sqlite_autoindex_releases_1'],
    },
    {
      name: 'AdminListEvents?status=failed',
      sql: 'SELECT * FROM events WHERE status = ? ORDER BY ts DESC LIMIT 100 OFFSET 0',
      params: ['failed'],
      mustHave: ['idx_events_status_ts'],
      forbid: ['USE TEMP B-TREE'],
    },
    {
      name: 'AdminListEvents?error_code=SIGN_TIMEOUT',
      sql: 'SELECT * FROM events WHERE error_code = ? ORDER BY ts DESC LIMIT 100 OFFSET 0',
      params: ['SIGN_TIMEOUT'],
      mustHave: ['idx_events_error_code_ts'],
      forbid: ['USE TEMP B-TREE'],
    },
    {
      name: 'AdminListIOSDevices?unregistered=true',
      sql: 'SELECT * FROM ios_devices WHERE apple_registered = 0 ORDER BY created_at DESC LIMIT 100 OFFSET 0',
      params: [],
      mustHave: ['idx_ios_devices_reg_created'],
      forbid: ['USE TEMP B-TREE', 'SCAN ios_devices'],
    },
    {
      name: 'UDIDCallback LOWER(ud_id)',
      sql: 'SELECT id FROM ios_devices WHERE LOWER(ud_id) = LOWER(?) LIMIT 1',
      params: ['00008130-abcd'],
      mustHave: ['idx_ios_devices_ud_id_lower'],
      forbid: ['SCAN ios_devices'],
    },
    {
      name: 'releasesMissingDevices',
      sql: 'SELECT * FROM releases WHERE variant_id = ? ORDER BY created_at DESC LIMIT 1',
      params: ['var_1'],
      mustHave: ['idx_releases_var_created'],
      forbid: ['USE TEMP B-TREE'],
    },
    {
      name: 'AdminListProducts SUM(download_count) covering',
      sql: 'SELECT variant_id, SUM(download_count) FROM releases WHERE variant_id IN (?, ?) GROUP BY variant_id',
      params: ['var_1', 'var_2'],
      mustHave: ['COVERING INDEX idx_releases_var_dl'],
      forbid: ['USE TEMP B-TREE'],
    },
    {
      name: 'AppDetailJSON',
      sql: 'SELECT * FROM releases WHERE app_id = ? ORDER BY build DESC, created_at DESC LIMIT 10',
      params: ['app_1'],
      mustHave: ['idx_releases_app_build_created'],
      forbid: ['USE TEMP B-TREE'],
    },
    {
      name: 'Cron expire stale upload_sessions',
      sql: "SELECT id, object_key, multipart_id FROM upload_sessions WHERE status = 'uploading' AND created_at < ? LIMIT 50",
      params: ['2026-06-01T00:00:00.000Z'],
      mustHave: ['idx_upload_sessions_status_created'],
      forbid: ['SCAN upload_sessions'],
    },
    {
      name: 'Cron prune finished upload_sessions',
      sql: "DELETE FROM upload_sessions WHERE status IN ('done', 'failed') AND updated_at < ?",
      params: ['2026-06-01T00:00:00.000Z'],
      mustHave: ['idx_upload_sessions_status_updated'],
      forbid: ['SCAN upload_sessions'],
    },
  ]

  for (const c of checks) {
    const plan = explain(db, c.sql, c.params)
    for (const want of c.mustHave) {
      assert.ok(plan.includes(want), `${c.name}: plan "${plan}" missing "${want}"`)
    }
    for (const bad of c.forbid) {
      assert.equal(plan.includes(bad), false, `${c.name}: plan "${plan}" unexpectedly contains "${bad}"`)
    }
  }
})

test('dropping the 7 redundant left-prefix indexes causes zero query plan regressions in D1', () => {
  const db = new DatabaseSync(':memory:')
  applyMigrations(db)

  const checks: Array<{ name: string; sql: string; params: unknown[]; mustHave: string[]; forbid: string[] }> = [
    {
      name: 'events by variant_id (idx_events_var_ts)',
      sql: 'SELECT * FROM events WHERE variant_id = ? ORDER BY ts DESC LIMIT 100 OFFSET 0',
      params: ['var_1'],
      mustHave: ['idx_events_var_ts'],
      forbid: ['SCAN events', 'USE TEMP B-TREE'],
    },
    {
      name: 'events COUNT by variant_id (covering idx_events_var_ts)',
      sql: 'SELECT COUNT(*) FROM events WHERE variant_id = ?',
      params: ['var_1'],
      mustHave: ['COVERING INDEX idx_events_var_ts'],
      forbid: ['SCAN events'],
    },
    {
      name: 'releases by variant_id ordered (idx_releases_var_build_created)',
      sql: 'SELECT * FROM releases WHERE variant_id = ? ORDER BY build DESC, created_at DESC',
      params: ['var_1'],
      mustHave: ['idx_releases_var_build_created'],
      forbid: ['SCAN releases', 'USE TEMP B-TREE'],
    },
    {
      name: 'releases by variant_id pruneRetention',
      sql: 'SELECT id, storage_path FROM releases WHERE variant_id = ? AND id <> ? ORDER BY build DESC, created_at DESC',
      params: ['var_1', 'rel_keep'],
      mustHave: ['idx_releases_var_build_created'],
      forbid: ['SCAN releases', 'USE TEMP B-TREE'],
    },
    {
      name: 'releases by app_id ExportReleases (idx_releases_app_build_created)',
      sql: 'SELECT * FROM releases WHERE app_id = ? ORDER BY build DESC, created_at DESC LIMIT 5000',
      params: ['app_1'],
      mustHave: ['idx_releases_app_build_created'],
      forbid: ['SCAN releases', 'USE TEMP B-TREE'],
    },
    {
      name: 'device_app_bindings by variant_id JOIN (idx_bindings_var_udid)',
      sql: 'SELECT ios_devices.* FROM ios_devices INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id WHERE device_app_bindings.variant_id = ? ORDER BY ios_devices.created_at DESC LIMIT 100',
      params: ['var_1'],
      mustHave: ['COVERING INDEX idx_bindings_var_udid'],
      forbid: ['SCAN device_app_bindings', 'SCAN ios_devices'],
    },
    {
      name: 'device_app_bindings by variant_id cascade DELETE',
      sql: 'DELETE FROM device_app_bindings WHERE variant_id = ?',
      params: ['var_1'],
      mustHave: ['idx_bindings_var_udid'],
      forbid: ['SCAN device_app_bindings'],
    },
    {
      name: 'ud_id_nonces by browser_token_hash + used (idx_nonces_token_used)',
      sql: 'SELECT device_id FROM ud_id_nonces WHERE browser_token_hash = ? AND used = 1 AND expires_at > ? LIMIT 1',
      params: ['hash_1', '2026-06-01T00:00:00.000Z'],
      mustHave: ['idx_nonces_token_used'],
      forbid: ['SCAN ud_id_nonces'],
    },
    {
      name: 'variants by platform AdminListIOSVariants (idx_variants_plat_created)',
      sql: "SELECT v.id, v.identifier, p.name FROM variants v INNER JOIN products p ON p.id = v.product_id WHERE v.platform = 'ios' ORDER BY v.created_at ASC",
      params: [],
      mustHave: ['idx_variants_plat_created'],
      forbid: ['SCAN variants', 'USE TEMP B-TREE'],
    },
    {
      name: 'variants by product_id + published ProductDetail (idx_variants_prod_pub_sort)',
      sql: 'SELECT * FROM variants WHERE product_id = ? AND published = 1 ORDER BY sort_order ASC, created_at ASC',
      params: ['prd_1'],
      mustHave: ['idx_variants_prod_pub_sort'],
      forbid: ['SCAN variants', 'USE TEMP B-TREE'],
    },
    {
      name: 'variants by product_id loadWebhookVariants',
      sql: 'SELECT id, platform, arch, published FROM variants WHERE product_id = ?',
      params: ['prd_1'],
      mustHave: ['SEARCH variants USING INDEX idx_variants_prod_'],
      forbid: ['SCAN variants'],
    },
    {
      name: 'variants by product_id cascade DELETE',
      sql: 'DELETE FROM variants WHERE product_id = ?',
      params: ['prd_1'],
      mustHave: ['SEARCH variants USING INDEX idx_variants_prod_'],
      forbid: ['SCAN variants'],
    },
  ]

  for (const c of checks) {
    const plan = explain(db, c.sql, c.params)
    for (const want of c.mustHave) {
      assert.ok(plan.includes(want), `${c.name}: plan "${plan}" missing "${want}"`)
    }
    for (const bad of c.forbid) {
      assert.equal(plan.includes(bad), false, `${c.name}: plan "${plan}" unexpectedly contains "${bad}"`)
    }
  }
})
