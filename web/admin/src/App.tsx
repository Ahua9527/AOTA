import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FeedbackProvider } from './components/Feedback'
import { BrandMark, Icon, type IconName } from './components/Icon'
import { AccountMenu, ProductIcon, RailPreferences, Tooltip } from './components/Primitives'
import { AUTH_ERROR_EVENT, clearToken, getToken, listIOSDevices, listProducts, whoAmI } from './lib/api'
import { joinClasses } from './lib/format'
import { navigate, parseRoute, useHashRoute } from './lib/router'
import type { DeviceSettingsView } from './pages/DeviceSettingsPage'
import type { ProductSummary } from './types'

const CommandPalette = lazy(() => import('./components/CommandPalette').then((m) => ({ default: m.CommandPalette })))
const CreateProductModal = lazy(() => import('./components/CreateProductModal').then((m) => ({ default: m.CreateProductModal })))
const DeviceSettingsPage = lazy(() => import('./pages/DeviceSettingsPage').then((m) => ({ default: m.DeviceSettingsPage })))
const LibraryPage = lazy(() => import('./pages/LibraryPage').then((m) => ({ default: m.LibraryPage })))
const LoginPage = lazy(() => import('./pages/LoginPage').then((m) => ({ default: m.LoginPage })))
const TokensPage = lazy(() => import('./pages/TokensPage').then((m) => ({ default: m.TokensPage })))
const WorkbenchPage = lazy(() => import('./pages/WorkbenchPage').then((m) => ({ default: m.WorkbenchPage })))

interface NavItem {
  key: string
  href: string
  label: string
  icon: IconName
  badge?: number
  badgeTone?: 'muted' | 'warn'
}

function RouteFallback() {
  return (
    <div className="page-stack">
      <div className="skeleton-hero" />
      <div className="skeleton-list" />
    </div>
  )
}

export function App() {
  const { t, i18n } = useTranslation()
  const route = parseRoute(useHashRoute())
  const [authed, setAuthed] = useState(() => Boolean(getToken()))
  const [notice, setNotice] = useState('')
  const [products, setProducts] = useState<ProductSummary[]>([])
  const [productsLoaded, setProductsLoaded] = useState(false)
  const [productsError, setProductsError] = useState('')
  const [loading, setLoading] = useState(false)
  const [whoReady, setWhoReady] = useState(false)
  const [isAdmin, setIsAdmin] = useState(false)
  const [whoName, setWhoName] = useState('')
  const [pendingDevices, setPendingDevices] = useState(0)
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false)
  const [mobileNavOpen, setMobileNavOpen] = useState(false)
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [creatingProduct, setCreatingProduct] = useState(false)
  const reloadInFlightRef = useRef(false)

  const reload = useCallback(async () => {
    if (!getToken() || reloadInFlightRef.current) return
    reloadInFlightRef.current = true
    setLoading(true)
    setProductsError('')
    try {
      const list = await listProducts()
      setProducts(list)
      setProductsLoaded(true)
    } catch (err) {
      setProductsError(err instanceof Error && err.message ? err.message : i18n.t('common.loadFailed'))
    } finally {
      reloadInFlightRef.current = false
      setLoading(false)
    }
  }, [i18n])

  const refreshPendingDevices = useCallback(async () => {
    if (!getToken()) return
    try {
      const res = await listIOSDevices({ unregistered: true, limit: 1 })
      setPendingDevices(res.total || 0)
    } catch {
      setPendingDevices(0)
    }
  }, [])

  const isAdminRoute =
    route.name === 'devices' ||
    route.name === 'records' ||
    route.name === 'settings' ||
    route.name === 'signing' ||
    route.name === 'tokens'

  const needsProducts =
    route.name === 'products' ||
    route.name === 'product' ||
    paletteOpen ||
    (whoReady && (route.name === 'tokens' || !isAdmin))

  useEffect(() => {
    if (authed && needsProducts && !productsLoaded && !loading && !productsError) {
      void reload()
    }
  }, [authed, needsProducts, productsLoaded, loading, productsError, reload])

  useEffect(() => {
    if (!authed) return
    let cancelled = false
    setWhoReady(false)
    whoAmI()
      .then((w) => {
        if (cancelled) return
        const admin = w.scope === 'admin'
        setIsAdmin(admin)
        setWhoName(admin ? '' : w.name || '')
        if (admin) void refreshPendingDevices()
      })
      .catch(() => {
        if (cancelled) return
        setIsAdmin(false)
        setWhoName('')
      })
      .finally(() => {
        if (!cancelled) setWhoReady(true)
      })
    return () => { cancelled = true }
  }, [authed, refreshPendingDevices])

  const logout = useCallback((msg: string) => {
    clearToken()
    setAuthed(false)
    setProducts([])
    setProductsLoaded(false)
    setProductsError('')
    setWhoReady(false)
    setIsAdmin(false)
    setWhoName('')
    setPendingDevices(0)
    setPaletteOpen(false)
    setCreatingProduct(false)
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

  const handleWorkbenchChanged = useCallback(() => {
    void reload()
    if (isAdmin) void refreshPendingDevices()
  }, [reload, isAdmin, refreshPendingDevices])

  const handleDevicesChanged = useCallback(() => {
    void refreshPendingDevices()
  }, [refreshPendingDevices])

  const handleRetryProducts = useCallback(() => {
    void reload()
  }, [reload])

  const handleOpenCreateProduct = useCallback(() => {
    setCreatingProduct(true)
  }, [])

  const handleClosePalette = useCallback(() => {
    setPaletteOpen(false)
  }, [])

  const handleLogout = useCallback(() => {
    logout('')
  }, [logout])

  const whoDisplay = isAdmin ? t('nav.adminUser') : (whoName || t('nav.roleMember'))

  if (!authed) {
    return (
      <FeedbackProvider>
        <Suspense fallback={<div className="login-page" />}>
          <LoginPage onLogin={() => { setNotice(''); setAuthed(true) }} notice={notice} />
        </Suspense>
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

  const waitingForRole = isAdminRoute && !whoReady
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
              <BrandMark size={24} />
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
                {productsLoaded ? <span className="rail-badge">{products.length}</span> : null}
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
                        <span
                          className={joinClasses('rail-prod-dot', p.published ? 'rail-prod-dot--live' : 'rail-prod-dot--muted')}
                          aria-hidden="true"
                        />
                        <ProductIcon
                          src={p.icon_url}
                          cacheKey={p.updated_at}
                          name={p.name}
                          alt=""
                          className="rail-prod-avatar"
                        />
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
            <RailPreferences />
            <AccountMenu
              displayName={whoDisplay || t('nav.signedIn')}
              roleLabel={isAdmin ? t('nav.roleAdmin') : t('nav.roleMember')}
              avatarText={isAdmin ? 'A' : (whoDisplay.slice(0, 1).toUpperCase() || 'M')}
              onLogout={() => logout('')}
            />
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
                <Icon name="sidebar" size={16} />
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
                  {route.name === 'products' && productsLoaded ? <span className="topbar-count">{products.length}</span> : null}
                </div>
              )}
            </div>

            <button type="button" className="cmd-trigger" onClick={() => setPaletteOpen(true)} aria-label={t('nav.searchTriggerAria')}>
              <Icon name="search" size={14} />
              <span className="cmd-trigger-text">{t('nav.searchTrigger')}</span>
              <kbd className="kbd">⌘K</kbd>
            </button>

            <div className="topbar-right">
              <button type="button" className="btn btn--primary btn--sm" onClick={() => setCreatingProduct(true)}>
                <Icon name="plus" size={14} />
                <span>{t('nav.newProduct')}</span>
              </button>
            </div>
          </header>

          <main className="workspace">
            <div className="workspace-inner">
              <Suspense fallback={<RouteFallback />}>
                {route.name === 'product' ? (
                  <WorkbenchPage
                    productID={route.id}
                    isAdmin={isAdmin}
                    onChanged={handleWorkbenchChanged}
                  />
                ) : waitingForRole ? (
                  <RouteFallback />
                ) : tokensActive ? (
                  <TokensPage products={products} />
                ) : adminViewActive ? (
                  <DeviceSettingsPage
                    view={route.name as DeviceSettingsView}
                    onDevicesChanged={handleDevicesChanged}
                  />
                ) : (
                  <LibraryPage
                    products={products}
                    loaded={productsLoaded}
                    loading={loading}
                    error={productsError}
                    isAdmin={isAdmin}
                    pendingDevices={pendingDevices}
                    onRetry={handleRetryProducts}
                    onCreateProduct={handleOpenCreateProduct}
                  />
                )}
              </Suspense>
            </div>
          </main>
        </div>

        {paletteOpen ? (
          <Suspense fallback={null}>
            <CommandPalette
              open={paletteOpen}
              onClose={handleClosePalette}
              products={products}
              isAdmin={isAdmin}
              onCreateProduct={handleOpenCreateProduct}
              onLogout={handleLogout}
            />
          </Suspense>
        ) : null}

        {creatingProduct ? (
          <Suspense fallback={null}>
            <CreateProductModal
              onClose={() => setCreatingProduct(false)}
              onCreated={async () => { await reload() }}
            />
          </Suspense>
        ) : null}
      </div>
    </FeedbackProvider>
  )
}
