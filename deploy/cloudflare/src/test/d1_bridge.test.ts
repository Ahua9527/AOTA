import assert from 'node:assert/strict'
import { test } from 'node:test'
import { base64Decode, base64Encode, signBridgeRequest } from '../crypto.ts'
import { handleD1Bridge } from '../d1_bridge.ts'
import { createMockEnv } from './mock_env.ts'

async function signedPost(env: { D1_PROXY_SECRET?: string }, path: string, bodyObj: unknown): Promise<Request> {
  const raw = new TextEncoder().encode(JSON.stringify(bodyObj))
  const ts = String(Math.floor(Date.now() / 1000))
  const sig = await signBridgeRequest(env.D1_PROXY_SECRET || '', ts, 'POST', path, raw)
  return new Request(`https://ota.example.com${path}`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-AOTA-D1-Timestamp': ts,
      'X-AOTA-D1-Signature': sig,
    },
    body: raw,
  })
}

test('D1 bridge rejects unauthenticated requests', async () => {
  const { env } = createMockEnv()
  const resp = await handleD1Bridge(
    new Request('https://ota.example.com/_internal/d1/query', { method: 'POST', body: '{"sql":"SELECT 1"}' }),
    env,
    '/_internal/d1/query',
  )
  assert.equal(resp.status, 401)
})

test('D1 bridge supports BLOB envelope round-trip, batch execution, and empty-table columns', async () => {
  const { env } = createMockEnv()
  const rawBytes = new Uint8Array([0, 1, 127, 128, 254, 255])

  const ins = await handleD1Bridge(
    await signedPost(env, '/_internal/d1/query', {
      sql: 'INSERT INTO signing_secrets (scope, name, ciphertext, updated_at) VALUES (?, ?, ?, ?)',
      params: ['team', 'test.p12', { t: 'blob', v: base64Encode(rawBytes) }, '2026-12-24T00:00:00.000Z'],
      mode: 'exec',
    }),
    env,
    '/_internal/d1/query',
  )
  assert.equal(ins.status, 200)
  const insJSON = (await ins.json()) as { ok: boolean; meta: { changes: number } }
  assert.equal(insJSON.ok, true)
  assert.equal(insJSON.meta.changes, 1)

  const sel = await handleD1Bridge(
    await signedPost(env, '/_internal/d1/query', {
      sql: 'SELECT scope, name, ciphertext FROM signing_secrets WHERE name = ?',
      params: ['test.p12'],
      mode: 'query',
    }),
    env,
    '/_internal/d1/query',
  )
  const selJSON = (await sel.json()) as { ok: boolean; columns: string[]; rows: Array<[string, string, { t: string; v: string }]> }
  assert.deepEqual(selJSON.columns, ['scope', 'name', 'ciphertext'])
  assert.deepEqual(base64Decode(selJSON.rows[0][2].v), rawBytes)

  // Empty table SELECT * should still return column names via PRAGMA table_info fallback.
  const empty = await handleD1Bridge(
    await signedPost(env, '/_internal/d1/query', { sql: 'SELECT * FROM resign_jobs LIMIT 1', mode: 'query' }),
    env,
    '/_internal/d1/query',
  )
  const emptyJSON = (await empty.json()) as { ok: boolean; columns: string[]; rows: unknown[] }
  assert.equal(emptyJSON.ok, true)
  assert.ok(emptyJSON.columns.includes('release_id'))
  assert.equal(emptyJSON.rows.length, 0)

  // Batch execution atomically inserts rows.
  const batch = await handleD1Bridge(
    await signedPost(env, '/_internal/d1/batch', {
      statements: [
        { sql: "INSERT INTO products (id, slug, name, published, created_at, updated_at) VALUES ('prd_b1', 'b1', 'B1', 1, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')" },
        { sql: "INSERT INTO variants (id, product_id, platform, published, created_at, updated_at) VALUES ('var_b1', 'prd_b1', 'macos', 1, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')" },
      ],
    }),
    env,
    '/_internal/d1/batch',
  )
  assert.equal(batch.status, 200)
})
