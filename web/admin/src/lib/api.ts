import i18n from '../i18n'
import type {
  AccessMode, AccessToken, AdminRelease, AdminVariant, BackupResult, BatchRegisterResult, EventItem,
  IOSDevice, IOSVariantOption, ManualResignResult, ProductDetail, ProductIconResult, ProductSummary, ProductWebhook,
  ReleaseUpdateInput, ShareLink, SigningSecret, SystemSettings, TelemetrySummary, TelemetryTrace,
  VariantOption, VariantSigning, WebhookKind, WhoAmI,
} from '../types'

const TOKEN_KEY = 'aota_admin_token'
export const AUTH_ERROR_EVENT = 'aota:auth-error'
const enc = encodeURIComponent

export const getToken = (): string => { try { return localStorage.getItem(TOKEN_KEY) || '' } catch { return '' } }
export const setToken = (t: string): void => { try { localStorage.setItem(TOKEN_KEY, t) } catch {} }
export const clearToken = (): void => { try { localStorage.removeItem(TOKEN_KEY) } catch {} }

export class ApiError extends Error {
  constructor(message: string, public status: number, public code = '') { super(message) }
}

interface Envelope<T> { ok: boolean; data?: T; error?: { code?: string; message?: string } }

const ERR_MAP: Array<[RegExp, string]> = [
  [/file extension mismatch/i, 'errors.fileExtensionMismatch'],
  [/invalid archive/i, 'errors.invalidArchive'],
  [/missing app_file/i, 'errors.missingAppFile'],
  [/missing variant_id/i, 'errors.missingVariantId'],
  [/variant not found/i, 'errors.variantNotFound'],
  [/product not published/i, 'errors.productNotPublished'],
  [/product not found/i, 'errors.productNotFound'],
  [/slug already exists/i, 'errors.slugExists'],
  [/invalid product payload/i, 'errors.invalidProductPayload'],
  [/invalid variant payload/i, 'errors.invalidVariantPayload'],
  [/primary domain is required/i, 'errors.primaryDomainRequired'],
  [/organization is required/i, 'errors.organizationRequired'],
  [/settings not found/i, 'errors.settingsNotFound'],
  [/Apple API credentials not configured/i, 'errors.appleCredsNotConfigured'],
  [/Apple API not configured/i, 'errors.appleNotConfigured'],
  [/Failed to create client/i, 'errors.appleInvalidCreds'],
  [/webhook url is required/i, 'errors.webhookUrlRequired'],
  [/webhook url must be/i, 'errors.webhookUrlScheme'],
  [/webhook not configured/i, 'errors.webhookNotConfigured'],
  [/identifier must be the bundle ID/i, 'errors.invalidIdentifier'],
  [/Android signing requires key_alias/i, 'errors.androidKeyAliasRequired'],
  [/unsupported signing secret/i, 'errors.unsupportedSigningSecret'],
  [/password access requires a password/i, 'errors.passwordRequired'],
  [/password must be at most/i, 'errors.passwordTooLong'],
  [/days must be/i, 'errors.invalidShareDays'],
  [/share link not found/i, 'errors.shareLinkNotFound'],
  [/backups need S3/i, 'errors.backupsNeedS3'],
  [/backup is already running/i, 'errors.backupRunning'],
  [/backup_interval_hours must be/i, 'errors.invalidBackupInterval'],
  [/backup_keep must be/i, 'errors.invalidBackupKeep'],
  [/retain_releases must be/i, 'errors.invalidRetainReleases'],
  [/network/i, 'errors.networkError'],
]

export function translateApiMessage(message?: string, code?: string): string {
  const raw = message || ''
  const t = i18n.t.bind(i18n)
  if (code === 'PARSE_ERROR' || /parse error/i.test(raw)) return t('errors.parseError')
  if (code === 'SIGNING_FAILED') return t('errors.signingFailed', { raw })
  if (code === 'SIGNING_NOT_CONFIGURED') return t('errors.signingNotConfigured')
  if (code === 'LAN_ONLY') return t('errors.lanOnly')
  if (code === 'INVALID_PLATFORM') return t('errors.invalidPlatformResign')
  if (code === 'NOT_NOTARIZED') return t('errors.notNotarized')
  if (code === 'WEBHOOK_FAILED') return t('errors.webhookFailed', { raw })
  if (code === 'SECRET_KEY_MISSING') return t('errors.secretKeyMissing')
  if (code === 'IDENTITY_EXISTS') return t('errors.identityExists')
  if (code === 'APPLE_NOT_CONFIGURED') return t('errors.appleSettingsRequired')
  if (code === 'APPLE') return t('errors.appleRejected', { raw })
  if (code === 'TOO_LARGE') return t('errors.tooLarge')
  if (code === 'INVALID_ICON') return t('errors.invalidIcon')
  if (code === 'NO_ICON_FOUND') return t('errors.noIconFound')
  if (code === 'NO_RELEASES') return t('errors.noReleasesForIcon')
  if (code === 'BACKUP_FAILED') return t('errors.backupFailedWithMsg', { raw })
  const mappedKey = ERR_MAP.find(([p]) => p.test(raw))?.[1]
  return mappedKey ? t(mappedKey) : raw || t('errors.requestFailed')
}

const authFailed = (status: number) => { if (status === 401 || status === 403) window.dispatchEvent(new Event(AUTH_ERROR_EVENT)) }

async function api<T>(path: string, init: RequestInit = {}, tokenOverride?: string): Promise<T> {
  const headers = new Headers(init.headers)
  headers.set('X-Auth-Token', tokenOverride ?? getToken())
  if (init.body && !(init.body instanceof FormData)) headers.set('Content-Type', 'application/json')
  let res: Response
  try { res = await fetch(path, { ...init, headers }) } catch { throw new ApiError(i18n.t('errors.networkError'), 0, 'NETWORK') }
  let payload: Envelope<T>
  try { payload = (await res.json()) as Envelope<T> } catch { payload = { ok: false, error: { code: 'INVALID_RESPONSE', message: i18n.t('errors.invalidResponse') } } }
  if (!res.ok || !payload.ok) {
    if (tokenOverride === undefined) authFailed(res.status)
    const msg = tokenOverride !== undefined && res.status === 403 ? i18n.t('errors.invalidToken') : translateApiMessage(payload.error?.message, payload.error?.code)
    throw new ApiError(msg, res.status, payload.error?.code)
  }
  return payload.data as T
}

const jsonReq = <T>(path: string, method: string, body?: unknown) =>
  api<T>(path, { method, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) })

export const verifyToken = (token: string) => api<{ items: ProductSummary[]; total: number }>('/admin/api/products?limit=1', {}, token)
export const listProducts = async (): Promise<ProductSummary[]> => (await api<{ items: ProductSummary[]; total: number }>('/admin/api/products?limit=500')).items || []
export const getProduct = (id: string) => api<ProductDetail>(`/admin/api/products/${enc(id)}`)
export const createProduct = (input: { name: string; slug?: string; description?: string; published?: boolean }) => jsonReq<{ product: ProductDetail['product'] }>('/admin/api/products', 'POST', input)
export const updateProduct = (id: string, input: Partial<{ name: string; slug: string; description: string; published: boolean; retain_releases: number; access_mode: AccessMode; password: string }>) => jsonReq<{ product: ProductDetail['product'] }>(`/admin/api/products/${enc(id)}`, 'PUT', input)
export function uploadProductIcon(pid: string, file: File) {
  const form = new FormData()
  form.append('icon', file)
  return api<ProductIconResult>(`/admin/api/products/${enc(pid)}/icon`, { method: 'PUT', body: form })
}
export const refreshProductIcon = (pid: string, input?: { release_id?: string; variant_id?: string }) =>
  jsonReq<ProductIconResult>(`/admin/api/products/${enc(pid)}/icon/refresh`, 'POST', input)
export const deleteProduct = (id: string) => jsonReq<void>(`/admin/api/products/${enc(id)}`, 'DELETE')
export const createVariant = (pid: string, input: Partial<AdminVariant> & { platform: string }) => jsonReq<{ variant: AdminVariant }>(`/admin/api/products/${enc(pid)}/variants`, 'POST', input)
export const updateVariant = (id: string, input: Partial<AdminVariant>) => jsonReq<{ variant: AdminVariant }>(`/admin/api/variants/${enc(id)}`, 'PUT', input)
export const deleteVariant = (id: string) => jsonReq<void>(`/admin/api/variants/${enc(id)}`, 'DELETE')
export const updateRelease = (id: string, input: ReleaseUpdateInput) => jsonReq<{ release: AdminRelease }>(`/admin/api/releases/${enc(id)}`, 'PUT', input)
export const resignRelease = (id: string, input?: { no_lan_cache?: boolean }) => jsonReq<ManualResignResult>(`/admin/api/releases/${enc(id)}/resign`, 'POST', input)
export const deleteRelease = (id: string) => jsonReq<void>(`/admin/api/releases/${enc(id)}`, 'DELETE')
export const getProductWebhook = (pid: string) => api<ProductWebhook>(`/admin/api/products/${enc(pid)}/webhook`)
export const saveProductWebhook = (pid: string, input: { kind: WebhookKind; url?: string; secret?: string }) => jsonReq<ProductWebhook>(`/admin/api/products/${enc(pid)}/webhook`, 'PUT', input)
export const deleteProductWebhook = (pid: string) => jsonReq<ProductWebhook>(`/admin/api/products/${enc(pid)}/webhook`, 'DELETE')
export const listShareLinks = async (pid: string): Promise<ShareLink[]> => (await api<{ items: ShareLink[] }>(`/admin/api/products/${enc(pid)}/share-links`)).items || []
export const createShareLink = (pid: string, input: { days: number; label?: string }) => jsonReq<{ link: ShareLink }>(`/admin/api/products/${enc(pid)}/share-links`, 'POST', input)
export const deleteShareLink = (pid: string, id: string) => jsonReq<void>(`/admin/api/products/${enc(pid)}/share-links/${enc(id)}`, 'DELETE')
export const testProductWebhook = (pid: string) => jsonReq<{ sent: boolean }>(`/admin/api/products/${enc(pid)}/webhook/test`, 'POST')

export interface ParseResult {
  app_name?: string; bundle_id?: string; package_name?: string; version?: string; version_name?: string
  build?: string | number; version_code?: number; min_os?: string; min_sdk?: string; platform?: string
}

async function uploadBase(): Promise<string> {
  const d = ((await api<{ upload_domain?: string }>('/admin/api/upload-config')).upload_domain || '').trim().replace(/\/+$/, '')
  return !d || /^https?:\/\//i.test(d) ? d : `https://${d}`
}

export async function parseApp(file: File): Promise<ParseResult> {
  const form = new FormData()
  form.append('app_file', file)
  return api<ParseResult>(`${await uploadBase()}/admin/api/parse-app`, { method: 'POST', body: form })
}

export interface UploadResponse {
  app: { id: string; name: string; platform: string; bundle_id: string; product_id: string; variant_id: string }
  release: { id: string; version: string; build: number; created_at: string }
  urls: { page: string; release_page: string; download: string; ios_manifest?: string; ios_install?: string }
}

export async function uploadRelease(form: FormData, onProgress: (percent: number) => void): Promise<UploadResponse> {
  if (!form.has('client_source')) form.append('client_source', 'admin_web')
  const base = await uploadBase()
  return new Promise((resolve, reject) => {
    const req = new XMLHttpRequest()
    req.open('POST', `${base}/smart-upload`)
    req.setRequestHeader('X-Auth-Token', getToken())
    req.upload.onprogress = (e) => { if (e.lengthComputable) onProgress(Math.round((e.loaded / e.total) * 100)) }
    req.onload = () => {
      let payload: Envelope<UploadResponse> = { ok: false }
      try { payload = JSON.parse(req.responseText) as Envelope<UploadResponse> } catch {}
      authFailed(req.status)
      if (req.status >= 200 && req.status < 300 && payload.ok && payload.data) { onProgress(100); resolve(payload.data) }
      else reject(new ApiError(translateApiMessage(payload.error?.message, payload.error?.code), req.status, payload.error?.code))
    }
    req.onerror = () => reject(new ApiError(i18n.t('errors.uploadInterrupted'), 0, 'NETWORK'))
    req.send(form)
  })
}

export const listIOSDevices = (p: { q?: string; variantID?: string; limit?: number }) => {
  const q = new URLSearchParams({ limit: String(p.limit || 300) })
  if (p.q) q.set('q', p.q)
  if (p.variantID) q.set('variant_id', p.variantID)
  return api<{ items: IOSDevice[]; total: number }>(`/admin/api/ios_devices?${q}`)
}
export const listIOSVariants = async (): Promise<IOSVariantOption[]> => (await api<{ items: IOSVariantOption[] }>('/admin/api/ios_variants')).items || []
export const renameIOSDevice = (id: string, device_name: string) => jsonReq<{ device_name: string }>(`/admin/api/ios_devices/${enc(id)}`, 'PATCH', { device_name })
export const listVariants = async (): Promise<VariantOption[]> => (await api<{ items: VariantOption[] }>('/admin/api/variants')).items || []
export const registerDeviceToApple = (id: string) => jsonReq<{ message?: string; apple_device_id?: string; resigning?: number }>(`/admin/api/devices/${enc(id)}/register-apple`, 'POST')
export const addIOSDevice = (input: { udid: string; device_name: string; variant_id?: string }) =>
  jsonReq<{ id: string; apple_device_id?: string; resigning?: number }>('/admin/api/ios_devices', 'POST', input)
export const registerDevicesBatch = (ids: string[]) => jsonReq<{ success_count: number; fail_count: number; results: BatchRegisterResult[]; resigning?: number }>('/admin/api/devices/register-apple', 'POST', { device_ids: ids })

export interface EventFilters {
  type?: string
  productID?: string
  variantID?: string
  sessionID?: string
  deviceID?: string
  status?: string
  limit?: number
  offset?: number
  from?: string
  to?: string
}
export const listEvents = (f: EventFilters = {}) => {
  const q = new URLSearchParams({ limit: String(f.limit || 200) })
  if (f.type) q.set('type', f.type)
  if (f.productID) q.set('product_id', f.productID)
  if (f.variantID) q.set('variant_id', f.variantID)
  if (f.sessionID) q.set('session_id', f.sessionID)
  if (f.deviceID) q.set('device_id', f.deviceID)
  if (f.status) q.set('status', f.status)
  if (f.from) q.set('from', f.from)
  if (f.to) q.set('to', f.to)
  if (f.offset) q.set('offset', String(f.offset))
  return api<{ items: EventItem[]; total: number }>(`/admin/api/events?${q}`)
}

export interface TelemetrySummaryFilters {
  productID?: string
  variantID?: string
  releaseID?: string
  platform?: string
  days?: string
  from?: string
  to?: string
}
export const getTelemetrySummary = (f: TelemetrySummaryFilters = {}) => {
  const q = new URLSearchParams()
  if (f.productID) q.set('product_id', f.productID)
  if (f.variantID) q.set('variant_id', f.variantID)
  if (f.releaseID) q.set('release_id', f.releaseID)
  if (f.platform) q.set('platform', f.platform)
  if (f.days) q.set('days', f.days)
  if (f.from) q.set('from', f.from)
  if (f.to) q.set('to', f.to)
  const qs = q.toString()
  return api<TelemetrySummary>(`/admin/api/telemetry/summary${qs ? `?${qs}` : ''}`)
}

export const getTelemetryTrace = (p: { sessionID?: string; deviceID?: string; udid?: string; limit?: number }) => {
  const q = new URLSearchParams()
  if (p.sessionID) q.set('session_id', p.sessionID)
  if (p.deviceID) q.set('device_id', p.deviceID)
  if (p.udid) q.set('udid', p.udid)
  if (p.limit) q.set('limit', String(p.limit))
  return api<TelemetryTrace>(`/admin/api/telemetry/trace?${q}`)
}

export const whoAmI = () => api<WhoAmI>('/api/whoami')
export const listTokens = async (): Promise<AccessToken[]> => (await api<{ items: AccessToken[] }>('/admin/api/tokens')).items || []
export const createToken = (input: { name: string; product_ids: string[] }) => jsonReq<{ token: AccessToken }>('/admin/api/tokens', 'POST', input)
export const updateToken = (id: string, input: { name?: string; product_ids?: string[] }) => jsonReq<{ token: AccessToken }>(`/admin/api/tokens/${enc(id)}`, 'PUT', input)
export const rotateToken = (id: string) => jsonReq<{ token: AccessToken }>(`/admin/api/tokens/${enc(id)}/rotate`, 'POST')
export const getTokenSecret = async (id: string): Promise<string> => (await api<{ token: string }>(`/admin/api/tokens/${enc(id)}/secret`)).token
export const deleteToken = (id: string) => jsonReq<void>(`/admin/api/tokens/${enc(id)}`, 'DELETE')

export const listSigningSecrets = () => api<{ items: SigningSecret[]; secret_key_configured: boolean }>('/admin/api/signing/secrets')
export function putSigningSecret(scope: string, name: string, content: File | string) {
  const form = new FormData()
  form.append('scope', scope); form.append('name', name)
  if (typeof content === 'string') form.append('value', content); else form.append('file', content)
  return api<SigningSecret>('/admin/api/signing/secrets', { method: 'PUT', body: form })
}
export const deleteSigningSecret = (scope: string, name: string) => jsonReq<{ deleted: boolean }>(`/admin/api/signing/secrets?${new URLSearchParams({ scope, name })}`, 'DELETE')
export const createIOSCertificate = () => jsonReq<{ certificate_id: string; serial_number: string; expires_at: string }>('/admin/api/signing/ios-certificate', 'POST')
export const getVariantSigning = (id: string) => api<VariantSigning>(`/admin/api/variants/${enc(id)}/signing`)
export const saveVariantSigning = (id: string, input: { identifier: string; key_alias: string }) => jsonReq<VariantSigning>(`/admin/api/variants/${enc(id)}/signing`, 'PUT', input)
export const disableVariantSigning = (id: string) => jsonReq<{ enabled: boolean }>(`/admin/api/variants/${enc(id)}/signing`, 'DELETE')

export const getSettings = () => api<SystemSettings>('/admin/api/settings')
export const updateSettings = (input: Record<string, unknown>) => jsonReq<SystemSettings>('/admin/api/settings', 'PUT', input)
export const runBackup = () => jsonReq<BackupResult>('/admin/api/backup/run', 'POST')
export interface AppleStatus { configured: boolean; connected: boolean; message: string }
export const getAppleStatus = () => api<AppleStatus>('/admin/api/apple/status')
export const getAdminWebhook = () => api<ProductWebhook>('/admin/api/admin-webhook')
export const saveAdminWebhook = (input: { kind: WebhookKind; url?: string; secret?: string }) => jsonReq<ProductWebhook>('/admin/api/admin-webhook', 'PUT', input)
export const deleteAdminWebhook = () => jsonReq<ProductWebhook>('/admin/api/admin-webhook', 'DELETE')
export const testAdminWebhook = () => jsonReq<{ sent: boolean }>('/admin/api/admin-webhook/test', 'POST')

export async function copyText(value: string): Promise<boolean> {
  try { if (navigator.clipboard?.writeText) { await navigator.clipboard.writeText(value); return true } } catch {}
  try {
    const ta = Object.assign(document.createElement('textarea'), { value })
    ta.style.cssText = 'position:fixed;opacity:0'
    document.body.appendChild(ta); ta.select()
    const ok = document.execCommand('copy')
    ta.remove()
    return ok
  } catch { return false }
}

export async function downloadWithToken(path: string, filename: string): Promise<void> {
  const res = await fetch(path, { headers: { 'X-Auth-Token': getToken() } })
  if (!res.ok) { authFailed(res.status); throw new ApiError(i18n.t('common.exportFailed'), res.status) }
  const url = URL.createObjectURL(await res.blob())
  const a = Object.assign(document.createElement('a'), { href: url, download: filename })
  document.body.appendChild(a); a.click(); a.remove()
  URL.revokeObjectURL(url)
}
