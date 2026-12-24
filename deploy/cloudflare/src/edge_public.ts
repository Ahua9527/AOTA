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
  isOfficeIP,
  isTruthy,
  okResponse,
  parseCSV,
  parseCookies,
  randomHex,
  requestScheme,
  xmlEscape,
  type Env,
  type ExecutionContext,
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

export async function getOrCreateGrantKey(env: Env): Promise<Uint8Array> {
  const row = await env.DB.prepare('SELECT value FROM server_keys WHERE name = ? LIMIT 1')
    .bind(ACCESS_GRANT_KEY_NAME)
    .first<{ value: unknown }>()
  if (row?.value) {
    return toUint8Array(row.value)
  }
  const fresh = new Uint8Array(32)
  crypto.getRandomValues(fresh)
  await env.DB.prepare('INSERT OR IGNORE INTO server_keys (name, value) VALUES (?, ?)')
    .bind(ACCESS_GRANT_KEY_NAME, fresh)
    .run()
  const saved = await env.DB.prepare('SELECT value FROM server_keys WHERE name = ? LIMIT 1')
    .bind(ACCESS_GRANT_KEY_NAME)
    .first<{ value: unknown }>()
  return saved?.value ? toUint8Array(saved.value) : fresh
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

export async function recordEvent(
  env: Env,
  ev: {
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
  },
): Promise<void> {
  let productID = (ev.product_id || '').slice(0, 64)
  let variantID = (ev.variant_id || '').slice(0, 64)
  const releaseID = (ev.release_id || '').slice(0, 64)
  if (!productID && !variantID && releaseID) {
    const rel = await env.DB.prepare('SELECT variant_id FROM releases WHERE id = ? LIMIT 1')
      .bind(releaseID)
      .first<{ variant_id: string }>()
    if (rel?.variant_id) variantID = rel.variant_id
  }
  if (!productID && variantID) {
    const v = await env.DB.prepare('SELECT product_id FROM variants WHERE id = ? LIMIT 1')
      .bind(variantID)
      .first<{ product_id: string }>()
    if (v?.product_id) productID = v.product_id
  }
  await env.DB.prepare(
    'INSERT INTO events (ts, type, product_id, app_id, variant_id, release_id, session_id, device_id, status, error_code, duration_ms, ip, ua, extra) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
  )
    .bind(
      new Date().toISOString(),
      ev.type.slice(0, 48),
      productID,
      (ev.app_id || '').slice(0, 64),
      variantID,
      releaseID,
      (ev.session_id || '').slice(0, 64),
      (ev.device_id || '').slice(0, 64),
      (ev.status || '').slice(0, 24),
      (ev.error_code || '').slice(0, 64),
      Math.max(0, Math.floor(ev.duration_ms || 0)),
      (ev.ip || '').slice(0, 64),
      (ev.ua || '').slice(0, 255),
      ev.extra || '',
    )
    .run()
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

async function serveIcon(req: Request, env: Env, key: string, byApp: boolean): Promise<Response> {
  const sql = byApp
    ? 'SELECT id, icon_path, published FROM apps WHERE id = ? LIMIT 1'
    : 'SELECT id, icon_path, published FROM products WHERE id = ? LIMIT 1'
  const row = await env.DB.prepare(sql).bind(key).first<{ id: string; icon_path: string; published: number }>()
  if (!row || !row.published) return new Response(null, { status: 404 })
  const rawPath = row.icon_path || `uploads/${row.id}/icon.png`
  const r2Key = rawPath.startsWith('s3://') ? rawPath.slice(5) : rawPath
  const obj = await env.BUCKET.get(r2Key)
  if (!obj) return new Response(null, { status: 404 })
  const data = new Uint8Array(await obj.arrayBuffer())
  const etag = `"${(await sha256Hex(data)).slice(0, 16)}"`
  const headers: Record<string, string> = {
    'Access-Control-Allow-Origin': '*',
    'X-Content-Type-Options': 'nosniff',
    'Cache-Control': 'public, no-cache',
    ETag: etag,
  }
  if (req.headers.get('If-None-Match') === etag) {
    return new Response(null, { status: 304, headers })
  }
  return new Response(data, {
    status: 200,
    headers: { ...headers, 'Content-Type': obj.httpMetadata?.contentType || 'image/png' },
  })
}

async function handleProductDetail(req: Request, env: Env, url: URL, key: string): Promise<Response | null> {
  if (env.LAN_CACHE_ORIGIN && env.COMPUTE_ORIGIN && isOfficeIP(env.OFFICE_NETWORKS, clientIP(req))) {
    return null
  }
  const product = await env.DB.prepare('SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1')
    .bind(key, key)
    .first<ProductRow>()
  if (!product) return errResponse(404, 'NOT_FOUND', 'product not found')
  if (!product.published) return errResponse(404, 'NOT_PUBLISHED', 'product not published')

  const settings = await loadSettings(env)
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
  const varRes = await env.DB.prepare(
    'SELECT * FROM variants WHERE product_id = ? AND published = 1 ORDER BY sort_order ASC, created_at ASC',
  )
    .bind(product.id)
    .all<VariantRow>()
  const variants = varRes.results ?? []
  const byVariant = new Map<string, ReleaseRow[]>()
  const profileMap = new Map<string, Record<string, unknown>>()
  if (variants.length > 0) {
    const vp = variants.map(() => '?').join(',')
    const relRes = await env.DB.prepare(
      `SELECT * FROM releases WHERE variant_id IN (${vp}) ORDER BY build DESC, created_at DESC`,
    )
      .bind(...variants.map((v) => v.id))
      .all<ReleaseRow>()
    const rels = relRes.results ?? []
    for (const r of rels) {
      const list = byVariant.get(r.variant_id) ?? []
      list.push(r)
      byVariant.set(r.variant_id, list)
    }
    if (rels.length > 0) {
      const rp = rels.map(() => '?').join(',')
      const profRes = await env.DB.prepare(`SELECT * FROM provisioning_profiles WHERE release_id IN (${rp})`)
        .bind(...rels.map((r) => r.id))
        .all<Record<string, unknown>>()
      for (const p of profRes.results ?? []) {
        profileMap.set(String(p.release_id), formatProfile(p))
      }
    }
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
  const product = await env.DB.prepare('SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1')
    .bind(key, key)
    .first<ProductRow>()
  if (!product || !product.published) return errResponse(404, 'NOT_FOUND', 'product not found')

  const clauses = ['v.product_id = ?', 'v.published = 1', 'v.platform = ?']
  const args: unknown[] = [product.id, platform]
  const arch = url.searchParams.get('arch')
  if (arch) {
    clauses.push('v.arch = ?')
    args.push(arch)
  }
  const channel = url.searchParams.get('channel')
  if (channel) {
    clauses.push('r.channel = ?')
    args.push(channel)
  }
  if (!env.LAN_CACHE_ORIGIN || !isOfficeIP(env.OFFICE_NETWORKS, clientIP(req))) {
    clauses.push('r.lan_only = 0')
  }
  const row = await env.DB.prepare(
    `SELECT r.*, v.arch AS variant_arch FROM releases r JOIN variants v ON v.id = r.variant_id WHERE ${clauses.join(' AND ')} ORDER BY r.build DESC, r.created_at DESC LIMIT 1`,
  )
    .bind(...args)
    .first<ReleaseRow & { variant_arch: string }>()
  if (!row) return errResponse(404, 'NOT_FOUND', 'no matching release')

  const domains = resolvePublicDomains(env, await loadSettings(env), req)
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

async function handleAppcast(req: Request, env: Env, url: URL, key: string): Promise<Response> {
  const limitRaw = (url.searchParams.get('limit') || '').trim()
  const limit = limitRaw ? Number(limitRaw) : 20
  if (!Number.isInteger(limit) || limit < 1 || limit > 100) {
    return errResponse(400, 'BAD_REQUEST', 'limit must be an integer from 1 to 100')
  }
  const product = await env.DB.prepare('SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1')
    .bind(key, key)
    .first<ProductRow>()
  if (!product || !product.published || !isPublicProduct(product)) {
    return errResponse(404, 'NOT_FOUND', 'product not found')
  }
  const vClauses = ['product_id = ?', 'platform = ?', 'published = 1']
  const vArgs: unknown[] = [product.id, 'macos']
  const variant = url.searchParams.get('variant')?.trim()
  if (variant) {
    vClauses.push('id = ?')
    vArgs.push(variant)
  }
  const arch = url.searchParams.get('arch')?.trim()
  if (arch) {
    vClauses.push('arch = ?')
    vArgs.push(arch)
  }
  const vRes = await env.DB.prepare(
    `SELECT * FROM variants WHERE ${vClauses.join(' AND ')} ORDER BY sort_order ASC, created_at ASC`,
  )
    .bind(...vArgs)
    .all<VariantRow>()
  const variants = vRes.results ?? []
  if (variants.length === 0) return errResponse(404, 'NOT_FOUND', 'no matching macOS variant')
  const vMap = new Map(variants.map((v) => [v.id, v]))
  const vp = variants.map(() => '?').join(',')
  const rClauses = [`variant_id IN (${vp})`, 'lan_only = 0']
  const rArgs: unknown[] = variants.map((v) => v.id)
  const channel = url.searchParams.get('channel')?.trim()
  if (channel) {
    rClauses.push('channel = ?')
    rArgs.push(channel)
  }
  rArgs.push(limit)
  const rRes = await env.DB.prepare(
    `SELECT * FROM releases WHERE ${rClauses.join(' AND ')} ORDER BY build DESC, created_at DESC, id DESC LIMIT ?`,
  )
    .bind(...rArgs)
    .all<ReleaseRow>()
  const domains = resolvePublicDomains(env, await loadSettings(env), req)
  const pKey = productPathKey(product)
  const feedURL = `${domains.primary}/sparkle/${pKey}/appcast.xml${url.search}`

  const itemsXML = (rRes.results ?? []).map((r) => {
    const v = vMap.get(r.variant_id)!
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
      r.file_ext?.toLowerCase() === '.pkg' || v.installer_type?.toLowerCase() === 'pkg'
        ? 'sparkle:installationType="package"'
        : '',
    ]
      .filter(Boolean)
      .join(' ')
    const pubDate = new Date(r.created_at).toUTCString()
    return [
      '    <item>',
      `      <title>${xmlEscape(r.version || `Version ${version}`)}</title>`,
      `      <link>${xmlEscape(`${domains.primary}/products/${pKey}?r=${r.id}&variant=${v.id}`)}</link>`,
      r.changelog ? `      <description>${xmlEscape(r.changelog)}</description>` : '',
      `      <pubDate>${xmlEscape(pubDate)}</pubDate>`,
      `      <sparkle:version>${xmlEscape(machineVer)}</sparkle:version>`,
      version ? `      <sparkle:shortVersionString>${xmlEscape(version)}</sparkle:shortVersionString>` : '',
      r.min_os ? `      <sparkle:minimumSystemVersion>${xmlEscape(r.min_os)}</sparkle:minimumSystemVersion>` : '',
      r.channel ? `      <sparkle:channel>${xmlEscape(r.channel)}</sparkle:channel>` : '',
      v.arch === 'arm64' ? '      <sparkle:hardwareRequirements>arm64</sparkle:hardwareRequirements>' : '',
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
  if (req.headers.get('If-None-Match') === etag) {
    return new Response(null, { status: 304, headers })
  }
  return new Response(xml, { status: 200, headers })
}

async function handleIOSManifest(req: Request, env: Env, ctx: ExecutionContext, url: URL, releaseID: string): Promise<Response> {
  const rel = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1').bind(releaseID).first<ReleaseRow>()
  if (!rel) return new Response('not found', { status: 404 })
  const v = await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1').bind(rel.variant_id).first<VariantRow>()
  if (!v) return new Response('app not found', { status: 404 })
  const p = await env.DB.prepare('SELECT * FROM products WHERE id = ? LIMIT 1').bind(v.product_id).first<ProductRow>()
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

  let bundleID = v.identifier
  if (!bundleID) {
    const prof = await env.DB.prepare('SELECT bundle_id FROM provisioning_profiles WHERE release_id = ? LIMIT 1')
      .bind(rel.id)
      .first<{ bundle_id: string }>()
    if (prof?.bundle_id) bundleID = prof.bundle_id
  }
  const domains = resolvePublicDomains(env, await loadSettings(env), req)
  let dl = `${domains.downloadBase}/d/${rel.id}`
  const lan = url.searchParams.get('lan') || ''
  const useLAN = Boolean(env.LAN_CACHE_ORIGIN && lan && lan.length <= 96 && lan !== 'probe')
  if (useLAN) dl = withQueryParam(dl, 'lan', lan)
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
      extra: JSON.stringify({ lan: useLAN }),
    }),
  )
  return new Response(plist, {
    status: 200,
    headers: { 'Content-Type': 'application/xml', 'Cache-Control': 'private, no-store' },
  })
}

async function handleDownload(req: Request, env: Env, ctx: ExecutionContext, url: URL, releaseID: string): Promise<Response | null> {
  // Forward office LAN cache probe/ticket requests to Cloud Run when configured.
  if (url.searchParams.get('lan') && env.LAN_CACHE_ORIGIN && env.COMPUTE_ORIGIN) {
    return null
  }
  const rel = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1').bind(releaseID).first<ReleaseRow>()
  if (!rel) return errResponse(404, 'NOT_FOUND', 'release not found')
  const v = await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1').bind(rel.variant_id).first<VariantRow>()
  if (!v) return errResponse(404, 'NOT_FOUND', 'variant not found')
  const p = await env.DB.prepare('SELECT * FROM products WHERE id = ? LIMIT 1').bind(v.product_id).first<ProductRow>()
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
  const settings = await loadSettings(env)
  const privateS3 = env.PRIVATE_S3 === undefined ? true : isTruthy(env.PRIVATE_S3)
  const sid = url.searchParams.get('sid') || ''
  const recordDL = (channel: string) => {
    ctx.waitUntil(
      Promise.all([
        env.DB.prepare('UPDATE releases SET download_count = download_count + 1 WHERE id = ?').bind(rel.id).run(),
        recordEvent(env, {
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
  const app = await env.DB.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1')
    .bind(appID)
    .first<{
      id: string
      platform: string
      bundle_id: string
      application_id: string
      name: string
      icon_path: string
      published: number
      created_at: string
    }>()
  if (!app || !app.published) return errResponse(404, 'NOT_FOUND', 'app not found')

  const prod = await env.DB.prepare('SELECT access_mode FROM products WHERE legacy_app_id = ? LIMIT 1')
    .bind(app.id)
    .first<{ access_mode: string }>()
  if (prod?.access_mode && prod.access_mode !== 'public') {
    return errResponse(403, 'ACCESS_REQUIRED', "this app's install page requires a password or a share link; use /api/products")
  }
  const variant = await env.DB.prepare('SELECT product_id FROM variants WHERE legacy_app_id = ? LIMIT 1')
    .bind(app.id)
    .first<{ product_id: string }>()
  if (variant?.product_id) {
    const vp = await env.DB.prepare('SELECT access_mode FROM products WHERE id = ? LIMIT 1')
      .bind(variant.product_id)
      .first<{ access_mode: string }>()
    if (vp?.access_mode && vp.access_mode !== 'public') {
      return errResponse(403, 'ACCESS_REQUIRED', "this app's install page requires a password or a share link; use /api/products")
    }
  }

  const relRes = await env.DB.prepare('SELECT * FROM releases WHERE app_id = ? ORDER BY build DESC, created_at DESC LIMIT 10')
    .bind(app.id)
    .all<ReleaseRow>()
  const rels = relRes.results ?? []
  const profileMap = new Map<string, Record<string, unknown>>()
  if (app.platform.toLowerCase() === 'ios' && rels.length > 0) {
    const rp = rels.map(() => '?').join(',')
    const profRes = await env.DB.prepare(`SELECT * FROM provisioning_profiles WHERE release_id IN (${rp})`)
      .bind(...rels.map((r) => r.id))
      .all<Record<string, unknown>>()
    for (const p of profRes.results ?? []) {
      profileMap.set(String(p.release_id), formatProfile(p))
    }
  }
  const domains = resolvePublicDomains(env, await loadSettings(env), req)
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
      return okResponse({ status: 'ok', edge: true, mode: env.COMPUTE_ORIGIN ? 'hybrid' : 'cloudflare-standalone' })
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
    const v = await env.DB.prepare('SELECT product_id, published FROM variants WHERE legacy_app_id = ? LIMIT 1')
      .bind(appID)
      .first<{ product_id: string; published: number }>()
    if (!v || !v.published) return new Response(null, { status: 404 })
    const p = await env.DB.prepare('SELECT id, slug, published FROM products WHERE id = ? LIMIT 1')
      .bind(v.product_id)
      .first<{ id: string; slug: string; published: number }>()
    if (!p || !p.published) return new Response(null, { status: 404 })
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
    return handleAppcast(req, env, url, decodeURIComponent(m[1]))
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
