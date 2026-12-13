import { useMemo, useState } from 'react'
import { Modal, useFeedback } from '../components/Feedback'
import { Icon, PlatformIcon } from '../components/Icon'
import { CopyButton, EmptyState, QrCodeImage, SegmentedControl, SpecularCard, StatusPill } from '../components/Primitives'
import { glyphColor, iosPlatformLabel, joinClasses, platformLabel, relativeDate } from '../lib/format'
import { navigate } from '../lib/router'
import type { AccessMode, ProductSummary } from '../types'

type Filter = 'all' | 'published' | 'draft'

const ACCESS_BADGE: Record<AccessMode, string> = {
  public: '',
  password: '密码保护',
  link: '仅分享链接',
}

export function LibraryPage({
  products, loading, isAdmin, pendingDevices, onCreateProduct,
}: {
  products: ProductSummary[]
  loading: boolean
  isAdmin: boolean
  pendingDevices: number
  onCreateProduct: () => void
}) {
  const { notify } = useFeedback()
  const [query, setQuery] = useState('')
  const [filter, setFilter] = useState<Filter>('all')
  const [qrProduct, setQrProduct] = useState<ProductSummary | null>(null)

  const stats = useMemo(() => {
    const published = products.filter((p) => p.published).length
    const downloads = products.reduce((sum, p) => sum + (p.downloads || 0), 0)
    const variants = products.reduce((sum, p) => sum + (p.variant_count || 0), 0)
    return { total: products.length, published, draft: products.length - published, downloads, variants }
  }, [products])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    return products.filter(
      (p) =>
        (filter === 'all' || (filter === 'published' ? p.published : !p.published)) &&
        (!q || p.name.toLowerCase().includes(q) || p.slug.toLowerCase().includes(q) || (p.description || '').toLowerCase().includes(q)),
    )
  }, [products, query, filter])

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">产品库</h1>
          <p className="page-desc">统一管理多平台应用包、版本签名与团队安装入口。</p>
        </div>
      </header>

      <section className="kpi-grid" aria-label="概览指标">
        <SpecularCard className="kpi-card stagger-item" style={{ '--i': 0 } as React.CSSProperties}>
          <div className="kpi-top">
            <span className="kpi-label">全部产品</span>
            <Icon name="box" size={15} className="kpi-icon" />
          </div>
          <div className="kpi-value">{stats.total}</div>
          <div className="kpi-sub">{stats.variants} 个平台变体</div>
        </SpecularCard>

        <SpecularCard className="kpi-card stagger-item" style={{ '--i': 1 } as React.CSSProperties}>
          <div className="kpi-top">
            <span className="kpi-label">已公开安装页</span>
            <StatusPill tone={stats.published > 0 ? 'ready' : 'muted'} label={stats.published > 0 ? '在线' : '待发布'} beacon={stats.published > 0} />
          </div>
          <div className="kpi-value">{stats.published}</div>
          <div className="kpi-sub">{stats.draft} 个草稿未公开</div>
        </SpecularCard>

        <SpecularCard className="kpi-card stagger-item" style={{ '--i': 2 } as React.CSSProperties}>
          <div className="kpi-top">
            <span className="kpi-label">累计下载安装</span>
            <Icon name="download" size={15} className="kpi-icon" />
          </div>
          <div className="kpi-value">{stats.downloads.toLocaleString()}</div>
          <div className="kpi-sub">跨平台累计统计</div>
        </SpecularCard>

        {isAdmin ? (
          <button type="button" className="kpi-card kpi-card--interactive specular-surface stagger-item" style={{ '--i': 3 } as React.CSSProperties} onClick={() => navigate('/devices')}>
            <div className="kpi-top">
              <span className="kpi-label">待登记 iOS 设备</span>
              {pendingDevices > 0 ? <StatusPill tone="warn" label="待处理" beacon /> : <Icon name="smartphone" size={15} className="kpi-icon" />}
            </div>
            <div className="kpi-value">{pendingDevices}</div>
            <div className="kpi-sub">{pendingDevices > 0 ? '前往登记并自动重签 →' : '全部已同步至 Apple'}</div>
          </button>
        ) : (
          <SpecularCard className="kpi-card stagger-item" style={{ '--i': 3 } as React.CSSProperties}>
            <div className="kpi-top">
              <span className="kpi-label">当前权限</span>
              <Icon name="key" size={15} className="kpi-icon" />
            </div>
            <div className="kpi-value kpi-value--text">成员</div>
            <div className="kpi-sub">可管理授权产品与新建</div>
          </SpecularCard>
        )}
      </section>

      <div className="toolbar toolbar--spread">
        <div className="search-wrap">
          <Icon name="search" size={15} className="search-icon" />
          <input
            className="input input--search"
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="筛选产品名称、别名或简介…"
            aria-label="筛选产品"
          />
        </div>
        <SegmentedControl<Filter>
          ariaLabel="筛选公开状态"
          value={filter}
          onChange={setFilter}
          options={[
            { value: 'all', label: '全部', count: stats.total },
            { value: 'published', label: '已公开', count: stats.published },
            { value: 'draft', label: '未公开', count: stats.draft },
          ]}
        />
      </div>

      {loading && products.length === 0 ? (
        <div className="prod-grid">
          {[0, 1, 2].map((i) => <div key={i} className="skeleton-card" />)}
        </div>
      ) : filtered.length === 0 ? (
        <EmptyState
          icon="box"
          title={products.length === 0 ? '还没有创建任何产品' : '没有找到匹配的产品'}
          description={products.length === 0 ? '新建第一个产品后，即可添加 iOS / Android / 桌面端平台并上传安装包。' : '尝试更换搜索关键词或切换状态筛选。'}
          action={products.length === 0 ? (
            <button type="button" className="btn btn--primary cta-sheen" onClick={onCreateProduct}>
              <Icon name="plus" size={15} />
              <span>新建第一个产品</span>
            </button>
          ) : (
            <button type="button" className="btn btn--soft" onClick={() => { setQuery(''); setFilter('all') }}>重置筛选</button>
          )}
        />
      ) : (
        <div className="prod-grid">
          {filtered.map((p, idx) => {
            const installUrl = `${window.location.origin}/products/${p.slug}`
            const accessText = p.access_mode ? ACCESS_BADGE[p.access_mode] : ''
            return (
              <SpecularCard as="article" className="prod-card stagger-item" style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={p.id}>
                <div className="prod-card-head">
                  <a className="prod-identity" href={`#/products/${p.id}`}>
                    <span className="prod-icon" style={{ color: glyphColor(p.name) }}>
                      {p.icon_url ? <img src={p.icon_url} alt={p.name} /> : <span>{p.name.slice(0, 1).toUpperCase()}</span>}
                    </span>
                    <span className="prod-names">
                      <span className="prod-name">{p.name}</span>
                      <span className="prod-slug">/products/{p.slug}</span>
                    </span>
                  </a>
                  <StatusPill tone={p.published ? 'ready' : 'muted'} label={p.published ? '已公开' : '未公开'} />
                </div>

                {p.description ? <p className="prod-desc">{p.description}</p> : null}

                <div className="prod-tags">
                  {p.platforms?.length ? p.platforms.map((pl) => (
                    <span className="plat-chip" key={pl}>
                      <PlatformIcon platform={pl} size={13} />
                      <span>{pl === 'ios' ? iosPlatformLabel(p.ios_device_family) : platformLabel(pl)}</span>
                    </span>
                  )) : <span className="plat-chip plat-chip--muted">待添加平台</span>}
                  {accessText ? (
                    <span className="plat-chip plat-chip--lock">
                      <Icon name="lock" size={12} />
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
                    ) : <span className="muted-text">尚未发布版本</span>}
                  </span>
                  <span className="prod-dim">
                    {(p.downloads || 0).toLocaleString()} 次下载 · {relativeDate(p.latest_release_at || p.updated_at) || '—'}
                  </span>
                </div>

                <div className="prod-foot">
                  <a className="prod-manage-link" href={`#/products/${p.id}`}>
                    <span>进入工作台</span>
                    <Icon name="chevron-right" size={14} />
                  </a>
                  <div className="prod-foot-actions">
                    <button
                      type="button"
                      className="btn btn--ghost btn--xs"
                      onClick={() => setQrProduct(p)}
                      title="扫码预览安装页"
                      aria-label={`查看 ${p.name} 二维码`}
                    >
                      <Icon name="qr" size={14} />
                    </button>
                    <CopyButton
                      value={installUrl}
                      label="复制链接"
                      copiedLabel="已复制"
                      variant="ghost"
                      size="xs"
                      onFailed={() => notify('复制失败，请手动复制', 'danger')}
                    />
                  </div>
                </div>
              </SpecularCard>
            )
          })}
        </div>
      )}

      {qrProduct ? (
        <Modal
          title={qrProduct.name}
          subtitle="扫码直达安装页，或复制链接发送给测试者。"
          onClose={() => setQrProduct(null)}
        >
          <div className="qr-modal-body">
            <QrCodeImage value={`${window.location.origin}/products/${qrProduct.slug}`} size={188} alt={`${qrProduct.name} 安装页二维码`} />
            <code className="url-code">{`${window.location.origin}/products/${qrProduct.slug}`}</code>
            <div className="row-actions row-actions--center">
              <CopyButton
                value={`${window.location.origin}/products/${qrProduct.slug}`}
                label="复制安装链接"
                copiedLabel="已复制"
                variant="primary"
                size="md"
              />
              <a className={joinClasses('btn btn--soft btn--md')} href={`${window.location.origin}/products/${qrProduct.slug}`} target="_blank" rel="noreferrer">
                <span>打开安装页</span>
                <Icon name="external" size={14} />
              </a>
            </div>
          </div>
        </Modal>
      ) : null}
    </div>
  )
}
