import { useCallback, useEffect, useRef, useState } from 'react'
import { fetchUdidStatus, readNonceCookie } from './lib/api'
import { detectClient, refineClientArch, type ClientInfo } from './lib/platform'
import { UDID_REQUEST_TIMEOUT_MS } from './lib/udidPoller.ts'
import type { UdidStatus } from './types'

const PROFILE_TTL = 15 * 60 * 1000
const PROFILE_KEY = 'aota_device_profile_started'

export function markProfileStarted() { try { sessionStorage.setItem(PROFILE_KEY, String(Date.now())) } catch {} }
export function profileStartedRecently(): boolean {
  try { const raw = sessionStorage.getItem(PROFILE_KEY); return Boolean(raw && Date.now() - Number(raw) < PROFILE_TTL) } catch { return false }
}

export function useClientInfo(): ClientInfo {
  const [client, setClient] = useState<ClientInfo>(() => detectClient())
  useEffect(() => {
    let off = false
    refineClientArch(detectClient()).then((n) => { if (!off) setClient(n) })
    return () => { off = true }
  }, [])
  return client
}

export function useMediaQuery(query: string): boolean {
  const [matches, setMatches] = useState(() => (typeof window !== 'undefined' ? window.matchMedia(query).matches : false))
  useEffect(() => {
    const m = window.matchMedia(query), onChange = (e: MediaQueryListEvent) => setMatches(e.matches)
    setMatches(m.matches); m.addEventListener('change', onChange)
    return () => m.removeEventListener('change', onChange)
  }, [query])
  return matches
}

let qrModulePromise: Promise<typeof import('qrcode')> | null = null
function loadQrCode() {
  if (!qrModulePromise) qrModulePromise = import('qrcode')
  return qrModulePromise
}

export function useQrCode(value: string, size: number, enabled = true): string {
  const [dataUrl, setDataUrl] = useState('')
  useEffect(() => {
    let off = false
    if (!enabled || !value) { setDataUrl(''); return }
    loadQrCode()
      .then((mod) => {
        const toDataURL = (mod as { default?: typeof mod }).default?.toDataURL ?? mod.toDataURL
        return toDataURL(value, { width: size, margin: 1, errorCorrectionLevel: 'M', color: { dark: '#111318', light: '#ffffff' } })
      })
      .then((u) => { if (!off) setDataUrl(u) })
      .catch(() => { if (!off) setDataUrl('') })
    return () => { off = true }
  }, [value, size, enabled])
  return enabled && value ? dataUrl : ''
}

export interface UdidRefreshOptions {
  silent?: boolean
  signal?: AbortSignal
}

export function useUdidStatus(variantID: string, releaseID: string) {
  // Each answer is tagged with its build: a different build starts from "checking" again, and a
  // late answer (or failure) for the previous build is dropped instead of overwriting the new one.
  type Status = { build: string; bound: boolean; eligibility: UdidStatus['eligibility']; checking: boolean }
  const fresh = (build: string): Status => ({ build, bound: false, eligibility: 'unknown', checking: true })
  const build = `${variantID}:${releaseID}`
  const [stored, setState] = useState<Status>(() => fresh(build))
  const state = stored.build === build ? stored : fresh(build)
  const inFlightRef = useRef<{ build: string; promise: Promise<void>; controller: AbortController } | null>(null)

  const refresh = useCallback(async (opts?: UdidRefreshOptions) => {
    if (!variantID) return
    const targetBuild = `${variantID}:${releaseID}`
    const silent = Boolean(opts?.silent)

    if (!silent) {
      setState((s) => {
        const base = s.build === targetBuild ? s : fresh(targetBuild)
        return base.checking ? base : { ...base, checking: true }
      })
    }

    const existing = inFlightRef.current
    if (existing && existing.build === targetBuild) {
      await existing.promise
      return
    }

    const controller = new AbortController()
    const onExternalAbort = () => controller.abort()
    if (opts?.signal) {
      if (opts.signal.aborted) {
        controller.abort()
      } else {
        opts.signal.addEventListener('abort', onExternalAbort, { once: true })
      }
    }
    const timeoutId = window.setTimeout(() => controller.abort(), UDID_REQUEST_TIMEOUT_MS)

    const task = (async () => {
      try {
        const st = await fetchUdidStatus(variantID, releaseID, readNonceCookie(), controller.signal)
        if (controller.signal.aborted) {
          setState((s) => (s.build === targetBuild && s.checking ? { ...s, checking: false } : s))
          return
        }
        if (st.bound) { try { sessionStorage.removeItem(PROFILE_KEY) } catch {} }
        setState((s) => {
          if (s.build !== targetBuild) return s
          if (s.bound === st.bound && s.eligibility === st.eligibility && !s.checking) return s
          return { build: targetBuild, bound: st.bound, eligibility: st.eligibility, checking: false }
        })
      } catch {
        setState((s) => {
          if (s.build !== targetBuild) return s
          return s.checking ? { ...s, checking: false } : s
        })
      } finally {
        window.clearTimeout(timeoutId)
        opts?.signal?.removeEventListener('abort', onExternalAbort)
        if (inFlightRef.current?.controller === controller) {
          inFlightRef.current = null
        }
      }
    })()

    inFlightRef.current = { build: targetBuild, promise: task, controller }
    await task
  }, [variantID, releaseID])

  useEffect(() => {
    if (variantID) {
      const url = new URL(window.location.href)
      if (url.searchParams.get('udid_bound') === '1' || url.searchParams.has('udid_claim')) {
        url.searchParams.delete('udid_bound'); url.searchParams.delete('variant'); url.searchParams.delete('udid_claim')
        window.history.replaceState(null, '', `${url.pathname}${url.search}${url.hash}`)
      }
    }
    void refresh({ silent: false })
    return () => {
      inFlightRef.current?.controller.abort()
      inFlightRef.current = null
    }
  }, [refresh, variantID])

  return { bound: state.bound, eligibility: state.eligibility, checking: state.checking, refresh }
}
