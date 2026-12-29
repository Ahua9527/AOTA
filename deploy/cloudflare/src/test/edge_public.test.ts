import assert from 'node:assert/strict'
import { test } from 'node:test'
import {
  GRANT_KEY_CACHE_TTL_MS,
  clearGrantKeyCache,
  getOrCreateGrantKey,
  renderAppcastChangelogHTML,
  wrapXMLCDATA,
} from '../edge_public.ts'
import worker from '../index.ts'
import { createMockEnv } from './mock_env.ts'

test('edge public routes serve healthz, SPA, icons, product JSON, latest, appcast, manifest, and R2 download with zero Cloud Run calls', async () => {
  const { env, db, bucket, ctx, waitAll } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const now = '2026-12-24T08:00:00.000Z'
  db.db.prepare(
    "INSERT INTO products (id, slug, name, description, icon_path, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_1', 'demo', 'Demo App', 'Desc', 's3://uploads/prd_1/icon.png', 1, ?, ?, 'public', 0)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO variants (id, product_id, platform, identifier, display_name, arch, installer_type, published, sort_order, created_at, updated_at) VALUES ('var_mac', 'prd_1', 'macos', 'com.demo.mac', 'Demo macOS', 'arm64', 'dmg', 1, 0, ?, ?)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO variants (id, product_id, platform, identifier, display_name, arch, installer_type, published, sort_order, created_at, updated_at) VALUES ('var_ios', 'prd_1', 'ios', 'com.demo.ios', 'Demo iOS', 'arm64', 'ipa', 1, 1, ?, ?)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, min_os, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, notarized, sparkle_ed_signature, download_count, channel, lan_only, created_at) VALUES ('rel_mac', '', 'var_mac', '1.2.3', 123, 'Fast', '14.0', 1024, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 's3://uploads/prd_1/var_mac/rel_mac/demo.dmg', 'demo.dmg', '.dmg', 'application/x-apple-diskimage', 1, 'sig123', 0, 'stable', 0, ?)",
  ).run(now)
  db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, min_os, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, notarized, sparkle_ed_signature, download_count, channel, lan_only, created_at) VALUES ('rel_ios', '', 'var_ios', '1.2.3', 123, 'iOS', '16.0', 2048, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 's3://uploads/prd_1/var_ios/rel_ios/demo.ipa', 'demo.ipa', '.ipa', 'application/octet-stream', 0, '', 0, 'stable', 0, ?)",
  ).run(now)
  await bucket.put('uploads/prd_1/icon.png', new Uint8Array([137, 80, 78, 71]), { httpMetadata: { contentType: 'image/png' } })

  // /healthz
  const hz = await worker.fetch(new Request('https://ota.example.com/healthz'), env, ctx)
  assert.equal(hz.status, 200)
  assert.equal(((await hz.json()) as { data: { edge: boolean } }).data.edge, true)

  // /products/:slug serves SPA asset
  const spa = await worker.fetch(new Request('https://ota.example.com/products/demo'), env, ctx)
  assert.equal(spa.status, 200)
  assert.match(await spa.text(), /SPA:\/_pages\/front\.html/)

  // /icon/products/:id + 304 ETag
  const icon = await worker.fetch(new Request('https://ota.example.com/icon/products/prd_1'), env, ctx)
  assert.equal(icon.status, 200)
  const etag = icon.headers.get('ETag') || ''
  assert.ok(etag)
  const icon304 = await worker.fetch(
    new Request('https://ota.example.com/icon/products/prd_1', { headers: { 'If-None-Match': etag } }),
    env,
    ctx,
  )
  assert.equal(icon304.status, 304)

  // /api/products/:slug (must be no-store so Safari auto-resign polling never sees stale profiles)
  const detail = await worker.fetch(new Request('https://ota.example.com/api/products/demo'), env, ctx)
  assert.equal(detail.status, 200)
  assert.equal(detail.headers.get('Cache-Control'), 'no-store')
  const detailJSON = (await detail.json()) as { data: { product: { name: string }; variants: unknown[] } }
  assert.equal(detailJSON.data.product.name, 'Demo App')
  assert.equal(detailJSON.data.variants.length, 2)

  // /api/products/:slug/latest
  const latest = await worker.fetch(
    new Request('https://ota.example.com/api/products/demo/latest?platform=macos&build=100'),
    env,
    ctx,
  )
  assert.equal(latest.status, 200)
  assert.equal(((await latest.json()) as { data: { update_available: boolean } }).data.update_available, true)

  // /sparkle/:slug/appcast.xml
  const feed = await worker.fetch(new Request('https://ota.example.com/sparkle/demo/appcast.xml'), env, ctx)
  assert.equal(feed.status, 200)
  const xml = await feed.text()
  assert.match(xml, /sparkle:edSignature="sig123"/)
  assert.match(xml, /sparkle:hardwareRequirements>arm64</)
  assert.match(xml, /<description>Desc<\/description>/)
  assert.match(xml, /<description><!\[CDATA\[<p>Fast<\/p>\]\]><\/description>/)

  // /ios/:releaseID/manifest.plist rejects non-iOS UA, serves iOS UA
  const badUA = await worker.fetch(new Request('https://ota.example.com/ios/rel_ios/manifest.plist'), env, ctx)
  assert.equal(badUA.status, 403)
  const okUA = await worker.fetch(
    new Request('https://ota.example.com/ios/rel_ios/manifest.plist', { headers: { 'User-Agent': 'iPhone appstored/1.0' } }),
    env,
    ctx,
  )
  assert.equal(okUA.status, 200)
  assert.match(await okUA.text(), /com\.demo\.ios/)

  // /d/:releaseID redirects to SigV4 presigned R2 URL & increments download_count via waitUntil
  const dl = await worker.fetch(new Request('https://ota.example.com/d/rel_mac'), env, ctx)
  assert.equal(dl.status, 302)
  assert.match(dl.headers.get('Location') || '', /X-Amz-Signature=/)
  await waitAll()

  const cnt = db.db.prepare('SELECT download_count FROM releases WHERE id = ?').get('rel_mac') as { download_count: number }
  assert.equal(cnt.download_count, 1)

  // POST /events
  const ev = await worker.fetch(
    new Request('https://ota.example.com/events', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ type: 'page_view', product_id: 'prd_1', status: 'ok' }),
    }),
    env,
    ctx,
  )
  assert.equal(ev.status, 201)

  // Never expose /internal/serverless/* publicly
  const internal = await worker.fetch(new Request('https://ota.example.com/internal/serverless/tick', { method: 'POST' }), env, ctx)
  assert.equal(internal.status, 404)
})

test('R2 fallback streaming supports valid Range 206 and rejects invalid Range 416 without incrementing download_count', async () => {
  const { env, db, bucket, ctx, waitAll } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  db.db.prepare(
    "INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_r', 'range-app', 'Range App', 1, ?, ?, 'public', 0)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES ('var_r', 'prd_r', 'macos', 1, 0, ?, ?)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_r', '', 'var_r', '1.0.0', 1, 10, 'abc', 's3://uploads/range.dmg', 'range.dmg', '.dmg', 'application/x-apple-diskimage', 0, 0, ?)",
  ).run(now)
  await bucket.put('uploads/range.dmg', new TextEncoder().encode('0123456789'))

  // Invalid Range returns 416 and does NOT count as a download
  const badRange = await worker.fetch(
    new Request('https://ota.example.com/d/rel_r', { headers: { Range: 'bytes=99999-' } }),
    env,
    ctx,
  )
  assert.equal(badRange.status, 416)
  assert.equal(badRange.headers.get('Content-Range'), 'bytes */10')
  await waitAll()
  let cnt = db.db.prepare('SELECT download_count FROM releases WHERE id = ?').get('rel_r') as { download_count: number }
  assert.equal(cnt.download_count, 0)

  // Inverted Range returns 416
  const inverted = await worker.fetch(
    new Request('https://ota.example.com/d/rel_r', { headers: { Range: 'bytes=5-2' } }),
    env,
    ctx,
  )
  assert.equal(inverted.status, 416)
  assert.equal(inverted.headers.get('Content-Range'), 'bytes */10')

  // Valid Range returns 206 with exact slice
  const okRange = await worker.fetch(
    new Request('https://ota.example.com/d/rel_r', { headers: { Range: 'bytes=0-3' } }),
    env,
    ctx,
  )
  assert.equal(okRange.status, 206)
  assert.equal(okRange.headers.get('Content-Range'), 'bytes 0-3/10')
  assert.equal(okRange.headers.get('Content-Length'), '4')
  assert.equal(await okRange.text(), '0123')
  await waitAll()
  cnt = db.db.prepare('SELECT download_count FROM releases WHERE id = ?').get('rel_r') as { download_count: number }
  assert.equal(cnt.download_count, 1)
})

test('GET /api/apps/:appID serves public legacy apps and blocks locked legacy apps', async () => {
  const { env, db, ctx } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  db.db.prepare(
    "INSERT INTO apps (id, platform, bundle_id, application_id, name, icon_path, published, created_at) VALUES ('app_pub', 'ios', 'com.demo.pub', '', 'Pub Legacy', 's3://icon.png', 1, ?)",
  ).run(now)
  db.db.prepare(
    "INSERT INTO products (id, slug, name, published, legacy_app_id, created_at, updated_at, access_mode, access_version) VALUES ('prd_pub', 'pub-legacy', 'Pub Legacy', 1, 'app_pub', ?, ?, 'public', 0)",
  ).run(now, now)
  db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, lan_only, created_at) VALUES ('rel_leg', 'app_pub', '', '2.0.0', 20, 500, 'def', 's3://leg.ipa', 'leg.ipa', '.ipa', 'application/octet-stream', 3, 0, ?)",
  ).run(now)

  const pubResp = await worker.fetch(new Request('https://ota.example.com/api/apps/app_pub'), env, ctx)
  assert.equal(pubResp.status, 200)
  assert.equal(pubResp.headers.get('Cache-Control'), 'no-store')
  const pubData = (await pubResp.json()) as { data: { app: { id: string }; releases: Array<{ id: string }> } }
  assert.equal(pubData.data.app.id, 'app_pub')
  assert.equal(pubData.data.releases[0].id, 'rel_leg')

  db.db.prepare(
    "INSERT INTO apps (id, platform, bundle_id, application_id, name, icon_path, published, created_at) VALUES ('app_lock', 'ios', 'com.demo.lock', '', 'Lock Legacy', '', 1, ?)",
  ).run(now)
  db.db.prepare(
    "INSERT INTO products (id, slug, name, published, legacy_app_id, created_at, updated_at, access_mode, access_version) VALUES ('prd_lock', 'lock-legacy', 'Lock Legacy', 1, 'app_lock', ?, ?, 'password', 1)",
  ).run(now, now)
  const lockResp = await worker.fetch(new Request('https://ota.example.com/api/apps/app_lock'), env, ctx)
  assert.equal(lockResp.status, 403)
  const lockBody = (await lockResp.json()) as { error: { code: string } }
  assert.equal(lockBody.error.code, 'ACCESS_REQUIRED')
})

test('EXPLAIN QUERY PLAN for /latest and /appcast.xml never uses idx_releases_lan_only', () => {
  const { db } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  db.db.exec('BEGIN')
  for (let p = 0; p < 20; p++) {
    db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, 1, ?, ?, 'public', 0)")
      .run(`prd_${p}`, `prod-${p}`, `Prod ${p}`, now, now)
    db.db
      .prepare("INSERT INTO variants (id, product_id, platform, arch, published, sort_order, created_at, updated_at) VALUES (?, ?, 'macos', 'arm64', 1, 0, ?, ?)")
      .run(`var_${p}`, `prd_${p}`, now, now)
    for (let r = 1; r <= 30; r++) {
      db.db
        .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, lan_only, created_at) VALUES (?, '', ?, '1.0', ?, 0, ?)")
        .run(`rel_${p}_${r}`, `var_${p}`, r, now)
    }
  }
  db.db.exec('COMMIT')

  const latestSQL = `WITH top_r AS (
    SELECT v.arch AS variant_arch,
           (SELECT r.id FROM releases r WHERE r.variant_id = v.id AND +r.lan_only = 0 ORDER BY r.build DESC, r.created_at DESC LIMIT 1) AS rel_id
    FROM variants v
    WHERE v.product_id = (SELECT id FROM products WHERE id = ? OR slug = ? LIMIT 1) AND v.published = 1 AND v.platform = ?
  )
  SELECT r.*, tr.variant_arch FROM top_r tr INNER JOIN releases r ON r.id = tr.rel_id ORDER BY r.build DESC, r.created_at DESC LIMIT 1`

  const appcastSQL = `SELECT r.*, v.arch AS _v_arch, v.installer_type AS _v_installer_type
  FROM variants v INNER JOIN releases r ON r.variant_id = v.id
  WHERE v.product_id = (SELECT id FROM products WHERE id = ? OR slug = ? LIMIT 1) AND v.platform = 'macos' AND v.published = 1 AND +r.lan_only = 0
  ORDER BY r.build DESC, r.created_at DESC, r.id DESC LIMIT ?`

  for (const afterAnalyze of [false, true]) {
    if (afterAnalyze) db.db.exec('ANALYZE')
    const latestPlan = (db.db.prepare(`EXPLAIN QUERY PLAN ${latestSQL}`).all('prod-5', 'prod-5', 'macos') as Array<{ detail: string }>)
      .map((x) => x.detail)
      .join('\n')
    assert.doesNotMatch(latestPlan, /idx_releases_lan_only/, `latest plan (analyze=${afterAnalyze})`)
    assert.match(latestPlan, /idx_releases_var_build_created/, `latest plan should use idx_releases_var_build_created`)

    const appcastPlan = (db.db.prepare(`EXPLAIN QUERY PLAN ${appcastSQL}`).all('prod-5', 'prod-5', 20) as Array<{ detail: string }>)
      .map((x) => x.detail)
      .join('\n')
    assert.doesNotMatch(appcastPlan, /idx_releases_lan_only/, `appcast plan (analyze=${afterAnalyze})`)
  }
})

test('GET /api/products/:slug with 150 releases stays under D1 100-param limit, computes device_count in SQL, and caches /appcast.xml via caches.default', async () => {
  const { env, db, ctx, waitAll } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  db.db
    .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_big', 'big-app', 'Big App', 1, ?, ?, 'public', 0)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, identifier, arch, installer_type, published, sort_order, created_at, updated_at) VALUES ('var_ios', 'prd_big', 'ios', 'com.big.ios', 'arm64', 'ipa', 1, 0, ?, ?)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, identifier, arch, installer_type, published, sort_order, created_at, updated_at) VALUES ('var_mac', 'prd_big', 'macos', 'com.big.mac', 'arm64', 'dmg', 1, 1, ?, ?)")
    .run(now, now)
  db.db.exec('BEGIN')
  for (let i = 1; i <= 150; i++) {
    db.db
      .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES (?, '', 'var_ios', ?, ?, 1024, 'a', 's3://x.ipa', 'x.ipa', '.ipa', 'application/octet-stream', 0, 'stable', 0, ?)")
      .run(`rel_ios_${i}`, `1.0.${i}`, i, now)
    // Mix valid JSON array, empty string, and malformed JSON to verify SQL json_valid guard
    const devJson = i === 150 ? '["UDID-1","UDID-2","UDID-3"]' : i === 149 ? '' : i === 148 ? '{bad' : '["UDID-1"]'
    db.db
      .prepare("INSERT INTO provisioning_profiles (id, release_id, uuid, name, bundle_id, platform, profile_type, provisions_all_devices, provisioned_devices, created_at) VALUES (?, ?, 'u', 'AdHoc', 'com.big.ios', 'ios', 'ad-hoc', 0, ?, ?)")
      .run(`pp_${i}`, `rel_ios_${i}`, devJson, now)
  }
  // Include a lan_only=1 macOS release with higher build that must be excluded by /latest and /appcast.xml
  db.db
    .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_mac_pub', '', 'var_mac', '2.0.0', 200, 1024, 'b', 's3://m.dmg', 'm.dmg', '.dmg', 'application/x-apple-diskimage', 0, 'beta', 0, ?)")
    .run(now)
  db.db
    .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_mac_lan', '', 'var_mac', '2.1.0', 210, 1024, 'c', 's3://m2.dmg', 'm2.dmg', '.dmg', 'application/x-apple-diskimage', 0, 'beta', 1, ?)")
    .run(now)
  db.db.exec('COMMIT')

  // GET /api/products/big-app must NOT exceed D1 100-param limit and uses 2 RTTs
  db.resetMetrics()
  const detResp = await worker.fetch(new Request('https://ota.example.com/api/products/big-app'), env, ctx)
  assert.equal(detResp.status, 200)
  assert.equal(db.rttCount, 2)
  assert.ok(db.maxBindParams <= 2)
  const det = (await detResp.json()) as {
    data: { variants: Array<{ id: string; releases: Array<{ id: string; provisioning_profile?: { device_count?: number } }> }> }
  }
  const iosVar = det.data.variants.find((v) => v.id === 'var_ios')!
  assert.equal(iosVar.releases.length, 150)
  assert.equal(iosVar.releases[0].provisioning_profile?.device_count, 3)
  assert.equal(iosVar.releases[1].provisioning_profile?.device_count, undefined)
  assert.equal(iosVar.releases[2].provisioning_profile?.device_count, undefined)

  // /latest with arch + channel excludes lan_only=1 and runs in 1 D1 RTT
  db.resetMetrics()
  const latResp = await worker.fetch(
    new Request('https://ota.example.com/api/products/big-app/latest?platform=macos&arch=arm64&channel=beta'),
    env,
    ctx,
  )
  assert.equal(latResp.status, 200)
  assert.equal(db.rttCount, 1)
  assert.equal(((await latResp.json()) as { data: { build: number } }).data.build, 200)

  // POST /events with only release_id backfills variant_id & product_id in 1 D1 RTT
  db.resetMetrics()
  const evResp = await worker.fetch(
    new Request('https://ota.example.com/events', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ type: 'install_start', release_id: 'rel_ios_150', status: 'ok' }),
    }),
    env,
    ctx,
  )
  assert.equal(evResp.status, 201)
  assert.equal(db.rttCount, 1)
  const evRow = db.db.prepare("SELECT product_id, variant_id, release_id FROM events WHERE release_id = 'rel_ios_150'").get() as {
    product_id: string
    variant_id: string
    release_id: string
  }
  assert.deepEqual({ ...evRow }, { product_id: 'prd_big', variant_id: 'var_ios', release_id: 'rel_ios_150' })

  // Mock Cloudflare caches.default for /sparkle/:slug/appcast.xml
  const cacheStore = new Map<string, Response>()
  const origCaches = (globalThis as Record<string, unknown>).caches
  ;(globalThis as Record<string, unknown>).caches = {
    default: {
      async match(req: Request) {
        const hit = cacheStore.get(req.url)
        return hit ? hit.clone() : undefined
      },
      async put(req: Request, resp: Response) {
        cacheStore.set(req.url, resp.clone())
      },
    },
  }
  try {
    db.resetMetrics()
    const miss = await worker.fetch(new Request('https://ota.example.com/sparkle/big-app/appcast.xml?channel=beta'), env, ctx)
    assert.equal(miss.status, 200)
    assert.equal(db.rttCount, 1)
    const etag = miss.headers.get('ETag') || ''
    assert.ok(etag)
    const xml = await miss.text()
    assert.match(xml, /2\.0\.0/)
    assert.doesNotMatch(xml, /2\.1\.0/)
    await waitAll()

    // Second request hits caches.default with 0 D1 RTTs
    db.resetMetrics()
    const hit = await worker.fetch(new Request('https://ota.example.com/sparkle/big-app/appcast.xml?channel=beta'), env, ctx)
    assert.equal(hit.status, 200)
    assert.equal(db.rttCount, 0)
    assert.equal(await hit.text(), xml)

    // Conditional If-None-Match hits cache and returns 304 with 0 D1 RTTs
    db.resetMetrics()
    const hit304 = await worker.fetch(
      new Request('https://ota.example.com/sparkle/big-app/appcast.xml?channel=beta', { headers: { 'If-None-Match': etag } }),
      env,
      ctx,
    )
    assert.equal(hit304.status, 304)
    assert.equal(db.rttCount, 0)
  } finally {
    if (origCaches === undefined) delete (globalThis as Record<string, unknown>).caches
    else (globalThis as Record<string, unknown>).caches = origCaches
  }
})

test('private iOS manifest.plist deduplicates server_keys lookup via isolate cache and GET /icon streams without arrayBuffer copy', async () => {
  const { env, db, bucket, ctx, waitAll } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }

  // Create password-protected product + iOS variant + release + icon
  const prodResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Locked iOS', slug: 'locked-ios', published: true }),
    }),
    env,
    ctx,
  )
  const prodID = ((await prodResp.json()) as { data: { product: { id: string } } }).data.product.id
  await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prodID}`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ access_mode: 'password', password: 'pw123' }),
    }),
    env,
    ctx,
  )
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, identifier, published, sort_order, created_at, updated_at) VALUES ('var_lock_ios', ?, 'ios', 'com.lock.ios', 1, 0, ?, ?)")
    .run(prodID, now, now)
  db.db
    .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_lock_ios', '', 'var_lock_ios', '1.0.0', 1, 1024, 'a', 's3://lock.ipa', 'lock.ipa', '.ipa', 'application/octet-stream', 0, 'stable', 0, ?)")
    .run(now)
  await bucket.put(`uploads/${prodID}/icon.png`, new Uint8Array([137, 80, 78, 71]), { httpMetadata: { contentType: 'image/png' } })
  db.db.prepare('UPDATE products SET icon_path = ? WHERE id = ?').run(`s3://uploads/${prodID}/icon.png`, prodID)

  // Unlock -> warms grant key cache
  const unlock = await worker.fetch(
    new Request('https://ota.example.com/api/products/locked-ios/unlock', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: 'pw123' }),
    }),
    env,
    ctx,
  )
  assert.equal(unlock.status, 200)
  const cookie = (unlock.headers.get('Set-Cookie') || '').split(';')[0]

  // manifest.plist on private product runs in 1 foreground D1 RTT (2 batched stmts) + 1 waitUntil event RTT (1 stmt),
  // with ZERO server_keys queries because access-grant key is isolate-cached.
  db.resetMetrics()
  const manifest = await worker.fetch(
    new Request('https://ota.example.com/ios/rel_lock_ios/manifest.plist', {
      headers: { 'User-Agent': 'iPhone appstored/1.0', Cookie: cookie },
    }),
    env,
    ctx,
  )
  assert.equal(manifest.status, 200)
  assert.match(await manifest.text(), /com\.lock\.ios/)
  await waitAll()
  assert.equal(db.rttCount, 2)
  assert.equal(db.statementCount, 3)

  // GET /icon must stream body directly without calling obj.arrayBuffer()
  const origGet = bucket.get.bind(bucket)
  let arrayBufferCalled = false
  bucket.get = async (key, opts) => {
    const obj = await origGet(key, opts)
    if (!obj) return null
    return {
      ...obj,
      async arrayBuffer() {
        arrayBufferCalled = true
        return obj.arrayBuffer()
      },
    }
  }
  const iconResp = await worker.fetch(new Request(`https://ota.example.com/icon/products/${prodID}`), env, ctx)
  assert.equal(iconResp.status, 200)
  const etag = iconResp.headers.get('ETag') || ''
  assert.ok(etag)
  assert.equal(arrayBufferCalled, false)
  assert.equal((await iconResp.arrayBuffer()).byteLength, 4)

  // Conditional 304 via onlyIf.etagDoesNotMatch
  const icon304 = await worker.fetch(
    new Request(`https://ota.example.com/icon/products/${prodID}`, { headers: { 'If-None-Match': etag } }),
    env,
    ctx,
  )
  assert.equal(icon304.status, 304)
  assert.equal(arrayBufferCalled, false)
})

test('access-grant WeakMap cache isolates distinct D1 instances and picks up key rotation/deletion after TTL or invalidation', async () => {
  const a = createMockEnv()
  const b = createMockEnv()
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }

  const setupLocked = async (m: ReturnType<typeof createMockEnv>) => {
    const now = '2026-12-24T08:00:00.000Z'
    m.db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_iso', 'iso-app', 'Iso App', 1, ?, ?, 'public', 0)")
      .run(now, now)
    await worker.fetch(
      new Request('https://ota.example.com/admin/api/products/prd_iso', {
        method: 'PUT',
        headers: auth,
        body: JSON.stringify({ access_mode: 'password', password: 'same-password' }),
      }),
      m.env,
      m.ctx,
    )
  }

  await setupLocked(a)
  await setupLocked(b)

  // Unlock on DB A -> generates key A; DB B must have an independent key B
  const unlockA = await worker.fetch(
    new Request('https://ota.example.com/api/products/iso-app/unlock', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: 'same-password' }),
    }),
    a.env,
    a.ctx,
  )
  assert.equal(unlockA.status, 200)
  const cookieA = (unlockA.headers.get('Set-Cookie') || '').split(';')[0]

  const keyA = await getOrCreateGrantKey(a.env)
  const keyB = await getOrCreateGrantKey(b.env)
  assert.notDeepEqual(Array.from(keyA), Array.from(keyB))

  // Cookie signed by DB A works on DB A, MUST be rejected on DB B (zero cross-DB leak)
  const okOnA = await worker.fetch(
    new Request('https://ota.example.com/api/products/iso-app', { headers: { Cookie: cookieA } }),
    a.env,
    a.ctx,
  )
  assert.equal(okOnA.status, 200)
  const deniedOnB = await worker.fetch(
    new Request('https://ota.example.com/api/products/iso-app', { headers: { Cookie: cookieA } }),
    b.env,
    b.ctx,
  )
  assert.equal(deniedOnB.status, 403)

  // Rotate server_keys['access-grant'] in DB A -> after TTL expiry, new key is loaded and old cookie rejected
  const rotatedKey = new Uint8Array(32).fill(42)
  a.db.db.prepare("UPDATE server_keys SET value = ? WHERE name = 'access-grant'").run(rotatedKey)
  const loadedAfterTTL = await getOrCreateGrantKey(a.env, Date.now() + GRANT_KEY_CACHE_TTL_MS + 1)
  assert.deepEqual(Array.from(loadedAfterTTL), Array.from(rotatedKey))

  clearGrantKeyCache(a.db)
  const deniedAfterRotate = await worker.fetch(
    new Request('https://ota.example.com/api/products/iso-app', { headers: { Cookie: cookieA } }),
    a.env,
    a.ctx,
  )
  assert.equal(deniedAfterRotate.status, 403)

  // Re-unlock with rotated key works
  const unlockRotated = await worker.fetch(
    new Request('https://ota.example.com/api/products/iso-app/unlock', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: 'same-password' }),
    }),
    a.env,
    a.ctx,
  )
  assert.equal(unlockRotated.status, 200)
  const cookieRotated = (unlockRotated.headers.get('Set-Cookie') || '').split(';')[0]
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/api/products/iso-app', { headers: { Cookie: cookieRotated } }), a.env, a.ctx)).status,
    200,
  )

  // Delete server_keys['access-grant'] -> after TTL/invalidation a fresh 32-byte key is generated and old cookies rejected
  a.db.db.prepare("DELETE FROM server_keys WHERE name = 'access-grant'").run()
  clearGrantKeyCache(a.db)
  const regenerated = await getOrCreateGrantKey(a.env)
  assert.equal(regenerated.length, 32)
  assert.notDeepEqual(Array.from(regenerated), Array.from(rotatedKey))
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/api/products/iso-app', { headers: { Cookie: cookieRotated } }), a.env, a.ctx)).status,
    403,
  )
})

test('renderAppcastChangelogHTML and wrapXMLCDATA match Go renderer across plain text, Markdown, XSS, and CDATA edge cases', () => {
  const cases: Array<{ name: string; input: string; want: string }> = [
    { name: 'empty', input: '', want: '' },
    { name: 'whitespace only', input: '  \r\n\t \n ', want: '' },
    { name: 'control chars only', input: '\x00\x07\x1b', want: '' },
    { name: 'single line', input: 'Bug fixes', want: '<p>Bug fixes</p>' },
    {
      name: 'multiline plain text preserves newlines',
      input: 'Line one\nLine two\r\nLine three\rLine four',
      want: '<p>Line one<br/>Line two<br/>Line three<br/>Line four</p>',
    },
    {
      name: 'blank-line separated paragraphs',
      input: 'First line 1\nFirst line 2\n\nSecond paragraph',
      want: '<p>First line 1<br/>First line 2</p>\n<p>Second paragraph</p>',
    },
    {
      name: 'markdown headings lists and inline',
      input:
        '# Release 1.2.3\n\n## Highlights\n- **Fast startup**: reduced launch time\n* Added `appcast.xml` formatting\n• 中文更新日志\n\n### Steps\n1. Download\n2. Restart\n\nNotes:\nSee #86 and **check `appcast.xml`**',
      want: [
        '<h3>Release 1.2.3</h3>',
        '<h3>Highlights</h3>',
        '<ul><li><strong>Fast startup</strong>: reduced launch time</li><li>Added <code>appcast.xml</code> formatting</li><li>中文更新日志</li></ul>',
        '<h4>Steps</h4>',
        '<ol><li>Download</li><li>Restart</li></ol>',
        '<p>Notes:<br/>See #86 and <strong>check <code>appcast.xml</code></strong></p>',
      ].join('\n'),
    },
    {
      name: 'inline edge cases',
      input: 'Use `**not bold**` and **bold `a**b` ok** with **** and `` and **unclosed `code`',
      want: '<p>Use <code>**not bold**</code> and <strong>bold <code>a**b</code> ok</strong> with **** and `` and **unclosed <code>code</code></p>',
    },
    {
      name: 'non-list and non-heading lines stay paragraphs',
      input: '#86 issue fix\n1.2.3 released\n-10% memory\n**Important**',
      want: '<p>#86 issue fix<br/>1.2.3 released<br/>-10% memory<br/><strong>Important</strong></p>',
    },
    {
      name: 'paragraph directly before lists',
      input: "What's new:\n- Alpha\n- Beta\n1. First\n2. Second\nDone",
      want: [
        '<p>What&#39;s new:</p>',
        '<ul><li>Alpha</li><li>Beta</li></ul>',
        '<ol><li>First</li><li>Second</li></ol>',
        '<p>Done</p>',
      ].join('\n'),
    },
    {
      name: 'xss and html escaping',
      input: '<script>alert("xss")</script>\n- <img src=x onerror=alert(\'1\')>\n**<b>bold</b>** & `<svg onload=alert(1)>`',
      want: [
        '<p>&lt;script&gt;alert(&quot;xss&quot;)&lt;/script&gt;</p>',
        '<ul><li>&lt;img src=x onerror=alert(&#39;1&#39;)&gt;</li></ul>',
        '<p><strong>&lt;b&gt;bold&lt;/b&gt;</strong> &amp; <code>&lt;svg onload=alert(1)&gt;</code></p>',
      ].join('\n'),
    },
    {
      name: 'cdata breakout and control chars',
      input: 'Fix ]]> sequence\x00 and ]]><script>x</script>',
      want: '<p>Fix ]]&gt; sequence and ]]&gt;&lt;script&gt;x&lt;/script&gt;</p>',
    },
  ]

  for (const tc of cases) {
    assert.equal(renderAppcastChangelogHTML(tc.input), tc.want, tc.name)
  }

  assert.equal(wrapXMLCDATA('before]]>middle]]>after'), '<![CDATA[before]]]]><![CDATA[>middle]]]]><![CDATA[>after]]>')
  assert.equal(wrapXMLCDATA('clean\x00text\x1b'), '<![CDATA[cleantext]]>')
})

test('/sparkle/:slug/appcast.xml emits CDATA HTML for changelogs, omits empty/whitespace descriptions, and keeps stored changelog untouched', async () => {
  const { env, db, ctx } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  const mdChangelog = "## What's New\n- **Faster** `sync`\n- Safe ]]> & <script>alert(1)</script>\n\nLine 1\nLine 2"

  db.db
    .prepare(
      "INSERT INTO products (id, slug, name, description, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_notes', 'notes-app', 'Notes App', 'Plain <product> & description', 1, ?, ?, 'public', 0)",
    )
    .run(now, now)
  db.db
    .prepare(
      "INSERT INTO variants (id, product_id, platform, identifier, arch, installer_type, published, sort_order, created_at, updated_at) VALUES ('var_notes_mac', 'prd_notes', 'macos', 'com.notes.mac', 'arm64', 'dmg', 1, 0, ?, ?)",
    )
    .run(now, now)
  db.db
    .prepare(
      "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_md', '', 'var_notes_mac', '2.0.0', 200, ?, 1024, 'a', 's3://m1.dmg', 'm1.dmg', '.dmg', 'application/x-apple-diskimage', 0, 'stable', 0, ?)",
    )
    .run(mdChangelog, now)
  db.db
    .prepare(
      "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_ws', '', 'var_notes_mac', '1.9.0', 190, '   \n\t\r\n  ', 1024, 'b', 's3://m2.dmg', 'm2.dmg', '.dmg', 'application/x-apple-diskimage', 0, 'stable', 0, ?)",
    )
    .run(now)
  db.db
    .prepare(
      "INSERT INTO releases (id, app_id, variant_id, version, build, changelog, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, lan_only, created_at) VALUES ('rel_empty', '', 'var_notes_mac', '1.8.0', 180, '', 1024, 'c', 's3://m3.dmg', 'm3.dmg', '.dmg', 'application/x-apple-diskimage', 0, 'stable', 0, ?)",
    )
    .run(now)

  const resp = await worker.fetch(new Request('https://ota.example.com/sparkle/notes-app/appcast.xml'), env, ctx)
  assert.equal(resp.status, 200)
  const etag = resp.headers.get('ETag') || ''
  assert.ok(etag)
  const xml = await resp.text()

  // Channel description stays plain XML-escaped text.
  assert.ok(xml.includes('<description>Plain &lt;product&gt; &amp; description</description>'))

  // Item 2.0.0 emits exact CDATA HTML matching Go server.
  const wantHTML =
    '<h3>What&#39;s New</h3>\n<ul><li><strong>Faster</strong> <code>sync</code></li><li>Safe ]]&gt; &amp; &lt;script&gt;alert(1)&lt;/script&gt;</li></ul>\n<p>Line 1<br/>Line 2</p>'
  assert.ok(xml.includes(`<description><![CDATA[${wantHTML}]]></description>`), xml)
  assert.ok(!xml.includes('<script>'), 'raw script tag must not appear in XML')

  // Only channel + 2.0.0 item should have <description>; whitespace & empty releases omit it.
  const descMatches = xml.match(/<description>/g) || []
  assert.equal(descMatches.length, 2)

  // Conditional 304 ETag check still works.
  const resp304 = await worker.fetch(
    new Request('https://ota.example.com/sparkle/notes-app/appcast.xml', { headers: { 'If-None-Match': etag } }),
    env,
    ctx,
  )
  assert.equal(resp304.status, 304)

  // Stored changelog remains plain text/Markdown for web install page.
  const row = db.db.prepare('SELECT changelog FROM releases WHERE id = ?').get('rel_md') as { changelog: string }
  assert.equal(row.changelog, mdChangelog)
})
