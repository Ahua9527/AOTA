import assert from 'node:assert/strict'
import { performance } from 'node:perf_hooks'
import { test } from 'node:test'
import { runCron } from '../cron.ts'
import { deliverPendingWebhooks } from '../webhooks.ts'
import { createMockEnv } from './mock_env.ts'

test('cron delivers webhooks locally, cleans expired uploads, and prunes old finished sessions', async () => {
  const { env, db, bucket } = createMockEnv()
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const old = new Date(now - 30 * 60 * 1000).toISOString()
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()
  const ancient = new Date(now - 8 * 24 * 60 * 60 * 1000).toISOString()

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
  db.db.prepare(
    "INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES ('upl_old', 'prd_c', 'var_c', 'rel_o', 'old.dmg', 3, 1024, 'uploads/old.dmg', '', 'done', ?, ?)",
  ).run(ancient, ancient)

  const origFetch = globalThis.fetch
  globalThis.fetch = async () => new Response('ok', { status: 200 })
  try {
    const summary = await runCron(env, now)
    assert.equal(summary.webhooksDelivered, 1)
    assert.equal(summary.expiredUploads, 1)
    assert.equal(summary.cleanedObjects, 0)
    assert.equal(summary.prunedSessions, 1)
    assert.equal(await bucket.head('uploads/stale.dmg'), null)
  } finally {
    globalThis.fetch = origFetch
  }
})

test('cron aborts expired R2 multipart uploads and drains object_cleanup_tasks', async () => {
  const { env, db, bucket } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()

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
    assert.equal(summary.cleanedObjects, 1)
    assert.ok(calls.some((c) => c.method === 'DELETE' && c.url.includes('uploadId=mp-abort-1')))
    assert.equal(await bucket.head('uploads/orphan.dmg'), null)
    const remaining = db.db.prepare('SELECT COUNT(*) AS cnt FROM object_cleanup_tasks').get() as { cnt: number }
    assert.equal(remaining.cnt, 0)
  } finally {
    globalThis.fetch = origFetch
  }
})

test('deliverPendingWebhooks fast idle gate uses 1 D1 RTT across 200 webhooks and runCron uses 2 RTT idle', async () => {
  const { env, db } = createMockEnv()
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const old = new Date(now - 60 * 60 * 1000).toISOString()
  const cursor = new Date(now - 5 * 60 * 1000).toISOString()

  db.db.exec('BEGIN')
  for (let i = 0; i < 200; i++) {
    db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, 1, ?, ?, 'public', 0)")
      .run(`prd_${i}`, `app-${i}`, `App ${i}`, old, old)
    db.db
      .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES (?, ?, 'macos', 1, 0, ?, ?)")
      .run(`var_${i}`, `prd_${i}`, old, old)
    db.db
      .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES (?, '', ?, '1.0', 1, 's3://a.dmg', 0, ?)")
      .run(`rel_${i}`, `var_${i}`, old)
    db.db
      .prepare("INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES (?, 'json', 'https://hooks.example.com/a', 'sec', ?, ?)")
      .run(`prd_${i}`, cursor, old)
  }
  db.db.exec('COMMIT')

  db.resetMetrics()
  const idleHooks = await deliverPendingWebhooks(db, 'https://ota.example.com', 'https://ota.example.com', now)
  assert.deepEqual(idleHooks, { delivered: 0, failed: 0 })
  assert.equal(db.rttCount, 1)

  db.resetMetrics()
  const idleCron = await runCron(env, now)
  assert.deepEqual(idleCron, { webhooksDelivered: 0, webhooksFailed: 0, expiredUploads: 0, cleanedObjects: 0, prunedSessions: 0 })
  assert.equal(db.rttCount, 2)
})

test('deliverPendingWebhooks handles slow/failing webhook targets concurrently without head-of-line blocking', async () => {
  const { db } = createMockEnv()
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const old = new Date(now - 60 * 60 * 1000).toISOString()
  const releaseTime = new Date(now - 5 * 60 * 1000).toISOString()

  db.db.exec('BEGIN')
  for (let i = 0; i < 20; i++) {
    // Product 19 is unpublished (should advance cursor silently without HTTP call)
    const published = i === 19 ? 0 : 1
    db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, ?, ?, ?, 'public', 0)")
      .run(`prd_${i}`, `app-${i}`, `App ${i}`, published, old, old)
    db.db
      .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES (?, ?, 'macos', 1, 0, ?, ?)")
      .run(`var_${i}`, `prd_${i}`, old, old)
    db.db
      .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES (?, '', ?, '2.0', 2, 's3://a.dmg', 0, ?)")
      .run(`rel_${i}`, `var_${i}`, releaseTime)
    db.db
      .prepare("INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES (?, 'json', ?, 'sec', ?, ?)")
      .run(`prd_${i}`, `https://hooks.example.com/target/${i}`, old, old)
  }
  db.db.exec('COMMIT')

  const origFetch = globalThis.fetch
  let inFlight = 0
  let maxInFlight = 0
  globalThis.fetch = async (input) => {
    inFlight++
    if (inFlight > maxInFlight) maxInFlight = inFlight
    try {
      const u = String(input)
      // Target 0 & 1 are slow (120ms); target 2 fails with 500; others are fast (10ms)
      if (u.endsWith('/target/0') || u.endsWith('/target/1')) {
        await new Promise((r) => setTimeout(r, 120))
        return new Response('ok', { status: 200 })
      }
      if (u.endsWith('/target/2')) {
        await new Promise((r) => setTimeout(r, 10))
        return new Response('boom', { status: 500 })
      }
      await new Promise((r) => setTimeout(r, 10))
      return new Response('ok', { status: 200 })
    } finally {
      inFlight--
    }
  }
  try {
    db.resetMetrics()
    const t0 = performance.now()
    const res = await deliverPendingWebhooks(db, 'https://ota.example.com', 'https://ota.example.com', now)
    const elapsed = performance.now() - t0

    assert.equal(res.delivered, 18)
    assert.equal(res.failed, 1)
    assert.ok(maxInFlight >= 2 && maxInFlight <= 10, `expected bounded concurrency in [2,10], got ${maxInFlight}`)
    // Serial would be 2*120 + 17*10 = 410ms+; bounded concurrency finishes in ~130-220ms
    assert.ok(elapsed < 350, `expected concurrent delivery without HOL blocking, took ${elapsed.toFixed(1)}ms`)
    assert.equal(db.rttCount, 3)

    // Failed target 2 must NOT have its cursor advanced; succeeded targets & unpublished target 19 MUST advance
    const t2 = db.db.prepare("SELECT notified_at FROM product_webhooks WHERE product_id = 'prd_2'").get() as { notified_at: string }
    const t0Row = db.db.prepare("SELECT notified_at FROM product_webhooks WHERE product_id = 'prd_0'").get() as { notified_at: string }
    const t19Row = db.db.prepare("SELECT notified_at FROM product_webhooks WHERE product_id = 'prd_19'").get() as { notified_at: string }
    assert.equal(t2.notified_at, old)
    assert.equal(t0Row.notified_at, releaseTime)
    assert.equal(t19Row.notified_at, releaseTime)
  } finally {
    globalThis.fetch = origFetch
  }
})

test('runCron stays resilient under R2 batch delete errors and multipart abort network failures', async () => {
  const { env, db, bucket } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()

  for (let i = 0; i < 15; i++) {
    await bucket.put(`uploads/stale_${i}.dmg`, new Uint8Array([i]))
    await bucket.put(`uploads/orphan_${i}.dmg`, new Uint8Array([i]))
    db.db
      .prepare("INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES (?, 'prd_1', 'var_1', ?, 's.dmg', 1, 1024, ?, ?, 'uploading', ?, ?)")
      .run(`upl_${i}`, `rel_${i}`, `uploads/stale_${i}.dmg`, `mp_${i}`, stale, stale)
    db.db
      .prepare("INSERT INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) VALUES (?, 'https://acct.r2.cloudflarestorage.com', 'aota-releases', ?)")
      .run(`uploads/orphan_${i}.dmg`, stale)
  }

  // Simulate R2 batch delete throwing AND 2 single-key deletes failing (1 cleanup task + 1 expired upload).
  // Failed cleanup task must STAY in object_cleanup_tasks and failed expired upload must be ENQUEUED for retry.
  let injectFailures = true
  const origDelete = bucket.delete.bind(bucket)
  bucket.delete = async (keys: string | string[]) => {
    if (injectFailures && Array.isArray(keys)) throw new Error('simulated batch delete failure')
    if (injectFailures && (keys === 'uploads/orphan_5.dmg' || keys === 'uploads/stale_2.dmg')) {
      throw new Error('simulated single key failure')
    }
    return origDelete(keys)
  }

  const origFetch = globalThis.fetch
  globalThis.fetch = async (input) => {
    if (String(input).includes('uploadId=mp_3')) throw new Error('network timeout')
    return new Response(null, { status: 204 })
  }
  try {
    db.resetMetrics()
    const summary = await runCron(env, now)
    assert.equal(summary.expiredUploads, 15)
    assert.equal(summary.cleanedObjects, 14) // orphan_5 failed R2 delete -> NOT deleted from cleanup queue!
    assert.equal(db.rttCount, 3)
    // Only the 2 failed objects remain in R2, and BOTH are queued in object_cleanup_tasks
    assert.equal(bucket.objects.size, 2)
    assert.ok(bucket.objects.has('uploads/orphan_5.dmg'))
    assert.ok(bucket.objects.has('uploads/stale_2.dmg'))
    const queued = (db.db.prepare('SELECT object_key FROM object_cleanup_tasks ORDER BY object_key').all() as Array<{ object_key: string }>).map(
      (r) => r.object_key,
    )
    assert.deepEqual(queued, ['uploads/orphan_5.dmg', 'uploads/stale_2.dmg'])
    const failedCount = db.db.prepare("SELECT COUNT(*) AS cnt FROM upload_sessions WHERE status = 'failed'").get() as { cnt: number }
    assert.equal(failedCount.cnt, 15)

    // Once R2 recovers, the next cron tick drains both retained/enqueued keys cleanly
    injectFailures = false
    const retrySummary = await runCron(env, now + 60_000)
    assert.equal(retrySummary.cleanedObjects, 2)
    assert.equal(bucket.objects.size, 0)
    const remaining = db.db.prepare('SELECT COUNT(*) AS cnt FROM object_cleanup_tasks').get() as { cnt: number }
    assert.equal(remaining.cnt, 0)
  } finally {
    globalThis.fetch = origFetch
  }
})

test('hung webhook targets and hung R2 aborts time out cleanly without advancing failed cursors or emitting unhandledRejection', async () => {
  const { env, db, bucket } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const now = Date.parse('2026-12-24T12:00:00.000Z')
  const old = new Date(now - 60 * 60 * 1000).toISOString()
  const releaseTime = new Date(now - 5 * 60 * 1000).toISOString()
  const stale = new Date(now - 26 * 60 * 60 * 1000).toISOString()

  db.db.exec('BEGIN')
  for (let i = 0; i < 6; i++) {
    db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, 1, ?, ?, 'public', 0)")
      .run(`prd_h_${i}`, `hang-${i}`, `Hang ${i}`, old, old)
    db.db
      .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES (?, ?, 'macos', 1, 0, ?, ?)")
      .run(`var_h_${i}`, `prd_h_${i}`, old, old)
    db.db
      .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES (?, '', ?, '1.0', 1, 's3://h.dmg', 0, ?)")
      .run(`rel_h_${i}`, `var_h_${i}`, releaseTime)
    db.db
      .prepare("INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES (?, 'json', ?, 'sec', ?, ?)")
      .run(`prd_h_${i}`, `https://hooks.example.com/h/${i}`, old, old)
  }
  db.db
    .prepare("INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, status, created_at, updated_at) VALUES ('upl_hang', 'prd_h_0', 'var_h_0', 'rel_u', 'hang.dmg', 1, 1024, 'uploads/hang.dmg', 'mp-hang', 'uploading', ?, ?)")
    .run(stale, stale)
  db.db.exec('COMMIT')
  await bucket.put('uploads/hang.dmg', new Uint8Array([1]))

  const unhandled: unknown[] = []
  const onUnhandled = (reason: unknown) => {
    unhandled.push(reason)
  }
  process.on('unhandledRejection', onUnhandled)

  const origFetch = globalThis.fetch
  globalThis.fetch = (input, init) => {
    const u = String(input)
    // Webhook /h/0 and multipart abort mp-hang hang forever until AbortSignal fires
    if (u.endsWith('/h/0') || u.includes('uploadId=mp-hang')) {
      return new Promise<Response>((_resolve, reject) => {
        const sig = init?.signal
        if (sig?.aborted) {
          reject(new Error('aborted'))
          return
        }
        sig?.addEventListener('abort', () => reject(new Error('aborted')), { once: true })
      })
    }
    if (u.endsWith('/h/1')) {
      return Promise.resolve(new Response('server error', { status: 500 }))
    }
    return Promise.resolve(new Response('ok', { status: 200 }))
  }

  try {
    const t0 = performance.now()
    const summary = await runCron(env, now, { webhookTimeoutMs: 60, abortTimeoutMs: 50 })
    const elapsed = performance.now() - t0

    assert.equal(summary.webhooksDelivered, 4)
    assert.equal(summary.webhooksFailed, 2) // hung /h/0 + 500 /h/1
    assert.equal(summary.expiredUploads, 1)
    assert.ok(elapsed < 500, `hung targets should abort promptly, took ${elapsed.toFixed(1)}ms`)
    assert.equal(await bucket.head('uploads/hang.dmg'), null)

    // Hung (/h/0) and 500 (/h/1) cursors MUST remain at `old`; healthy (/h/2..5) MUST advance to `releaseTime`
    for (const id of ['prd_h_0', 'prd_h_1']) {
      const row = db.db.prepare('SELECT notified_at FROM product_webhooks WHERE product_id = ?').get(id) as { notified_at: string }
      assert.equal(row.notified_at, old, `${id} cursor must not advance on failure/timeout`)
    }
    for (const id of ['prd_h_2', 'prd_h_3', 'prd_h_4', 'prd_h_5']) {
      const row = db.db.prepare('SELECT notified_at FROM product_webhooks WHERE product_id = ?').get(id) as { notified_at: string }
      assert.equal(row.notified_at, releaseTime, `${id} cursor must advance on success`)
    }

    // Flush microtasks & confirm zero unhandled rejections
    await new Promise((r) => setTimeout(r, 10))
    assert.equal(unhandled.length, 0, `unexpected unhandledRejection: ${unhandled.join(', ')}`)
  } finally {
    globalThis.fetch = origFetch
    process.off('unhandledRejection', onUnhandled)
  }
})
