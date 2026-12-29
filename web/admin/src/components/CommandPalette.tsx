import { useDeferredValue, useMemo, useState } from 'react'
import { Command } from 'cmdk'
import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'
import { getLocale, setLocale } from '../i18n'
import { navigate } from '../lib/router'
import { useTheme } from '../lib/theme'
import type { ProductSummary } from '../types'

const MAX_PALETTE_PRODUCTS = 40

interface IndexedProduct {
  product: ProductSummary
  nameLower: string
  slugLower: string
  haystack: string
}

function isSubsequence(needle: string, haystack: string): boolean {
  let j = 0
  for (let i = 0; i < haystack.length && j < needle.length; i++) {
    if (haystack.charCodeAt(i) === needle.charCodeAt(j)) j++
  }
  return j === needle.length
}

export function filterPaletteProducts(indexed: IndexedProduct[], rawQuery: string, limit = MAX_PALETTE_PRODUCTS): {
  items: ProductSummary[]
  totalMatched: number
} {
  const q = rawQuery.trim().toLowerCase()
  if (!q) {
    return {
      items: indexed.slice(0, limit).map((x) => x.product),
      totalMatched: indexed.length,
    }
  }
  const tokens = q.split(/\s+/).filter(Boolean)
  const prefix: ProductSummary[] = []
  const substring: ProductSummary[] = []
  const fuzzy: ProductSummary[] = []
  let totalMatched = 0

  for (let i = 0; i < indexed.length; i++) {
    const item = indexed[i]
    if (item.nameLower.startsWith(q) || item.slugLower.startsWith(q)) {
      totalMatched++
      if (prefix.length < limit) prefix.push(item.product)
      continue
    }
    let allTokensMatch = true
    for (let k = 0; k < tokens.length; k++) {
      if (!item.haystack.includes(tokens[k])) {
        allTokensMatch = false
        break
      }
    }
    if (allTokensMatch) {
      totalMatched++
      if (prefix.length + substring.length < limit) substring.push(item.product)
      continue
    }
    if (tokens.length === 1 && isSubsequence(q, item.haystack)) {
      totalMatched++
      if (prefix.length + substring.length + fuzzy.length < limit) fuzzy.push(item.product)
    }
  }

  return {
    items: [...prefix, ...substring, ...fuzzy].slice(0, limit),
    totalMatched,
  }
}

export function CommandPalette({
  open, onClose, products, isAdmin, onCreateProduct, onLogout,
}: {
  open: boolean
  onClose: () => void
  products: ProductSummary[]
  isAdmin: boolean
  onCreateProduct: () => void
  onLogout: () => void
}) {
  const { t, i18n } = useTranslation()
  const { resolved, setMode } = useTheme()
  const [search, setSearch] = useState('')
  const deferredSearch = useDeferredValue(search)
  const nextLocale = (i18n.language === 'en' ? 'en' : getLocale()) === 'en' ? 'zh-CN' : 'en'
  const nextTheme = resolved === 'dark' ? 'light' : 'dark'

  const indexedProducts = useMemo<IndexedProduct[]>(
    () =>
      products.map((p) => {
        const nameLower = p.name.toLowerCase()
        const slugLower = p.slug.toLowerCase()
        return {
          product: p,
          nameLower,
          slugLower,
          haystack: `${nameLower} ${slugLower} ${(p.description || '').toLowerCase()}`,
        }
      }),
    [products],
  )

  const { items: visibleProducts, totalMatched } = useMemo(
    () => filterPaletteProducts(indexedProducts, deferredSearch, MAX_PALETTE_PRODUCTS),
    [indexedProducts, deferredSearch],
  )

  const run = (fn: () => void) => {
    onClose()
    fn()
  }

  const productsHeading =
    totalMatched > visibleProducts.length
      ? `${t('palette.groupProducts')} (${visibleProducts.length}/${totalMatched})`
      : t('palette.groupProducts')

  return (
    <Command.Dialog
      open={open}
      onOpenChange={(v) => { if (!v) onClose() }}
      label={t('palette.aria')}
      overlayClassName="modal-mask"
      contentClassName="palette palette--cmdk"
    >
      <div className="palette-input-row">
        <Icon name="search" size={16} className="palette-search-icon" />
        <Command.Input
          className="palette-input"
          value={search}
          onValueChange={setSearch}
          placeholder={t('palette.placeholder')}
          aria-label={t('palette.placeholder')}
        />
        <kbd className="kbd">ESC</kbd>
      </div>

      <Command.List className="palette-list">
        <Command.Empty className="palette-empty">{t('palette.empty')}</Command.Empty>

        <Command.Group heading={t('palette.groupQuick')} className="palette-group">
          <Command.Item
            value={`${t('palette.newProduct')} new create product`}
            className="palette-row"
            onSelect={() => run(onCreateProduct)}
          >
            <span className="palette-row-icon"><Icon name="plus" size={16} /></span>
            <span className="palette-row-label">{t('palette.newProduct')}</span>
            <span className="palette-row-hint">{t('palette.newProductHint')}</span>
          </Command.Item>
        </Command.Group>

        <Command.Group heading={t('palette.groupNav')} className="palette-group">
          <Command.Item
            value={`${t('nav.products')} products library`}
            className="palette-row"
            onSelect={() => run(() => navigate('/products'))}
          >
            <span className="palette-row-icon"><Icon name="grid" size={16} /></span>
            <span className="palette-row-label">{t('nav.products')}</span>
            <span className="palette-row-hint">{t('palette.productsCount', { count: products.length })}</span>
          </Command.Item>
        </Command.Group>

        {isAdmin ? (
          <Command.Group heading={t('palette.groupOps')} className="palette-group">
            <Command.Item
              value={`${t('palette.devicesLabel')} ios udid devices apple`}
              className="palette-row"
              onSelect={() => run(() => navigate('/devices'))}
            >
              <span className="palette-row-icon"><Icon name="smartphone" size={16} /></span>
              <span className="palette-row-label">{t('palette.devicesLabel')}</span>
              <span className="palette-row-hint">{t('palette.devicesHint')}</span>
            </Command.Item>
            <Command.Item
              value={`${t('nav.signing')} signing certificate p12 ios macos`}
              className="palette-row"
              onSelect={() => run(() => navigate('/signing'))}
            >
              <span className="palette-row-icon"><Icon name="shield" size={16} /></span>
              <span className="palette-row-label">{t('nav.signing')}</span>
              <span className="palette-row-hint">{t('palette.signingHint')}</span>
            </Command.Item>
            <Command.Item
              value={`${t('nav.records')} records events audit logs csv`}
              className="palette-row"
              onSelect={() => run(() => navigate('/records'))}
            >
              <span className="palette-row-icon"><Icon name="activity" size={16} /></span>
              <span className="palette-row-label">{t('nav.records')}</span>
              <span className="palette-row-hint">{t('palette.recordsHint')}</span>
            </Command.Item>
            <Command.Item
              value={`${t('nav.tokens')} tokens cli mcp api key`}
              className="palette-row"
              onSelect={() => run(() => navigate('/tokens'))}
            >
              <span className="palette-row-icon"><Icon name="key" size={16} /></span>
              <span className="palette-row-label">{t('nav.tokens')}</span>
              <span className="palette-row-hint">{t('palette.tokensHint')}</span>
            </Command.Item>
            <Command.Item
              value={`${t('nav.settings')} settings domain s3 r2 apple backup`}
              className="palette-row"
              onSelect={() => run(() => navigate('/settings'))}
            >
              <span className="palette-row-icon"><Icon name="settings" size={16} /></span>
              <span className="palette-row-label">{t('nav.settings')}</span>
              <span className="palette-row-hint">{t('palette.settingsHint')}</span>
            </Command.Item>
          </Command.Group>
        ) : null}

        {visibleProducts.length > 0 ? (
          <Command.Group heading={productsHeading} className="palette-group">
            {visibleProducts.map((p) => (
              <Command.Item
                key={p.id}
                value={`${p.name} ${p.slug} ${p.description || ''}`}
                className="palette-row"
                onSelect={() => run(() => navigate(`/products/${p.id}`))}
              >
                <span className="palette-row-icon"><Icon name="box" size={16} /></span>
                <span className="palette-row-label">{p.name}</span>
                <span className="palette-row-hint">
                  {p.latest_version ? `v${p.latest_version}` : (p.published ? t('library.filterPublished') : t('library.filterDraft'))}
                </span>
              </Command.Item>
            ))}
          </Command.Group>
        ) : null}

        <Command.Group heading={t('palette.groupAccount')} className="palette-group">
          <Command.Item
            value={`${t('palette.switchTheme')} theme dark light appearance mode`}
            className="palette-row"
            onSelect={() => run(() => setMode(nextTheme))}
          >
            <span className="palette-row-icon"><Icon name={resolved === 'dark' ? 'sun' : 'moon'} size={16} /></span>
            <span className="palette-row-label">{resolved === 'dark' ? t('palette.switchToLight') : t('palette.switchToDark')}</span>
            <span className="palette-row-hint">{resolved === 'dark' ? t('common.themeDark') : t('common.themeLight')}</span>
          </Command.Item>
          <Command.Item
            value={`${t('palette.switchLang')} language locale english chinese`}
            className="palette-row"
            onSelect={() => run(() => void setLocale(nextLocale))}
          >
            <span className="palette-row-icon"><Icon name="globe" size={16} /></span>
            <span className="palette-row-label">{t('palette.switchLang')}</span>
            <span className="palette-row-hint">{t('palette.switchLangHint')}</span>
          </Command.Item>
          <Command.Item
            value={`${t('nav.logout')} logout sign out`}
            className="palette-row"
            onSelect={() => run(onLogout)}
          >
            <span className="palette-row-icon"><Icon name="logout" size={16} /></span>
            <span className="palette-row-label">{t('nav.logout')}</span>
            <span className="palette-row-hint">{t('palette.logoutHint')}</span>
          </Command.Item>
        </Command.Group>
      </Command.List>

      <div className="palette-foot">
        <span><kbd className="kbd">↑</kbd><kbd className="kbd">↓</kbd> {t('palette.footSelect')}</span>
        <span><kbd className="kbd">↵</kbd> {t('palette.footOpen')}</span>
      </div>
    </Command.Dialog>
  )
}
