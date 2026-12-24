import assert from 'node:assert/strict'
import { test } from 'node:test'
import worker from '../index.ts'
import { createMockEnv } from './mock_env.ts'

test('standalone Cloudflare mode handles CRUD, R2 icon, password gate, personal tokens, and returns 501 for native binary routes', async () => {
  const { env, ctx } = createMockEnv({ COMPUTE_ORIGIN: '' })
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
    COMPUTE_ORIGIN: '',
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
    const completeJSON = (await completeResp.json()) as { data: { status: string; result: { release: { id: string } } } }
    assert.equal(completeJSON.data.status, 'done')
    const relID = completeJSON.data.result.release.id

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
    assert.equal(((await relPut.json()) as { data: { release: { channel: string } } }).data.release.channel, 'beta')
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
