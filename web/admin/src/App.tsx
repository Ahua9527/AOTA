import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { CommandPalette } from './components/CommandPalette'
import { CreateProductModal } from './components/CreateProductModal'
import { FeedbackProvider } from './components/Feedback'
import { BrandMark, Icon, type IconName } from './components/Icon'
import { LanguageMenu, Tooltip } from './components/Primitives'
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

export function App() {
  const { t, i18n } = useTranslation()
  const route = parseRoute(useHashRoute())
  const [authed, setAuthed] = useState(() => Boolean(getToken()))
  const [notice, setNotice] = useState('')
  const [products, setProducts] = useState<ProductSummary[]>([])
  const [loading, setLoading] = useState(false)
  const [isAdmin, setIsAdmin] = useState(false)
  const [whoName, setWhoName] = useState('')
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
        setWhoName(admin ? '' : w.name || '')
        if (admin) void refreshPendingDevices()
      })
      .catch(() => { setIsAdmin(false); setWhoName('') })
  }, [authed, refreshPendingDevices])

  const logout = useCallback((msg: string) => {
    clearToken()
    setAuthed(false)
    setProducts([])
    setIsAdmin(false)
    setWhoName('')
    setPendingDevices(0)
    setNotice(msg)
  }, [])

  useEffect(() => {
    const onErr = () => logout(i18n.t('nav.sessionExpired'))
    window.addEventListener(AUTH_ERROR_EVENT, onErr)
    return () => window.removeEventListener(AUTH_ERROR_EVENT, onErr)
  }, [logout, i18n])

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

  useEffect(() => { setMobileNavOpen(false) }, [route.name, route.name === 'product' ? route.id : ''])

  const activeProduct = useMemo(
    () => (route.name === 'product' ? products.find((p) => p.id === route.id) || null : null),
    [route, products],
  )

  const viewTitles = useMemo<Record<string, string>>(() => ({
    products: t('nav.products'),
    devices: t('nav.devices'),
    signing: t('nav.signing'),
    records: t('nav.records'),
    tokens: t('nav.tokens'),
    settings: t('nav.settings'),
  }), [t])

  useEffect(() => {
    if (!authed) {
      document.title = `${t('login.title')} · AOTA`
      return
    }
    document.title = activeProduct
      ? `${activeProduct.name} · AOTA`
      : `${viewTitles[route.name] || t('nav.adminTitle')} · AOTA`
  }, [authed, activeProduct, route.name, viewTitles, t])

  const installHref = useMemo(() => {
    const target = activeProduct || products.find((p) => p.published) || products[0]
    return target ? `${window.location.origin}/products/${target.slug}` : ''
  }, [activeProduct, products])

  const whoDisplay = isAdmin ? t('nav.adminUser') : (whoName || t('nav.roleMember'))

  if (!authed) {
    return (
      <FeedbackProvider>
        <LoginPage onLogin={() => { setNotice(''); setAuthed(true) }} notice={notice} />
      </FeedbackProvider>
    )
  }

  const opsItems: NavItem[] = [
    { key: 'devices', href: '#/devices', label: t('nav.devices'), icon: 'smartphone', badge: pendingDevices > 0 ? pendingDevices : undefined, badgeTone: 'warn' },
    { key: 'signing', href: '#/signing', label: t('nav.signing'), icon: 'shield' },
    { key: 'records', href: '#/records', label: t('nav.records'), icon: 'activity' },
    { key: 'tokens', href: '#/tokens', label: t('nav.tokens'), icon: 'key' },
    { key: 'settings', href: '#/settings', label: t('nav.settings'), icon: 'settings' },
  ]

  const adminViewActive = isAdmin && (route.name === 'devices' || route.name === 'records' || route.name === 'settings' || route.name === 'signing')
  const tokensActive = isAdmin && route.name === 'tokens'
  const headerTitle = activeProduct ? activeProduct.name : viewTitles[route.name] || t('nav.products')

  return (
    <FeedbackProvider>
      <div className={joinClasses('shell', sidebarCollapsed && 'shell--collapsed')}>
        {mobileNavOpen ? <div className="rail-backdrop" onClick={() => setMobileNavOpen(false)} aria-hidden="true" /> : null}
        <aside className={joinClasses('rail', mobileNavOpen && 'rail--mobile-open')} aria-label={t('nav.mainAria')}>
          <div className="rail-top">
            <a className="brand-lockup" href="#/products">
              <BrandMark size={22} />
              <span className="brand-name">AOTA</span>
            </a>
            <Tooltip content={sidebarCollapsed ? t('nav.expandSidebar') : t('nav.collapseSidebar')}>
              <button
                type="button"
                className="rail-toggle"
                onClick={() => setSidebarCollapsed((v) => !v)}
                aria-label={sidebarCollapsed ? t('nav.expandSidebar') : t('nav.collapseSidebar')}
              >
                <Icon name="sidebar" size={16} />
              </button>
            </Tooltip>
          </div>

          <div className="rail-scroll">
            <div className="rail-section">
              <div className="rail-label">{t('nav.workspaceSection')}</div>
              <a
                href="#/products"
                className={joinClasses('rail-item', route.name === 'products' && 'rail-item--active')}
                title={t('nav.products')}
              >
                <Icon name="grid" size={16} className="rail-item-icon" />
                <span className="rail-item-text">{t('nav.products')}</span>
                <span className="rail-badge">{products.length}</span>
              </a>

              {products.length > 0 ? (
                <div className="rail-sublist" aria-label={t('nav.quickProductsAria')}>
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
                <div className="rail-label">{t('nav.opsSection')}</div>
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
              <span className="rail-account-avatar" aria-hidden="true">{isAdmin ? 'A' : (whoDisplay.slice(0, 1).toUpperCase() || 'M')}</span>
              <div className="rail-account-meta">
                <span className="rail-account-name">{whoDisplay || t('nav.signedIn')}</span>
                <span className="rail-account-role">{isAdmin ? t('nav.roleAdmin') : t('nav.roleMember')}</span>
              </div>
              <Tooltip content={t('nav.logout')}>
                <button type="button" className="rail-logout" onClick={() => logout('')} aria-label={t('nav.logout')}>
                  <Icon name="logout" size={15} />
                </button>
              </Tooltip>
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
                aria-label={t('nav.openMenu')}
              >
                <Icon name="sidebar" size={17} />
              </button>
              {activeProduct ? (
                <nav className="crumb" aria-label={t('nav.breadcrumbAria')}>
                  <button type="button" className="crumb-parent" onClick={() => navigate('/products')}>{t('nav.products')}</button>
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

            <button type="button" className="cmd-trigger" onClick={() => setPaletteOpen(true)} aria-label={t('nav.searchTriggerAria')}>
              <Icon name="search" size={14} />
              <span className="cmd-trigger-text">{t('nav.searchTrigger')}</span>
              <kbd className="kbd">⌘K</kbd>
            </button>

            <div className="topbar-right">
              <LanguageMenu compact />
              {installHref ? (
                <a className="btn btn--soft btn--sm topbar-install-btn" href={installHref} target="_blank" rel="noreferrer">
                  <span>{t('nav.installPage')}</span>
                  <Icon name="external" size={13} />
                </a>
              ) : null}
              <button type="button" className="btn btn--primary btn--sm cta-sheen" onClick={() => setCreatingProduct(true)}>
                <Icon name="plus" size={14} />
                <span>{t('nav.newProduct')}</span>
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
