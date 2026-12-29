import { Suspense, lazy, memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { AppIcon } from './AppIcon'
import { BrandMark, CheckDrawIcon, Icon, PlatformIcon } from './Icon'
import { LanguageToggle } from './LanguageToggle'
import { ThemeToggle } from './ThemeToggle'
import type { ZoomQrTarget } from './QrZoomDialog'
import { useQrCode } from '../hooks'
import { copyText, lanLink, postEvent, probeLAN, triggerDownload } from '../lib/api'
import { platformFromQuery } from '../lib/navigation.ts'
import { archLabel, isAppleSiliconArch, isIntelArch, pickVariant, variantMatchesArch, type ClientInfo } from '../lib/platform'
import { buildReleaseIndex, buildVersionGroups, findReleaseById, groupKey, selectedReleaseFromIndex } from '../lib/releaseIndex.ts'
import { hasReleaseKey, matchesReleaseKey } from '../lib/releaseState.ts'
import { trackTelemetry, withSessionParam } from '../lib/telemetry'
import {
  changelogLines, extLabel, formatReleaseTime, iosPlatformLabel, isProfileExpired,
  joinClasses, platformLabel, releaseLabel, releaseSize, requirementsParts,
} from '../lib/format'
import type { Platform, ProductPayload, ReleaseItem, VariantItem } from '../types'

export { buildReleaseIndex, buildVersionGroups, selectedReleaseFromIndex }

const QrZoomDialog = lazy(() => import('./QrZoomDialog').then((m) => ({ default: m.QrZoomDialog })))

const DESKTOP_PLATFORMS: Platform[] = ['macos', 'windows', 'linux']
const HISTORY_PAGE_SIZE = 30
const downloadKey = (v: VariantItem, r: ReleaseItem | null) => (r ? `${v.platform}-${v.id}:${r.id}` : '')

function useFlash(ms: number) {
  const [val, setVal] = useState('')
  useEffect(() => { if (!val) return; const t = window.setTimeout(() => setVal(''), ms); return () => window.clearTimeout(t) }, [val, ms])
  return [val, setVal] as const
}

const VersionHistoryRow = memo(function VersionHistoryRow({
  release,
  isOn,
  unnamedLabel,
  expiredLabel,
  onSelect,
}: {
  release: ReleaseItem
  isOn: boolean
  unnamedLabel: string
  expiredLabel: string
  onSelect: (id: string) => void
}) {
  return (
    <button
      type="button"
      className={joinClasses('ver-row', isOn && 'ver-row--on')}
      onClick={() => onSelect(release.id)}
    >
      <span className="ver-row-title">
        <span className="ver-row-ver">{release.version ? `v${release.version}` : unnamedLabel}</span>
        {release.build ? <span className="ver-row-build">Build {release.build}</span> : null}
      </span>
      <span className="release-history-meta">
        {isProfileExpired(release.provisioning_profile) ? <span className="text-danger">{expiredLabel}</span> : null}
        <time dateTime={release.created_at}>{formatReleaseTime(release.created_at)}</time>
      </span>
    </button>
  )
})

function MobileCard({
  platform, title, badge, sizeText, danger, reqParts, action, qr, qrAlt, scanLabel, zoomHint, onZoomQr, showQr = true,
}: {
  platform: 'ios' | 'android'
  title: string
  badge?: string
  sizeText: string
  danger?: boolean
  reqParts: string[]
  action: ReactNode
  qr: string
  qrAlt: string
  scanLabel: string
  zoomHint: string
  onZoomQr?: () => void
  showQr?: boolean
}) {
  return (
    <article className="plat">
      <div className="plat-head">
        <div className="plat-title-group">
          <span className="plat-os-icon"><PlatformIcon platform={platform} size={20} /></span>
          <h2 className="plat-title">{title}</h2>
          {badge ? <span className="status-pill status-pill--signal">{badge}</span> : null}
        </div>
        <span className={joinClasses('plat-size', danger && 'text-danger')}>{sizeText}</span>
      </div>
      <div className="mob-body">
        <div className="mob-col">
          <p className="mob-req">
            {reqParts.map((part, idx) => <span key={`${idx}-${part}`}>{part}</span>)}
          </p>
          {action}
        </div>
        {showQr ? (
          <button type="button" className="mob-qr mob-qr--btn" onClick={onZoomQr} title={zoomHint} aria-label={zoomHint}>
            {qr ? <img src={qr} width={92} height={92} alt={qrAlt} /> : null}
            <span className="mob-qr-cap">{scanLabel}</span>
          </button>
        ) : null}
      </div>
    </article>
  )
}

export function DesktopPage({
  data, client, releaseParam, onNavigate,
}: {
  data: ProductPayload
  client: ClientInfo
  releaseParam: string
  onNavigate?: (overrides: Record<string, string | null>) => void
}) {
  const { t } = useTranslation()
  const { variants } = data

  const downloadNameLabel = (platform: Platform, variant: VariantItem): string => {
    const arch = (variant.arch || '').toLowerCase()
    if (platform === 'macos') return isAppleSiliconArch(arch) ? t('req.appleSilicon') : isIntelArch(arch) ? t('req.intelChip') : archLabel(variant.arch) || t('common.download')
    if (platform === 'windows') return isAppleSiliconArch(arch) ? 'ARM64' : isIntelArch(arch) ? t('req.windowsX64') : archLabel(variant.arch) || t('common.download')
    return archLabel(variant.arch) || (platform === 'linux' ? 'x64' : t('common.download'))
  }

  const releaseIndex = useMemo(() => buildReleaseIndex(variants), [variants])
  const pinnedRelease = useMemo(() => findReleaseById(releaseIndex, releaseParam), [releaseIndex, releaseParam])
  const versionGroups = useMemo(() => buildVersionGroups(variants), [variants])
  const versionGroupById = useMemo(() => {
    const map = new Map<string, ReleaseItem>()
    for (const g of versionGroups) map.set(g.id, g)
    return map
  }, [versionGroups])

  const [selectedID, setSelectedID] = useState('')
  const [historyLimit, setHistoryLimit] = useState(HISTORY_PAGE_SIZE)
  const [downloaded, setDownloaded] = useFlash(4000)
  const [copiedKey, setCopiedKey] = useFlash(1800)
  const [officeOnly, setOfficeOnly] = useFlash(4000)
  const [probingKeys, setProbingKeys] = useState<ReadonlySet<string>>(() => new Set())
  const [zoomQr, setZoomQr] = useState<ZoomQrTarget | null>(null)

  useEffect(() => {
    setHistoryLimit(HISTORY_PAGE_SIZE)
  }, [data.product.id])

  useEffect(() => {
    setSelectedID('')
  }, [releaseParam])

  const active = (selectedID ? versionGroupById.get(selectedID) : undefined) || pinnedRelease || versionGroups[0] || null
  const activeKey = active && groupKey(active)
  const lines = useMemo(() => changelogLines(active?.changelog), [active?.changelog])
  const iosVariant = useMemo(() => pickVariant(variants, 'ios', client.arch), [variants, client.arch])
  const androidVariant = useMemo(() => pickVariant(variants, 'android', client.arch), [variants, client.arch])
  const iosRel = iosVariant ? selectedReleaseFromIndex(releaseIndex, iosVariant, active) : null
  const androidRel = androidVariant ? selectedReleaseFromIndex(releaseIndex, androidVariant, active) : null
  const pageBase = `${window.location.origin}/products/${data.product.slug || data.product.id}`
  const shareToken = new URLSearchParams(window.location.search).get('s') || ''
  const installPageUrl = shareToken ? `${pageBase}?s=${encodeURIComponent(shareToken)}` : pageBase
  const makeLink = (rel: ReleaseItem | null, platform: Platform) => {
    const p = new URLSearchParams({ platform })
    if (rel) p.set('r', rel.id)
    if (shareToken) p.set('s', shareToken)
    return `${pageBase}?${p.toString()}`
  }
  const showMobileQr = !client.ios && !client.android
  const iosUrl = iosVariant ? makeLink(iosRel, 'ios') : ''
  const androidUrl = androidVariant ? makeLink(androidRel, 'android') : ''
  const iosQr = useQrCode(iosUrl, 240, showMobileQr)
  const androidQr = useQrCode(androidUrl, 240, showMobileQr)

  const track = (
    v: VariantItem,
    r: ReleaseItem | null,
    href: string,
    extra: Record<string, unknown> = {},
    type = 'click',
    opts?: { status?: string; durationMs?: number },
  ) => {
    if (r) {
      postEvent(
        type,
        v.id,
        r.id,
        { product_id: data.product.id, platform: v.platform, href, path: window.location.pathname, ...extra },
        { productID: data.product.id, status: opts?.status || 'ok', durationMs: opts?.durationMs },
      )
    }
  }

  const visitedProduct = useRef('')
  useEffect(() => {
    if (visitedProduct.current === data.product.id) return
    visitedProduct.current = data.product.id
    const primaryVariant = pickVariant(variants, (DESKTOP_PLATFORMS.includes(client.platform as Platform) ? client.platform : 'macos') as Platform, client.arch) || variants[0] || null
    const primaryRel = primaryVariant ? selectedReleaseFromIndex(releaseIndex, primaryVariant, active) : null
    trackTelemetry({
      type: 'visit',
      productID: data.product.id,
      variantID: primaryVariant?.id,
      releaseID: primaryRel?.id,
      status: 'ok',
      extra: { layout: 'desktop', os: client.platform, arch: client.arch, path: window.location.pathname },
    })
  }, [data.product.id, variants, releaseIndex, client.platform, client.arch, active])

  const [lanAttempt, setLANAttempt] = useState('')
  const lanProbes = useRef(new Map<AbortController, string>())
  useEffect(() => {
    const probes = lanProbes.current
    return () => {
      for (const c of probes.keys()) c.abort()
      probes.clear()
    }
  }, [activeKey])

  const liveKeys = useMemo(
    () => variants
      .filter((v) => DESKTOP_PLATFORMS.includes(v.platform) || v === androidVariant)
      .map((v) => downloadKey(v, selectedReleaseFromIndex(releaseIndex, v, active)))
      .join(' '),
    [variants, androidVariant, releaseIndex, active],
  )
  useLayoutEffect(() => {
    const live = new Set(liveKeys.split(' '))
    for (const [c, key] of lanProbes.current) if (!live.has(key)) c.abort()
  }, [liveKeys])

  const download = async (v: VariantItem, r: ReleaseItem | null, key: string) => {
    const href = r?.actions.download
    if (!href || !key || probingKeys.has(key)) return
    const switchingPublic = Boolean(lanAttempt === r.id && !r.uploading)
    let ticket = ''
    if (r.lan_cache && (r.uploading || lanAttempt !== r.id)) {
      const controller = new AbortController()
      lanProbes.current.set(controller, key)
      setProbingKeys((cur) => {
        if (cur.has(key)) return cur
        const next = new Set(cur)
        next.add(key)
        return next
      })
      const probeStart = performance.now()
      const forceProbe = Boolean(r.uploading && matchesReleaseKey(officeOnly, key))
      try {
        ticket = await probeLAN(href, controller.signal, forceProbe ? { force: true } : undefined)
      } finally {
        lanProbes.current.delete(controller)
        setProbingKeys((cur) => {
          if (!cur.has(key)) return cur
          const next = new Set(cur)
          next.delete(key)
          return next
        })
      }
      if (controller.signal.aborted) return
      const probeMs = Math.round(performance.now() - probeStart)
      const isOfficeOnly = Boolean(r.uploading && !ticket)
      track(v, r, href, { hit: Boolean(ticket), uploading: Boolean(r.uploading) }, 'lan.probe', {
        status: ticket ? 'ok' : isOfficeOnly ? 'office_only' : 'miss',
        durationMs: probeMs,
      })
    }
    if (r.uploading && !ticket) { setOfficeOnly(key); return }
    track(v, r, href, { used_lan: Boolean(ticket), switch_public: switchingPublic })
    if (switchingPublic) track(v, r, href, { platform: v.platform }, 'install.switch_public', { status: 'retry' })
    setLANAttempt(ticket && !r.uploading ? r.id : '')
    setDownloaded(key)
    triggerDownload(withSessionParam(lanLink(href, ticket)))
  }

  const handleIosLinkClick = (e: MouseEvent<HTMLAnchorElement>) => {
    if (iosVariant) track(iosVariant, iosRel, iosUrl)
    if (!onNavigate || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
    e.preventDefault()
    onNavigate({ platform: 'ios', r: iosRel?.id || null })
  }

  const handleSelectVersion = useCallback((id: string) => {
    setSelectedID(id)
  }, [])

  const handleCopyZoom = useCallback(async (url: string) => {
    if (await copyText(url)) setCopiedKey('zoom')
  }, [setCopiedKey])

  const recDesktopVariant = useMemo(() => {
    if (!DESKTOP_PLATFORMS.includes(client.platform as Platform)) return null
    return pickVariant(variants, client.platform as Platform, client.arch)
  }, [variants, client.platform, client.arch])
  const recDesktopRel = recDesktopVariant ? selectedReleaseFromIndex(releaseIndex, recDesktopVariant, active) : null
  const recDesktopKey = recDesktopVariant ? downloadKey(recDesktopVariant, recDesktopRel) : ''
  const recDesktopDone = matchesReleaseKey(downloaded, recDesktopKey)
  const recDesktopProbing = hasReleaseKey(probingKeys, recDesktopKey)
  const recDesktopOfficeOnly = Boolean(recDesktopRel?.uploading) && (!recDesktopRel?.lan_cache || matchesReleaseKey(officeOnly, recDesktopKey))

  const iosCopyKey = iosRel ? `ios:${iosRel.id}` : ''
  const iosCopied = matchesReleaseKey(copiedKey, iosCopyKey)
  const iosExpired = isProfileExpired(iosRel?.provisioning_profile)
  const androidKey = androidVariant ? downloadKey(androidVariant, androidRel) : ''
  const androidDone = matchesReleaseKey(downloaded, androidKey)
  const androidProbing = hasReleaseKey(probingKeys, androidKey)
  const androidOfficeOnly = Boolean(androidRel?.uploading) && (!androidRel?.lan_cache || matchesReleaseKey(officeOnly, androidKey))
  const desktopGroups = useMemo(
    () => DESKTOP_PLATFORMS.map((p) => [p, variants.filter((v) => v.platform === p)] as const).filter(([, vs]) => vs.length > 0),
    [variants],
  )
  const isMobileClient = client.ios || client.android
  const visibleVersions = versionGroups.slice(0, historyLimit)
  const remainingVersions = versionGroups.length - visibleVersions.length
  const unnamedVersionLabel = t('desktop.unnamedVersion')
  const expiredShortLabel = t('desktop.expiredShort')

  const renderIosCard = () => (iosVariant ? (
    <MobileCard
      key="ios"
      platform="ios"
      title={iosPlatformLabel(iosRel?.device_family)}
      badge={client.ios ? t('desktop.yourOS') : undefined}
      danger={iosExpired}
      sizeText={iosExpired ? t('desktop.profileExpired') : releaseSize(iosRel)}
      reqParts={[
        ...requirementsParts('ios', iosVariant.min_os, iosRel?.min_os, iosRel?.provisioning_profile, undefined, iosRel?.device_family),
        releaseLabel(iosRel),
      ].filter(Boolean)}
      qr={iosQr}
      qrAlt={t('desktop.iosQrAlt')}
      scanLabel={t('desktop.scanToInstall')}
      zoomHint={t('desktop.zoomQrHint')}
      showQr={showMobileQr}
      onZoomQr={() => iosQr && setZoomQr({ title: `${data.product.name} · ${iosPlatformLabel(iosRel?.device_family)}`, url: iosUrl, qr: iosQr })}
      action={
        client.ios ? (
          iosRel && !iosExpired ? (
            <a className="mob-pill mob-pill--rec" href={iosUrl} onClick={handleIosLinkClick}>
              <Icon name="download" size={14} />
              <span>{t('desktop.installNow')}</span>
            </a>
          ) : (
            <button type="button" className="mob-pill" disabled>
              <Icon name="alert" size={14} />
              <span>{t('desktop.profileExpired')}</span>
            </button>
          )
        ) : (
          <button
            type="button"
            className={joinClasses('mob-pill', iosCopied && 'mob-pill--done')}
            disabled={!iosRel || iosExpired}
            onClick={async () => {
              if (iosUrl && iosCopyKey && (await copyText(iosUrl))) {
                setCopiedKey(iosCopyKey)
                track(iosVariant, iosRel, iosUrl)
              }
            }}
          >
            {iosCopied ? <CheckDrawIcon size={14} /> : <Icon name="copy" size={14} />}
            <span>{iosCopied ? t('desktop.copiedLink') : t('desktop.copyInstallLink')}</span>
          </button>
        )
      }
    />
  ) : null)

  const renderAndroidCard = () => (androidVariant ? (
    <MobileCard
      key="android"
      platform="android"
      title="Android"
      badge={client.android ? t('desktop.yourOS') : undefined}
      sizeText={releaseSize(androidRel)}
      reqParts={[
        ...requirementsParts('android', androidVariant.min_os, androidRel?.min_os, undefined, androidVariant.arch),
        releaseLabel(androidRel),
      ].filter(Boolean)}
      qr={androidQr}
      qrAlt={t('desktop.androidQrAlt')}
      scanLabel={t('desktop.scanToInstall')}
      zoomHint={t('desktop.zoomQrHint')}
      showQr={showMobileQr}
      onZoomQr={() => androidQr && setZoomQr({ title: `${data.product.name} · Android`, url: androidUrl, qr: androidQr })}
      action={
        <button
          type="button"
          disabled={!androidRel || androidProbing}
          className={joinClasses('mob-pill', androidDone ? 'mob-pill--done' : Boolean(androidRel) && client.android && 'mob-pill--rec')}
          onClick={() => void download(androidVariant, androidRel, androidKey)}
        >
          {androidDone ? <CheckDrawIcon size={14} /> : <Icon name="download" size={14} />}
          <span>
            {androidProbing
              ? t('desktop.probingRoute')
              : androidDone
                ? (lanAttempt === androidRel?.id ? t('desktop.switchPublicDownload') : t('desktop.startedDownload'))
                : androidOfficeOnly
                  ? t('desktop.uploadingOfficeOnly')
                  : t('desktop.downloadApk')}
          </span>
        </button>
      }
    />
  ) : null)

  const mobileSection = iosVariant || androidVariant ? (
    <div className="grid-2">
      {client.android
        ? [renderAndroidCard(), renderIosCard()]
        : [renderIosCard(), renderAndroidCard()]}
    </div>
  ) : null

  const desktopSection = desktopGroups.length > 0 ? (
    <div className="grid-3">
      {desktopGroups.map(([platform, pvs]) => {
        const rec = client.platform === platform ? pvs.find((v) => variantMatchesArch(v, client.arch)) || pvs[0] : null
        const firstRel = selectedReleaseFromIndex(releaseIndex, pvs[0], active)
        const reqItems = requirementsParts(platform, pvs[0].min_os, firstRel?.min_os, undefined, pvs[0].arch)
        return (
          <article key={platform} className="plat">
            <div className="plat-head">
              <div className="plat-title-group">
                <span className="plat-os-icon"><PlatformIcon platform={platform} size={20} /></span>
                <div className="plat-title-stack">
                  <h2 className="plat-title">{platformLabel(platform)}</h2>
                  <p className="plat-req">
                    {reqItems.map((part, idx) => <span key={`${idx}-${part}`}>{part}</span>)}
                  </p>
                </div>
              </div>
              {client.platform === platform ? <span className="status-pill status-pill--signal">{t('desktop.yourOS')}</span> : null}
            </div>
            <div className="dl-list">
              {pvs.map((v) => {
                const rel = selectedReleaseFromIndex(releaseIndex, v, active)
                const key = downloadKey(v, rel)
                const done = matchesReleaseKey(downloaded, key)
                const showOfficeOnly = Boolean(rel?.uploading) && (!rel?.lan_cache || matchesReleaseKey(officeOnly, key))
                const probing = hasReleaseKey(probingKeys, key)
                const isRec = Boolean(rel) && !done && rec?.id === v.id
                const ext = extLabel(v, rel)
                const ver = releaseLabel(rel)
                return (
                  <button
                    key={v.id}
                    type="button"
                    disabled={!rel || probing}
                    onClick={() => void download(v, rel, key)}
                    className={joinClasses('dl-btn', done && 'dl-btn--done', isRec && 'dl-btn--rec')}
                  >
                    <span className="dl-left">
                      {done ? <CheckDrawIcon size={16} /> : <Icon name="download" size={16} />}
                      <span className="dl-label-wrap">
                        <span className="dl-name">{downloadNameLabel(platform, v)}</span>
                        {ext ? <span className="dl-ext">{ext}</span> : null}
                        {ver ? <span className="dl-ext">{ver}</span> : null}
                        {platform === 'macos' ? (
                          <span className={joinClasses('tag-chip tag-chip--compact', isRec && 'tag-chip--ready')}>
                            {rel?.notarized ? t('desktop.notarized') : t('desktop.notNotarized')}
                          </span>
                        ) : null}
                      </span>
                    </span>
                    <span className="dl-size">
                      {probing ? t('desktop.probingShort') : done ? (lanAttempt === rel?.id ? t('desktop.switchPublicShort') : t('desktop.startedShort')) : showOfficeOnly ? t('desktop.officeOnlyShort') : releaseSize(rel)}
                    </span>
                  </button>
                )
              })}
            </div>
          </article>
        )
      })}
    </div>
  ) : null

  return (
    <div className="d-page">
      <header className="d-top-wrap">
        <div className="d-top">
          <a className="brand-lockup" href={installPageUrl}>
            <BrandMark size={24} />
            <span className="d-wordmark">AOTA</span>
          </a>
          <nav className="d-nav" aria-label={t('desktop.navAria')}>
            <ThemeToggle variant="pill" />
            <LanguageToggle variant="pill" />
            <button
              type="button"
              className={joinClasses('d-pill-btn', copiedKey === 'page' && 'd-pill-btn--done')}
              onClick={async () => { if (await copyText(installPageUrl)) setCopiedKey('page') }}
            >
              {copiedKey === 'page' ? <CheckDrawIcon size={14} /> : <Icon name="copy" size={14} />}
              <span>{copiedKey === 'page' ? t('desktop.copiedLink') : t('desktop.copyPageLink')}</span>
            </button>
          </nav>
        </div>
      </header>

      <main className="d-wrap">
        <section className="d-hero">
          <AppIcon product={data.product} className="app-icon app-icon--desktop" />
          <div className="d-hero-copy">
            <h1 className="d-app-name">{data.product.name}</h1>
            {data.product.description ? <p className="d-desc">{data.product.description}</p> : null}
            <div className="d-meta-pills">
              {active?.version ? <span className="tag-chip tag-chip--version">v{active.version}</span> : null}
              {active?.build ? <span className="tag-chip">Build {active.build}</span> : null}
              {active?.created_at ? <span className="d-meta-time">{formatReleaseTime(active.created_at)}</span> : null}
              {pinnedRelease && active?.id === pinnedRelease.id ? <span className="tag-chip tag-chip--signal">{t('desktop.pinnedVersion')}</span> : null}
            </div>
          </div>

          {recDesktopVariant && recDesktopRel ? (
            <div className="d-hero-cta">
              <button
                type="button"
                className={joinClasses('hero-dl-btn', recDesktopDone && 'hero-dl-btn--done')}
                disabled={recDesktopProbing}
                onClick={() => void download(recDesktopVariant, recDesktopRel, recDesktopKey)}
              >
                {recDesktopDone ? <CheckDrawIcon size={16} /> : <PlatformIcon platform={recDesktopVariant.platform} size={16} />}
                <span>
                  {recDesktopProbing
                    ? t('desktop.probingFastest')
                    : recDesktopDone
                      ? (lanAttempt === recDesktopRel.id ? t('desktop.startedSwitchPublic') : t('desktop.startedDownload'))
                      : recDesktopOfficeOnly
                        ? t('desktop.officeOnlyHero')
                        : t('desktop.downloadFor', { platform: platformLabel(recDesktopVariant.platform), arch: downloadNameLabel(recDesktopVariant.platform, recDesktopVariant) })}
                </span>
                {!recDesktopDone && !recDesktopOfficeOnly && !recDesktopProbing ? (
                  <span className="hero-dl-meta">
                    {[extLabel(recDesktopVariant, recDesktopRel), releaseSize(recDesktopRel)].filter(Boolean).map((item, idx) => (
                      <span key={`${idx}-${item}`}>{item}</span>
                    ))}
                  </span>
                ) : null}
              </button>
            </div>
          ) : client.ios && iosVariant && iosRel && !iosExpired ? (
            <div className="d-hero-cta">
              <a
                className="hero-dl-btn"
                href={iosUrl}
                onClick={handleIosLinkClick}
              >
                <PlatformIcon platform="ios" size={16} />
                <span>{t('desktop.installFor', { platform: iosPlatformLabel(iosRel.device_family) })}</span>
                <span className="hero-dl-meta">
                  {[extLabel(iosVariant, iosRel), releaseSize(iosRel)].filter(Boolean).map((item, idx) => (
                    <span key={`${idx}-${item}`}>{item}</span>
                  ))}
                </span>
              </a>
            </div>
          ) : client.android && androidVariant && androidRel ? (
            <div className="d-hero-cta">
              <button
                type="button"
                className={joinClasses('hero-dl-btn', androidDone && 'hero-dl-btn--done')}
                disabled={androidProbing}
                onClick={() => void download(androidVariant, androidRel, androidKey)}
              >
                {androidDone ? <CheckDrawIcon size={16} /> : <PlatformIcon platform="android" size={16} />}
                <span>
                  {androidProbing
                    ? t('desktop.probingFastest')
                    : androidDone
                      ? (lanAttempt === androidRel.id ? t('desktop.startedSwitchPublic') : t('desktop.startedDownload'))
                      : androidOfficeOnly
                        ? t('desktop.officeOnlyHero')
                        : t('desktop.downloadPlatform', { platform: 'Android' })}
                </span>
                {!androidDone && !androidOfficeOnly && !androidProbing ? (
                  <span className="hero-dl-meta">
                    {[extLabel(androidVariant, androidRel), releaseSize(androidRel)].filter(Boolean).map((item, idx) => (
                      <span key={`${idx}-${item}`}>{item}</span>
                    ))}
                  </span>
                ) : null}
              </button>
            </div>
          ) : null}
        </section>

        <section className="platforms" aria-label={t('desktop.allPlatformsAria')}>
          {isMobileClient ? (
            <>
              {mobileSection}
              {desktopSection}
            </>
          ) : (
            <>
              {desktopSection}
              {mobileSection}
            </>
          )}
        </section>

        <section className="bottom-grid" aria-label={t('desktop.notesHistoryAria')}>
          <div className="info-card">
            <div className="info-card-head">
              <h2 className="sec-h">{t('desktop.releaseNotes')}</h2>
              {active?.version ? (
                <span className="sec-meta">
                  <span>v{active.version}</span>
                  {active.build ? <span>Build {active.build}</span> : null}
                </span>
              ) : null}
            </div>
            {lines.length > 0 ? (
              <ul className="notes">{lines.map((l, i) => <li key={`${i}-${l.slice(0, 12)}`}>{l}</li>)}</ul>
            ) : (
              <p className="notes-empty">{t('desktop.noReleaseNotes')}</p>
            )}
          </div>

          <div className="info-card">
            <div className="info-card-head">
              <h2 className="sec-h">{t('desktop.versionHistory')}</h2>
              <span className="sec-meta">{t('desktop.buildCount', { count: versionGroups.length })}</span>
            </div>
            <div className="ver-list">
              {visibleVersions.map((g) => {
                const k = groupKey(g)
                return (
                  <VersionHistoryRow
                    key={k}
                    release={g}
                    isOn={k === activeKey}
                    unnamedLabel={unnamedVersionLabel}
                    expiredLabel={expiredShortLabel}
                    onSelect={handleSelectVersion}
                  />
                )
              })}
              {remainingVersions > 0 ? (
                <button
                  type="button"
                  className="list-more-btn"
                  onClick={() => setHistoryLimit((n) => n + HISTORY_PAGE_SIZE)}
                >
                  {t('common.showMore', { count: remainingVersions })}
                </button>
              ) : null}
            </div>
          </div>
        </section>
      </main>

      {zoomQr ? (
        <Suspense fallback={null}>
          <QrZoomDialog
            zoomQr={zoomQr}
            copied={copiedKey === 'zoom'}
            onClose={() => setZoomQr(null)}
            onCopy={(url) => void handleCopyZoom(url)}
          />
        </Suspense>
      ) : null}
    </div>
  )
}

export const mobilePlatformFromQuery = platformFromQuery
