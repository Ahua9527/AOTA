import assert from 'node:assert/strict'
import { test } from 'node:test'
import {
  checkAccessPasswordEdge,
  hashAccessPasswordEdge,
  hmacSha256Bytes,
  hmacSha256Hex,
  parseAccessGrant,
  presignR2MultipartUrls,
  presignR2Url,
  sha256Hex,
  signAccessGrant,
  signedR2Fetch,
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

  // Verify byte-for-byte SigV4 parity against direct uncached 4-step HMAC derivation
  const kDate = await hmacSha256Bytes('AWS4SECRETEXAMPLE', '20261224')
  const kRegion = await hmacSha256Bytes(kDate, 'auto')
  const kService = await hmacSha256Bytes(kRegion, 's3')
  const kSigning = await hmacSha256Bytes(kService, 'aws4_request')
  const canonicalQuery = u.search.slice(1).split('&X-Amz-Signature=')[0]
  const canonicalRequest = [
    'GET',
    '/aota-releases/uploads/prd_1/var_1/rel_1/app.dmg',
    canonicalQuery,
    'host:acct.r2.cloudflarestorage.com\n',
    'host',
    'UNSIGNED-PAYLOAD',
  ].join('\n')
  const stringToSign = [
    'AWS4-HMAC-SHA256',
    '20261224T080000Z',
    '20261224/auto/s3/aws4_request',
    await sha256Hex(canonicalRequest),
  ].join('\n')
  const expectedSig = await hmacSha256Hex(kSigning, stringToSign)
  assert.equal(u.searchParams.get('X-Amz-Signature'), expectedSig)
})

test('presignR2MultipartUrls matches presignR2Url byte-for-byte and survives cache eviction', async () => {
  const fixedDate = new Date('2026-12-24T08:00:00.000Z')
  const creds = {
    endpoint: 'https://acct.r2.cloudflarestorage.com',
    bucket: 'aota-releases',
    accessKeyId: 'AKIAEXAMPLE',
    secretAccessKey: 'SECRETEXAMPLE',
    region: 'auto',
  }
  const objectKey = 'uploads/prd_1/var_1/rel_1/My App (1.0).dmg'
  const uploadId = 'mp+id/with=special'
  const parts = await presignR2MultipartUrls(creds, objectKey, uploadId, 16, 3600, fixedDate)
  assert.equal(parts.length, 16)
  for (const pt of parts) {
    const single = await presignR2Url(
      creds,
      'PUT',
      objectKey,
      3600,
      { partNumber: String(pt.number), uploadId },
      fixedDate,
    )
    assert.equal(pt.url, single, `part ${pt.number} URL mismatch`)
  }

  // Exercise >64 cache entries to ensure bounded CryptoKey eviction preserves exact signatures
  for (let i = 0; i < 70; i++) {
    const rotated = { ...creds, secretAccessKey: `SECRET-${i}-${'x'.repeat(i % 65)}` }
    const a = await presignR2Url(rotated, 'GET', 'uploads/a.dmg', 60, undefined, fixedDate)
    const b = await presignR2Url(rotated, 'GET', 'uploads/a.dmg', 60, undefined, fixedDate)
    assert.equal(a, b)
  }

  // In-place key mutation must never reuse a stale cached HMAC CryptoKey
  const key = new Uint8Array(32).fill(11)
  const nowSec = Math.floor(Date.now() / 1000)
  const tok1 = await signAccessGrant(key, { productID: 'prd_1', source: 'p', version: 1, expiresUnix: nowSec + 60 })
  key[0] = 99
  const tok2 = await signAccessGrant(key, { productID: 'prd_1', source: 'p', version: 1, expiresUnix: nowSec + 60 })
  assert.notEqual(tok1, tok2)
  assert.equal(await parseAccessGrant(key, tok1, nowSec), null)
  assert.ok(await parseAccessGrant(key, tok2, nowSec))
})

async function uncachedSigV4Hex(
  secretKey: string,
  dateStamp: string,
  region: string,
  service: string,
  stringToSign: string,
): Promise<string> {
  const kDate = await hmacSha256Bytes(`AWS4${secretKey}`, dateStamp)
  const kRegion = await hmacSha256Bytes(kDate, region)
  const kService = await hmacSha256Bytes(kRegion, service)
  const kSigning = await hmacSha256Bytes(kService, 'aws4_request')
  return hmacSha256Hex(kSigning, stringToSign)
}

test('SigV4 cache handles UTC midnight rollover, secret rotation, and byte-for-byte parity with uncached WebCrypto', async () => {
  const baseCreds = {
    endpoint: 'https://acct.r2.cloudflarestorage.com',
    bucket: 'aota-releases',
    accessKeyId: 'AKIAEXAMPLE',
    secretAccessKey: 'SECRET-INITIAL-KEY-0123456789',
    region: 'auto',
  }
  const objectKey = 'uploads/prd_roll/var_1/rel_1/pkg.dmg'

  // (a) UTC midnight rollover: 23:59:59Z vs 00:00:01Z next day
  const beforeMidnight = new Date('2026-12-24T23:59:59.000Z')
  const afterMidnight = new Date('2026-12-25T00:00:01.000Z')

  const verifyPresignParity = async (
    creds: typeof baseCreds,
    method: 'GET' | 'PUT',
    date: Date,
    dateStamp: string,
    amzDate: string,
  ) => {
    const urlStr = await presignR2Url(creds, method, objectKey, 900, undefined, date)
    const u = new URL(urlStr)
    const canonicalQuery = u.search.slice(1).split('&X-Amz-Signature=')[0]
    const canonicalRequest = [
      method,
      `/aota-releases/${objectKey}`,
      canonicalQuery,
      `host:${u.host}\n`,
      'host',
      'UNSIGNED-PAYLOAD',
    ].join('\n')
    const sts = ['AWS4-HMAC-SHA256', amzDate, `${dateStamp}/auto/s3/aws4_request`, await sha256Hex(canonicalRequest)].join('\n')
    const expected = await uncachedSigV4Hex(creds.secretAccessKey, dateStamp, 'auto', 's3', sts)
    assert.equal(u.searchParams.get('X-Amz-Signature'), expected)
    return expected
  }

  const sigDay1 = await verifyPresignParity(baseCreds, 'GET', beforeMidnight, '20261224', '20261224T235959Z')
  const sigDay2 = await verifyPresignParity(baseCreds, 'GET', afterMidnight, '20261225', '20261225T000001Z')
  assert.notEqual(sigDay1, sigDay2)

  // Multipart URLs across UTC midnight rollover also roll cleanly and match presignR2Url
  const [mpDay1] = await presignR2MultipartUrls(baseCreds, objectKey, 'up-roll', 1, 900, beforeMidnight)
  const [mpDay2] = await presignR2MultipartUrls(baseCreds, objectKey, 'up-roll', 1, 900, afterMidnight)
  assert.equal(mpDay1.url, await presignR2Url(baseCreds, 'PUT', objectKey, 900, { partNumber: '1', uploadId: 'up-roll' }, beforeMidnight))
  assert.equal(mpDay2.url, await presignR2Url(baseCreds, 'PUT', objectKey, 900, { partNumber: '1', uploadId: 'up-roll' }, afterMidnight))
  assert.notEqual(mpDay1.url, mpDay2.url)

  // (b) Secret rotation (including >64-byte secret to exercise multi-block SHA-256 key hashing)
  const rotatedCreds = { ...baseCreds, secretAccessKey: `ROTATED-SECRET-${'k'.repeat(80)}` }
  const sigRotated = await verifyPresignParity(rotatedCreds, 'GET', beforeMidnight, '20261224', '20261224T235959Z')
  assert.notEqual(sigRotated, sigDay1)

  // (c) signedR2Fetch parity across midnight rollover & secret rotation
  const origFetch = globalThis.fetch
  const capturedAuth: string[] = []
  globalThis.fetch = async (_input, init) => {
    const hdrs = new Headers(init?.headers)
    capturedAuth.push(hdrs.get('Authorization') || '')
    return new Response('ok', { status: 200 })
  }
  try {
    const body = '<CompleteMultipartUpload/>'
    for (const [creds, date, dateStamp, amzDate] of [
      [baseCreds, beforeMidnight, '20261224', '20261224T235959Z'],
      [baseCreds, afterMidnight, '20261225', '20261225T000001Z'],
      [rotatedCreds, beforeMidnight, '20261224', '20261224T235959Z'],
    ] as const) {
      await signedR2Fetch(creds, 'POST', objectKey, {
        query: { uploadId: 'mp-1' },
        headers: { 'content-type': 'application/xml' },
        body,
        now: date,
      })
      const authHeader = capturedAuth[capturedAuth.length - 1]
      const gotSig = authHeader.match(/Signature=([0-9a-f]{64})$/)?.[1]
      assert.ok(gotSig)
      const payloadHash = await sha256Hex(body)
      const canonicalRequest = [
        'POST',
        `/aota-releases/${objectKey}`,
        'uploadId=mp-1',
        `content-type:application/xml\nhost:acct.r2.cloudflarestorage.com\nx-amz-content-sha256:${payloadHash}\nx-amz-date:${amzDate}\n`,
        'content-type;host;x-amz-content-sha256;x-amz-date',
        payloadHash,
      ].join('\n')
      const sts = ['AWS4-HMAC-SHA256', amzDate, `${dateStamp}/auto/s3/aws4_request`, await sha256Hex(canonicalRequest)].join('\n')
      const expected = await uncachedSigV4Hex(creds.secretAccessKey, dateStamp, 'auto', 's3', sts)
      assert.equal(gotSig, expected)
    }
    assert.notEqual(capturedAuth[0], capturedAuth[1])
    assert.notEqual(capturedAuth[0], capturedAuth[2])
  } finally {
    globalThis.fetch = origFetch
  }
})
