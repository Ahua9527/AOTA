import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { AppIcon } from './AppIcon'
import { useQrCode } from '../hooks'
import { copyText, lanLink, postEvent, probeLAN, triggerDownload } from '../lib/api'
import { archLabel, isAppleSiliconArch, isIntelArch, pickVariant, variantMatchesArch, type ClientInfo } from '../lib/platform'
import { changelogLines, extLabel, formatReleaseTime, iosPlatformLabel, isProfileExpired, joinClasses, platformLabel, releaseLabel, releaseSize, requirementsLabel } from '../lib/format'
import type { Platform, ProductPayload, ReleaseItem, VariantItem } from '../types'

const DESKTOP_PLATFORMS: Platform[] = ['macos', 'windows', 'linux']
const groupKey = (r: ReleaseItem) => (r.version && r.build ? `${r.version}:${r.build}` : r.id)
// One download button and the build it currently points at.
const downloadKey = (v: VariantItem, r: ReleaseItem | null) => (r ? `${v.platform}-${v.id}:${r.id}` : '')

function selectedRelease(v: VariantItem, sel: ReleaseItem | null): ReleaseItem | null {
  return (sel && v.releases.find((r) => r.id === sel.id))
    || (sel?.version && v.releases.find((r) => r.version === sel.version && r.build === sel.build))
    || (sel?.version && v.releases.find((r) => r.version === sel.version))
    || v.latest_release || v.releases[0] || null
}

function downloadNameLabel(platform: Platform, variant: VariantItem): string {
  const arch = (variant.arch || '').toLowerCase()
  if (platform === 'macos') return isAppleSiliconArch(arch) ? 'Apple 芯片' : isIntelArch(arch) ? 'Intel' : archLabel(variant.arch) || '下载'
  if (platform === 'windows') return isAppleSiliconArch(arch) ? 'ARM64' : isIntelArch(arch) ? 'x64 安装程序' : archLabel(variant.arch) || '下载'
  return archLabel(variant.arch) || (platform === 'linux' ? 'x64' : '下载')
}

function useFlash(ms: number) {
  const [val, setVal] = useState('')
  useEffect(() => { if (!val) return; const t = window.setTimeout(() => setVal(''), ms); return () => window.clearTimeout(t) }, [val, ms])
  return [val, setVal] as const
}

function MobileCard({ title, badge, sizeText, danger, req, action, qr, qrAlt }: {
  title: string; badge?: string; sizeText: string; danger?: boolean; req: string; action: ReactNode; qr: string; qrAlt: string
}) {
  return (
    <div className="plat">
      <div className="plat-head">
        {badge ? <div className="plat-title-group"><h2 className="plat-title">{title}</h2><span className="your-os">{badge}</span></div> : <h2 className="plat-title">{title}</h2>}
        <span className={joinClasses('plat-size', danger && 'text-danger')}>{sizeText}</span>
      </div>
      <div className="mob-body">
        <div className="mob-col"><p className="mob-req">{req}</p>{action}</div>
        <div className="mob-qr">{qr ? <img src={qr} width={96} height={96} alt={qrAlt} /> : null}</div>
      </div>
    </div>
  )
}

export function DesktopPage({ data, client, releaseParam }: { data: ProductPayload; client: ClientInfo; releaseParam: string }) {
  const { variants } = data
  const pinnedRelease = useMemo(() => (releaseParam ? variants.flatMap((v) => v.releases).find((r) => r.id === releaseParam) || null : null), [variants, releaseParam])
  const versionGroups = useMemo(() => {
    const map = new Map<string, ReleaseItem>()
    for (const v of variants) for (const r of v.releases) {
      const k = groupKey(r), cur = map.get(k)
      if (!cur || Date.parse(r.created_at) > Date.parse(cur.created_at)) map.set(k, r)
    }
    return [...map.values()].sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))
  }, [variants])

  const [selectedID, setSelectedID] = useState('')
  const [downloaded, setDownloaded] = useFlash(4000)
  const [copiedKey, setCopiedKey] = useFlash(2400)
  const [officeOnly, setOfficeOnly] = useFlash(4000)
  const active = versionGroups.find((g) => g.id === selectedID) || pinnedRelease || versionGroups[0] || null
  const activeKey = active && groupKey(active)
  const lines = changelogLines(active?.changelog)
  const iosVariant = pickVariant(variants, 'ios', client.arch)
  const androidVariant = pickVariant(variants, 'android', client.arch)
  const iosRel = iosVariant ? selectedRelease(iosVariant, active) : null
  const androidRel = androidVariant ? selectedRelease(androidVariant, active) : null
  const pageBase = `${window.location.origin}/products/${data.product.slug || data.product.id}`
  // Keep a share link token so the QR codes and copied link open on other devices too.
  const shareToken = new URLSearchParams(window.location.search).get('s') || ''
  const installPageUrl = shareToken ? `${pageBase}?s=${encodeURIComponent(shareToken)}` : pageBase
  const makeLink = (rel: ReleaseItem | null, platform: Platform) => { const p = new URLSearchParams({ platform }); if (rel) p.set('r', rel.id); if (shareToken) p.set('s', shareToken); return `${pageBase}?${p.toString()}` }
  const iosUrl = iosVariant ? makeLink(iosRel, 'ios') : ''
  const iosQr = useQrCode(iosUrl, 96)
  const androidQr = useQrCode(androidVariant ? makeLink(androidRel, 'android') : '', 96)
  const track = (v: VariantItem, r: ReleaseItem | null, href: string) => { if (r) postEvent('click', v.id, r.id, { product_id: data.product.id, platform: v.platform, href, path: window.location.pathname }) }
  const [lanAttempt, setLANAttempt] = useState('')
  // In-flight office probes, each with the download key it was started for.
  const lanProbes = useRef(new Map<AbortController, string>())
  useEffect(() => {
    const probes = lanProbes.current
    return () => {
      for (const c of probes.keys()) c.abort()
      probes.clear()
    }
  }, [activeKey])
  // A refresh can move a button to another build within the same version group; drop the
  // probe for the old build before it downloads it. Runs during commit, and App commits each
  // refresh synchronously (flushSync), so no probe can finish between new data and this check.
  const liveKeys = variants.filter((v) => DESKTOP_PLATFORMS.includes(v.platform) || v === androidVariant)
    .map((v) => downloadKey(v, selectedRelease(v, active))).join(' ')
  useLayoutEffect(() => {
    const live = new Set(liveKeys.split(' '))
    for (const [c, key] of lanProbes.current) if (!live.has(key)) c.abort()
  }, [liveKeys])
  const download = async (v: VariantItem, r: ReleaseItem | null, key: string) => {
    const href = r?.actions.download
    if (!href || !key) return
    // A build still uploading to S3 downloads only through the office cache.
    let ticket = ''
    if (r.lan_cache && (r.uploading || lanAttempt !== r.id)) {
      const controller = new AbortController()
      lanProbes.current.set(controller, key)
      try {
        ticket = await probeLAN(href, controller.signal)
      } finally {
        lanProbes.current.delete(controller)
      }
      if (controller.signal.aborted) return
    }
    if (r.uploading && !ticket) { setOfficeOnly(key); return }
    track(v, r, href)
    setLANAttempt(ticket && !r.uploading ? r.id : '')
    setDownloaded(key)
    triggerDownload(lanLink(href, ticket))
  }
  const iosCopyKey = iosRel ? `ios:${iosRel.id}` : ''
  const androidKey = androidVariant ? downloadKey(androidVariant, androidRel) : ''
  const androidDone = Boolean(androidKey) && downloaded === androidKey
  const androidOfficeOnly = Boolean(androidRel?.uploading && androidKey && officeOnly === androidKey)

  return (
    <div className="d-page">
      <header className="d-top">
        <a className="d-wordmark" href={installPageUrl}>Fenfa</a>
        <nav className="d-nav" aria-label="快捷导航">
          <button type="button" className="d-top-link" onClick={async () => { if (await copyText(installPageUrl)) setCopiedKey('page') }}>{copiedKey === 'page' ? '已复制链接' : '复制链接'}</button>
          <a className="d-top-link" href="/admin">后台</a>
        </nav>
      </header>
      <main className="d-wrap">
        <section className="d-hero">
          <AppIcon product={data.product} className="app-icon app-icon--desktop" />
          <h1 className="d-app-name">{data.product.name}</h1>
          <p className="d-meta">{[active?.version, active?.build ? `Build ${active.build}` : '', formatReleaseTime(active?.created_at)].filter(Boolean).join(' · ')}</p>
        </section>
        <section className="platforms" aria-label="全部平台安装包">
          <div className="grid-3">
            {DESKTOP_PLATFORMS.map((platform) => {
              const pvs = variants.filter((v) => v.platform === platform)
              if (!pvs.length) return null
              const rec = client.platform === platform ? pvs.find((v) => variantMatchesArch(v, client.arch)) || pvs[0] : null
              const firstRel = selectedRelease(pvs[0], active)
              return (
                <div className="plat" key={platform}>
                  <div className="plat-head"><h2 className="plat-title">{platformLabel(platform)}</h2>{client.platform === platform ? <span className="your-os">你的系统</span> : null}</div>
                  <p className="plat-req">{requirementsLabel(platform, pvs[0].min_os, firstRel?.min_os, undefined, pvs[0].arch)}</p>
                  <div className="dl-list">
                    {pvs.map((v) => {
                      const rel = selectedRelease(v, active)
                      const key = downloadKey(v, rel)
                      const done = Boolean(key) && downloaded === key
                      const showOfficeOnly = Boolean(rel?.uploading && key && officeOnly === key)
                      return (
                        <button key={v.id} type="button" onClick={() => download(v, rel, key)} className={joinClasses('dl-btn', done && 'dl-btn--done', !done && rec?.id === v.id && 'dl-btn--rec')}>
                          <span className="dl-left"><span aria-hidden="true">{done ? '✓' : '↓'}</span><span>{downloadNameLabel(platform, v)} <span className="dl-ext">{[extLabel(v, rel), releaseLabel(rel)].filter(Boolean).join(' · ')}</span>{rel?.notarized ? <span className="dl-ext"> · 已公证</span> : null}</span></span>
                          <span className="dl-size">{done ? (lanAttempt === rel?.id ? '改用公网' : '已开始下载') : showOfficeOnly ? '上传中，仅办公室网络可下载' : releaseSize(rel)}</span>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )
            })}
          </div>
          <div className="grid-2">
            {iosVariant ? (
              <MobileCard
                title={iosPlatformLabel(iosRel?.device_family)} badge={client.ipad && iosRel ? '推荐' : undefined} danger={isProfileExpired(iosRel?.provisioning_profile)}
                sizeText={isProfileExpired(iosRel?.provisioning_profile) ? '签名已过期' : releaseSize(iosRel)}
                req={[requirementsLabel('ios', iosVariant.min_os, iosRel?.min_os, iosRel?.provisioning_profile, undefined, iosRel?.device_family), releaseLabel(iosRel)].filter(Boolean).join(' · ')} qr={iosQr} qrAlt="iOS 扫码安装二维码"
                action={client.ipad && iosRel ? <a className="mob-pill mob-pill--rec" href={iosUrl} onClick={() => track(iosVariant, iosRel, iosUrl)}>安装</a> : (
                  <button type="button" className={joinClasses('mob-pill', Boolean(iosCopyKey) && copiedKey === iosCopyKey && 'mob-pill--done')} disabled={!iosRel || isProfileExpired(iosRel.provisioning_profile)} onClick={async () => { if (iosUrl && iosCopyKey && (await copyText(iosUrl))) { setCopiedKey(iosCopyKey); track(iosVariant, iosRel, iosUrl) } }}>
                    <span>{Boolean(iosCopyKey) && copiedKey === iosCopyKey ? '已复制链接' : '复制链接'}</span>
                  </button>
                )}
              />
            ) : null}
            {androidVariant ? (
              <MobileCard
                title="Android" sizeText={releaseSize(androidRel)} qr={androidQr} qrAlt="Android 扫码安装二维码"
                req={[requirementsLabel('android', androidVariant.min_os, androidRel?.min_os, undefined, androidVariant.arch), releaseLabel(androidRel)].filter(Boolean).join(' · ')}
                action={<button type="button" className={joinClasses('mob-pill', androidDone && 'mob-pill--done')} onClick={() => download(androidVariant, androidRel, androidKey)}><span aria-hidden="true">{androidDone ? '✓' : '↓'}</span><span>{androidDone ? (lanAttempt === androidRel?.id ? '改用公网' : '已开始下载') : androidOfficeOnly ? '上传中，仅办公室可下载' : '下载 .apk'}</span></button>}
              />
            ) : null}
          </div>
        </section>
        <section className="bottom-grid" aria-label="更新内容与历史版本">
          <div>
            <h2 className="sec-h">更新内容</h2>
            {lines.length > 0 ? <ul className="notes">{lines.map((l, i) => <li key={`${i}-${l.slice(0, 12)}`}>{l}</li>)}</ul> : <p className="notes-empty">暂无更新内容</p>}
          </div>
          <div>
            <h2 className="sec-h">历史版本</h2>
            <div className="ver-list">
              {versionGroups.map((g) => {
                const k = groupKey(g)
                return (
                  <button key={k} type="button" className={joinClasses('ver-row', k === activeKey && 'ver-row--on')} onClick={() => setSelectedID(g.id)}>
                    <span>{g.version || '未填写版本号'}{g.build ? ` · Build ${g.build}` : ''}</span>
                    <span className="release-history-meta">{isProfileExpired(g.provisioning_profile) ? <span className="text-danger">已过期</span> : null}<time dateTime={g.created_at}>{formatReleaseTime(g.created_at)}</time></span>
                  </button>
                )
              })}
            </div>
          </div>
        </section>
      </main>
    </div>
  )
}

export const mobilePlatformFromQuery = (v: string | null): Platform | null =>
  v === 'ios' || v === 'android' || v === 'macos' || v === 'windows' || v === 'linux' ? v : null
