export const LAN_META_TIMEOUT_MS = 2000
export const LAN_HEAD_TIMEOUT_MS = 600
export const LAN_NEGATIVE_TTL_MS = 90_000

interface ProbeEnvelope {
  data?: {
    url?: string
    sha256?: string
    ticket?: string
  }
}

export interface ProbeLANOptions {
  force?: boolean
}

const inFlightProbes = new Map<string, Promise<string>>()
const failedLanOrigins = new Map<string, number>()
const knownLanOriginByHost = new Map<string, { lanOrigin: string; expiresAt: number }>()

let onlineHookAttached = false

export function clearLanProbeCache(): void {
  failedLanOrigins.clear()
  knownLanOriginByHost.clear()
}

function ensureOnlineResetListener(): void {
  if (onlineHookAttached || typeof window === 'undefined' || typeof window.addEventListener !== 'function') return
  onlineHookAttached = true
  window.addEventListener('online', clearLanProbeCache)
}

function isOriginNegativelyCached(lanOrigin: string, now: number): boolean {
  const exp = failedLanOrigins.get(lanOrigin)
  if (exp === undefined) return false
  if (exp > now) return true
  failedLanOrigins.delete(lanOrigin)
  return false
}

function isHostNegativelyCached(hostOrigin: string, now: number): boolean {
  const entry = knownLanOriginByHost.get(hostOrigin)
  if (!entry) return false
  if (entry.expiresAt <= now) {
    knownLanOriginByHost.delete(hostOrigin)
    return false
  }
  return isOriginNegativelyCached(entry.lanOrigin, now)
}

function markLanOriginFailed(hostOrigin: string, lanOrigin: string, now: number): void {
  const expiresAt = now + LAN_NEGATIVE_TTL_MS
  failedLanOrigins.set(lanOrigin, expiresAt)
  knownLanOriginByHost.set(hostOrigin, { lanOrigin, expiresAt })
}

export function lanLink(href: string, ticket: string): string {
  if (!ticket) return href
  const url = new URL(href, window.location.origin)
  url.searchParams.set('lan', ticket)
  return url.href
}

function awaitWithSignal(promise: Promise<string>, signal?: AbortSignal): Promise<string> {
  if (!signal) return promise
  if (signal.aborted) return Promise.resolve('')
  return new Promise<string>((resolve) => {
    let settled = false
    const onAbort = () => {
      if (settled) return
      settled = true
      resolve('')
    }
    signal.addEventListener('abort', onAbort, { once: true })
    promise.then(
      (ticket) => {
        if (settled) return
        settled = true
        signal.removeEventListener('abort', onAbort)
        resolve(ticket)
      },
      () => {
        if (settled) return
        settled = true
        signal.removeEventListener('abort', onAbort)
        resolve('')
      },
    )
  })
}

async function runSingleProbe(routeHref: string, hostOrigin: string, force: boolean): Promise<string> {
  const metaController = new AbortController()
  const metaTimer = globalThis.setTimeout(() => metaController.abort(), LAN_META_TIMEOUT_MS)
  let data: { url: string; sha256: string; ticket: string } | null = null
  try {
    const candidate = await fetch(lanLink(routeHref, 'probe'), {
      cache: 'no-store',
      redirect: 'error',
      signal: metaController.signal,
    })
    if (candidate.status !== 200) return ''
    const payload = (await candidate.json()) as ProbeEnvelope
    if (!payload.data?.url || !payload.data.sha256 || !payload.data.ticket) return ''
    data = { url: payload.data.url, sha256: payload.data.sha256, ticket: payload.data.ticket }
  } catch {
    return ''
  } finally {
    globalThis.clearTimeout(metaTimer)
  }

  let lanOrigin = ''
  try {
    lanOrigin = new URL(data.url).origin
  } catch {
    return ''
  }

  const now = Date.now()
  if (!force && isOriginNegativelyCached(lanOrigin, now)) return ''

  const headController = new AbortController()
  const headTimer = globalThis.setTimeout(() => headController.abort(), LAN_HEAD_TIMEOUT_MS)
  try {
    const response = await fetch(data.url, {
      method: 'HEAD',
      cache: 'no-store',
      redirect: 'error',
      credentials: 'omit',
      referrerPolicy: 'no-referrer',
      signal: headController.signal,
    })
    if (response.status >= 500) {
      markLanOriginFailed(hostOrigin, lanOrigin, Date.now())
      return ''
    }
    if (response.ok && response.headers.get('X-AOTA-SHA256') === data.sha256) {
      failedLanOrigins.delete(lanOrigin)
      knownLanOriginByHost.set(hostOrigin, { lanOrigin, expiresAt: Date.now() + LAN_NEGATIVE_TTL_MS })
      return data.ticket
    }
    return ''
  } catch {
    markLanOriginFailed(hostOrigin, lanOrigin, Date.now())
    return ''
  } finally {
    globalThis.clearTimeout(headTimer)
  }
}

export async function probeLAN(href: string, signal?: AbortSignal, options?: ProbeLANOptions): Promise<string> {
  ensureOnlineResetListener()
  if (signal?.aborted) return ''
  let route: URL
  try {
    route = new URL(href, window.location.origin)
  } catch {
    return ''
  }
  if (route.origin !== window.location.origin) return ''

  const force = Boolean(options?.force)
  if (!force && isHostNegativelyCached(route.origin, Date.now())) {
    return ''
  }

  const existing = inFlightProbes.get(route.href)
  if (existing) {
    return awaitWithSignal(existing, signal)
  }

  const task = runSingleProbe(route.href, route.origin, force).finally(() => {
    if (inFlightProbes.get(route.href) === task) {
      inFlightProbes.delete(route.href)
    }
  })
  inFlightProbes.set(route.href, task)
  return awaitWithSignal(task, signal)
}
