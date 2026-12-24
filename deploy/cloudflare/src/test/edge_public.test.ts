import assert from 'node:assert/strict'
import { test } from 'node:test'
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
