import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent, type FormEvent } from 'react'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon, PlatformIcon } from '../components/Icon'
import { CopyButton, EmptyState, QrCodeImage, SegmentedControl, SpecularCard, StatusPill, Switch } from '../components/Primitives'
import {
  copyText, createShareLink, createVariant, deleteProduct, deleteProductWebhook, deleteRelease, deleteShareLink,
  deleteVariant, getProduct, getProductWebhook, getVariantSigning, listShareLinks, parseApp, resignRelease,
  saveProductWebhook, testProductWebhook, updateProduct, updateRelease, updateVariant, uploadRelease, type UploadResponse,
} from '../lib/api'
import {
  firstLine, formatBytes, formatDateTime, formatShortDate, isProfileExpired, joinClasses,
  parsedMinOSLabel, platformLabel, releaseLabel,
} from '../lib/format'
import { navigate } from '../lib/router'
import { canSignPlatform, SigningModal } from './Signing'
import type {
  AccessMode, AdminRelease, AdminVariant, Platform, ProductDetail, ProductWebhook, ShareLink, VariantSigning, WebhookKind,
} from '../types'

type WorkbenchTab = 'releases' | 'distribution' | 'settings'

const PLATFORMS: Platform[] = ['ios', 'android', 'macos', 'windows', 'linux']
const PLATFORM_DEFAULTS: Record<Platform, { arch: string; installer: string; minOS: string; accept: string }> = {
  ios: { arch: 'arm64', installer: 'ipa', minOS: '17.0', accept: '.ipa' },
  android: { arch: 'arm64', installer: 'apk', minOS: '12', accept: '.apk' },
  macos: { arch: 'arm64', installer: 'dmg', minOS: '14.0', accept: '.dmg,.pkg,.zip' },
  windows: { arch: 'x64', installer: 'msi', minOS: '11', accept: '.exe,.msi,.zip' },
  linux: { arch: 'x64', installer: 'deb', minOS: '', accept: '.deb,.rpm,.AppImage,.tar.gz,.zip' },
}
const ACCESS_LABELS: Record<AccessMode, string> = { public: '公开', password: '密码保护', link: '仅分享链接' }
const ACCESS_HINTS: Record<AccessMode, string> = {
  public: '拿到安装链接的人都能直接打开安装页并下载。',
  password: '打开安装页需先输入密码，同一浏览器 30 天内免输；也可以通过分享链接免密打开。',
  link: '只有携带有效分享链接的访客可以打开安装页，链接到期或吊销后即失效。',
}
const SHARE_DAYS = [1, 7, 30]
const WEBHOOK_KINDS: [WebhookKind, string][] = [['dingtalk', '钉钉机器人'], ['json', '通用 JSON']]
const WEBHOOK_HINTS: Record<WebhookKind, string> = {
  dingtalk: '在钉钉群设置 → 机器人 → 添加自定义机器人，复制 Webhook 地址。安全设置推荐「加签」（SEC 开头）；若用关键词请设为「新版本」。',
  json: 'AOTA 会将发布信息以 JSON POST 到目标地址；配置密钥后，请求头 X-AOTA-Signature 携带 sha256=HMAC-SHA256。',
}

const variantLabel = (v: AdminVariant) =>
  [v.arch, v.installer_type ? `.${v.installer_type}` : '', v.min_os ? `${platformLabel(v.platform)} ${v.min_os}+` : ''].filter(Boolean).join(' · ')
const variantOptLabel = (v: AdminVariant) =>
  `${v.arch ? `${v.arch} · ` : ''}${v.installer_type ? `.${v.installer_type}` : platformLabel(v.platform)}`

export function WorkbenchPage({ productID, isAdmin, onChanged }: { productID: string; isAdmin: boolean; onChanged: () => void }) {
  const { notify, confirm } = useFeedback()
  const [detail, setDetail] = useState<ProductDetail | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [tab, setTab] = useState<WorkbenchTab>('releases')
  const [activePlatform, setActivePlatform] = useState<Platform>('ios')
  const [activeVariantID, setActiveVariantID] = useState('')
  const [publishing, setPublishing] = useState(false)
  const [expandedRelease, setExpandedRelease] = useState('')
  const [qrOpen, setQrOpen] = useState(false)
  const [modal, setModal] = useState<
    | null
    | { kind: 'variant'; variant: AdminVariant | null }
    | { kind: 'signing'; variant: AdminVariant }
    | { kind: 'editRelease'; release: AdminRelease }
    | { kind: 'resign'; release: AdminRelease; variant: AdminVariant }
  >(null)

  const load = useCallback(async () => {
    setLoading(true); setError('')
    try { setDetail(await getProduct(productID)) }
    catch (e) { setError(e instanceof Error ? e.message : '加载失败') }
    finally { setLoading(false) }
  }, [productID])

  useEffect(() => {
    setTab('releases')
    setPublishing(false)
    setExpandedRelease('')
    void load()
  }, [load])

  const groups = useMemo(() => {
    const m = new Map<Platform, AdminVariant[]>()
    for (const v of detail?.variants || []) m.set(v.platform, [...(m.get(v.platform) || []), v])
    return [...m.entries()]
  }, [detail])

  useEffect(() => {
    if (groups.length && !groups.some(([p]) => p === activePlatform)) setActivePlatform(groups[0][0])
  }, [groups, activePlatform])

  const activeVariants = useMemo(() => groups.find(([p]) => p === activePlatform)?.[1] || [], [groups, activePlatform])
  useEffect(() => {
    if (!activeVariants.length) setActiveVariantID('')
    else if (!activeVariants.some((v) => v.id === activeVariantID)) setActiveVariantID(activeVariants[0].id)
  }, [activeVariants, activeVariantID])

  const activeVariant = activeVariants.find((v) => v.id === activeVariantID) || activeVariants[0] || null
  const canSign = isAdmin && Boolean(activeVariant && canSignPlatform(activeVariant.platform))
  const [signingMap, setSigningMap] = useState<Record<string, VariantSigning>>({})

  useEffect(() => {
    if (!canSign || !activeVariant) return
    const id = activeVariant.id
    getVariantSigning(id)
      .then((r) => setSigningMap((cur) => ({ ...cur, [id]: r })))
      .catch(() => undefined)
  }, [canSign, activeVariant])

  const releaseRows = useMemo(
    () =>
      activeVariants
        .flatMap((variant) => variant.releases.map((release) => ({ release, variant })))
        .sort((a, b) => Date.parse(b.release.created_at) - Date.parse(a.release.created_at)),
    [activeVariants],
  )

  const product = detail?.product
  const installUrl = product ? `${window.location.origin}/products/${product.slug}` : ''

  async function runAction(fn: () => Promise<void>, okMsg: string, failMsg = '操作失败', reloadAfter = true) {
    try {
      await fn()
      if (reloadAfter) { await load(); onChanged() }
      notify(okMsg, 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : failMsg, 'danger')
    }
  }

  async function confirmRemove(title: string, message: string, confirmText: string, fn: () => Promise<void>, okMsg: string, after?: () => void) {
    if (await confirm({ title, message, confirmText, danger: true })) {
      await runAction(async () => { await fn(); after?.() }, okMsg, '删除失败', !after)
    }
  }

  if (loading && !detail) {
    return (
      <div className="page-stack">
        <div className="skeleton-hero" />
        <div className="skeleton-list" />
      </div>
    )
  }
  if (error && !detail) {
    return (
      <EmptyState
        icon="alert"
        title="无法加载产品"
        description={error}
        action={<button type="button" className="btn btn--soft" onClick={() => navigate('/products')}>返回产品库</button>}
      />
    )
  }
  if (!detail || !product) return null

  const activeSigning = activeVariant ? signingMap[activeVariant.id] : undefined

  return (
    <div className="page-stack">
      <SpecularCard className="wb-hero">
        <div className="wb-hero-main">
          <div className="wb-identity">
            <span className="prod-icon prod-icon--xl">
              {product.icon_url ? <img src={product.icon_url} alt={product.name} /> : <span>{product.name.slice(0, 1).toUpperCase()}</span>}
            </span>
            <div className="wb-identity-copy">
              <div className="wb-title-row">
                <h1 className="page-title">{product.name}</h1>
                <StatusPill tone={product.published ? 'ready' : 'muted'} label={product.published ? '已公开' : '未公开'} beacon={product.published} />
                {product.access_mode && product.access_mode !== 'public' ? (
                  <StatusPill tone="signal" label={ACCESS_LABELS[product.access_mode]} />
                ) : null}
              </div>
              {product.description ? <p className="wb-desc">{product.description}</p> : null}
              <div className="wb-meta-line">
                <code>/products/{product.slug}</code>
                {detail.usage ? (
                  <>
                    <span className="meta-dot" aria-hidden="true" />
                    <span>{formatBytes(detail.usage.size_bytes) || '0 B'}</span>
                    <span className="meta-dot" aria-hidden="true" />
                    <span>{detail.usage.release_count} 个历史版本</span>
                  </>
                ) : null}
                {product.retain_releases ? (
                  <>
                    <span className="meta-dot" aria-hidden="true" />
                    <span>每平台保留最近 {product.retain_releases} 个</span>
                  </>
                ) : null}
              </div>
            </div>
          </div>

          <div className="wb-hero-actions">
            <CopyButton value={installUrl} label="复制安装链接" copiedLabel="已复制" variant="soft" size="md" onFailed={() => notify('复制失败', 'danger')} />
            <button type="button" className="btn btn--soft btn--icon" onClick={() => setQrOpen(true)} title="扫码预览" aria-label="扫码预览安装页">
              <Icon name="qr" size={16} />
            </button>
            <a className="btn btn--soft btn--icon" href={installUrl} target="_blank" rel="noreferrer" title="打开安装页" aria-label="在新窗口打开安装页">
              <Icon name="external" size={16} />
            </a>
            {tab === 'releases' && publishing ? (
              <button type="button" className="btn btn--soft" onClick={() => setPublishing(false)}>
                <Icon name="back" size={15} />
                <span>返回版本列表</span>
              </button>
            ) : (
              <button
                type="button"
                className="btn btn--primary cta-sheen"
                disabled={!activeVariant}
                onClick={() => { setTab('releases'); setPublishing(true) }}
              >
                <Icon name="upload" size={15} />
                <span>发布新版本</span>
              </button>
            )}
          </div>
        </div>

        <div className="wb-tab-bar">
          <SegmentedControl<WorkbenchTab>
            ariaLabel="产品工作区视图"
            value={tab}
            onChange={(next) => { setTab(next); if (next !== 'releases') setPublishing(false) }}
            options={[
              { value: 'releases', label: '版本与发布', count: detail.usage?.release_count ?? 0 },
              { value: 'distribution', label: '分发与访问' },
              { value: 'settings', label: '产品设置' },
            ]}
          />
        </div>
      </SpecularCard>

      {tab === 'releases' ? (
        groups.length === 0 ? (
          <EmptyState
            icon="smartphone"
            title="还没有配置分发平台"
            description="先添加一个平台（如 iOS、Android 或 macOS），再上传首个安装包。"
            action={
              <button type="button" className="btn btn--primary cta-sheen" onClick={() => setModal({ kind: 'variant', variant: null })}>
                <Icon name="plus" size={15} />
                <span>添加第一个平台</span>
              </button>
            }
          />
        ) : (
          <div className="wb-section-stack">
            <div className="wb-platform-bar">
              <SegmentedControl<Platform>
                ariaLabel="切换平台"
                value={activePlatform}
                onChange={(p) => { setActivePlatform(p); setPublishing(false) }}
                options={groups.map(([p, vs]) => ({
                  value: p,
                  label: platformLabel(p),
                  icon: <PlatformIcon platform={p} size={14} />,
                  count: vs.reduce((n, v) => n + v.releases.length, 0),
                }))}
              />
              <button type="button" className="btn btn--soft btn--sm" onClick={() => setModal({ kind: 'variant', variant: null })}>
                <Icon name="plus" size={14} />
                <span>添加平台</span>
              </button>
            </div>

            {activeVariant ? (
              <div className="variant-bar">
                <div className="variant-bar-left">
                  {activeVariants.length > 1 ? (
                    <select
                      className="input input--compact"
                      value={activeVariant.id}
                      onChange={(e) => setActiveVariantID(e.target.value)}
                      aria-label="选择安装包架构"
                    >
                      {activeVariants.map((v) => <option key={v.id} value={v.id}>{variantOptLabel(v)}</option>)}
                    </select>
                  ) : (
                    <span className="variant-spec-pill">{variantLabel(activeVariant) || platformLabel(activeVariant.platform)}</span>
                  )}
                  {activeVariant.identifier ? <code className="variant-id-code">{activeVariant.identifier}</code> : null}
                  <StatusPill tone={activeVariant.published ? 'ready' : 'muted'} label={activeVariant.published ? '已上架' : '已下架'} />
                </div>

                <div className="variant-bar-right">
                  {canSign ? (
                    <button type="button" className="btn btn--soft btn--xs" onClick={() => setModal({ kind: 'signing', variant: activeVariant })}>
                      <Icon name="shield" size={13} />
                      <span>
                        {activeSigning?.enabled
                          ? (activeSigning.default ? '自动签名 · 默认开启' : '自动签名 · 已开启')
                          : '自动签名'}
                      </span>
                    </button>
                  ) : null}
                  <button type="button" className="btn btn--ghost btn--xs" onClick={() => setModal({ kind: 'variant', variant: activeVariant })}>
                    <Icon name="edit" size={13} />
                    <span>编辑</span>
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost btn--xs"
                    onClick={() => runAction(() => updateVariant(activeVariant.id, { published: !activeVariant.published }).then(() => {}), activeVariant.published ? '平台已下架' : '平台已上架')}
                  >
                    {activeVariant.published ? '下架' : '上架'}
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost btn--xs btn--danger-text"
                    onClick={() =>
                      confirmRemove(
                        '删除平台',
                        `将删除 ${platformLabel(activeVariant.platform)}${activeVariant.arch ? `（${activeVariant.arch}）` : ''} 及其全部版本与安装包文件。`,
                        '删除平台',
                        () => deleteVariant(activeVariant.id).then(() => {}),
                        '平台已删除',
                      )
                    }
                  >
                    删除
                  </button>
                </div>
              </div>
            ) : null}

            {publishing && activeVariant ? (
              <PublishPanel
                key={`${activeVariant.id}-${publishing}`}
                product={product}
                variants={activeVariants}
                initialVariant={activeVariant}
                onCancel={() => setPublishing(false)}
                onPublished={async () => { await load(); onChanged() }}
              />
            ) : releaseRows.length === 0 ? (
              <EmptyState
                icon="upload"
                title={`${platformLabel(activePlatform)} 还没有发布过版本`}
                description="拖入或选择安装包即可自动解析版本号、Build 与最低系统要求。"
                action={
                  <button type="button" className="btn btn--primary cta-sheen" onClick={() => setPublishing(true)}>
                    <Icon name="upload" size={15} />
                    <span>发布第一个版本</span>
                  </button>
                }
              />
            ) : (
              <div className="surface-list">
                {releaseRows.map(({ release, variant }, idx) => {
                  const expired = isProfileExpired(release.provisioning_profile)
                  const prof = release.provisioning_profile
                  const expanded = expandedRelease === release.id
                  const pinnedUrl = `${installUrl}?r=${encodeURIComponent(release.id)}`
                  return (
                    <div className={joinClasses('release-item stagger-item', expanded && 'release-item--open')} style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={release.id}>
                      <div className="release-row">
                        <button
                          type="button"
                          className="release-main-btn"
                          onClick={() => setExpandedRelease(expanded ? '' : release.id)}
                          aria-expanded={expanded}
                        >
                          <span className={joinClasses('release-chevron', expanded && 'release-chevron--open')}>
                            <Icon name="chevron-right" size={15} />
                          </span>
                          <div className="release-main-copy">
                            <div className="release-title-line">
                              <span className="release-title">{releaseLabel(release.version, release.build)}</span>
                              {idx === 0 ? <span className="mini-tag mini-tag--signal">最新</span> : null}
                              {release.channel ? <span className="mini-tag">{release.channel}</span> : null}
                              {activeVariants.length > 1 && variant.arch ? <span className="mini-tag mini-tag--mono">{variant.arch}</span> : null}
                              {release.lan_only ? <span className="mini-tag mini-tag--warn">缓存同步中</span> : null}
                              {expired ? (
                                <span className="mini-tag mini-tag--danger">签名已过期</span>
                              ) : prof ? (
                                <span className="mini-tag mini-tag--ready">
                                  {prof.provisions_all_devices ? '企业签名' : `Ad-Hoc · ${prof.device_count ?? prof.provisioned_devices?.length ?? 0} 台设备`}
                                </span>
                              ) : null}
                            </div>
                            <div className="release-sub-line">
                              <span className="release-note">{firstLine(release.changelog) || release.file_name || '暂无更新说明'}</span>
                              {release.size_bytes ? <span className="release-meta-chip">{formatBytes(release.size_bytes)}</span> : null}
                              {release.min_os ? <span className="release-meta-chip">{parsedMinOSLabel(release.min_os)}+</span> : null}
                            </div>
                          </div>
                        </button>

                        <div className="release-tail">
                          <div className="release-metrics">
                            <span className="release-dl">{(release.download_count || 0).toLocaleString()} 次下载</span>
                            <time className="release-time" dateTime={release.created_at}>{formatDateTime(release.created_at)}</time>
                          </div>
                          <div className="release-actions">
                            <CopyButton value={pinnedUrl} label="直达链接" copiedLabel="已复制" variant="ghost" size="xs" />
                            <button type="button" className="btn btn--ghost btn--xs" onClick={() => setModal({ kind: 'editRelease', release })}>
                              <Icon name="edit" size={13} />
                              <span>编辑</span>
                            </button>
                            {variant.platform === 'ios' ? (
                              <button
                                type="button"
                                className="btn btn--ghost btn--xs"
                                onClick={() => setModal({ kind: 'resign', release, variant })}
                                title="使用最新 Apple 设备列表重新签名此版本"
                              >
                                <Icon name="refresh" size={13} />
                                <span>重签</span>
                              </button>
                            ) : null}
                            <button
                              type="button"
                              className="btn btn--ghost btn--xs btn--danger-text"
                              onClick={() =>
                                confirmRemove(
                                  '删除版本',
                                  `将永久删除 ${releaseLabel(release.version, release.build)} 及其安装包文件。`,
                                  '删除版本',
                                  () => deleteRelease(release.id).then(() => {}),
                                  '版本已删除',
                                )
                              }
                            >
                              删除
                            </button>
                          </div>
                        </div>
                      </div>

                      {expanded ? (
                        <div className="release-drawer">
                          <div className="release-drawer-grid">
                            <div>
                              <div className="drawer-label">更新说明</div>
                              {release.changelog?.trim() ? (
                                <pre className="drawer-changelog">{release.changelog.trim()}</pre>
                              ) : (
                                <p className="hint-line">暂无更新说明，点击「编辑」补充。</p>
                              )}
                            </div>
                            <div className="drawer-kv-list">
                              <div className="drawer-kv">
                                <span>构建 ID</span>
                                <span className="drawer-kv-val">
                                  <code>{release.id}</code>
                                  <CopyButton value={release.id} label="复制" copiedLabel="已复制" variant="ghost" size="xs" />
                                </span>
                              </div>
                              {release.file_name ? (
                                <div className="drawer-kv">
                                  <span>安装包文件</span>
                                  <code className="drawer-kv-val">{release.file_name}</code>
                                </div>
                              ) : null}
                              {release.sha256 ? (
                                <div className="drawer-kv">
                                  <span>SHA-256</span>
                                  <span className="drawer-kv-val">
                                    <code title={release.sha256}>{release.sha256.slice(0, 16)}…</code>
                                    <CopyButton value={release.sha256} label="复制" copiedLabel="已复制" variant="ghost" size="xs" />
                                  </span>
                                </div>
                              ) : null}
                              {prof ? (
                                <>
                                  <div className="drawer-kv">
                                    <span>签名团队</span>
                                    <span>{prof.team_name} ({prof.team_id})</span>
                                  </div>
                                  <div className="drawer-kv">
                                    <span>描述文件到期</span>
                                    <span className={expired ? 'text-danger' : undefined}>{formatShortDate(prof.expiration_date)} ({formatDateTime(prof.expiration_date)})</span>
                                  </div>
                                </>
                              ) : null}
                            </div>
                          </div>
                        </div>
                      ) : null}
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        )
      ) : tab === 'distribution' ? (
        <DistributionTab product={product} installUrl={installUrl} onChanged={async () => { await load(); onChanged() }} />
      ) : (
        <ProductSettingsTab
          product={product}
          usage={detail.usage}
          onSaved={async () => { await load(); onChanged() }}
          onDeleted={() => { onChanged(); navigate('/products') }}
        />
      )}

      {qrOpen ? (
        <Modal title={`${product.name} 安装页`} subtitle="测试者扫码即可直达当前产品的安装页。" onClose={() => setQrOpen(false)}>
          <div className="qr-modal-body">
            <QrCodeImage value={installUrl} size={196} alt={`${product.name} 安装页二维码`} />
            <code className="url-code">{installUrl}</code>
            <div className="row-actions row-actions--center">
              <CopyButton value={installUrl} label="复制链接" copiedLabel="已复制" variant="primary" size="md" />
              <a className="btn btn--soft btn--md" href={installUrl} target="_blank" rel="noreferrer">
                <span>打开安装页</span>
                <Icon name="external" size={14} />
              </a>
            </div>
          </div>
        </Modal>
      ) : null}

      {modal?.kind === 'signing' ? (
        <SigningModal
          variant={modal.variant}
          onClose={() => setModal(null)}
          onChanged={(on) => {
            setSigningMap((cur) => ({ ...cur, [modal.variant.id]: { ...(cur[modal.variant.id] || { policy: null }), enabled: on, default: false } }))
          }}
        />
      ) : modal?.kind === 'variant' ? (
        <VariantModal
          productID={product.id}
          platform={modal.variant?.platform || activePlatform}
          variant={modal.variant}
          onClose={() => setModal(null)}
          onSaved={async (v) => { setModal(null); setActivePlatform(v.platform); setActiveVariantID(v.id); await load(); onChanged() }}
        />
      ) : modal?.kind === 'editRelease' ? (
        <EditReleaseModal
          release={modal.release}
          onClose={() => setModal(null)}
          onSaved={async () => { setModal(null); await load(); onChanged() }}
        />
      ) : modal?.kind === 'resign' ? (
        <ResignReleaseModal
          release={modal.release}
          onClose={() => setModal(null)}
          onQueued={async () => { setModal(null); await load(); onChanged() }}
        />
      ) : null}
    </div>
  )
}

function DistributionTab({
  product, installUrl, onChanged,
}: {
  product: ProductDetail['product']
  installUrl: string
  onChanged: () => Promise<void>
}) {
  const { notify, confirm } = useFeedback()
  const [publishing, setPublishing] = useState(false)

  // Access control state
  const [mode, setMode] = useState<AccessMode>(product.access_mode || 'public')
  const [password, setPassword] = useState('')
  const [links, setLinks] = useState<ShareLink[] | null>(null)
  const [days, setDays] = useState(7)
  const [label, setLabel] = useState('')
  const [accessBusy, setAccessBusy] = useState(false)
  const [accessError, setAccessError] = useState('')

  // Webhook state
  const [webhook, setWebhook] = useState<ProductWebhook | null>(null)
  const [whForm, setWhForm] = useState({ kind: 'dingtalk' as WebhookKind, url: '', secret: '' })
  const [whBusy, setWhBusy] = useState(false)
  const [whError, setWhError] = useState('')

  useEffect(() => { setMode(product.access_mode || 'public') }, [product.access_mode])

  const loadLinks = useCallback(
    () => listShareLinks(product.id).then(setLinks).catch((e: unknown) => setAccessError(e instanceof Error ? e.message : '加载失败')),
    [product.id],
  )
  useEffect(() => { void loadLinks() }, [loadLinks])

  useEffect(() => {
    getProductWebhook(product.id)
      .then((w) => { setWebhook(w); if (w.kind) setWhForm((c) => ({ ...c, kind: w.kind as WebhookKind })) })
      .catch((e: unknown) => setWhError(e instanceof Error ? e.message : '加载失败'))
  }, [product.id])

  async function togglePublished(next: boolean) {
    setPublishing(true)
    try {
      await updateProduct(product.id, { published: next })
      await onChanged()
      notify(next ? '产品安装页已公开' : '产品安装页已下架', 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : '操作失败', 'danger')
    } finally {
      setPublishing(false)
    }
  }

  async function saveAccess(e: FormEvent) {
    e.preventDefault()
    if (mode === 'password' && !product.password_set && !password) { setAccessError('请设置访问密码'); return }
    setAccessBusy(true); setAccessError('')
    try {
      await updateProduct(product.id, { access_mode: mode, ...(password ? { password } : {}) })
      setPassword('')
      notify('访问控制已保存', 'success')
      await onChanged()
    } catch (err) {
      setAccessError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setAccessBusy(false)
    }
  }

  async function createLink() {
    setAccessBusy(true); setAccessError('')
    try {
      const { link } = await createShareLink(product.id, { days, label: label.trim() })
      setLabel('')
      await loadLinks()
      notify(await copyText(link.url) ? '分享链接已生成并复制' : '分享链接已生成', 'success')
    } catch (err) {
      setAccessError(err instanceof Error ? err.message : '生成失败')
    } finally {
      setAccessBusy(false)
    }
  }

  async function revokeLink(l: ShareLink) {
    if (!await confirm({ title: '吊销分享链接', message: '吊销后，此链接及曾用其解锁的浏览器会立即失去访问权限。', confirmText: '吊销', danger: true })) return
    setAccessBusy(true)
    try {
      await deleteShareLink(product.id, l.id)
      await loadLinks()
      notify('分享链接已吊销', 'success')
    } catch (err) {
      notify(err instanceof Error ? err.message : '操作失败', 'danger')
    } finally {
      setAccessBusy(false)
    }
  }

  const whConfigured = Boolean(webhook?.configured)
  async function saveWebhook(e: FormEvent) {
    e.preventDefault()
    if (!whConfigured && !whForm.url.trim()) { setWhError('请填写 Webhook 地址'); return }
    setWhBusy(true); setWhError('')
    try {
      setWebhook(await saveProductWebhook(product.id, { kind: whForm.kind, url: whForm.url.trim() || undefined, secret: whForm.secret.trim() || undefined }))
      setWhForm((c) => ({ ...c, url: '', secret: '' }))
      notify('更新通知已保存', 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setWhBusy(false)
    }
  }

  async function removeWebhook() {
    if (!await confirm({ title: '删除更新通知', message: '删除后，此产品发布新版本时将不再推送 Webhook 通知。', confirmText: '删除', danger: true })) return
    setWhBusy(true)
    try {
      setWebhook(await deleteProductWebhook(product.id))
      setWhForm({ kind: 'dingtalk', url: '', secret: '' })
      notify('更新通知已删除', 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : '删除失败')
    } finally {
      setWhBusy(false)
    }
  }

  async function testWebhook() {
    setWhBusy(true); setWhError('')
    try {
      await testProductWebhook(product.id)
      notify('测试消息已发送', 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : '发送失败')
    } finally {
      setWhBusy(false)
    }
  }

  return (
    <div className="bento-2">
      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">安装页入口</h2>
            <p className="panel-desc">控制安装页上线状态，获取直达链接与扫码入口。</p>
          </div>
          <StatusPill tone={product.published ? 'ready' : 'muted'} label={product.published ? '已公开' : '未公开'} beacon={product.published} />
        </div>

        <Switch
          checked={product.published}
          disabled={publishing}
          onChange={(next) => void togglePublished(next)}
          label="公开安装页"
          description="关闭后，所有访客打开安装页均会看到未公开提示。"
        />

        <div className="install-entry-card">
          <QrCodeImage value={installUrl} size={132} alt={`${product.name} 二维码`} />
          <div className="install-entry-copy">
            <span className="drawer-label">公开地址</span>
            <code className="url-code url-code--left">{installUrl}</code>
            <div className="row-actions">
              <CopyButton value={installUrl} label="复制链接" copiedLabel="已复制" variant="primary" size="sm" />
              <a className="btn btn--soft btn--sm" href={installUrl} target="_blank" rel="noreferrer">
                <span>预览</span>
                <Icon name="external" size={13} />
              </a>
            </div>
          </div>
        </div>
      </section>

      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">访问控制与分享链接</h2>
            <p className="panel-desc">为内测应用配置密码保护或限时分享链接。</p>
          </div>
        </div>

        <form className="form-stack" onSubmit={saveAccess}>
          <SegmentedControl<AccessMode>
            ariaLabel="访问方式"
            value={mode}
            onChange={setMode}
            options={(Object.keys(ACCESS_LABELS) as AccessMode[]).map((m) => ({ value: m, label: ACCESS_LABELS[m] }))}
          />
          <p className="hint-line">{ACCESS_HINTS[mode]}</p>
          {mode === 'password' ? (
            <Field label="访问密码">
              <input
                className="input"
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={product.password_set ? '已设置，留空保持不变' : '设置访问密码'}
                autoComplete="new-password"
                maxLength={128}
              />
            </Field>
          ) : null}
          <div>
            <button type="submit" className="btn btn--primary btn--sm cta-sheen" disabled={accessBusy}>
              {accessBusy ? '正在保存…' : '保存访问方式'}
            </button>
          </div>
        </form>

        <div className="divider-line" />

        <div className="form-stack form-stack--tight">
          <div className="subhead-row">
            <h3 className="subhead-title">限时分享链接</h3>
            <span className="muted-text">{links ? `${links.length} 条` : ''}</span>
          </div>
          <div className="share-create">
            <select className="input input--compact" value={days} onChange={(e) => setDays(Number(e.target.value))} aria-label="有效期">
              {SHARE_DAYS.map((d) => <option key={d} value={d}>{d} 天有效</option>)}
            </select>
            <input
              className="input input--compact share-label"
              value={label}
              onChange={(e) => setLabel(e.target.value)}
              placeholder="备注，例如：外包测试组"
              maxLength={128}
              aria-label="分享链接备注"
            />
            <button type="button" className="btn btn--soft btn--sm" disabled={accessBusy} onClick={() => void createLink()}>
              <Icon name="link" size={14} />
              <span>生成链接</span>
            </button>
          </div>

          {links === null ? (
            <p className="hint-line">正在加载分享链接…</p>
          ) : links.length === 0 ? (
            <p className="hint-line">还没有分享链接。在「密码保护」或「仅分享链接」模式下，可生成免密直达链接。</p>
          ) : (
            <div className="compact-list">
              {links.map((l) => (
                <div className="compact-row" key={l.id}>
                  <div className="compact-row-main">
                    <span className="compact-row-title">{l.label || '未备注分享链接'}</span>
                    <span className={joinClasses('compact-row-sub', l.expired && 'text-danger')}>
                      {l.expired ? `已过期 · ${formatDateTime(l.expires_at)}` : `有效期至 ${formatDateTime(l.expires_at)}`}
                    </span>
                  </div>
                  <div className="row-actions">
                    {!l.expired ? <CopyButton value={l.url} label="复制" copiedLabel="已复制" variant="ghost" size="xs" /> : null}
                    <button type="button" className="btn btn--ghost btn--xs btn--danger-text" disabled={accessBusy} onClick={() => void revokeLink(l)}>
                      {l.expired ? '删除' : '吊销'}
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}
          {accessError ? <p className="form-error" role="alert">{accessError}</p> : null}
        </div>
      </section>

      <section className="panel-card panel-card--wide">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">发布通知 (Webhook)</h2>
            <p className="panel-desc">连续上传多个平台安装包时，会在最后一次上传约 2 分钟后合并为一条通知推送。</p>
          </div>
          <StatusPill tone={whConfigured ? 'ready' : 'muted'} label={whConfigured ? `已配置 · ${webhook?.host}` : '未配置'} />
        </div>

        <form className="form-stack" onSubmit={saveWebhook}>
          <SegmentedControl<WebhookKind>
            ariaLabel="通知类型"
            value={whForm.kind}
            onChange={(kind) => setWhForm((c) => ({ ...c, kind }))}
            options={WEBHOOK_KINDS.map(([k, l]) => ({ value: k, label: l }))}
          />
          <p className="hint-line">{WEBHOOK_HINTS[whForm.kind]}</p>
          <div className="field-row">
            <Field label="Webhook 地址">
              <input
                className="input"
                value={whForm.url}
                onChange={(e) => setWhForm((c) => ({ ...c, url: e.target.value }))}
                placeholder={whConfigured ? `已配置（${webhook?.host}），留空保持不变` : 'https://oapi.dingtalk.com/robot/send?access_token=…'}
                autoComplete="off"
              />
            </Field>
            <Field label={whForm.kind === 'dingtalk' ? '加签密钥（可选）' : '签名密钥（可选）'}>
              <input
                className="input"
                type="password"
                value={whForm.secret}
                onChange={(e) => setWhForm((c) => ({ ...c, secret: e.target.value }))}
                placeholder={webhook?.secret_set ? '已配置，留空保持不变' : whForm.kind === 'dingtalk' ? 'SEC…' : '留空则不签名'}
                autoComplete="new-password"
              />
            </Field>
          </div>
          {whError ? <p className="form-error" role="alert">{whError}</p> : null}
          <div className="row-actions">
            <button type="submit" className="btn btn--primary btn--sm cta-sheen" disabled={whBusy}>{whBusy ? '正在保存…' : '保存通知配置'}</button>
            {whConfigured ? (
              <>
                <button type="button" className="btn btn--soft btn--sm" disabled={whBusy} onClick={() => void testWebhook()}>
                  <Icon name="bell" size={14} />
                  <span>发送测试消息</span>
                </button>
                <button type="button" className="btn btn--ghost btn--sm btn--danger-text" disabled={whBusy} onClick={() => void removeWebhook()}>删除通知</button>
              </>
            ) : null}
          </div>
        </form>
      </section>
    </div>
  )
}

function ProductSettingsTab({
  product, usage, onSaved, onDeleted,
}: {
  product: ProductDetail['product']
  usage?: { size_bytes: number; release_count: number }
  onSaved: () => Promise<void>
  onDeleted: () => void
}) {
  const { notify, confirm } = useFeedback()
  const [f, setF] = useState({
    name: product.name,
    slug: product.slug,
    description: product.description || '',
    retain: String(product.retain_releases ?? 0),
  })
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    setF({
      name: product.name,
      slug: product.slug,
      description: product.description || '',
      retain: String(product.retain_releases ?? 0),
    })
  }, [product])

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!f.name.trim()) { setError('请输入产品名称'); return }
    const retain = Number(f.retain.trim() || '0')
    if (!Number.isInteger(retain) || retain < 0 || retain > 1000) { setError('保留版本数须为 0 至 1000 的整数'); return }
    setSaving(true); setError('')
    try {
      await updateProduct(product.id, {
        name: f.name.trim(),
        slug: f.slug.trim(),
        description: f.description.trim(),
        retain_releases: retain,
      })
      notify('产品设置已保存', 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  async function remove() {
    const ok = await confirm({
      title: `永久删除「${product.name}」？`,
      message: '将永久删除该产品及其全部平台、历史版本、签名策略与安装包文件，此操作不可撤销。',
      confirmText: '永久删除',
      danger: true,
    })
    if (!ok) return
    try {
      await deleteProduct(product.id)
      notify('产品已删除', 'success')
      onDeleted()
    } catch (err) {
      notify(err instanceof Error ? err.message : '删除失败', 'danger')
    }
  }

  return (
    <div className="settings-stack">
      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">基本信息与保留策略</h2>
            <p className="panel-desc">
              {usage ? `当前共占用 ${formatBytes(usage.size_bytes) || '0 B'}，包含 ${usage.release_count} 个历史版本。` : '配置产品名称、安装页路径与自动清理规则。'}
            </p>
          </div>
        </div>
        <form className="form-stack" onSubmit={submit}>
          <div className="field-row">
            <Field label="产品名称">
              <input className="input" value={f.name} onChange={(e) => setF({ ...f, name: e.target.value })} />
            </Field>
            <Field label="路径别名 (Slug)" hint={`安装页链接：/products/${f.slug || 'slug'}`}>
              <input className="input input--mono" value={f.slug} onChange={(e) => setF({ ...f, slug: e.target.value })} />
            </Field>
          </div>
          <Field label="产品说明">
            <textarea className="input textarea" value={f.description} onChange={(e) => setF({ ...f, description: e.target.value })} rows={3} placeholder="简要介绍此产品，将显示在安装页顶部" />
          </Field>
          <Field label="每个平台保留最近 N 个版本" hint="填 0 表示永久保留全部版本；设为正整数后，每次上传新版本会自动清理更早的安装包。">
            <input className="input" style={{ maxWidth: 220 }} type="number" min={0} max={1000} value={f.retain} onChange={(e) => setF({ ...f, retain: e.target.value })} />
          </Field>
          {error ? <p className="form-error" role="alert">{error}</p> : null}
          <div className="row-actions">
            <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>{saving ? '正在保存…' : '保存更改'}</button>
          </div>
        </form>
      </section>

      <section className="panel-card panel-card--danger">
        <div className="panel-head">
          <div>
            <h2 className="panel-title text-danger">危险操作</h2>
            <p className="panel-desc">删除后所有版本、分享链接和对象存储文件都会被移除且无法恢复。</p>
          </div>
          <button type="button" className="btn btn--danger btn--sm" onClick={() => void remove()}>
            <Icon name="trash" size={14} />
            <span>删除产品</span>
          </button>
        </div>
      </section>
    </div>
  )
}

function EditReleaseModal({
  release, onClose, onSaved,
}: {
  release: AdminRelease
  onClose: () => void
  onSaved: () => Promise<void>
}) {
  const { notify } = useFeedback()
  const [changelog, setChangelog] = useState(release.changelog || '')
  const [channel, setChannel] = useState(release.channel || '')
  const [minOS, setMinOS] = useState(release.min_os || '')
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    setSaving(true); setError('')
    try {
      await updateRelease(release.id, {
        changelog: changelog.trim(),
        channel: channel.trim(),
        min_os: minOS.trim(),
      })
      notify('版本信息已更新', 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal title={`编辑 ${releaseLabel(release.version, release.build)}`} subtitle="修改更新说明、渠道标签或最低系统版本要求，立即生效于安装页。" onClose={() => { if (!saving) onClose() }} size="wide">
      <form className="form-stack" onSubmit={submit}>
        <div className="field-row">
          <Field label="发布渠道（可选）">
            <input className="input" value={channel} onChange={(e) => setChannel(e.target.value)} placeholder="如 beta / canary / prod" disabled={saving} />
          </Field>
          <Field label="最低系统版本（可选）">
            <input className="input" value={minOS} onChange={(e) => setMinOS(e.target.value)} placeholder="如 iOS 17.0 / 14.0" disabled={saving} />
          </Field>
        </div>
        <Field label="更新内容">
          <textarea className="input textarea" value={changelog} onChange={(e) => setChangelog(e.target.value)} rows={6} placeholder="每行一条更新说明" disabled={saving} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" onClick={onClose} disabled={saving}>取消</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>{saving ? '正在保存…' : '保存更改'}</button>
        </div>
      </form>
    </Modal>
  )
}

function ResignReleaseModal({
  release, onClose, onQueued,
}: {
  release: AdminRelease
  onClose: () => void
  onQueued: () => Promise<void>
}) {
  const { notify } = useFeedback()
  const [noLANCache, setNoLANCache] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit() {
    setBusy(true); setError('')
    try {
      const res = await resignRelease(release.id, noLANCache ? { no_lan_cache: true } : undefined)
      const viaText = res.via === 'lan_cache' ? '已派发至办公室缓存重签' : '已提交主站后台重签'
      notify(`${releaseLabel(release.version, release.build)} ${viaText}，稍后刷新即可生效`, 'success')
      await onQueued()
    } catch (err) {
      setError(err instanceof Error ? err.message : '触发重签失败')
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={`重新签名 ${releaseLabel(release.version, release.build)}`} subtitle="拉取 Apple Developer 账号下最新的全部已登记设备，重新生成 Ad-Hoc 描述文件并原地更新此安装包。" onClose={() => { if (!busy) onClose() }}>
      <div className="form-stack">
        {release.provisioning_profile ? (
          <div className="callout callout--info">
            <Icon name="info" size={15} />
            <span>
              当前描述文件包含 <strong>{release.provisioning_profile.device_count ?? release.provisioning_profile.provisioned_devices?.length ?? 0}</strong> 台设备，有效期至 {formatShortDate(release.provisioning_profile.expiration_date)}。
            </span>
          </div>
        ) : null}
        <Switch
          checked={noLANCache}
          disabled={busy}
          onChange={setNoLANCache}
          label="跳过办公室缓存，强制在主站重签"
          description="默认优先使用办公室高速缓存执行重签；若办公室节点离线可开启此项。"
        />
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" onClick={onClose} disabled={busy}>取消</button>
          <button type="button" className="btn btn--primary cta-sheen" onClick={() => void submit()} disabled={busy}>
            <Icon name="refresh" size={14} />
            <span>{busy ? '正在提交…' : '立即重签'}</span>
          </button>
        </div>
      </div>
    </Modal>
  )
}

function VariantModal({
  productID, platform, variant, onClose, onSaved,
}: {
  productID: string
  platform: Platform
  variant: AdminVariant | null
  onClose: () => void
  onSaved: (v: AdminVariant) => Promise<void>
}) {
  const { notify } = useFeedback()
  const d = PLATFORM_DEFAULTS[platform]
  const [f, setF] = useState({
    platform: variant?.platform || platform,
    displayName: variant?.display_name || '',
    identifier: variant?.identifier || '',
    arch: variant?.arch || d.arch,
    installer: variant?.installer_type || d.installer,
    minOS: variant?.min_os || d.minOS,
    sortOrder: String(variant?.sort_order ?? 0),
    published: variant?.published ?? true,
  })
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  const changePlatform = (next: Platform) => {
    const nd = PLATFORM_DEFAULTS[next]
    setF((c) => (variant ? { ...c, platform: next } : { ...c, platform: next, arch: nd.arch, installer: nd.installer, minOS: nd.minOS }))
  }

  async function submit(e: FormEvent) {
    e.preventDefault(); setSaving(true); setError('')
    const payload = {
      platform: f.platform,
      display_name: f.displayName.trim(),
      identifier: f.identifier.trim(),
      arch: f.arch.trim(),
      installer_type: f.installer.trim().replace(/^\./, ''),
      min_os: f.minOS.trim(),
      sort_order: Number(f.sortOrder) || 0,
      published: f.published,
    }
    try {
      const res = variant ? await updateVariant(variant.id, payload) : await createVariant(productID, payload)
      notify(variant ? '平台已更新' : '平台已添加', 'success')
      await onSaved(res.variant)
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal title={variant ? '编辑平台' : '添加分发平台'} onClose={() => { if (!saving) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <Field label="目标平台">
          <select className="input" value={f.platform} onChange={(e) => changePlatform(e.target.value as Platform)} disabled={Boolean(variant)}>
            {PLATFORMS.map((p) => <option key={p} value={p}>{platformLabel(p)}</option>)}
          </select>
        </Field>
        <div className="field-row">
          <Field label="芯片架构"><input className="input" value={f.arch} onChange={(e) => setF({ ...f, arch: e.target.value })} placeholder="arm64 / x64" /></Field>
          <Field label="安装包格式"><input className="input" value={f.installer} onChange={(e) => setF({ ...f, installer: e.target.value })} placeholder="ipa / dmg" /></Field>
        </div>
        <div className="field-row">
          <Field label="最低系统版本"><input className="input" value={f.minOS} onChange={(e) => setF({ ...f, minOS: e.target.value })} placeholder="17.0" /></Field>
          <Field label="排序权重"><input className="input" type="number" value={f.sortOrder} onChange={(e) => setF({ ...f, sortOrder: e.target.value })} /></Field>
        </div>
        <Field label="显示名称（可选）"><input className="input" value={f.displayName} onChange={(e) => setF({ ...f, displayName: e.target.value })} placeholder="留空则沿用产品名称" /></Field>
        <Field label="Bundle ID / 包名"><input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" /></Field>
        <Switch checked={f.published} onChange={(published) => setF({ ...f, published })} label="上架此平台" description="在安装页上展示此平台下载卡片。" />
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" onClick={onClose} disabled={saving}>取消</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>{saving ? '正在保存…' : variant ? '保存更改' : '添加平台'}</button>
        </div>
      </form>
    </Modal>
  )
}

function PublishPanel({
  product, variants, initialVariant, onCancel, onPublished,
}: {
  product: ProductDetail['product']
  variants: AdminVariant[]
  initialVariant: AdminVariant
  onCancel: () => void
  onPublished: () => Promise<void>
}) {
  const { notify } = useFeedback()
  const [variantID, setVariantID] = useState(initialVariant.id)
  const [file, setFile] = useState<File | null>(null)
  const [version, setVersion] = useState('')
  const [build, setBuild] = useState('')
  const [changelog, setChangelog] = useState('')
  const [parsing, setParsing] = useState(false)
  const [parseNote, setParseNote] = useState('')
  const [dragging, setDragging] = useState(false)
  const [progress, setProgress] = useState<number | null>(null)
  const [error, setError] = useState('')
  const [receipt, setReceipt] = useState<UploadResponse | null>(null)
  const inputRef = useRef<HTMLInputElement>(null)
  const variant = variants.find((v) => v.id === variantID) || initialVariant
  const { platform } = variant
  const accepting = PLATFORM_DEFAULTS[platform].accept

  async function handleFile(next: File | null) {
    setFile(next); setError(''); setReceipt(null); setParseNote('')
    if (!next || !/\.(ipa|apk)$/i.test(next.name)) return
    setParsing(true)
    try {
      const p = await parseApp(next)
      if (p.version_name || p.version) setVersion(p.version_name || p.version || '')
      const b = p.version_code ?? p.build
      if (b !== undefined && b !== '') setBuild(String(b))
      const det = p.bundle_id || p.package_name || p.app_name || ''
      const minOS = parsedMinOSLabel(p.min_os || p.min_sdk)
      if (det) setParseNote(`已自动识别 ${det}${minOS ? ` · 最低 ${minOS}` : ''}`)
    } catch {
      setParseNote('未能自动解析元数据，请手动填写版本号与 Build')
    } finally {
      setParsing(false)
    }
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!file) { setError('请选择安装包文件'); return }
    if (!version.trim()) { setError('请填写版本号'); return }
    setError(''); setProgress(0)
    const form = new FormData()
    form.append('variant_id', variant.id)
    form.append('app_file', file)
    form.append('version', version.trim())
    if (build.trim()) form.append('build', build.trim())
    if (changelog.trim()) form.append('changelog', changelog.trim())
    try {
      const res = await uploadRelease(form, setProgress)
      setReceipt(res)
      setProgress(null)
      notify('新版本已发布', 'success')
      await onPublished()
    } catch (err) {
      setProgress(null)
      setError(err instanceof Error ? err.message : '上传失败，请重试')
    }
  }

  const pinnedLink = receipt ? `${window.location.origin}/products/${product.slug}?r=${receipt.release.id}` : ''
  const displaySize = formatBytes(file?.size)
  const previewMeta = [version ? `v${version}` : '版本号', build ? `Build ${build}` : '', displaySize].filter(Boolean).join(' · ')

  return (
    <div className="pub-grid">
      <section className="panel-card">
        {receipt ? (
          <div className="receipt-card">
            <StatusPill tone="ready" label="发布成功" beacon />
            <h2 className="receipt-title">{releaseLabel(receipt.release.version, receipt.release.build)} 已上线</h2>
            <div className="receipt-body">
              <QrCodeImage value={pinnedLink} size={136} alt="新版本安装二维码" />
              <div className="receipt-copy">
                <span className="drawer-label">固定版本安装链接</span>
                <code className="url-code url-code--left">{pinnedLink}</code>
                <div className="row-actions">
                  <CopyButton value={pinnedLink} label="复制固定链接" copiedLabel="已复制" variant="primary" size="md" />
                  <a className="btn btn--soft btn--md" href={pinnedLink} target="_blank" rel="noreferrer">
                    <span>打开安装页</span>
                    <Icon name="external" size={14} />
                  </a>
                  <button type="button" className="btn btn--ghost btn--md" onClick={onCancel}>返回列表</button>
                </div>
              </div>
            </div>
          </div>
        ) : progress !== null ? (
          <div className="upload-progress">
            <div className="upload-line">
              <span>{progress === 100 ? '服务端正在签名与处理安装包…' : `正在上传 ${file?.name}`}</span>
              <span className="tabular upload-pct">{progress}%</span>
            </div>
            <div className="progress-track">
              <div className={joinClasses('progress-fill', progress === 100 && 'progress-fill--shimmer')} style={{ width: `${progress}%` }} />
            </div>
            <p className="hint-line">请保持页面打开，处理完成后会自动生成发布回执与直达二维码。</p>
          </div>
        ) : (
          <form className="form-stack" onSubmit={submit}>
            <div className="panel-head">
              <div>
                <h2 className="panel-title">发布新版本</h2>
                <p className="panel-desc">上传 {platformLabel(platform)} 安装包，自动完成解析与服务端签名。</p>
              </div>
            </div>
            {variants.length > 1 ? (
              <Field label="目标安装包架构">
                <select className="input" value={variantID} onChange={(e) => setVariantID(e.target.value)}>
                  {variants.map((v) => <option key={v.id} value={v.id}>{variantOptLabel(v)}</option>)}
                </select>
              </Field>
            ) : null}
            <label
              className={joinClasses('drop-zone', dragging && 'drop-zone--over', file && 'drop-zone--filled')}
              onDragOver={(e) => { e.preventDefault(); setDragging(true) }}
              onDragLeave={() => setDragging(false)}
              onDrop={(e: DragEvent<HTMLLabelElement>) => {
                e.preventDefault(); setDragging(false)
                const dropped = e.dataTransfer.files?.[0]
                if (dropped) void handleFile(dropped)
              }}
            >
              <input ref={inputRef} type="file" accept={accepting} onChange={(e) => void handleFile(e.target.files?.[0] || null)} className="visually-hidden" />
              <span className="drop-icon"><Icon name={file ? 'check' : 'upload'} size={20} /></span>
              <span className="drop-title">{file ? file.name : '拖入或点击选择安装包'}</span>
              <span className="drop-meta">{file ? displaySize : `${platformLabel(platform)} · 支持 ${accepting}`}</span>
              <span className="drop-action">{file ? '更换文件' : '浏览本地文件'}</span>
            </label>
            {parsing ? <p className="hint-line">正在解析安装包元数据…</p> : null}
            {parseNote ? <div className="callout callout--info"><Icon name="sparkles" size={14} /><span>{parseNote}</span></div> : null}
            <div className="field-row">
              <Field label="版本号"><input className="input" value={version} onChange={(e) => setVersion(e.target.value)} placeholder="2.4.2" /></Field>
              <Field label="Build 号"><input className="input" value={build} onChange={(e) => setBuild(e.target.value)} placeholder="242" inputMode="numeric" /></Field>
            </div>
            <Field label="更新内容">
              <textarea className="input textarea" value={changelog} onChange={(e) => setChangelog(e.target.value)} rows={4} placeholder="每行一条更新说明，将展示在安装页上" />
            </Field>
            {error ? <p className="form-error" role="alert">{error}</p> : null}
            <div className="row-actions">
              <button type="submit" className="btn btn--primary cta-sheen" disabled={parsing}>
                <Icon name="upload" size={14} />
                <span>立即发布</span>
              </button>
              <button type="button" className="btn btn--ghost" onClick={onCancel}>取消</button>
            </div>
          </form>
        )}
      </section>

      <aside className="pub-preview-wrap" aria-label="安装页实时预览">
        <div className="pub-preview-label">安装页实时预览</div>
        <div className="pub-preview-phone">
          <div className="preview-notch" aria-hidden="true" />
          <span className="preview-icon">
            {product.icon_url ? <img src={product.icon_url} alt={product.name} /> : <span>{product.name.slice(0, 1).toUpperCase()}</span>}
          </span>
          <strong className="preview-name">{product.name}</strong>
          <span className="preview-meta">{previewMeta}</span>
          <span className="preview-cta">{platform === 'ios' ? '安装' : '下载安装包'}</span>
          <div className="preview-notes-box">
            <span className="preview-notes-head">更新内容</span>
            {changelog.trim() ? (
              <p className="preview-note">{firstLine(changelog)}</p>
            ) : (
              <p className="preview-note preview-note--empty">填写更新内容后在此实时预览</p>
            )}
          </div>
        </div>
      </aside>
    </div>
  )
}
