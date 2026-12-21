import { useEffect, useMemo, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { useTranslation } from 'react-i18next'
import { AccessGate } from './components/AccessGate'
import { DesktopPage, mobilePlatformFromQuery } from './components/DesktopPage'
import { BrandMark, Icon } from './components/Icon'
import { LanguageToggle } from './components/LanguageToggle'
import { MobilePage } from './components/MobilePage'
import { ThemeToggle } from './components/ThemeToggle'
import { useClientInfo, useMediaQuery } from './hooks'
import { AccessRequiredError, ApiError, fetchProduct, isTransientLoadError, unlockProduct } from './lib/api'
import { pickVariant, type ClientInfo } from './lib/platform'
import { hasAvailableRelease } from './lib/releaseState'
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

function ErrorShell({ tone, icon, title, desc }: { tone: 'danger' | 'muted'; icon: 'alert' | 'package'; title: string; desc: string }) {
  return (
    <div className="state-shell">
      <header className="m-top gate-top">
        <span className="brand-lockup">
          <BrandMark size={20} />
          <span className="wordmark">AOTA</span>
        </span>
        <div className="m-top-right">
          <ThemeToggle variant="icon" />
          <LanguageToggle variant="icon" />
        </div>
      </header>
      <main className="state-shell-main">
        <section className="error-card">
          <span className={`error-icon-badge error-icon-badge--${tone}`}>
            <Icon name={icon} size={20} />
          </span>
          <h1 className="error-title">{title}</h1>
          <p className="error-desc">{desc}</p>
        </section>
      </main>
    </div>
  )
}

export function App() {
  const { t, i18n } = useTranslation()
  const [data, setData] = useState<ProductPayload | null>(null)
  const [error, setError] = useState('')
  const [errorCode, setErrorCode] = useState<'load_error' | 'product_unpublished'>('load_error')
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
      const sig = `err:${key}:${errorCode}:${error}`
      if (trackedBlocked.current !== sig) {
        trackedBlocked.current = sig
        trackTelemetry({
          type: 'page.blocked',
          productID: key,
          status: 'blocked',
          errorCode,
          extra: { message: error, path: window.location.pathname },
        })
      }
      return
    }
    if (data) {
      const isDesktopReq = reqPlatform === 'macos' || reqPlatform === 'windows' || reqPlatform === 'linux'
      const mv = chooseMobileVariant(data.variants, client, reqPlatform)
      const mobileFlow = !((!(client.ios || client.android) && desktopLayout) || isDesktopReq || !mv)
      if (mobileFlow) {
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
      } else if (!hasAvailableRelease(data.variants)) {
        const sig = `norel:${data.product.id}:all`
        if (trackedBlocked.current !== sig) {
          trackedBlocked.current = sig
          trackTelemetry({
            type: 'page.blocked',
            productID: data.product.id,
            status: 'blocked',
            errorCode: 'no_release',
            extra: { layout: desktopLayout ? 'desktop' : 'mobile', path: window.location.pathname },
          })
        }
      }
    }
  }, [loading, gate, shareInvalid, error, data, key, reqPlatform, client, desktopLayout, releaseParam])

  useEffect(() => {
    if (!key) { setLoading(false); setError(i18n.t('common.noProduct')); setErrorCode('load_error'); return }
    const ac = new AbortController()
    setLoading(true); setError(''); setErrorCode('load_error')
    const sleep = (ms: number) => new Promise<void>((resolve, reject) => {
      const id = window.setTimeout(() => { ac.signal.removeEventListener('abort', onAbort); resolve() }, ms)
      const onAbort = () => { window.clearTimeout(id); reject(new DOMException('Aborted', 'AbortError')) }
      ac.signal.addEventListener('abort', onAbort, { once: true })
    })
    void (async () => {
      if (shareToken && unlocks === 0) {
        try { await unlockProduct(key, { share: shareToken }) } catch { setShareInvalid(true) }
      }
      const retryDelays = [350, 900]
      let p: ProductPayload | null = null
      for (let attempt = 0; ; attempt++) {
        try {
          p = await fetchProduct(key, ac.signal)
          break
        } catch (err) {
          if (ac.signal.aborted || attempt >= retryDelays.length || !isTransientLoadError(err)) throw err
          await sleep(retryDelays[attempt])
        }
      }
      setData(p); setGate(null); setLoading(false); document.title = `${p.product.name} · AOTA`
    })().catch((e: unknown) => {
      if (ac.signal.aborted) return
      setLoading(false)
      if (e instanceof AccessRequiredError) { setGate(e); document.title = `${e.product.name} · AOTA` }
      else {
        setErrorCode(e instanceof ApiError && e.code === 'NOT_PUBLISHED' ? 'product_unpublished' : 'load_error')
        setError(e instanceof Error ? e.message : i18n.t('common.loadFailed'))
      }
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
      <div className="state-shell">
        <header className="m-top gate-top">
          <span className="brand-lockup">
            <BrandMark size={20} />
            <span className="wordmark">AOTA</span>
          </span>
          <div className="m-top-right" aria-hidden="true">
            <span className="skel skel-top-btn" />
            <span className="skel skel-top-lang" />
          </div>
        </header>
        <main className="state-shell-main">
          <div className="loading-stage" role="status" aria-live="polite">
            <div className="skel skel-icon" aria-hidden="true" />
            <div className="skel skel-title" aria-hidden="true" />
            <div className="skel skel-desc" aria-hidden="true" />
            <div className="skel skel-cta-mobile" aria-hidden="true" />
            <div className="loading-status">
              <span className="spinner" aria-hidden="true" />
              <span>{t('common.openingPage')}</span>
            </div>
            <div className="loading-cards-desktop" aria-hidden="true">
              <div className="loading-card">
                <div className="skel skel-card-head" />
                <div className="skel skel-card-row" />
              </div>
              <div className="loading-card">
                <div className="skel skel-card-head" />
                <div className="skel skel-card-row" />
              </div>
            </div>
            <div className="loading-notes-mobile" aria-hidden="true">
              <div className="skel skel-line skel-line--short" />
              <div className="skel skel-line" />
              <div className="skel skel-line skel-line--mid" />
              <div className="skel skel-line skel-line--narrow" />
            </div>
          </div>
        </main>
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
      <ErrorShell
        tone="danger"
        icon="alert"
        title={t('common.cannotOpenTitle')}
        desc={error || t('common.notFoundOrDraft')}
      />
    )
  }

  if (!hasAvailableRelease(data.variants)) {
    return (
      <ErrorShell
        tone="muted"
        icon="package"
        title={t('common.noReleaseTitle')}
        desc={t('common.noReleaseDesc')}
      />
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
      <ErrorShell
        tone="muted"
        icon="package"
        title={t('common.noReleaseTitle')}
        desc={t('common.noReleaseDesc')}
      />
    )
  }

  const pinned = Boolean(releaseParam && releaseParam === release.id && latest && release.id !== latest.id)
  return <MobilePage data={data} variant={mobileVariant} release={release} latest={latest} pinned={pinned} client={client} />
}
