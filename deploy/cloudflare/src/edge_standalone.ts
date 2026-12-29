import {
  PASSWORD_GRANT_TTL_SEC,
  base64Decode,
  checkAccessPasswordEdge,
  constantTimeEqualString,
  hashAccessPasswordEdge,
  presignR2MultipartUrls,
  sha256Hex,
  signAccessGrant,
  signedR2Fetch,
} from './crypto.ts'
import {
  deleteR2KeysOrEnqueue,
  getOrCreateGrantKey,
  isPublicProduct,
  loadSettings,
  productAccessMode,
  productPathKey,
  resolvePublicDomains,
  resolveR2Creds,
  type ProductRow,
  type ReleaseRow,
  type VariantRow,
} from './edge_public.ts'
import {
  clientIP,
  errResponse,
  okResponse,
  parseCookies,
  randomHex,
  requestScheme,
  xmlEscape,
  type D1PreparedStatement,
  type Env,
  type SystemSettingsRow,
} from './env.ts'
import { sendWebhook } from './webhooks.ts'

interface Principal {
  admin: boolean
  tokenID: string
  name: string
  products: Set<string>
}

const VALID_PLATFORMS = new Set(['ios', 'android', 'macos', 'windows', 'linux'])
const ALLOWED_EXTS: Record<string, string[]> = {
  ios: ['.ipa'],
  android: ['.apk'],
  macos: ['.dmg', '.pkg', '.zip'],
  windows: ['.exe', '.msi', '.zip'],
  linux: ['.appimage', '.deb', '.rpm', '.tar.gz', '.zip'],
}
const DIRECT_PART_SIZE = 16 * 1024 * 1024
const DIRECT_MAX_PARTS = 10000
const DIRECT_URL_TTL = 24 * 60 * 60

function computeRequired(feature: string): Response {
  return errResponse(
    501,
    'COMPUTE_BACKEND_REQUIRED',
    `${feature} requires the native Go aota-server (deploy on Google Cloud Run or Docker/VPS for native signing, package parsing, and MCP).`,
  )
}

async function authenticate(req: Request, env: Env): Promise<Principal | null> {
  const token = (req.headers.get('X-Auth-Token') || '').trim()
  if (!token) return null
  if (env.ADMIN_TOKEN && constantTimeEqualString(env.ADMIN_TOKEN, token)) {
    return { admin: true, tokenID: '', name: 'admin', products: new Set() }
  }
  if (!token.startsWith('ffp_')) return null
  const hash = await sha256Hex(token)
  const res = await env.DB.prepare(
    'SELECT t.id, t.name, atp.product_id FROM access_tokens t LEFT JOIN access_token_products atp ON atp.token_id = t.id WHERE t.token_hash = ?',
  )
    .bind(hash)
    .all<{ id: string; name: string; product_id: string | null }>()
  const rows = res.results ?? []
  if (rows.length === 0) return null
  const products = new Set<string>()
  for (const r of rows) {
    if (r.product_id) products.add(r.product_id)
  }
  return {
    admin: false,
    tokenID: rows[0].id,
    name: rows[0].name,
    products,
  }
}

function canAccessProduct(p: Principal, productID: string): boolean {
  return p.admin || p.products.has(productID)
}

function slugify(raw: string): string {
  return raw
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '') || 'product'
}

function detectExt(name: string): string {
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

function safeUploadName(raw: string, ext: string): string {
  const base = raw.replaceAll('\\', '/').split('/').pop() || `app${ext}`
  const stem = base.toLowerCase().endsWith(ext.toLowerCase()) ? base.slice(0, base.length - ext.length) : base
  const clean = stem.replace(/[^A-Za-z0-9._-]+/g, '_').replace(/\.{2,}/g, '_').replace(/^\.+|\.+$/g, '')
  return `${clean || 'app'}${ext}`
}

interface SparkleFeedStatus {
  public_available: boolean
  status: 'available' | 'access_restricted' | 'unpublished' | 'no_macos_variant'
  feed_url?: string
  reason?: string
}

function buildSparkleFeedStatus(p: ProductRow, hasAnyMacOS: boolean, hasPublishedMacOS: boolean): SparkleFeedStatus {
  const mode = productAccessMode(p)
  const feedPath = `/sparkle/${productPathKey(p)}/appcast.xml`
  if (!hasAnyMacOS) {
    return {
      public_available: false,
      status: 'no_macos_variant',
      reason: 'Product has no macOS variant; Sparkle appcast is only generated for macOS variants.',
    }
  }
  if (!p.published) {
    const reason =
      mode !== 'public'
        ? `Product is unpublished and access_mode is "${mode}"; public Sparkle appcast (${feedPath}) returns 404 until the product is published with access_mode "public". Use authenticated CLI (\`aota product inspect --json\` / \`aota release list --json\`) or MCP (\`aota_inspect_product\`) to inspect release versions, builds, and Sparkle EdDSA signatures.`
        : `Product is unpublished; public Sparkle appcast (${feedPath}) returns 404 until the product is published. Use authenticated CLI (\`aota product inspect --json\` / \`aota release list --json\`) or MCP (\`aota_inspect_product\`) to inspect release versions, builds, and Sparkle EdDSA signatures.`
    return {
      public_available: false,
      status: 'unpublished',
      reason,
    }
  }
  if (mode !== 'public') {
    return {
      public_available: false,
      status: 'access_restricted',
      reason: `Public Sparkle appcast (${feedPath}) returns 404 while access_mode is "${mode}" so protected artifacts and metadata are never exposed publicly. Use authenticated CLI (\`aota product inspect --json\` / \`aota release list --json\`) or MCP (\`aota_inspect_product\`) to inspect macOS versions, builds, and Sparkle EdDSA signatures.`,
    }
  }
  if (!hasPublishedMacOS) {
    return {
      public_available: false,
      status: 'no_macos_variant',
      reason: `No published macOS variant; public Sparkle appcast (${feedPath}) returns 404 until a macOS variant is published.`,
    }
  }
  return {
    public_available: true,
    status: 'available',
    feed_url: feedPath,
  }
}

function productSparkleFeedStatus(p: ProductRow, variants: VariantRow[]): SparkleFeedStatus {
  let hasAnyMacOS = false
  let hasPublishedMacOS = false
  for (const v of variants) {
    if (String(v.platform || '').toLowerCase() === 'macos') {
      hasAnyMacOS = true
      if (v.published) {
        hasPublishedMacOS = true
        break
      }
    }
  }
  return buildSparkleFeedStatus(p, hasAnyMacOS, hasPublishedMacOS)
}

function formatProduct(p: ProductRow): Record<string, unknown> {
  return {
    id: p.id,
    slug: p.slug,
    name: p.name,
    description: p.description || '',
    icon_url: p.icon_path ? `/icon/products/${p.id}` : '',
    icon_custom: Boolean(p.icon_custom),
    published: Boolean(p.published),
    retain_releases: Number(p.retain_releases || 0),
    created_at: p.created_at,
    updated_at: p.updated_at,
    access_mode: productAccessMode(p),
    password_set: Boolean(p.password_hash),
  }
}

function formatVariant(v: VariantRow): Record<string, unknown> {
  return {
    id: v.id,
    product_id: v.product_id,
    platform: v.platform,
    identifier: v.identifier || '',
    legacy_app_id: v.legacy_app_id,
    display_name: v.display_name || '',
    arch: v.arch || '',
    installer_type: v.installer_type || '',
    min_os: v.min_os || '',
    published: Boolean(v.published),
    sort_order: Number(v.sort_order || 0),
  }
}

function formatRelease(r: ReleaseRow): Record<string, unknown> {
  return {
    id: r.id,
    version: r.version || '',
    build: Number(r.build || 0),
    created_at: r.created_at,
    download_count: Number(r.download_count || 0),
    size_bytes: Number(r.size_bytes || 0),
    channel: r.channel || '',
    min_os: r.min_os || '',
    changelog: r.changelog || '',
    file_ext: r.file_ext || '',
    file_name: r.file_name || '',
    sha256: r.sha256 || '',
    sparkle_ed_signature: r.sparkle_ed_signature || '',
    lan_only: Boolean(r.lan_only),
  }
}

function normalizeSparkleEdSignature(raw: string): string | null {
  const trimmed = raw.trim()
  if (!trimmed) return ''
  try {
    const decoded = base64Decode(trimmed)
    return decoded.length === 64 ? trimmed : null
  } catch {
    return null
  }
}

function validReleaseLabel(v: string): boolean {
  if (Array.from(v).length > 64) return false
  for (let i = 0; i < v.length; i++) {
    const code = v.charCodeAt(i)
    if (code < 0x20 || code === 0x7f) return false
  }
  return true
}

function validDeviceName(name: string): boolean {
  if (!name || Array.from(name).length > 128) return false
  for (let i = 0; i < name.length; i++) {
    const code = name.charCodeAt(i)
    if (code < 0x20 || code === 0x7f) return false
  }
  return true
}

function safeCSVCell(val: string): string {
  let s = val
  if (s && ['=', '+', '-', '@', '\t', '\r'].includes(s[0])) {
    s = `'${s}`
  }
  if (/[",\r\n]/.test(s)) {
    return `"${s.replaceAll('"', '""')}"`
  }
  return s
}

function csvResponse(filename: string, header: string[], rows: string[][]): Response {
  const lines = [header.map(safeCSVCell).join(',')]
  for (const row of rows) {
    lines.push(row.map((c) => safeCSVCell(c ?? '')).join(','))
  }
  const safeName = filename.replace(/["\r\n]/g, '_')
  return new Response(lines.join('\r\n') + '\r\n', {
    status: 200,
    headers: {
      'Content-Type': 'text/csv; charset=utf-8',
      'Content-Disposition': `attachment; filename="${safeName}"`,
      'Cache-Control': 'no-store',
    },
  })
}

function formatDateTimeCSV(raw: unknown): string {
  if (!raw) return ''
  const s = String(raw)
  const ms = Date.parse(s)
  if (!Number.isFinite(ms)) return s
  const d = new Date(ms)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())} ${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}:${pad(d.getUTCSeconds())}`
}

function parseLimitOffset(url: URL, defLimit: number, maxLimit: number): { limit: number; offset: number } {
  let limit = defLimit
  let offset = 0
  const lRaw = url.searchParams.get('limit')
  if (lRaw) {
    const n = Number(lRaw)
    if (Number.isInteger(n) && n > 0 && n <= maxLimit) limit = n
  }
  const oRaw = url.searchParams.get('offset')
  if (oRaw) {
    const n = Number(oRaw)
    if (Number.isInteger(n) && n >= 0) offset = n
  }
  return { limit, offset }
}

function formatSettingsResponse(s: SystemSettingsRow): Record<string, unknown> {
  let sec: string[] = []
  if (s.secondary_domains) {
    try {
      const parsed = JSON.parse(s.secondary_domains)
      if (Array.isArray(parsed)) sec = parsed.map((x) => String(x))
    } catch {
      sec = []
    }
  }
  const intervalHours = Number(s.backup_interval_hours || 24)
  const keep = Number(s.backup_keep || 7)
  const out: Record<string, unknown> = {
    primary_domain: s.primary_domain || '',
    secondary_domains: sec,
    organization: s.organization || '',
    updated_at: s.updated_at || '',
    storage_type: s.storage_type || 'local',
    upload_domain: s.upload_domain || '',
    s3_configured: Boolean(s.s3_endpoint && s.s3_bucket && s.s3_access_key && s.s3_secret_key),
    s3_access_key_set: Boolean(s.s3_access_key),
    s3_endpoint: s.s3_endpoint || '',
    s3_bucket: s.s3_bucket || '',
    s3_public_url: s.s3_public_url || '',
    apple_configured: Boolean(s.apple_key_id && s.apple_issuer_id && s.apple_private_key),
    apple_private_key_set: Boolean(s.apple_private_key),
    apple_key_id: s.apple_key_id || '',
    apple_issuer_id: s.apple_issuer_id || '',
    apple_team_id: s.apple_team_id || '',
    backup_enabled: Boolean(s.backup_enabled),
    backup_interval_hours: intervalHours >= 1 && intervalHours <= 168 ? intervalHours : 24,
    backup_keep: keep >= 1 && keep <= 365 ? keep : 7,
  }
  if (s.last_backup_at) out.last_backup_at = s.last_backup_at
  if (s.last_backup_key) out.last_backup_key = s.last_backup_key
  if (s.last_backup_error) out.last_backup_error = s.last_backup_error
  return out
}

async function buildUploadResultPayload(
  req: Request,
  env: Env,
  p: ProductRow,
  v: VariantRow,
  rel: ReleaseRow,
  identifier?: string,
): Promise<Record<string, unknown>> {
  const domains = resolvePublicDomains(env, await loadSettings(env), req)
  const pKey = productPathKey(p)
  return {
    app: {
      id: v.legacy_app_id || '',
      name: p.name,
      platform: v.platform,
      bundle_id: identifier || v.identifier || '',
      product_id: p.id,
      variant_id: v.id,
    },
    release: formatRelease(rel),
    urls: {
      page: `${domains.primary}/products/${pKey}`,
      release_page: `${domains.primary}/products/${pKey}?r=${rel.id}`,
    },
  }
}

async function buildDirectUploadView(
  req: Request,
  env: Env,
  s: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  const status = String(s.status || '')
  const view: Record<string, unknown> = { id: String(s.id), status }
  if (status === 'failed') {
    view.error = {
      status: Number(s.error_status || 500),
      code: String(s.error_code || 'UPLOAD_FAILED'),
      message: String(s.error_message || ''),
    }
  } else if (status === 'done') {
    const rel = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1')
      .bind(String(s.release_id))
      .first<ReleaseRow>()
    const v = rel
      ? await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1').bind(rel.variant_id).first<VariantRow>()
      : null
    const p = v ? await findProduct(env, v.product_id) : null
    if (rel && v && p) {
      view.result = await buildUploadResultPayload(req, env, p, v, rel, String(s.identifier || ''))
    }
  }
  return view
}

const D1_IN_CHUNK = 80
const D1_PAIR_CHUNK = 40

async function formatTokenItems(
  env: Env,
  rows: Array<{ id: string; name: string; token_prefix: string; created_at: string; updated_at: string }>,
): Promise<Array<Record<string, unknown>>> {
  const byToken = new Map<string, Array<{ id: string; slug: string; name: string }>>()
  if (rows.length > 0) {
    const stmts: D1PreparedStatement[] = []
    for (let i = 0; i < rows.length; i += D1_IN_CHUNK) {
      const chunk = rows.slice(i, i + D1_IN_CHUNK)
      const ph = chunk.map(() => '?').join(',')
      stmts.push(
        env.DB.prepare(
          `SELECT atp.token_id, p.id, p.slug, p.name FROM access_token_products atp INNER JOIN products p ON p.id = atp.product_id WHERE atp.token_id IN (${ph}) ORDER BY p.name ASC`,
        ).bind(...chunk.map((r) => r.id)),
      )
    }
    const batchRes = await env.DB.batch<{ token_id: string; id: string; slug: string; name: string }>(stmts)
    for (const res of batchRes) {
      for (const g of res.results ?? []) {
        const list = byToken.get(g.token_id) ?? []
        list.push({ id: g.id, slug: g.slug, name: g.name })
        byToken.set(g.token_id, list)
      }
    }
  }
  return rows.map((t) => {
    const prods = byToken.get(t.id) ?? []
    return {
      id: t.id,
      name: t.name,
      token_prefix: t.token_prefix,
      product_ids: prods.map((p) => p.id),
      products: prods,
      copyable: false,
      created_at: t.created_at,
      updated_at: t.updated_at,
    }
  })
}

async function resolveProductsByKeys(
  env: Env,
  rawPids: string[],
): Promise<{ products: Array<{ id: string; slug: string; name: string }> } | { missing: string }> {
  if (rawPids.length === 0) return { products: [] }
  const keys = rawPids.map((k) => String(k))
  const uniqueKeys = Array.from(new Set(keys))
  const stmts: D1PreparedStatement[] = []
  for (let i = 0; i < uniqueKeys.length; i += D1_PAIR_CHUNK) {
    const chunk = uniqueKeys.slice(i, i + D1_PAIR_CHUNK)
    const ph = chunk.map(() => '?').join(',')
    stmts.push(
      env.DB.prepare(`SELECT id, slug, name FROM products WHERE id IN (${ph}) OR slug IN (${ph})`).bind(...chunk, ...chunk),
    )
  }
  const byID = new Map<string, { id: string; slug: string; name: string }>()
  const bySlug = new Map<string, { id: string; slug: string; name: string }>()
  const batchRes = await env.DB.batch<{ id: string; slug: string; name: string }>(stmts)
  for (const res of batchRes) {
    for (const p of res.results ?? []) {
      byID.set(p.id, p)
      if (p.slug) bySlug.set(p.slug, p)
    }
  }
  const resolved: Array<{ id: string; slug: string; name: string }> = []
  const seen = new Set<string>()
  for (const k of keys) {
    const p = byID.get(k) ?? bySlug.get(k)
    if (!p) return { missing: k.trim() }
    if (!seen.has(p.id)) {
      seen.add(p.id)
      resolved.push(p)
    }
  }
  return { products: resolved }
}

function buildTokenGrantInsertStmts(
  env: Env,
  tokenID: string,
  products: Array<{ id: string }>,
): D1PreparedStatement[] {
  const stmts: D1PreparedStatement[] = []
  for (let i = 0; i < products.length; i += D1_PAIR_CHUNK) {
    const chunk = products.slice(i, i + D1_PAIR_CHUNK)
    const vals = chunk.map(() => '(?, ?)').join(', ')
    const args: unknown[] = []
    for (const p of chunk) {
      args.push(tokenID, p.id)
    }
    stmts.push(
      env.DB.prepare(`INSERT OR IGNORE INTO access_token_products (token_id, product_id) VALUES ${vals}`).bind(...args),
    )
  }
  return stmts
}

function formatTokenWithProducts(
  row: { id: string; name: string; token_prefix: string; created_at: string; updated_at: string },
  products: Array<{ id: string; slug: string; name: string }>,
): Record<string, unknown> {
  const sorted = [...products].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0))
  return {
    id: row.id,
    name: row.name,
    token_prefix: row.token_prefix,
    product_ids: sorted.map((p) => p.id),
    products: sorted,
    copyable: false,
    created_at: row.created_at,
    updated_at: row.updated_at,
  }
}

async function canAccessDetectedIssue(
  env: Env,
  principal: Principal,
  row: Record<string, unknown>,
): Promise<boolean> {
  if (principal.admin) return true
  const owner = String(row.owner_token_id || '')
  if (owner && owner === principal.tokenID) return true
  const pid = String(row.product_id || '')
  if (pid && canAccessProduct(principal, pid) && (!owner || owner === principal.tokenID)) return true
  void env
  return false
}

function isValidHTTPURL(raw: string): boolean {
  try {
    const u = new URL(raw)
    return (u.protocol === 'http:' || u.protocol === 'https:') && Boolean(u.host)
  } catch {
    return false
  }
}

function trimDomainURL(u: string): string {
  return u.trim().replace(/\/+$/, '')
}

async function findProduct(env: Env, key: string): Promise<ProductRow | null> {
  return env.DB.prepare('SELECT * FROM products WHERE id = ? OR slug = ? LIMIT 1').bind(key, key).first<ProductRow>()
}

async function parseJSON(req: Request): Promise<Record<string, unknown> | null> {
  try {
    const val = await req.json()
    return val && typeof val === 'object' ? (val as Record<string, unknown>) : null
  } catch {
    return null
  }
}

async function handleUnlock(req: Request, env: Env, productKey: string): Promise<Response> {
  const body = await parseJSON(req)
  const password = typeof body?.password === 'string' ? body.password : ''
  const share = typeof body?.share === 'string' ? body.share : ''
  if (!password === !share) {
    return errResponse(400, 'BAD_REQUEST', 'provide either password or share')
  }
  const p = await findProduct(env, productKey)
  if (!p || !p.published) return errResponse(404, 'NOT_FOUND', 'product not found')
  if (isPublicProduct(p)) return okResponse({ unlocked: true })

  const nowSec = Math.floor(Date.now() / 1000)
  let source = 'p'
  let expiresUnix = nowSec + PASSWORD_GRANT_TTL_SEC
  if (share) {
    const link = await env.DB.prepare('SELECT id, expires_at FROM share_links WHERE token = ? AND product_id = ? LIMIT 1')
      .bind(share, p.id)
      .first<{ id: string; expires_at: string }>()
    const expSec = link ? Math.floor(Date.parse(link.expires_at) / 1000) : 0
    if (!link || nowSec >= expSec) {
      return errResponse(403, 'SHARE_LINK_INVALID', 'share link is invalid or expired')
    }
    source = link.id
    expiresUnix = Math.min(expiresUnix, expSec)
  } else {
    if (productAccessMode(p) !== 'password') {
      return errResponse(403, 'WRONG_PASSWORD', 'wrong password')
    }
    const check = await checkAccessPasswordEdge(p.password_hash || '', password)
    if (check === 'iterations_too_high') {
      return computeRequired('Verifying legacy >100k PBKDF2 password hashes')
    }
    if (check !== 'match') return errResponse(403, 'WRONG_PASSWORD', 'wrong password')
  }
  const key = await getOrCreateGrantKey(env)
  const signed = await signAccessGrant(key, {
    productID: p.id,
    source,
    version: Number(p.access_version || 0),
    expiresUnix,
  })
  const maxAge = Math.max(1, expiresUnix - nowSec)
  const secure = requestScheme(req) === 'https' ? '; Secure' : ''
  return okResponse(
    { unlocked: true, expires_at: new Date(expiresUnix * 1000).toISOString() },
    200,
    {
      'Cache-Control': 'no-store',
      'Set-Cookie': `aota_access_${p.id}=${encodeURIComponent(signed)}; Path=/; Max-Age=${maxAge}; HttpOnly; SameSite=Lax${secure}`,
    },
  )
}

async function handleUDIDClaim(req: Request, env: Env, url: URL): Promise<Response> {
  const claim = url.searchParams.get('udid_claim') || ''
  const headers: Record<string, string> = { 'Cache-Control': 'no-store', 'Referrer-Policy': 'no-referrer' }
  if (claim.length === 64) {
    const hash = await sha256Hex(claim)
    const nowISO = new Date().toISOString()
    const reg = await env.DB.prepare(
      'SELECT nonce, device_id FROM ud_id_nonces WHERE claim_token_hash = ? AND used = 1 AND claim_used = 0 AND claim_expires_at > ? LIMIT 1',
    )
      .bind(hash, nowISO)
      .first<{ nonce: string; device_id: string }>()
    if (reg?.device_id) {
      await env.DB.prepare('UPDATE ud_id_nonces SET claim_used = 1 WHERE nonce = ? AND claim_used = 0').bind(reg.nonce).run()
      const tok = randomHex(32)
      const expISO = new Date(Date.now() + 365 * 24 * 60 * 60 * 1000).toISOString()
      await env.DB.prepare('INSERT OR IGNORE INTO device_sessions (token_hash, device_id, created_at, expires_at) VALUES (?, ?, ?, ?)')
        .bind(await sha256Hex(tok), reg.device_id, nowISO, expISO)
        .run()
      const secure = requestScheme(req) === 'https' ? '; Secure' : ''
      headers['Set-Cookie'] = `aota_udid_device=${tok}; Path=/; Max-Age=31536000; HttpOnly; SameSite=Lax${secure}`
    }
  }
  const clean = new URL(url.toString())
  clean.searchParams.delete('udid_claim')
  return new Response(null, { status: 302, headers: { ...headers, Location: `${clean.pathname}${clean.search}` } })
}

async function handleUDIDProfile(req: Request, env: Env, url: URL): Promise<Response> {
  const variantID = url.searchParams.get('variant') || ''
  const deviceName = (url.searchParams.get('name') || '').trim()
  if (!deviceName || deviceName.length > 128) {
    return new Response('Device name must be 1 to 128 characters', { status: 400 })
  }
  const v = await env.DB.prepare('SELECT id, product_id, platform, published FROM variants WHERE id = ? LIMIT 1')
    .bind(variantID)
    .first<{ id: string; product_id: string; platform: string; published: number }>()
  if (!v || v.platform !== 'ios' || !v.published) return new Response('iOS variant not found', { status: 404 })
  const nonce = randomHex(16)
  const browserTok = randomHex(32)
  const now = new Date()
  const exp = new Date(now.getTime() + 10 * 60 * 1000)
  await env.DB.prepare(
    'INSERT INTO ud_id_nonces (nonce, app_id, variant_id, release_id, device_name, device_id, session_id, browser_token_hash, claim_token_hash, claim_used, created_at, expires_at, used) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, 0)',
  )
    .bind(nonce, '', v.id, url.searchParams.get('release') || '', deviceName, '', '', await sha256Hex(browserTok), '', now.toISOString(), exp.toISOString())
    .run()
  const settings = await loadSettings(env)
  const domains = resolvePublicDomains(env, settings, req)
  const org = settings?.organization || env.ORGANIZATION || 'AOTA Distribution'
  const prefix = env.BUNDLE_ID_PREFIX || 'com.aota.profile'
  const uuid = crypto.randomUUID().toUpperCase()
  const mc = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>PayloadContent</key><dict><key>URL</key><string>${xmlEscape(`${domains.primary}/udid/callback?nonce=${nonce}`)}</string><key>Challenge</key><string>${xmlEscape(nonce)}</string><key>DeviceAttributes</key><array><string>UDID</string><string>PRODUCT</string><string>VERSION</string><string>DEVICE_NAME</string></array></dict><key>PayloadOrganization</key><string>${xmlEscape(org)}</string><key>PayloadDisplayName</key><string>${xmlEscape(`${org} - Device Registration`)}</string><key>PayloadVersion</key><integer>1</integer><key>PayloadUUID</key><string>${uuid}</string><key>PayloadIdentifier</key><string>${xmlEscape(`${prefix}.profile-service`)}</string><key>PayloadDescription</key><string>Register this device for app installation on this AOTA site.</string><key>PayloadType</key><string>Profile Service</string></dict></plist>`
  const secure = requestScheme(req) === 'https' ? '; Secure' : ''
  return new Response(mc, {
    status: 200,
    headers: {
      'Cache-Control': 'no-store',
      'Content-Type': 'application/x-apple-aspen-config',
      'Content-Disposition': 'attachment; filename="profile.mobileconfig"',
      'Set-Cookie': `aota_udid_pending=${browserTok}; Path=/; Max-Age=600; HttpOnly; SameSite=Lax${secure}`,
    },
  })
}

async function handleUDIDCallback(req: Request, env: Env, url: URL): Promise<Response> {
  const nonce = url.searchParams.get('nonce') || ''
  const nowISO = new Date().toISOString()
  const reg = await env.DB.prepare('SELECT * FROM ud_id_nonces WHERE nonce = ? AND expires_at > ? LIMIT 1')
    .bind(nonce, nowISO)
    .first<Record<string, unknown>>()
  if (!nonce || !reg) return errResponse(400, 'INVALID_NONCE', 'invalid or expired nonce')
  let claimToken = ''
  if (!reg.used) {
    const text = (await req.text()).slice(0, 64 * 1024)
    const extract = (key: string) => text.match(new RegExp(`<key>${key}</key>\\s*<string>([^<]+)</string>`, 'i'))?.[1] || ''
    const udid = extract('UDID')
    if (!udid) return errResponse(400, 'BAD_REQUEST', 'udid not found')
    const challenge = extract('CHALLENGE')
    if (challenge && challenge !== nonce) return errResponse(400, 'INVALID_NONCE', 'challenge mismatch')
    const model = extract('PRODUCT')
    const osVer = extract('VERSION')
    const devName = String(reg.device_name || '') || extract('DEVICE_NAME')
    await env.DB.prepare('UPDATE ud_id_nonces SET used = 1 WHERE nonce = ? AND used = 0').bind(nonce).run()
    let dev = await env.DB.prepare('SELECT id FROM ios_devices WHERE LOWER(ud_id) = LOWER(?) LIMIT 1')
      .bind(udid)
      .first<{ id: string }>()
    if (!dev) {
      const id = `dev_${randomHex(8)}`
      await env.DB.prepare(
        'INSERT INTO ios_devices (id, ud_id, device_name, model, os_version, created_at, verified_at, last_ip, apple_registered) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)',
      )
        .bind(id, udid, devName, model, osVer, nowISO, nowISO, clientIP(req))
        .run()
      dev = { id }
    } else {
      await env.DB.prepare(
        "UPDATE ios_devices SET verified_at = ?, last_ip = ?, model = COALESCE(NULLIF(?, ''), model), os_version = COALESCE(NULLIF(?, ''), os_version) WHERE id = ?",
      )
        .bind(nowISO, clientIP(req), model, osVer, dev.id)
        .run()
    }
    const vid = String(reg.variant_id || '')
    if (vid) {
      const existingBind = await env.DB.prepare('SELECT id FROM device_app_bindings WHERE LOWER(ud_id) = LOWER(?) AND variant_id = ? LIMIT 1')
        .bind(udid, vid)
        .first<{ id: string }>()
      if (!existingBind) {
        await env.DB.prepare('INSERT INTO device_app_bindings (id, device_id, ud_id, app_id, variant_id, created_at) VALUES (?, ?, ?, ?, ?, ?)')
          .bind(`bind_${randomHex(8)}`, dev.id, udid, '', vid, nowISO)
          .run()
      }
    }
    claimToken = randomHex(32)
    await env.DB.prepare('UPDATE ud_id_nonces SET device_id = ?, claim_token_hash = ?, claim_expires_at = ?, claim_used = 0 WHERE nonce = ?')
      .bind(dev.id, await sha256Hex(claimToken), new Date(Date.now() + 5 * 60 * 1000).toISOString(), nonce)
      .run()
  }
  const domains = resolvePublicDomains(env, await loadSettings(env), req)
  const vid = String(reg.variant_id || '')
  let dest = `${domains.primary}/?udid_bound=1`
  if (vid) {
    const v = await env.DB.prepare('SELECT product_id FROM variants WHERE id = ? LIMIT 1').bind(vid).first<{ product_id: string }>()
    if (v) {
      const p = await env.DB.prepare('SELECT id, slug FROM products WHERE id = ? LIMIT 1').bind(v.product_id).first<ProductRow>()
      if (p) {
        const q = new URLSearchParams({ udid_bound: '1', variant: vid })
        if (reg.release_id) q.set('r', String(reg.release_id))
        if (claimToken) q.set('udid_claim', claimToken)
        dest = `${domains.primary}/products/${productPathKey(p)}?${q.toString()}`
      }
    }
  }
  return new Response(null, { status: 301, headers: { Location: dest, 'Cache-Control': 'no-store' } })
}

async function handleUDIDStatus(req: Request, env: Env, url: URL): Promise<Response> {
  const cookies = parseCookies(req.headers.get('Cookie'))
  const tokens = [cookies.aota_udid_device || '', cookies.aota_udid_pending || ''].filter((t) => t.length === 64)
  if (tokens.length === 0) {
    return okResponse({ bound: false, eligibility: 'unknown' }, 200, { 'Cache-Control': 'no-store' })
  }

  const nowISO = new Date().toISOString()
  const hashes = await Promise.all(tokens.map((t) => sha256Hex(t)))
  const relID = url.searchParams.get('release') || ''

  const stmts: D1PreparedStatement[] = []
  for (const hash of hashes) {
    stmts.push(
      env.DB.prepare(
        'SELECT ds.device_id, d.ud_id FROM device_sessions ds LEFT JOIN ios_devices d ON d.id = ds.device_id WHERE ds.token_hash = ? AND ds.expires_at > ? LIMIT 1',
      ).bind(hash, nowISO),
      env.DB.prepare(
        'SELECT n.device_id, d.ud_id FROM ud_id_nonces n LEFT JOIN ios_devices d ON d.id = n.device_id WHERE n.browser_token_hash = ? AND n.used = 1 AND n.expires_at > ? LIMIT 1',
      ).bind(hash, nowISO),
    )
  }
  const profIdx = relID ? stmts.length : -1
  if (relID) {
    stmts.push(
      env.DB.prepare(
        'SELECT provisions_all_devices, provisioned_devices FROM provisioning_profiles WHERE release_id = ? LIMIT 1',
      ).bind(relID),
    )
  }

  const results = await env.DB.batch(stmts)
  let bound = false
  let deviceID = ''
  let deviceUDID = ''
  for (let i = 0; i < hashes.length * 2; i++) {
    const row = results[i]?.results?.[0] as { device_id?: string; ud_id?: string } | undefined
    if (row?.device_id) {
      bound = true
      deviceID = row.device_id
      deviceUDID = row.ud_id || ''
      break
    }
  }

  let eligibility = 'unknown'
  if (profIdx >= 0 && deviceID) {
    const prof = results[profIdx]?.results?.[0] as { provisions_all_devices?: number; provisioned_devices?: string } | undefined
    if (prof) {
      if (prof.provisions_all_devices) {
        eligibility = 'eligible'
      } else if (deviceUDID && prof.provisioned_devices) {
        try {
          const parsed = JSON.parse(prof.provisioned_devices)
          if (Array.isArray(parsed)) {
            const target = deviceUDID.toLowerCase()
            eligibility = parsed.some((u) => typeof u === 'string' && u.toLowerCase() === target) ? 'eligible' : 'unavailable'
          }
        } catch {
          // ignore malformed JSON
        }
      }
    }
  }
  return okResponse({ bound, eligibility }, 200, { 'Cache-Control': 'no-store' })
}

async function pruneRetention(env: Env, variantID: string, keepID: string, keep: number): Promise<void> {
  if (keep <= 0) return
  const offset = Math.max(0, keep - 1)
  const res = await env.DB.prepare(
    'SELECT storage_path FROM releases WHERE variant_id = ? AND id <> ? ORDER BY build DESC, created_at DESC, id DESC LIMIT -1 OFFSET ?',
  )
    .bind(variantID, keepID, offset)
    .all<{ storage_path: string }>()
  const drop = res.results ?? []
  if (drop.length === 0) return

  await env.DB.batch([
    env.DB.prepare(
      'DELETE FROM provisioning_profiles WHERE release_id IN (SELECT id FROM releases WHERE variant_id = ? AND id <> ? ORDER BY build DESC, created_at DESC, id DESC LIMIT -1 OFFSET ?)',
    ).bind(variantID, keepID, offset),
    env.DB.prepare(
      'DELETE FROM releases WHERE id IN (SELECT id FROM releases WHERE variant_id = ? AND id <> ? ORDER BY build DESC, created_at DESC, id DESC LIMIT -1 OFFSET ?)',
    ).bind(variantID, keepID, offset),
  ])

  const r2Keys = drop
    .map((r) => (r.storage_path?.startsWith('s3://') ? r.storage_path.slice(5) : ''))
    .filter(Boolean)
  await deleteR2KeysOrEnqueue(env, r2Keys)
}

export async function handleStandaloneRoute(req: Request, env: Env, url: URL): Promise<Response> {
  const { pathname } = url
  const method = req.method.toUpperCase()

  if (method === 'GET' && pathname.startsWith('/products/') && url.searchParams.has('udid_claim')) {
    return handleUDIDClaim(req, env, url)
  }
  if (method === 'GET' && pathname === '/udid/profile.mobileconfig') {
    return handleUDIDProfile(req, env, url)
  }
  if (method === 'POST' && pathname === '/udid/callback') {
    return handleUDIDCallback(req, env, url)
  }
  if (method === 'GET' && pathname === '/udid/status') {
    return handleUDIDStatus(req, env, url)
  }
  let m: RegExpMatchArray | null
  if (method === 'POST' && (m = pathname.match(/^\/api\/products\/([^/]+)\/unlock$/))) {
    return handleUnlock(req, env, decodeURIComponent(m[1]))
  }

  // Native binary-only endpoints explicitly report that Cloud Run / Go backend is needed.
  if (
    pathname === '/upload' ||
    pathname === '/smart-upload' ||
    pathname === '/admin/api/parse-app' ||
    pathname === '/mcp' ||
    pathname === '/admin/api/signing/ios-certificate' ||
    /^\/admin\/api\/releases\/[^/]+\/resign$/.test(pathname) ||
    /^\/admin\/api\/products\/[^/]+\/icon\/refresh$/.test(pathname)
  ) {
    return computeRequired(pathname)
  }

  // Auth required for /api/whoami and /admin/api/*
  if (pathname === '/api/whoami' || pathname.startsWith('/admin/api/') || pathname.startsWith('/admin/exports/')) {
    const token = (req.headers.get('X-Auth-Token') || '').trim()
    if (!token) return errResponse(401, 'UNAUTHORIZED', 'missing token')
    const principal = await authenticate(req, env)
    if (!principal) return errResponse(403, 'FORBIDDEN', 'invalid token')

    if (method === 'GET' && pathname === '/api/whoami') {
      return okResponse({
        scope: principal.admin ? 'admin' : 'member',
        scopes: principal.admin ? ['upload', 'admin'] : ['upload', 'member'],
        ...(principal.tokenID
          ? { token_id: principal.tokenID, name: principal.name, product_ids: Array.from(principal.products).sort() }
          : {}),
      })
    }

    if (method === 'GET' && pathname === '/admin/api/upload-config') {
      const settings = await loadSettings(env)
      return okResponse({
        storage_type: settings?.storage_type || 's3',
        upload_domain: settings?.upload_domain || '',
        upload_receipts: true,
        standalone_cloudflare: true,
      })
    }

    if (method === 'GET' && pathname === '/admin/api/upload-receipts') {
      const vid = url.searchParams.get('variant_id') || ''
      const rk = url.searchParams.get('request_key') || ''
      const rec = await env.DB.prepare('SELECT * FROM upload_receipts WHERE variant_id = ? AND request_key = ? LIMIT 1')
        .bind(vid, rk)
        .first<{ release_id: string }>()
      if (!rec) return errResponse(404, 'NOT_FOUND', 'receipt not found')
      const rel = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1').bind(rec.release_id).first<ReleaseRow>()
      if (!rel) return errResponse(410, 'RELEASE_DELETED', 'the release recorded for this request key was deleted')
      const v = await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1').bind(vid).first<VariantRow>()
      const p = v ? await env.DB.prepare('SELECT * FROM products WHERE id = ? LIMIT 1').bind(v.product_id).first<ProductRow>() : null
      if (!v || !p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'receipt not found')
      return okResponse({ result: await buildUploadResultPayload(req, env, p, v, rel) })
    }

    // Products CRUD
    if (method === 'GET' && pathname === '/admin/api/products') {
      if (!principal.admin && principal.products.size === 0) {
        return okResponse({ items: [], total: 0 })
      }
      const { limit, offset } = parseLimitOffset(url, 200, 1000)
      const clauses: string[] = []
      const args: unknown[] = []
      if (!principal.admin) {
        clauses.push('EXISTS (SELECT 1 FROM access_token_products atp WHERE atp.token_id = ? AND atp.product_id = products.id)')
        args.push(principal.tokenID)
      }
      const q = (url.searchParams.get('q') || '').trim()
      if (q) {
        const like = `%${q}%`
        clauses.push('(name LIKE ? OR slug LIKE ?)')
        args.push(like, like)
      }
      const pubParam = url.searchParams.get('published')
      if (pubParam === 'true' || pubParam === 'false') {
        clauses.push('published = ?')
        args.push(pubParam === 'true' ? 1 : 0)
      }
      const where = clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''
      const [cntRes, rowsRes] = await env.DB.batch([
        env.DB.prepare(`SELECT COUNT(*) AS cnt FROM products ${where}`).bind(...args),
        env.DB.prepare(`SELECT * FROM products ${where} ORDER BY created_at DESC LIMIT ? OFFSET ?`).bind(...args, limit, offset),
      ])
      const total = Number((cntRes?.results?.[0] as { cnt?: number } | undefined)?.cnt ?? 0)
      const rows = (rowsRes?.results ?? []) as unknown as ProductRow[]

      const variantCountByProd = new Map<string, number>()
      const platformsByProd = new Map<string, string[]>()
      const hasAnyMacOSByProd = new Set<string>()
      const hasPubMacOSByProd = new Set<string>()
      const downloadsByProd = new Map<string, number>()
      const latestByProd = new Map<string, { version: string; build: number; created_at: string }>()
      const iosFamilyByProd = new Map<string, string>()

      if (rows.length > 0) {
        const aggStmts: D1PreparedStatement[] = []
        const chunkCount = Math.ceil(rows.length / D1_IN_CHUNK)
        for (let c = 0; c < chunkCount; c++) {
          const chunkIDs = rows.slice(c * D1_IN_CHUNK, (c + 1) * D1_IN_CHUNK).map((p) => p.id)
          const ph = chunkIDs.map(() => '?').join(',')
          // 0: Variant count + distinct platforms in (sort_order ASC, created_at ASC) order (<=5 rows/product).
          aggStmts.push(
            env.DB.prepare(
              `WITH v AS (
                 SELECT product_id, platform, sort_order, created_at,
                        ROW_NUMBER() OVER (PARTITION BY product_id, platform ORDER BY sort_order ASC, created_at ASC) AS rn,
                        COUNT(*) OVER (PARTITION BY product_id, platform) AS plat_cnt,
                        MAX(CASE WHEN published = 1 THEN 1 ELSE 0 END) OVER (PARTITION BY product_id, platform) AS any_published
                 FROM variants
                 WHERE product_id IN (${ph})
               )
               SELECT product_id, platform, plat_cnt, any_published
               FROM v
               WHERE rn = 1
               ORDER BY product_id, sort_order ASC, created_at ASC`,
            ).bind(...chunkIDs),
          )
          // 1: Aggregate download totals in SQL without transferring release rows.
          aggStmts.push(
            env.DB.prepare(
              `SELECT v.product_id, COALESCE(SUM(r.download_count), 0) AS downloads
               FROM variants v
               INNER JOIN releases r ON r.variant_id = v.id
               WHERE v.product_id IN (${ph})
               GROUP BY v.product_id`,
            ).bind(...chunkIDs),
          )
          // 2: Latest release per product via correlated top-1 per variant on idx_releases_var_build_created.
          aggStmts.push(
            env.DB.prepare(
              `WITH v_latest AS (
                 SELECT v.product_id,
                        (SELECT r.id FROM releases r WHERE r.variant_id = v.id ORDER BY r.build DESC, r.created_at DESC LIMIT 1) AS rel_id
                 FROM variants v
                 WHERE v.product_id IN (${ph})
               ),
               ranked AS (
                 SELECT vl.product_id, r.version, r.build, r.created_at,
                        ROW_NUMBER() OVER (PARTITION BY vl.product_id ORDER BY r.build DESC, r.created_at DESC) AS rn
                 FROM v_latest vl
                 INNER JOIN releases r ON r.id = vl.rel_id
               )
               SELECT product_id, version, build, created_at
               FROM ranked
               WHERE rn = 1`,
            ).bind(...chunkIDs),
          )
          // 3: Newest non-empty iOS device_family per product via correlated top-1 per iOS variant.
          aggStmts.push(
            env.DB.prepare(
              `WITH v_fam AS (
                 SELECT v.product_id,
                        (SELECT r.id FROM releases r WHERE r.variant_id = v.id AND r.device_family <> '' ORDER BY r.build DESC, r.created_at DESC LIMIT 1) AS rel_id
                 FROM variants v
                 WHERE v.product_id IN (${ph}) AND v.platform = 'ios'
               ),
               ranked AS (
                 SELECT vf.product_id, r.device_family,
                        ROW_NUMBER() OVER (PARTITION BY vf.product_id ORDER BY r.build DESC, r.created_at DESC) AS rn
                 FROM v_fam vf
                 INNER JOIN releases r ON r.id = vf.rel_id
               )
               SELECT product_id, device_family
               FROM ranked
               WHERE rn = 1`,
            ).bind(...chunkIDs),
          )
        }

        const aggResults = await env.DB.batch(aggStmts)
        for (let c = 0; c < chunkCount; c++) {
          const base = c * 4
          for (const vr of (aggResults[base]?.results ?? []) as Array<{
            product_id: string
            platform: string
            plat_cnt: number
            any_published?: number
          }>) {
            variantCountByProd.set(vr.product_id, (variantCountByProd.get(vr.product_id) ?? 0) + Number(vr.plat_cnt || 0))
            const plats = platformsByProd.get(vr.product_id) ?? []
            plats.push(vr.platform)
            platformsByProd.set(vr.product_id, plats)
            if (String(vr.platform || '').toLowerCase() === 'macos') {
              hasAnyMacOSByProd.add(vr.product_id)
              if (Number(vr.any_published || 0) > 0) hasPubMacOSByProd.add(vr.product_id)
            }
          }
          for (const dr of (aggResults[base + 1]?.results ?? []) as Array<{ product_id: string; downloads: number }>) {
            downloadsByProd.set(dr.product_id, Number(dr.downloads || 0))
          }
          for (const lr of (aggResults[base + 2]?.results ?? []) as Array<{
            product_id: string
            version: string
            build: number
            created_at: string
          }>) {
            latestByProd.set(lr.product_id, {
              version: lr.version || '',
              build: Number(lr.build || 0),
              created_at: lr.created_at,
            })
          }
          for (const fr of (aggResults[base + 3]?.results ?? []) as Array<{ product_id: string; device_family: string }>) {
            if (fr.device_family) iosFamilyByProd.set(fr.product_id, fr.device_family)
          }
        }
      }

      const items = rows.map((p) => {
        const item: Record<string, unknown> = {
          ...formatProduct(p),
          variant_count: variantCountByProd.get(p.id) ?? 0,
          platforms: platformsByProd.get(p.id) ?? [],
          downloads: downloadsByProd.get(p.id) ?? 0,
          ios_device_family: iosFamilyByProd.get(p.id) || '',
          sparkle_feed: buildSparkleFeedStatus(p, hasAnyMacOSByProd.has(p.id), hasPubMacOSByProd.has(p.id)),
        }
        const lat = latestByProd.get(p.id)
        if (lat) {
          item.latest_version = lat.version
          item.latest_build = lat.build
          item.latest_release_at = lat.created_at
        }
        return item
      })
      return okResponse({ items, total })
    }
    if (method === 'POST' && pathname === '/admin/api/products') {
      const body = await parseJSON(req)
      const name = typeof body?.name === 'string' ? body.name.trim() : ''
      if (!name) return errResponse(400, 'BAD_REQUEST', 'invalid product payload')
      const baseSlug = slugify(typeof body?.slug === 'string' && body.slug ? body.slug : name)
      let slug = baseSlug
      for (let i = 2; ; i++) {
        const exists = await env.DB.prepare('SELECT id FROM products WHERE slug = ? LIMIT 1').bind(slug).first()
        if (!exists) break
        slug = `${baseSlug}-${i}`
      }
      const now = new Date().toISOString()
      const pub = body?.published === undefined ? 1 : body.published ? 1 : 0
      const p: ProductRow = {
        id: `prd_${randomHex(8)}`,
        slug,
        name,
        description: typeof body?.description === 'string' ? body.description : '',
        icon_path: '',
        icon_variant_id: '',
        icon_custom: 0,
        published: pub,
        legacy_app_id: null,
        created_at: now,
        updated_at: now,
        retain_releases: 0,
        access_mode: 'public',
        password_hash: '',
        access_version: 0,
      }
      await env.DB.prepare(
        'INSERT INTO products (id, slug, name, description, icon_path, icon_variant_id, icon_custom, published, created_at, updated_at, retain_releases, access_mode, password_hash, access_version) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, 0, ?, ?, 0)',
      )
        .bind(p.id, p.slug, p.name, p.description, '', '', p.published, now, now, 'public', '')
        .run()
      if (!principal.admin && principal.tokenID) {
        await env.DB.prepare('INSERT INTO access_token_products (token_id, product_id) VALUES (?, ?)').bind(principal.tokenID, p.id).run()
      }
      return okResponse({ product: formatProduct(p) }, 201)
    }

    if ((m = pathname.match(/^\/admin\/api\/products\/([^/]+)$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      if (method === 'GET') {
        const [varRes, relRes] = await env.DB.batch([
          env.DB.prepare('SELECT * FROM variants WHERE product_id = ? ORDER BY sort_order ASC, created_at ASC').bind(p.id),
          env.DB.prepare(
            'SELECT r.* FROM releases r INNER JOIN variants v ON v.id = r.variant_id WHERE v.product_id = ? ORDER BY r.build DESC, r.created_at DESC',
          ).bind(p.id),
        ])
        const variants = (varRes?.results ?? []) as unknown as VariantRow[]
        const byVar = new Map<string, ReleaseRow[]>()
        let sizeBytes = 0
        let relCount = 0
        for (const r of (relRes?.results ?? []) as unknown as ReleaseRow[]) {
          sizeBytes += Number(r.size_bytes || 0)
          relCount++
          const list = byVar.get(r.variant_id) ?? []
          list.push(r)
          byVar.set(r.variant_id, list)
        }
        return okResponse({
          product: formatProduct(p),
          variants: variants.map((v) => ({ ...formatVariant(v), releases: (byVar.get(v.id) ?? []).map(formatRelease) })),
          usage: { size_bytes: sizeBytes, release_count: relCount },
          sparkle_feed: productSparkleFeedStatus(p, variants),
        })
      }
      if (method === 'PUT') {
        const body = await parseJSON(req)
        if (!body) return errResponse(400, 'BAD_REQUEST', 'invalid product payload')
        let mode = productAccessMode(p)
        let pwHash = p.password_hash
        let accessVer = Number(p.access_version || 0)
        if (typeof body.access_mode === 'string') {
          if (!['public', 'password', 'link'].includes(body.access_mode)) {
            return errResponse(400, 'BAD_REQUEST', 'access_mode must be public, password, or link')
          }
          mode = body.access_mode
          accessVer++
        }
        if (typeof body.password === 'string') {
          pwHash = body.password ? await hashAccessPasswordEdge(body.password) : ''
          accessVer++
        }
        if (mode === 'password' && !pwHash) {
          return errResponse(400, 'BAD_REQUEST', 'password access requires a password')
        }
        const name = typeof body.name === 'string' && body.name.trim() ? body.name.trim() : p.name
        let slug = p.slug
        if (typeof body.slug === 'string' && body.slug.trim()) {
          slug = slugify(body.slug)
          if (slug !== p.slug) {
            const exists = await env.DB.prepare('SELECT id FROM products WHERE slug = ? AND id <> ? LIMIT 1')
              .bind(slug, p.id)
              .first<{ id: string }>()
            if (exists) return errResponse(400, 'BAD_REQUEST', 'slug already exists')
          }
        }
        const desc = typeof body.description === 'string' ? body.description : p.description
        const pub = body.published === undefined ? p.published : body.published ? 1 : 0
        let retain = p.retain_releases
        if (typeof body.retain_releases === 'number') {
          if (body.retain_releases < 0 || body.retain_releases > 1000) {
            return errResponse(400, 'BAD_REQUEST', 'retain_releases must be between 0 and 1000')
          }
          retain = Math.floor(body.retain_releases)
        }
        await env.DB.prepare(
          'UPDATE products SET name = ?, slug = ?, description = ?, published = ?, retain_releases = ?, access_mode = ?, password_hash = ?, access_version = ?, updated_at = ? WHERE id = ?',
        )
          .bind(name, slug, desc, pub, retain, mode, pwHash, accessVer, new Date().toISOString(), p.id)
          .run()
        const fresh = (await findProduct(env, p.id))!
        return okResponse({ product: formatProduct(fresh) })
      }
      if (method === 'DELETE') {
        const relRes = await env.DB.prepare(
          "SELECT r.storage_path FROM releases r INNER JOIN variants v ON v.id = r.variant_id WHERE v.product_id = ? AND r.storage_path LIKE 's3://%'",
        )
          .bind(p.id)
          .all<{ storage_path: string }>()
        await env.DB.batch([
          env.DB.prepare(
            'DELETE FROM provisioning_profiles WHERE release_id IN (SELECT r.id FROM releases r INNER JOIN variants v ON v.id = r.variant_id WHERE v.product_id = ?)',
          ).bind(p.id),
          env.DB.prepare('DELETE FROM device_app_bindings WHERE variant_id IN (SELECT id FROM variants WHERE product_id = ?)').bind(p.id),
          env.DB.prepare('DELETE FROM ud_id_nonces WHERE variant_id IN (SELECT id FROM variants WHERE product_id = ?)').bind(p.id),
          env.DB.prepare('DELETE FROM releases WHERE variant_id IN (SELECT id FROM variants WHERE product_id = ?)').bind(p.id),
          env.DB.prepare('DELETE FROM variants WHERE product_id = ?').bind(p.id),
          env.DB.prepare('DELETE FROM access_token_products WHERE product_id = ?').bind(p.id),
          env.DB.prepare('DELETE FROM product_webhooks WHERE product_id = ?').bind(p.id),
          env.DB.prepare('DELETE FROM share_links WHERE product_id = ?').bind(p.id),
          env.DB.prepare('DELETE FROM products WHERE id = ?').bind(p.id),
        ])
        const r2Keys = (relRes.results ?? [])
          .map((r) => (r.storage_path?.startsWith('s3://') ? r.storage_path.slice(5) : ''))
          .filter(Boolean)
        if (p.icon_path?.startsWith('s3://')) r2Keys.push(p.icon_path.slice(5))
        await deleteR2KeysOrEnqueue(env, r2Keys)
        return okResponse({ deleted: true })
      }
    }

    // Product Icon Upload directly to R2 (supports both multipart/form-data and JSON icon_base64)
    if (method === 'PUT' && (m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/icon$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      const ct = (req.headers.get('Content-Type') || '').toLowerCase()
      let raw: Uint8Array
      let contentType = 'image/png'
      if (ct.startsWith('multipart/form-data')) {
        let form: FormData
        try {
          form = await req.formData()
        } catch {
          return errResponse(400, 'BAD_REQUEST', 'invalid multipart form data')
        }
        const file = form.get('icon')
        if (!file || typeof file === 'string') return errResponse(400, 'BAD_REQUEST', 'missing icon file')
        raw = new Uint8Array(await file.arrayBuffer())
        if (file.type === 'image/jpeg' || file.type === 'image/webp' || file.type === 'image/png') {
          contentType = file.type
        }
      } else {
        const body = await parseJSON(req)
        let b64 = typeof body?.icon_base64 === 'string' ? body.icon_base64.trim() : ''
        const marker = b64.indexOf('base64,')
        if (marker >= 0) b64 = b64.slice(marker + 7)
        if (!b64) return errResponse(400, 'BAD_REQUEST', 'provide multipart icon file or JSON icon_base64')
        try {
          raw = base64Decode(b64)
        } catch {
          return errResponse(400, 'BAD_REQUEST', 'invalid base64 image')
        }
      }
      if (raw.length === 0 || raw.length > 5 * 1024 * 1024) return errResponse(400, 'INVALID_ICON', 'invalid image size')
      const r2Key = `uploads/${p.id}/icon.png`
      await env.BUCKET.put(r2Key, raw, { httpMetadata: { contentType } })
      await env.DB.prepare('UPDATE products SET icon_path = ?, icon_custom = 1, icon_variant_id = ?, updated_at = ? WHERE id = ?')
        .bind(`s3://${r2Key}`, '', new Date().toISOString(), p.id)
        .run()
      return okResponse({ icon_url: `/icon/products/${p.id}`, icon_custom: true, size_bytes: raw.length })
    }

    // Variants
    if (method === 'GET' && pathname === '/admin/api/variants') {
      if (!principal.admin && principal.products.size === 0) return okResponse({ items: [] })
      let where = ''
      const args: unknown[] = []
      if (!principal.admin) {
        where = 'WHERE EXISTS (SELECT 1 FROM access_token_products atp WHERE atp.token_id = ? AND atp.product_id = v.product_id)'
        args.push(principal.tokenID)
      }
      const res = await env.DB.prepare(
        `SELECT v.id, v.platform, v.arch, v.installer_type, v.identifier, v.display_name, v.product_id, p.name AS product_name FROM variants v LEFT JOIN products p ON p.id = v.product_id ${where} ORDER BY v.sort_order ASC, v.created_at ASC`,
      )
        .bind(...args)
        .all<Record<string, unknown>>()
      return okResponse({
        items: (res.results ?? []).map((r) => ({
          id: r.id,
          platform: r.platform,
          arch: r.arch || '',
          installer_type: r.installer_type || '',
          identifier: r.identifier || '',
          display_name: r.display_name || '',
          product_id: r.product_id,
          product_name: r.product_name || '',
        })),
      })
    }

    if (method === 'GET' && (m = pathname.match(/^\/admin\/api\/variants\/([^/]+)\/stats$/))) {
      const v = await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<VariantRow>()
      if (!v || !canAccessProduct(principal, v.product_id)) return errResponse(404, 'NOT_FOUND', 'variant not found')
      const p = await findProduct(env, v.product_id)
      if (!p) return errResponse(404, 'NOT_FOUND', 'product not found')
      const relRes = await env.DB.prepare('SELECT * FROM releases WHERE variant_id = ? ORDER BY build DESC, created_at DESC')
        .bind(v.id)
        .all<ReleaseRow>()
      const releases = (relRes.results ?? []).map((r) => {
        const item = formatRelease(r)
        delete item.size_bytes
        return item
      })
      const vp = formatVariant(v)
      delete vp.legacy_app_id
      delete vp.sort_order
      return okResponse({ product: { id: p.id, slug: p.slug, name: p.name }, variant: vp, releases })
    }

    if (method === 'POST' && (m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/variants$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      const body = await parseJSON(req)
      const platform = typeof body?.platform === 'string' ? body.platform.trim().toLowerCase() : ''
      if (!VALID_PLATFORMS.has(platform)) return errResponse(400, 'BAD_REQUEST', 'invalid variant payload')
      const now = new Date().toISOString()
      const v: VariantRow = {
        id: `var_${randomHex(8)}`,
        product_id: p.id,
        platform,
        identifier: typeof body?.identifier === 'string' ? body.identifier : '',
        display_name: typeof body?.display_name === 'string' && body.display_name ? body.display_name : p.name,
        arch: typeof body?.arch === 'string' ? body.arch : '',
        installer_type: typeof body?.installer_type === 'string' ? body.installer_type : '',
        min_os: typeof body?.min_os === 'string' ? body.min_os : '',
        published: body?.published === undefined ? 1 : body.published ? 1 : 0,
        sort_order: typeof body?.sort_order === 'number' ? Math.floor(body.sort_order) : 0,
        legacy_app_id: null,
        created_at: now,
        updated_at: now,
      }
      await env.DB.prepare(
        'INSERT INTO variants (id, product_id, platform, identifier, display_name, arch, installer_type, min_os, published, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
      )
        .bind(v.id, v.product_id, v.platform, v.identifier, v.display_name, v.arch, v.installer_type, v.min_os, v.published, v.sort_order, now, now)
        .run()
      return okResponse({ variant: formatVariant(v) }, 201)
    }

    if ((m = pathname.match(/^\/admin\/api\/variants\/([^/]+)$/)) && (method === 'PUT' || method === 'DELETE')) {
      const v = await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<VariantRow>()
      if (!v || !canAccessProduct(principal, v.product_id)) return errResponse(404, 'NOT_FOUND', 'variant not found')
      if (method === 'PUT') {
        const body = await parseJSON(req)
        if (!body) return errResponse(400, 'BAD_REQUEST', 'invalid variant payload')
        const rawPlatform = typeof body.platform === 'string' ? body.platform.trim().toLowerCase() : ''
        if (rawPlatform && !VALID_PLATFORMS.has(rawPlatform)) {
          return errResponse(400, 'BAD_REQUEST', 'invalid platform')
        }
        const sets: string[] = []
        const vals: unknown[] = []
        const fields: Array<[string, string]> = [
          ['platform', rawPlatform],
          ['identifier', typeof body.identifier === 'string' ? body.identifier : ''],
          ['display_name', typeof body.display_name === 'string' ? body.display_name : ''],
          ['arch', typeof body.arch === 'string' ? body.arch : ''],
          ['installer_type', typeof body.installer_type === 'string' ? body.installer_type : ''],
          ['min_os', typeof body.min_os === 'string' ? body.min_os : ''],
        ]
        for (const [col, val] of fields) {
          if (val) {
            sets.push(`${col} = ?`)
            vals.push(val)
          }
        }
        if (body.published !== undefined) {
          sets.push('published = ?')
          vals.push(body.published ? 1 : 0)
        }
        if (typeof body.sort_order === 'number') {
          sets.push('sort_order = ?')
          vals.push(Math.floor(body.sort_order))
        }
        sets.push('updated_at = ?')
        vals.push(new Date().toISOString(), v.id)
        await env.DB.prepare(`UPDATE variants SET ${sets.join(', ')} WHERE id = ?`).bind(...vals).run()
        const updated = (await env.DB.prepare('SELECT * FROM variants WHERE id = ? LIMIT 1').bind(v.id).first<VariantRow>())!
        return okResponse({ variant: formatVariant(updated) })
      }
      // DELETE variant cascade
      const relRes = await env.DB.prepare(
        "SELECT storage_path FROM releases WHERE variant_id = ? AND storage_path LIKE 's3://%'",
      )
        .bind(v.id)
        .all<{ storage_path: string }>()
      await env.DB.batch([
        env.DB.prepare('DELETE FROM provisioning_profiles WHERE release_id IN (SELECT id FROM releases WHERE variant_id = ?)').bind(v.id),
        env.DB.prepare('DELETE FROM device_app_bindings WHERE variant_id = ?').bind(v.id),
        env.DB.prepare('DELETE FROM ud_id_nonces WHERE variant_id = ?').bind(v.id),
        env.DB.prepare('DELETE FROM releases WHERE variant_id = ?').bind(v.id),
        env.DB.prepare('DELETE FROM variants WHERE id = ?').bind(v.id),
      ])
      const r2Keys = (relRes.results ?? [])
        .map((r) => (r.storage_path?.startsWith('s3://') ? r.storage_path.slice(5) : ''))
        .filter(Boolean)
      await deleteR2KeysOrEnqueue(env, r2Keys)
      return okResponse({ deleted: true })
    }

    if ((m = pathname.match(/^\/admin\/api\/releases\/([^/]+)$/)) && (method === 'PUT' || method === 'DELETE')) {
      const r = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1').bind(decodeURIComponent(m[1])).first<ReleaseRow>()
      if (!r) return errResponse(404, 'NOT_FOUND', 'release not found')
      const v = await env.DB.prepare('SELECT product_id FROM variants WHERE id = ? LIMIT 1').bind(r.variant_id).first<{ product_id: string }>()
      if (!v || !canAccessProduct(principal, v.product_id)) return errResponse(404, 'NOT_FOUND', 'release not found')
      if (method === 'PUT') {
        const body = await parseJSON(req)
        if (!body) return errResponse(400, 'BAD_REQUEST', 'invalid release payload')
        const sets: string[] = []
        const vals: unknown[] = []
        if (typeof body.changelog === 'string') {
          sets.push('changelog = ?')
          vals.push(body.changelog)
        }
        if (typeof body.sparkle_ed_signature === 'string') {
          const sig = normalizeSparkleEdSignature(body.sparkle_ed_signature)
          if (sig === null) return errResponse(400, 'BAD_REQUEST', 'sparkle_ed_signature must be valid base64 for a 64-byte Ed25519 signature')
          sets.push('sparkle_ed_signature = ?')
          vals.push(sig)
        }
        for (const col of ['channel', 'min_os'] as const) {
          if (typeof body[col] === 'string') {
            const val = body[col] as string
            if (!validReleaseLabel(val)) {
              return errResponse(400, 'BAD_REQUEST', 'channel and min_os must be at most 64 characters without control characters')
            }
            sets.push(`${col} = ?`)
            vals.push(val)
          }
        }
        if (sets.length === 0) {
          return errResponse(400, 'BAD_REQUEST', 'specify at least one of changelog, channel, min_os, sparkle_ed_signature')
        }
        vals.push(r.id)
        await env.DB.prepare(`UPDATE releases SET ${sets.join(', ')} WHERE id = ?`).bind(...vals).run()
        const updated = (await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1').bind(r.id).first<ReleaseRow>())!
        const relOut: Record<string, unknown> = { ...formatRelease(updated), variant_id: updated.variant_id }
        const resp: Record<string, unknown> = { release: relOut }
        const prod = await findProduct(env, v.product_id)
        if (prod) {
          const domains = resolvePublicDomains(env, await loadSettings(env), req)
          const pageURL = `${domains.primary}/products/${productPathKey(prod)}`
          const releaseURL = `${pageURL}?r=${updated.id}`
          relOut.release_url = releaseURL
          resp.page_url = pageURL
          resp.release_url = releaseURL
        }
        return okResponse(resp)
      }
      await env.DB.batch([
        env.DB.prepare('DELETE FROM provisioning_profiles WHERE release_id = ?').bind(r.id),
        env.DB.prepare('DELETE FROM releases WHERE id = ?').bind(r.id),
      ])
      if (r.storage_path?.startsWith('s3://')) await deleteR2KeysOrEnqueue(env, [r.storage_path.slice(5)])
      return okResponse({ deleted: true })
    }

    // Direct R2 Multipart Upload (zero Worker memory overhead for large packages!)
    if (method === 'POST' && pathname === '/admin/api/uploads') {
      const body = await parseJSON(req)
      const vid = typeof body?.variant_id === 'string' ? body.variant_id.trim() : ''
      const fileName = typeof body?.file_name === 'string' ? body.file_name.trim() : ''
      const size = typeof body?.size === 'number' ? Math.floor(body.size) : 0
      if (!vid || !fileName || size <= 0) {
        return errResponse(400, 'BAD_REQUEST', 'variant_id, file_name and a positive size are required')
      }
      const [vRes, polRes, secRes, recRes, settingsRes] = await env.DB.batch([
        env.DB.prepare(
          `SELECT v.*,
                  p.id AS _p_id, p.slug AS _p_slug, p.name AS _p_name, p.description AS _p_description,
                  p.icon_path AS _p_icon_path, p.icon_variant_id AS _p_icon_variant_id, p.icon_custom AS _p_icon_custom,
                  p.published AS _p_published, p.legacy_app_id AS _p_legacy_app_id,
                  p.created_at AS _p_created_at, p.updated_at AS _p_updated_at,
                  p.retain_releases AS _p_retain_releases, p.access_mode AS _p_access_mode,
                  p.password_hash AS _p_password_hash, p.access_version AS _p_access_version
           FROM variants v
           INNER JOIN products p ON p.id = v.product_id
           WHERE v.id = ?
           LIMIT 1`,
        ).bind(vid),
        env.DB.prepare('SELECT disabled FROM signing_policies WHERE variant_id = ? LIMIT 1').bind(vid),
        env.DB.prepare(
          "SELECT name FROM signing_secrets WHERE scope = 'team' AND name IN ('ios-distribution.pem', 'ios-distribution.p12') LIMIT 1",
        ),
        env.DB.prepare('SELECT release_id, source_sha256 FROM upload_receipts WHERE variant_id = ? AND request_key = ? LIMIT 1').bind(
          vid,
          typeof body?.request_key === 'string' ? body.request_key.trim() : '',
        ),
        env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
      ])
      type JoinedVP = VariantRow & {
        _p_id: string
        _p_slug: string
        _p_name: string
        _p_description: string
        _p_icon_path: string
        _p_icon_variant_id: string
        _p_icon_custom: number
        _p_published: number
        _p_legacy_app_id: string | null
        _p_created_at: string
        _p_updated_at: string
        _p_retain_releases: number
        _p_access_mode: string
        _p_password_hash: string
        _p_access_version: number
      }
      const vpRow = (vRes?.results?.[0] as JoinedVP | undefined) ?? null
      const v: VariantRow | null = vpRow
      const p: ProductRow | null = vpRow
        ? {
            id: vpRow._p_id,
            slug: vpRow._p_slug,
            name: vpRow._p_name,
            description: vpRow._p_description,
            icon_path: vpRow._p_icon_path,
            icon_variant_id: vpRow._p_icon_variant_id,
            icon_custom: vpRow._p_icon_custom,
            published: vpRow._p_published,
            legacy_app_id: vpRow._p_legacy_app_id,
            created_at: vpRow._p_created_at,
            updated_at: vpRow._p_updated_at,
            retain_releases: vpRow._p_retain_releases,
            access_mode: vpRow._p_access_mode,
            password_hash: vpRow._p_password_hash,
            access_version: vpRow._p_access_version,
          }
        : null
      if (!v || !p || !canAccessProduct(principal, p.id)) return errResponse(400, 'BAD_REQUEST', 'variant not found')
      const ext = detectExt(fileName)
      if (!(ALLOWED_EXTS[v.platform] || []).includes(ext)) return errResponse(400, 'BAD_REQUEST', 'file extension mismatch')
      const rawSig = typeof body?.sparkle_ed_signature === 'string' ? body.sparkle_ed_signature : ''
      const sparkleSig = normalizeSparkleEdSignature(rawSig)
      if (sparkleSig === null) {
        return errResponse(400, 'BAD_REQUEST', 'sparkle_ed_signature must be valid base64 for a 64-byte Ed25519 signature')
      }
      const pol = (polRes?.results?.[0] as { disabled: number } | undefined) ?? null
      const signingRequired = pol ? !pol.disabled : v.platform === 'ios' && Boolean(secRes?.results?.[0])
      if (signingRequired) {
        return computeRequired('Server-side signing')
      }
      const requestKey = typeof body?.request_key === 'string' ? body.request_key.trim() : ''
      const sourceSHA = typeof body?.source_sha256 === 'string' ? body.source_sha256.trim().toLowerCase() : ''
      if (requestKey) {
        const rec = (recRes?.results?.[0] as { release_id: string; source_sha256: string } | undefined) ?? null
        if (rec) {
          if (sourceSHA && rec.source_sha256 && sourceSHA !== rec.source_sha256.toLowerCase()) {
            return errResponse(409, 'REQUEST_KEY_CONFLICT', 'request_key was already used with a different source_sha256')
          }
          const existingRel = await env.DB.prepare('SELECT * FROM releases WHERE id = ? LIMIT 1')
            .bind(rec.release_id)
            .first<ReleaseRow>()
          if (!existingRel) {
            return errResponse(410, 'RELEASE_DELETED', 'the release recorded for this request key was deleted')
          }
          return okResponse({ replayed: true, result: await buildUploadResultPayload(req, env, p, v, existingRel) })
        }
      }
      const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
      const r2Creds = resolveR2Creds(env, settings)
      if (!r2Creds) return errResponse(409, 'DIRECT_UPLOAD_UNAVAILABLE', 'configure R2 S3 credentials for direct multipart upload')

      const safeName = safeUploadName(fileName, ext)
      const uplID = `upl_${randomHex(8)}`
      const relID = `rel_${randomHex(8)}`
      const objectKey = `uploads/${p.id}/${v.id}/${relID}/${safeName}`
      const need = Math.ceil(size / DIRECT_MAX_PARTS)
      const partSize = need > DIRECT_PART_SIZE ? Math.ceil(need / (1024 * 1024)) * 1024 * 1024 : DIRECT_PART_SIZE
      const partCount = Math.ceil(size / partSize)

      const initResp = await signedR2Fetch(r2Creds, 'POST', objectKey, {
        query: { uploads: '' },
        headers: { 'content-type': contentTypeForExt(ext) },
      })
      if (!initResp.ok) return errResponse(502, 'S3', `R2 initiate multipart failed: HTTP ${initResp.status}`)
      const initXML = await initResp.text()
      const uploadId = initXML.match(/<UploadId>([^<]+)<\/UploadId>/)?.[1]
      if (!uploadId) return errResponse(502, 'S3', 'R2 did not return an UploadId')

      const parts = await presignR2MultipartUrls(r2Creds, objectKey, uploadId, partCount, DIRECT_URL_TTL)
      const now = new Date().toISOString()
      await env.DB.prepare(
        'INSERT INTO upload_sessions (id, product_id, variant_id, release_id, file_name, size_bytes, part_size, object_key, multipart_id, s3_endpoint, s3_bucket, smart, update_icon, version, build, channel, min_os, changelog, sparkle_ed_signature, client_ip, user_agent, identifier, request_key, source_sha256, transfer_ms, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)',
      )
        .bind(
          uplID, p.id, v.id, relID, safeName, size, partSize, objectKey, uploadId, r2Creds.endpoint, r2Creds.bucket,
          body?.smart ? 1 : 0, body?.update_icon ? 1 : 0,
          typeof body?.version === 'string' ? body.version : '',
          typeof body?.build === 'number' ? Math.floor(body.build) : 0,
          typeof body?.channel === 'string' ? body.channel : '',
          typeof body?.min_os === 'string' ? body.min_os : '',
          typeof body?.changelog === 'string' ? body.changelog : '',
          sparkleSig,
          clientIP(req), req.headers.get('User-Agent') || '', v.identifier || '',
          requestKey,
          sourceSHA,
          'uploading', now, now,
        )
        .run()
      return okResponse({ upload: { id: uplID, part_size: partSize, parts } }, 201)
    }

    if (method === 'POST' && (m = pathname.match(/^\/admin\/api\/uploads\/([^/]+)\/complete$/))) {
      const s = await env.DB.prepare('SELECT * FROM upload_sessions WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<Record<string, unknown>>()
      if (!s || !canAccessProduct(principal, String(s.product_id))) return errResponse(404, 'NOT_FOUND', 'upload not found')
      if (String(s.status) !== 'uploading') {
        return okResponse(await buildDirectUploadView(req, env, s), 202)
      }
      const body = await parseJSON(req)
      const parts = Array.isArray(body?.parts) ? (body!.parts as Array<{ number: number; etag: string }>) : []
      const expectedParts = Math.ceil(Number(s.size_bytes) / Number(s.part_size))
      if (
        parts.length !== expectedParts ||
        !parts.every((pt, idx) => pt && pt.number === idx + 1 && typeof pt.etag === 'string' && pt.etag.length > 0)
      ) {
        return errResponse(400, 'BAD_REQUEST', 'list every uploaded part once, in order')
      }
      const r2Creds = resolveR2Creds(env, await loadSettings(env))
      if (!r2Creds) return errResponse(409, 'DIRECT_UPLOAD_UNAVAILABLE', 'R2 credentials missing')
      const xmlParts = parts.map((pt) => `<Part><PartNumber>${pt.number}</PartNumber><ETag>${xmlEscape(pt.etag)}</ETag></Part>`).join('')
      const completeResp = await signedR2Fetch(r2Creds, 'POST', String(s.object_key), {
        query: { uploadId: String(s.multipart_id) },
        headers: { 'content-type': 'application/xml' },
        body: `<CompleteMultipartUpload>${xmlParts}</CompleteMultipartUpload>`,
      })
      if (!completeResp.ok) return errResponse(502, 'S3', `R2 complete multipart failed: HTTP ${completeResp.status}`)

      const head = await env.BUCKET.head(String(s.object_key))
      if (head && head.size !== Number(s.size_bytes)) {
        await deleteR2KeysOrEnqueue(env, [String(s.object_key)])
        await env.DB.prepare("UPDATE upload_sessions SET status = 'failed', error_status = 400, error_code = 'SIZE_MISMATCH', error_message = 'size mismatch' WHERE id = ?")
          .bind(String(s.id))
          .run()
        return errResponse(400, 'SIZE_MISMATCH', 'the uploaded file does not match the declared size')
      }
      const ext = detectExt(String(s.file_name))
      const now = new Date().toISOString()
      const rel: ReleaseRow = {
        id: String(s.release_id),
        app_id: '',
        variant_id: String(s.variant_id),
        version: String(s.version || ''),
        build: Number(s.build || 0),
        changelog: String(s.changelog || ''),
        min_os: String(s.min_os || ''),
        size_bytes: Number(s.size_bytes),
        sha256: String(s.source_sha256 || ''),
        storage_path: `s3://${String(s.object_key)}`,
        file_name: String(s.file_name),
        file_ext: ext,
        mime_type: contentTypeForExt(ext),
        notarized: 0,
        sparkle_ed_signature: String(s.sparkle_ed_signature || ''),
        download_count: 0,
        channel: String(s.channel || ''),
        device_family: '',
        lan_only: 0,
        created_at: now,
      }
      const completeStmts: D1PreparedStatement[] = [
        env.DB.prepare(
          'INSERT INTO releases (id, app_id, variant_id, version, build, changelog, min_os, size_bytes, sha256, storage_path, file_name, file_ext, mime_type, notarized, sparkle_ed_signature, download_count, channel, device_family, lan_only, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, ?, 0, ?)',
        ).bind(
          rel.id, '', rel.variant_id, rel.version, rel.build, rel.changelog, rel.min_os, rel.size_bytes,
          rel.sha256, rel.storage_path, rel.file_name, rel.file_ext, rel.mime_type,
          rel.sparkle_ed_signature, rel.channel, '', now,
        ),
      ]
      if (s.request_key) {
        completeStmts.push(
          env.DB.prepare(
            'INSERT OR IGNORE INTO upload_receipts (variant_id, request_key, source_sha256, fingerprint, release_id, created_at) VALUES (?, ?, ?, ?, ?, ?)',
          ).bind(rel.variant_id, String(s.request_key), String(s.source_sha256 || ''), '', rel.id, now),
        )
      }
      completeStmts.push(
        env.DB.prepare("UPDATE upload_sessions SET status = 'done', updated_at = ? WHERE id = ?").bind(now, String(s.id)),
        env.DB.prepare('SELECT * FROM products WHERE id = ? LIMIT 1').bind(String(s.product_id)),
      )
      const completeRes = await env.DB.batch(completeStmts)
      const p = (completeRes[completeRes.length - 1]?.results?.[0] as ProductRow | undefined) ?? null
      if (p && p.retain_releases > 0) await pruneRetention(env, rel.variant_id, rel.id, p.retain_releases)
      return okResponse(await buildDirectUploadView(req, env, { ...s, status: 'done', updated_at: now }), 202)
    }

    if (method === 'GET' && (m = pathname.match(/^\/admin\/api\/uploads\/([^/]+)$/))) {
      const s = await env.DB.prepare('SELECT * FROM upload_sessions WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<Record<string, unknown>>()
      if (!s || !canAccessProduct(principal, String(s.product_id))) return errResponse(404, 'NOT_FOUND', 'upload not found')
      return okResponse(await buildDirectUploadView(req, env, s))
    }

    // Share Links
    if (method === 'GET' && (m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/share-links$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      const domains = resolvePublicDomains(env, await loadSettings(env), req)
      const res = await env.DB.prepare('SELECT * FROM share_links WHERE product_id = ? ORDER BY created_at DESC').bind(p.id).all<Record<string, unknown>>()
      const now = Date.now()
      return okResponse({
        items: (res.results ?? []).map((l) => ({
          id: l.id,
          label: l.label,
          expires_at: l.expires_at,
          created_at: l.created_at,
          expired: now >= Date.parse(String(l.expires_at)),
          url: `${domains.primary}/products/${productPathKey(p)}?s=${String(l.token)}`,
        })),
      })
    }
    if (method === 'POST' && (m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/share-links$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      const body = await parseJSON(req)
      const days = Number(body?.days)
      const label = typeof body?.label === 'string' ? body.label.trim() : ''
      if (!Number.isInteger(days) || days < 1 || days > 365 || label.length > 128) {
        return errResponse(400, 'BAD_REQUEST', 'days must be 1 to 365 and label at most 128 characters')
      }
      const now = new Date()
      const exp = new Date(now.getTime() + days * 24 * 60 * 60 * 1000)
      const id = `shl_${randomHex(8)}`
      const tok = randomHex(16)
      await env.DB.prepare('INSERT INTO share_links (id, product_id, token, label, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?)')
        .bind(id, p.id, tok, label, exp.toISOString(), now.toISOString())
        .run()
      const domains = resolvePublicDomains(env, await loadSettings(env), req)
      return okResponse({ link: { id, label, expires_at: exp.toISOString(), created_at: now.toISOString(), expired: false, url: `${domains.primary}/products/${productPathKey(p)}?s=${tok}` } }, 201)
    }
    if (method === 'DELETE' && (m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/share-links\/([^/]+)$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      const res = await env.DB.prepare('DELETE FROM share_links WHERE id = ? AND product_id = ?')
        .bind(decodeURIComponent(m[2]), p.id)
        .run()
      if (!res.meta?.changes) return errResponse(404, 'NOT_FOUND', 'share link not found')
      return okResponse({ deleted: true })
    }

    // Product Webhooks
    if ((m = pathname.match(/^\/admin\/api\/products\/([^/]+)\/webhook(\/test)?$/))) {
      const p = await findProduct(env, decodeURIComponent(m[1]))
      if (!p || !canAccessProduct(principal, p.id)) return errResponse(404, 'NOT_FOUND', 'product not found')
      if (m[2] === '/test' && method === 'POST') {
        const h = await env.DB.prepare('SELECT kind, url, secret FROM product_webhooks WHERE product_id = ? LIMIT 1')
          .bind(p.id)
          .first<{ kind: string; url: string; secret: string }>()
        if (!h) return errResponse(404, 'NOT_FOUND', 'webhook not configured')
        const domains = resolvePublicDomains(env, await loadSettings(env), req)
        await sendWebhook(
          { kind: h.kind === 'dingtalk' ? 'dingtalk' : 'json', url: h.url, secret: h.secret || '' },
          { event: 'test', product: { id: p.id, slug: p.slug, name: p.name, url: `${domains.primary}/products/${productPathKey(p)}` }, releases: [] },
        )
        return okResponse({ sent: true })
      }
      if (method === 'GET') {
        const h = await env.DB.prepare('SELECT kind, url, secret FROM product_webhooks WHERE product_id = ? LIMIT 1')
          .bind(p.id)
          .first<{ kind: string; url: string; secret: string }>()
        if (!h) return okResponse({ configured: false, secret_set: false })
        return okResponse({ configured: true, kind: h.kind, host: new URL(h.url).host, secret_set: Boolean(h.secret) })
      }
      if (method === 'PUT') {
        const body = await parseJSON(req)
        const existing = await env.DB.prepare('SELECT url, secret, notified_at FROM product_webhooks WHERE product_id = ? LIMIT 1')
          .bind(p.id)
          .first<{ url: string; secret: string; notified_at: string }>()
        const kind = typeof body?.kind === 'string' ? body.kind.trim().toLowerCase() : ''
        if (kind !== 'dingtalk' && kind !== 'json') {
          return errResponse(400, 'INVALID_REQUEST', 'kind must be dingtalk or json')
        }
        const hookURL = (typeof body?.url === 'string' ? body.url.trim() : '') || existing?.url || ''
        if (!hookURL) return errResponse(400, 'INVALID_REQUEST', 'webhook url is required')
        if (!isValidHTTPURL(hookURL)) return errResponse(400, 'INVALID_REQUEST', 'webhook url must be http or https')
        const secret = (typeof body?.secret === 'string' ? body.secret.trim() : '') || existing?.secret || ''
        const now = new Date().toISOString()
        const notifiedAt = existing?.notified_at || now
        await env.DB.prepare(
          'INSERT INTO product_webhooks (product_id, kind, url, secret, notified_at, updated_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(product_id) DO UPDATE SET kind=excluded.kind, url=excluded.url, secret=excluded.secret, updated_at=excluded.updated_at',
        )
          .bind(p.id, kind, hookURL, secret, notifiedAt, now)
          .run()
        return okResponse({ configured: true, kind, host: new URL(hookURL).host, secret_set: Boolean(secret) })
      }
      if (method === 'DELETE') {
        await env.DB.prepare('DELETE FROM product_webhooks WHERE product_id = ?').bind(p.id).run()
        return okResponse({ configured: false, secret_set: false })
      }
    }

    // Detected Issues (member-scoped)
    if (method === 'GET' && pathname === '/admin/api/detected-issues') {
      const res = await env.DB.prepare('SELECT * FROM detected_issues ORDER BY last_seen_at DESC LIMIT 50').all<Record<string, unknown>>()
      const items: Record<string, unknown>[] = []
      for (const row of res.results ?? []) {
        if (await canAccessDetectedIssue(env, principal, row)) items.push(row)
      }
      return okResponse({ items, total: items.length })
    }
    if (method === 'GET' && (m = pathname.match(/^\/admin\/api\/detected-issues\/([^/]+)$/))) {
      const row = await env.DB.prepare('SELECT * FROM detected_issues WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<Record<string, unknown>>()
      if (!row || !(await canAccessDetectedIssue(env, principal, row))) {
        return errResponse(404, 'NOT_FOUND', 'detected issue not found')
      }
      return okResponse({ issue: row })
    }
    if (method === 'POST' && (m = pathname.match(/^\/admin\/api\/detected-issues\/([^/]+)\/status$/))) {
      const row = await env.DB.prepare('SELECT * FROM detected_issues WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<Record<string, unknown>>()
      if (!row || !(await canAccessDetectedIssue(env, principal, row))) {
        return errResponse(404, 'NOT_FOUND', 'detected issue not found')
      }
      const body = await parseJSON(req)
      const status = typeof body?.status === 'string' ? body.status.trim().toLowerCase() : ''
      if (!['open', 'reported', 'dismissed'].includes(status)) {
        return errResponse(400, 'BAD_REQUEST', 'status must be open, reported, or dismissed')
      }
      const sets = ['status = ?']
      const vals: unknown[] = [status]
      const repURL = typeof body?.reported_url === 'string' ? body.reported_url.trim() : ''
      if (repURL) {
        if (!isValidHTTPURL(repURL)) return errResponse(400, 'BAD_REQUEST', 'reported_url must be a valid http or https URL')
        sets.push('reported_url = ?')
        vals.push(repURL)
      }
      vals.push(String(row.id))
      await env.DB.prepare(`UPDATE detected_issues SET ${sets.join(', ')} WHERE id = ?`).bind(...vals).run()
      const updated = await env.DB.prepare('SELECT * FROM detected_issues WHERE id = ? LIMIT 1')
        .bind(String(row.id))
        .first<Record<string, unknown>>()
      return okResponse({ issue: updated })
    }

    // Admin-only routes (strict boundary matching internal/server/router.go)
    if (!principal.admin) {
      if (
        pathname === '/admin/api/settings' ||
        pathname === '/admin/api/admin-webhook' ||
        pathname.startsWith('/admin/api/admin-webhook/') ||
        pathname === '/admin/api/tokens' ||
        pathname.startsWith('/admin/api/tokens/') ||
        pathname === '/admin/api/events' ||
        pathname === '/admin/api/ios_devices' ||
        pathname.startsWith('/admin/api/ios_devices/') ||
        pathname === '/admin/api/devices' ||
        pathname.startsWith('/admin/api/devices/') ||
        pathname === '/admin/api/ios_variants' ||
        pathname === '/admin/api/apple/status' ||
        pathname === '/admin/api/signing/secrets' ||
        /^\/admin\/api\/variants\/[^/]+\/signing$/.test(pathname) ||
        pathname.startsWith('/admin/exports/')
      ) {
        return errResponse(403, 'FORBIDDEN', 'admin token required')
      }
    }

    if (method === 'GET' && pathname === '/admin/api/settings') {
      const s = await loadSettings(env)
      if (!s) return errResponse(404, 'SETTINGS_NOT_FOUND', 'System settings not found')
      return okResponse(formatSettingsResponse(s))
    }
    if (method === 'PUT' && pathname === '/admin/api/settings') {
      const body = await parseJSON(req)
      if (!body) return errResponse(400, 'INVALID_REQUEST', 'Invalid request body')
      const primaryDomain = typeof body.primary_domain === 'string' ? trimDomainURL(body.primary_domain) : ''
      const org = typeof body.organization === 'string' ? body.organization.trim() : ''
      if (!primaryDomain || !org) {
        return errResponse(400, 'INVALID_REQUEST', 'Primary domain and organization are required')
      }
      const existing = await loadSettings(env)
      const secArr = Array.isArray(body.secondary_domains)
        ? body.secondary_domains.map((d) => trimDomainURL(String(d))).filter(Boolean)
        : []
      const storageType = typeof body.storage_type === 'string' ? body.storage_type : existing?.storage_type || 's3'
      const uploadDomain = typeof body.upload_domain === 'string' ? trimDomainURL(body.upload_domain) : existing?.upload_domain || ''
      const s3Endpoint = typeof body.s3_endpoint === 'string' ? body.s3_endpoint : existing?.s3_endpoint || ''
      const s3Bucket = typeof body.s3_bucket === 'string' ? body.s3_bucket : existing?.s3_bucket || ''
      const s3AccessKey = typeof body.s3_access_key === 'string' ? body.s3_access_key : existing?.s3_access_key || ''
      const s3SecretKey = typeof body.s3_secret_key === 'string' ? body.s3_secret_key : existing?.s3_secret_key || ''
      const s3PublicURL = typeof body.s3_public_url === 'string' ? trimDomainURL(body.s3_public_url) : existing?.s3_public_url || ''
      const appleKeyID = typeof body.apple_key_id === 'string' && body.apple_key_id ? body.apple_key_id : existing?.apple_key_id || ''
      const appleIssuerID = typeof body.apple_issuer_id === 'string' && body.apple_issuer_id ? body.apple_issuer_id : existing?.apple_issuer_id || ''
      const applePrivateKey = typeof body.apple_private_key === 'string' && body.apple_private_key ? body.apple_private_key : existing?.apple_private_key || ''
      const appleTeamID = typeof body.apple_team_id === 'string' && body.apple_team_id ? body.apple_team_id : existing?.apple_team_id || ''
      let backupInterval = Number(existing?.backup_interval_hours || 24)
      if (typeof body.backup_interval_hours === 'number') {
        if (!Number.isInteger(body.backup_interval_hours) || body.backup_interval_hours < 1 || body.backup_interval_hours > 168) {
          return errResponse(400, 'INVALID_REQUEST', 'backup_interval_hours must be between 1 and 168')
        }
        backupInterval = body.backup_interval_hours
      }
      let backupKeep = Number(existing?.backup_keep || 7)
      if (typeof body.backup_keep === 'number') {
        if (!Number.isInteger(body.backup_keep) || body.backup_keep < 1 || body.backup_keep > 365) {
          return errResponse(400, 'INVALID_REQUEST', 'backup_keep must be between 1 and 365')
        }
        backupKeep = body.backup_keep
      }
      const backupEnabled = body.backup_enabled === undefined ? Boolean(existing?.backup_enabled) : Boolean(body.backup_enabled)
      if (backupEnabled && (!s3Endpoint || !s3Bucket || !s3AccessKey || !s3SecretKey)) {
        return errResponse(400, 'INVALID_REQUEST', 'backups need S3 storage configured')
      }
      const now = new Date().toISOString()
      await env.DB.prepare(
        'INSERT INTO system_settings (id, primary_domain, secondary_domains, organization, updated_at, storage_type, upload_domain, s3_endpoint, s3_bucket, s3_access_key, s3_secret_key, s3_public_url, apple_key_id, apple_issuer_id, apple_private_key, apple_team_id, backup_enabled, backup_interval_hours, backup_keep) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET primary_domain=excluded.primary_domain, secondary_domains=excluded.secondary_domains, organization=excluded.organization, updated_at=excluded.updated_at, storage_type=excluded.storage_type, upload_domain=excluded.upload_domain, s3_endpoint=excluded.s3_endpoint, s3_bucket=excluded.s3_bucket, s3_access_key=excluded.s3_access_key, s3_secret_key=excluded.s3_secret_key, s3_public_url=excluded.s3_public_url, apple_key_id=excluded.apple_key_id, apple_issuer_id=excluded.apple_issuer_id, apple_private_key=excluded.apple_private_key, apple_team_id=excluded.apple_team_id, backup_enabled=excluded.backup_enabled, backup_interval_hours=excluded.backup_interval_hours, backup_keep=excluded.backup_keep',
      )
        .bind(
          'default', primaryDomain, JSON.stringify(secArr), org, now,
          storageType, uploadDomain, s3Endpoint, s3Bucket, s3AccessKey, s3SecretKey, s3PublicURL,
          appleKeyID, appleIssuerID, applePrivateKey, appleTeamID,
          backupEnabled ? 1 : 0, backupInterval, backupKeep,
        )
        .run()
      const fresh = (await loadSettings(env))!
      return okResponse(formatSettingsResponse(fresh))
    }

    // Admin device webhook
    if (pathname === '/admin/api/admin-webhook' || pathname === '/admin/api/admin-webhook/test') {
      const adminHookID = 'device_pending'
      if (pathname === '/admin/api/admin-webhook/test' && method === 'POST') {
        const h = await env.DB.prepare('SELECT kind, url, secret FROM admin_webhooks WHERE id = ? LIMIT 1')
          .bind(adminHookID)
          .first<{ kind: string; url: string; secret: string }>()
        if (!h) return errResponse(404, 'NOT_FOUND', 'webhook not configured')
        const domains = resolvePublicDomains(env, await loadSettings(env), req)
        await sendWebhook(
          { kind: h.kind === 'dingtalk' ? 'dingtalk' : 'json', url: h.url, secret: h.secret || '' },
          {
            event: 'test',
            product: { id: '', slug: '', name: 'AOTA', url: `${domains.primary}/admin` },
            releases: [],
            device: { id: 'dev_test', name: 'Test iPhone', model: 'iPhone16,1', os_version: '18.0', admin_url: `${domains.primary}/admin` },
          },
        )
        return okResponse({ sent: true })
      }
      if (method === 'GET') {
        const h = await env.DB.prepare('SELECT kind, url, secret FROM admin_webhooks WHERE id = ? LIMIT 1')
          .bind(adminHookID)
          .first<{ kind: string; url: string; secret: string }>()
        if (!h) return okResponse({ configured: false, secret_set: false })
        return okResponse({ configured: true, kind: h.kind, host: new URL(h.url).host, secret_set: Boolean(h.secret) })
      }
      if (method === 'PUT') {
        const body = await parseJSON(req)
        const existing = await env.DB.prepare('SELECT url, secret FROM admin_webhooks WHERE id = ? LIMIT 1')
          .bind(adminHookID)
          .first<{ url: string; secret: string }>()
        const kind = typeof body?.kind === 'string' ? body.kind.trim().toLowerCase() : ''
        if (kind !== 'dingtalk' && kind !== 'json') {
          return errResponse(400, 'INVALID_REQUEST', 'kind must be dingtalk or json')
        }
        const hookURL = (typeof body?.url === 'string' ? body.url.trim() : '') || existing?.url || ''
        if (!hookURL) return errResponse(400, 'INVALID_REQUEST', 'webhook url is required')
        if (!isValidHTTPURL(hookURL)) return errResponse(400, 'INVALID_REQUEST', 'webhook url must be http or https')
        const secret = (typeof body?.secret === 'string' ? body.secret.trim() : '') || existing?.secret || ''
        await env.DB.prepare(
          'INSERT INTO admin_webhooks (id, kind, url, secret, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET kind=excluded.kind, url=excluded.url, secret=excluded.secret, updated_at=excluded.updated_at',
        )
          .bind(adminHookID, kind, hookURL, secret, new Date().toISOString())
          .run()
        return okResponse({ configured: true, kind, host: new URL(hookURL).host, secret_set: Boolean(secret) })
      }
      if (method === 'DELETE') {
        await env.DB.prepare('DELETE FROM admin_webhooks WHERE id = ?').bind(adminHookID).run()
        return okResponse({ configured: false, secret_set: false })
      }
    }

    if (method === 'GET' && pathname === '/admin/api/ios_variants') {
      const res = await env.DB.prepare(
        "SELECT v.id, v.identifier, v.display_name, v.product_id, p.name AS product_name FROM variants v INNER JOIN products p ON p.id = v.product_id WHERE v.platform = 'ios' ORDER BY v.created_at ASC",
      ).all<Record<string, unknown>>()
      return okResponse({
        items: (res.results ?? []).map((r) => ({
          id: r.id,
          identifier: r.identifier || '',
          display_name: r.display_name || '',
          product_id: r.product_id,
          product_name: r.product_name || '',
        })),
      })
    }

    if (method === 'GET' && pathname === '/admin/api/events') {
      const { limit, offset } = parseLimitOffset(url, 100, 1000)
      const clauses: string[] = []
      const args: unknown[] = []
      for (const col of ['product_id', 'app_id', 'variant_id', 'release_id', 'session_id', 'device_id', 'type', 'status', 'error_code']) {
        const val = url.searchParams.get(col)
        if (val) {
          clauses.push(`${col} = ?`)
          args.push(val)
        }
      }
      const where = clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''
      const cntRow = await env.DB.prepare(`SELECT COUNT(*) AS cnt FROM events ${where}`).bind(...args).first<{ cnt: number }>()
      const res = await env.DB.prepare(`SELECT * FROM events ${where} ORDER BY ts DESC LIMIT ? OFFSET ?`)
        .bind(...args, limit, offset)
        .all<Record<string, unknown>>()
      const rows = res.results ?? []
      const devIDs = Array.from(new Set(rows.map((e) => String(e.device_id || '')).filter(Boolean)))
      const devNames = new Map<string, string>()
      if (devIDs.length > 0) {
        const stmts: D1PreparedStatement[] = []
        for (let i = 0; i < devIDs.length; i += D1_IN_CHUNK) {
          const chunk = devIDs.slice(i, i + D1_IN_CHUNK)
          const ph = chunk.map(() => '?').join(',')
          stmts.push(env.DB.prepare(`SELECT id, device_name FROM ios_devices WHERE id IN (${ph})`).bind(...chunk))
        }
        const batchRes = await env.DB.batch<{ id: string; device_name: string }>(stmts)
        for (const r of batchRes) {
          for (const d of r.results ?? []) {
            devNames.set(d.id, d.device_name || '')
          }
        }
      }
      const items = rows.map((e) => ({
        ...e,
        device_name: devNames.get(String(e.device_id || '')) || '',
      }))
      return okResponse({ items, total: Number(cntRow?.cnt ?? 0) })
    }

    if (method === 'GET' && pathname === '/admin/api/ios_devices') {
      const { limit, offset } = parseLimitOffset(url, 100, 1000)
      const joins: string[] = []
      const clauses: string[] = []
      const args: unknown[] = []
      const vid = url.searchParams.get('variant_id')
      if (vid) {
        joins.push('INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id')
        clauses.push('device_app_bindings.variant_id = ?')
        args.push(vid)
      }
      const q = (url.searchParams.get('q') || '').trim()
      if (q) {
        const like = `%${q}%`
        clauses.push('(ios_devices.ud_id LIKE ? OR ios_devices.device_name LIKE ? OR ios_devices.model LIKE ? OR ios_devices.os_version LIKE ?)')
        args.push(like, like, like, like)
      }
      const sqlTail = `${joins.join(' ')} ${clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''}`
      const cntRow = await env.DB.prepare(`SELECT COUNT(*) AS cnt FROM ios_devices ${sqlTail}`).bind(...args).first<{ cnt: number }>()
      const res = await env.DB.prepare(`SELECT ios_devices.* FROM ios_devices ${sqlTail} ORDER BY ios_devices.created_at DESC LIMIT ? OFFSET ?`)
        .bind(...args, limit, offset)
        .all<Record<string, unknown>>()
      const items = (res.results ?? []).map((d) => ({
        id: d.id,
        udid: d.ud_id,
        device_name: d.device_name || '',
        model: d.model || '',
        model_name: d.model || '',
        os_version: d.os_version || '',
        created_at: d.created_at,
        verified_at: d.verified_at,
        apple_registered: Boolean(d.apple_registered),
        apple_registered_at: d.apple_registered_at || undefined,
        apple_device_id: d.apple_device_id || undefined,
      }))
      return okResponse({ items, total: Number(cntRow?.cnt ?? 0) })
    }

    if ((method === 'PATCH' || method === 'PUT') && (m = pathname.match(/^\/admin\/api\/(?:ios_)?devices\/([^/]+)$/))) {
      const body = await parseJSON(req)
      if (!body) {
        return errResponse(400, 'BAD_REQUEST', 'invalid JSON payload')
      }
      let rawName: unknown
      if ('device_name' in body && body.device_name !== undefined && body.device_name !== null) {
        rawName = body.device_name
      } else if ('name' in body && body.name !== undefined && body.name !== null) {
        rawName = body.name
      } else {
        return errResponse(400, 'BAD_REQUEST', 'device_name is required')
      }
      const name = typeof rawName === 'string' ? rawName.trim() : ''
      if (!validDeviceName(name)) {
        return errResponse(400, 'BAD_REQUEST', 'device_name must be 1 to 128 characters without control characters')
      }
      const deviceID = decodeURIComponent(m[1]).trim()
      if (!deviceID) {
        return errResponse(400, 'BAD_REQUEST', 'device id is required')
      }
      const dev = await env.DB.prepare('SELECT * FROM ios_devices WHERE id = ? LIMIT 1')
        .bind(deviceID)
        .first<Record<string, unknown>>()
      if (!dev) return errResponse(404, 'NOT_FOUND', 'device not found')
      await env.DB.prepare('UPDATE ios_devices SET device_name = ? WHERE id = ?').bind(name, deviceID).run()
      const appleRegistered = Boolean(dev.apple_registered)
      const appleDeviceID = String(dev.apple_device_id || '')
      const out: Record<string, unknown> = {
        id: dev.id,
        udid: dev.ud_id,
        device_name: name,
        model: dev.model || '',
        model_name: dev.model || '',
        os_version: dev.os_version || '',
        created_at: dev.created_at,
        verified_at: dev.verified_at,
        apple_registered: appleRegistered,
        apple_registered_at: dev.apple_registered_at || undefined,
        apple_device_id: appleDeviceID || undefined,
      }
      if (appleDeviceID || appleRegistered) {
        out.apple_portal_synced = false
        out.note = 'Local AOTA display name updated; Apple Developer Portal device name is not automatically modified.'
      }
      return okResponse(out)
    }

    if (method === 'GET' && pathname === '/admin/api/apple/status') {
      const s = await loadSettings(env)
      const configured = Boolean(s?.apple_key_id && s?.apple_issuer_id && s?.apple_private_key)
      return okResponse({
        configured,
        connected: false,
        message: 'Apple Developer API requires the Go aota-server (deploy on Google Cloud Run or Docker/VPS)',
      })
    }

    if (method === 'GET' && pathname === '/admin/api/signing/secrets') {
      const res = await env.DB.prepare('SELECT scope, name, updated_at FROM signing_secrets ORDER BY scope, name')
        .all<{ scope: string; name: string; updated_at: string }>()
      return okResponse({
        items: res.results ?? [],
        secret_key_configured: Boolean(env.SECRET_KEY),
      })
    }

    if (method === 'GET' && (m = pathname.match(/^\/admin\/api\/variants\/([^/]+)\/signing$/))) {
      const v = await env.DB.prepare('SELECT id FROM variants WHERE id = ? LIMIT 1')
        .bind(decodeURIComponent(m[1]))
        .first<{ id: string }>()
      if (!v) return errResponse(404, 'NOT_FOUND', 'variant not found')
      const pol = await env.DB.prepare('SELECT variant_id, identifier, key_alias, disabled, updated_at FROM signing_policies WHERE variant_id = ? LIMIT 1')
        .bind(v.id)
        .first<{ variant_id: string; identifier: string; key_alias: string; disabled: number; updated_at: string }>()
      const enabled = Boolean(pol && !pol.disabled)
      return okResponse({
        enabled,
        default: false,
        policy: enabled ? { variant_id: pol!.variant_id, identifier: pol!.identifier, key_alias: pol!.key_alias, updated_at: pol!.updated_at } : null,
      })
    }

    if (method === 'GET' && pathname === '/admin/api/tokens') {
      const res = await env.DB.prepare('SELECT id, name, token_prefix, created_at, updated_at FROM access_tokens ORDER BY created_at ASC')
        .all<{ id: string; name: string; token_prefix: string; created_at: string; updated_at: string }>()
      return okResponse({ items: await formatTokenItems(env, res.results ?? []) })
    }
    if (method === 'POST' && pathname === '/admin/api/tokens') {
      const body = await parseJSON(req)
      const name = typeof body?.name === 'string' ? body.name.trim() : ''
      if (!name || Array.from(name).length > 128) return errResponse(400, 'BAD_REQUEST', 'name must be 1 to 128 characters')
      const rawPids = Array.isArray(body?.product_ids) ? (body!.product_ids as string[]) : []
      const resProds = await resolveProductsByKeys(env, rawPids)
      if ('missing' in resProds) {
        return errResponse(400, 'BAD_REQUEST', `product not found: ${resProds.missing}`)
      }
      const resolved = resProds.products
      const secret = `ffp_${randomHex(24)}`
      const id = `tok_${randomHex(8)}`
      const now = new Date().toISOString()
      const tokenHash = await sha256Hex(secret)
      const prefix = secret.slice(0, 12)
      await env.DB.batch([
        env.DB.prepare(
          'INSERT INTO access_tokens (id, name, token_hash, token_prefix, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)',
        ).bind(id, name, tokenHash, prefix, now, now),
        ...buildTokenGrantInsertStmts(env, id, resolved),
      ])
      const item = formatTokenWithProducts({ id, name, token_prefix: prefix, created_at: now, updated_at: now }, resolved)
      return okResponse({ token: { ...item, token: secret } }, 201)
    }
    if ((m = pathname.match(/^\/admin\/api\/tokens\/([^/]+)$/)) && (method === 'PUT' || method === 'DELETE')) {
      const tid = decodeURIComponent(m[1])
      const existing = await env.DB.prepare('SELECT id, name, token_prefix, created_at, updated_at FROM access_tokens WHERE id = ? LIMIT 1')
        .bind(tid)
        .first<{ id: string; name: string; token_prefix: string; created_at: string; updated_at: string }>()
      if (!existing) return errResponse(404, 'NOT_FOUND', 'token not found')
      if (method === 'DELETE') {
        await env.DB.batch([
          env.DB.prepare('DELETE FROM access_token_products WHERE token_id = ?').bind(tid),
          env.DB.prepare('DELETE FROM access_tokens WHERE id = ?').bind(tid),
        ])
        return okResponse({ deleted: true })
      }
      const body = await parseJSON(req)
      if (!body) return errResponse(400, 'BAD_REQUEST', 'invalid token payload')
      let name = existing.name
      if (typeof body.name === 'string') {
        name = body.name.trim()
        if (!name || Array.from(name).length > 128) return errResponse(400, 'BAD_REQUEST', 'name must be 1 to 128 characters')
      }
      const now = new Date().toISOString()
      if (Array.isArray(body.product_ids)) {
        const resProds = await resolveProductsByKeys(env, body.product_ids as string[])
        if ('missing' in resProds) {
          return errResponse(400, 'BAD_REQUEST', `product not found: ${resProds.missing}`)
        }
        const resolved = resProds.products
        await env.DB.batch([
          env.DB.prepare('DELETE FROM access_token_products WHERE token_id = ?').bind(tid),
          ...buildTokenGrantInsertStmts(env, tid, resolved),
          env.DB.prepare('UPDATE access_tokens SET name = ?, updated_at = ? WHERE id = ?').bind(name, now, tid),
        ])
        const item = formatTokenWithProducts({ ...existing, name, updated_at: now }, resolved)
        return okResponse({ token: item })
      }
      await env.DB.prepare('UPDATE access_tokens SET name = ?, updated_at = ? WHERE id = ?').bind(name, now, tid).run()
      const [item] = await formatTokenItems(env, [{ ...existing, name, updated_at: now }])
      return okResponse({ token: item })
    }
    if (method === 'POST' && (m = pathname.match(/^\/admin\/api\/tokens\/([^/]+)\/rotate$/))) {
      const tid = decodeURIComponent(m[1])
      const existing = await env.DB.prepare('SELECT id, name, token_prefix, created_at, updated_at FROM access_tokens WHERE id = ? LIMIT 1')
        .bind(tid)
        .first<{ id: string; name: string; token_prefix: string; created_at: string; updated_at: string }>()
      if (!existing) return errResponse(404, 'NOT_FOUND', 'token not found')
      const secret = `ffp_${randomHex(24)}`
      const prefix = secret.slice(0, 12)
      const now = new Date().toISOString()
      await env.DB.prepare('UPDATE access_tokens SET token_hash = ?, token_prefix = ?, token_ciphertext = NULL, updated_at = ? WHERE id = ?')
        .bind(await sha256Hex(secret), prefix, now, tid)
        .run()
      const [item] = await formatTokenItems(env, [{ ...existing, token_prefix: prefix, updated_at: now }])
      return okResponse({ token: { ...item, token: secret } })
    }

    // CSV Exports (Admin only, formula-injection neutralized)
    if (method === 'GET' && pathname === '/admin/exports/releases.csv') {
      const clauses: string[] = []
      const args: unknown[] = []
      for (const col of ['app_id', 'variant_id']) {
        const val = url.searchParams.get(col)
        if (val) {
          clauses.push(`${col} = ?`)
          args.push(val)
        }
      }
      const where = clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''
      const res = await env.DB.prepare(`SELECT * FROM releases ${where} ORDER BY build DESC, created_at DESC LIMIT 5000`)
        .bind(...args)
        .all<ReleaseRow>()
      return csvResponse(
        'releases.csv',
        ['app_id', 'variant_id', 'release_id', 'version', 'build', 'created_at', 'size_bytes', 'sha256', 'download_count', 'channel'],
        (res.results ?? []).map((r) => [
          r.app_id || '', r.variant_id || '', r.id || '', r.version || '', String(r.build || 0),
          formatDateTimeCSV(r.created_at), String(r.size_bytes || 0), r.sha256 || '', String(r.download_count || 0), r.channel || '',
        ]),
      )
    }
    if (method === 'GET' && pathname === '/admin/exports/events.csv') {
      const clauses: string[] = []
      const args: unknown[] = []
      for (const col of ['product_id', 'app_id', 'variant_id', 'release_id', 'session_id', 'device_id', 'type', 'status', 'error_code']) {
        const val = url.searchParams.get(col)
        if (val) {
          clauses.push(`${col} = ?`)
          args.push(val)
        }
      }
      const where = clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''
      const res = await env.DB.prepare(`SELECT * FROM events ${where} ORDER BY ts DESC LIMIT 5000`)
        .bind(...args)
        .all<Record<string, unknown>>()
      return csvResponse(
        'events.csv',
        ['ts', 'type', 'app_id', 'variant_id', 'release_id', 'ip', 'ua', 'extra', 'product_id', 'session_id', 'device_id', 'status', 'error_code', 'duration_ms'],
        (res.results ?? []).map((e) => [
          formatDateTimeCSV(e.ts), String(e.type || ''), String(e.app_id || ''), String(e.variant_id || ''), String(e.release_id || ''),
          String(e.ip || ''), String(e.ua || ''), String(e.extra || ''), String(e.product_id || ''), String(e.session_id || ''),
          String(e.device_id || ''), String(e.status || ''), String(e.error_code || ''), String(e.duration_ms || 0),
        ]),
      )
    }
    if (method === 'GET' && pathname === '/admin/exports/ios_devices.csv') {
      const joins: string[] = []
      const clauses: string[] = []
      const args: unknown[] = []
      const appID = url.searchParams.get('app_id')
      const vid = url.searchParams.get('variant_id')
      if (appID || vid) {
        joins.push('INNER JOIN device_app_bindings ON device_app_bindings.ud_id = ios_devices.ud_id')
        if (appID) {
          clauses.push('device_app_bindings.app_id = ?')
          args.push(appID)
        }
        if (vid) {
          clauses.push('device_app_bindings.variant_id = ?')
          args.push(vid)
        }
      }
      const sqlTail = `${joins.join(' ')} ${clauses.length > 0 ? `WHERE ${clauses.join(' AND ')}` : ''}`
      const res = await env.DB.prepare(`SELECT ios_devices.* FROM ios_devices ${sqlTail} ORDER BY ios_devices.created_at DESC LIMIT 5000`)
        .bind(...args)
        .all<Record<string, unknown>>()
      return csvResponse(
        'ios_devices.csv',
        ['udid', 'device_name', 'model', 'os_version', 'created_at', 'verified_at'],
        (res.results ?? []).map((d) => [
          String(d.ud_id || ''), String(d.device_name || ''), String(d.model || ''), String(d.os_version || ''),
          formatDateTimeCSV(d.created_at), formatDateTimeCSV(d.verified_at),
        ]),
      )
    }

    return computeRequired(`${method} ${pathname}`)
  }

  return errResponse(404, 'NOT_FOUND', 'not found')
}
