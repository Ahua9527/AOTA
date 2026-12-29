import {
  ACCESS_GRANT_KEY_NAME,
  FILE_GRANT_TTL_SEC,
  base64Decode,
  parseAccessGrant,
  presignR2Url,
  sha256Hex,
  signAccessGrant,
  type AccessGrant,
  type R2S3Credentials,
} from './crypto.ts'
import {
  clientIP,
  errResponse,
  isTruthy,
  okResponse,
  parseCSV,
  parseCookies,
  randomHex,
  requestScheme,
  xmlEscape,
  type D1Database,
  type D1PreparedStatement,
  type Env,
  type ExecutionContext,
  type R2Bucket,
  type SystemSettingsRow,
} from './env.ts'

export interface PublicDomains {
  primary: string
  downloadBase: string
}

export interface ProductRow {
  id: string
  slug: string
  name: string
  description: string
  icon_path: string
  icon_variant_id: string
  icon_custom: number
  published: number
  legacy_app_id: string | null
  created_at: string
  updated_at: string
  retain_releases: number
  access_mode: string
  password_hash: string
  access_version: number
}

export interface VariantRow {
  id: string
  product_id: string
  platform: string
  identifier: string
  display_name: string
  arch: string
  installer_type: string
  min_os: string
  published: number
  sort_order: number
  legacy_app_id: string | null
  created_at: string
  updated_at: string
}

export interface ReleaseRow {
  id: string
  app_id: string
  variant_id: string
  version: string
  build: number
  changelog: string
  min_os: string
  size_bytes: number
  sha256: string
  storage_path: string
  file_name: string
  file_ext: string
  mime_type: string
  notarized: number
  sparkle_ed_signature: string
  download_count: number
  channel: string
  device_family: string
  lan_only: number
  created_at: string
}

const PLATFORM_NAMES: Record<string, string> = {
  ios: 'iOS',
  android: 'Android',
  macos: 'macOS',
  windows: 'Windows',
  linux: 'Linux',
}

const VALID_PLATFORMS = new Set(['ios', 'android', 'macos', 'windows', 'linux'])

export async function loadSettings(env: Env): Promise<SystemSettingsRow | null> {
  return env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default').first<SystemSettingsRow>()
}

export function resolveR2Creds(env: Env, settings: SystemSettingsRow | null): R2S3Credentials | null {
  const endpoint = (env.R2_ENDPOINT || settings?.s3_endpoint || '').trim().replace(/\/+$/, '')
  const bucket = (env.R2_BUCKET || settings?.s3_bucket || '').trim()
  const accessKeyId = (env.R2_ACCESS_KEY_ID || settings?.s3_access_key || '').trim()
  const secretAccessKey = (env.R2_SECRET_ACCESS_KEY || settings?.s3_secret_key || '').trim()
  if (!endpoint || !bucket || !accessKeyId || !secretAccessKey) return null
  return { endpoint, bucket, accessKeyId, secretAccessKey, region: 'auto' }
}

export function resolvePublicDomains(env: Env, settings: SystemSettingsRow | null, req?: Request): PublicDomains {
  const scheme = req ? requestScheme(req) : 'https'
  const reqHost = req ? req.headers.get('Host') || '' : ''
  let primary = (env.PRIMARY_DOMAIN || '').trim()
  if (settings?.primary_domain && settings.primary_domain !== 'http://localhost:8000') {
    primary = settings.primary_domain.trim()
  }
  if (!primary) primary = reqHost ? `${scheme}://${reqHost}` : 'http://localhost:8000'

  let secondary: string[] = []
  if (settings?.secondary_domains && settings.secondary_domains !== '[]') {
    try {
      const parsed = JSON.parse(settings.secondary_domains)
      if (Array.isArray(parsed)) secondary = parsed.map((x) => String(x).trim()).filter(Boolean)
    } catch {
      secondary = []
    }
  }
  if (secondary.length === 0) secondary = parseCSV(env.SECONDARY_DOMAINS)

  const norm = (raw: string): string => {
    let r = raw.trim().replace(/\/+$/, '')
    if (!r.startsWith('http://') && !r.startsWith('https://')) r = `${scheme}://${r}`
    return r
  }
  const p = norm(primary)
  return { primary: p, downloadBase: secondary[0] ? norm(secondary[0]) : p }
}

export function productPathKey(p: Pick<ProductRow, 'id' | 'slug'>): string {
  return p.slug || p.id
}

export function productAccessMode(p: Pick<ProductRow, 'access_mode'>): string {
  return p.access_mode || 'public'
}

export function isPublicProduct(p: Pick<ProductRow, 'access_mode'>): boolean {
  return productAccessMode(p) === 'public'
}

export function productIconURL(p: Pick<ProductRow, 'id' | 'icon_path' | 'legacy_app_id'>, primary: string): string {
  if (p.icon_path) return `${primary}/icon/products/${p.id}`
  if (p.legacy_app_id) return `${primary}/icon/${p.legacy_app_id}`
  return ''
}

const R2_DELETE_CHUNK = 1000
const R2_FALLBACK_CONCURRENCY = 20
const CLEANUP_INSERT_CHUNK = 20

export async function deleteR2Keys(bucket: R2Bucket, rawKeys: string[]): Promise<{ failed: string[] }> {
  const keys = Array.from(new Set(rawKeys.filter(Boolean)))
  if (keys.length === 0) return { failed: [] }
  const failed: string[] = []
  for (let i = 0; i < keys.length; i += R2_DELETE_CHUNK) {
    const chunk = keys.slice(i, i + R2_DELETE_CHUNK)
    if (chunk.length === 1) {
      try {
        await bucket.delete(chunk[0])
      } catch {
        failed.push(chunk[0])
      }
      continue
    }
    try {
      await bucket.delete(chunk)
    } catch {
      // Fallback for mock buckets that only accept single strings or partial R2 failures.
      // Track every key whose individual delete still fails so callers can retain/enqueue retries.
      for (let j = 0; j < chunk.length; j += R2_FALLBACK_CONCURRENCY) {
        const slice = chunk.slice(j, j + R2_FALLBACK_CONCURRENCY)
        const settled = await Promise.allSettled(slice.map((k) => bucket.delete(k)))
        for (let idx = 0; idx < settled.length; idx++) {
          if (settled[idx].status === 'rejected') {
            failed.push(slice[idx])
          }
        }
      }
    }
  }
  return { failed }
}

export function buildCleanupTaskInsertStmts(
  env: Env,
  failedKeys: string[],
  settings?: SystemSettingsRow | null,
  nowISO = new Date().toISOString(),
): D1PreparedStatement[] {
  const keys = Array.from(new Set(failedKeys.filter(Boolean)))
  if (keys.length === 0) return []
  const endpoint = (env.R2_ENDPOINT || settings?.s3_endpoint || '').trim()
  const bucket = (env.R2_BUCKET || settings?.s3_bucket || '').trim()
  const stmts: D1PreparedStatement[] = []
  // 4 bind params per row * 20 rows = 80 params/stmt (safely under D1's 100-param limit).
  for (let i = 0; i < keys.length; i += CLEANUP_INSERT_CHUNK) {
    const chunk = keys.slice(i, i + CLEANUP_INSERT_CHUNK)
    const vals = chunk.map(() => '(?, ?, ?, ?)').join(', ')
    const args: unknown[] = []
    for (const k of chunk) {
      args.push(k, endpoint, bucket, nowISO)
    }
    stmts.push(
      env.DB.prepare(
        `INSERT OR IGNORE INTO object_cleanup_tasks (object_key, s3_endpoint, s3_bucket, created_at) VALUES ${vals}`,
      ).bind(...args),
    )
  }
  return stmts
}

export async function deleteR2KeysOrEnqueue(
  env: Env,
  rawKeys: string[],
  settings?: SystemSettingsRow | null,
): Promise<{ failed: string[] }> {
  const res = await deleteR2Keys(env.BUCKET, rawKeys)
  if (res.failed.length > 0) {
    const stmts = buildCleanupTaskInsertStmts(env, res.failed, settings)
    if (stmts.length > 0) {
      await env.DB.batch(stmts).catch(() => {})
    }
  }
  return res
}

export const GRANT_KEY_CACHE_TTL_MS = 60_000
const grantKeyCache = new WeakMap<D1Database, { promise: Promise<Uint8Array>; expiresAt: number }>()

export function clearGrantKeyCache(db: D1Database): void {
  grantKeyCache.delete(db)
}

export async function getOrCreateGrantKey(env: Env, nowMs = Date.now()): Promise<Uint8Array> {
  const cached = grantKeyCache.get(env.DB)
  if (cached && nowMs < cached.expiresAt) return cached.promise
  const entry = {
    expiresAt: nowMs + GRANT_KEY_CACHE_TTL_MS,
    promise: (async () => {
      const row = await env.DB.prepare('SELECT value FROM server_keys WHERE name = ? LIMIT 1')
        .bind(ACCESS_GRANT_KEY_NAME)
        .first<{ value: unknown }>()
      if (row?.value) {
        const bytes = toUint8Array(row.value)
        if (bytes.length > 0) return bytes
      }
      const fresh = new Uint8Array(32)
      crypto.getRandomValues(fresh)
      const [, savedRes] = await env.DB.batch<{ value: unknown }>([
        env.DB.prepare('INSERT OR IGNORE INTO server_keys (name, value) VALUES (?, ?)').bind(ACCESS_GRANT_KEY_NAME, fresh),
        env.DB.prepare('SELECT value FROM server_keys WHERE name = ? LIMIT 1').bind(ACCESS_GRANT_KEY_NAME),
      ])
      const saved = savedRes?.results?.[0]
      if (saved?.value) {
        const bytes = toUint8Array(saved.value)
        if (bytes.length > 0) return bytes
      }
      return fresh
    })().catch((err) => {
      if (grantKeyCache.get(env.DB) === entry) grantKeyCache.delete(env.DB)
      throw err
    }),
  }
  grantKeyCache.set(env.DB, entry)
  return entry.promise
}

function toUint8Array(val: unknown): Uint8Array {
  if (val instanceof Uint8Array) return val
  if (val instanceof ArrayBuffer) return new Uint8Array(val)
  if (Array.isArray(val)) return new Uint8Array(val as number[])
  if (typeof val === 'string') return base64Decode(val)
  return new Uint8Array(0)
}

export async function checkProductAccess(
  req: Request,
  env: Env,
  product: ProductRow,
  url: URL,
): Promise<{ allowed: boolean; grant: AccessGrant | null }> {
  if (isPublicProduct(product)) return { allowed: true, grant: null }
  const key = await getOrCreateGrantKey(env)
  const nowSec = Math.floor(Date.now() / 1000)
  const cookies = parseCookies(req.headers.get('Cookie'))
  const candidates = [cookies[`aota_access_${product.id}`] || '', url.searchParams.get('a') || '']
  for (const raw of candidates) {
    if (!raw) continue
    const g = await parseAccessGrant(key, raw, nowSec)
    if (!g || g.productID !== product.id) continue
    if (g.source === 'p') {
      if (productAccessMode(product) === 'password' && g.version === Number(product.access_version || 0)) {
        return { allowed: true, grant: g }
      }
    } else {
      const nowISO = new Date().toISOString()
      const link = await env.DB.prepare(
        'SELECT id FROM share_links WHERE id = ? AND product_id = ? AND expires_at > ? LIMIT 1',
      )
        .bind(g.source, product.id, nowISO)
        .first<{ id: string }>()
      if (link?.id) return { allowed: true, grant: g }
    }
  }
  return { allowed: false, grant: null }
}

async function fileGrantParam(env: Env, g: AccessGrant | null): Promise<string> {
  if (!g) return ''
  const key = await getOrCreateGrantKey(env)
  const limit = Math.floor(Date.now() / 1000) + FILE_GRANT_TTL_SEC
  return signAccessGrant(key, {
    ...g,
    expiresUnix: Math.min(g.expiresUnix, limit),
  })
}

function withQueryParam(link: string, name: string, value: string): string {
  if (!value) return link
  const sep = link.includes('?') ? '&' : '?'
  return `${link}${sep}${encodeURIComponent(name)}=${encodeURIComponent(value)}`
}

function buildReleaseActions(productKey: string, platform: string, domains: PublicDomains, releaseID: string, grant: string) {
  const download = withQueryParam(`${domains.downloadBase}/d/${releaseID}`, 'a', grant)
  const actions: Record<string, string> = {
    download,
    release_page: `${domains.primary}/products/${productKey}?r=${releaseID}`,
  }
  if (platform.toLowerCase() === 'ios') {
    const manifest = withQueryParam(`${domains.primary}/ios/${releaseID}/manifest.plist`, 'a', grant)
    actions.ios_manifest = manifest
    actions.ios_install = `itms-services://?action=download-manifest&url=${encodeURIComponent(manifest)}`
  }
  return actions
}

function filenamePart(s: string | null | undefined): string {
  return (s || '')
    .replace(/[^\p{L}\p{N}._-]+/gu, '-')
    .replace(/^[-.]+|[-.]+$/g, '')
}

function downloadFilename(p: ProductRow, v: VariantRow, r: ReleaseRow, ext: string): string {
  let name = filenamePart(p.name)
  if (/[^\x00-\x7f]/.test(name)) name = ''
  let version = filenamePart(r.version)
  if (r.build > 0) version += `(${r.build})`
  const parts = [name || filenamePart(p.slug), version, PLATFORM_NAMES[v.platform] || filenamePart(v.platform), filenamePart(v.arch)].filter(Boolean)
  return `${parts.join('-')}${ext}`
}

function safeContentDisposition(filename: string): string {
  const base = filename.split(/[\\/]/).pop()?.replace(/["\r\n]/g, '_') || 'download'
  return `attachment; filename="${base}"`
}

function isIOSManifestUA(ua: string): boolean {
  const low = ua.toLowerCase()
  return ['iphone', 'ipad', 'ipod', 'darwin', 'cfnetwork', 'appstored'].some((t) => low.includes(t))
}

function detectFileExt(name: string): string {
  const low = name.trim().toLowerCase()
  for (const ext of ['.tar.gz', '.appimage', '.ipa', '.apk', '.dmg', '.pkg', '.exe', '.msi', '.deb', '.rpm', '.zip']) {
    if (low.endsWith(ext)) return ext
  }
  const idx = low.lastIndexOf('.')
  return idx >= 0 ? low.slice(idx) : ''
}

function contentTypeForExt(ext: string): string {
  const map: Record<string, string> = {
    '.apk': 'application/vnd.android.package-archive',
    '.dmg': 'application/x-apple-diskimage',
    '.exe': 'application/vnd.microsoft.portable-executable',
    '.msi': 'application/x-msi',
    '.deb': 'application/vnd.debian.binary-package',
    '.rpm': 'application/x-rpm',
    '.tar.gz': 'application/gzip',
    '.zip': 'application/zip',
  }
  return map[ext.toLowerCase()] || 'application/octet-stream'
}

export interface RecordEventInput {
  type: string
  product_id?: string
  app_id?: string
  variant_id?: string
  release_id?: string
  session_id?: string
  device_id?: string
  status?: string
  error_code?: string
  duration_ms?: number
  ip?: string
  ua?: string
  extra?: string
}

export function prepareRecordEventStmt(env: Env, ev: RecordEventInput): D1PreparedStatement {
  const productID = (ev.product_id || '').slice(0, 64)
  const variantID = (ev.variant_id || '').slice(0, 64)
  const releaseID = (ev.release_id || '').slice(0, 64)
  const ts = new Date().toISOString()
  const type = ev.type.slice(0, 48)
  const appID = (ev.app_id || '').slice(0, 64)
  const sessionID = (ev.session_id || '').slice(0, 64)
  const deviceID = (ev.device_id || '').slice(0, 64)
  const status = (ev.status || '').slice(0, 24)
  const errorCode = (ev.error_code || '').slice(0, 64)
  const durationMs = Math.max(0, Math.floor(ev.duration_ms || 0))
  const ip = (ev.ip || '').slice(0, 64)
  const ua = (ev.ua || '').slice(0, 255)
  const extra = ev.extra || ''

  if (!productID && !variantID && releaseID) {
    return env.DB.prepare(
      `INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra)
       VALUES (?, ?, SUBSTR(COALESCE((SELECT v.product_id FROM releases r INNER JOIN variants v ON v.id = r.variant_id WHERE r.id = ? LIMIT 1), ''), 1, 64), ?, SUBSTR(COALESCE((SELECT variant_id FROM releases WHERE id = ? LIMIT 1), ''), 1, 64), ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
    ).bind(ts, type, releaseID, appID, releaseID, releaseID, sessionID, deviceID, status, errorCode, durationMs, ip, ua, extra)
  }
  if (!productID && variantID) {
    return env.DB.prepare(
      `INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra)
       VALUES (?, ?, SUBSTR(COALESCE((SELECT product_id FROM variants WHERE id = ? LIMIT 1), ''), 1, 64), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
    ).bind(ts, type, variantID, appID, variantID, releaseID, sessionID, deviceID, status, errorCode, durationMs, ip, ua, extra)
  }
  return env.DB.prepare(
    'INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
  ).bind(ts, type, productID, appID, variantID, releaseID, sessionID, deviceID, status, errorCode, durationMs, ip, ua, extra)
}

export async function recordEvent(env: Env, ev: RecordEventInput): Promise<void> {
  await prepareRecordEventStmt(env, ev).run()
}

async function serveSPAPage(req: Request, env: Env, assetPath: string): Promise<Response> {
  if (!env.ASSETS) {
    return new Response('frontend build missing', { status: 500 })
  }
  const target = new URL(assetPath, req.url)
  const resp = await env.ASSETS.fetch(new Request(target.toString(), { method: 'GET' }))
  if (!resp.ok) return new Response('frontend build missing', { status: 500 })
  return new Response(resp.body, {
    status: 200,
    headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-cache' },
  })
}

function normalizeETag(raw: string | undefined): string {
  if (!raw) return ''
  const trimmed = raw.trim()
  if (!trimmed) return ''
  return trimmed.startsWith('"') || trimmed.startsWith('W/"') ? trimmed : `"${trimmed}"`
}

function ifNoneMatchMatches(header: string, etag: string): boolean {
  if (!header || !etag) return false
  if (header.trim() === '*') return true
  return header.split(',').some((t) => t.trim() === etag)
}

async function serveIcon(req: Request, env: Env, key: string, byApp: boolean): Promise<Response> {
  const sql = byApp
    ? 'SELECT id, icon_path, published FROM apps WHERE id = ? LIMIT 1'
    : 'SELECT id, icon_path, published FROM products WHERE id = ? LIMIT 1'
  const row = await env.DB.prepare(sql).bind(key).first<{ id: string; icon_path: string; published: number }>()
  if (!row || !row.published) return new Response(null, { status: 404 })
  const rawPath = row.icon_path || `uploads/${row.id}/icon.png`
  const r2Key = rawPath.startsWith('s3://') ? rawPath.slice(5) : rawPath
  const ifNoneMatch = req.headers.get('If-None-Match') || ''
  const getOpts = ifNoneMatch
    ? ({ onlyIf: { etagDoesNotMatch: ifNoneMatch } } as Parameters<Env['BUCKET']['get']>[1])
    : undefined
  const obj = await env.BUCKET.get(r2Key, getOpts)
  if (!obj) return new Response(null, { status: 404 })

  const etag = normalizeETag(obj.httpEtag || obj.etag)
  const headers: Record<string, string> = {
    'Access-Control-Allow-Origin': '*',
    'X-Content-Type-Options': 'nosniff',
    'Cache-Control': 'public, no-cache',
    ...(etag ? { ETag: etag } : {}),
  }
  const body = (obj as { body?: ReadableStream<Uint8Array> | null }).body
  if ((!body && ifNoneMatch) || (etag && ifNoneMatchMatches(ifNoneMatch, etag))) {
    if (body) body.cancel().catch(() => {})
    return new Response(null, { status: 304, headers })
  }
  if (!body) return new Response(null, { status: 404 })
  return new Response(body, {
    status: 200,
    headers: { ...headers, 'Content-Type': obj.httpMetadata?.contentType || 'image/png' },
  })
}

async function handleProductDetail(req: Request, env: Env, url: URL, key: string): Promise<Response | null> {
  const [prodRes, settingsRes] = await env.DB.batch([
    env.DB.prepare('SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1').bind(key, key),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])
  const product = (prodRes?.results?.[0] as ProductRow | undefined) ?? null
  if (!product) return errResponse(404, 'NOT_FOUND', 'product not found')
  if (!product.published) return errResponse(404, 'NOT_PUBLISHED', 'product not published')

  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings, req)
  const access = await checkProductAccess(req, env, product, url)
  if (!access.allowed) {
    return errResponse(
      403,
      'ACCESS_REQUIRED',
      'this install page requires a password or a share link',
      { mode: productAccessMode(product), product: { name: product.name, icon_url: productIconURL(product, domains.primary) } },
      { 'Cache-Control': 'no-store' },
    )
  }
  const grantParam = await fileGrantParam(env, access.grant)

  const [varRes, relRes, profRes] = await env.DB.batch([
    env.DB.prepare(
      'SELECT * FROM variants WHERE product_id = ? AND published = 1 ORDER BY sort_order ASC, created_at ASC',
    ).bind(product.id),
    env.DB.prepare(
      'SELECT r.* FROM releases r INNER JOIN variants v ON v.id = r.variant_id WHERE v.product_id = ? AND v.published = 1 ORDER BY r.build DESC, r.created_at DESC',
    ).bind(product.id),
    env.DB.prepare(
      `SELECT pp.release_id, pp.uuid, pp.name, pp.team_id, pp.team_name,
              pp.app_id_name, pp.app_id_prefix, pp.bundle_id, pp.platform,
              pp.profile_type, pp.provisions_all_devices,
              pp.creation_date, pp.expiration_date,
              CASE WHEN json_valid(pp.provisioned_devices) AND json_type(pp.provisioned_devices) = 'array'
                   THEN json_array_length(pp.provisioned_devices)
                   ELSE NULL END AS device_count
       FROM provisioning_profiles pp
       INNER JOIN releases r ON r.id = pp.release_id
       INNER JOIN variants v ON v.id = r.variant_id
       WHERE v.product_id = ? AND v.published = 1`,
    ).bind(product.id),
  ])
  const variants = (varRes?.results ?? []) as unknown as VariantRow[]
  const byVariant = new Map<string, ReleaseRow[]>()
  for (const r of (relRes?.results ?? []) as unknown as ReleaseRow[]) {
    const list = byVariant.get(r.variant_id) ?? []
    list.push(r)
    byVariant.set(r.variant_id, list)
  }
  const profileMap = new Map<string, Record<string, unknown>>()
  for (const p of (profRes?.results ?? []) as Record<string, unknown>[]) {
    profileMap.set(String(p.release_id), formatProfile(p))
  }
  const pKey = productPathKey(product)
  const items = variants.map((v) => {
    const rels = byVariant.get(v.id) ?? []
    const relPayloads = rels.map((r) => {
      const item: Record<string, unknown> = {
        id: r.id,
        version: r.version,
        build: r.build,
        created_at: r.created_at,
        download_count: r.download_count,
        size_bytes: r.size_bytes,
        channel: r.channel,
        min_os: r.min_os,
        changelog: r.changelog,
        notarized: Boolean(r.notarized),
        sparkle_ed_signature: r.sparkle_ed_signature,
        device_family: r.device_family,
        actions: buildReleaseActions(pKey, v.platform, domains, r.id, grantParam),
      }
      if (r.lan_only) item.uploading = true
      const prof = profileMap.get(r.id)
      if (prof) item.provisioning_profile = prof
      return item
    })
    return {
      id: v.id,
      platform: v.platform,
      identifier: v.identifier,
      legacy_app_id: v.legacy_app_id,
      display_name: v.display_name,
      arch: v.arch,
      installer_type: v.installer_type,
      min_os: v.min_os,
      published: Boolean(v.published),
      latest_release: relPayloads[0] ?? null,
      releases: relPayloads,
    }
  })
  const headers: Record<string, string> = { 'Cache-Control': 'no-store' }
  return okResponse(
    {
      product: {
        id: product.id,
        slug: product.slug,
        name: product.name,
        description: product.description,
        icon_url: productIconURL(product, domains.primary),
        published: Boolean(product.published),
      },
      variants: items,
    },
    200,
    headers,
  )
}

function formatProfile(p: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = {
    uuid: p.uuid,
    name: p.name,
    team_id: p.team_id,
    team_name: p.team_name,
    app_id_name: p.app_id_name,
    app_id_prefix: p.app_id_prefix,
    bundle_id: p.bundle_id,
    platform: p.platform,
    profile_type: p.profile_type,
    provisions_all_devices: Boolean(p.provisions_all_devices),
    creation_date: p.creation_date,
    expiration_date: p.expiration_date,
  }
  if (typeof p.provisioned_devices === 'string' && p.provisioned_devices) {
    try {
      const devs = JSON.parse(p.provisioned_devices)
      if (Array.isArray(devs)) {
        out.provisioned_devices = devs
        out.device_count = devs.length
      }
    } catch {
      // ignore malformed JSON
    }
  } else if (typeof p.device_count === 'number' && Number.isFinite(p.device_count)) {
    out.device_count = p.device_count
  }
  return out
}

async function handleProductLatest(req: Request, env: Env, url: URL, key: string): Promise<Response> {
  const platform = (url.searchParams.get('platform') || '').trim().toLowerCase()
  if (!VALID_PLATFORMS.has(platform)) {
    return errResponse(400, 'BAD_REQUEST', 'platform must be ios, android, macos, windows, or linux')
  }
  const hasBuild = url.searchParams.has('build') && url.searchParams.get('build') !== ''
  const currentBuild = hasBuild ? Number(url.searchParams.get('build')) : 0
  if (hasBuild && !Number.isInteger(currentBuild)) {
    return errResponse(400, 'BAD_REQUEST', 'build must be an integer')
  }

  // Correlated per-variant top-1 lookup with unary `+r.lan_only = 0` defeats idx_releases_lan_only
  // planner poisoning and reads 1 row per matching variant via idx_releases_var_build_created.
  const rClauses = ['r.variant_id = v.id', '+r.lan_only = 0']
  const rArgs: unknown[] = []
  const channel = url.searchParams.get('channel')
  if (channel) {
    rClauses.push('r.channel = ?')
    rArgs.push(channel)
  }
  const vClauses = [
    'v.product_id = (SELECT id FROM products WHERE id = ? OR slug = ? LIMIT 1)',
    'v.published = 1',
    'v.platform = ?',
  ]
  const vArgs: unknown[] = [key, key, platform]
  const arch = url.searchParams.get('arch')
  if (arch) {
    vClauses.push('v.arch = ?')
    vArgs.push(arch)
  }

  const [prodRes, relRes, settingsRes] = await env.DB.batch([
    env.DB.prepare('SELECT id, slug, name, published, access_mode FROM products WHERE id = ? OR slug = ? LIMIT 1').bind(key, key),
    env.DB.prepare(
      `WITH top_r AS (
         SELECT v.arch AS variant_arch,
                (SELECT r.id FROM releases r WHERE ${rClauses.join(' AND ')} ORDER BY r.build DESC, r.created_at DESC LIMIT 1) AS rel_id
         FROM variants v
         WHERE ${vClauses.join(' AND ')}
       )
       SELECT r.*, tr.variant_arch
       FROM top_r tr
       INNER JOIN releases r ON r.id = tr.rel_id
       ORDER BY r.build DESC, r.created_at DESC
       LIMIT 1`,
    ).bind(...rArgs, ...vArgs),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])

  const product = (prodRes?.results?.[0] as ProductRow | undefined) ?? null
  if (!product || !product.published) return errResponse(404, 'NOT_FOUND', 'product not found')
  const row = (relRes?.results?.[0] as (ReleaseRow & { variant_arch: string }) | undefined) ?? null
  if (!row) return errResponse(404, 'NOT_FOUND', 'no matching release')

  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings, req)
  const data: Record<string, unknown> = {
    product: { id: product.id, slug: product.slug, name: product.name },
    platform,
    arch: row.variant_arch || '',
    version: row.version,
    build: row.build,
    channel: row.channel,
    changelog: row.changelog,
    min_os: row.min_os,
    size_bytes: row.size_bytes,
    sha256: row.sha256,
    created_at: row.created_at,
    page_url: `${domains.primary}/products/${productPathKey(product)}?r=${row.id}`,
  }
  if (isPublicProduct(product)) {
    data.download_url = `${domains.downloadBase}/d/${row.id}`
  }
  if (hasBuild) {
    data.update_available = row.build > currentBuild
  }
  return okResponse(data, 200, { 'Cache-Control': 'no-store' })
}

interface WorkersCacheStorage {
  default?: Cache
}

function getEdgeCache(): Cache | null {
  if (typeof caches === 'undefined') return null
  return (caches as unknown as WorkersCacheStorage).default ?? null
}

function stripInvalidXMLChars(s: string): string {
  let out = ''
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i)
    if ((code < 0x20 && code !== 0x09 && code !== 0x0a && code !== 0x0d) || code === 0xfffe || code === 0xffff) {
      continue
    }
    out += s[i]
  }
  return out
}

function escapeAppcastHTML(s: string): string {
  return s
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;')
}

export function wrapXMLCDATA(content: string): string {
  const safe = stripInvalidXMLChars(content).replaceAll(']]>', ']]]]><![CDATA[>')
  return `<![CDATA[${safe}]]>`
}

function parseAppcastHeading(line: string): { level: number; content: string } | null {
  let n = 0
  while (n < line.length && line[n] === '#') n++
  if (n < 1 || n > 6 || n >= line.length || (line[n] !== ' ' && line[n] !== '\t')) {
    return null
  }
  const content = line.slice(n).trim()
  if (!content) return null
  return { level: n, content }
}

function parseAppcastBullet(line: string): string | null {
  if (line.startsWith('-') || line.startsWith('*')) {
    if (line.length > 1 && (line[1] === ' ' || line[1] === '\t')) {
      const content = line.slice(1).trim()
      if (content) return content
    }
    return null
  }
  if (line.startsWith('•')) {
    const content = line.slice(1).trim()
    if (content) return content
    return null
  }
  return null
}

function parseAppcastOrderedItem(line: string): string | null {
  let i = 0
  while (i < line.length && line[i] >= '0' && line[i] <= '9') i++
  if (i === 0 || i > 9 || i + 1 >= line.length || line[i] !== '.' || (line[i + 1] !== ' ' && line[i + 1] !== '\t')) {
    return null
  }
  const content = line.slice(i + 1).trim()
  return content || null
}

function formatAppcastCodeOnly(s: string): string {
  let out = ''
  for (let i = 0; i < s.length; ) {
    if (s[i] === '`') {
      const end = s.indexOf('`', i + 1)
      if (end === i + 1) {
        out += '``'
        i += 2
        continue
      }
      if (end > i + 1) {
        out += `<code>${s.slice(i + 1, end)}</code>`
        i = end + 1
        continue
      }
    }
    out += s[i]
    i++
  }
  return out
}

function formatAppcastInline(s: string): string {
  let out = ''
  for (let i = 0; i < s.length; ) {
    if (s[i] === '`') {
      const end = s.indexOf('`', i + 1)
      if (end === i + 1) {
        out += '``'
        i += 2
        continue
      }
      if (end > i + 1) {
        out += `<code>${s.slice(i + 1, end)}</code>`
        i = end + 1
        continue
      }
    }
    if (i + 1 < s.length && s[i] === '*' && s[i + 1] === '*') {
      let k = i + 2
      let closeIdx = -1
      while (k < s.length) {
        if (s[k] === '`') {
          const codeEnd = s.indexOf('`', k + 1)
          if (codeEnd === k + 1) {
            k += 2
            continue
          }
          if (codeEnd > k + 1) {
            k = codeEnd + 1
            continue
          }
        }
        if (k + 1 < s.length && s[k] === '*' && s[k + 1] === '*') {
          closeIdx = k
          break
        }
        k++
      }
      if (closeIdx >= i + 2) {
        if (s.slice(i + 2, closeIdx).trim() !== '') {
          out += `<strong>${formatAppcastCodeOnly(s.slice(i + 2, closeIdx))}</strong>`
        } else {
          out += s.slice(i, closeIdx + 2)
        }
        i = closeIdx + 2
        continue
      }
      out += '**'
      i += 2
      continue
    }
    out += s[i]
    i++
  }
  return out
}

export function renderAppcastChangelogHTML(raw: string | null | undefined): string {
  if (!raw) return ''
  const normalized = stripInvalidXMLChars(raw.replaceAll('\r\n', '\n').replaceAll('\r', '\n'))
  if (!normalized.trim()) return ''

  const escaped = escapeAppcastHTML(normalized)
  const lines = escaped.split('\n')

  const blocks: string[] = []
  let paraLines: string[] = []
  let listItems: string[] = []
  let listTag: '' | 'ul' | 'ol' = ''

  const flushPara = () => {
    if (paraLines.length === 0) return
    blocks.push(`<p>${paraLines.join('<br/>')}</p>`)
    paraLines = []
  }
  const flushList = () => {
    if (listItems.length === 0 || !listTag) {
      listTag = ''
      return
    }
    blocks.push(`<${listTag}>${listItems.map((item) => `<li>${item}</li>`).join('')}</${listTag}>`)
    listItems = []
    listTag = ''
  }

  for (const line of lines) {
    const trimmed = line.trim()
    if (!trimmed) {
      flushPara()
      flushList()
      continue
    }
    const heading = parseAppcastHeading(trimmed)
    if (heading) {
      flushPara()
      flushList()
      const tag = heading.level <= 2 ? 'h3' : 'h4'
      blocks.push(`<${tag}>${formatAppcastInline(heading.content)}</${tag}>`)
      continue
    }
    const bullet = parseAppcastBullet(trimmed)
    if (bullet !== null) {
      flushPara()
      if (listTag && listTag !== 'ul') flushList()
      listTag = 'ul'
      listItems.push(formatAppcastInline(bullet))
      continue
    }
    const ordered = parseAppcastOrderedItem(trimmed)
    if (ordered !== null) {
      flushPara()
      if (listTag && listTag !== 'ol') flushList()
      listTag = 'ol'
      listItems.push(formatAppcastInline(ordered))
      continue
    }
    flushList()
    paraLines.push(formatAppcastInline(trimmed))
  }
  flushPara()
  flushList()

  return blocks.join('\n')
}

async function handleAppcast(req: Request, env: Env, ctx: ExecutionContext, url: URL, key: string): Promise<Response> {
  const limitRaw = (url.searchParams.get('limit') || '').trim()
  const limit = limitRaw ? Number(limitRaw) : 20
  if (!Number.isInteger(limit) || limit < 1 || limit > 100) {
    return errResponse(400, 'BAD_REQUEST', 'limit must be an integer from 1 to 100')
  }

  const edgeCache = getEdgeCache()
  let cacheKey: Request | null = null
  if (edgeCache) {
    const cacheURL = new URL(url.toString())
    cacheURL.protocol = `${requestScheme(req)}:`
    cacheKey = new Request(cacheURL.toString(), { method: 'GET' })
    const cached = await edgeCache.match(cacheKey).catch(() => undefined)
    if (cached) {
      const cachedETag = cached.headers.get('ETag') || ''
      if (cachedETag && ifNoneMatchMatches(req.headers.get('If-None-Match') || '', cachedETag)) {
        cached.body?.cancel().catch(() => {})
        return new Response(null, { status: 304, headers: cached.headers })
      }
      return cached
    }
  }

  const vClauses = [
    'v.product_id = (SELECT id FROM products WHERE id = ? OR slug = ? LIMIT 1)',
    "v.platform = 'macos'",
    'v.published = 1',
  ]
  const vArgs: unknown[] = [key, key]
  const variant = url.searchParams.get('variant')?.trim()
  if (variant) {
    vClauses.push('v.id = ?')
    vArgs.push(variant)
  }
  const arch = url.searchParams.get('arch')?.trim()
  if (arch) {
    vClauses.push('v.arch = ?')
    vArgs.push(arch)
  }

  // Unary `+r.lan_only = 0` defeats idx_releases_lan_only planner poisoning.
  const joinClauses = [...vClauses, '+r.lan_only = 0']
  const joinArgs: unknown[] = [...vArgs]
  if (variant) {
    joinClauses.push('r.variant_id = ?')
    joinArgs.push(variant)
  }
  const channel = url.searchParams.get('channel')?.trim()
  if (channel) {
    joinClauses.push('r.channel = ?')
    joinArgs.push(channel)
  }
  joinArgs.push(limit)

  const [prodRes, varExistsRes, relRes, settingsRes] = await env.DB.batch([
    env.DB.prepare('SELECT id, slug, name, description, published, access_mode FROM products WHERE id = ? OR slug = ? LIMIT 1').bind(
      key,
      key,
    ),
    env.DB.prepare(`SELECT 1 AS has_var FROM variants v WHERE ${vClauses.join(' AND ')} LIMIT 1`).bind(...vArgs),
    env.DB.prepare(
      `SELECT r.*, v.arch AS _v_arch, v.installer_type AS _v_installer_type
       FROM variants v
       INNER JOIN releases r ON r.variant_id = v.id
       WHERE ${joinClauses.join(' AND ')}
       ORDER BY r.build DESC, r.created_at DESC, r.id DESC
       LIMIT ?`,
    ).bind(...joinArgs),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])

  const product = (prodRes?.results?.[0] as ProductRow | undefined) ?? null
  if (!product || !product.published || !isPublicProduct(product)) {
    return errResponse(404, 'NOT_FOUND', 'product not found')
  }
  if (!varExistsRes?.results?.length) {
    return errResponse(404, 'NOT_FOUND', 'no matching macOS variant')
  }

  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings, req)
  const pKey = productPathKey(product)
  const feedURL = `${domains.primary}/sparkle/${pKey}/appcast.xml${url.search}`

  type AppcastReleaseRow = ReleaseRow & { _v_arch: string; _v_installer_type: string }
  const itemsXML = ((relRes?.results ?? []) as unknown as AppcastReleaseRow[]).map((r) => {
    const version = r.version || (r.build > 0 ? String(r.build) : '')
    const machineVer = r.build > 0 ? String(r.build) : version
    const dl = `${domains.downloadBase}/d/${r.id}`
    const attrs = [
      `url="${xmlEscape(dl)}"`,
      `length="${r.size_bytes}"`,
      `type="${xmlEscape(r.mime_type || 'application/octet-stream')}"`,
      r.sparkle_ed_signature ? `sparkle:edSignature="${xmlEscape(r.sparkle_ed_signature)}"` : '',
      `sparkle:version="${xmlEscape(machineVer)}"`,
      `sparkle:shortVersionString="${xmlEscape(version)}"`,
      r.file_ext?.toLowerCase() === '.pkg' || r._v_installer_type?.toLowerCase() === 'pkg'
        ? 'sparkle:installationType="package"'
        : '',
    ]
      .filter(Boolean)
      .join(' ')
    const pubDate = new Date(r.created_at).toUTCString()
    const descHTML = renderAppcastChangelogHTML(r.changelog)
    return [
      '    <item>',
      `      <title>${xmlEscape(r.version || `Version ${version}`)}</title>`,
      `      <link>${xmlEscape(`${domains.primary}/products/${pKey}?r=${r.id}&variant=${r.variant_id}`)}</link>`,
      descHTML ? `      <description>${wrapXMLCDATA(descHTML)}</description>` : '',
      `      <pubDate>${xmlEscape(pubDate)}</pubDate>`,
      `      <sparkle:version>${xmlEscape(machineVer)}</sparkle:version>`,
      version ? `      <sparkle:shortVersionString>${xmlEscape(version)}</sparkle:shortVersionString>` : '',
      r.min_os ? `      <sparkle:minimumSystemVersion>${xmlEscape(r.min_os)}</sparkle:minimumSystemVersion>` : '',
      r.channel ? `      <sparkle:channel>${xmlEscape(r.channel)}</sparkle:channel>` : '',
      r._v_arch === 'arm64' ? '      <sparkle:hardwareRequirements>arm64</sparkle:hardwareRequirements>' : '',
      `      <enclosure ${attrs} />`,
      '    </item>',
    ]
      .filter(Boolean)
      .join('\n')
  })

  const xml =
    `<?xml version="1.0" encoding="UTF-8"?>\n` +
    `<rss version="2.0" xmlns:sparkle="http://www.andymatuschak.org/xml-namespaces/sparkle" xmlns:dc="http://purl.org/dc/elements/1.1/">\n` +
    `  <channel>\n` +
    `    <title>${xmlEscape(product.name)}</title>\n` +
    `    <link>${xmlEscape(feedURL)}</link>\n` +
    `    <description>${xmlEscape(product.description || '')}</description>\n` +
    `    <language>en-us</language>\n` +
    itemsXML.join('\n') +
    (itemsXML.length ? '\n' : '') +
    `  </channel>\n</rss>`
  const etag = `"${await sha256Hex(xml)}"`
  const headers = {
    'Content-Type': 'application/rss+xml; charset=utf-8',
    'Cache-Control': 'public, max-age=60, must-revalidate',
    ETag: etag,
  }
  const fullResp = new Response(xml, { status: 200, headers })
  if (edgeCache && cacheKey) {
    ctx.waitUntil(edgeCache.put(cacheKey, fullResp.clone()).catch(() => {}))
  }
  if (ifNoneMatchMatches(req.headers.get('If-None-Match') || '', etag)) {
    return new Response(null, { status: 304, headers })
  }
  return fullResp
}

interface JoinedReleaseVariantProduct extends ReleaseRow {
  _v_id: string | null
  _v_product_id: string | null
  _v_platform: string | null
  _v_identifier: string | null
  _v_display_name: string | null
  _v_arch: string | null
  _v_installer_type: string | null
  _v_min_os: string | null
  _v_published: number | null
  _v_sort_order: number | null
  _v_legacy_app_id: string | null
  _v_created_at: string | null
  _v_updated_at: string | null
  _p_id: string | null
  _p_slug: string | null
  _p_name: string | null
  _p_description: string | null
  _p_icon_path: string | null
  _p_icon_variant_id: string | null
  _p_icon_custom: number | null
  _p_published: number | null
  _p_legacy_app_id: string | null
  _p_created_at: string | null
  _p_updated_at: string | null
  _p_retain_releases: number | null
  _p_access_mode: string | null
  _p_password_hash: string | null
  _p_access_version: number | null
  _pp_bundle_id?: string | null
}

function unpackVariant(row: JoinedReleaseVariantProduct): VariantRow | null {
  if (!row._v_id) return null
  return {
    id: row._v_id,
    product_id: row._v_product_id || '',
    platform: row._v_platform || '',
    identifier: row._v_identifier || '',
    display_name: row._v_display_name || '',
    arch: row._v_arch || '',
    installer_type: row._v_installer_type || '',
    min_os: row._v_min_os || '',
    published: Number(row._v_published || 0),
    sort_order: Number(row._v_sort_order || 0),
    legacy_app_id: row._v_legacy_app_id ?? null,
    created_at: row._v_created_at || '',
    updated_at: row._v_updated_at || '',
  }
}

function unpackProduct(row: JoinedReleaseVariantProduct): ProductRow | null {
  if (!row._p_id) return null
  return {
    id: row._p_id,
    slug: row._p_slug || '',
    name: row._p_name || '',
    description: row._p_description || '',
    icon_path: row._p_icon_path || '',
    icon_variant_id: row._p_icon_variant_id || '',
    icon_custom: Number(row._p_icon_custom || 0),
    published: Number(row._p_published || 0),
    legacy_app_id: row._p_legacy_app_id ?? null,
    created_at: row._p_created_at || '',
    updated_at: row._p_updated_at || '',
    retain_releases: Number(row._p_retain_releases || 0),
    access_mode: row._p_access_mode || 'public',
    password_hash: row._p_password_hash || '',
    access_version: Number(row._p_access_version || 0),
  }
}

const JOIN_RELEASE_COLS = `
  r.*,
  v.id AS _v_id, v.product_id AS _v_product_id, v.platform AS _v_platform,
  v.identifier AS _v_identifier, v.display_name AS _v_display_name, v.arch AS _v_arch,
  v.installer_type AS _v_installer_type, v.min_os AS _v_min_os, v.published AS _v_published,
  v.sort_order AS _v_sort_order, v.legacy_app_id AS _v_legacy_app_id,
  v.created_at AS _v_created_at, v.updated_at AS _v_updated_at,
  p.id AS _p_id, p.slug AS _p_slug, p.name AS _p_name, p.description AS _p_description,
  p.icon_path AS _p_icon_path, p.icon_variant_id AS _p_icon_variant_id, p.icon_custom AS _p_icon_custom,
  p.published AS _p_published, p.legacy_app_id AS _p_legacy_app_id,
  p.created_at AS _p_created_at, p.updated_at AS _p_updated_at,
  p.retain_releases AS _p_retain_releases, p.access_mode AS _p_access_mode,
  p.password_hash AS _p_password_hash, p.access_version AS _p_access_version
`

async function handleIOSManifest(req: Request, env: Env, ctx: ExecutionContext, url: URL, releaseID: string): Promise<Response> {
  const [relRes, settingsRes] = await env.DB.batch([
    env.DB.prepare(
      `SELECT ${JOIN_RELEASE_COLS}, pp.bundle_id AS _pp_bundle_id
       FROM releases r
       LEFT JOIN variants v ON v.id = r.variant_id
       LEFT JOIN products p ON p.id = v.product_id
       LEFT JOIN provisioning_profiles pp ON pp.release_id = r.id
       WHERE r.id = ?
       LIMIT 1`,
    ).bind(releaseID),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])
  const rel = (relRes?.results?.[0] as JoinedReleaseVariantProduct | undefined) ?? null
  if (!rel) return new Response('not found', { status: 404 })
  const v = unpackVariant(rel)
  if (!v) return new Response('app not found', { status: 404 })
  const p = unpackProduct(rel)
  if (!p || !p.published || !v.published) return new Response('variant not published', { status: 404 })
  if (v.platform.toLowerCase() !== 'ios') return new Response('not an ios release', { status: 404 })

  const ua = req.headers.get('User-Agent') || ''
  const sid = url.searchParams.get('sid') || ''
  if (!isIOSManifestUA(ua)) {
    ctx.waitUntil(
      recordEvent(env, {
        type: 'manifest.fetch',
        product_id: p.id,
        variant_id: v.id,
        release_id: rel.id,
        session_id: sid,
        status: 'failed',
        error_code: 'NON_IOS_UA',
        ip: clientIP(req),
        ua,
      }),
    )
    return new Response('This app is only available on iOS devices', { status: 403 })
  }

  let grantParam = ''
  if (!isPublicProduct(p)) {
    const access = await checkProductAccess(req, env, p, url)
    if (!access.allowed) {
      ctx.waitUntil(
        recordEvent(env, {
          type: 'manifest.fetch',
          product_id: p.id,
          variant_id: v.id,
          release_id: rel.id,
          session_id: sid,
          status: 'failed',
          error_code: 'ACCESS_DENIED',
          ip: clientIP(req),
          ua,
        }),
      )
      return new Response('Open the install page to install this app', { status: 403 })
    }
    grantParam = await fileGrantParam(env, access.grant)
  }

  const bundleID = v.identifier || rel._pp_bundle_id || ''
  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings, req)
  let dl = `${domains.downloadBase}/d/${rel.id}`
  if (grantParam) dl = withQueryParam(dl, 'a', grantParam)
  if (sid) dl = withQueryParam(dl, 'sid', sid)

  const ver = rel.build > 0 && rel.version ? `${rel.version} (${rel.build})` : rel.version
  const plist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>items</key><array><dict><key>assets</key><array><dict><key>kind</key><string>software-package</string><key>url</key><string>${xmlEscape(dl)}</string></dict></array><key>metadata</key><dict><key>bundle-identifier</key><string>${xmlEscape(bundleID)}</string><key>bundle-version</key><string>${xmlEscape(ver)}</string><key>kind</key><string>software</string><key>title</key><string>${xmlEscape(p.name)}</string></dict></dict></array></dict></plist>`

  ctx.waitUntil(
    recordEvent(env, {
      type: 'manifest.fetch',
      product_id: p.id,
      variant_id: v.id,
      release_id: rel.id,
      session_id: sid,
      status: 'ok',
      ip: clientIP(req),
      ua,
      extra: JSON.stringify({ lan: false }),
    }),
  )
  return new Response(plist, {
    status: 200,
    headers: { 'Content-Type': 'application/xml', 'Cache-Control': 'private, no-store' },
  })
}

async function handleDownload(req: Request, env: Env, ctx: ExecutionContext, url: URL, releaseID: string): Promise<Response | null> {
  const [relRes, settingsRes] = await env.DB.batch([
    env.DB.prepare(
      `SELECT ${JOIN_RELEASE_COLS}
       FROM releases r
       LEFT JOIN variants v ON v.id = r.variant_id
       LEFT JOIN products p ON p.id = v.product_id
       WHERE r.id = ?
       LIMIT 1`,
    ).bind(releaseID),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])
  const rel = (relRes?.results?.[0] as JoinedReleaseVariantProduct | undefined) ?? null
  if (!rel) return errResponse(404, 'NOT_FOUND', 'release not found')
  const v = unpackVariant(rel)
  if (!v) return errResponse(404, 'NOT_FOUND', 'variant not found')
  const p = unpackProduct(rel)
  if (!p || !p.published || !v.published) return errResponse(404, 'NOT_FOUND', 'variant not published')

  const access = await checkProductAccess(req, env, p, url)
  if (!access.allowed) {
    return errResponse(403, 'ACCESS_REQUIRED', 'open the install page to get this file', undefined, { 'Cache-Control': 'no-store' })
  }
  if (rel.lan_only) {
    return errResponse(409, 'UPLOADING', 'this version is still uploading and can only be installed in the office for now')
  }
  if (!rel.storage_path.startsWith('s3://')) {
    return errResponse(404, 'NOT_FOUND', 'file is not stored in object storage')
  }
  const key = rel.storage_path.slice(5)
  const ext = rel.file_ext || detectFileExt(key)
  const filename = downloadFilename(p, v, rel, ext)
  const disposition = safeContentDisposition(filename)
  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const privateS3 = env.PRIVATE_S3 === undefined ? true : isTruthy(env.PRIVATE_S3)
  const sid = url.searchParams.get('sid') || ''
  const recordDL = (channel: string) => {
    ctx.waitUntil(
      env.DB.batch([
        env.DB.prepare('UPDATE releases SET download_count = download_count + 1 WHERE id = ?').bind(rel.id),
        prepareRecordEventStmt(env, {
          type: 'download',
          product_id: p.id,
          variant_id: v.id,
          release_id: rel.id,
          session_id: sid,
          status: 'ok',
          ip: clientIP(req),
          ua: req.headers.get('User-Agent') || '',
          extra: JSON.stringify({ channel, sha256: rel.sha256 }),
        }),
      ]),
    )
  }

  if (!privateS3 && settings?.s3_public_url) {
    recordDL('s3_public')
    return Response.redirect(`${settings.s3_public_url.replace(/\/+$/, '')}/${key}`, 302)
  }

  const r2Creds = resolveR2Creds(env, settings)
  if (r2Creds) {
    const signed = await presignR2Url(r2Creds, 'GET', key, 900, { 'response-content-disposition': disposition })
    recordDL('s3')
    return new Response(null, {
      status: 302,
      headers: {
        Location: signed,
        'Cache-Control': 'private, no-store',
        'Referrer-Policy': 'no-referrer',
      },
    })
  }

  // Fallback: stream directly from R2 binding with HTTP Range support.
  const rangeHeader = req.headers.get('Range')
  const rangeMatch = rangeHeader ? /^bytes=(\d+)-(\d*)$/.exec(rangeHeader.trim()) : null
  let obj = null
  let status = 200
  const headers: Record<string, string> = {
    'Content-Type': rel.mime_type || contentTypeForExt(ext),
    'Content-Disposition': disposition,
    'Cache-Control': 'private, no-store',
    'Accept-Ranges': 'bytes',
  }
  if (rangeMatch) {
    const head = await env.BUCKET.head(key)
    if (!head) return errResponse(404, 'NOT_FOUND', 'file missing')
    const start = Number(rangeMatch[1])
    const end = rangeMatch[2] ? Number(rangeMatch[2]) : undefined
    if (head.size === 0 || !Number.isInteger(start) || start >= head.size || (end !== undefined && (!Number.isInteger(end) || end < start))) {
      return new Response(null, {
        status: 416,
        headers: {
          'Content-Range': `bytes */${head.size}`,
          'Accept-Ranges': 'bytes',
          'Cache-Control': 'private, no-store',
        },
      })
    }
    const actualEnd = end !== undefined ? Math.min(end, head.size - 1) : head.size - 1
    const length = actualEnd - start + 1
    obj = await env.BUCKET.get(key, { range: { offset: start, length } })
    if (obj) {
      status = 206
      headers['Content-Range'] = `bytes ${start}-${actualEnd}/${head.size}`
      headers['Content-Length'] = String(length)
    }
  } else {
    obj = await env.BUCKET.get(key)
    if (obj) headers['Content-Length'] = String(obj.size)
  }
  if (!obj) return errResponse(404, 'NOT_FOUND', 'file missing')
  recordDL('r2_stream')
  return new Response(obj.body, { status, headers })
}

async function handlePostEvent(req: Request, env: Env): Promise<Response> {
  const raw = await req.text()
  if (raw.length > 64 * 1024) return errResponse(400, 'BAD_REQUEST', 'event payload too large')
  let body: Record<string, unknown>
  try {
    body = JSON.parse(raw) as Record<string, unknown>
  } catch {
    return errResponse(400, 'BAD_REQUEST', 'invalid event payload')
  }
  const evType = typeof body.type === 'string' ? body.type.trim().replace(/[^A-Za-z0-9._:-]/g, '').slice(0, 48) : ''
  const productID = typeof body.product_id === 'string' ? body.product_id : ''
  const appID = typeof body.app_id === 'string' ? body.app_id : ''
  const variantID = typeof body.variant_id === 'string' ? body.variant_id : ''
  const releaseID = typeof body.release_id === 'string' ? body.release_id : ''
  if (!evType || (!productID && !appID && !variantID && !releaseID)) {
    return errResponse(400, 'BAD_REQUEST', 'invalid event payload')
  }
  await recordEvent(env, {
    type: evType,
    product_id: productID,
    app_id: appID,
    variant_id: variantID,
    release_id: releaseID,
    session_id: typeof body.session_id === 'string' ? body.session_id : '',
    status: typeof body.status === 'string' ? body.status : '',
    error_code: typeof body.error_code === 'string' ? body.error_code : '',
    duration_ms: typeof body.duration_ms === 'number' ? body.duration_ms : 0,
    ip: clientIP(req),
    ua: req.headers.get('User-Agent') || '',
    extra: body.extra && typeof body.extra === 'object' ? JSON.stringify(body.extra) : '',
  })
  return new Response(JSON.stringify({ ok: true }), {
    status: 201,
    headers: { 'Content-Type': 'application/json; charset=utf-8' },
  })
}

async function handleLegacyAppDetail(req: Request, env: Env, appID: string): Promise<Response> {
  type LegacyAppRow = {
    id: string
    platform: string
    bundle_id: string
    application_id: string
    name: string
    icon_path: string
    published: number
    created_at: string
    _prod_access_mode: string | null
    _var_prod_access_mode: string | null
  }
  const [appRes, relRes, profRes, settingsRes] = await env.DB.batch([
    env.DB.prepare(
      `SELECT a.*, p1.access_mode AS _prod_access_mode, p2.access_mode AS _var_prod_access_mode
       FROM apps a
       LEFT JOIN products p1 ON p1.legacy_app_id = a.id
       LEFT JOIN variants v ON v.legacy_app_id = a.id
       LEFT JOIN products p2 ON p2.id = v.product_id
       WHERE a.id = ?
       LIMIT 1`,
    ).bind(appID),
    env.DB.prepare('SELECT * FROM releases WHERE app_id = ? ORDER BY build DESC, created_at DESC LIMIT 10').bind(appID),
    env.DB.prepare(
      `SELECT pp.release_id, pp.uuid, pp.name, pp.team_id, pp.team_name,
              pp.app_id_name, pp.app_id_prefix, pp.bundle_id, pp.platform,
              pp.profile_type, pp.provisions_all_devices,
              pp.creation_date, pp.expiration_date,
              CASE WHEN json_valid(pp.provisioned_devices) AND json_type(pp.provisioned_devices) = 'array'
                   THEN json_array_length(pp.provisioned_devices)
                   ELSE NULL END AS device_count
       FROM provisioning_profiles pp
       WHERE pp.release_id IN (
         SELECT id FROM releases WHERE app_id = ? ORDER BY build DESC, created_at DESC LIMIT 10
       )`,
    ).bind(appID),
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
  ])

  const app = (appRes?.results?.[0] as LegacyAppRow | undefined) ?? null
  if (!app || !app.published) return errResponse(404, 'NOT_FOUND', 'app not found')

  if (
    (app._prod_access_mode && app._prod_access_mode !== 'public') ||
    (app._var_prod_access_mode && app._var_prod_access_mode !== 'public')
  ) {
    return errResponse(403, 'ACCESS_REQUIRED', "this app's install page requires a password or a share link; use /api/products")
  }

  const rels = (relRes?.results ?? []) as unknown as ReleaseRow[]
  const profileMap = new Map<string, Record<string, unknown>>()
  if (app.platform.toLowerCase() === 'ios' && rels.length > 0) {
    for (const p of (profRes?.results ?? []) as Record<string, unknown>[]) {
      profileMap.set(String(p.release_id), formatProfile(p))
    }
  }
  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings, req)
  const legacyURLs = (relID: string) => {
    const mURL = `${domains.primary}/ios/${relID}/manifest.plist`
    return {
      download: `${domains.downloadBase}/d/${relID}`,
      ios_manifest: mURL,
      ios_install: `itms-services://?action=download-manifest&url=${encodeURIComponent(mURL)}`,
      release_page: `${domains.primary}/apps/${app.id}?r=${relID}`,
    }
  }
  const iconURL = app.icon_path ? `${domains.primary}/icon/${app.id}` : ''
  const selected = rels[0] ?? null
  const items = rels.map((r) => {
    const it: Record<string, unknown> = {
      id: r.id,
      version: r.version,
      build: r.build,
      created_at: r.created_at,
      download_count: r.download_count,
      channel: r.channel,
      min_os: r.min_os,
      changelog: r.changelog,
      urls: legacyURLs(r.id),
    }
    const prof = profileMap.get(r.id)
    if (prof) it.provisioning_profile = prof
    return it
  })
  return okResponse(
    {
      app: {
        id: app.id,
        name: app.name,
        platform: app.platform,
        bundle_id: app.bundle_id,
        application_id: app.application_id,
        icon_url: iconURL,
      },
      releases: items,
      urls: selected ? legacyURLs(selected.id) : {},
    },
    200,
    { 'Cache-Control': 'no-store' },
  )
}

export async function handlePublicRoute(
  req: Request,
  env: Env,
  ctx: ExecutionContext,
  url: URL,
): Promise<Response | null> {
  const { pathname } = url
  const method = req.method.toUpperCase()

  if (method === 'GET' && pathname === '/healthz') {
    try {
      await env.DB.prepare('SELECT 1').first()
      return okResponse({ status: 'ok', edge: true, mode: 'cloudflare' })
    } catch (err) {
      return errResponse(503, 'DB_DOWN', err instanceof Error ? err.message : 'database error')
    }
  }

  if (method === 'GET' && pathname === '/') {
    return Response.redirect(new URL('/admin', req.url).toString(), 302)
  }
  if (method === 'GET' && pathname === '/admin') {
    return serveSPAPage(req, env, '/_pages/admin.html')
  }
  if (method === 'GET' && pathname.startsWith('/products/')) {
    if (url.searchParams.has('udid_claim')) {
      return null // let standalone UDID claim handler or Cloud Run handle cookie exchange
    }
    return serveSPAPage(req, env, '/_pages/front.html')
  }
  if (method === 'GET' && pathname.startsWith('/apps/')) {
    const appID = decodeURIComponent(pathname.slice('/apps/'.length))
    const p = await env.DB.prepare(
      'SELECT p.id, p.slug FROM variants v INNER JOIN products p ON p.id = v.product_id WHERE v.legacy_app_id = ? AND v.published = 1 AND p.published = 1 LIMIT 1',
    )
      .bind(appID)
      .first<{ id: string; slug: string }>()
    if (!p) return new Response(null, { status: 404 })
    return Response.redirect(`${new URL(req.url).origin}/products/${productPathKey(p)}${url.search}`, 301)
  }

  if (method === 'GET' && pathname.startsWith('/icon/products/')) {
    const pid = decodeURIComponent(pathname.slice('/icon/products/'.length))
    return serveIcon(req, env, pid, false)
  }
  if (method === 'GET' && pathname.startsWith('/icon/')) {
    const aid = decodeURIComponent(pathname.slice('/icon/'.length))
    return serveIcon(req, env, aid, true)
  }

  let m: RegExpMatchArray | null
  if (method === 'GET' && (m = pathname.match(/^\/api\/apps\/([^/]+)$/))) {
    return handleLegacyAppDetail(req, env, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/api\/products\/slug\/([^/]+)$/))) {
    return handleProductDetail(req, env, url, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/api\/products\/([^/]+)\/latest$/))) {
    return handleProductLatest(req, env, url, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/api\/products\/([^/]+)$/))) {
    return handleProductDetail(req, env, url, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/sparkle\/([^/]+)\/appcast\.xml$/))) {
    return handleAppcast(req, env, ctx, url, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/ios\/([^/]+)\/manifest\.plist$/))) {
    return handleIOSManifest(req, env, ctx, url, decodeURIComponent(m[1]))
  }
  if (method === 'GET' && (m = pathname.match(/^\/d\/([^/]+)$/))) {
    return handleDownload(req, env, ctx, url, decodeURIComponent(m[1]))
  }
  if (method === 'POST' && pathname === '/events') {
    return handlePostEvent(req, env)
  }
  void randomHex
  return null
}
