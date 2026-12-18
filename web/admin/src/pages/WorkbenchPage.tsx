import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon, PlatformIcon } from '../components/Icon'
import { ClickToCopyUrl, CopyButton, EmptyState, ProductIcon, QrCodeImage, SegmentedControl, SelectField, SpecularCard, StatusPill, Switch, Tooltip, type SelectOption } from '../components/Primitives'
import {
  copyText, createShareLink, createVariant, deleteProduct, deleteProductWebhook, deleteRelease, deleteShareLink,
  deleteVariant, getProduct, getProductWebhook, getVariantSigning, listShareLinks, parseApp, refreshProductIcon,
  resignRelease, saveProductWebhook, testProductWebhook, updateProduct, updateRelease, updateVariant,
  uploadProductIcon, uploadRelease, type UploadResponse,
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
const PLATFORM_ARCH_OPTIONS: Record<Platform, SelectOption[]> = {
  ios: [
    { value: 'arm64', label: 'ARM64' },
    { value: 'universal', label: 'Universal' },
  ],
  android: [
    { value: 'arm64', label: 'ARM64 (v8a)' },
    { value: 'universal', label: 'Universal' },
    { value: 'armeabi-v7a', label: 'ARMv7 (v7a)' },
    { value: 'x86_64', label: 'x86_64' },
  ],
  macos: [
    { value: 'arm64', label: 'Apple Silicon' },
    { value: 'x64', label: 'Intel (x64)' },
    { value: 'universal', label: 'Universal' },
  ],
  windows: [
    { value: 'x64', label: 'x64 (64-bit)' },
    { value: 'arm64', label: 'ARM64' },
    { value: 'x86', label: 'x86 (32-bit)' },
  ],
  linux: [
    { value: 'x64', label: 'x64 (amd64)' },
    { value: 'arm64', label: 'ARM64 (aarch64)' },
    { value: 'universal', label: 'Universal' },
  ],
}
const PLATFORM_INSTALLER_OPTIONS: Record<Platform, SelectOption[]> = {
  ios: [{ value: 'ipa', label: '.ipa' }],
  android: [{ value: 'apk', label: '.apk' }],
  macos: [
    { value: 'dmg', label: '.dmg' },
    { value: 'pkg', label: '.pkg' },
    { value: 'zip', label: '.zip' },
  ],
  windows: [
    { value: 'msi', label: '.msi' },
    { value: 'exe', label: '.exe' },
    { value: 'zip', label: '.zip' },
  ],
  linux: [
    { value: 'deb', label: '.deb' },
    { value: 'rpm', label: '.rpm' },
    { value: 'AppImage', label: '.AppImage' },
    { value: 'tar.gz', label: '.tar.gz' },
    { value: 'zip', label: '.zip' },
  ],
}
const RELEASE_CHANNEL_KEYS = ['', 'stable', 'rc', 'beta', 'alpha', 'canary', 'nightly'] as const
const withCurrentOption = (options: SelectOption[], current: string, formatFallback?: (v: string) => string): SelectOption[] => {
  const val = current.trim()
  if (!val || options.some((o) => o.value === val)) return options
  return [...options, { value: val, label: formatFallback ? formatFallback(val) : val }]
}
const SHARE_DAYS = [1, 7, 30]

const variantOptLabel = (v: AdminVariant) =>
  [v.arch, v.installer_type ? `.${v.installer_type}` : ''].filter(Boolean).join(' ') || platformLabel(v.platform)

export function WorkbenchPage({ productID, isAdmin, onChanged }: { productID: string; isAdmin: boolean; onChanged: () => void }) {
  const { t } = useTranslation()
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
  const [iconRev, setIconRev] = useState(0)
  const [modal, setModal] = useState<
    | null
    | { kind: 'variant'; variant: AdminVariant | null }
    | { kind: 'signing'; variant: AdminVariant }
    | { kind: 'editRelease'; release: AdminRelease }
    | { kind: 'resign'; release: AdminRelease; variant: AdminVariant }
  >(null)

  const accessLabels: Record<AccessMode, string> = {
    public: t('workbench.accessPublic'),
    password: t('workbench.accessPassword'),
    link: t('workbench.accessLink'),
  }

  const load = useCallback(async () => {
    setLoading(true); setError('')
    try { setDetail(await getProduct(productID)) }
    catch (e) { setError(e instanceof Error ? e.message : t('common.loadFailed')) }
    finally { setLoading(false) }
  }, [productID, t])

  useEffect(() => {
    setTab('releases')
    setPublishing(false)
    setExpandedRelease('')
    setIconRev(0)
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
  const iconCacheKey = product ? `${product.updated_at || ''}-${iconRev}` : ''

  async function runAction(fn: () => Promise<void>, okMsg: string, failMsg = t('common.actionFailed'), reloadAfter = true) {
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
      await runAction(async () => { await fn(); after?.() }, okMsg, t('common.deleteFailed'), !after)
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
        tone="danger"
        title={t('workbench.cannotLoadTitle')}
        description={error}
        action={(
          <>
            <button type="button" className="btn btn--primary btn--sm" onClick={() => void load()}>{t('telemetry.refresh')}</button>
            <button type="button" className="btn btn--outline btn--sm" onClick={() => navigate('/products')}>{t('workbench.backToLibrary')}</button>
          </>
        )}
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
            <ProductIcon src={product.icon_url} cacheKey={iconCacheKey} name={product.name} className="prod-icon prod-icon--xl" />
            <div className="wb-identity-copy">
              <div className="wb-title-row">
                <h1 className="page-title">{product.name}</h1>
                <StatusPill tone={product.published ? 'ready' : 'muted'} label={product.published ? t('workbench.published') : t('workbench.unpublished')} />
                {product.access_mode && product.access_mode !== 'public' ? (
                  <span className="plat-chip plat-chip--lock">{accessLabels[product.access_mode]}</span>
                ) : null}
              </div>
              {product.description ? <p className="wb-desc">{product.description}</p> : null}
              {(detail.usage || product.retain_releases) ? (
                <div className="wb-meta-line">
                  {detail.usage ? (
                    <>
                      <span>{formatBytes(detail.usage.size_bytes) || '0 B'}</span>
                      <span>{t('workbench.releaseCount', { count: detail.usage.release_count })}</span>
                    </>
                  ) : null}
                  {product.retain_releases ? (
                    <span>{t('workbench.retainLabel', { count: product.retain_releases })}</span>
                  ) : null}
                </div>
              ) : null}
            </div>
          </div>

          <div className="wb-hero-actions">
            <CopyButton value={installUrl} label={t('workbench.copyInstallLink')} copiedLabel={t('common.copied')} variant="outline" size="md" onFailed={() => notify(t('common.copyFailed'), 'danger')} />
            <Tooltip content={t('workbench.qrPreview')}>
              <button type="button" className="btn btn--outline btn--icon" onClick={() => setQrOpen(true)} aria-label={t('workbench.qrPreviewAria')}>
                <Icon name="qr" size={16} />
              </button>
            </Tooltip>
            <Tooltip content={t('workbench.openInstallPage')}>
              <a className="btn btn--outline btn--icon" href={installUrl} target="_blank" rel="noreferrer" aria-label={t('workbench.openInstallPageAria')}>
                <Icon name="external" size={16} />
              </a>
            </Tooltip>
            {tab === 'releases' && publishing ? (
              <button type="button" className="btn btn--outline" onClick={() => setPublishing(false)}>
                <Icon name="back" size={14} />
                <span>{t('workbench.backToReleases')}</span>
              </button>
            ) : (
              <button
                type="button"
                className="btn btn--primary"
                disabled={!activeVariant}
                onClick={() => { setTab('releases'); setPublishing(true) }}
              >
                <Icon name="upload" size={14} />
                <span>{t('workbench.publishNew')}</span>
              </button>
            )}
          </div>
        </div>

        <div className="wb-tab-bar">
          <SegmentedControl<WorkbenchTab>
            ariaLabel={t('workbench.workspaceTabsAria')}
            value={tab}
            onChange={(next) => { setTab(next); if (next !== 'releases') setPublishing(false) }}
            options={[
              { value: 'releases', label: t('workbench.tabReleases'), count: detail.usage?.release_count ?? 0 },
              { value: 'distribution', label: t('workbench.tabDistribution') },
              { value: 'settings', label: t('workbench.tabSettings') },
            ]}
          />
        </div>
      </SpecularCard>

      {tab === 'releases' ? (
        groups.length === 0 ? (
          <EmptyState
            icon="smartphone"
            title={t('workbench.noPlatformTitle')}
            description={t('workbench.noPlatformDesc')}
            action={
              <button type="button" className="btn btn--primary" onClick={() => setModal({ kind: 'variant', variant: null })}>
                <Icon name="plus" size={14} />
                <span>{t('workbench.addFirstPlatform')}</span>
              </button>
            }
          />
        ) : (
          <div className="wb-section-stack">
            <section className={joinClasses('wb-releases-card', publishing && activeVariant && 'wb-releases-card--bar-only')}>
              <div className="wb-platform-bar">
                <SegmentedControl<Platform>
                  ariaLabel={t('workbench.switchPlatformAria')}
                  value={activePlatform}
                  onChange={(p) => { setActivePlatform(p); setPublishing(false) }}
                  options={groups.map(([p, vs]) => ({
                    value: p,
                    label: platformLabel(p),
                    icon: <PlatformIcon platform={p} size={14} />,
                    count: vs.reduce((n, v) => n + v.releases.length, 0),
                  }))}
                />
                <button type="button" className="btn btn--ghost btn--sm" onClick={() => setModal({ kind: 'variant', variant: null })}>
                  <Icon name="plus" size={14} />
                  <span>{t('workbench.addPlatform')}</span>
                </button>
              </div>

              {activeVariant ? (
                <div className="variant-bar">
                  <div className="variant-bar-left">
                    {activeVariants.length > 1 ? (
                      <SelectField
                        compact
                        value={activeVariant.id}
                        onChange={setActiveVariantID}
                        options={activeVariants.map((v) => ({ value: v.id, label: variantOptLabel(v) }))}
                        ariaLabel={t('workbench.selectArchAria')}
                      />
                    ) : (
                      <>
                        {activeVariant.arch ? <span className="mini-tag mini-tag--mono">{activeVariant.arch}</span> : null}
                        {activeVariant.installer_type ? <span className="mini-tag mini-tag--mono">.{activeVariant.installer_type}</span> : null}
                        {activeVariant.min_os ? <span className="mini-tag">{platformLabel(activeVariant.platform)} {activeVariant.min_os}+</span> : null}
                        {!activeVariant.arch && !activeVariant.installer_type && !activeVariant.min_os ? (
                          <span className="mini-tag">{platformLabel(activeVariant.platform)}</span>
                        ) : null}
                      </>
                    )}
                    {activeVariant.identifier ? <code className="variant-id-code">{activeVariant.identifier}</code> : null}
                    <StatusPill tone={activeVariant.published ? 'ready' : 'muted'} label={activeVariant.published ? t('workbench.variantOnline') : t('workbench.variantOffline')} />
                  </div>

                  <div className="variant-bar-right">
                    {canSign ? (
                      <button type="button" className="btn btn--soft btn--xs" onClick={() => setModal({ kind: 'signing', variant: activeVariant })}>
                        <Icon name="shield" size={14} />
                        <span>
                          {activeSigning?.enabled
                            ? (activeSigning.default ? t('workbench.autoSignDefault') : t('workbench.autoSignOn'))
                            : t('workbench.autoSign')}
                        </span>
                      </button>
                    ) : null}
                    <button type="button" className="btn btn--outline btn--xs" onClick={() => setModal({ kind: 'variant', variant: activeVariant })}>
                      <Icon name="edit" size={14} />
                      <span>{t('common.edit')}</span>
                    </button>
                    <button
                      type="button"
                      className="btn btn--outline btn--xs"
                      onClick={() => runAction(() => updateVariant(activeVariant.id, { published: !activeVariant.published }).then(() => {}), activeVariant.published ? t('workbench.variantUnpublishedToast') : t('workbench.variantPublishedToast'))}
                    >
                      {activeVariant.published ? t('workbench.unpublishVariant') : t('workbench.publishVariant')}
                    </button>
                    <button
                      type="button"
                      className="btn btn--ghost btn--xs btn--danger-text"
                      onClick={() =>
                        confirmRemove(
                          t('workbench.deletePlatformTitle'),
                          t('workbench.deletePlatformMsg', {
                            platform: platformLabel(activeVariant.platform),
                            arch: activeVariant.arch ? ` (${activeVariant.arch})` : '',
                          }),
                          t('workbench.deletePlatformConfirm'),
                          () => deleteVariant(activeVariant.id).then(() => {}),
                          t('workbench.deletePlatformDone'),
                        )
                      }
                    >
                      {t('common.delete')}
                    </button>
                  </div>
                </div>
              ) : null}

              {publishing && activeVariant ? null : releaseRows.length === 0 ? (
                <div className="wb-empty-inset">
                  <EmptyState
                    icon="upload"
                    title={t('workbench.noReleaseTitle', { platform: platformLabel(activePlatform) })}
                    description={t('workbench.noReleaseDesc')}
                    action={
                      <button type="button" className="btn btn--primary" onClick={() => setPublishing(true)}>
                        <Icon name="upload" size={14} />
                        <span>{t('workbench.publishFirst')}</span>
                      </button>
                    }
                  />
                </div>
              ) : (
                <div>
                  {releaseRows.map(({ release, variant }, idx) => {
                    const expired = isProfileExpired(release.provisioning_profile)
                    const prof = release.provisioning_profile
                    const expanded = expandedRelease === release.id
                    const pinnedUrl = `${installUrl}?r=${encodeURIComponent(release.id)}`
                    const rowBtnVariant = expanded ? 'outline' : 'ghost'
                    return (
                      <div className={joinClasses('release-item', expanded && 'release-item--open')} key={release.id}>
                        <div className="release-row">
                          <button
                            type="button"
                            className="release-main-btn"
                            onClick={() => setExpandedRelease(expanded ? '' : release.id)}
                            aria-expanded={expanded}
                          >
                            <span className={joinClasses('release-chevron', expanded && 'release-chevron--open')}>
                              <Icon name="chevron-right" size={14} />
                            </span>
                            <div className="release-main-copy">
                              <div className="release-title-line">
                                <span className="release-title">{release.version}</span>
                                {release.build ? <span className="release-build">Build {release.build}</span> : null}
                                {idx === 0 ? <span className="mini-tag mini-tag--ready">{t('workbench.latestTag')}</span> : null}
                                {release.channel ? <span className="mini-tag mini-tag--signal">{release.channel}</span> : null}
                                {activeVariants.length > 1 && variant.arch ? <span className="mini-tag mini-tag--mono">{variant.arch}</span> : null}
                                {release.lan_only ? <span className="mini-tag mini-tag--warn">{t('workbench.lanSyncTag')}</span> : null}
                                {expired ? (
                                  <span className="mini-tag mini-tag--danger">{t('workbench.profileExpiredTag')}</span>
                                ) : prof ? (
                                  <span className="mini-tag">
                                    {prof.provisions_all_devices ? t('workbench.enterpriseSign') : t('workbench.adhocDevices', { count: prof.device_count ?? prof.provisioned_devices?.length ?? 0 })}
                                  </span>
                                ) : null}
                              </div>
                              <div className="release-sub-line">
                                <span className="release-note">{firstLine(release.changelog) || release.file_name || t('workbench.noChangelog')}</span>
                                {release.size_bytes ? <span className="release-meta-chip">{formatBytes(release.size_bytes)}</span> : null}
                                {release.min_os ? <span className="release-meta-chip">{parsedMinOSLabel(release.min_os)}+</span> : null}
                              </div>
                            </div>
                          </button>

                          <div className="release-tail">
                            <div className="release-metrics">
                              <span className="release-dl">{t('library.downloadsSuffix', { count: (release.download_count || 0).toLocaleString() as unknown as number })}</span>
                              <time className="release-time" dateTime={release.created_at}>{formatDateTime(release.created_at)}</time>
                            </div>
                            <div className="release-actions">
                              <CopyButton value={pinnedUrl} label={t('workbench.pinnedLink')} copiedLabel={t('common.copied')} variant={rowBtnVariant} size="xs" />
                              <button type="button" className={joinClasses('btn btn--xs', `btn--${rowBtnVariant}`)} onClick={() => setModal({ kind: 'editRelease', release })}>
                                <Icon name="edit" size={14} />
                                <span>{t('common.edit')}</span>
                              </button>
                              {variant.platform === 'ios' ? (
                                <Tooltip content={t('workbench.resignTooltip')}>
                                  <button
                                    type="button"
                                    className={joinClasses('btn btn--xs', `btn--${rowBtnVariant}`)}
                                    onClick={() => setModal({ kind: 'resign', release, variant })}
                                  >
                                    <Icon name="refresh" size={14} />
                                    <span>{t('workbench.resignBtn')}</span>
                                  </button>
                                </Tooltip>
                              ) : null}
                              <button
                                type="button"
                                className="btn btn--ghost btn--xs btn--danger-text"
                                onClick={() =>
                                  confirmRemove(
                                    t('workbench.deleteReleaseTitle'),
                                    t('workbench.deleteReleaseMsg', { label: releaseLabel(release.version, release.build) }),
                                    t('workbench.deleteReleaseConfirm'),
                                    () => deleteRelease(release.id).then(() => {}),
                                    t('workbench.deleteReleaseDone'),
                                  )
                                }
                              >
                                {t('common.delete')}
                              </button>
                            </div>
                          </div>
                        </div>

                        {expanded ? (
                          <div className="release-drawer">
                            <div className="release-drawer-grid">
                              <div>
                                <div className="drawer-label">{t('workbench.changelogLabel')}</div>
                                {release.changelog?.trim() ? (
                                  <pre className="drawer-changelog">{release.changelog.trim()}</pre>
                                ) : (
                                  <p className="hint-line">{t('workbench.changelogEmpty')}</p>
                                )}
                              </div>
                              <div className="drawer-kv-list">
                                <div className="drawer-kv">
                                  <span>{t('workbench.buildId')}</span>
                                  <span className="drawer-kv-val">
                                    <code>{release.id}</code>
                                    <CopyButton value={release.id} label={t('common.copy')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
                                  </span>
                                </div>
                                {release.file_name ? (
                                  <div className="drawer-kv">
                                    <span>{t('workbench.packageFile')}</span>
                                    <code className="drawer-kv-val">{release.file_name}</code>
                                  </div>
                                ) : null}
                                {release.sha256 ? (
                                  <div className="drawer-kv">
                                    <span>{t('workbench.sha256Label')}</span>
                                    <span className="drawer-kv-val">
                                      <code title={release.sha256}>{release.sha256.slice(0, 16)}…</code>
                                      <CopyButton value={release.sha256} label={t('common.copy')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
                                    </span>
                                  </div>
                                ) : null}
                                {prof ? (
                                  <>
                                    <div className="drawer-kv">
                                      <span>{t('workbench.signingTeam')}</span>
                                      <span>{prof.team_name} ({prof.team_id})</span>
                                    </div>
                                    <div className="drawer-kv">
                                      <span>{t('workbench.profileExpiry')}</span>
                                      <span className={expired ? 'text-danger' : 'text-ready'}>{formatShortDate(prof.expiration_date)} ({formatDateTime(prof.expiration_date)})</span>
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
            </section>

            {publishing && activeVariant ? (
              <PublishPanel
                key={`${activeVariant.id}-${publishing}`}
                product={product}
                iconCacheKey={iconCacheKey}
                variants={activeVariants}
                initialVariant={activeVariant}
                onCancel={() => setPublishing(false)}
                onPublished={async () => { setIconRev((n) => n + 1); await load(); onChanged() }}
              />
            ) : null}
          </div>
        )
      ) : tab === 'distribution' ? (
        <DistributionTab product={product} installUrl={installUrl} onChanged={async () => { await load(); onChanged() }} />
      ) : (
        <ProductSettingsTab
          product={product}
          iconCacheKey={iconCacheKey}
          usage={detail.usage}
          onSaved={async () => { await load(); onChanged() }}
          onIconChanged={async () => { setIconRev((n) => n + 1); await load(); onChanged() }}
          onDeleted={() => { onChanged(); navigate('/products') }}
        />
      )}

      {qrOpen ? (
        <Modal title={t('workbench.qrModalTitle', { name: product.name })} subtitle={t('workbench.qrModalSub')} onClose={() => setQrOpen(false)}>
          <div className="qr-modal-body">
            <QrCodeImage value={installUrl} size={196} alt={t('library.qrImgAlt', { name: product.name })} />
            <code className="url-code">{installUrl}</code>
            <div className="row-actions row-actions--center">
              <CopyButton value={installUrl} label={t('library.copyLink')} copiedLabel={t('common.copied')} variant="primary" size="md" />
              <a className="btn btn--soft btn--md" href={installUrl} target="_blank" rel="noreferrer">
                <span>{t('workbench.openInstallPage')}</span>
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
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const [publishing, setPublishing] = useState(false)

  const [mode, setMode] = useState<AccessMode>(product.access_mode || 'public')
  const [password, setPassword] = useState('')
  const [links, setLinks] = useState<ShareLink[] | null>(null)
  const [days, setDays] = useState(7)
  const [label, setLabel] = useState('')
  const [accessBusy, setAccessBusy] = useState(false)
  const [accessError, setAccessError] = useState('')

  const [webhook, setWebhook] = useState<ProductWebhook | null>(null)
  const [whForm, setWhForm] = useState({ kind: 'dingtalk' as WebhookKind, url: '', secret: '' })
  const [whBusy, setWhBusy] = useState(false)
  const [whError, setWhError] = useState('')

  const accessLabels: Record<AccessMode, string> = {
    public: t('workbench.accessPublic'),
    password: t('workbench.accessPassword'),
    link: t('workbench.accessLink'),
  }
  const accessHints: Record<AccessMode, string> = {
    public: t('workbench.accessHintPublic'),
    password: t('workbench.accessHintPassword'),
    link: t('workbench.accessHintLink'),
  }
  const webhookHints: Record<WebhookKind, string> = {
    dingtalk: t('workbench.webhookHintDingtalk'),
    json: t('workbench.webhookHintJson'),
  }

  useEffect(() => { setMode(product.access_mode || 'public') }, [product.access_mode])

  const loadLinks = useCallback(
    () => listShareLinks(product.id).then(setLinks).catch((e: unknown) => setAccessError(e instanceof Error ? e.message : t('common.loadFailed'))),
    [product.id, t],
  )
  useEffect(() => { void loadLinks() }, [loadLinks])

  useEffect(() => {
    getProductWebhook(product.id)
      .then((w) => { setWebhook(w); if (w.kind) setWhForm((c) => ({ ...c, kind: w.kind as WebhookKind })) })
      .catch((e: unknown) => setWhError(e instanceof Error ? e.message : t('common.loadFailed')))
  }, [product.id, t])

  async function togglePublished(next: boolean) {
    setPublishing(true)
    try {
      await updateProduct(product.id, { published: next })
      await onChanged()
      notify(next ? t('workbench.productPublishedToast') : t('workbench.productUnpublishedToast'), 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : t('common.actionFailed'), 'danger')
    } finally {
      setPublishing(false)
    }
  }

  async function saveAccess(e: FormEvent) {
    e.preventDefault()
    if (mode === 'password' && !product.password_set && !password) { setAccessError(t('workbench.errPasswordRequired')); return }
    setAccessBusy(true); setAccessError('')
    try {
      await updateProduct(product.id, { access_mode: mode, ...(password ? { password } : {}) })
      setPassword('')
      notify(t('workbench.accessSavedToast'), 'success')
      await onChanged()
    } catch (err) {
      setAccessError(err instanceof Error ? err.message : t('common.saveFailed'))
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
      notify(await copyText(link.url) ? t('workbench.shareCreatedCopied') : t('workbench.shareCreated'), 'success')
    } catch (err) {
      setAccessError(err instanceof Error ? err.message : t('workbench.shareCreateFailed'))
    } finally {
      setAccessBusy(false)
    }
  }

  async function revokeLink(l: ShareLink) {
    if (!await confirm({ title: t('workbench.revokeShareTitle'), message: t('workbench.revokeShareMsg'), confirmText: t('workbench.revokeBtn'), danger: true })) return
    setAccessBusy(true)
    try {
      await deleteShareLink(product.id, l.id)
      await loadLinks()
      notify(t('workbench.revokeShareDone'), 'success')
    } catch (err) {
      notify(err instanceof Error ? err.message : t('common.actionFailed'), 'danger')
    } finally {
      setAccessBusy(false)
    }
  }

  const whConfigured = Boolean(webhook?.configured)
  async function saveWebhook(e: FormEvent) {
    e.preventDefault()
    if (!whConfigured && !whForm.url.trim()) { setWhError(t('workbench.errWebhookUrl')); return }
    setWhBusy(true); setWhError('')
    try {
      setWebhook(await saveProductWebhook(product.id, { kind: whForm.kind, url: whForm.url.trim() || undefined, secret: whForm.secret.trim() || undefined }))
      setWhForm((c) => ({ ...c, url: '', secret: '' }))
      notify(t('workbench.webhookSavedToast'), 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setWhBusy(false)
    }
  }

  async function removeWebhook() {
    if (!await confirm({ title: t('workbench.deleteWebhookTitle'), message: t('workbench.deleteWebhookMsg'), confirmText: t('common.delete'), danger: true })) return
    setWhBusy(true)
    try {
      setWebhook(await deleteProductWebhook(product.id))
      setWhForm({ kind: 'dingtalk', url: '', secret: '' })
      notify(t('workbench.deleteWebhookDone'), 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : t('common.deleteFailed'))
    } finally {
      setWhBusy(false)
    }
  }

  async function testWebhook() {
    setWhBusy(true); setWhError('')
    try {
      await testProductWebhook(product.id)
      notify(t('workbench.testWebhookSent'), 'success')
    } catch (err) {
      setWhError(err instanceof Error ? err.message : t('workbench.testWebhookFailed'))
    } finally {
      setWhBusy(false)
    }
  }

  return (
    <div className="bento-2">
      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">{t('workbench.distEntryTitle')}</h2>
            <p className="panel-desc">{t('workbench.distEntryDesc')}</p>
          </div>
          <StatusPill tone={product.published ? 'ready' : 'muted'} label={product.published ? t('workbench.published') : t('workbench.unpublished')} />
        </div>

        <Switch
          checked={product.published}
          disabled={publishing}
          onChange={(next) => void togglePublished(next)}
          label={t('workbench.publicSwitchLabel')}
          description={t('workbench.publicSwitchDesc')}
        />

        <div className="install-entry-card">
          <QrCodeImage value={installUrl} size={132} alt={t('library.qrImgAlt', { name: product.name })} />
          <div className="install-entry-copy">
            <span className="drawer-label">{t('workbench.publicUrlLabel')}</span>
            <ClickToCopyUrl value={installUrl} onFailed={() => notify(t('common.copyFailed'), 'danger')} />
            <div className="row-actions">
              <a className="btn btn--outline btn--sm" href={installUrl} target="_blank" rel="noreferrer">
                <span>{t('workbench.previewBtn')}</span>
                <Icon name="external" size={14} />
              </a>
            </div>
          </div>
        </div>
      </section>

      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">{t('workbench.accessTitle')}</h2>
            <p className="panel-desc">{t('workbench.accessDesc')}</p>
          </div>
        </div>

        <form className="form-stack" onSubmit={saveAccess}>
          <SegmentedControl<AccessMode>
            ariaLabel={t('workbench.accessModeAria')}
            value={mode}
            onChange={setMode}
            options={(['public', 'password', 'link'] as AccessMode[]).map((m) => ({ value: m, label: accessLabels[m] }))}
          />
          <div className="callout callout--info callout--compact">{accessHints[mode]}</div>
          {mode === 'password' ? (
            <Field label={t('workbench.accessPasswordLabel')}>
              <input
                className="input"
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={product.password_set ? t('workbench.accessPasswordKeep') : t('workbench.accessPasswordPlaceholder')}
                autoComplete="new-password"
                maxLength={128}
              />
            </Field>
          ) : null}
          <div>
            <button type="submit" className="btn btn--primary btn--sm" disabled={accessBusy}>
              {accessBusy ? t('common.saving') : t('workbench.saveAccessBtn')}
            </button>
          </div>
        </form>

        <div className="divider-line" />

        <div className="form-stack form-stack--tight">
          <div className="subhead-row">
            <h3 className="subhead-title">{t('workbench.shareLinksTitle')}</h3>
            <span className="muted-text">{links ? t('workbench.shareLinksCount', { count: links.length }) : ''}</span>
          </div>
          <div className="share-create">
            <SelectField
              compact
              value={String(days)}
              onChange={(v) => setDays(Number(v))}
              options={SHARE_DAYS.map((d) => ({ value: String(d), label: t('workbench.shareDaysOption', { days: d }) }))}
              ariaLabel={t('workbench.shareDaysAria')}
            />
            <input
              className="input input--compact share-label"
              value={label}
              onChange={(e) => setLabel(e.target.value)}
              placeholder={t('workbench.shareLabelPlaceholder')}
              maxLength={128}
              aria-label={t('workbench.shareLabelAria')}
            />
            <button type="button" className="btn btn--outline btn--sm" disabled={accessBusy} onClick={() => void createLink()}>
              <Icon name="link" size={14} />
              <span>{t('workbench.createShareLinkBtn')}</span>
            </button>
          </div>

          {links === null ? (
            <p className="hint-line">{t('workbench.loadingShareLinks')}</p>
          ) : links.length === 0 ? (
            <p className="hint-line">{t('workbench.noShareLinks')}</p>
          ) : (
            <div className="compact-list">
              {links.map((l) => (
                <div className="compact-row" key={l.id}>
                  <div className="compact-row-main">
                    <span className="compact-row-title">{l.label || t('workbench.untitledShareLink')}</span>
                    <span className={joinClasses('compact-row-sub', l.expired && 'text-danger')}>
                      {l.expired ? t('workbench.expiredAt', { time: formatDateTime(l.expires_at) }) : t('workbench.validUntil', { time: formatDateTime(l.expires_at) })}
                    </span>
                  </div>
                  <div className="row-actions">
                    {!l.expired ? <CopyButton value={l.url} label={t('common.copy')} copiedLabel={t('common.copied')} variant="ghost" size="xs" /> : null}
                    <button type="button" className="btn btn--ghost btn--xs btn--danger-text" disabled={accessBusy} onClick={() => void revokeLink(l)}>
                      {l.expired ? t('common.delete') : t('workbench.revokeBtn')}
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
            <h2 className="panel-title">{t('workbench.webhookTitle')}</h2>
            <p className="panel-desc">{t('workbench.webhookDesc')}</p>
          </div>
          <StatusPill tone={whConfigured ? 'ready' : 'muted'} label={whConfigured ? t('workbench.webhookConfigured', { host: webhook?.host }) : t('workbench.webhookNotConfigured')} />
        </div>

        <form className="form-stack" onSubmit={saveWebhook}>
          <SegmentedControl<WebhookKind>
            ariaLabel={t('workbench.webhookKindAria')}
            value={whForm.kind}
            onChange={(kind) => setWhForm((c) => ({ ...c, kind }))}
            options={[
              { value: 'dingtalk', label: t('workbench.webhookKindDingtalk') },
              { value: 'json', label: t('workbench.webhookKindJson') },
            ]}
          />
          <p className="hint-line">{webhookHints[whForm.kind]}</p>
          <div className="field-row">
            <Field label={t('workbench.webhookUrlLabel')}>
              <input
                className="input"
                value={whForm.url}
                onChange={(e) => setWhForm((c) => ({ ...c, url: e.target.value }))}
                placeholder={whConfigured ? t('workbench.webhookUrlKeep', { host: webhook?.host }) : 'https://oapi.dingtalk.com/robot/send?access_token=…'}
                autoComplete="off"
              />
            </Field>
            <Field label={whForm.kind === 'dingtalk' ? t('workbench.webhookSecretDingtalk') : t('workbench.webhookSecretJson')}>
              <input
                className="input"
                type="password"
                value={whForm.secret}
                onChange={(e) => setWhForm((c) => ({ ...c, secret: e.target.value }))}
                placeholder={webhook?.secret_set ? t('workbench.webhookSecretKeep') : whForm.kind === 'dingtalk' ? 'SEC…' : t('workbench.webhookSecretNone')}
                autoComplete="new-password"
              />
            </Field>
          </div>
          {whError ? <p className="form-error" role="alert">{whError}</p> : null}
          <div className="row-actions">
            <button type="submit" className="btn btn--primary btn--sm" disabled={whBusy}>{whBusy ? t('common.saving') : t('workbench.saveWebhookBtn')}</button>
            {whConfigured ? (
              <>
                <button type="button" className="btn btn--outline btn--sm" disabled={whBusy} onClick={() => void testWebhook()}>
                  <Icon name="bell" size={14} />
                  <span>{t('workbench.testWebhookBtn')}</span>
                </button>
                <button type="button" className="btn btn--ghost btn--sm btn--danger-text" disabled={whBusy} onClick={() => void removeWebhook()}>{t('workbench.deleteWebhookBtn')}</button>
              </>
            ) : null}
          </div>
        </form>
      </section>
    </div>
  )
}

function ProductSettingsTab({
  product, iconCacheKey, usage, onSaved, onIconChanged, onDeleted,
}: {
  product: ProductDetail['product']
  iconCacheKey: string
  usage?: { size_bytes: number; release_count: number }
  onSaved: () => Promise<void>
  onIconChanged: () => Promise<void>
  onDeleted: () => void
}) {
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const [f, setF] = useState({
    name: product.name,
    slug: product.slug,
    description: product.description || '',
    retain: String(product.retain_releases ?? 0),
  })
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const [iconBusy, setIconBusy] = useState<'upload' | 'refresh' | null>(null)
  const iconInputRef = useRef<HTMLInputElement>(null)
  const hasReleases = Boolean(usage && usage.release_count > 0)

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
    if (!f.name.trim()) { setError(t('createProduct.errNameRequired')); return }
    const retain = Number(f.retain.trim() || '0')
    if (!Number.isInteger(retain) || retain < 0 || retain > 1000) { setError(t('workbench.errRetainRange')); return }
    setSaving(true); setError('')
    try {
      await updateProduct(product.id, {
        name: f.name.trim(),
        slug: f.slug.trim(),
        description: f.description.trim(),
        retain_releases: retain,
      })
      notify(t('workbench.settingsSavedToast'), 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  async function remove() {
    const ok = await confirm({
      title: t('workbench.deleteProductTitle', { name: product.name }),
      message: t('workbench.deleteProductMsg'),
      confirmText: t('workbench.deleteProductConfirm'),
      danger: true,
    })
    if (!ok) return
    try {
      await deleteProduct(product.id)
      notify(t('workbench.deleteProductDone'), 'success')
      onDeleted()
    } catch (err) {
      notify(err instanceof Error ? err.message : t('common.deleteFailed'), 'danger')
    }
  }

  async function handleUploadIcon(file: File | null) {
    if (!file) return
    if (file.size > 5 * 1024 * 1024) {
      notify(t('workbench.iconTooLarge'), 'danger')
      return
    }
    setIconBusy('upload')
    try {
      const res = await uploadProductIcon(product.id, file)
      const dims = res.width && res.height ? ` (${res.width}×${res.height})` : ''
      notify(t('workbench.iconUploadedToast', { dims }), 'success')
      await onIconChanged()
    } catch (err) {
      notify(err instanceof Error ? err.message : t('common.actionFailed'), 'danger')
    } finally {
      setIconBusy(null)
      if (iconInputRef.current) iconInputRef.current.value = ''
    }
  }

  async function handleRefreshIcon() {
    setIconBusy('refresh')
    try {
      const res = await refreshProductIcon(product.id)
      const label = res.version ? releaseLabel(res.version, res.build) : ''
      const dims = res.width && res.height ? ` (${res.width}×${res.height})` : ''
      notify(
        label
          ? t('workbench.iconRefreshedFromToast', { label, dims })
          : t('workbench.iconRefreshedToast', { dims }),
        'success',
      )
      await onIconChanged()
    } catch (err) {
      notify(err instanceof Error ? err.message : t('common.actionFailed'), 'danger')
    } finally {
      setIconBusy(null)
    }
  }

  return (
    <div className="settings-stack">
      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">{t('workbench.settingsIconTitle')}</h2>
            <p className="panel-desc">{t('workbench.settingsIconDesc')}</p>
          </div>
          {product.icon_url ? (
            <StatusPill
              tone={product.icon_custom ? 'signal' : 'ready'}
              label={product.icon_custom ? t('workbench.iconSourceCustom') : t('workbench.iconSourceAuto')}
            />
          ) : null}
        </div>
        <div className="icon-editor-row">
          <ProductIcon src={product.icon_url} cacheKey={iconCacheKey} name={product.name} className="prod-icon prod-icon--xl" />
          <div className="icon-editor-body">
            <p className="hint-line">
              {product.icon_custom ? t('workbench.iconHintCustom') : t('workbench.iconHintAuto')}
            </p>
            <div className="row-actions">
              <input
                ref={iconInputRef}
                type="file"
                accept="image/png,image/jpeg,image/webp,image/gif"
                className="visually-hidden"
                onChange={(e) => void handleUploadIcon(e.target.files?.[0] || null)}
              />
              <button
                type="button"
                className="btn btn--outline btn--sm"
                disabled={iconBusy !== null}
                onClick={() => iconInputRef.current?.click()}
              >
                <Icon name="upload" size={14} />
                <span>{iconBusy === 'upload' ? t('workbench.iconUploading') : t('workbench.iconUploadBtn')}</span>
              </button>
              <button
                type="button"
                className="btn btn--ghost btn--sm"
                disabled={!hasReleases || iconBusy !== null}
                onClick={() => void handleRefreshIcon()}
              >
                <Icon name="refresh" size={14} />
                <span>{iconBusy === 'refresh' ? t('workbench.iconRefreshing') : t('workbench.iconRefreshBtn')}</span>
              </button>
            </div>
          </div>
        </div>
      </section>

      <section className="panel-card">
        <div className="panel-head">
          <div>
            <h2 className="panel-title">{t('workbench.settingsBasicTitle')}</h2>
            <p className="panel-desc">
              {usage ? t('workbench.settingsUsageDesc', { size: formatBytes(usage.size_bytes) || '0 B', count: usage.release_count }) : t('workbench.settingsBasicDesc')}
            </p>
          </div>
        </div>
        <form className="form-stack" onSubmit={submit}>
          <div className="field-row">
            <Field label={t('createProduct.nameLabel')}>
              <input className="input" value={f.name} onChange={(e) => setF({ ...f, name: e.target.value })} />
            </Field>
            <Field label={t('workbench.slugLabel')} hint={t('workbench.slugHint', { slug: f.slug || 'slug' })}>
              <input className="input input--mono" value={f.slug} onChange={(e) => setF({ ...f, slug: e.target.value })} />
            </Field>
          </div>
          <Field label={t('workbench.descLabel')}>
            <textarea className="input textarea" value={f.description} onChange={(e) => setF({ ...f, description: e.target.value })} rows={3} placeholder={t('workbench.descPlaceholder')} />
          </Field>
          <Field label={t('workbench.retainFieldLabel')} hint={t('workbench.retainFieldHint')}>
            <input className="input" style={{ maxWidth: 220 }} type="number" min={0} max={1000} value={f.retain} onChange={(e) => setF({ ...f, retain: e.target.value })} />
          </Field>
          {error ? <p className="form-error" role="alert">{error}</p> : null}
          <div className="row-actions">
            <button type="submit" className="btn btn--primary" disabled={saving}>{saving ? t('common.saving') : t('common.saveChanges')}</button>
          </div>
        </form>
      </section>

      <section className="panel-card panel-card--danger">
        <div className="panel-head">
          <div>
            <h2 className="panel-title text-danger">{t('workbench.dangerTitle')}</h2>
            <p className="panel-desc">{t('workbench.dangerDesc')}</p>
          </div>
          <button type="button" className="btn btn--danger btn--sm" onClick={() => void remove()}>
            <Icon name="trash" size={14} />
            <span>{t('workbench.deleteProductBtn')}</span>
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
  const { t } = useTranslation()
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
      notify(t('workbench.releaseUpdatedToast'), 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const channelOptions = withCurrentOption(
    RELEASE_CHANNEL_KEYS.map((k) => ({
      value: k,
      label: k === '' ? t('workbench.channelNone') : t(`workbench.channel_${k}` as never),
    })),
    channel,
  )

  return (
    <Modal title={t('workbench.editReleaseTitle', { label: releaseLabel(release.version, release.build) })} subtitle={t('workbench.editReleaseSub')} onClose={() => { if (!saving) onClose() }} size="wide">
      <form className="form-stack" onSubmit={submit}>
        <div className="field-row">
          <div className="field">
            <span className="field-label-text">{t('workbench.channelLabel')}</span>
            <SelectField
              value={channel}
              onChange={setChannel}
              options={channelOptions}
              disabled={saving}
              ariaLabel={t('workbench.channelLabel')}
            />
          </div>
          <Field label={t('workbench.minOSLabel')}>
            <input className="input" value={minOS} onChange={(e) => setMinOS(e.target.value)} placeholder={t('workbench.minOSPlaceholder')} disabled={saving} />
          </Field>
        </div>
        <Field label={t('workbench.changelogLabel')}>
          <textarea className="input textarea" value={changelog} onChange={(e) => setChangelog(e.target.value)} rows={6} placeholder={t('workbench.changelogPlaceholder')} disabled={saving} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--outline btn--sm" onClick={onClose} disabled={saving}>{t('common.cancel')}</button>
          <button type="submit" className="btn btn--primary btn--sm" disabled={saving}>{saving ? t('common.saving') : t('common.saveChanges')}</button>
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
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [noLANCache, setNoLANCache] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit() {
    setBusy(true); setError('')
    try {
      const res = await resignRelease(release.id, noLANCache ? { no_lan_cache: true } : undefined)
      const via = res.via === 'lan_cache' ? t('workbench.resignViaLan') : t('workbench.resignViaServer')
      notify(t('workbench.resignQueuedToast', { label: releaseLabel(release.version, release.build), via }), 'success')
      await onQueued()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('workbench.resignFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={t('workbench.resignTitle', { label: releaseLabel(release.version, release.build) })} subtitle={t('workbench.resignSub')} onClose={() => { if (!busy) onClose() }}>
      <div className="form-stack">
        {release.provisioning_profile ? (
          <div className="callout callout--info callout--compact">
            <Icon name="info" size={14} />
            <span>
              {t('workbench.resignCurrentProfile', {
                count: release.provisioning_profile.device_count ?? release.provisioning_profile.provisioned_devices?.length ?? 0,
                date: formatShortDate(release.provisioning_profile.expiration_date),
              })}
            </span>
          </div>
        ) : null}
        <Switch
          checked={noLANCache}
          disabled={busy}
          onChange={setNoLANCache}
          label={t('workbench.resignSkipLanLabel')}
          description={t('workbench.resignSkipLanDesc')}
        />
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--outline btn--sm" onClick={onClose} disabled={busy}>{t('common.cancel')}</button>
          <button type="button" className="btn btn--primary btn--sm" onClick={() => void submit()} disabled={busy}>
            <Icon name="refresh" size={14} />
            <span>{busy ? t('workbench.resignSubmitting') : t('workbench.resignNow')}</span>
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
  const { t } = useTranslation()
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
      notify(variant ? t('workbench.variantUpdatedToast') : t('workbench.variantAddedToast'), 'success')
      await onSaved(res.variant)
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const archOptions = withCurrentOption(PLATFORM_ARCH_OPTIONS[f.platform], f.arch)
  const installerOptions = withCurrentOption(
    PLATFORM_INSTALLER_OPTIONS[f.platform],
    f.installer.replace(/^\./, ''),
    (v) => `.${v}`,
  )

  return (
    <Modal title={variant ? t('workbench.editVariantTitle') : t('workbench.addVariantTitle')} onClose={() => { if (!saving) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <div className="field">
          <span className="field-label-text">{t('workbench.targetPlatformLabel')}</span>
          <SelectField
            value={f.platform}
            onChange={(v) => changePlatform(v as Platform)}
            disabled={Boolean(variant)}
            options={PLATFORMS.map((p) => ({ value: p, label: platformLabel(p) }))}
            ariaLabel={t('workbench.targetPlatformLabel')}
          />
        </div>
        <div className="field-row">
          <div className="field">
            <span className="field-label-text">{t('workbench.archLabel')}</span>
            <SelectField
              value={f.arch}
              onChange={(arch) => setF({ ...f, arch })}
              options={archOptions}
              disabled={saving}
              ariaLabel={t('workbench.archLabel')}
            />
          </div>
          <div className="field">
            <span className="field-label-text">{t('workbench.installerLabel')}</span>
            <SelectField
              value={f.installer.replace(/^\./, '')}
              onChange={(installer) => setF({ ...f, installer })}
              options={installerOptions}
              disabled={saving}
              ariaLabel={t('workbench.installerLabel')}
            />
          </div>
        </div>
        <div className="field-row">
          <Field label={t('workbench.minOSFieldLabel')}><input className="input" value={f.minOS} onChange={(e) => setF({ ...f, minOS: e.target.value })} placeholder="17.0" /></Field>
          <Field label={t('workbench.sortOrderLabel')}><input className="input" type="number" value={f.sortOrder} onChange={(e) => setF({ ...f, sortOrder: e.target.value })} /></Field>
        </div>
        <Field label={t('workbench.displayNameLabel')}><input className="input" value={f.displayName} onChange={(e) => setF({ ...f, displayName: e.target.value })} placeholder={t('workbench.displayNamePlaceholder')} /></Field>
        <Field label={t('workbench.identifierLabel')}><input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" /></Field>
        <Switch checked={f.published} onChange={(published) => setF({ ...f, published })} label={t('workbench.publishVariantLabel')} description={t('workbench.publishVariantDesc')} />
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--outline btn--sm" onClick={onClose} disabled={saving}>{t('common.cancel')}</button>
          <button type="submit" className="btn btn--primary btn--sm" disabled={saving}>{saving ? t('common.saving') : variant ? t('common.saveChanges') : t('workbench.addPlatform')}</button>
        </div>
      </form>
    </Modal>
  )
}

function PublishPanel({
  product, iconCacheKey, variants, initialVariant, onCancel, onPublished,
}: {
  product: ProductDetail['product']
  iconCacheKey: string
  variants: AdminVariant[]
  initialVariant: AdminVariant
  onCancel: () => void
  onPublished: () => Promise<void>
}) {
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [variantID, setVariantID] = useState(initialVariant.id)
  const [file, setFile] = useState<File | null>(null)
  const [version, setVersion] = useState('')
  const [build, setBuild] = useState('')
  const [channel, setChannel] = useState('')
  const [changelog, setChangelog] = useState('')
  const [updateIcon, setUpdateIcon] = useState(false)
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
      if (det) setParseNote(t('workbench.parsedNote', { id: det, minOS: minOS ? t('workbench.parsedMinOSSuffix', { minOS }) : '' }))
    } catch {
      setParseNote(t('workbench.parseFallback'))
    } finally {
      setParsing(false)
    }
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!file) { setError(t('workbench.errSelectFile')); return }
    if (!version.trim()) { setError(t('workbench.errVersionRequired')); return }
    setError(''); setProgress(0)
    const form = new FormData()
    form.append('variant_id', variant.id)
    form.append('app_file', file)
    form.append('version', version.trim())
    if (build.trim()) form.append('build', build.trim())
    if (channel.trim()) form.append('channel', channel.trim())
    if (changelog.trim()) form.append('changelog', changelog.trim())
    if (updateIcon) form.append('update_icon', 'true')
    try {
      const res = await uploadRelease(form, setProgress)
      setReceipt(res)
      setProgress(null)
      notify(t('workbench.publishedToast'), 'success')
      await onPublished()
    } catch (err) {
      setProgress(null)
      setError(err instanceof Error ? err.message : t('workbench.uploadFailedRetry'))
    }
  }

  const pinnedLink = receipt ? `${window.location.origin}/products/${product.slug}?r=${receipt.release.id}` : ''
  const displaySize = formatBytes(file?.size)
  const previewMetaParts = [version ? `v${version}` : t('workbench.previewVersionPlaceholder'), build ? `Build ${build}` : '', displaySize].filter(Boolean)

  return (
    <div className="pub-grid">
      <section className="panel-card">
        {receipt ? (
          <div className="receipt-card">
            <StatusPill tone="ready" label={t('workbench.publishSuccessBadge')} />
            <h2 className="receipt-title">{t('workbench.publishSuccessTitle', { label: releaseLabel(receipt.release.version, receipt.release.build) })}</h2>
            <div className="receipt-body">
              <QrCodeImage value={pinnedLink} size={136} alt={t('workbench.publishQrAlt')} />
              <div className="receipt-copy">
                <span className="drawer-label">{t('workbench.pinnedUrlLabel')}</span>
                <code className="url-code url-code--left">{pinnedLink}</code>
                <div className="row-actions">
                  <CopyButton value={pinnedLink} label={t('workbench.copyPinnedLink')} copiedLabel={t('common.copied')} variant="primary" size="md" />
                  <a className="btn btn--outline btn--md" href={pinnedLink} target="_blank" rel="noreferrer">
                    <span>{t('workbench.openInstallPage')}</span>
                    <Icon name="external" size={14} />
                  </a>
                  <button type="button" className="btn btn--ghost btn--md" onClick={onCancel}>{t('workbench.backToList')}</button>
                </div>
              </div>
            </div>
          </div>
        ) : progress !== null ? (
          <div className="upload-progress">
            <div className="upload-line">
              <span>{progress === 100 ? t('workbench.serverSigning') : t('workbench.uploadingFile', { name: file?.name })}</span>
              <span className="tabular upload-pct">{progress}%</span>
            </div>
            <div className="progress-track">
              <div className={joinClasses('progress-fill', progress === 100 && 'progress-fill--done')} style={{ width: `${progress}%` }} />
            </div>
            <p className="hint-line">{t('workbench.keepPageOpen')}</p>
          </div>
        ) : (
          <form className="form-stack" onSubmit={submit}>
            <div className="panel-head">
              <div>
                <h2 className="panel-title">{t('workbench.publishNew')}</h2>
                <p className="panel-desc">{t('workbench.publishDesc', { platform: platformLabel(platform) })}</p>
              </div>
            </div>
            {variants.length > 1 ? (
              <div className="field">
                <span className="field-label-text">{t('workbench.targetArchLabel')}</span>
                <SelectField
                  value={variantID}
                  onChange={setVariantID}
                  options={variants.map((v) => ({ value: v.id, label: variantOptLabel(v) }))}
                  ariaLabel={t('workbench.targetArchLabel')}
                />
              </div>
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
              <span className="drop-icon"><Icon name={file ? 'check' : 'upload'} size={16} /></span>
              <span className="drop-title">{file ? file.name : t('workbench.dropTitle')}</span>
              <span className="drop-meta">{file ? displaySize : t('workbench.dropSupport', { platform: platformLabel(platform), accept: accepting })}</span>
              <span className="drop-action">{file ? t('workbench.replaceFile') : t('workbench.browseFile')}</span>
            </label>
            {parsing ? <p className="hint-line">{t('workbench.parsingMeta')}</p> : null}
            {parseNote ? <div className="callout callout--info callout--compact"><Icon name="sparkles" size={14} /><span>{parseNote}</span></div> : null}
            <div className="field-row-3">
              <Field label={t('workbench.versionLabel')}><input className="input input--mono" value={version} onChange={(e) => setVersion(e.target.value)} placeholder="2.4.2" /></Field>
              <Field label={t('workbench.buildLabel')}><input className="input input--mono" value={build} onChange={(e) => setBuild(e.target.value)} placeholder="242" inputMode="numeric" /></Field>
              <div className="field">
                <span className="field-label-text">{t('workbench.channelLabel')}</span>
                <SelectField
                  value={channel}
                  onChange={setChannel}
                  options={RELEASE_CHANNEL_KEYS.map((k) => ({
                    value: k,
                    label: k === '' ? t('workbench.channelNone') : t(`workbench.channel_${k}` as never),
                  }))}
                  ariaLabel={t('workbench.channelLabel')}
                />
              </div>
            </div>
            <Field label={t('workbench.changelogLabel')}>
              <textarea className="input textarea" value={changelog} onChange={(e) => setChangelog(e.target.value)} rows={4} placeholder={t('workbench.changelogTextareaPlaceholder')} />
            </Field>
            <Switch
              checked={updateIcon}
              onChange={setUpdateIcon}
              label={t('workbench.updateIconLabel')}
              description={product.icon_custom ? t('workbench.updateIconDescCustom') : t('workbench.updateIconDescAuto')}
            />
            {error ? <p className="form-error" role="alert">{error}</p> : null}
            <div className="row-actions">
              <button type="submit" className="btn btn--primary" disabled={parsing}>
                <Icon name="upload" size={14} />
                <span>{t('workbench.publishNow')}</span>
              </button>
              <button type="button" className="btn btn--ghost" onClick={onCancel}>{t('common.cancel')}</button>
            </div>
          </form>
        )}
      </section>

      <aside className="pub-preview-wrap" aria-label={t('workbench.livePreviewAria')}>
        <div className="pub-preview-head">
          <span className="pub-preview-label">{t('workbench.livePreviewLabel')}</span>
        </div>
        <div className="pub-preview-phone">
          <ProductIcon src={product.icon_url} cacheKey={iconCacheKey} name={product.name} className="preview-icon" />
          <strong className="preview-name">{product.name}</strong>
          <span className="preview-meta">
            {previewMetaParts.map((part, idx) => <span key={idx}>{part}</span>)}
          </span>
          <div className="preview-notes-box">
            <span className="preview-notes-head">{t('workbench.changelogLabel')}</span>
            {changelog.trim() ? (
              <p className="preview-note">{firstLine(changelog)}</p>
            ) : (
              <p className="preview-note preview-note--empty">{t('workbench.previewNotesEmpty')}</p>
            )}
          </div>
          <span className="preview-cta">{platform === 'ios' ? t('workbench.previewCtaIOS') : t('workbench.previewCtaOther')}</span>
        </div>
      </aside>
    </div>
  )
}
