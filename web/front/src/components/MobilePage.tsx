import { useEffect, useRef, useState, type ReactNode } from 'react'
import { AppIcon } from './AppIcon'
import { BrandMark, CheckDrawIcon, Icon, PlatformIcon } from './Icon'
import { Sheet } from './Sheet'
import { markProfileStarted, profileStartedRecently, useQrCode, useUdidStatus } from '../hooks'
import { copyText, lanLink, postEvent, probeLAN, triggerDownload } from '../lib/api'
import { archLabel, type ClientInfo } from '../lib/platform'
import {
  changelogLines, cleanMinOS, extLabel, firstLine, formatDate, formatReleaseTime,
  isProfileExpired, joinClasses, platformLabel, releaseLabel, releaseMeta, releaseSize,
} from '../lib/format'
import type { ProductPayload, ReleaseItem, SheetKind, VariantItem } from '../types'

type Phase = 'unbound' | 'profile' | 'waiting' | 'ready' | 'done'

function buildUrl(overrides: Record<string, string | null> = {}, full = false): string {
  const url = new URL(window.location.href)
  url.searchParams.delete('udid_bound'); url.searchParams.delete('variant')
  for (const [k, v] of Object.entries(overrides)) { if (!v) url.searchParams.delete(k); else url.searchParams.set(k, v) }
  return full ? url.toString() : `${url.pathname}${url.search}`
}
const navigate = (o: Record<string, string | null>) => { window.location.href = buildUrl(o) }
const initialPhase = (variant: VariantItem, release: ReleaseItem): Phase =>
  variant.platform !== 'ios' || release.provisioning_profile?.provisions_all_devices ? 'ready'
    : profileStartedRecently() ? 'profile' : 'unbound'

/** Dinggao-inspired 3-step optical progress stepper for iOS Ad-Hoc UDID registration. */
function IOSStepper({ phase }: { phase: Phase }) {
  const stepIndex = phase === 'unbound' ? 0 : phase === 'profile' || phase === 'waiting' ? 1 : phase === 'ready' ? 2 : 3
  const steps = ['登记设备', '描述文件', '安装应用']
  const pct = stepIndex === 0 ? 0 : stepIndex === 1 ? 50 : 100

  return (
    <div className="stepper" aria-label="iOS 安装步骤">
      <div className="stepper-track" aria-hidden="true">
        <div className="stepper-fill" style={{ width: `${pct}%` }} />
      </div>
      {steps.map((label, i) => {
        const completed = i < stepIndex
        const current = i === stepIndex
        return (
          <div className={joinClasses('stepper-node', completed && 'stepper-node--done', current && 'stepper-node--now')} key={label}>
            <span className="stepper-circle">
              {completed ? <CheckDrawIcon size={12} /> : <span>{i + 1}</span>}
              {current ? <span className="stepper-pulse" aria-hidden="true" /> : null}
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
  meta: string
  children: ReactNode
  footer?: ReactNode
}) {
  return (
    <>
      <header className="m-top">
        <span className="brand-lockup">
          <BrandMark size={20} />
          <span className="wordmark">AOTA</span>
        </span>
        {topRight || <span />}
      </header>
      <main className="state-stage">
        <div className="state-card">
          <AppIcon product={data.product} className="app-icon app-icon--state" faded={faded} />
          <h1 className="m-app-name">{data.product.name}</h1>
          <p className="m-meta">{meta}</p>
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
  const [sheet, setSheet] = useState<SheetKind>('')
  const [copied, setCopied] = useState(false)
  const [phase, setPhase] = useState<Phase>(() => initialPhase(variant, release))
  const [started, setStarted] = useState(false)
  // The build a manual check runs for, so a check left over from the previous build cannot end the new one's.
  const [progressFor, setProgressFor] = useState('')
  const [preparedLAN, setPreparedLAN] = useState<string | null>(null)
  const [probingLAN, setProbingLAN] = useState(false)
  const [usedLAN, setUsedLAN] = useState(false)
  // A build still uploading to S3 can only be installed through the office cache.
  const [officeOnly, setOfficeOnly] = useState(false)
  const [deviceName, setDeviceName] = useState('')
  const lanProbe = useRef<AbortController | null>(null)
  // A re-check that brings a different build starts its install state afresh, while an open
  // sheet and a typed device name stay. The same build going from uploading to public keeps it all.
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
  }
  const progress = progressFor === build

  const isIOS = variant.platform === 'ios'
  const isAndroid = variant.platform === 'android'
  const tablet = isIOS && client.ipad
  const expired = isIOS && isProfileExpired(release.provisioning_profile)
  const webview = isIOS && Boolean(client.inAppBrowser)
  const needsReg = isIOS && !release.provisioning_profile?.provisions_all_devices
  const udid = useUdidStatus(needsReg ? variant.id : '', release.id)
  const checkingReg = needsReg && phase === 'unbound' && udid.checking
  useEffect(() => () => lanProbe.current?.abort(), [build])

  useEffect(() => {
    if (!needsReg || expired || webview || phase === 'done' || udid.checking) return
    if (udid.eligibility === 'unavailable') setPhase('waiting')
    else if (udid.bound) setPhase('ready')
    else if (phase !== 'profile') setPhase('unbound')
  }, [needsReg, expired, webview, udid.bound, udid.eligibility, udid.checking, phase])

  useEffect(() => {
    if (!needsReg || expired || webview || (phase !== 'profile' && phase !== 'waiting')) return
    const t = window.setInterval(() => void udid.refresh(), 3000)
    return () => window.clearInterval(t)
  }, [needsReg, expired, webview, phase, udid.refresh])

  useEffect(() => {
    if (!copied) return
    const t = window.setTimeout(() => setCopied(false), 1800)
    return () => window.clearTimeout(t)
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
  const track = (type: string, href: string) =>
    postEvent(type, variant.id, release.id, { product_id: data.product.id, platform: variant.platform, href, path: window.location.pathname })
  const handleCopy = async (v: string) => { if (await copyText(v)) setCopied(true) }
  const refreshWithProgress = (delay = 600) => {
    const forBuild = build
    setProgressFor(forBuild)
    void udid.refresh().finally(() => window.setTimeout(() => setProgressFor((p) => (p === forBuild ? '' : p)), delay))
  }

  function startProfile() {
    markProfileStarted(); setPhase('profile')
    const p = new URLSearchParams({ variant: variant.id })
    if (release.id) p.set('release', release.id)
    if (deviceName.trim()) p.set('name', deviceName.trim())
    const href = `/udid/profile.mobileconfig?${p.toString()}`
    track('bind', href); window.location.href = href
  }

  function downloadAndroid(ticket = '') {
    const href = release.actions.download || ''
    if (href) { track('download', href); setStarted(true); setUsedLAN(Boolean(ticket)); triggerDownload(lanLink(href, ticket)) }
  }

  function installIOS(ticket = '') {
    const href = release.actions.ios_install || ''
    const manifest = release.actions.ios_manifest
    track('install', href)
    setPhase('done')
    setUsedLAN(Boolean(ticket && manifest))
    window.location.href = ticket && manifest
      ? `itms-services://?action=download-manifest&url=${encodeURIComponent(lanLink(manifest, ticket))}`
      : href
  }

  // Kept in a fixed sibling slot of the single root container below, so
  // switching between the normal page and a state page never remounts an open
  // sheet or drops keyboard focus.
  const sheets = sheet === 'history' ? (
    <Sheet title="历史版本" onClose={() => setSheet('')}>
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
                  {item.version}{item.build ? ` · Build ${item.build}` : ''}
                  {cur ? <span className="sheet-pill sheet-pill--current">当前</span> : null}
                </span>
                <span className={joinClasses('sheet-row-sub', exp && 'text-danger')}>
                  {exp ? '签名已过期' : firstLine(item.changelog) || releaseMeta(item)}
                </span>
              </span>
              <time className="sheet-time" dateTime={item.created_at}>{formatReleaseTime(item.created_at)}</time>
            </button>
          )
        })}
      </div>
    </Sheet>
  ) : sheet === 'platforms' ? (
    <Sheet title="切换平台" onClose={() => setSheet('')}>
      <div className="sheet-list">
        {data.variants.map((other) => {
          const rel = other.releases.find((i) => i.id === release.id) || other.latest_release || other.releases[0] || null
          const cur = other.id === variant.id
          return (
            <button
              key={other.id}
              type="button"
              className={joinClasses('sheet-row', cur && 'sheet-row--current')}
              onClick={() => { setSheet(''); if (!cur) navigate({ platform: other.platform, r: rel?.id || null }) }}
            >
              <span className="sheet-plat-wrap">
                <span className="sheet-plat-icon"><PlatformIcon platform={other.platform} size={17} /></span>
                <span className="sheet-row-main">
                  <span className="sheet-row-title">{platformLabel(other.platform)}</span>
                  <span className="sheet-row-sub">{[releaseLabel(rel), archLabel(other.arch), extLabel(other, rel), releaseSize(rel)].filter(Boolean).join(' · ')}</span>
                </span>
              </span>
              {cur ? <span className="sheet-pill sheet-pill--current">当前</span> : <Icon name="chevron" size={16} className="sheet-arrow" />}
            </button>
          )
        })}
      </div>
    </Sheet>
  ) : sheet === 'share' ? (
    <Sheet title="分享安装页" onClose={() => setSheet('')}>
      <div className="qr-wrap">{qr ? <img src={qr} width={176} height={176} alt="安装页二维码" /> : null}</div>
      <p className="sheet-share-hint">扫码或复制链接，直接分享给团队成员安装。</p>
      <button type="button" className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide cta-sheen')} onClick={() => void handleCopy(shareUrl)}>
        {copied ? <CheckDrawIcon size={17} /> : <Icon name="copy" size={16} />}
        <span>{copied ? '已复制链接' : '复制安装链接'}</span>
      </button>
    </Sheet>
  ) : null

  let isStatePage = false
  let body: ReactNode

  if (webview) {
    isStatePage = true
    body = (
      <StateBody
        data={data}
        meta={releaseMeta(release)}
        topRight={
          <span className="safari-cue">
            <span>点右上角「···」在 Safari 打开</span>
            <Icon name="arrow-up-right" size={15} />
          </span>
        }
      >
        <p className="state-hint">内置浏览器无法安装 iOS 应用，请在 Safari 中打开继续。</p>
        <button type="button" className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide cta-sheen')} onClick={() => void handleCopy(shareUrl)}>
          {copied ? <CheckDrawIcon size={17} /> : <Icon name="copy" size={16} />}
          <span>{copied ? '已复制安装链接' : '复制安装链接'}</span>
        </button>
      </StateBody>
    )
  } else if (isIOS && !client.ipad && release.device_family === 'ipad') {
    isStatePage = true
    body = (
      <StateBody data={data} meta={releaseMeta(release)}>
        <div className="status-pill status-pill--warn" role="status">
          <span className="dot" aria-hidden="true" />
          <span>此应用仅支持 iPad</span>
        </div>
        <button type="button" className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide cta-sheen')} onClick={() => void handleCopy(shareUrl)}>
          {copied ? <CheckDrawIcon size={17} /> : <Icon name="copy" size={16} />}
          <span>{copied ? '已复制链接' : '复制链接，在 iPad 上打开'}</span>
        </button>
      </StateBody>
    )
  } else if (expired) {
    isStatePage = true
    const fb = variant.releases.find((i) => !isProfileExpired(i.provisioning_profile)) || variant.releases[0] || null
    const href = fb && fb.id !== latest?.id ? buildUrl({ r: fb.id }) : buildUrl({ r: null })
    body = (
      <StateBody
        data={data}
        faded
        meta={releaseMeta(release)}
        footer={
          <button type="button" className="foot-link" onClick={() => void handleCopy(release.id)}>
            {copied ? `已复制构建号 ${release.id}` : '复制构建号反馈给开发者'}
          </button>
        }
      >
        <div className="status-pill status-pill--danger" role="alert">
          <span className="dot" aria-hidden="true" />
          <span>描述文件已于 {formatDate(release.provisioning_profile?.expiration_date)} 过期</span>
        </div>
        <a className="cta cta--primary cta--wide cta-sheen" href={href}>
          <span>{fb?.version ? `前往可用版本 ${fb.version}` : '查看最新版本'}</span>
        </a>
      </StateBody>
    )
  } else if (isIOS && phase === 'waiting') {
    isStatePage = true
    body = (
      <StateBody
        data={data}
        meta={udid.bound ? '设备已登记 · 等待专属签名包就绪' : '当前版本暂无法直接安装'}
        footer={<a className="foot-link" href={buildUrl({ r: pinned ? release.id : null, platform: 'ios' })}>返回主安装页</a>}
      >
        {needsReg ? <IOSStepper phase="waiting" /> : null}
        <div className="status-pill status-pill--warn" role="status" aria-live="polite">
          <span className="dot-beacon"><span className="dot" /><span className="beacon-ring" /></span>
          <span>正在等待重签完成，页面会自动刷新</span>
        </div>
        <button type="button" className="cta cta--primary cta--wide cta-sheen" onClick={() => refreshWithProgress(500)} disabled={progress || udid.checking}>
          <Icon name="refresh" size={16} />
          <span>{progress || udid.checking ? '正在检查…' : '立即重新检查'}</span>
        </button>
      </StateBody>
    )
  } else {
    const isDone = (!isAndroid && phase === 'done') || (isAndroid && started)
    const statusText = officeOnly && release.uploading
      ? '新版本同步公网中，当前仅办公室网络可安装'
      : isAndroid
        ? (started ? '下载完成后点击通知栏安装包即可安装' : '')
        : phase === 'profile'
          ? '前往「设置」→ 已下载描述文件 → 安装'
          : phase === 'done'
            ? '已下发至系统，返回主屏幕查看安装进度'
            : ''
    const statusTone = officeOnly && release.uploading ? 'warn' : isAndroid || phase === 'done' ? 'ready' : phase === 'profile' ? 'signal' : 'muted'
    const ctaLabel = probingLAN
      ? '正在选择最快线路…'
      : isAndroid
        ? (started ? '已开始下载' : '下载安装包')
        : phase === 'unbound'
          ? (checkingReg ? '正在识别设备…' : '登记此设备')
          : phase === 'profile'
            ? (progress ? '正在检查状态…' : '我已安装描述文件')
            : phase === 'done'
              ? '已发起安装'
              : canInstall
                ? (preparedLAN === null ? '安装应用' : '继续安装')
                : '暂不可安装'
    const ctaClass = joinClasses(
      'cta',
      isDone && 'cta--done',
      !isAndroid && (phase === 'profile' || (phase === 'ready' && !canInstall)) && 'cta--secondary',
      ((!isAndroid && (phase === 'unbound' || (phase === 'ready' && canInstall))) || (isAndroid && !started)) && 'cta--primary cta-sheen',
      probingLAN && 'cta--probing',
    )
    const subLabel = isAndroid && started ? '重新下载' : phase === 'profile' ? '重新下载描述文件' : phase === 'done' ? '重新发起安装' : ''

    async function startDownload() {
      const start = isAndroid ? downloadAndroid : installIOS
      if (preparedLAN !== null) {
        setPreparedLAN(null)
        start(preparedLAN)
        return
      }
      if (!release.lan_cache || !release.actions.download || (isAndroid && started && !release.uploading)) {
        start()
        return
      }
      const controller = new AbortController()
      lanProbe.current = controller
      setProbingLAN(true)
      const ticket = await probeLAN(release.actions.download, controller.signal)
      if (controller.signal.aborted) return
      lanProbe.current = null
      setProbingLAN(false)
      setOfficeOnly(Boolean(release.uploading && !ticket))
      if (release.uploading && !ticket) return
      // Some browsers require a fresh tap to open the iOS system installer.
      if (!isAndroid && navigator.userActivation?.isActive !== true) setPreparedLAN(ticket)
      else start(ticket)
    }

    function onCta() {
      if (isAndroid) { void startDownload(); return }
      if (phase === 'unbound') startProfile()
      else if (phase === 'profile' || phase === 'waiting') refreshWithProgress()
      else if (phase === 'ready' && canInstall) void startDownload()
    }

    body = (
      <>
        <header className="m-top">
          <span className="brand-lockup">
            <BrandMark size={20} />
            <span className="wordmark">AOTA</span>
          </span>
          <div className="m-top-right">
            {pinned && latestLinkRelease ? (
              <a className="latest-pill" href={buildUrl({ r: null })}>最新 v{latestLinkRelease.version} →</a>
            ) : null}
            <button type="button" className="icon-btn" onClick={() => setSheet('share')} aria-label="分享与二维码">
              <Icon name="share" size={18} />
            </button>
          </div>
        </header>

        <section className="m-hero">
          <AppIcon product={data.product} done={isDone} />
          <h1 className="m-app-name">{data.product.name}</h1>
          {data.product.description ? <p className="m-desc">{data.product.description}</p> : null}
          <div className="m-meta-row">
            {pinned ? <span className="mini-badge mini-badge--signal">固定版本</span> : null}
            <span className="m-meta">{metaParts.join(' · ')}</span>
          </div>

          {needsReg ? <IOSStepper phase={phase} /> : null}

          {statusText ? (
            <div className={joinClasses('status-pill', `status-pill--${statusTone}`)} role="status" aria-live="polite">
              <span className="dot-beacon">
                <span className="dot" />
                {phase === 'profile' || isDone ? <span className="beacon-ring" /> : null}
              </span>
              <span>{statusText}</span>
            </div>
          ) : null}

          <div className="m-action-area">
            {/* A typed name stays on screen while a newer build is being checked. */}
            {isIOS && phase === 'unbound' && (!checkingReg || deviceName) ? (
              <input
                className="gate-input gate-input--compact"
                value={deviceName}
                onChange={(e) => setDeviceName(e.target.value)}
                maxLength={64}
                placeholder="设备备注名（选填，如：张三的 iPhone）"
                aria-label="设备名称（选填）"
                autoComplete="off"
              />
            ) : null}

            <button
              type="button"
              className={ctaClass}
              onClick={onCta}
              disabled={probingLAN || checkingReg || (!isAndroid && (phase === 'done' || (phase === 'ready' && !canInstall)))}
            >
              {isDone ? <CheckDrawIcon size={18} /> : !probingLAN && !checkingReg && (isAndroid || phase === 'ready') ? <Icon name="download" size={17} /> : null}
              <span>{ctaLabel}</span>
            </button>

            {usedLAN && isDone && !release.uploading ? (
              <button type="button" className="sub-action" onClick={() => (isAndroid ? downloadAndroid() : installIOS())}>
                改用公网重新下载
              </button>
            ) : subLabel ? (
              <button
                type="button"
                className="sub-action"
                onClick={isAndroid ? () => setStarted(false) : () => (phase === 'done' ? setPhase('ready') : startProfile())}
              >
                {subLabel}
              </button>
            ) : null}
          </div>
        </section>

        <section className="notes-wrap" aria-label="更新内容">
          <div className="notes-head-bar">
            <span className="notes-head-title">更新内容</span>
            {release.created_at ? <time className="notes-head-time" dateTime={release.created_at}>{formatReleaseTime(release.created_at)}</time> : null}
          </div>
          <div className="notes-scroll">
            {lines.length > 0 ? (
              <ul className="notes-list">{lines.map((l, i) => <li key={`${i}-${l.slice(0, 12)}`}>{l}</li>)}</ul>
            ) : (
              <p className="notes-empty">此版本暂无更新说明。</p>
            )}
          </div>
          <div className="notes-fade" aria-hidden="true" />
        </section>

        <nav className="m-foot" aria-label="历史版本与其他平台">
          <button type="button" className="foot-pill" onClick={() => setSheet('history')}>
            <Icon name="clock" size={14} />
            <span>历史版本 ({variant.releases.length})</span>
          </button>
          <button type="button" className="foot-pill" onClick={() => setSheet('platforms')}>
            <Icon name="layers" size={14} />
            <span>切换平台 ({data.variants.length})</span>
          </button>
        </nav>
      </>
    )
  }

  return (
    <div className={joinClasses('m-page', isStatePage && 'state-page', tablet && 'm-page--tablet')}>
      <div className="ambient-glow" aria-hidden="true" />
      {body}
      {!webview ? sheets : null}
    </div>
  )
}
