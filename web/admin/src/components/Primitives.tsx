import {
  useEffect, useRef, useState,
  type CSSProperties, type ReactNode,
} from 'react'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import * as TooltipPrimitive from '@radix-ui/react-tooltip'
import { useTranslation } from 'react-i18next'
import { CheckDrawIcon, Icon, type IconName } from './Icon'
import { getLocale, setLocale, type Locale } from '../i18n'
import { copyText } from '../lib/api'
import { joinClasses } from '../lib/format'
import { useIconTone } from '../lib/iconTone'
import { useTheme, type ThemeMode } from '../lib/theme'

/**
 * Language dropdown menu powered by Radix DropdownMenu (shared `aota_locale` key across admin & front).
 */
export function LanguageMenu({ compact = false }: { compact?: boolean }) {
  const { t, i18n } = useTranslation()
  const current: Locale = i18n.language === 'en' ? 'en' : getLocale()

  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger asChild>
        <button
          type="button"
          className={joinClasses('ctrl-btn', compact && 'ctrl-btn--compact')}
          aria-label={t('common.language')}
        >
          <Icon name="globe" size={14} />
          <span className="lang-btn-code">{current === 'en' ? 'EN' : '中'}</span>
        </button>
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content className="radix-menu-content" align="end" sideOffset={6}>
          <DropdownMenu.RadioGroup value={current} onValueChange={(v) => void setLocale(v as Locale)}>
            <DropdownMenu.RadioItem value="zh-CN" className="radix-menu-item">
              <span>{t('common.langZh')}</span>
              <DropdownMenu.ItemIndicator className="radix-menu-check">
                <Icon name="check" size={14} />
              </DropdownMenu.ItemIndicator>
            </DropdownMenu.RadioItem>
            <DropdownMenu.RadioItem value="en" className="radix-menu-item">
              <span>{t('common.langEn')}</span>
              <DropdownMenu.ItemIndicator className="radix-menu-check">
                <Icon name="check" size={14} />
              </DropdownMenu.ItemIndicator>
            </DropdownMenu.RadioItem>
          </DropdownMenu.RadioGroup>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  )
}

/** Compact theme dropdown menu for standalone screens such as Login. */
export function ThemeMenu({ compact = false }: { compact?: boolean }) {
  const { t } = useTranslation()
  const { mode, resolved, setMode } = useTheme()

  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger asChild>
        <button
          type="button"
          className={joinClasses('ctrl-btn ctrl-btn--icon', compact && 'ctrl-btn--compact')}
          aria-label={t('common.appearance')}
        >
          <Icon name={resolved === 'dark' ? 'moon' : 'sun'} size={14} />
        </button>
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content className="radix-menu-content" align="end" sideOffset={6}>
          <DropdownMenu.RadioGroup value={mode} onValueChange={(v) => setMode(v as ThemeMode)}>
            <DropdownMenu.RadioItem value="system" className="radix-menu-item">
              <span className="radix-menu-item-lead"><Icon name="monitor" size={14} /><span>{t('common.themeSystem')}</span></span>
              <DropdownMenu.ItemIndicator className="radix-menu-check"><Icon name="check" size={14} /></DropdownMenu.ItemIndicator>
            </DropdownMenu.RadioItem>
            <DropdownMenu.RadioItem value="light" className="radix-menu-item">
              <span className="radix-menu-item-lead"><Icon name="sun" size={14} /><span>{t('common.themeLight')}</span></span>
              <DropdownMenu.ItemIndicator className="radix-menu-check"><Icon name="check" size={14} /></DropdownMenu.ItemIndicator>
            </DropdownMenu.RadioItem>
            <DropdownMenu.RadioItem value="dark" className="radix-menu-item">
              <span className="radix-menu-item-lead"><Icon name="moon" size={14} /><span>{t('common.themeDark')}</span></span>
              <DropdownMenu.ItemIndicator className="radix-menu-check"><Icon name="check" size={14} /></DropdownMenu.ItemIndicator>
            </DropdownMenu.RadioItem>
          </DropdownMenu.RadioGroup>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  )
}

/**
 * Visible sidebar footer preference bar: direct 1-click theme (System/Light/Dark)
 * and language (中/EN) segmented controls shown directly above the account button,
 * with a compact stacked icon fallback when the desktop sidebar is collapsed.
 */
export function RailPreferences() {
  const { t, i18n } = useTranslation()
  const currentLocale: Locale = i18n.language === 'en' ? 'en' : getLocale()
  const { mode, setMode } = useTheme()

  const themeOptions: Array<{ value: ThemeMode; icon: IconName; label: string }> = [
    { value: 'system', icon: 'monitor', label: t('common.themeSystem') },
    { value: 'light', icon: 'sun', label: t('common.themeLight') },
    { value: 'dark', icon: 'moon', label: t('common.themeDark') },
  ]
  const activeTheme = themeOptions.find((o) => o.value === mode) || themeOptions[0]
  const cycleTheme = () => {
    const order: ThemeMode[] = ['system', 'light', 'dark']
    setMode(order[(order.indexOf(mode) + 1) % order.length])
  }
  const toggleLocale = () => void setLocale(currentLocale === 'en' ? 'zh-CN' : 'en')

  return (
    <>
      <div className="rail-prefs">
        <div className="rail-pref-group rail-pref-group--theme" role="radiogroup" aria-label={t('common.appearance')}>
          {themeOptions.map((opt) => {
            const active = mode === opt.value
            return (
              <Tooltip key={opt.value} content={opt.label}>
                <button
                  type="button"
                  role="radio"
                  aria-checked={active}
                  aria-label={opt.label}
                  className={joinClasses('rail-pref-btn', active && 'rail-pref-btn--active')}
                  onClick={() => setMode(opt.value)}
                >
                  <Icon name={opt.icon} size={14} />
                </button>
              </Tooltip>
            )
          })}
        </div>

        <div className="rail-pref-group rail-pref-group--lang" role="radiogroup" aria-label={t('common.language')}>
          <Tooltip content={t('common.langZh')}>
            <button
              type="button"
              role="radio"
              aria-checked={currentLocale === 'zh-CN'}
              aria-label={t('common.langZh')}
              className={joinClasses('rail-pref-btn rail-pref-btn--text', currentLocale === 'zh-CN' && 'rail-pref-btn--active')}
              onClick={() => void setLocale('zh-CN')}
            >
              中
            </button>
          </Tooltip>
          <Tooltip content={t('common.langEn')}>
            <button
              type="button"
              role="radio"
              aria-checked={currentLocale === 'en'}
              aria-label={t('common.langEn')}
              className={joinClasses('rail-pref-btn rail-pref-btn--text', currentLocale === 'en' && 'rail-pref-btn--active')}
              onClick={() => void setLocale('en')}
            >
              EN
            </button>
          </Tooltip>
        </div>
      </div>

      <div className="rail-prefs-collapsed">
        <Tooltip content={`${t('common.appearance')}: ${activeTheme.label}`} side="right">
          <button
            type="button"
            className="rail-pref-icon-btn"
            aria-label={`${t('common.appearance')}: ${activeTheme.label}`}
            onClick={cycleTheme}
          >
            <Icon name={activeTheme.icon} size={14} />
          </button>
        </Tooltip>
        <Tooltip content={currentLocale === 'en' ? t('common.langEn') : t('common.langZh')} side="right">
          <button
            type="button"
            className="rail-pref-icon-btn rail-pref-icon-btn--text"
            aria-label={t('common.language')}
            onClick={toggleLocale}
          >
            {currentLocale === 'en' ? 'EN' : '中'}
          </button>
        </Tooltip>
      </div>
    </>
  )
}

/**
 * Sidebar footer account menu: user identity + Sign Out.
 */
export function AccountMenu({
  displayName, roleLabel, avatarText, onLogout,
}: {
  displayName: string
  roleLabel: string
  avatarText: string
  onLogout: () => void
}) {
  const { t } = useTranslation()

  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger asChild>
        <button type="button" className="rail-account" aria-label={displayName}>
          <span className="rail-account-avatar" aria-hidden="true">{avatarText}</span>
          <span className="rail-account-meta">
            <span className="rail-account-name">{displayName}</span>
            <span className="rail-account-role">{roleLabel}</span>
          </span>
          <Icon name="chevrons-up-down" size={14} className="rail-account-caret" />
        </button>
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content className="radix-menu-content account-menu-content" side="top" align="start" sideOffset={8}>
          <div className="account-menu-head">
            <span className="account-menu-name">{displayName}</span>
            <span className="account-menu-role">{roleLabel}</span>
          </div>
          <DropdownMenu.Separator className="radix-menu-sep" />
          <DropdownMenu.Item className="radix-menu-item radix-menu-item--danger" onSelect={onLogout}>
            <span className="radix-menu-item-lead"><Icon name="logout" size={14} /><span>{t('nav.logout')}</span></span>
          </DropdownMenu.Item>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  )
}

/** Clickable URL field that copies its own URL on click with inline morph feedback. */
export function ClickToCopyUrl({
  value, onFailed,
}: {
  value: string
  onFailed?: () => void
}) {
  const { t } = useTranslation()
  const [copied, setCopied] = useState(false)
  const timerRef = useRef<number | null>(null)

  useEffect(() => () => { if (timerRef.current) window.clearTimeout(timerRef.current) }, [])

  async function handleCopy() {
    if (!value) return
    const ok = await copyText(value)
    if (ok) {
      setCopied(true)
      if (timerRef.current) window.clearTimeout(timerRef.current)
      timerRef.current = window.setTimeout(() => setCopied(false), 1800)
    } else {
      onFailed?.()
    }
  }

  return (
    <Tooltip content={copied ? t('common.copied') : t('workbench.clickToCopyUrl')}>
      <button
        type="button"
        onClick={() => void handleCopy()}
        className={joinClasses('url-code-btn', copied && 'url-code-btn--done')}
        aria-label={t('workbench.clickToCopyUrl')}
      >
        <code className="url-code-btn-text">{value}</code>
        <span className="url-code-btn-badge">
          {copied ? <CheckDrawIcon size={14} /> : <Icon name="copy" size={14} />}
          <span>{copied ? t('common.copied') : t('common.copy')}</span>
        </span>
      </button>
    </Tooltip>
  )
}

/** Product icon tile with automatic light/dark contrast backdrop for transparent artwork. */
export function ProductIcon({
  src, cacheKey, name, className = 'prod-icon', style, alt,
}: {
  src?: string
  cacheKey?: string | number
  name: string
  className?: string
  style?: CSSProperties
  alt?: string
}) {
  const imgRef = useRef<HTMLImageElement>(null)
  const effectiveSrc = src && cacheKey !== undefined && cacheKey !== ''
    ? `${src}${src.includes('?') ? '&' : '?'}v=${encodeURIComponent(String(cacheKey))}`
    : src
  const { tone, failed, onLoad, onError } = useIconTone(effectiveSrc)
  const showImg = Boolean(effectiveSrc) && !failed

  useEffect(() => {
    const el = imgRef.current
    if (showImg && el?.complete && el.naturalWidth > 0) onLoad(el)
  }, [showImg, effectiveSrc, onLoad])

  return (
    <span className={joinClasses(className, showImg && `icon-surface--${tone}`)} style={style}>
      {showImg ? (
        <img
          ref={imgRef}
          src={effectiveSrc}
          alt={alt ?? name}
          loading="lazy"
          decoding="async"
          onLoad={(e) => onLoad(e.currentTarget)}
          onError={onError}
        />
      ) : (
        <span>{name.slice(0, 1).toUpperCase()}</span>
      )}
    </span>
  )
}

/** Accessible Tooltip powered by Radix Tooltip. */
export function Tooltip({ content, side, children }: { content: string; side?: 'top' | 'right' | 'bottom' | 'left'; children: ReactNode }) {
  if (!content) return <>{children}</>
  return (
    <TooltipPrimitive.Root>
      <TooltipPrimitive.Trigger asChild>{children}</TooltipPrimitive.Trigger>
      <TooltipPrimitive.Portal>
        <TooltipPrimitive.Content className="radix-tooltip" side={side} sideOffset={6}>
          {content}
        </TooltipPrimitive.Content>
      </TooltipPrimitive.Portal>
    </TooltipPrimitive.Root>
  )
}

/**
 * In-place morph copy button (locked width, 1.8s hold, checkmark stroke draw, no toast spam).
 */
export function CopyButton({
  value, label, copiedLabel, icon = 'copy',
  variant = 'soft', size = 'sm', className, disabled, onCopied, onFailed,
}: {
  value: string
  label?: string
  copiedLabel?: string
  icon?: IconName
  variant?: 'soft' | 'ghost' | 'primary' | 'outline'
  size?: 'xs' | 'sm' | 'md'
  className?: string
  disabled?: boolean
  onCopied?: () => void
  onFailed?: () => void
}) {
  const { t } = useTranslation()
  const [copied, setCopied] = useState(false)
  const timerRef = useRef<number | null>(null)

  useEffect(() => () => { if (timerRef.current) window.clearTimeout(timerRef.current) }, [])

  async function handleCopy() {
    if (!value || disabled) return
    const ok = await copyText(value)
    if (ok) {
      setCopied(true)
      onCopied?.()
      if (timerRef.current) window.clearTimeout(timerRef.current)
      timerRef.current = window.setTimeout(() => setCopied(false), 1800)
    } else {
      onFailed?.()
    }
  }

  const idleText = label ?? t('common.copy')
  const doneText = copiedLabel ?? t('common.copied')

  return (
    <button
      type="button"
      disabled={disabled || !value}
      onClick={() => void handleCopy()}
      className={joinClasses('btn', `btn--${variant}`, `btn--${size}`, 'copy-morph', copied && 'copy-morph--done', className)}
    >
      <span className="copy-morph-inner">
        {copied ? <CheckDrawIcon size={14} /> : <Icon name={icon} size={14} />}
        <span>{copied ? doneText : idleText}</span>
      </span>
    </button>
  )
}

/** Clean surface card wrapper (pointer-tracking spotlight removed per design system). */
export function SpecularCard({
  children, className, style, as = 'div',
}: {
  children: ReactNode
  className?: string
  style?: CSSProperties
  as?: 'div' | 'article' | 'section'
}) {
  const Tag = as
  return (
    <Tag className={className} style={style}>
      {children}
    </Tag>
  )
}

/** Calm pill status badge with optional optical pulsing beacon ring. */
export function StatusPill({
  tone = 'muted', label, beacon = false, className,
}: {
  tone?: 'ready' | 'signal' | 'warn' | 'danger' | 'muted'
  label: string
  beacon?: boolean
  className?: string
}) {
  return (
    <span className={joinClasses('status-pill', `status-pill--${tone}`, className)}>
      <span className="status-dot-wrap" aria-hidden="true">
        <span className="status-dot" />
        {beacon ? <span className="status-beacon" /> : null}
      </span>
      <span>{label}</span>
    </span>
  )
}

/** Clean empty state surface. */
export function EmptyState({
  icon, title, description, action, tone = 'default',
}: {
  icon: IconName
  title: string
  description?: string
  action?: ReactNode
  tone?: 'default' | 'danger'
}) {
  return (
    <div className="empty-state">
      <span className={joinClasses('empty-state-icon', tone === 'danger' && 'empty-state-icon--danger')}>
        <Icon name={icon} size={20} />
      </span>
      <h3 className="empty-state-title">{title}</h3>
      {description ? <p className="empty-state-desc">{description}</p> : null}
      {action ? <div className="empty-state-action">{action}</div> : null}
    </div>
  )
}
