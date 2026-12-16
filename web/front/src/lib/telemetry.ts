const SID_STORAGE_KEY = 'aota_telemetry_sid'
const SID_COOKIE_NAME = 'aota_sid'
const SID_PATTERN = /^[A-Za-z0-9_-]{8,64}$/

let cachedSid = ''

function randomHex(bytes: number): string {
  try {
    const arr = new Uint8Array(bytes)
    crypto.getRandomValues(arr)
    return Array.from(arr, (b) => b.toString(16).padStart(2, '0')).join('')
  } catch {
    let out = ''
    while (out.length < bytes * 2) out += Math.floor(Math.random() * 16).toString(16)
    return out.slice(0, bytes * 2)
  }
}

function writeSessionCookie(sid: string) {
  try {
    const secure = window.location.protocol === 'https:' ? '; Secure' : ''
    document.cookie = `${SID_COOKIE_NAME}=${encodeURIComponent(sid)}; Path=/; Max-Age=2592000; SameSite=Lax${secure}`
  } catch { /* ignore cookie restrictions */ }
}

/** Returns a persistent anonymous browser session ID for linking page, UDID, manifest, and download events. */
export function getTelemetrySessionID(): string {
  if (cachedSid) return cachedSid
  let sid = ''
  try {
    const saved = localStorage.getItem(SID_STORAGE_KEY) || sessionStorage.getItem(SID_STORAGE_KEY) || ''
    if (SID_PATTERN.test(saved)) sid = saved
  } catch { /* storage blocked */ }
  if (!sid) {
    try {
      const m = document.cookie.match(/(?:^|;\s*)aota_sid=([^;]+)/)
      const fromCookie = m ? decodeURIComponent(m[1]) : ''
      if (SID_PATTERN.test(fromCookie)) sid = fromCookie
    } catch { /* cookie blocked */ }
  }
  if (!sid) sid = `ses_${randomHex(10)}`
  cachedSid = sid
  try { localStorage.setItem(SID_STORAGE_KEY, sid) } catch { /* ignore */ }
  try { sessionStorage.setItem(SID_STORAGE_KEY, sid) } catch { /* ignore */ }
  writeSessionCookie(sid)
  return sid
}

/** Appends ?sid=<session_id> to same-origin AOTA links so cookie-less system fetches (manifest/IPA/profile) correlate. */
export function withSessionParam(href: string): string {
  if (!href) return href
  try {
    const url = new URL(href, window.location.origin)
    url.searchParams.set('sid', getTelemetrySessionID())
    return href.startsWith('/') ? `${url.pathname}${url.search}${url.hash}` : url.href
  } catch {
    return href
  }
}

export interface TelemetryEventInput {
  type: string
  productID?: string
  variantID?: string
  releaseID?: string
  status?: string
  errorCode?: string
  durationMs?: number
  extra?: Record<string, unknown>
}

export function trackTelemetry(input: TelemetryEventInput) {
  const sid = getTelemetrySessionID()
  const payload: Record<string, unknown> = {
    type: input.type,
    session_id: sid,
  }
  if (input.productID) payload.product_id = input.productID
  if (input.variantID) payload.variant_id = input.variantID
  if (input.releaseID) payload.release_id = input.releaseID
  if (input.status) payload.status = input.status
  if (input.errorCode) payload.error_code = input.errorCode
  if (typeof input.durationMs === 'number' && Number.isFinite(input.durationMs) && input.durationMs > 0) {
    payload.duration_ms = Math.round(input.durationMs)
  }
  if (input.extra && Object.keys(input.extra).length > 0) {
    payload.extra = input.extra
  }
  const body = JSON.stringify(payload)
  try {
    if (navigator.sendBeacon) {
      navigator.sendBeacon('/events', new Blob([body], { type: 'application/json' }))
      return
    }
  } catch { /* fallback */ }
  fetch('/events', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body, keepalive: true }).catch(() => {})
}
