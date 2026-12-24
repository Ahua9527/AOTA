export interface D1Meta {
  changes?: number
  last_row_id?: number
}

export interface D1Result<T = Record<string, unknown>> {
  results?: T[]
  success: boolean
  meta?: D1Meta
}

export interface D1PreparedStatement {
  bind(...values: unknown[]): D1PreparedStatement
  all<T = Record<string, unknown>>(): Promise<D1Result<T>>
  first<T = Record<string, unknown>>(colName?: string): Promise<T | null>
  raw<T = unknown[]>(): Promise<T[]>
  run<T = Record<string, unknown>>(): Promise<D1Result<T>>
}

export interface D1Database {
  prepare(query: string): D1PreparedStatement
  batch<T = Record<string, unknown>>(statements: D1PreparedStatement[]): Promise<D1Result<T>[]>
  exec(query: string): Promise<{ count: number; duration: number }>
}

export interface R2ObjectBody {
  body: ReadableStream<Uint8Array>
  size: number
  etag: string
  httpEtag?: string
  httpMetadata?: { contentType?: string; contentDisposition?: string; cacheControl?: string }
  arrayBuffer(): Promise<ArrayBuffer>
}

export interface R2Bucket {
  get(key: string, options?: { range?: { offset?: number; length?: number; suffix?: number } }): Promise<R2ObjectBody | null>
  put(
    key: string,
    value: ReadableStream<Uint8Array> | ArrayBuffer | ArrayBufferView | string | Blob,
    options?: { httpMetadata?: { contentType?: string; contentDisposition?: string; cacheControl?: string } },
  ): Promise<unknown>
  delete(keys: string | string[]): Promise<void>
  head(key: string): Promise<{ size: number; etag: string } | null>
}

export interface Fetcher {
  fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response>
}

export interface ExecutionContext {
  waitUntil(promise: Promise<unknown>): void
  passThroughOnException(): void
}

export interface ScheduledEvent {
  cron: string
  scheduledTime: number
}

export interface Env {
  DB: D1Database
  BUCKET: R2Bucket
  ASSETS?: Fetcher

  PRIMARY_DOMAIN?: string
  SECONDARY_DOMAINS?: string
  ORGANIZATION?: string
  BUNDLE_ID_PREFIX?: string
  PRIVATE_S3?: string

  COMPUTE_ORIGIN?: string
  ADMIN_TOKEN?: string
  D1_PROXY_SECRET?: string
  SERVERLESS_SECRET?: string
  EDGE_SECRET?: string
  SECRET_KEY?: string

  R2_ENDPOINT?: string
  R2_BUCKET?: string
  R2_ACCESS_KEY_ID?: string
  R2_SECRET_ACCESS_KEY?: string

  OFFICE_NETWORKS?: string
  LAN_CACHE_ORIGIN?: string
}

export interface SystemSettingsRow {
  id: string
  primary_domain: string
  secondary_domains: string
  organization: string
  updated_at: string
  storage_type: string
  upload_domain: string
  s3_endpoint: string
  s3_bucket: string
  s3_access_key: string
  s3_secret_key: string
  s3_public_url: string
  apple_key_id: string
  apple_issuer_id: string
  apple_private_key: string
  apple_team_id: string
  backup_enabled: number
  backup_interval_hours: number
  backup_keep: number
  last_backup_at: string | null
  last_backup_key: string
  last_backup_error: string
}

export function okResponse(data: unknown, status = 200, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify({ ok: true, data }), {
    status,
    headers: { 'Content-Type': 'application/json; charset=utf-8', ...headers },
  })
}

export function errResponse(status: number, code: string, message: string, extra?: Record<string, unknown>, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify({ ok: false, error: { code, message, ...extra } }), {
    status,
    headers: { 'Content-Type': 'application/json; charset=utf-8', ...headers },
  })
}

export function isTruthy(val: string | undefined): boolean {
  if (!val) return false
  const v = val.trim().toLowerCase()
  return v === '1' || v === 'true' || v === 'yes' || v === 'on'
}

export function randomHex(byteLen: number): string {
  const bytes = new Uint8Array(byteLen)
  crypto.getRandomValues(bytes)
  return bytesToHex(bytes)
}

export function bytesToHex(bytes: Uint8Array): string {
  let out = ''
  for (let i = 0; i < bytes.length; i++) {
    out += bytes[i].toString(16).padStart(2, '0')
  }
  return out
}

export function parseCSV(raw: string | undefined): string[] {
  if (!raw) return []
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter((s) => s.length > 0)
}

export function requestScheme(req: Request): 'http' | 'https' {
  const proto = req.headers.get('X-Forwarded-Proto')?.trim().toLowerCase()
  if (proto === 'https' || proto === 'http') return proto
  try {
    return new URL(req.url).protocol === 'https:' ? 'https' : 'http'
  } catch {
    return 'https'
  }
}

export function clientIP(req: Request): string {
  return (
    req.headers.get('CF-Connecting-IP')?.trim() ||
    req.headers.get('X-Forwarded-For')?.split(',')[0]?.trim() ||
    ''
  )
}

export function parseCookies(cookieHeader: string | null): Record<string, string> {
  const out: Record<string, string> = {}
  if (!cookieHeader) return out
  for (const part of cookieHeader.split(';')) {
    const idx = part.indexOf('=')
    if (idx <= 0) continue
    const k = part.slice(0, idx).trim()
    const v = part.slice(idx + 1).trim()
    out[k] = decodeURIComponent(v)
  }
  return out
}

export function parseIPv4(ip: string): number | null {
  const parts = ip.trim().split('.')
  if (parts.length !== 4) return null
  let num = 0
  for (const p of parts) {
    if (!/^\d{1,3}$/.test(p)) return null
    const n = Number(p)
    if (n < 0 || n > 255) return null
    num = ((num << 8) | n) >>> 0
  }
  return num
}

export function isOfficeIP(networksRaw: string | undefined, ip: string): boolean {
  const cidrs = parseCSV(networksRaw)
  if (cidrs.length === 0 || !ip) return false
  const addr = parseIPv4(ip)
  if (addr === null) return false
  for (const cidr of cidrs) {
    const [baseStr, prefixStr] = cidr.split('/')
    const base = parseIPv4(baseStr)
    const prefix = Number(prefixStr)
    if (base === null || !Number.isInteger(prefix) || prefix < 0 || prefix > 32) continue
    const mask = prefix === 0 ? 0 : (0xffffffff << (32 - prefix)) >>> 0
    if ((addr & mask) === (base & mask)) return true
  }
  return false
}

export function xmlEscape(s: string): string {
  return s
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&apos;')
}
