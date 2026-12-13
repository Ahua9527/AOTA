import {
  useCallback, useEffect, useLayoutEffect, useRef, useState,
  type CSSProperties, type PointerEvent, type ReactNode,
} from 'react'
import QRCode from 'qrcode'
import { CheckDrawIcon, Icon, type IconName } from './Icon'
import { copyText } from '../lib/api'
import { joinClasses } from '../lib/format'

/**
 * Continuous sliding pill segmented control (Dinggao Spec 004).
 * Measures active button geometry and glides a GPU-accelerated indicator smoothly.
 */
export interface SegOption<T extends string> {
  value: T
  label: string
  count?: number
  icon?: ReactNode
}

export function SegmentedControl<T extends string>({
  options, value, onChange, ariaLabel, variant = 'soft', size = 'md', className,
}: {
  options: SegOption<T>[]
  value: T
  onChange: (next: T) => void
  ariaLabel: string
  variant?: 'soft' | 'obsidian'
  size?: 'sm' | 'md'
  className?: string
}) {
  const trackRef = useRef<HTMLDivElement>(null)
  const btnRefs = useRef<Map<string, HTMLButtonElement>>(new Map())
  const [pill, setPill] = useState<{ left: number; width: number; ready: boolean }>({ left: 0, width: 0, ready: false })
  const animatedRef = useRef(false)

  const measure = useCallback(() => {
    const track = trackRef.current
    const active = btnRefs.current.get(value)
    if (!track || !active) return
    const left = active.offsetLeft
    const width = active.offsetWidth
    setPill((prev) => (prev.left === left && prev.width === width && prev.ready ? prev : { left, width, ready: true }))
  }, [value])

  useLayoutEffect(() => {
    measure()
    const id = window.requestAnimationFrame(() => { animatedRef.current = true })
    return () => window.cancelAnimationFrame(id)
  }, [measure, options.length])

  useEffect(() => {
    const track = trackRef.current
    if (!track || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(track)
    return () => ro.disconnect()
  }, [measure])

  return (
    <div
      ref={trackRef}
      className={joinClasses('seg-track', `seg-track--${variant}`, `seg-track--${size}`, className)}
      role="tablist"
      aria-label={ariaLabel}
    >
      {pill.ready ? (
        <span
          className={joinClasses('seg-indicator', animatedRef.current && 'seg-indicator--animated')}
          style={{ width: `${pill.width}px`, transform: `translate3d(${pill.left}px, 0, 0)` }}
          aria-hidden="true"
        />
      ) : null}
      {options.map((opt) => {
        const active = opt.value === value
        return (
          <button
            key={opt.value}
            ref={(el) => { if (el) btnRefs.current.set(opt.value, el); else btnRefs.current.delete(opt.value) }}
            type="button"
            role="tab"
            aria-selected={active}
            className={joinClasses('seg-item', active && 'seg-item--on')}
            onClick={() => onChange(opt.value)}
          >
            {opt.icon ? <span className="seg-icon">{opt.icon}</span> : null}
            <span>{opt.label}</span>
            {opt.count !== undefined ? <span className="seg-count">{opt.count}</span> : null}
          </button>
        )
      })}
    </div>
  )
}

/**
 * In-place morph copy button (Dinggao Spec 020: locked width, 1.8s hold, checkmark stroke draw, no toast spam).
 */
export function CopyButton({
  value, label = '复制', copiedLabel = '已复制', icon = 'copy',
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

  return (
    <button
      type="button"
      disabled={disabled || !value}
      onClick={() => void handleCopy()}
      className={joinClasses('btn', `btn--${variant}`, `btn--${size}`, 'copy-morph', copied && 'copy-morph--done', className)}
    >
      <span className="copy-morph-inner">
        {copied ? <CheckDrawIcon size={size === 'xs' ? 13 : 14} /> : <Icon name={icon} size={size === 'xs' ? 13 : 14} />}
        <span>{copied ? copiedLabel : label}</span>
      </span>
    </button>
  )
}

/**
 * Pointer-tracking subtle optical specular card (Dinggao specular-light).
 */
export function SpecularCard({
  children, className, style, as = 'div',
}: {
  children: ReactNode
  className?: string
  style?: CSSProperties
  as?: 'div' | 'article' | 'section'
}) {
  const ref = useRef<HTMLElement>(null)

  const onMove = (e: PointerEvent<HTMLElement>) => {
    const el = ref.current
    if (!el) return
    const rect = el.getBoundingClientRect()
    el.style.setProperty('--mx', `${e.clientX - rect.left}px`)
    el.style.setProperty('--my', `${e.clientY - rect.top}px`)
    el.style.setProperty('--spot-opacity', '1')
  }
  const onLeave = () => {
    ref.current?.style.setProperty('--spot-opacity', '0')
  }

  const Tag = as
  return (
    <Tag
      ref={ref as never}
      className={joinClasses('specular-surface', className)}
      style={style}
      onPointerMove={onMove}
      onPointerLeave={onLeave}
    >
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

/** Tactile pill switch control. */
export function Switch({
  checked, onChange, disabled, label, description,
}: {
  checked: boolean
  onChange: (next: boolean) => void
  disabled?: boolean
  label: string
  description?: string
}) {
  return (
    <label className={joinClasses('switch-row', disabled && 'switch-row--disabled')}>
      <span className="switch-copy">
        <span className="switch-label">{label}</span>
        {description ? <span className="switch-desc">{description}</span> : null}
      </span>
      <button
        type="button"
        role="switch"
        aria-checked={checked}
        disabled={disabled}
        className={joinClasses('switch-track', checked && 'switch-track--on')}
        onClick={() => !disabled && onChange(!checked)}
      >
        <span className="switch-thumb" />
      </button>
    </label>
  )
}

/** Crisp framed QR code rendered locally via `qrcode`. */
export function QrCodeImage({ value, size = 148, alt = '安装页二维码' }: { value: string; size?: number; alt?: string }) {
  const [url, setUrl] = useState('')
  useEffect(() => {
    let cancelled = false
    if (!value) { setUrl(''); return }
    QRCode.toDataURL(value, { width: size * 2, margin: 1, errorCorrectionLevel: 'M', color: { dark: '#111111', light: '#ffffff' } })
      .then((u) => { if (!cancelled) setUrl(u) })
      .catch(() => { if (!cancelled) setUrl('') })
    return () => { cancelled = true }
  }, [value, size])

  return (
    <div className="qr-frame" style={{ width: size + 20, height: size + 20 }}>
      {url ? <img src={url} width={size} height={size} alt={alt} /> : <div className="qr-skeleton" style={{ width: size, height: size }} />}
    </div>
  )
}

/** Clean empty state surface. */
export function EmptyState({
  icon, title, description, action,
}: {
  icon: IconName
  title: string
  description?: string
  action?: ReactNode
}) {
  return (
    <div className="empty-state">
      <span className="empty-state-icon"><Icon name={icon} size={22} /></span>
      <h3 className="empty-state-title">{title}</h3>
      {description ? <p className="empty-state-desc">{description}</p> : null}
      {action ? <div className="empty-state-action">{action}</div> : null}
    </div>
  )
}
