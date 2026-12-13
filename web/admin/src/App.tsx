import { useCallback, useEffect, useMemo, useState } from 'react'
import { CommandPalette } from './components/CommandPalette'
import { CreateProductModal } from './components/CreateProductModal'
import { FeedbackProvider } from './components/Feedback'
import { BrandMark, Icon, type IconName } from './components/Icon'
import { AUTH_ERROR_EVENT, clearToken, getToken, listIOSDevices, listProducts, whoAmI } from './lib/api'
import { glyphColor, joinClasses } from './lib/format'
import { navigate, parseRoute, useHashRoute } from './lib/router'
import { DeviceSettingsPage, type DeviceSettingsView } from './pages/DeviceSettingsPage'
import { LibraryPage } from './pages/LibraryPage'
import { LoginPage } from './pages/LoginPage'
import { TokensPage } from './pages/TokensPage'
import { WorkbenchPage } from './pages/WorkbenchPage'
import type { ProductSummary } from './types'

interface NavItem {
  key: string
  href: string
  label: string
  icon: IconName
  badge?: number
  badgeTone?: 'muted' | 'warn'
}

const VIEW_TITLES: Record<string, string> = {
  products: '产品库',
  devices: 'iOS 设备',
  signing: '签名与证书',
  records: '分发记录',
  tokens: '个人 Token',
  settings: '系统设置',
}

export function App() {
  const route = parseRoute(useHashRoute())
  const [authed, setAuthed] = useState(() => Boolean(getToken()))
  const [notice, setNotice] = useState('')
  const [products, setProducts] = useState<ProductSummary[]>([])
  const [loading, setLoading] = useState(false)
  const [isAdmin, setIsAdmin] = useState(false)
  const [who, setWho] = useState('')
  const [pendingDevices, setPendingDevices] = useState(0)
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false)
  const [mobileNavOpen, setMobileNavOpen] = useState(false)
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [creatingProduct, setCreatingProduct] = useState(false)

  const reload = useCallback(async () => {
    if (!getToken()) return
    setLoading(true)
    try { setProducts(await listProducts()) } finally { setLoading(false) }
  }, [])

  const refreshPendingDevices = useCallback(async () => {
    if (!getToken()) return
    try {
      const res = await listIOSDevices({ limit: 300 })
      setPendingDevices((res.items || []).filter((d) => !d.apple_registered).length)
    } catch {
      setPendingDevices(0)
    }
  }, [])

  useEffect(() => { if (authed) void reload().catch(() => undefined) }, [authed, reload])
  useEffect(() => {
    if (!authed) return
    whoAmI()
      .then((w) => {
        const admin = w.scope === 'admin'
        setIsAdmin(admin)
        setWho(admin ? '管理员' : w.name || '个人 Token')
        if (admin) void refreshPendingDevices()
      })
      .catch(() => { setIsAdmin(false); setWho('') })
  }, [authed, refreshPendingDevices])

  const logout = useCallback((msg: string) => {
    clearToken()
    setAuthed(false)
    setProducts([])
    setIsAdmin(false)
    setWho('')
    setPendingDevices(0)
    setNotice(msg)
  }, [])

  useEffect(() => {
    const onErr = () => logout('登录已失效，请重新输入 Token。')
    window.addEventListener(AUTH_ERROR_EVENT, onErr)
    return () => window.removeEventListener(AUTH_ERROR_EVENT, onErr)
  }, [logout])

  // Global ⌘K / Ctrl+K shortcut for Command Palette
  useEffect(() => {
    if (!authed) return
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        setPaletteOpen((v) => !v)
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [authed])

  // Close mobile sidebar drawer on route change
  useEffect(() => { setMobileNavOpen(false) }, [route.name, route.name === 'product' ? route.id : ''])

  const activeProduct = useMemo(
    () => (route.name === 'product' ? products.find((p) => p.id === route.id) || null : null),
    [route, products],
  )

  useEffect(() => {
    document.title = activeProduct ? `${activeProduct.name} · AOTA` : `${VIEW_TITLES[route.name] || '管理后台'} · AOTA`
  }, [activeProduct, route.name])

  const installHref = useMemo(() => {
    const target = activeProduct || products.find((p) => p.published) || products[0]
    return target ? `${window.location.origin}/products/${target.slug}` : ''
  }, [activeProduct, products])

  if (!authed) {
    return (
      <FeedbackProvider>
        <LoginPage onLogin={() => { setNotice(''); setAuthed(true) }} notice={notice} />
      </FeedbackProvider>
    )
  }

  const opsItems: NavItem[] = [
    { key: 'devices', href: '#/devices', label: 'iOS 设备', icon: 'smartphone', badge: pendingDevices > 0 ? pendingDevices : undefined, badgeTone: 'warn' },
    { key: 'signing', href: '#/signing', label: '签名与证书', icon: 'shield' },
    { key: 'records', href: '#/records', label: '分发记录', icon: 'activity' },
    { key: 'tokens', href: '#/tokens', label: '个人 Token', icon: 'key' },
    { key: 'settings', href: '#/settings', label: '系统设置', icon: 'settings' },
  ]

  const adminViewActive = isAdmin && (route.name === 'devices' || route.name === 'records' || route.name === 'settings' || route.name === 'signing')
  const tokensActive = isAdmin && route.name === 'tokens'
  const headerTitle = activeProduct ? activeProduct.name : VIEW_TITLES[route.name] || '产品库'

  return (
    <FeedbackProvider>
      <div className={joinClasses('shell', sidebarCollapsed && 'shell--collapsed')}>
        {mobileNavOpen ? <div className="rail-backdrop" onClick={() => setMobileNavOpen(false)} aria-hidden="true" /> : null}
        <aside className={joinClasses('rail', mobileNavOpen && 'rail--mobile-open')} aria-label="主导航">
          <div className="rail-top">
            <a className="brand-lockup" href="#/products">
              <BrandMark size={22} />
              <span className="brand-name">AOTA</span>
            </a>
            <button
              type="button"
              className="rail-toggle"
              onClick={() => setSidebarCollapsed((v) => !v)}
              title={sidebarCollapsed ? '展开侧栏' : '收起侧栏'}
              aria-label={sidebarCollapsed ? '展开侧栏' : '收起侧栏'}
            >
              <Icon name="sidebar" size={16} />
            </button>
          </div>

          <div className="rail-scroll">
            <div className="rail-section">
              <div className="rail-label">分发工作区</div>
              <a
                href="#/products"
                className={joinClasses('rail-item', route.name === 'products' && 'rail-item--active')}
                title="产品库"
              >
                <Icon name="grid" size={16} className="rail-item-icon" />
                <span className="rail-item-text">产品库</span>
                <span className="rail-badge">{products.length}</span>
              </a>

              {products.length > 0 ? (
                <div className="rail-sublist" aria-label="快捷产品">
                  {products.slice(0, 6).map((p) => {
                    const active = route.name === 'product' && route.id === p.id
                    return (
                      <a
                        key={p.id}
                        href={`#/products/${p.id}`}
                        className={joinClasses('rail-subitem', active && 'rail-subitem--active')}
                        title={p.name}
                      >
                        <span className="rail-prod-dot" style={{ background: p.published ? '#13804b' : '#b8bac2' }} aria-hidden="true" />
                        <span className="rail-prod-avatar" style={{ color: glyphColor(p.name) }}>
                          {p.icon_url ? <img src={p.icon_url} alt="" /> : p.name.slice(0, 1).toUpperCase()}
                        </span>
                        <span className="rail-item-text">{p.name}</span>
                      </a>
                    )
                  })}
                </div>
              ) : null}
            </div>

            {isAdmin ? (
              <div className="rail-section">
                <div className="rail-label">团队与运维</div>
                {opsItems.map((item) => {
                  const active = route.name === item.key
                  return (
                    <a
                      key={item.key}
                      href={item.href}
                      className={joinClasses('rail-item', active && 'rail-item--active')}
                      title={item.label}
                    >
                      <Icon name={item.icon} size={16} className="rail-item-icon" />
                      <span className="rail-item-text">{item.label}</span>
                      {item.badge !== undefined ? (
                        <span className={joinClasses('rail-badge', item.badgeTone === 'warn' && 'rail-badge--warn')}>
                          {item.badge}
                        </span>
                      ) : null}
                    </a>
                  )
                })}
              </div>
            ) : null}
          </div>

          <div className="rail-foot">
            <div className="rail-account">
              <span className="rail-account-avatar" aria-hidden="true">{isAdmin ? 'A' : (who.slice(0, 1).toUpperCase() || 'M')}</span>
              <div className="rail-account-meta">
                <span className="rail-account-name">{who || '已登录'}</span>
                <span className="rail-account-role">{isAdmin ? '全站管理权限' : '个人 Token'}</span>
              </div>
              <button type="button" className="rail-logout" onClick={() => logout('')} title="退出登录" aria-label="退出登录">
                <Icon name="logout" size={15} />
              </button>
            </div>
          </div>
        </aside>

        <div className="stage">
          <header className="topbar">
            <div className="topbar-left">
              <button
                type="button"
                className="mobile-menu-btn"
                onClick={() => setMobileNavOpen(true)}
                aria-label="打开导航菜单"
              >
                <Icon name="sidebar" size={17} />
              </button>
              {activeProduct ? (
                <nav className="crumb" aria-label="当前位置">
                  <button type="button" className="crumb-parent" onClick={() => navigate('/products')}>产品库</button>
                  <Icon name="chevron-right" size={14} className="crumb-sep" />
                  <span className="crumb-current">{activeProduct.name}</span>
                </nav>
              ) : (
                <div className="topbar-title-group">
                  <span className="topbar-title">{headerTitle}</span>
                  {route.name === 'products' ? <span className="topbar-count">{products.length}</span> : null}
                </div>
              )}
            </div>

            <button type="button" className="cmd-trigger" onClick={() => setPaletteOpen(true)} aria-label="打开快捷搜索">
              <Icon name="search" size={14} />
              <span className="cmd-trigger-text">搜索产品或跳转…</span>
              <kbd className="kbd">⌘K</kbd>
            </button>

            <div className="topbar-right">
              {installHref ? (
                <a className="btn btn--soft btn--sm" href={installHref} target="_blank" rel="noreferrer">
                  <span>安装页</span>
                  <Icon name="external" size={13} />
                </a>
              ) : null}
              <button type="button" className="btn btn--primary btn--sm cta-sheen" onClick={() => setCreatingProduct(true)}>
                <Icon name="plus" size={14} />
                <span>新建产品</span>
              </button>
            </div>
          </header>

          <main className="workspace">
            <div className="workspace-inner">
              {route.name === 'product' ? (
                <WorkbenchPage
                  productID={route.id}
                  isAdmin={isAdmin}
                  onChanged={() => {
                    void reload().catch(() => undefined)
                    if (isAdmin) void refreshPendingDevices()
                  }}
                />
              ) : tokensActive ? (
                <TokensPage products={products} />
              ) : adminViewActive ? (
                <DeviceSettingsPage
                  view={route.name as DeviceSettingsView}
                  onDevicesChanged={() => void refreshPendingDevices()}
                />
              ) : (
                <LibraryPage
                  products={products}
                  loading={loading}
                  isAdmin={isAdmin}
                  pendingDevices={pendingDevices}
                  onCreateProduct={() => setCreatingProduct(true)}
                />
              )}
            </div>
          </main>
        </div>

        <CommandPalette
          open={paletteOpen}
          onClose={() => setPaletteOpen(false)}
          products={products}
          isAdmin={isAdmin}
          onCreateProduct={() => setCreatingProduct(true)}
          onLogout={() => logout('')}
        />

        {creatingProduct ? (
          <CreateProductModal
            onClose={() => setCreatingProduct(false)}
            onCreated={async () => { await reload() }}
          />
        ) : null}
      </div>
    </FeedbackProvider>
  )
}
