import { bytesToHex } from './env.ts'

const encoder = new TextEncoder()

export const MAX_WORKERS_PBKDF2_ITER = 100_000
export const ACCESS_GRANT_KEY_NAME = 'access-grant'
export const FILE_GRANT_TTL_SEC = 24 * 60 * 60
export const PASSWORD_GRANT_TTL_SEC = 30 * 24 * 60 * 60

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

export async function signBridgeRequest(
  secret: string,
  timestamp: string,
  method: string,
  path: string,
  body: Uint8Array,
): Promise<string> {
  const bodyHash = await sha256Hex(body)
  const payload = `${timestamp}\n${method.toUpperCase()}\n${path}\n${bodyHash}`
  return `sha256=${await hmacSha256Hex(secret, payload)}`
}

export async function verifyBridgeRequest(
  secret: string | undefined,
  timestamp: string | null,
  signature: string | null,
  method: string,
  path: string,
  body: Uint8Array,
  maxSkewSec = 300,
): Promise<boolean> {
  if (!secret || !timestamp || !signature) return false
  if (!/^\d+$/.test(timestamp)) return false
  const ts = Number(timestamp)
  const nowSec = Math.floor(Date.now() / 1000)
  if (!Number.isFinite(ts) || Math.abs(nowSec - ts) > maxSkewSec) return false
  const want = await signBridgeRequest(secret, timestamp, method, path, body)
  return constantTimeEqualString(want, signature.trim())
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
  const sig = await hmacSha256Bytes(key, payload)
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
  const expected = await hmacSha256Bytes(key, payload)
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

async function sigV4SigningKey(secretKey: string, dateStamp: string, region: string, service: string): Promise<Uint8Array> {
  const kDate = await hmacSha256Bytes(`AWS4${secretKey}`, dateStamp)
  const kRegion = await hmacSha256Bytes(kDate, region)
  const kService = await hmacSha256Bytes(kRegion, service)
  return hmacSha256Bytes(kService, 'aws4_request')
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
  const signingKey = await sigV4SigningKey(creds.secretAccessKey, dateStamp, region, 's3')
  const signature = await hmacSha256Hex(signingKey, stringToSign)

  url.search = `${canonicalQuery}&X-Amz-Signature=${signature}`
  return url.toString()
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
  const signingKey = await sigV4SigningKey(creds.secretAccessKey, dateStamp, region, 's3')
  const signature = await hmacSha256Hex(signingKey, stringToSign)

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
  })
}
