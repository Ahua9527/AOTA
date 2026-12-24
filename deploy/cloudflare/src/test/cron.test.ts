import assert from 'node:assert/strict'
import { test } from 'node:test'
import { runCron } from '../cron.ts'
import { createMockEnv } from './mock_env.ts'

test('cron delivers webhooks locally, cleans expired uploads, and skips waking Cloud Run when idle', async () => {
  const { env, db, bucket } = createMockEnv({ COMPUTE_ORIGIN: 'https://cloudrun.example.run.app' })
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const old = new Date(now - 30 * 60 * 1000).toISOString()
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()

  db.db.prepare(
    "INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_c', 'cron-app', 'Cron App', 1, ?, ?, 'public', 0)",
  ).run(old, old)
  db.db.prepare(
    "INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES ('var_c', 'prd_c', 'macos', 1, 0, ?, ?)",
  ).run(old, old)
  db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_c', '', 'var_c', '1.0.0', 1, 'notes', 512, 'abc', 's3://uploads/a.dmg', 'a.dmg', '.dmg', 'application/x-apple-diskimage', 0, 0, ?)",
  ).run(old)
  db.db.prepare(
    "INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES ('prd_c', 'json', 'https://hooks.example.com/aota', 'hook-secret', '2026-01-01T00:00:00.000Z', ?)",
  ).run(old)
  await bucket.put('uploads/stale.dmg', new Uint8Array([1, 2, 3]))
  db.db.prepare(
    "INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES ('upl_stale', 'prd_c', 'var_c', 'rel_s', 'stale.dmg', 3, 1024, 'uploads/stale.dmg', 'mp', 'uploading', ?, ?)",
  ).run(stale, stale)

  const calls: string[] = []
  const origFetch = globalThis.fetch
  globalThis.fetch = async (input) => {
    calls.push(String(input))
    return new Response('ok', { status: 200 })
  }
  try {
    const idleSummary = await runCron(env, now)
    assert.equal(idleSummary.webhooksDelivered, 1)
    assert.equal(idleSummary.expiredUploads, 1)
    assert.equal(idleSummary.computeWoken, false)
    assert.equal(idleSummary.pendingHeavyJobs, 0)
    assert.equal(calls.filter((u) => u.includes('cloudrun.example.run.app')).length, 0)
    assert.equal(await bucket.head('uploads/stale.dmg'), null)

    // Now enqueue a pending resign_job -> cron MUST wake Cloud Run /internal/serverless/tick.
    db.db.prepare(
      "INSERT INTO resign_jobs (id, release_id, variant_id, status, device_ids_json, via, attempts, last_error, created_at, updated_at) VALUES ('rsj_1', 'rel_c', 'var_c', 'pending', '[]', 'server', 0, '', ?, ?)",
    ).run(old, old)
    const wakeSummary = await runCron(env, now)
    assert.equal(wakeSummary.pendingHeavyJobs, 1)
    assert.equal(wakeSummary.computeWoken, true)
    assert.ok(calls.some((u) => u === 'https://cloudrun.example.run.app/internal/serverless/tick'))
  } finally {
    globalThis.fetch = origFetch
  }
})

test('cron aborts expired R2 multipart uploads, drains object_cleanup_tasks, and wakes Cloud Run when backup is due', async () => {
  const { env, db, bucket } = createMockEnv({
    COMPUTE_ORIGIN: 'https://cloudrun.example.run.app',
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()

  db.db.prepare(
    "UPDATE system_settings SET backup_enabled = 1, backup_interval_hours = 24, last_backup_at = NULL WHERE id = 'default'",
  ).run()
  await bucket.put('uploads/abandoned.ipa', new Uint8Array([1, 2]))
  await bucket.put('uploads/orphan.dmg', new Uint8Array([3, 4]))
  db.db.prepare(
    "INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES ('upl_mp', 'prd_1', 'var_1', 'rel_1', 'abandoned.ipa', 2, 1024, 'uploads/abandoned.ipa', 'mp-abort-1', 'uploading', ?, ?)",
  ).run(stale, stale)
  db.db.prepare(
    "INSERT INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) VALUES ('uploads/orphan.dmg', 'https://acct.r2.cloudflarestorage.com', 'aota-releases', ?)",
  ).run(stale)

  const calls: Array<{ method: string; url: string }> = []
  const origFetch = globalThis.fetch
  globalThis.fetch = async (input, init) => {
    calls.push({ method: init?.method || 'GET', url: String(input) })
    return new Response(null, { status: 204 })
  }
  try {
    const summary = await runCron(env, now)
    assert.equal(summary.expiredUploads, 1)
    assert.equal(summary.pendingHeavyJobs, 1)
    assert.equal(summary.computeWoken, true)
    assert.ok(calls.some((c) => c.method === 'DELETE' && c.url.includes('uploadId=mp-abort-1')))
    assert.ok(calls.some((c) => c.method === 'POST' && c.url === 'https://cloudrun.example.run.app/internal/serverless/tick'))
    assert.equal(await bucket.head('uploads/orphan.dmg'), null)
    const remaining = db.db.prepare('SELECT COUNT(*) AS cnt FROM object_cleanup_tasks').get() as { cnt: number }
    assert.equal(remaining.cnt, 0)
  } finally {
    globalThis.fetch = origFetch
  }
})
