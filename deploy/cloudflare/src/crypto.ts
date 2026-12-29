import { bytesToHex } from './env.ts'

const encoder = new TextEncoder()

export const MAX_WORKERS_PBKDF2_ITER = 100_000
export const ACCESS_GRANT_KEY_NAME = 'access-grant'
export const FILE_GRANT_TTL_SEC = 24 * 60 * 60
export const PASSWORD_GRANT_TTL_SEC = 30 * 24 * 60 * 60

const MAX_CRYPTO_KEY_CACHE = 64

// Bounded FIFO/LRU cache for derived WebCrypto CryptoKey handles.
const sigV4KeyCache = new Map<string, Promise<CryptoKey>>()
const hmacKeyCache = new Map<string, Promise<CryptoKey>>()

function setBoundedCache<K, V>(map: Map<K, V>, key: K, val: V): void {
  if (map.has(key)) {
    map.delete(key)
  } else if (map.size >= MAX_CRYPTO_KEY_CACHE) {
    const oldest = map.keys().next().value
    if (oldest !== undefined) map.delete(oldest)
  }
  map.set(key, val)
}

// Synchronous FIPS 180-4 SHA-256 used strictly to hash secret material into
// non-secret cache keys without paying an async WebCrypto bridge hop on hits.
const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
])

const SHA256_W = new Uint32Array(64)

function sha256HexSync(data: Uint8Array | string): string {
  const bytes = typeof data === 'string' ? encoder.encode(data) : data
  const bitLen = bytes.length * 8
  const totalLen = ((bytes.length + 9 + 63) >> 6) << 6
  const buf = new Uint8Array(totalLen)
  buf.set(bytes)
  buf[bytes.length] = 0x80
  const dv = new DataView(buf.buffer)
  dv.setUint32(totalLen - 8, Math.floor(bitLen / 0x100000000), false)
  dv.setUint32(totalLen - 4, bitLen >>> 0, false)

  let h0 = 0x6a09e667
  let h1 = 0xbb67ae85
  let h2 = 0x3c6ef372
  let h3 = 0xa54ff53a
  let h4 = 0x510e527f
  let h5 = 0x9b05688c
  let h6 = 0x1f83d9ab
  let h7 = 0x5be0cd19
  const w = SHA256_W

  for (let off = 0; off < totalLen; off += 64) {
    for (let i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4, false)
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3)
      const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10)
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0
    }
    let a = h0
    let b = h1
    let c = h2
    let d = h3
    let e = h4
    let f = h5
    let g = h6
    let h = h7
    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7))
      const ch = (e & f) ^ (~e & g)
      const t1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10))
      const maj = (a & b) ^ (a & c) ^ (b & c)
      const t2 = (S0 + maj) >>> 0
      h = g
      g = f
      f = e
      e = (d + t1) >>> 0
      d = c
      c = b
      b = a
      a = (t1 + t2) >>> 0
    }
    h0 = (h0 + a) >>> 0
    h1 = (h1 + b) >>> 0
    h2 = (h2 + c) >>> 0
    h3 = (h3 + d) >>> 0
    h4 = (h4 + e) >>> 0
    h5 = (h5 + f) >>> 0
    h6 = (h6 + g) >>> 0
    h7 = (h7 + h) >>> 0
  }
  return [h0, h1, h2, h3, h4, h5, h6, h7].map((n) => n.toString(16).padStart(8, '0')).join('')
}

function getCachedHmacCryptoKey(key: Uint8Array): Promise<CryptoKey> {
  const cacheKey = sha256HexSync(key)
  const hit = hmacKeyCache.get(cacheKey)
  if (hit) return hit
  const p = crypto.subtle
    .importKey('raw', toBufferSource(key), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
    .catch((err) => {
      hmacKeyCache.delete(cacheKey)
      throw err
    })
  setBoundedCache(hmacKeyCache, cacheKey, p)
  return p
}

async function signWithHmacCryptoKey(cryptoKey: CryptoKey, data: Uint8Array | string): Promise<Uint8Array> {
  const db = toBufferSource(typeof data === 'string' ? encoder.encode(data) : data)
  const sig = await crypto.subtle.sign('HMAC', cryptoKey, db)
  return new Uint8Array(sig)
}

export function constantTimeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false
  let diff = 0
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i]
  }
  return diff === 0
}

export function constantTimeEqualString(a: string, b: string): boolean {
  const ab = encoder.encode(a)
  const bb = encoder.encode(b)
  return constantTimeEqual(ab, bb)
}

export function base64Encode(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(binary)
}

export function base64Decode(b64: string): Uint8Array {
  const binary = atob(b64)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i)
  }
  return out
}

export function base64UrlEncode(bytes: Uint8Array): string {
  return base64Encode(bytes).replaceAll('+', '-').replaceAll('/', '_').replaceAll('=', '')
}

export function base64UrlDecode(str: string): Uint8Array {
  let padded = str.replaceAll('-', '+').replaceAll('_', '/')
  while (padded.length % 4 !== 0) padded += '='
  return base64Decode(padded)
}

function toBufferSource(bytes: Uint8Array): Uint8Array<ArrayBuffer> {
  if (bytes.buffer instanceof ArrayBuffer && bytes.byteOffset === 0 && bytes.byteLength === bytes.buffer.byteLength) {
    return bytes as Uint8Array<ArrayBuffer>
  }
  const copy = new Uint8Array(bytes.byteLength)
  copy.set(bytes)
  return copy
}

export async function sha256Bytes(data: Uint8Array | string): Promise<Uint8Array> {
  const buf = toBufferSource(typeof data === 'string' ? encoder.encode(data) : data)
  const digest = await crypto.subtle.digest('SHA-256', buf)
  return new Uint8Array(digest)
}

export async function sha256Hex(data: Uint8Array | string): Promise<string> {
  return bytesToHex(await sha256Bytes(data))
}

export async function hmacSha256Bytes(key: Uint8Array | string, data: Uint8Array | string): Promise<Uint8Array> {
  const kb = toBufferSource(typeof key === 'string' ? encoder.encode(key) : key)
  const db = toBufferSource(typeof data === 'string' ? encoder.encode(data) : data)
  const cryptoKey = await crypto.subtle.importKey('raw', kb, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const sig = await crypto.subtle.sign('HMAC', cryptoKey, db)
  return new Uint8Array(sig)
}

export async function hmacSha256Hex(key: Uint8Array | string, data: Uint8Array | string): Promise<string> {
  return bytesToHex(await hmacSha256Bytes(key, data))
}

// --- PBKDF2 compatible with Go internal/server/handlers/product_access.go ---
// Cloudflare workerd caps WebCrypto PBKDF2 at 100,000 iterations.
export async function hashAccessPasswordEdge(password: string, iterations = MAX_WORKERS_PBKDF2_ITER): Promise<string> {
  const iter = Math.min(Math.max(1, Math.floor(iterations)), MAX_WORKERS_PBKDF2_ITER)
  const salt = new Uint8Array(16)
  crypto.getRandomValues(salt)
  const dk = await derivePBKDF2(password, salt, iter, 32)
  return `pbkdf2-sha256$${iter}$${base64Encode(salt).replaceAll('=', '')}$${base64Encode(dk).replaceAll('=', '')}`
}

export type PasswordCheckResult = 'match' | 'mismatch' | 'iterations_too_high'

export async function checkAccessPasswordEdge(hash: string, password: string): Promise<PasswordCheckResult> {
  const parts = hash.split('$')
  if (parts.length !== 4 || parts[0] !== 'pbkdf2-sha256') return 'mismatch'
  const iter = Number(parts[1])
  if (!Number.isInteger(iter) || iter <= 0) return 'mismatch'
  if (iter > MAX_WORKERS_PBKDF2_ITER) return 'iterations_too_high'
  try {
    const salt = base64Decode(padBase64(parts[2]))
    const want = base64Decode(padBase64(parts[3]))
    const got = await derivePBKDF2(password, salt, iter, want.length)
    return constantTimeEqual(got, want) ? 'match' : 'mismatch'
  } catch {
    return 'mismatch'
  }
}

function padBase64(raw: string): string {
  let s = raw
  while (s.length % 4 !== 0) s += '='
  return s
}

async function derivePBKDF2(password: string, salt: Uint8Array, iterations: number, keyLen: number): Promise<Uint8Array> {
  const baseKey = await crypto.subtle.importKey('raw', encoder.encode(password), 'PBKDF2', false, ['deriveBits'])
  const bits = await crypto.subtle.deriveBits(
    { name: 'PBKDF2', hash: 'SHA-256', salt: toBufferSource(salt), iterations },
    baseKey,
    keyLen * 8,
  )
  return new Uint8Array(bits)
}

// --- Access Grant format matching Go internal/server/handlers/product_access.go ---
export interface AccessGrant {
  productID: string
  source: string
  version: number
  expiresUnix: number
}

export async function signAccessGrant(key: Uint8Array, g: AccessGrant): Promise<string> {
  const payload = `${g.productID}.${g.source}.${g.version}.${g.expiresUnix}`
  const cryptoKey = await getCachedHmacCryptoKey(key)
  const sig = await signWithHmacCryptoKey(cryptoKey, payload)
  return `${payload}.${base64UrlEncode(sig)}`
}

export async function parseAccessGrant(key: Uint8Array, raw: string, nowUnixSec: number): Promise<AccessGrant | null> {
  const parts = raw.split('.')
  if (parts.length !== 5) return null
  const version = Number(parts[2])
  const expiresUnix = Number(parts[3])
  if (!Number.isInteger(version) || !Number.isInteger(expiresUnix)) return null
  if (nowUnixSec >= expiresUnix) return null
  const payload = `${parts[0]}.${parts[1]}.${version}.${expiresUnix}`
  const cryptoKey = await getCachedHmacCryptoKey(key)
  const expected = await signWithHmacCryptoKey(cryptoKey, payload)
  try {
    const provided = base64UrlDecode(parts[4])
    if (!constantTimeEqual(expected, provided)) return null
  } catch {
    return null
  }
  return { productID: parts[0], source: parts[1], version, expiresUnix }
}

// --- AWS SigV4 helpers for Cloudflare R2 S3-compatible API (region=auto) ---
function encodeRFC3986(str: string): string {
  return encodeURIComponent(str).replace(/[!'()*]/g, (c) => '%' + c.charCodeAt(0).toString(16).toUpperCase())
}

function encodeS3Path(pathname: string): string {
  return pathname
    .split('/')
    .map((seg) => encodeRFC3986(decodeURIComponent(seg)))
    .join('/')
}

function amzTimestamps(now: Date): { amzDate: string; dateStamp: string } {
  const iso = now.toISOString().replace(/[:-]|\.\d{3}/g, '')
  return { amzDate: iso, dateStamp: iso.slice(0, 8) }
}

async function deriveSigV4SigningCryptoKey(
  secretKey: string,
  dateStamp: string,
  region: string,
  service: string,
): Promise<CryptoKey> {
  const kDate = await hmacSha256Bytes(`AWS4${secretKey}`, dateStamp)
  const kRegion = await hmacSha256Bytes(kDate, region)
  const kService = await hmacSha256Bytes(kRegion, service)
  const kSigning = await hmacSha256Bytes(kService, 'aws4_request')
  return crypto.subtle.importKey('raw', toBufferSource(kSigning), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
}

function getSigV4SigningCryptoKey(
  secretKey: string,
  dateStamp: string,
  region: string,
  service: string,
): Promise<CryptoKey> {
  const cacheKey = `${sha256HexSync(secretKey)}|${dateStamp}|${region}|${service}`
  const hit = sigV4KeyCache.get(cacheKey)
  if (hit) return hit
  const p = deriveSigV4SigningCryptoKey(secretKey, dateStamp, region, service).catch((err) => {
    sigV4KeyCache.delete(cacheKey)
    throw err
  })
  setBoundedCache(sigV4KeyCache, cacheKey, p)
  return p
}

export interface R2S3Credentials {
  endpoint: string
  bucket: string
  accessKeyId: string
  secretAccessKey: string
  region?: string
}

export async function presignR2Url(
  creds: R2S3Credentials,
  method: 'GET' | 'PUT',
  objectKey: string,
  expiresSec: number,
  extraQuery?: Record<string, string>,
  now = new Date(),
): Promise<string> {
  const region = creds.region || 'auto'
  const base = creds.endpoint.replace(/\/+$/, '')
  const cleanKey = objectKey.replace(/^\/+/, '')
  const url = new URL(`${base}/${creds.bucket}/${cleanKey}`)
  const { amzDate, dateStamp } = amzTimestamps(now)
  const scope = `${dateStamp}/${region}/s3/aws4_request`

  const params: Array<[string, string]> = [
    ['X-Amz-Algorithm', 'AWS4-HMAC-SHA256'],
    ['X-Amz-Credential', `${creds.accessKeyId}/${scope}`],
    ['X-Amz-Date', amzDate],
    ['X-Amz-Expires', String(expiresSec)],
    ['X-Amz-SignedHeaders', 'host'],
  ]
  if (extraQuery) {
    for (const [k, v] of Object.entries(extraQuery)) {
      params.push([k, v])
    }
  }
  params.sort((a, b) => (a[0] === b[0] ? (a[1] < b[1] ? -1 : a[1] > b[1] ? 1 : 0) : a[0] < b[0] ? -1 : 1))

  const canonicalQuery = params.map(([k, v]) => `${encodeRFC3986(k)}=${encodeRFC3986(v)}`).join('&')
  const canonicalURI = encodeS3Path(url.pathname)
  const canonicalHeaders = `host:${url.host}\n`
  const canonicalRequest = [method, canonicalURI, canonicalQuery, canonicalHeaders, 'host', 'UNSIGNED-PAYLOAD'].join('\n')
  const stringToSign = ['AWS4-HMAC-SHA256', amzDate, scope, await sha256Hex(canonicalRequest)].join('\n')
  const signingKey = await getSigV4SigningCryptoKey(creds.secretAccessKey, dateStamp, region, 's3')
  const signature = bytesToHex(await signWithHmacCryptoKey(signingKey, stringToSign))

  url.search = `${canonicalQuery}&X-Amz-Signature=${signature}`
  return url.toString()
}

export async function presignR2MultipartUrls(
  creds: R2S3Credentials,
  objectKey: string,
  uploadId: string,
  partCount: number,
  expiresSec: number,
  now = new Date(),
): Promise<Array<{ number: number; url: string }>> {
  const region = creds.region || 'auto'
  const base = creds.endpoint.replace(/\/+$/, '')
  const cleanKey = objectKey.replace(/^\/+/, '')
  const baseUrl = new URL(`${base}/${creds.bucket}/${cleanKey}`)
  const originAndPath = `${baseUrl.origin}${baseUrl.pathname}`
  const { amzDate, dateStamp } = amzTimestamps(now)
  const scope = `${dateStamp}/${region}/s3/aws4_request`
  const canonicalURI = encodeS3Path(baseUrl.pathname)
  const canonicalHeaders = `host:${baseUrl.host}\n`
  const signingKey = await getSigV4SigningCryptoKey(creds.secretAccessKey, dateStamp, region, 's3')

  // In ASCII sort order:
  // 'X-Amz-Algorithm' < 'X-Amz-Credential' < 'X-Amz-Date' < 'X-Amz-Expires' < 'X-Amz-SignedHeaders' < 'partNumber' < 'uploadId'
  const fixedQueryPrefix =
    `X-Amz-Algorithm=AWS4-HMAC-SHA256` +
    `&X-Amz-Credential=${encodeRFC3986(`${creds.accessKeyId}/${scope}`)}` +
    `&X-Amz-Date=${encodeRFC3986(amzDate)}` +
    `&X-Amz-Expires=${encodeRFC3986(String(expiresSec))}` +
    `&X-Amz-SignedHeaders=host`
  const encodedUploadId = encodeRFC3986(uploadId)
  const reqPrefix = `PUT\n${canonicalURI}\n`
  const reqSuffix = `\n${canonicalHeaders}\nhost\nUNSIGNED-PAYLOAD`
  const stsPrefix = `AWS4-HMAC-SHA256\n${amzDate}\n${scope}\n`

  return Promise.all(
    Array.from({ length: partCount }, async (_, idx) => {
      const number = idx + 1
      const canonicalQuery = `${fixedQueryPrefix}&partNumber=${number}&uploadId=${encodedUploadId}`
      const canonicalRequest = `${reqPrefix}${canonicalQuery}${reqSuffix}`
      const stringToSign = `${stsPrefix}${await sha256Hex(canonicalRequest)}`
      const signature = bytesToHex(await signWithHmacCryptoKey(signingKey, stringToSign))
      return { number, url: `${originAndPath}?${canonicalQuery}&X-Amz-Signature=${signature}` }
    }),
  )
}

export async function signedR2Fetch(
  creds: R2S3Credentials,
  method: string,
  objectKey: string,
  options: {
    query?: Record<string, string>
    headers?: Record<string, string>
    body?: Uint8Array | string
    now?: Date
    signal?: AbortSignal
  } = {},
): Promise<Response> {
  const region = creds.region || 'auto'
  const now = options.now ?? new Date()
  const base = creds.endpoint.replace(/\/+$/, '')
  const cleanKey = objectKey.replace(/^\/+/, '')
  const url = new URL(`${base}/${creds.bucket}/${cleanKey}`)
  if (options.query) {
    for (const [k, v] of Object.entries(options.query)) {
      url.searchParams.set(k, v)
    }
  }
  const { amzDate, dateStamp } = amzTimestamps(now)
  const scope = `${dateStamp}/${region}/s3/aws4_request`
  const bodyBytes =
    options.body === undefined
      ? new Uint8Array(0)
      : typeof options.body === 'string'
        ? encoder.encode(options.body)
        : options.body
  const payloadHash = await sha256Hex(bodyBytes)

  const headerMap = new Map<string, string>()
  headerMap.set('host', url.host)
  headerMap.set('x-amz-date', amzDate)
  headerMap.set('x-amz-content-sha256', payloadHash)
  if (options.headers) {
    for (const [k, v] of Object.entries(options.headers)) {
      headerMap.set(k.toLowerCase(), v.trim())
    }
  }
  const sortedNames = Array.from(headerMap.keys()).sort()
  const canonicalHeaders = sortedNames.map((n) => `${n}:${headerMap.get(n)}\n`).join('')
  const signedHeaders = sortedNames.join(';')

  const qEntries = Array.from(url.searchParams.entries()).sort((a, b) =>
    a[0] === b[0] ? (a[1] < b[1] ? -1 : a[1] > b[1] ? 1 : 0) : a[0] < b[0] ? -1 : 1,
  )
  const canonicalQuery = qEntries.map(([k, v]) => `${encodeRFC3986(k)}=${encodeRFC3986(v)}`).join('&')
  const canonicalRequest = [
    method.toUpperCase(),
    encodeS3Path(url.pathname),
    canonicalQuery,
    canonicalHeaders,
    signedHeaders,
    payloadHash,
  ].join('\n')
  const stringToSign = ['AWS4-HMAC-SHA256', amzDate, scope, await sha256Hex(canonicalRequest)].join('\n')
  const signingKey = await getSigV4SigningCryptoKey(creds.secretAccessKey, dateStamp, region, 's3')
  const signature = bytesToHex(await signWithHmacCryptoKey(signingKey, stringToSign))

  const fetchHeaders = new Headers()
  for (const [k, v] of headerMap.entries()) {
    if (k !== 'host') fetchHeaders.set(k, v)
  }
  fetchHeaders.set(
    'Authorization',
    `AWS4-HMAC-SHA256 Credential=${creds.accessKeyId}/${scope}, SignedHeaders=${signedHeaders}, Signature=${signature}`,
  )
  return fetch(url.toString(), {
    method: method.toUpperCase(),
    headers: fetchHeaders,
    body: options.body === undefined ? undefined : toBufferSource(bodyBytes),
    signal: options.signal,
  })
}
