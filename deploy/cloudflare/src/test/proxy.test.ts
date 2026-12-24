import assert from 'node:assert/strict'
import { test } from 'node:test'
import worker from '../index.ts'
import { createMockEnv } from './mock_env.ts'

test('hybrid proxy forwards X-AOTA-Edge-Secret, strips X-AOTA-Async-Job, and dispatches background jobs', async () => {
  const { env, ctx, waitAll } = createMockEnv({ COMPUTE_ORIGIN: 'https://cloudrun.example.run.app' })
  const seen: Array<{ url: string; edgeSecret: string | null; sig: string | null }> = []
  const origFetch = globalThis.fetch
  globalThis.fetch = async (input, init) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    const headers = new Headers(init?.headers)
    seen.push({
      url,
      edgeSecret: headers.get('X-AOTA-Edge-Secret'),
      sig: headers.get('X-AOTA-Serverless-Signature'),
    })
    if (url.includes('/admin/api/uploads/upl_1/complete')) {
      return new Response(JSON.stringify({ ok: true, data: { id: 'upl_1', status: 'processing' } }), {
        status: 202,
        headers: {
          'Content-Type': 'application/json',
          'X-AOTA-Async-Job': 'upload:upl_1,resign:rsj_9',
        },
      })
    }
    return new Response(JSON.stringify({ ok: true }), { status: 200 })
  }
  try {
    const resp = await worker.fetch(
      new Request('https://ota.example.com/admin/api/uploads/upl_1/complete', {
        method: 'POST',
        headers: { 'X-Auth-Token': 'admin-token-secret', 'Content-Type': 'application/json' },
        body: '{}',
      }),
      env,
      ctx,
    )
    assert.equal(resp.status, 202)
    assert.equal(resp.headers.get('X-AOTA-Async-Job'), null)
    await waitAll()

    assert.equal(seen[0].url, 'https://cloudrun.example.run.app/admin/api/uploads/upl_1/complete')
    assert.equal(seen[0].edgeSecret, 'edge-secret-123456')
    assert.equal(seen[1].url, 'https://cloudrun.example.run.app/internal/serverless/jobs/upload/upl_1')
    assert.match(seen[1].sig || '', /^sha256=[0-9a-f]{64}$/)
    assert.equal(seen[2].url, 'https://cloudrun.example.run.app/internal/serverless/jobs/resign/rsj_9')
  } finally {
    globalThis.fetch = origFetch
  }
})
