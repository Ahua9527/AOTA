import { memo, useCallback, useDeferredValue, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useFeedback } from '../components/Feedback'
import { Modal } from '../components/Modal'
import { Icon, PlatformIcon } from '../components/Icon'
import { PaginationBar } from '../components/PaginationBar'
import { CopyButton, EmptyState, ProductIcon, SpecularCard, StatusPill } from '../components/Primitives'
import { QrCodeImage } from '../components/QrCodeImage'
import { SegmentedControl } from '../components/SegmentedControl'
import { iosPlatformLabel, joinClasses, platformLabel, relativeDate } from '../lib/format'
import { navigate } from '../lib/router'
import type { AccessMode, ProductSummary } from '../types'

type Filter = 'all' | 'published' | 'draft'

const LIBRARY_PAGE_SIZE = 48

interface ProductCardProps {
  product: ProductSummary
  origin: string
  accessText: string
  onShowQr: (product: ProductSummary) => void
  onCopyFailed: () => void
}

const ProductCard = memo(function ProductCard({
  product: p, origin, accessText, onShowQr, onCopyFailed,
}: ProductCardProps) {
  const { t } = useTranslation()
  const installUrl = `${origin}/products/${p.slug}`

  return (
    <SpecularCard as="article" className="prod-card">
      <div className="prod-card-head">
        <a className="prod-identity" href={`#/products/${p.id}`}>
          <ProductIcon src={p.icon_url} cacheKey={p.updated_at} name={p.name} className="prod-icon" />
          <span className="prod-names">
            <span className="prod-name">{p.name}</span>
          </span>
        </a>
        <StatusPill tone={p.published ? 'ready' : 'muted'} label={p.published ? t('library.filterPublished') : t('library.filterDraft')} />
      </div>

      {p.description ? <p className="prod-desc">{p.description}</p> : null}

      <div className="prod-tags">
        {p.platforms?.length ? p.platforms.map((pl) => (
          <span className="plat-chip" key={pl}>
            <PlatformIcon platform={pl} size={14} />
            <span>{pl === 'ios' ? iosPlatformLabel(p.ios_device_family) : platformLabel(pl)}</span>
          </span>
        )) : <span className="plat-chip plat-chip--muted">{t('library.addPlatformTag')}</span>}
        {accessText ? (
          <span className="plat-chip plat-chip--lock">
            <Icon name="lock" size={14} />
            <span>{accessText}</span>
          </span>
        ) : null}
      </div>

      <div className="prod-stats">
        <span className="prod-ver">
          {p.latest_version ? (
            <>
              <strong>v{p.latest_version}</strong>
              {p.latest_build ? <span className="prod-build">Build {p.latest_build}</span> : null}
            </>
          ) : <span className="muted-text">{t('library.noReleaseYet')}</span>}
        </span>
        <span className="prod-dim">
          <span>{t('library.downloadsSuffix', { count: (p.downloads || 0).toLocaleString() as unknown as number })}</span>
          <span>{relativeDate(p.latest_release_at || p.updated_at) || '—'}</span>
        </span>
      </div>

      <div className="prod-foot">
        <a className="prod-manage-link" href={`#/products/${p.id}`}>
          <span>{t('library.enterWorkbench')}</span>
          <Icon name="chevron-right" size={14} />
        </a>
        <div className="prod-foot-actions">
          <button
            type="button"
            className="btn btn--ghost btn--xs"
            onClick={() => onShowQr(p)}
            title={t('library.qrTooltip')}
            aria-label={t('library.qrAria', { name: p.name })}
          >
            <Icon name="qr" size={14} />
          </button>
          <CopyButton
            value={installUrl}
            label={t('library.copyLink')}
            copiedLabel={t('common.copied')}
            variant="ghost"
            size="xs"
            onFailed={onCopyFailed}
          />
        </div>
      </div>
    </SpecularCard>
  )
})

export function LibraryPage({
  products, loaded, loading, error, isAdmin, pendingDevices, onRetry, onCreateProduct,
}: {
  products: ProductSummary[]
  loaded: boolean
  loading: boolean
  error: string
  isAdmin: boolean
  pendingDevices: number
  onRetry: () => void
  onCreateProduct: () => void
}) {
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [query, setQuery] = useState('')
  const deferredQuery = useDeferredValue(query)
  const [filter, setFilter] = useState<Filter>('all')
  const [page, setPage] = useState(0)
  const [qrProduct, setQrProduct] = useState<ProductSummary | null>(null)

  const origin = window.location.origin

  const accessBadge = useMemo<Record<AccessMode, string>>(() => ({
    public: '',
    password: t('library.accessPassword'),
    link: t('library.accessLink'),
  }), [t])

  const loadFailed = Boolean(error) && !loaded

  const stats = useMemo(() => {
    let published = 0
    let downloads = 0
    let variants = 0
    for (let i = 0; i < products.length; i++) {
      const p = products[i]
      if (p.published) published++
      downloads += p.downloads || 0
      variants += p.variant_count || 0
    }
    return { total: products.length, published, draft: products.length - published, downloads, variants }
  }, [products])

  const indexed = useMemo(
    () =>
      products.map((p) => ({
        product: p,
        searchText: `${p.name}\0${p.slug}\0${p.description || ''}`.toLowerCase(),
      })),
    [products],
  )

  const filtered = useMemo(() => {
    const q = deferredQuery.trim().toLowerCase()
    if (filter === 'all' && !q) return products
    const out: ProductSummary[] = []
    for (let i = 0; i < indexed.length; i++) {
      const item = indexed[i]
      const p = item.product
      if (filter === 'published' && !p.published) continue
      if (filter === 'draft' && p.published) continue
      if (q && !item.searchText.includes(q)) continue
      out.push(p)
    }
    return out
  }, [products, indexed, deferredQuery, filter])

  useEffect(() => {
    setPage(0)
  }, [deferredQuery, filter])

  const totalPages = Math.max(1, Math.ceil(filtered.length / LIBRARY_PAGE_SIZE))
  const safePage = Math.min(page, totalPages - 1)

  const paged = useMemo(
    () => filtered.slice(safePage * LIBRARY_PAGE_SIZE, (safePage + 1) * LIBRARY_PAGE_SIZE),
    [filtered, safePage],
  )

  const handleCopyFailed = useCallback(() => {
    notify(t('common.copyFailed'), 'danger')
  }, [notify, t])

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('library.title')}</h1>
          <p className="page-desc">{t('library.desc')}</p>
        </div>
      </header>

      <section className="kpi-grid" aria-label={t('library.kpiAria')}>
        <SpecularCard className="kpi-card">
          <div className="kpi-top">
            <span className="kpi-label">{t('library.kpiTotal')}</span>
            <Icon name="box" size={16} className="kpi-icon" />
          </div>
          <div className="kpi-value">{loadFailed ? '—' : stats.total}</div>
          <div className="kpi-sub">{loadFailed ? t('library.loadFailedSub') : t('library.kpiVariants', { count: stats.variants })}</div>
        </SpecularCard>

        <SpecularCard className="kpi-card">
          <div className="kpi-top">
            <span className="kpi-label">{t('library.kpiPublished')}</span>
            {loadFailed ? (
              <Icon name="globe" size={16} className="kpi-icon" />
            ) : (
              <StatusPill tone={stats.published > 0 ? 'ready' : 'muted'} label={stats.published > 0 ? t('library.kpiOnline') : t('library.kpiPendingPublish')} />
            )}
          </div>
          <div className="kpi-value">{loadFailed ? '—' : stats.published}</div>
          <div className="kpi-sub">{loadFailed ? t('library.loadFailedSub') : t('library.kpiDraftCount', { count: stats.draft })}</div>
        </SpecularCard>

        <SpecularCard className="kpi-card">
          <div className="kpi-top">
            <span className="kpi-label">{t('library.kpiDownloads')}</span>
            <Icon name="download" size={16} className="kpi-icon" />
          </div>
          <div className="kpi-value">{loadFailed ? '—' : stats.downloads.toLocaleString()}</div>
          <div className="kpi-sub">{loadFailed ? t('library.loadFailedSub') : t('library.kpiDownloadsSub')}</div>
        </SpecularCard>

        {isAdmin ? (
          <button type="button" className="kpi-card kpi-card--interactive" onClick={() => navigate('/devices')}>
            <div className="kpi-top">
              <span className="kpi-label">{t('library.kpiPendingDevices')}</span>
              {pendingDevices > 0 ? <StatusPill tone="warn" label={t('library.kpiActionNeeded')} /> : <Icon name="smartphone" size={16} className="kpi-icon" />}
            </div>
            <div className="kpi-value">{pendingDevices}</div>
            <div className={joinClasses('kpi-sub', pendingDevices > 0 && 'kpi-sub--action')}>
              {pendingDevices > 0 ? t('library.kpiGoDevices') : t('library.kpiAllSynced')}
            </div>
          </button>
        ) : (
          <SpecularCard className="kpi-card">
            <div className="kpi-top">
              <span className="kpi-label">{t('library.kpiPermission')}</span>
              <Icon name="key" size={16} className="kpi-icon" />
            </div>
            <div className="kpi-value kpi-value--text">{t('library.kpiMember')}</div>
            <div className="kpi-sub">{t('library.kpiMemberSub')}</div>
          </SpecularCard>
        )}
      </section>

      <div className="toolbar toolbar--spread">
        <div className="search-wrap">
          <Icon name="search" size={14} className="search-icon" />
          <input
            className="input input--search"
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder={t('library.searchPlaceholder')}
            aria-label={t('library.searchAria')}
          />
        </div>
        <SegmentedControl<Filter>
          ariaLabel={t('library.filterAria')}
          value={filter}
          onChange={setFilter}
          options={[
            { value: 'all', label: t('common.all'), count: loadFailed ? undefined : stats.total },
            { value: 'published', label: t('library.filterPublished'), count: loadFailed ? undefined : stats.published },
            { value: 'draft', label: t('library.filterDraft'), count: loadFailed ? undefined : stats.draft },
          ]}
        />
      </div>

      {error ? (
        <div className="callout callout--danger callout--compact callout--action" role="alert">
          <span className="callout-main">
            <Icon name="alert" size={16} />
            <span>{t('library.loadFailedBanner', { error })}</span>
          </span>
          <button type="button" className="btn btn--soft btn--sm" onClick={onRetry} disabled={loading}>
            {loading ? t('common.loading') : t('library.reload')}
          </button>
        </div>
      ) : null}

      {(loading || (!loaded && !error)) && products.length === 0 ? (
        <div className="prod-grid">
          {[0, 1, 2].map((i) => <div key={i} className="skeleton-card" />)}
        </div>
      ) : error && products.length === 0 ? null : filtered.length === 0 ? (
        <EmptyState
          icon="box"
          title={products.length === 0 ? t('library.emptyTitle') : t('library.emptyMatchTitle')}
          description={products.length === 0 ? t('library.emptyDesc') : t('library.emptyMatchDesc')}
          action={products.length === 0 ? (
            <button type="button" className="btn btn--primary" onClick={onCreateProduct}>
              <Icon name="plus" size={14} />
              <span>{t('library.createFirst')}</span>
            </button>
          ) : (
            <button type="button" className="btn btn--soft btn--sm" onClick={() => { setQuery(''); setFilter('all') }}>{t('common.resetFilters')}</button>
          )}
        />
      ) : (
        <>
          <div className="prod-grid">
            {paged.map((p) => (
              <ProductCard
                key={p.id}
                product={p}
                origin={origin}
                accessText={p.access_mode ? accessBadge[p.access_mode] : ''}
                onShowQr={setQrProduct}
                onCopyFailed={handleCopyFailed}
              />
            ))}
          </div>
          <PaginationBar
            page={safePage}
            pageSize={LIBRARY_PAGE_SIZE}
            total={filtered.length}
            itemCount={paged.length}
            onPageChange={setPage}
          />
        </>
      )}

      {qrProduct ? (
        <Modal
          title={qrProduct.name}
          subtitle={t('library.qrModalSubtitle')}
          onClose={() => setQrProduct(null)}
        >
          <div className="qr-modal-body">
            <QrCodeImage value={`${origin}/products/${qrProduct.slug}`} size={188} alt={t('library.qrImgAlt', { name: qrProduct.name })} />
            <code className="url-code">{`${origin}/products/${qrProduct.slug}`}</code>
            <div className="row-actions row-actions--center">
              <CopyButton
                value={`${origin}/products/${qrProduct.slug}`}
                label={t('library.copyInstallLink')}
                copiedLabel={t('common.copied')}
                variant="primary"
                size="md"
              />
              <a className={joinClasses('btn btn--soft btn--md')} href={`${origin}/products/${qrProduct.slug}`} target="_blank" rel="noreferrer">
                <span>{t('library.openInstallPage')}</span>
                <Icon name="external" size={14} />
              </a>
            </div>
          </div>
        </Modal>
      ) : null}
    </div>
  )
}
