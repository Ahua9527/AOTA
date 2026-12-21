import { useEffect, useRef, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { AppIcon } from './AppIcon'
import { BrandMark, CheckDrawIcon, Icon, PlatformIcon } from './Icon'
import { LanguageToggle } from './LanguageToggle'
import { ThemeToggle } from './ThemeToggle'
import { Sheet } from './Sheet'
import { markProfileStarted, profileStartedRecently, useQrCode, useUdidStatus } from '../hooks'
import { copyText, lanLink, postEvent, probeLAN, triggerDownload } from '../lib/api'
import { archLabel, type ClientInfo } from '../lib/platform'
import { getTelemetrySessionID, trackTelemetry, withSessionParam } from '../lib/telemetry'
import {
  changelogLines, cleanMinOS, extLabel, firstLine, formatDate, formatReleaseTime,
  isProfileExpired, joinClasses, platformLabel, releaseLabel, releaseMeta, releaseMetaParts, releaseSize,
} from '../lib/format'
import type { ProductPayload, ReleaseItem, SheetKind, VariantItem } from '../types'

type Phase = 'unbound' | 'profile' | 'waiting' | 'ready' | 'done'
type FeedbackCode = 'unverified_app' | 'unable_to_install' | 'stuck_downloading' | 'profile_not_found' | 'app_crash' | 'other'
const FEEDBACK_CODES: FeedbackCode[] = [
  'unverified_app', 'unable_to_install', 'stuck_downloading', 'profile_not_found', 'app_crash', 'other',
]

function buildUrl(overrides: Record<string, string | null> = {}, full = false): string {
  const url = new URL(window.location.href)
  url.searchParams.delete('udid_bound'); url.searchParams.delete('variant'); url.searchParams.delete('udid_claim')
  for (const [k, v] of Object.entries(overrides)) { if (!v) url.searchParams.delete(k); else url.searchParams.set(k, v) }
  return full ? url.toString() : `${url.pathname}${url.search}`
}
const navigate = (o: Record<string, string | null>) => { window.location.href = buildUrl(o) }
const initialPhase = (variant: VariantItem, release: ReleaseItem): Phase =>
  variant.platform !== 'ios' || release.provisioning_profile?.provisions_all_devices ? 'ready'
    : profileStartedRecently() ? 'profile' : 'unbound'

/** 3-step optical progress stepper for iOS Ad-Hoc UDID registration. */
function IOSStepper({ phase }: { phase: Phase }) {
  const { t } = useTranslation()
  const stepIndex = phase === 'unbound' ? 0 : phase === 'profile' || phase === 'waiting' ? 1 : phase === 'ready' ? 2 : 3
  const steps = [t('mobile.stepEnroll'), t('mobile.stepProfile'), t('mobile.stepInstall')]
  const pct = stepIndex === 0 ? 0 : stepIndex === 1 ? 50 : 100

  return (
    <div className="stepper" aria-label={t('mobile.stepperAria')}>
      <div className="stepper-track" aria-hidden="true">
        <div className="stepper-fill" style={{ width: `${pct}%` }} />
      </div>
      {steps.map((label, i) => {
        const completed = i < stepIndex
        const current = i === stepIndex
        return (
          <div className={joinClasses('stepper-node', completed && 'stepper-node--done', current && 'stepper-node--now')} key={i}>
            <span className="stepper-circle">
              {completed ? <CheckDrawIcon size={14} /> : <span>{i + 1}</span>}
            </span>
            <span className="stepper-label">{label}</span>
          </div>
        )
      })}
    </div>
  )
}

function StateBody({
  data, topRight, faded, meta, children, footer,
}: {
  data: ProductPayload
  topRight?: ReactNode
  faded?: boolean
  meta: string | string[]
  children: ReactNode
  footer?: ReactNode
}) {
  const parts = Array.isArray(meta) ? meta : [meta]
  return (
    <>
      <header className="m-top">
        <span className="brand-lockup">
          <BrandMark size={20} />
          <span className="wordmark">AOTA</span>
        </span>
        <div className="m-top-right">
          {topRight}
          <ThemeToggle variant="icon" />
          <LanguageToggle variant="icon" />
        </div>
      </header>
      <main className="state-stage">
        <div className="state-card">
          <AppIcon product={data.product} className="app-icon app-icon--state" faded={faded} />
          <div className="gate-heading">
            <h1 className="m-app-name">{data.product.name}</h1>
            <p className="m-meta">
              {parts.filter(Boolean).map((part, idx) => (
                <span key={`${idx}-${part}`} className={idx === 0 && parts.length > 1 ? 'm-meta-strong' : 'm-meta-item'}>{part}</span>
              ))}
            </p>
          </div>
          {children}
        </div>
      </main>
      {footer ? <footer className="state-foot">{footer}</footer> : null}
    </>
  )
}

export function MobilePage({
  data, variant, release, latest, pinned, client,
}: {
  data: ProductPayload
  variant: VariantItem
  release: ReleaseItem
  latest: ReleaseItem | null
  pinned: boolean
  client: ClientInfo
}) {
  const { t } = useTranslation()
  const [sheet, setSheet] = useState<SheetKind>('')
  const [copied, setCopied] = useState(false)
  const [phase, setPhase] = useState<Phase>(() => initialPhase(variant, release))
  const [started, setStarted] = useState(false)
  const [progressFor, setProgressFor] = useState('')
  const [preparedLAN, setPreparedLAN] = useState<string | null>(null)
  const [probingLAN, setProbingLAN] = useState(false)
  const [usedLAN, setUsedLAN] = useState(false)
  const [officeOnly, setOfficeOnly] = useState(false)
  const [skippedReg, setSkippedReg] = useState(false)
  const [retryCooling, setRetryCooling] = useState(false)
  const [retryCount, setRetryCount] = useState(0)
  const [deviceName, setDeviceName] = useState('')
  const [feedbackCode, setFeedbackCode] = useState<FeedbackCode>('unverified_app')
  const [feedbackNote, setFeedbackNote] = useState('')
  const [feedbackSent, setFeedbackSent] = useState<FeedbackCode | ''>('')
  const label = deviceName.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '')
  const validLabel = label !== '' && [...label].length <= 128 && !/\p{Cc}/u.test(label)
  const lanProbe = useRef<AbortController | null>(null)
  const preprobedLAN = useRef<{ href: string; ticket: string; fetchedAt: number } | null>(null)
  const retryTimer = useRef<number | null>(null)
  const visitedBuild = useRef('')
  const blockedBuild = useRef('')
  const waitingBuild = useRef('')
  const build = `${variant.id}:${release.id}`
  const [shownBuild, setShownBuild] = useState(build)
  if (shownBuild !== build) {
    setShownBuild(build)
    setPhase(initialPhase(variant, release))
    setStarted(false)
    setPreparedLAN(null)
    setProbingLAN(false)
    setUsedLAN(false)
    setOfficeOnly(false)
    setSkippedReg(false)
    setRetryCooling(false)
    setRetryCount(0)
  }
  const progress = progressFor === build

  const isIOS = variant.platform === 'ios'
  const isAndroid = variant.platform === 'android'
  const tablet = isIOS && client.ipad
  const expired = isIOS && isProfileExpired(release.provisioning_profile)
  const webview = isIOS && Boolean(client.inAppBrowser)
  const ipadMismatch = !webview && isIOS && !client.ipad && release.device_family === 'ipad'
  const needsReg = isIOS && !release.provisioning_profile?.provisions_all_devices
  const udid = useUdidStatus(needsReg && !webview ? variant.id : '', release.id)
  const checkingReg = needsReg && phase === 'unbound' && udid.checking
  useEffect(() => () => {
    lanProbe.current?.abort()
    if (retryTimer.current !== null) window.clearTimeout(retryTimer.current)
  }, [build])

  // Pre-probe LAN cache in the background for office clients so clicking Install
  // triggers itms-services:// synchronously without losing iOS Safari userActivation.
  useEffect(() => {
    preprobedLAN.current = null
    const href = release.actions.download
    if (!release.lan_cache || !href || webview || expired || ipadMismatch) return
    const controller = new AbortController()
    const probeStart = performance.now()
    void probeLAN(href, controller.signal).then((ticket) => {
      if (controller.signal.aborted) return
      const probeMs = Math.round(performance.now() - probeStart)
      preprobedLAN.current = { href, ticket, fetchedAt: Date.now() }
      const isOfficeOnly = Boolean(release.uploading && !ticket)
      setOfficeOnly(isOfficeOnly)
      trackTelemetry({
        type: 'lan.probe',
        productID: data.product.id,
        variantID: variant.id,
        releaseID: release.id,
        status: ticket ? 'ok' : isOfficeOnly ? 'office_only' : 'miss',
        durationMs: probeMs,
        extra: {
          product_id: data.product.id,
          platform: variant.platform,
          href,
          path: window.location.pathname,
          hit: Boolean(ticket),
          uploading: Boolean(release.uploading),
          preprobe: true,
        },
      })
    })
    return () => controller.abort()
  }, [build, data.product.id, variant.id, variant.platform, release.id, release.lan_cache, release.uploading, release.actions.download, webview, expired, ipadMismatch])

  useEffect(() => {
    if (visitedBuild.current === build) return
    visitedBuild.current = build
    trackTelemetry({
      type: 'visit',
      productID: data.product.id,
      variantID: variant.id,
      releaseID: release.id,
      status: 'ok',
      extra: {
        layout: 'mobile',
        platform: variant.platform,
        ipad: client.ipad,
        in_app_browser: client.inAppBrowser || '',
        needs_reg: needsReg,
        path: window.location.pathname,
      },
    })
  }, [build, data.product.id, variant.id, variant.platform, release.id, client.ipad, client.inAppBrowser, needsReg])

  const blockReason = webview
    ? 'webview'
    : isIOS && !client.ipad && release.device_family === 'ipad'
      ? 'ipad_only'
      : expired
        ? 'profile_expired'
        : ''

  useEffect(() => {
    if (!blockReason) return
    const sig = `${build}:${blockReason}`
    if (blockedBuild.current === sig) return
    blockedBuild.current = sig
    trackTelemetry({
      type: 'page.blocked',
      productID: data.product.id,
      variantID: variant.id,
      releaseID: release.id,
      status: 'blocked',
      errorCode: blockReason,
      extra: {
        platform: variant.platform,
        ipad: client.ipad,
        in_app_browser: client.inAppBrowser || '',
        path: window.location.pathname,
      },
    })
  }, [blockReason, build, data.product.id, variant.id, variant.platform, release.id, client.ipad, client.inAppBrowser])

  useEffect(() => {
    if (phase !== 'waiting') return
    if (waitingBuild.current === build) return
    waitingBuild.current = build
    trackTelemetry({
      type: 'waiting.entered',
      productID: data.product.id,
      variantID: variant.id,
      releaseID: release.id,
      status: 'ok',
      extra: { bound: udid.bound, eligibility: udid.eligibility, platform: variant.platform },
    })
  }, [phase, build, data.product.id, variant.id, variant.platform, release.id, udid.bound, udid.eligibility])

  useEffect(() => {
    if (!needsReg || skippedReg || expired || webview || phase === 'done' || udid.checking) return
    if (udid.eligibility === 'unavailable') setPhase('waiting')
    else if (udid.bound) setPhase('ready')
    else if (phase !== 'profile') setPhase('unbound')
  }, [needsReg, skippedReg, expired, webview, udid.bound, udid.eligibility, udid.checking, phase])

  useEffect(() => {
    if (!needsReg || expired || webview || (phase !== 'profile' && phase !== 'waiting')) return
    const timer = window.setInterval(() => void udid.refresh(), 3000)
    return () => window.clearInterval(timer)
  }, [needsReg, expired, webview, phase, udid.refresh])

  useEffect(() => {
    if (!copied) return
    const timer = window.setTimeout(() => setCopied(false), 1800)
    return () => window.clearTimeout(timer)
  }, [copied])

  const shareUrl = buildUrl({}, true)
  const qr = useQrCode(shareUrl, 176)
  const lines = changelogLines(release.changelog)
  const metaParts = [
    release.version ? `v${release.version}` : '',
    release.build ? `Build ${release.build}` : '',
    releaseSize(release),
    release.min_os ? `${tablet ? 'iPadOS' : platformLabel(variant.platform)} ${cleanMinOS(release.min_os)}+` : '',
  ].filter(Boolean)
  const latestLinkRelease = latest && latest.id !== release.id ? latest : null
  const canInstall = Boolean(release.actions.ios_install)
  const track = (
    type: string,
    href: string,
    extra: Record<string, unknown> = {},
    opts?: { status?: string; errorCode?: string; durationMs?: number },
  ) =>
    postEvent(
      type,
      variant.id,
      release.id,
      { product_id: data.product.id, platform: variant.platform, href, path: window.location.pathname, ...extra },
      { productID: data.product.id, ...opts },
    )
  const handleCopy = async (v: string) => { if (await copyText(v)) setCopied(true) }
  const openFeedback = () => {
    setFeedbackCode(phase === 'profile' ? 'profile_not_found' : 'unverified_app')
    setFeedbackNote('')
    setFeedbackSent('')
    setSheet('feedback')
  }
  const submitFeedback = () => {
    trackTelemetry({
      type: 'install.issue_feedback',
      productID: data.product.id,
      variantID: variant.id,
      releaseID: release.id,
      status: 'feedback',
      errorCode: feedbackCode,
      extra: {
        code: feedbackCode,
        note: feedbackNote.trim().slice(0, 240),
        phase,
        used_lan: usedLAN,
        skipped_reg: skippedReg,
        ipad: client.ipad,
        platform: variant.platform,
        path: window.location.pathname,
      },
    })
    setFeedbackSent(feedbackCode)
  }
  const refreshWithProgress = (delay = 600) => {
    const forBuild = build
    setProgressFor(forBuild)
    track('waiting.recheck', window.location.pathname, { phase }, { status: 'retry' })
    void udid.refresh().finally(() => window.setTimeout(() => setProgressFor((p) => (p === forBuild ? '' : p)), delay))
  }

  function startProfile(isRedownload = false) {
    if (!validLabel) {
      setPhase('unbound') // Re-downloading after a reload requires a new label.
      return
    }
    markProfileStarted(); setPhase('profile')
    const p = new URLSearchParams({ variant: variant.id })
    if (release.id) p.set('release', release.id)
    p.set('sid', getTelemetrySessionID())
    const path = '/udid/profile.mobileconfig'
    track(isRedownload ? 'profile.redownload' : 'bind', path, { redownload: isRedownload }, { status: isRedownload ? 'retry' : 'ok' })
    p.set('name', label)
    window.location.href = `${path}?${p.toString()}`
  }

  function downloadAndroid(ticket = '', mode: 'normal' | 'retry' | 'switch_public' = 'normal') {
    const href = release.actions.download || ''
    if (href) {
      track('install', href, { used_lan: Boolean(ticket), mode }, { status: 'ok' })
      if (mode === 'retry') track('install.retry', href, { platform: 'android' }, { status: 'retry' })
      if (mode === 'switch_public') track('install.switch_public', href, { platform: 'android' }, { status: 'retry' })
      setStarted(true)
      setUsedLAN(Boolean(ticket))
      triggerDownload(withSessionParam(lanLink(href, ticket)))
    }
  }

  function installIOS(ticket = '', mode: 'normal' | 'retry' | 'switch_public' = 'normal') {
    const href = release.actions.ios_install || ''
    const manifest = release.actions.ios_manifest || ''
    track('install', href, { used_lan: Boolean(ticket && manifest), skipped_reg: skippedReg, mode }, { status: 'ok' })
    if (mode === 'retry') track('install.retry', href, { skipped_reg: skippedReg }, { status: 'retry' })
    if (mode === 'switch_public') track('install.switch_public', href, { skipped_reg: skippedReg }, { status: 'retry' })
    setPhase('done')
    setUsedLAN(Boolean(ticket && manifest))
    if (manifest) {
      const targetManifest = withSessionParam(ticket ? lanLink(manifest, ticket) : manifest)
      window.location.href = `itms-services://?action=download-manifest&url=${encodeURIComponent(targetManifest)}`
      return
    }
    window.location.href = href
  }

  const sheets = sheet === 'history' ? (
    <Sheet title={t('mobile.historyTitle')} onClose={() => setSheet('')}>
      <div className="sheet-list">
        {variant.releases.map((item) => {
          const exp = isProfileExpired(item.provisioning_profile), cur = item.id === release.id
          return (
            <button
              key={item.id}
              type="button"
              className={joinClasses('sheet-row', cur && 'sheet-row--current')}
              onClick={() => { setSheet(''); if (!cur) navigate({ r: item.id, platform: variant.platform }) }}
            >
              <span className="sheet-row-main">
                <span className="sheet-row-title">
                  <span>{item.version ? `v${item.version}` : t('desktop.unnamedVersion')}</span>
                  {item.build ? <span className="sheet-row-build">Build {item.build}</span> : null}
                  {cur ? <span className="tag-chip tag-chip--signal tag-chip--compact">{t('mobile.currentTag')}</span> : null}
                </span>
                <span className={joinClasses('sheet-row-sub', exp && 'text-danger')}>
                  {exp ? t('mobile.profileExpired') : firstLine(item.changelog) || releaseMeta(item)}
                </span>
              </span>
              <time className="sheet-time" dateTime={item.created_at}>{formatReleaseTime(item.created_at)}</time>
            </button>
          )
        })}
      </div>
    </Sheet>
  ) : sheet === 'platforms' ? (
    <Sheet title={t('mobile.switchPlatformTitle')} onClose={() => setSheet('')}>
      <div className="sheet-list">
        {data.variants.map((other) => {
          const rel = other.releases.find((i) => i.id === release.id) || other.latest_release || other.releases[0] || null
          const cur = other.id === variant.id
          const metaItems = [releaseLabel(rel), archLabel(other.arch), extLabel(other, rel), releaseSize(rel)].filter(Boolean)
          return (
            <button
              key={other.id}
              type="button"
              className={joinClasses('sheet-row', cur && 'sheet-row--current')}
              onClick={() => { setSheet(''); if (!cur) navigate({ platform: other.platform, r: rel?.id || null }) }}
            >
              <span className="sheet-plat-wrap">
                <span className="sheet-plat-icon"><PlatformIcon platform={other.platform} size={16} /></span>
                <span className="sheet-row-main">
                  <span className="sheet-row-title">{platformLabel(other.platform)}</span>
                  <span className="sheet-row-meta">
                    {metaItems.map((part, idx) => <span key={`${idx}-${part}`}>{part}</span>)}
                  </span>
                </span>
              </span>
              {cur ? <span className="tag-chip tag-chip--signal tag-chip--compact">{t('mobile.currentTag')}</span> : <Icon name="chevron" size={16} className="sheet-arrow" />}
            </button>
          )
        })}
      </div>
    </Sheet>
  ) : sheet === 'share' ? (
    <Sheet title={t('mobile.shareTitle')} onClose={() => setSheet('')}>
      <div className="qr-wrap">{qr ? <img src={qr} width={152} height={152} alt={t('mobile.shareQrAlt')} /> : null}</div>
      <p className="sheet-share-hint">{t('mobile.shareHint')}</p>
      <button type="button" className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide')} onClick={() => void handleCopy(shareUrl)}>
        {copied ? <CheckDrawIcon size={16} /> : <Icon name="copy" size={16} />}
        <span>{copied ? t('mobile.copiedLink') : t('mobile.copyInstallLink')}</span>
      </button>
    </Sheet>
  ) : sheet === 'feedback' ? (
    <Sheet title={t('mobile.feedbackTitle')} onClose={() => setSheet('')}>
      {feedbackSent ? (
        <div className="feedback-done">
          <div className="status-pill status-pill--ready" role="status">
            <CheckDrawIcon size={14} />
            <span>{t('mobile.feedbackSubmittedTitle')}</span>
          </div>
          <p className="feedback-tip">{t(`mobile.feedbackTip.${feedbackSent}`)}</p>
          <button type="button" className="cta cta--primary cta--wide" onClick={() => setSheet('')}>
            <span>{t('mobile.feedbackDone')}</span>
          </button>
        </div>
      ) : (
        <div className="feedback-form">
          <p className="sheet-share-hint">{t('mobile.feedbackDesc')}</p>
          <div className="feedback-options" role="radiogroup" aria-label={t('mobile.feedbackTitle')}>
            {FEEDBACK_CODES.map((code) => (
              <button
                key={code}
                type="button"
                role="radio"
                aria-checked={feedbackCode === code}
                className={joinClasses('feedback-option', feedbackCode === code && 'feedback-option--on')}
                onClick={() => setFeedbackCode(code)}
              >
                <span className="feedback-radio" aria-hidden="true" />
                <span>{t(`mobile.feedbackReason.${code}`)}</span>
              </button>
            ))}
          </div>
          <input
            className="gate-input"
            value={feedbackNote}
            onChange={(e) => setFeedbackNote(e.target.value)}
            maxLength={240}
            placeholder={t('mobile.feedbackNotePlaceholder')}
            aria-label={t('mobile.feedbackNotePlaceholder')}
          />
          <button type="button" className="cta cta--primary cta--wide" onClick={submitFeedback}>
            <span>{t('mobile.feedbackSubmit')}</span>
          </button>
        </div>
      )}
    </Sheet>
  ) : null

  let isStatePage = false
  let body: ReactNode

  if (ipadMismatch) {
    isStatePage = true
    body = (
      <StateBody
        data={data}
        meta={releaseMetaParts(release)}
        footer={
          <div className="sub-action-row">
            <button type="button" className="foot-link" onClick={() => setSheet('share')}>{t('mobile.scanOnIpad')}</button>
            {data.variants.length > 1 ? (
              <button type="button" className="foot-link" onClick={() => setSheet('platforms')}>{t('mobile.switchOtherPlatform')}</button>
            ) : null}
            <button type="button" className="foot-link" onClick={() => setSheet('history')}>{t('mobile.viewReleaseNotes')}</button>
          </div>
        }
      >
        <div className="status-pill status-pill--warn" role="status">
          <span className="dot" aria-hidden="true" />
          <span>{t('mobile.ipadOnlyPill')}</span>
        </div>
        <button type="button" className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide')} onClick={() => void handleCopy(shareUrl)}>
          {copied ? <CheckDrawIcon size={16} /> : <Icon name="copy" size={16} />}
          <span>{copied ? t('mobile.copiedLink') : t('mobile.copyForIpad')}</span>
        </button>
      </StateBody>
    )
  } else if (!webview && expired) {
    isStatePage = true
    const fb = variant.releases.find((i) => !isProfileExpired(i.provisioning_profile)) || variant.releases[0] || null
    const href = fb && fb.id !== latest?.id ? buildUrl({ r: fb.id }) : buildUrl({ r: null })
    body = (
      <StateBody
        data={data}
        faded
        meta={releaseMetaParts(release)}
        footer={
          <button type="button" className="foot-link" onClick={() => void handleCopy(release.id)}>
            {copied ? t('mobile.copiedBuildId', { id: release.id }) : t('mobile.copyBuildIdFeedback')}
          </button>
        }
      >
        <div className="status-pill status-pill--danger" role="alert">
          <span className="dot" aria-hidden="true" />
          <span>{t('mobile.profileExpiredAt', { date: formatDate(release.provisioning_profile?.expiration_date) })}</span>
        </div>
        <a className="cta cta--primary cta--wide" href={href}>
          <span>{fb?.version ? t('mobile.goAvailableVersion', { version: fb.version }) : t('mobile.viewLatestVersion')}</span>
        </a>
      </StateBody>
    )
  } else if (!webview && isIOS && phase === 'waiting') {
    isStatePage = true
    body = (
      <StateBody
        data={data}
        meta={udid.bound ? t('mobile.waitingBoundMeta') : t('mobile.waitingUnavailableMeta')}
        footer={
          <div className="sub-action-row">
            <a className="foot-link" href={buildUrl({ r: pinned ? release.id : null, platform: 'ios' })}>{t('mobile.backToMain')}</a>
            <button type="button" className="foot-link" onClick={openFeedback}>{t('mobile.reportTrouble')}</button>
          </div>
        }
      >
        {needsReg ? <IOSStepper phase="waiting" /> : null}
        <div className="status-pill status-pill--warn" role="status" aria-live="polite">
          <span className="dot-beacon"><span className="dot" /><span className="beacon-ring" /></span>
          <span>{t('mobile.waitingResignPill')}</span>
        </div>
        <button type="button" className="cta cta--primary cta--wide" onClick={() => refreshWithProgress(500)} disabled={progress || udid.checking}>
          <Icon name="refresh" size={16} />
          <span>{progress || udid.checking ? t('mobile.checking') : t('mobile.recheckNow')}</span>
        </button>
      </StateBody>
    )
  } else {
    const isDone = !webview && ((!isAndroid && phase === 'done') || (isAndroid && started))
    const syncingExternal = Boolean(release.uploading && !release.lan_cache)
    const statusText = syncingExternal
      ? t('mobile.syncingCloudStatus')
      : officeOnly && release.uploading
        ? t('mobile.officeOnlyStatus')
        : isAndroid
          ? (started ? t('mobile.androidDownloadStatus') : '')
          : phase === 'profile'
            ? t('mobile.profileStepStatus')
            : phase === 'done'
              ? (retryCount >= 1 ? t('mobile.retryTroubleHint') : t('mobile.iosDoneStatus'))
              : ''
    const statusTone = syncingExternal || (officeOnly && release.uploading) || (phase === 'done' && retryCount >= 1)
      ? 'warn'
      : isAndroid || phase === 'done'
        ? 'ready'
        : 'info'
    const ctaLabel = probingLAN
      ? t('mobile.probingFastest')
      : syncingExternal
        ? t('common.uploading')
        : isAndroid
          ? (started ? t('mobile.startedDownload') : t('mobile.downloadPackage'))
          : phase === 'unbound'
            ? (checkingReg ? t('mobile.identifyingDevice') : t('mobile.enrollDevice'))
            : phase === 'profile'
              ? (progress ? t('mobile.checkingStatus') : t('mobile.profileInstalledBtn'))
              : phase === 'done'
                ? t('mobile.installDispatched')
                : canInstall
                  ? (preparedLAN === null ? t('mobile.installApp') : t('mobile.continueInstall'))
                  : t('mobile.notInstallable')
    const ctaClass = joinClasses(
      'cta',
      isDone && 'cta--done',
      !isAndroid && (phase === 'profile' || (phase === 'ready' && !canInstall)) && 'cta--secondary',
      ((!isAndroid && (phase === 'unbound' || (phase === 'ready' && canInstall))) || (isAndroid && !started)) && !syncingExternal && 'cta--primary',
    )
    const subLabel = retryCooling
      ? t('mobile.retryCooldown')
      : isAndroid && started
        ? t('mobile.redownload')
        : phase === 'profile'
          ? t('mobile.redownloadProfile')
          : phase === 'done'
            ? t('mobile.retryInstall')
            : ''

    async function startDownload(mode: 'normal' | 'retry' | 'switch_public' = 'normal') {
      if (probingLAN || (mode === 'retry' && retryCooling) || syncingExternal) return
      const start = isAndroid ? downloadAndroid : installIOS
      if (mode === 'retry') {
        setRetryCount((n) => n + 1)
        setRetryCooling(true)
        if (retryTimer.current !== null) window.clearTimeout(retryTimer.current)
        retryTimer.current = window.setTimeout(() => { retryTimer.current = null; setRetryCooling(false) }, 3000)
      }
      if (preparedLAN !== null) {
        setPreparedLAN(null)
        start(preparedLAN, mode)
        return
      }
      if (!release.lan_cache || !release.actions.download || (isAndroid && started && !release.uploading)) {
        start('', mode)
        return
      }
      // Use fresh background pre-probe result synchronously so iOS Safari keeps userActivation.
      const cached = preprobedLAN.current
      if (cached && cached.href === release.actions.download && Date.now() - cached.fetchedAt < 240_000) {
        const isOfficeOnly = Boolean(release.uploading && !cached.ticket)
        setOfficeOnly(isOfficeOnly)
        if (isOfficeOnly) return
        start(cached.ticket, mode)
        return
      }
      const controller = new AbortController()
      lanProbe.current = controller
      setProbingLAN(true)
      const probeStart = performance.now()
      const ticket = await probeLAN(release.actions.download, controller.signal)
      const probeMs = Math.round(performance.now() - probeStart)
      if (controller.signal.aborted) return
      lanProbe.current = null
      setProbingLAN(false)
      preprobedLAN.current = { href: release.actions.download, ticket, fetchedAt: Date.now() }
      const isOfficeOnly = Boolean(release.uploading && !ticket)
      setOfficeOnly(isOfficeOnly)
      track('lan.probe', release.actions.download, { hit: Boolean(ticket), uploading: Boolean(release.uploading) }, {
        status: ticket ? 'ok' : isOfficeOnly ? 'office_only' : 'miss',
        durationMs: probeMs,
      })
      if (isOfficeOnly) return
      if (!isAndroid && navigator.userActivation?.isActive !== true) {
        setPhase('ready')
        setPreparedLAN(ticket)
      } else {
        start(ticket, mode)
      }
    }

    function onCta() {
      if (isAndroid) { void startDownload(started ? 'retry' : 'normal'); return }
      if (phase === 'unbound') startProfile(false)
      else if (phase === 'profile' || phase === 'waiting') refreshWithProgress()
      else if (phase === 'ready' && canInstall) void startDownload('normal')
    }

    function startDirectInstall() {
      track('enroll.skip_direct', window.location.pathname, { platform: variant.platform }, { status: 'ok' })
      setSkippedReg(true)
      setPhase('ready')
      void startDownload('normal')
    }

    function backToEnroll() {
      lanProbe.current?.abort()
      lanProbe.current = null
      setProbingLAN(false)
      setPreparedLAN(null)
      setOfficeOnly(false)
      setUsedLAN(false)
      setSkippedReg(false)
      setPhase('unbound')
    }

    body = (
      <>
        <header className="m-top">
          <span className="brand-lockup">
            <BrandMark size={20} />
            <span className="wordmark">AOTA</span>
          </span>
          <div className="m-top-right">
            {webview ? (
              <span className="safari-cue">
                <span>{t('mobile.safariCue')}</span>
                <Icon name="arrow-up-right" size={14} />
              </span>
            ) : (
              <>
                {pinned && latestLinkRelease ? (
                  <a className="latest-pill" href={buildUrl({ r: null })}>{t('mobile.latestPill', { version: latestLinkRelease.version })}</a>
                ) : null}
                <ThemeToggle variant="icon" />
                <LanguageToggle variant="icon" />
                <button type="button" className="m-ctrl-btn m-ctrl-btn--icon" onClick={() => setSheet('share')} aria-label={t('mobile.shareAria')}>
                  <Icon name="share" size={16} />
                </button>
              </>
            )}
          </div>
        </header>

        <section className="m-hero">
          <AppIcon product={data.product} done={isDone} />
          <div className="m-hero-copy">
            <h1 className="m-app-name">{data.product.name}</h1>
            {data.product.description ? <p className="m-desc">{data.product.description}</p> : null}
            <div className="m-meta-row">
              {pinned ? <span className="tag-chip tag-chip--signal tag-chip--compact">{t('desktop.pinnedVersion')}</span> : null}
              <span className="m-meta">
                {metaParts.map((part, idx) => (
                  <span key={`${idx}-${part}`} className={idx === 0 && release.version ? 'm-meta-strong' : 'm-meta-item'}>{part}</span>
                ))}
              </span>
              {webview && pinned && latestLinkRelease ? (
                <a className="latest-pill" href={buildUrl({ r: null })}>{t('mobile.latestPill', { version: latestLinkRelease.version })}</a>
              ) : null}
            </div>
          </div>

          {needsReg && !webview ? <IOSStepper phase={phase} /> : null}

          <div className="m-action-area">
            {webview ? (
              <>
                <div className="callout callout--warn" role="status">{t('mobile.webviewHint')}</div>
                <button
                  type="button"
                  className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide')}
                  onClick={() => void handleCopy(shareUrl)}
                >
                  {copied ? <CheckDrawIcon size={16} /> : <Icon name="copy" size={16} />}
                  <span>{copied ? t('mobile.copiedInstallLink') : t('mobile.copyInstallLink')}</span>
                </button>
              </>
            ) : (
              <>
                {statusText ? (
                  <div className={joinClasses('callout', `callout--${statusTone}`)} role="status" aria-live="polite">
                    {statusText}
                  </div>
                ) : null}

                {isIOS && phase === 'unbound' && (!checkingReg || deviceName) ? (
                  <>
                    <input
                      className={joinClasses('gate-input', Boolean(deviceName && !validLabel) && 'gate-input--error')}
                      value={deviceName}
                      onChange={(e) => setDeviceName(e.target.value)}
                      required
                      placeholder={t('mobile.deviceNamePlaceholder')}
                      aria-label={t('mobile.deviceNameAria')}
                      aria-invalid={!!deviceName && !validLabel}
                      autoComplete="off"
                    />
                    {deviceName && !validLabel ? (
                      <div className="callout callout--danger callout--center" role="alert">{t('mobile.deviceNameInvalid')}</div>
                    ) : null}
                  </>
                ) : null}

                <button
                  type="button"
                  className={ctaClass}
                  onClick={onCta}
                  disabled={probingLAN || checkingReg || syncingExternal || (isIOS && phase === 'unbound' && !validLabel) || (!isAndroid && (phase === 'done' || (phase === 'ready' && !canInstall)))}
                >
                  {isDone ? <CheckDrawIcon size={16} /> : !probingLAN && !checkingReg && (isAndroid || phase === 'ready') ? <Icon name="download" size={16} /> : null}
                  <span>{ctaLabel}</span>
                </button>

                {isIOS && phase === 'unbound' && !checkingReg && canInstall ? (
                  <button type="button" className="sub-action" onClick={startDirectInstall}>
                    {t('mobile.alreadyRegisteredInstall')}
                  </button>
                ) : (
                  <div className="sub-action-row">
                    {usedLAN && isDone && !release.uploading ? (
                      <button type="button" className="sub-action" onClick={() => (isAndroid ? downloadAndroid('', 'switch_public') : installIOS('', 'switch_public'))}>
                        {t('mobile.switchPublicRedownload')}
                      </button>
                    ) : subLabel ? (
                      <button
                        type="button"
                        className="sub-action"
                        disabled={probingLAN || retryCooling}
                        onClick={isAndroid
                          ? () => { setStarted(false); void startDownload('retry') }
                          : () => (phase === 'done' ? void startDownload('retry') : startProfile(true))}
                      >
                        {subLabel}
                      </button>
                    ) : null}
                    {isIOS && skippedReg && (phase === 'ready' || phase === 'done') ? (
                      <button type="button" className="sub-action" onClick={backToEnroll}>
                        {t('mobile.cannotInstallEnroll')}
                      </button>
                    ) : null}
                    {((isIOS && (phase === 'profile' || phase === 'done')) || (isAndroid && started)) ? (
                      <button type="button" className="sub-action" onClick={openFeedback}>
                        {t('mobile.reportTrouble')}
                      </button>
                    ) : null}
                  </div>
                )}
              </>
            )}
          </div>
        </section>

        <section className="notes-wrap" aria-label={t('mobile.notesAria')}>
          <div className="notes-head-bar">
            <span className="notes-head-title">{t('desktop.releaseNotes')}</span>
            {release.created_at ? <time className="notes-head-time" dateTime={release.created_at}>{formatReleaseTime(release.created_at)}</time> : null}
          </div>
          <div className="notes-scroll">
            {lines.length > 0 ? (
              <ul className="notes-list">{lines.map((l, i) => <li key={`${i}-${l.slice(0, 12)}`}>{l}</li>)}</ul>
            ) : (
              <p className="notes-empty">{t('desktop.noReleaseNotes')}</p>
            )}
          </div>
          <div className="notes-fade" aria-hidden="true" />
        </section>

        <nav className="m-foot" aria-label={t('mobile.footAria')}>
          <button type="button" className="foot-pill" onClick={() => setSheet('history')}>
            <Icon name="clock" size={14} />
            <span>{t('mobile.footHistory', { count: variant.releases.length })}</span>
          </button>
          <button type="button" className="foot-pill" onClick={() => setSheet('platforms')}>
            <Icon name="layers" size={14} />
            <span>{t('mobile.footPlatforms', { count: data.variants.length })}</span>
          </button>
        </nav>
      </>
    )
  }

  return (
    <div className={joinClasses('m-page', isStatePage && 'state-page', tablet && 'm-page--tablet')}>
      {body}
      {sheets}
    </div>
  )
}
