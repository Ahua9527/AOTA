import assert from 'node:assert/strict'
import { test } from 'node:test'
import { runCron } from '../cron.ts'
import worker from '../index.ts'
import { createMockEnv } from './mock_env.ts'

test('standalone Cloudflare mode handles CRUD, R2 icon, password gate, personal tokens, and returns 501 for native binary routes', async () => {
  const { env, ctx } = createMockEnv()
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }

  // Unauthenticated rejected
  const unauth = await worker.fetch(new Request('https://ota.example.com/admin/api/products'), env, ctx)
  assert.equal(unauth.status, 401)

  // Create product
  const prodResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Solo App', slug: 'solo-app', published: true }),
    }),
    env,
    ctx,
  )
  assert.equal(prodResp.status, 201)
  const prod = ((await prodResp.json()) as { data: { product: { id: string } } }).data.product

  // Upload icon to R2
  const iconResp = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}/icon`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ icon_base64: 'iVBORw0KGgo=' }),
    }),
    env,
    ctx,
  )
  assert.equal(iconResp.status, 200)
  const iconGet = await worker.fetch(new Request(`https://ota.example.com/icon/products/${prod.id}`), env, ctx)
  assert.equal(iconGet.status, 200)

  // Protect product with password & unlock
  await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ access_mode: 'password', password: 'open-sesame' }),
    }),
    env,
    ctx,
  )
  const locked = await worker.fetch(new Request('https://ota.example.com/api/products/solo-app'), env, ctx)
  assert.equal(locked.status, 403)
  const unlocked = await worker.fetch(
    new Request('https://ota.example.com/api/products/solo-app/unlock', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: 'open-sesame' }),
    }),
    env,
    ctx,
  )
  assert.equal(unlocked.status, 200)
  const cookie = (unlocked.headers.get('Set-Cookie') || '').split(';')[0]
  const allowed = await worker.fetch(
    new Request('https://ota.example.com/api/products/solo-app', { headers: { Cookie: cookie } }),
    env,
    ctx,
  )
  assert.equal(allowed.status, 200)

  // Native binary endpoints explicitly report COMPUTE_BACKEND_REQUIRED
  for (const p of ['/upload', '/smart-upload', '/admin/api/parse-app', '/mcp', '/admin/api/releases/rel_1/resign']) {
    const r = await worker.fetch(new Request(`https://ota.example.com${p}`, { method: 'POST', headers: auth }), env, ctx)
    assert.equal(r.status, 501, p)
    const body = (await r.json()) as { error: { code: string } }
    assert.equal(body.error.code, 'COMPUTE_BACKEND_REQUIRED')
  }
})

test('standalone Cloudflare mode supports Admin Web CRUD, multipart icon, direct R2 upload lifecycle, token rotation, RBAC, and CSV export', async () => {
  const { env, db, bucket, ctx } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }

  // Create product & variant
  const prodResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Console App', slug: 'console-app', published: true }),
    }),
    env,
    ctx,
  )
  assert.equal(prodResp.status, 201)
  const prod = ((await prodResp.json()) as { data: { product: { id: string } } }).data.product

  // Multipart FormData icon upload (matches web/admin)
  const form = new FormData()
  form.append('icon', new Blob([new Uint8Array([137, 80, 78, 71])], { type: 'image/png' }), 'icon.png')
  const iconFormResp = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}/icon`, {
      method: 'PUT',
      headers: { 'X-Auth-Token': 'admin-token-secret' },
      body: form,
    }),
    env,
    ctx,
  )
  assert.equal(iconFormResp.status, 200)
  assert.equal(((await iconFormResp.json()) as { data: { icon_custom: boolean } }).data.icon_custom, true)

  // Create variant, list, update, stats
  const varResp = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}/variants`, {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ platform: 'macos', arch: 'arm64', identifier: 'com.demo.console', installer_type: 'dmg' }),
    }),
    env,
    ctx,
  )
  assert.equal(varResp.status, 201)
  const variant = ((await varResp.json()) as { data: { variant: { id: string } } }).data.variant

  const listVars = await worker.fetch(new Request('https://ota.example.com/admin/api/variants', { headers: auth }), env, ctx)
  assert.equal(listVars.status, 200)
  assert.equal(((await listVars.json()) as { data: { items: unknown[] } }).data.items.length, 1)

  const updVar = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/variants/${variant.id}`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ min_os: '14.0', display_name: 'Console macOS' }),
    }),
    env,
    ctx,
  )
  assert.equal(updVar.status, 200)
  assert.equal(((await updVar.json()) as { data: { variant: { min_os: string } } }).data.variant.min_os, '14.0')

  // Direct R2 multipart upload lifecycle (start -> complete -> idempotent complete -> GET with result -> replay)
  const origFetch = globalThis.fetch
  let r2CompleteCalls = 0
  let savedObjectKey = ''
  globalThis.fetch = async (input, init) => {
    const u = String(input)
    if (u.includes('uploads=')) {
      savedObjectKey = new URL(u).pathname.replace(/^\/aota-releases\//, '')
      return new Response('<InitiateMultipartUploadResult><UploadId>mp-123</UploadId></InitiateMultipartUploadResult>', { status: 200 })
    }
    if (u.includes('uploadId=mp-123') && init?.method === 'POST') {
      r2CompleteCalls++
      await bucket.put(savedObjectKey, new Uint8Array(1024))
      return new Response('<CompleteMultipartUploadResult/>', { status: 200 })
    }
    return origFetch(input, init)
  }
  try {
    const startResp = await worker.fetch(
      new Request('https://ota.example.com/admin/api/uploads', {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({
          variant_id: variant.id,
          file_name: 'console.dmg',
          size: 1024,
          version: '1.0.0',
          build: 10,
          channel: '=SUM(A1)',
          request_key: 'rk-001',
          source_sha256: 'abc123',
        }),
      }),
      env,
      ctx,
    )
    assert.equal(startResp.status, 201)
    const startData = ((await startResp.json()) as { data: { upload: { id: string; parts: Array<{ number: number }> } } }).data.upload
    assert.equal(startData.parts.length, 1)

    const completeResp = await worker.fetch(
      new Request(`https://ota.example.com/admin/api/uploads/${startData.id}/complete`, {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ parts: [{ number: 1, etag: '"etag-1"' }] }),
      }),
      env,
      ctx,
    )
    assert.equal(completeResp.status, 202)
    const completeJSON = (await completeResp.json()) as {
      data: { status: string; result: { release: { id: string }; urls: Record<string, unknown> } }
    }
    assert.equal(completeJSON.data.status, 'done')
    const relID = completeJSON.data.result.release.id
    assert.deepEqual(completeJSON.data.result.urls, {
      page: 'https://ota.example.com/products/console-app',
      release_page: `https://ota.example.com/products/console-app?r=${relID}`,
    })

    // Repeat complete must be idempotent without calling R2 complete again
    const repeatResp = await worker.fetch(
      new Request(`https://ota.example.com/admin/api/uploads/${startData.id}/complete`, {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ parts: [{ number: 1, etag: '"etag-1"' }] }),
      }),
      env,
      ctx,
    )
    assert.equal(repeatResp.status, 202)
    assert.equal(r2CompleteCalls, 1)

    // GET /admin/api/uploads/:id must include result
    const pollResp = await worker.fetch(new Request(`https://ota.example.com/admin/api/uploads/${startData.id}`, { headers: auth }), env, ctx)
    assert.equal(pollResp.status, 200)
    assert.equal(((await pollResp.json()) as { data: { result: { release: { id: string } } } }).data.result.release.id, relID)

    // Replay with same request_key returns 200 replayed: true
    const replayResp = await worker.fetch(
      new Request('https://ota.example.com/admin/api/uploads', {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({
          variant_id: variant.id,
          file_name: 'console.dmg',
          size: 1024,
          request_key: 'rk-001',
          source_sha256: 'abc123',
        }),
      }),
      env,
      ctx,
    )
    assert.equal(replayResp.status, 200)
    const replayJSON = (await replayResp.json()) as { data: { replayed: boolean; result: { release: { id: string } } } }
    assert.equal(replayJSON.data.replayed, true)
    assert.equal(replayJSON.data.result.release.id, relID)

    // Enriched GET /admin/api/products includes variant_count, platforms, downloads, latest_version, latest_build
    const prodList = await worker.fetch(new Request('https://ota.example.com/admin/api/products?q=Console', { headers: auth }), env, ctx)
    assert.equal(prodList.status, 200)
    const listed = ((await prodList.json()) as {
      data: { items: Array<{ variant_count: number; platforms: string[]; latest_version: string; latest_build: number }> }
    }).data.items[0]
    assert.equal(listed.variant_count, 1)
    assert.deepEqual(listed.platforms, ['macos'])
    assert.equal(listed.latest_version, '1.0.0')
    assert.equal(listed.latest_build, 10)

    // CSV export neutralizes formula injection
    const csvResp = await worker.fetch(new Request('https://ota.example.com/admin/exports/releases.csv', { headers: auth }), env, ctx)
    assert.equal(csvResp.status, 200)
    assert.match(await csvResp.text(), /'=SUM\(A1\)/)

    // Variant stats & Release PUT
    const statsResp = await worker.fetch(new Request(`https://ota.example.com/admin/api/variants/${variant.id}/stats`, { headers: auth }), env, ctx)
    assert.equal(statsResp.status, 200)
    const relPut = await worker.fetch(
      new Request(`https://ota.example.com/admin/api/releases/${relID}`, {
        method: 'PUT',
        headers: auth,
        body: JSON.stringify({ changelog: 'Updated notes', channel: 'beta' }),
      }),
      env,
      ctx,
    )
    assert.equal(relPut.status, 200)
    const relPutText = await relPut.text()
    assert.equal(relPutText.includes('/d/'), false)
    const relPutJSON = JSON.parse(relPutText) as {
      data: { page_url: string; release_url: string; release: { channel: string; release_url: string } }
    }
    assert.equal(relPutJSON.data.release.channel, 'beta')
    assert.equal(relPutJSON.data.page_url, 'https://ota.example.com/products/console-app')
    assert.equal(relPutJSON.data.release_url, `https://ota.example.com/products/console-app?r=${relID}`)
    assert.equal(relPutJSON.data.release.release_url, `https://ota.example.com/products/console-app?r=${relID}`)
  } finally {
    globalThis.fetch = origFetch
  }

  // Enabled signing policy causes POST /admin/api/uploads to return 501 COMPUTE_BACKEND_REQUIRED
  db.db.prepare(
    "INSERT INTO signing_policies (variant_id, identifier, key_alias, disabled, updated_at) VALUES (?, 'com.demo.console', '', 0, '2026-12-24T00:00:00.000Z')",
  ).run(variant.id)
  const signedResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/uploads', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ variant_id: variant.id, file_name: 'console.dmg', size: 1024 }),
    }),
    env,
    ctx,
  )
  assert.equal(signedResp.status, 501)
  assert.equal(((await signedResp.json()) as { error: { code: string } }).error.code, 'COMPUTE_BACKEND_REQUIRED')

  // Share link create & delete
  const shareCreate = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}/share-links`, {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ days: 7, label: 'QA' }),
    }),
    env,
    ctx,
  )
  assert.equal(shareCreate.status, 201)
  const shareID = ((await shareCreate.json()) as { data: { link: { id: string } } }).data.link.id
  const shareDel = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/products/${prod.id}/share-links/${shareID}`, { method: 'DELETE', headers: auth }),
    env,
    ctx,
  )
  assert.equal(shareDel.status, 200)

  // Device rename
  db.db.prepare(
    "INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at, last_ip, apple_registered) VALUES ('dev_1', '00008110-001', 'Old Name', 'iPhone16,1', '18.0', '2026-12-24T00:00:00.000Z', '2026-12-24T00:00:00.000Z', '1.1.1.1', 0)",
  ).run()
  const renameResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/ios_devices/dev_1', {
      method: 'PATCH',
      headers: auth,
      body: JSON.stringify({ device_name: 'New iPhone' }),
    }),
    env,
    ctx,
  )
  assert.equal(renameResp.status, 200)
  assert.equal(((await renameResp.json()) as { data: { device_name: string } }).data.device_name, 'New iPhone')

  // Settings PUT
  const setPut = await worker.fetch(
    new Request('https://ota.example.com/admin/api/settings', {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ primary_domain: 'https://ota.example.com', organization: 'Updated Org', backup_interval_hours: 12 }),
    }),
    env,
    ctx,
  )
  assert.equal(setPut.status, 200)
  assert.equal(((await setPut.json()) as { data: { organization: string } }).data.organization, 'Updated Org')

  // Admin webhook CRUD
  const whPut = await worker.fetch(
    new Request('https://ota.example.com/admin/api/admin-webhook', {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ kind: 'json', url: 'https://hooks.example.com/admin', secret: 'sec1' }),
    }),
    env,
    ctx,
  )
  assert.equal(whPut.status, 200)
  const whGet = await worker.fetch(new Request('https://ota.example.com/admin/api/admin-webhook', { headers: auth }), env, ctx)
  assert.equal(((await whGet.json()) as { data: { configured: boolean; secret_set: boolean } }).data.secret_set, true)
  const whDel = await worker.fetch(new Request('https://ota.example.com/admin/api/admin-webhook', { method: 'DELETE', headers: auth }), env, ctx)
  assert.equal(((await whDel.json()) as { data: { configured: boolean } }).data.configured, false)

  // Token create / update / rotate / personal RBAC 403 on admin routes / delete
  const tokCreate = await worker.fetch(
    new Request('https://ota.example.com/admin/api/tokens', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'CI Bot', product_ids: [prod.id] }),
    }),
    env,
    ctx,
  )
  assert.equal(tokCreate.status, 201)
  const tok = ((await tokCreate.json()) as { data: { token: { id: string; token: string } } }).data.token
  const tokPut = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/tokens/${tok.id}`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ name: 'CI Bot 2', product_ids: [prod.id] }),
    }),
    env,
    ctx,
  )
  assert.equal(tokPut.status, 200)
  const tokRot = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/tokens/${tok.id}/rotate`, { method: 'POST', headers: auth }),
    env,
    ctx,
  )
  assert.equal(tokRot.status, 200)
  const newSecret = ((await tokRot.json()) as { data: { token: { token: string } } }).data.token.token
  assert.notEqual(newSecret, tok.token)

  // Personal token blocked from admin-only endpoints
  for (const adminPath of ['/admin/api/settings', '/admin/api/admin-webhook', '/admin/api/ios_variants', '/admin/api/apple/status', '/admin/exports/releases.csv']) {
    const denied = await worker.fetch(
      new Request(`https://ota.example.com${adminPath}`, { headers: { 'X-Auth-Token': newSecret } }),
      env,
      ctx,
    )
    assert.equal(denied.status, 403, adminPath)
  }

  const tokDel = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/tokens/${tok.id}`, { method: 'DELETE', headers: auth }),
    env,
    ctx,
  )
  assert.equal(tokDel.status, 200)

  // Read-only status endpoints for Settings/Variant drawers
  assert.equal((await worker.fetch(new Request('https://ota.example.com/admin/api/apple/status', { headers: auth }), env, ctx)).status, 200)
  assert.equal((await worker.fetch(new Request('https://ota.example.com/admin/api/signing/secrets', { headers: auth }), env, ctx)).status, 200)
  assert.equal((await worker.fetch(new Request(`https://ota.example.com/admin/api/variants/${variant.id}/signing`, { headers: auth }), env, ctx)).status, 200)

  // Delete variant cascade
  const varDel = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/variants/${variant.id}`, { method: 'DELETE', headers: auth }),
    env,
    ctx,
  )
  assert.equal(varDel.status, 200)
})

test('UDID callback re-binding an existing iOS device succeeds on strict SQLite and /udid/status runs in 1 D1 RTT', async () => {
  const { env, db, ctx } = createMockEnv()
  const now = '2026-12-24T08:00:00.000Z'
  db.db
    .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES ('prd_u', 'udid-app', 'UDID App', 1, ?, ?, 'public', 0)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, identifier, published, sort_order, created_at, updated_at) VALUES ('var_u', 'prd_u', 'ios', 'com.demo.udid', 1, 0, ?, ?)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES ('rel_u', '', 'var_u', '1.0', 1, 's3://u.ipa', 0, ?)")
    .run(now)
  db.db
    .prepare("INSERT INTO provisioning_profiles (id, release_id, uuid, name, bundle_id, platform, profile_type, provisions_all_devices, provisioned_devices, created_at) VALUES ('pp_u', 'rel_u', 'u', 'AdHoc', 'com.demo.udid', 'ios', 'ad-hoc', 0, '[\"00008110-REBIND-TEST\"]', ?)")
    .run(now)

  const bindOnce = async (product: string, version: string) => {
    const profResp = await worker.fetch(
      new Request('https://ota.example.com/udid/profile.mobileconfig?variant=var_u&name=MyPhone&release=rel_u'),
      env,
      ctx,
    )
    assert.equal(profResp.status, 200)
    const mc = await profResp.text()
    const nonce = mc.match(/nonce=([a-f0-9]+)/)?.[1]
    assert.ok(nonce)
    const pendingCookie = (profResp.headers.get('Set-Cookie') || '').split(';')[0]
    const plist = `<plist><dict><key>UDID</key><string>00008110-REBIND-TEST</string><key>CHALLENGE</key><string>${nonce}</string>${product ? `<key>PRODUCT</key><string>${product}</string>` : ''}${version ? `<key>VERSION</key><string>${version}</string>` : ''}</dict></plist>`
    const cbResp = await worker.fetch(
      new Request(`https://ota.example.com/udid/callback?nonce=${nonce}`, { method: 'POST', body: plist }),
      env,
      ctx,
    )
    assert.equal(cbResp.status, 301)
    return { cbResp, pendingCookie }
  }

  // First bind creates the device
  await bindOnce('iPhone16,1', '18.0')
  let dev = db.db.prepare("SELECT model, os_version FROM ios_devices WHERE ud_id = '00008110-REBIND-TEST'").get() as {
    model: string
    os_version: string
  }
  assert.deepEqual({ ...dev }, { model: 'iPhone16,1', os_version: '18.0' })

  // Second bind (re-bind with new model/OS) must NOT throw `no such column: ""`
  await bindOnce('iPhone17,1', '18.2')
  dev = db.db.prepare("SELECT model, os_version FROM ios_devices WHERE ud_id = '00008110-REBIND-TEST'").get() as {
    model: string
    os_version: string
  }
  assert.deepEqual({ ...dev }, { model: 'iPhone17,1', os_version: '18.2' })

  // Third bind (re-bind with empty model/OS) preserves existing model & OS via COALESCE(NULLIF(?, ''), ...)
  const { pendingCookie } = await bindOnce('', '')
  dev = db.db.prepare("SELECT model, os_version FROM ios_devices WHERE ud_id = '00008110-REBIND-TEST'").get() as {
    model: string
    os_version: string
  }
  assert.deepEqual({ ...dev }, { model: 'iPhone17,1', os_version: '18.2' })

  // GET /udid/status checks eligibility in 1 D1 RTT
  db.resetMetrics()
  const statusResp = await worker.fetch(
    new Request('https://ota.example.com/udid/status?release=rel_u', { headers: { Cookie: pendingCookie } }),
    env,
    ctx,
  )
  assert.equal(statusResp.status, 200)
  assert.equal(db.rttCount, 1)
  assert.deepEqual(((await statusResp.json()) as { data: unknown }).data, { bound: true, eligibility: 'eligible' })
})

test('scale & strict D1 100-param enforcement: 120 products list, 120-product token CRUD, 150-release cascade delete & retention prune', async () => {
  const { env, db, bucket, ctx } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }
  const baseMs = Date.parse('2026-12-01T00:00:00.000Z')

  db.db.exec('BEGIN')
  const insProd = db.db.prepare(
    "INSERT INTO products (id, slug, name, icon_path, published, created_at, updated_at, retain_releases, access_mode, access_version) VALUES (?, ?, ?, ?, 1, ?, ?, ?, 'public', 0)",
  )
  const insVar = db.db.prepare(
    'INSERT INTO variants (id, product_id, platform, arch, published, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?, ?)',
  )
  const insRel = db.db.prepare(
    "INSERT INTO releases (id, app_id, variant_id, version, build, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, download_count, channel, device_family, lan_only, created_at) VALUES (?, '', ?, ?, ?, 1024, 'a', ?, 'app.ipa', '.ipa', 'application/octet-stream', ?, 'stable', ?, 0, ?)",
  )
  const insProf = db.db.prepare(
    "INSERT INTO provisioning_profiles (id, release_id, uuid, name, bundle_id, platform, profile_type, provisions_all_devices, created_at) VALUES (?, ?, 'u', 'AdHoc', 'com.demo', 'ios', 'ad-hoc', 1, ?)",
  )

  for (let p = 0; p < 120; p++) {
    const ts = new Date(baseMs + p * 1000).toISOString()
    insProd.run(`prd_${p}`, `prod-${p}`, `Prod ${p}`, `s3://uploads/prd_${p}/icon.png`, ts, ts, p === 1 ? 2 : 0)
    insVar.run(`var_${p}_ios`, `prd_${p}`, 'ios', 'arm64', 0, ts, ts)
    insVar.run(`var_${p}_mac`, `prd_${p}`, 'macos', 'arm64', 1, ts, ts)
    const count = p === 0 || p === 1 ? 120 : 2
    for (let r = 1; r <= count; r++) {
      const rts = new Date(baseMs + r * 60_000).toISOString()
      const key = `uploads/prd_${p}/var_${p}_ios/rel_${p}_${r}/app.ipa`
      insRel.run(`rel_${p}_${r}`, `var_${p}_ios`, `1.0.${r}`, r, `s3://${key}`, r, 'iphone', rts)
      if (p === 0 || p === 1) {
        insProf.run(`pp_${p}_${r}`, `rel_${p}_${r}`, rts)
        bucket.objects.set(key, { data: new Uint8Array([1]), etag: '"e"' })
      }
    }
    if (p === 0) {
      bucket.objects.set('uploads/prd_0/icon.png', { data: new Uint8Array([2]), etag: '"i"' })
    }
  }
  db.db.exec('COMMIT')

  // 1. GET /admin/api/products with 120 products (strict <= 100 params!)
  db.resetMetrics()
  const listResp = await worker.fetch(new Request('https://ota.example.com/admin/api/products?limit=200', { headers: auth }), env, ctx)
  assert.equal(listResp.status, 200)
  assert.equal(db.rttCount, 2)
  assert.ok(db.maxBindParams <= 80, `maxBindParams=${db.maxBindParams}`)
  const listData = (await listResp.json()) as {
    data: { total: number; items: Array<{ id: string; variant_count: number; platforms: string[]; downloads: number; latest_build: number; ios_device_family: string }> }
  }
  assert.equal(listData.data.total, 120)
  const p0 = listData.data.items.find((x) => x.id === 'prd_0')!
  assert.equal(p0.variant_count, 2)
  assert.deepEqual(p0.platforms, ['ios', 'macos'])
  assert.equal(p0.downloads, (120 * 121) / 2)
  assert.equal(p0.latest_build, 120)
  assert.equal(p0.ios_device_family, 'iphone')

  // 2. POST /admin/api/tokens & PUT with 120 products (mix of IDs & slugs + duplicate) in <= 3 D1 RTTs
  const mixed120 = Array.from({ length: 120 }, (_, i) => (i % 2 === 0 ? `prd_${i}` : `prod-${i}`))
  mixed120.push('prd_0') // duplicate
  db.resetMetrics()
  const tokResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/tokens', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Bulk Token', product_ids: mixed120 }),
    }),
    env,
    ctx,
  )
  assert.equal(tokResp.status, 201)
  assert.equal(db.rttCount, 2)
  assert.ok(db.maxBindParams <= 80)
  const tokData = ((await tokResp.json()) as { data: { token: { id: string; token: string; product_ids: string[] } } }).data.token
  assert.equal(tokData.product_ids.length, 120)

  // Personal token authenticate() uses 1 D1 RTT & member GET /admin/api/products stays <= 80 params
  db.resetMetrics()
  const whoami = await worker.fetch(
    new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': tokData.token } }),
    env,
    ctx,
  )
  assert.equal(whoami.status, 200)
  assert.equal(db.rttCount, 1)

  db.resetMetrics()
  const memberList = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products?limit=200', { headers: { 'X-Auth-Token': tokData.token } }),
    env,
    ctx,
  )
  assert.equal(memberList.status, 200)
  assert.ok(db.maxBindParams <= 80)

  db.resetMetrics()
  const tokPut = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/tokens/${tokData.id}`, {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ name: 'Bulk Token Updated', product_ids: mixed120 }),
    }),
    env,
    ctx,
  )
  assert.equal(tokPut.status, 200)
  assert.equal(db.rttCount, 3)
  assert.ok(db.maxBindParams <= 80)

  // 3. DELETE /admin/api/products/prd_0 (120 releases + profiles + icon) in 3 D1 RTTs & 1 R2 batch delete
  db.resetMetrics()
  bucket.deleteCalls = 0
  const delProd = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products/prd_0', { method: 'DELETE', headers: auth }),
    env,
    ctx,
  )
  assert.equal(delProd.status, 200)
  assert.equal(db.rttCount, 3)
  assert.equal(bucket.deleteCalls, 1)
  const remP0Rels = db.db.prepare("SELECT COUNT(*) AS cnt FROM releases WHERE variant_id = 'var_0_ios'").get() as { cnt: number }
  const remP0Profs = db.db.prepare("SELECT COUNT(*) AS cnt FROM provisioning_profiles WHERE id LIKE 'pp_0_%'").get() as { cnt: number }
  assert.equal(remP0Rels.cnt, 0)
  assert.equal(remP0Profs.cnt, 0)
  assert.equal(bucket.objects.has('uploads/prd_0/icon.png'), false)

  // 4. Retention pruning on prd_1 (retain_releases=2, 120 existing releases -> drops 119 via 1 batch + 1 R2 delete)
  const origFetch = globalThis.fetch
  let uploadedKey = ''
  globalThis.fetch = async (input, init) => {
    const u = String(input)
    if (u.includes('uploads=')) {
      uploadedKey = new URL(u).pathname.replace(/^\/aota-releases\//, '')
      return new Response('<InitiateMultipartUploadResult><UploadId>mp-ret</UploadId></InitiateMultipartUploadResult>', { status: 200 })
    }
    if (u.includes('uploadId=mp-ret') && init?.method === 'POST') {
      await bucket.put(uploadedKey, new Uint8Array(1024))
      return new Response('<CompleteMultipartUploadResult/>', { status: 200 })
    }
    return origFetch(input, init)
  }
  try {
    const startUp = await worker.fetch(
      new Request('https://ota.example.com/admin/api/uploads', {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ variant_id: 'var_1_ios', file_name: 'new.ipa', size: 1024, version: '2.0.0', build: 200 }),
      }),
      env,
      ctx,
    )
    assert.equal(startUp.status, 201)
    const uplID = ((await startUp.json()) as { data: { upload: { id: string } } }).data.upload.id

    db.resetMetrics()
    bucket.deleteCalls = 0
    const compUp = await worker.fetch(
      new Request(`https://ota.example.com/admin/api/uploads/${uplID}/complete`, {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ parts: [{ number: 1, etag: '"e1"' }] }),
      }),
      env,
      ctx,
    )
    assert.equal(compUp.status, 202)
    assert.equal(bucket.deleteCalls, 1)
    assert.ok(db.maxBindParams <= 100)
    const keptRels = db.db.prepare("SELECT build FROM releases WHERE variant_id = 'var_1_ios' ORDER BY build DESC").all() as Array<{ build: number }>
    assert.deepEqual(keptRels.map((r) => r.build), [200, 120])
    const keptProfs = db.db.prepare("SELECT COUNT(*) AS cnt FROM provisioning_profiles WHERE id LIKE 'pp_1_%'").get() as { cnt: number }
    assert.equal(keptProfs.cnt, 1) // only build 120's profile kept
  } finally {
    globalThis.fetch = origFetch
  }
})

test('authenticate() LEFT JOIN RBAC covers 0-product token, multi-product token, rotated token, and revoked/deleted token', async () => {
  const { env, db, ctx } = createMockEnv()
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }
  const now = '2026-12-24T08:00:00.000Z'

  for (const id of ['prd_a', 'prd_b', 'prd_c']) {
    db.db
      .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, access_version) VALUES (?, ?, ?, 1, ?, ?, 'public', 0)")
      .run(id, id, `Name ${id}`, now, now)
    db.db
      .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES (?, ?, 'macos', 1, 0, ?, ?)")
      .run(`var_${id}`, id, now, now)
  }

  // (a) Personal token with 0 granted products (LEFT JOIN returns 1 row with product_id = null)
  const zeroResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/tokens', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Zero Scope', product_ids: [] }),
    }),
    env,
    ctx,
  )
  assert.equal(zeroResp.status, 201)
  const zeroTok = ((await zeroResp.json()) as { data: { token: { id: string; token: string } } }).data.token

  db.resetMetrics()
  const zeroWho = await worker.fetch(
    new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': zeroTok.token } }),
    env,
    ctx,
  )
  assert.equal(zeroWho.status, 200)
  assert.equal(db.rttCount, 1)
  const zeroWhoData = ((await zeroWho.json()) as { data: { scope: string; product_ids: string[] } }).data
  assert.equal(zeroWhoData.scope, 'member')
  assert.deepEqual(zeroWhoData.product_ids, [])

  const zeroList = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products', { headers: { 'X-Auth-Token': zeroTok.token } }),
    env,
    ctx,
  )
  assert.deepEqual(((await zeroList.json()) as { data: { items: unknown[]; total: number } }).data, { items: [], total: 0 })
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/admin/api/products/prd_a', { headers: { 'X-Auth-Token': zeroTok.token } }), env, ctx)).status,
    404,
  )
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/admin/api/settings', { headers: { 'X-Auth-Token': zeroTok.token } }), env, ctx)).status,
    403,
  )

  // (b) Personal token with multiple products (prd_a, prd_b; NOT prd_c)
  const multiResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/tokens', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Multi Scope', product_ids: ['prd_b', 'prd_a'] }),
    }),
    env,
    ctx,
  )
  assert.equal(multiResp.status, 201)
  const multiTok = ((await multiResp.json()) as { data: { token: { id: string; token: string } } }).data.token

  db.resetMetrics()
  const multiWho = await worker.fetch(
    new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': multiTok.token } }),
    env,
    ctx,
  )
  assert.equal(multiWho.status, 200)
  assert.equal(db.rttCount, 1)
  assert.deepEqual(((await multiWho.json()) as { data: { product_ids: string[] } }).data.product_ids, ['prd_a', 'prd_b'])
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/admin/api/products/prd_a', { headers: { 'X-Auth-Token': multiTok.token } }), env, ctx)).status,
    200,
  )
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/admin/api/products/prd_b', { headers: { 'X-Auth-Token': multiTok.token } }), env, ctx)).status,
    200,
  )
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/admin/api/products/prd_c', { headers: { 'X-Auth-Token': multiTok.token } }), env, ctx)).status,
    404,
  )

  // (c) Rotated token: old secret immediately rejected (403), new secret retains exact grants (200)
  const rotResp = await worker.fetch(
    new Request(`https://ota.example.com/admin/api/tokens/${multiTok.id}/rotate`, { method: 'POST', headers: auth }),
    env,
    ctx,
  )
  assert.equal(rotResp.status, 200)
  const rotatedSecret = ((await rotResp.json()) as { data: { token: { token: string } } }).data.token.token
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': multiTok.token } }), env, ctx)).status,
    403,
  )
  const rotWho = await worker.fetch(
    new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': rotatedSecret } }),
    env,
    ctx,
  )
  assert.equal(rotWho.status, 200)
  assert.deepEqual(((await rotWho.json()) as { data: { product_ids: string[] } }).data.product_ids, ['prd_a', 'prd_b'])

  // (d) Deleted/revoked token immediately rejected (403)
  assert.equal(
    (await worker.fetch(new Request(`https://ota.example.com/admin/api/tokens/${multiTok.id}`, { method: 'DELETE', headers: auth }), env, ctx)).status,
    200,
  )
  assert.equal(
    (await worker.fetch(new Request('https://ota.example.com/api/whoami', { headers: { 'X-Auth-Token': rotatedSecret } }), env, ctx)).status,
    403,
  )
})

test('failing R2 delete during DELETE product and pruneRetention queues failed keys into object_cleanup_tasks for cron retry', async () => {
  const { env, db, bucket, ctx } = createMockEnv({
    R2_ENDPOINT: 'https://acct.r2.cloudflarestorage.com',
    R2_BUCKET: 'aota-releases',
    R2_ACCESS_KEY_ID: 'AKIAEXAMPLE',
    R2_SECRET_ACCESS_KEY: 'SECRETEXAMPLE',
  })
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }
  const now = '2026-12-24T08:00:00.000Z'

  // Seed product P_del (with 3 releases + icon) and product P_ret (retain_releases=1, with 2 existing releases)
  db.db
    .prepare("INSERT INTO products (id, slug, name, icon_path, published, created_at, updated_at, retain_releases, access_mode, access_version) VALUES ('prd_fail', 'fail-del', 'Fail Del', 's3://uploads/prd_fail/icon.png', 1, ?, ?, 0, 'public', 0)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES ('var_fail', 'prd_fail', 'macos', 1, 0, ?, ?)")
    .run(now, now)
  for (let i = 1; i <= 3; i++) {
    const key = `uploads/prd_fail/r${i}.dmg`
    db.db
      .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES (?, '', 'var_fail', '1.0', ?, ?, 0, ?)")
      .run(`rel_f_${i}`, i, `s3://${key}`, now)
    await bucket.put(key, new Uint8Array([i]))
  }
  await bucket.put('uploads/prd_fail/icon.png', new Uint8Array([9]))

  db.db
    .prepare("INSERT INTO products (id, slug, name, published, created_at, updated_at, retain_releases, access_mode, access_version) VALUES ('prd_retf', 'ret-fail', 'Ret Fail', 1, ?, ?, 1, 'public', 0)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO variants (id, product_id, platform, published, sort_order, created_at, updated_at) VALUES ('var_retf', 'prd_retf', 'macos', 1, 0, ?, ?)")
    .run(now, now)
  db.db
    .prepare("INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, lan_only, created_at) VALUES ('rel_rf_1', '', 'var_retf', '1.0', 1, 's3://uploads/prd_retf/old.dmg', 0, ?)")
    .run(now)
  await bucket.put('uploads/prd_retf/old.dmg', new Uint8Array([7]))

  // Inject R2 failure: batch delete fails AND two specific keys fail individual deletes
  let injectFail = true
  const failKeys = new Set(['uploads/prd_fail/r2.dmg', 'uploads/prd_fail/icon.png', 'uploads/prd_retf/old.dmg'])
  const origDelete = bucket.delete.bind(bucket)
  bucket.delete = async (keys: string | string[]) => {
    if (injectFail && Array.isArray(keys)) throw new Error('R2 batch transient error')
    if (injectFail && typeof keys === 'string' && failKeys.has(keys)) throw new Error('R2 key transient error')
    return origDelete(keys)
  }

  // 1. DELETE product: healthy R2 keys deleted, failed keys enqueued into object_cleanup_tasks (zero lost orphans)
  const delResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/products/prd_fail', { method: 'DELETE', headers: auth }),
    env,
    ctx,
  )
  assert.equal(delResp.status, 200)
  assert.equal(bucket.objects.has('uploads/prd_fail/r1.dmg'), false)
  assert.equal(bucket.objects.has('uploads/prd_fail/r3.dmg'), false)
  assert.equal(bucket.objects.has('uploads/prd_fail/r2.dmg'), true)
  assert.equal(bucket.objects.has('uploads/prd_fail/icon.png'), true)

  // 2. pruneRetention via upload complete: failed old.dmg delete is also enqueued into object_cleanup_tasks
  const origFetch = globalThis.fetch
  let newKey = ''
  globalThis.fetch = async (input, init) => {
    const u = String(input)
    if (u.includes('uploads=')) {
      newKey = new URL(u).pathname.replace(/^\/aota-releases\//, '')
      return new Response('<InitiateMultipartUploadResult><UploadId>mp-rf</UploadId></InitiateMultipartUploadResult>', { status: 200 })
    }
    if (u.includes('uploadId=mp-rf') && init?.method === 'POST') {
      await bucket.put(newKey, new Uint8Array(64))
      return new Response('<CompleteMultipartUploadResult/>', { status: 200 })
    }
    return origFetch(input, init)
  }
  try {
    const startUp = await worker.fetch(
      new Request('https://ota.example.com/admin/api/uploads', {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ variant_id: 'var_retf', file_name: 'new.dmg', size: 64, version: '2.0', build: 2 }),
      }),
      env,
      ctx,
    )
    const uplID = ((await startUp.json()) as { data: { upload: { id: string } } }).data.upload.id
    const compUp = await worker.fetch(
      new Request(`https://ota.example.com/admin/api/uploads/${uplID}/complete`, {
        method: 'POST',
        headers: auth,
        body: JSON.stringify({ parts: [{ number: 1, etag: '"e1"' }] }),
      }),
      env,
      ctx,
    )
    assert.equal(compUp.status, 202)
  } finally {
    globalThis.fetch = origFetch
  }

  const queued = (db.db.prepare('SELECT object_key FROM object_cleanup_tasks ORDER BY object_key').all() as Array<{ object_key: string }>).map(
    (r) => r.object_key,
  )
  assert.deepEqual(queued, ['uploads/prd_fail/icon.png', 'uploads/prd_fail/r2.dmg', 'uploads/prd_retf/old.dmg'])

  // 3. Once R2 recovers, runCron drains all 3 queued orphans cleanly
  injectFail = false
  const sum = await runCron(env, Date.parse('2026-12-24T12:00:00.000Z'))
  assert.equal(sum.cleanedObjects, 3)
  assert.equal(bucket.objects.has('uploads/prd_fail/r2.dmg'), false)
  assert.equal(bucket.objects.has('uploads/prd_fail/icon.png'), false)
  assert.equal(bucket.objects.has('uploads/prd_retf/old.dmg'), false)
  const remTasks = db.db.prepare('SELECT COUNT(*) AS cnt FROM object_cleanup_tasks').get() as { cnt: number }
  assert.equal(remTasks.cnt, 0)
})

test('PATCH and PUT /admin/api/devices/:id rename registered devices, enforce admin RBAC, and reflect in device list, events, and CSV export', async () => {
  const { env, db, ctx } = createMockEnv()
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }
  const now = '2026-12-24T08:00:00.000Z'

  db.db
    .prepare(
      "INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at, last_ip, apple_registered, apple_device_id) VALUES ('dev_cf1', '00008140-0011223344556677', 'Old Device', 'iPhone16,1', '18.2', ?, ?, '10.0.0.1', 1, 'APPLE_CF_1')",
    )
    .run(now, now)
  db.db
    .prepare(
      "INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, 'apple.register_ok', 'prd_1', '', 'var_1', 'rel_1', 'ses_1', 'dev_cf1', 'ok', '', 100, '10.0.0.1', 'Mozilla/5.0', '{\"device_name\":\"Old Device\"}')",
    )
    .run(now)

  // Personal token gets 403 FORBIDDEN on both /admin/api/devices/:id and /admin/api/ios_devices/:id
  const tokResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/tokens', {
      method: 'POST',
      headers: auth,
      body: JSON.stringify({ name: 'Member', product_ids: [] }),
    }),
    env,
    ctx,
  )
  assert.equal(tokResp.status, 201)
  const memberToken = ((await tokResp.json()) as { data: { token: { token: string } } }).data.token.token
  for (const method of ['PATCH', 'PUT']) {
    for (const p of ['/admin/api/devices/dev_cf1', '/admin/api/ios_devices/dev_cf1']) {
      const denied = await worker.fetch(
        new Request(`https://ota.example.com${p}`, {
          method,
          headers: { 'X-Auth-Token': memberToken, 'Content-Type': 'application/json' },
          body: JSON.stringify({ device_name: 'Blocked' }),
        }),
        env,
        ctx,
      )
      assert.equal(denied.status, 403, `${method} ${p}`)
    }
  }

  // Validation 400 and missing 404
  for (const badBody of ['{}', '{"device_name":"   "}', `{"device_name":"${'a'.repeat(129)}"}`, '{"device_name":"a\\nb"}', '{"device_name":"","name":"Fallback"}']) {
    const bad = await worker.fetch(
      new Request('https://ota.example.com/admin/api/devices/dev_cf1', { method: 'PATCH', headers: auth, body: badBody }),
      env,
      ctx,
    )
    assert.equal(bad.status, 400, badBody)
  }
  const notFound = await worker.fetch(
    new Request('https://ota.example.com/admin/api/devices/dev_missing', {
      method: 'PATCH',
      headers: auth,
      body: JSON.stringify({ device_name: 'Ghost' }),
    }),
    env,
    ctx,
  )
  assert.equal(notFound.status, 404)
  assert.equal(((await notFound.json()) as { error: { code: string } }).error.code, 'NOT_FOUND')

  // PATCH /admin/api/devices/:id returns full device + Apple portal note
  const patchResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/devices/dev_cf1', {
      method: 'PATCH',
      headers: auth,
      body: JSON.stringify({ device_name: '  测试成员的 iPhone  ' }),
    }),
    env,
    ctx,
  )
  assert.equal(patchResp.status, 200)
  const patchData = ((await patchResp.json()) as { data: Record<string, unknown> }).data
  assert.equal(patchData.id, 'dev_cf1')
  assert.equal(patchData.udid, '00008140-0011223344556677')
  assert.equal(patchData.device_name, '测试成员的 iPhone')
  assert.equal(patchData.apple_device_id, 'APPLE_CF_1')
  assert.equal(patchData.apple_portal_synced, false)
  assert.ok(String(patchData.note).includes('Apple Developer Portal'))

  // PUT /admin/api/devices/:id accepts fallback "name" alias
  const putResp = await worker.fetch(
    new Request('https://ota.example.com/admin/api/devices/dev_cf1', {
      method: 'PUT',
      headers: auth,
      body: JSON.stringify({ name: 'Team iPhone Final' }),
    }),
    env,
    ctx,
  )
  assert.equal(putResp.status, 200)
  assert.equal(((await putResp.json()) as { data: { device_name: string } }).data.device_name, 'Team iPhone Final')

  // Device list, events, and CSV export all show the renamed device_name
  const listResp = await worker.fetch(new Request('https://ota.example.com/admin/api/ios_devices?q=Final', { headers: auth }), env, ctx)
  assert.equal(listResp.status, 200)
  const listItems = ((await listResp.json()) as { data: { items: Array<{ device_name: string }> } }).data.items
  assert.equal(listItems.length, 1)
  assert.equal(listItems[0].device_name, 'Team iPhone Final')

  const evResp = await worker.fetch(new Request('https://ota.example.com/admin/api/events?device_id=dev_cf1', { headers: auth }), env, ctx)
  assert.equal(evResp.status, 200)
  const evItems = ((await evResp.json()) as { data: { items: Array<{ device_name: string }> } }).data.items
  assert.equal(evItems.length, 1)
  assert.equal(evItems[0].device_name, 'Team iPhone Final')

  const csvResp = await worker.fetch(new Request('https://ota.example.com/admin/exports/ios_devices.csv', { headers: auth }), env, ctx)
  assert.equal(csvResp.status, 200)
  assert.ok((await csvResp.text()).includes('Team iPhone Final'))
})

test('standalone admin product responses expose access_mode and sparkle_feed across all 4 states while public appcast enforces 404 on protected products', async () => {
  const { env, db, ctx } = createMockEnv()
  const auth = { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' }
  const now = '2026-12-30T00:00:00.000Z'

  const seedProducts: Array<[string, string, string, number, string, string]> = [
    ['prd_sp_avail', 'sp-avail', 'Sparkle Avail', 1, '', ''],
    ['prd_sp_pw', 'sp-pw', 'Sparkle Password', 1, 'password', 'pbkdf2-sha256$600000$s$h'],
    ['prd_sp_link', 'sp-link', 'Sparkle Link', 1, 'link', ''],
    ['prd_sp_unpub', 'sp-unpub', 'Sparkle Draft', 0, 'public', ''],
    ['prd_sp_ios', 'sp-ios', 'iOS Only', 1, 'public', ''],
    ['prd_sp_unpub_var', 'sp-unpub-var', 'Mac Unlisted Variant', 1, 'public', ''],
  ]
  for (const [id, slug, name, pub, mode, hash] of seedProducts) {
    db.db
      .prepare(
        'INSERT INTO products (id, slug, name, published, created_at, updated_at, access_mode, password_hash, access_version) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)',
      )
      .run(id, slug, name, pub, now, now, mode, hash)
  }
  const seedVariants: Array<[string, string, string, number]> = [
    ['var_sp_avail', 'prd_sp_avail', 'macos', 1],
    ['var_sp_pw', 'prd_sp_pw', 'macos', 1],
    ['var_sp_link', 'prd_sp_link', 'macos', 1],
    ['var_sp_unpub', 'prd_sp_unpub', 'macos', 1],
    ['var_sp_ios', 'prd_sp_ios', 'ios', 1],
    ['var_sp_unpub_var', 'prd_sp_unpub_var', 'macos', 0],
  ]
  for (const [id, pid, plat, pub] of seedVariants) {
    db.db
      .prepare(
        "INSERT INTO variants (id, product_id, platform, arch, installer_type, published, sort_order, created_at, updated_at) VALUES (?, ?, ?, 'arm64', 'dmg', ?, 0, ?, ?)",
      )
      .run(id, pid, plat, pub, now, now)
  }
  for (const [rid, vid] of [
    ['rel_sp_avail', 'var_sp_avail'],
    ['rel_sp_pw', 'var_sp_pw'],
    ['rel_sp_link', 'var_sp_link'],
  ]) {
    db.db
      .prepare(
        "INSERT INTO releases (id, app_id, variant_id, version, build, storage_path, file_name, file_ext, mime_type, sparkle_ed_signature, lan_only, created_at) VALUES (?, '', ?, '1.0.0', 10, 's3://uploads/a.dmg', 'a.dmg', '.dmg', 'application/x-apple-diskimage', 'sig', 0, ?)",
      )
      .run(rid, vid, now)
  }

  type FeedShape = { public_available: boolean; status: string; feed_url?: string; reason?: string }
  const expected: Record<string, { access_mode: string; status: string; available: boolean; feed_url?: string }> = {
    prd_sp_avail: { access_mode: 'public', status: 'available', available: true, feed_url: '/sparkle/sp-avail/appcast.xml' },
    prd_sp_pw: { access_mode: 'password', status: 'access_restricted', available: false },
    prd_sp_link: { access_mode: 'link', status: 'access_restricted', available: false },
    prd_sp_unpub: { access_mode: 'public', status: 'unpublished', available: false },
    prd_sp_ios: { access_mode: 'public', status: 'no_macos_variant', available: false },
    prd_sp_unpub_var: { access_mode: 'public', status: 'no_macos_variant', available: false },
  }

  for (const [id, want] of Object.entries(expected)) {
    const resp = await worker.fetch(new Request(`https://ota.example.com/admin/api/products/${id}`, { headers: auth }), env, ctx)
    assert.equal(resp.status, 200, id)
    const body = (await resp.json()) as { data: { product: { access_mode: string }; sparkle_feed: FeedShape } }
    assert.equal(body.data.product.access_mode, want.access_mode, `${id} access_mode`)
    assert.equal(body.data.sparkle_feed.public_available, want.available, `${id} public_available`)
    assert.equal(body.data.sparkle_feed.status, want.status, `${id} status`)
    if (want.feed_url) {
      assert.equal(body.data.sparkle_feed.feed_url, want.feed_url)
      assert.equal(body.data.sparkle_feed.reason, undefined)
    } else {
      assert.equal(body.data.sparkle_feed.feed_url, undefined)
      assert.ok(body.data.sparkle_feed.reason && body.data.sparkle_feed.reason.length > 0, `${id} missing reason`)
    }
  }

  // List endpoint parity
  const listResp = await worker.fetch(new Request('https://ota.example.com/admin/api/products?limit=200', { headers: auth }), env, ctx)
  assert.equal(listResp.status, 200)
  const listItems = ((await listResp.json()) as {
    data: { items: Array<{ id: string; access_mode: string; sparkle_feed: FeedShape }> }
  }).data.items
  for (const item of listItems) {
    const want = expected[item.id]
    assert.ok(want, `unexpected item ${item.id}`)
    assert.equal(item.access_mode, want.access_mode)
    assert.equal(item.sparkle_feed.status, want.status)
    assert.equal(item.sparkle_feed.public_available, want.available)
  }

  // Public appcast: 200 for available, 404 for password / link / unpublished (never leaks release IDs)
  const availFeed = await worker.fetch(new Request('https://ota.example.com/sparkle/sp-avail/appcast.xml'), env, ctx)
  assert.equal(availFeed.status, 200)
  assert.match(await availFeed.text(), /rel_sp_avail/)

  for (const slug of ['sp-pw', 'sp-link', 'sp-unpub', 'sp-ios', 'sp-unpub-var']) {
    for (const q of ['', '?arch=arm64', '?arch=arm64&limit=100']) {
      const r = await worker.fetch(new Request(`https://ota.example.com/sparkle/${slug}/appcast.xml${q}`), env, ctx)
      assert.equal(r.status, 404, `${slug}${q}`)
      const txt = await r.text()
      assert.doesNotMatch(txt, /rel_sp_/)
    }
  }
})
