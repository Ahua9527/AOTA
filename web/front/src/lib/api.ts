import i18n from '../i18n'
import { clearLanProbeCache, lanLink, probeLAN, type ProbeLANOptions } from './lanProbe.ts'
import { trackTelemetry } from './telemetry'
import type { AccessMode, ProductInfo, ProductPayload, UdidStatus } from '../types'

export { clearLanProbeCache, lanLink, probeLAN, type ProbeLANOptions }

interface ApiEnvelope<T> { ok: boolean; data?: T; error?: { code?: string; message?: string; mode?: AccessMode; product?: ProductInfo } }
interface BootPrefetch { key: string; promise: Promise<Response> }

declare global {
  interface Window {
    __aotaBoot?: BootPrefetch
  }
}

/** The install page needs a password or a share link before it can load. */
export class AccessRequiredError extends Error {
  constructor(public mode: AccessMode, public product: ProductInfo) { super(i18n.t('common.accessRequired')) }
}

/** Structured API error carrying server error code and HTTP status. */
export class ApiError extends Error {
  constructor(message: string, public code?: string, public status?: number) { super(message) }
}

/** True for transient network glitches (e.g. Safari foreground resume "Load failed") or 5xx responses. */
export function isTransientLoadError(err: unknown): boolean {
  if (err instanceof AccessRequiredError) return false
  if (err instanceof DOMException && err.name === 'AbortError') return false
  if (err instanceof ApiError) {
    return typeof err.status === 'number' && (err.status >= 500 || err.status === 408 || err.status === 429)
  }
  return true
}

async function parseEnvelope<T>(res: Response, fallbackKey = 'common.invalidResponse', mapErr?: (m?: string) => string): Promise<T> {
  let payload: ApiEnvelope<T>
  try { payload = (await res.json()) as ApiEnvelope<T> }
  catch { payload = { ok: false, error: { code: 'INVALID_RESPONSE', message: i18n.t(fallbackKey) } } }
  if (payload.error?.code === 'ACCESS_REQUIRED' && payload.error.mode && payload.error.product) {
    throw new AccessRequiredError(payload.error.mode, payload.error.product)
  }
  if (!res.ok || !payload.ok || !payload.data) {
    throw new ApiError(
      mapErr ? mapErr(payload.error?.message) : payload.error?.message || i18n.t(fallbackKey),
      payload.error?.code,
      res.status,
    )
  }
  return payload.data
}

async function request<T>(url: string, init?: RequestInit, fallbackKey = 'common.invalidResponse', mapErr?: (m?: string) => string): Promise<T> {
  const res = await fetch(url, init)
  return parseEnvelope<T>(res, fallbackKey, mapErr)
}

function consumeBootPrefetch(key: string): Promise<Response> | null {
  if (typeof window === 'undefined') return null
  const boot = window.__aotaBoot
  if (!boot || boot.key !== key) return null
  delete window.__aotaBoot
  return boot.promise
}

function mapProductErr(m?: string): string {
  if (!m) return i18n.t('common.notFoundOrDraft')
  if (/not published/i.test(m)) return i18n.t('common.productNotPublished')
  if (/not found/i.test(m)) return i18n.t('common.productNotFoundOrExpired')
  return m
}

export const unlockProduct = (key: string, body: { password: string } | { share: string }) =>
  request<{ unlocked: boolean }>(`/api/products/${encodeURIComponent(key)}/unlock`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), cache: 'no-store',
  }, 'common.verifyFailedRetry', (m) => {
    if (!m) return i18n.t('common.verifyFailedRetry')
    if (/wrong password/i.test(m)) return i18n.t('common.wrongPassword')
    if (/share link/i.test(m)) return i18n.t('common.shareLinkInvalid')
    if (/not found/i.test(m)) return i18n.t('common.notFoundOrDraft')
    return m
  })

export async function fetchProduct(key: string, signal?: AbortSignal): Promise<ProductPayload> {
  const prefetched = consumeBootPrefetch(key)
  if (prefetched) {
    if (signal?.aborted) throw new DOMException('Aborted', 'AbortError')
    const res = await prefetched
    if (signal?.aborted) throw new DOMException('Aborted', 'AbortError')
    return parseEnvelope<ProductPayload>(res, 'common.notFoundOrDraft', mapProductErr)
  }
  return request<ProductPayload>(`/api/products/${encodeURIComponent(key)}`, { signal }, 'common.notFoundOrDraft', mapProductErr)
}

export function fetchUdidStatus(variantID: string, releaseID: string, nonce: string, signal?: AbortSignal): Promise<UdidStatus> {
  const p = new URLSearchParams({ variant: variantID })
  if (releaseID) p.set('release', releaseID)
  if (nonce) p.set('nonce', nonce)
  return request<UdidStatus>(`/udid/status?${p.toString()}`, { cache: 'no-store', signal }, 'common.udidQueryFailed')
}

export function postEvent(
  type: string,
  variantID: string,
  releaseID: string,
  extra: Record<string, unknown>,
  opts?: { productID?: string; status?: string; errorCode?: string; durationMs?: number },
) {
  trackTelemetry({
    type,
    productID: opts?.productID || (typeof extra.product_id === 'string' ? extra.product_id : undefined),
    variantID,
    releaseID,
    status: opts?.status,
    errorCode: opts?.errorCode,
    durationMs: opts?.durationMs,
    extra,
  })
}

export function triggerDownload(href: string) {
  const a = document.createElement('a')
  a.href = href; a.rel = 'noopener'; document.body.appendChild(a); a.click(); a.remove()
}

export function readNonceCookie(): string {
  const m = document.cookie.match(/(?:^|;\s*)udid_nonce=([^;]+)/)
  return m ? decodeURIComponent(m[1]) : ''
}

export async function copyText(value: string): Promise<boolean> {
  try { if (navigator.clipboard?.writeText) { await navigator.clipboard.writeText(value); return true } } catch { /* fallback */ }
  try {
    const el = document.createElement('textarea')
    el.value = value; el.style.cssText = 'position:fixed;opacity:0'
    document.body.appendChild(el); el.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(el)
    return ok
  } catch { return false }
}
