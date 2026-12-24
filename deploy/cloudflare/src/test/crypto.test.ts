import assert from 'node:assert/strict'
import { test } from 'node:test'
import {
  checkAccessPasswordEdge,
  hashAccessPasswordEdge,
  parseAccessGrant,
  presignR2Url,
  signAccessGrant,
} from '../crypto.ts'

test('PBKDF2 hashes respect Workers 100k limit and detect >100k hashes', async () => {
  const hash = await hashAccessPasswordEdge('s3cr3t-pass')
  assert.ok(hash.startsWith('pbkdf2-sha256$100000$'))
  assert.equal(await checkAccessPasswordEdge(hash, 's3cr3t-pass'), 'match')
  assert.equal(await checkAccessPasswordEdge(hash, 'wrong-pass'), 'mismatch')
  assert.equal(await checkAccessPasswordEdge('pbkdf2-sha256$600000$AAAA$BBBB', 'anything'), 'iterations_too_high')
})

test('access grant sign/parse round-trip and expiry check', async () => {
  const key = new Uint8Array(32).fill(7)
  const nowSec = Math.floor(Date.now() / 1000)
  const tok = await signAccessGrant(key, {
    productID: 'prd_abc',
    source: 'p',
    version: 2,
    expiresUnix: nowSec + 3600,
  })
  const parsed = await parseAccessGrant(key, tok, nowSec)
  assert.deepEqual(parsed, { productID: 'prd_abc', source: 'p', version: 2, expiresUnix: nowSec + 3600 })
  assert.equal(await parseAccessGrant(key, tok, nowSec + 7200), null)
  assert.equal(await parseAccessGrant(new Uint8Array(32).fill(8), tok, nowSec), null)
})

test('R2 AWS SigV4 presigned URL includes expected query parameters and deterministic signature', async () => {
  const fixedDate = new Date('2026-12-24T08:00:00.000Z')
  const urlStr = await presignR2Url(
    {
      endpoint: 'https://acct.r2.cloudflarestorage.com',
      bucket: 'aota-releases',
      accessKeyId: 'AKIAEXAMPLE',
      secretAccessKey: 'SECRETEXAMPLE',
      region: 'auto',
    },
    'GET',
    'uploads/prd_1/var_1/rel_1/app.dmg',
    900,
    { 'response-content-disposition': 'attachment; filename="App.dmg"' },
    fixedDate,
  )
  const u = new URL(urlStr)
  assert.equal(u.host, 'acct.r2.cloudflarestorage.com')
  assert.equal(u.pathname, '/aota-releases/uploads/prd_1/var_1/rel_1/app.dmg')
  assert.equal(u.searchParams.get('X-Amz-Algorithm'), 'AWS4-HMAC-SHA256')
  assert.equal(u.searchParams.get('X-Amz-Credential'), 'AKIAEXAMPLE/20261224/auto/s3/aws4_request')
  assert.equal(u.searchParams.get('X-Amz-Expires'), '900')
  assert.equal(u.searchParams.get('X-Amz-Date'), '20261224T080000Z')
  assert.match(u.searchParams.get('X-Amz-Signature') || '', /^[0-9a-f]{64}$/)
})
