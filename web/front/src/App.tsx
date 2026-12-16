import { useEffect, useMemo, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { useTranslation } from 'react-i18next'
import { AccessGate } from './components/AccessGate'
import { DesktopPage, mobilePlatformFromQuery } from './components/DesktopPage'
import { BrandMark } from './components/Icon'
import { LanguageToggle } from './components/LanguageToggle'
import { MobilePage } from './components/MobilePage'
import { useClientInfo, useMediaQuery } from './hooks'
import { AccessRequiredError, fetchProduct, unlockProduct } from './lib/api'
import { pickVariant, type ClientInfo } from './lib/platform'
import { trackTelemetry } from './lib/telemetry'
import type { Platform, ProductPayload, VariantItem } from './types'

function productKeyFromPath(): string {
  const p = window.location.pathname.split('/').filter(Boolean)
  return p[0] === 'products' && p[1] ? decodeURIComponent(p[1]) : ''
}

function chooseMobileVariant(vs: VariantItem[], client: ClientInfo, req: Platform | null): VariantItem | null {
  if (req === 'ios' || req === 'android') return pickVariant(vs, req, client.arch)
  if (client.platform === 'ios' || client.platform === 'android') return pickVariant(vs, client.platform, client.arch)
  return pickVariant(vs, 'ios', client.arch) || pickVariant(vs, 'android', client.arch)
}

export function App() {
  const { t, i18n } = useTranslation()
  const [data, setData] = useState<ProductPayload | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  const [gate, setGate] = useState<AccessRequiredError | null>(null)
  const [shareInvalid, setShareInvalid] = useState(false)
  const [unlocks, setUnlocks] = useState(0)
  const client = useClientInfo()
  const desktopLayout = useMediaQuery('(min-width: 768px)')
  const params = useMemo(() => new URLSearchParams(window.location.search), [])
  const releaseParam = params.get('r') || ''
  const shareToken = params.get('s') || ''
  const reqPlatform = mobilePlatformFromQuery(params.get('platform'))
  const key = productKeyFromPath()
  const trackedBlocked = useRef('')

  useEffect(() => {
    if (loading) return
    if (gate) {
      const sig = `gate:${gate.product.id}:${shareInvalid ? 'share' : gate.mode}`
      if (trackedBlocked.current !== sig) {
        trackedBlocked.current = sig
        trackTelemetry({
          type: 'page.blocked',
          productID: gate.product.id,
          status: 'blocked',
          errorCode: shareInvalid ? 'share_invalid' : 'access_gate',
          extra: { mode: gate.mode, share_invalid: shareInvalid, path: window.location.pathname },
        })
      }
      return
    }
    if ((error || !data) && key) {
      const sig = `err:${key}:${error}`
      if (trackedBlocked.current !== sig) {
        trackedBlocked.current = sig
        trackTelemetry({
          type: 'page.blocked',
          productID: key,
          status: 'blocked',
          errorCode: 'load_error',
          extra: { message: error, path: window.location.pathname },
        })
      }
      return
    }
    if (data) {
      const isDesktopReq = reqPlatform === 'macos' || reqPlatform === 'windows' || reqPlatform === 'linux'
      const mv = chooseMobileVariant(data.variants, client, reqPlatform)
      if (!((!(client.ios || client.android) && desktopLayout) || isDesktopReq || !mv)) {
        const latestRel = mv.latest_release || mv.releases[0] || null
        const rel = (releaseParam && mv.releases.find((r) => r.id === releaseParam)) || latestRel
        if (!rel) {
          const sig = `norel:${data.product.id}:${mv.id}`
          if (trackedBlocked.current !== sig) {
            trackedBlocked.current = sig
            trackTelemetry({
              type: 'page.blocked',
              productID: data.product.id,
              variantID: mv.id,
              status: 'blocked',
              errorCode: 'no_release',
              extra: { platform: mv.platform, path: window.location.pathname },
            })
          }
        }
      }
    }
  }, [loading, gate, shareInvalid, error, data, key, reqPlatform, client, desktopLayout, releaseParam])

  useEffect(() => {
    if (!key) { setLoading(false); setError(i18n.t('common.noProduct')); return }
    const ac = new AbortController()
    setLoading(true); setError('')
    void (async () => {
      if (shareToken && unlocks === 0) {
        try { await unlockProduct(key, { share: shareToken }) } catch { setShareInvalid(true) }
      }
      const p = await fetchProduct(key, ac.signal)
      setData(p); setGate(null); setLoading(false); document.title = `${p.product.name} · AOTA`
    })().catch((e: unknown) => {
      if (ac.signal.aborted) return
      setLoading(false)
      if (e instanceof AccessRequiredError) { setGate(e); document.title = `${e.product.name} · AOTA` }
      else setError(e instanceof Error ? e.message : i18n.t('common.loadFailed'))
    })
    return () => ac.abort()
  }, [key, shareToken, unlocks, i18n])

  const uploading = Boolean(data?.variants.some((v) => v.releases.some((r) => r.uploading)))
  useEffect(() => {
    if (!uploading) return
    const ac = new AbortController()
    let timer = 0, delay = 10_000, busy = false
    const later = () => { timer = window.setTimeout(check, delay); delay = Math.min(delay * 2, 60_000) }
    async function check() {
      window.clearTimeout(timer)
      if (busy || document.hidden) return
      busy = true
      let next: ProductPayload | null = null
      try { next = await fetchProduct(key, ac.signal) } catch { /* keep current view */ }
      if (next) flushSync(() => setData(next))
      busy = false
      if (!ac.signal.aborted) later()
    }
    const onVisible = () => { if (!document.hidden) void check() }
    document.addEventListener('visibilitychange', onVisible)
    later()
    return () => { ac.abort(); window.clearTimeout(timer); document.removeEventListener('visibilitychange', onVisible) }
  }, [key, uploading])

  if (loading) {
    return (
      <div className="state-panel">
        <div className="ambient-glow" aria-hidden="true" />
        <div className="spinner" aria-hidden="true" />
        <p>{t('common.openingPage')}</p>
      </div>
    )
  }
  if (gate) {
    return (
      <AccessGate
        productKey={key}
        product={gate.product}
        mode={gate.mode}
        shareInvalid={shareInvalid}
        onUnlocked={() => setUnlocks((n) => n + 1)}
      />
    )
  }
  if (error || !data) {
    return (
      <div className="state-panel state-panel--error">
        <div className="ambient-glow" aria-hidden="true" />
        <div className="state-panel-top">
          <span className="brand-lockup"><BrandMark size={22} /><span className="wordmark">AOTA</span></span>
          <LanguageToggle variant="icon" />
        </div>
        <h1>{t('common.cannotOpenTitle')}</h1>
        <p>{error || t('common.notFoundOrDraft')}</p>
      </div>
    )
  }

  const reqDesktop = reqPlatform === 'macos' || reqPlatform === 'windows' || reqPlatform === 'linux'
  const mobileVariant = chooseMobileVariant(data.variants, client, reqPlatform)
  if ((!(client.ios || client.android) && desktopLayout) || reqDesktop || !mobileVariant) {
    return <DesktopPage data={data} client={client} releaseParam={releaseParam} />
  }

  const latest = mobileVariant.latest_release || mobileVariant.releases[0] || null
  const release = (releaseParam && mobileVariant.releases.find((r) => r.id === releaseParam)) || latest
  if (!release) {
    return (
      <div className="state-panel state-panel--error">
        <div className="ambient-glow" aria-hidden="true" />
        <div className="state-panel-top">
          <span className="brand-lockup"><BrandMark size={22} /><span className="wordmark">AOTA</span></span>
          <LanguageToggle variant="icon" />
        </div>
        <h1>{t('common.noReleaseTitle')}</h1>
        <p>{t('common.noReleaseDesc')}</p>
      </div>
    )
  }

  const pinned = Boolean(releaseParam && releaseParam === release.id && latest && release.id !== latest.id)
  return <MobilePage data={data} variant={mobileVariant} release={release} latest={latest} pinned={pinned} client={client} />
}
