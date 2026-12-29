import { useCallback, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import * as TabsPrimitive from '@radix-ui/react-tabs'
import { joinClasses } from '../lib/format'

/**
 * Continuous sliding pill segmented control powered by Radix Tabs.
 * Gives full WAI-ARIA Tabs + Arrow-key roving focus while gliding a GPU indicator smoothly.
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
  const labelsSig = options.map((o) => `${o.value}:${o.label}:${o.count ?? ''}`).join('|')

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
  }, [measure, labelsSig])

  useEffect(() => {
    const track = trackRef.current
    if (!track || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(track)
    return () => ro.disconnect()
  }, [measure])

  return (
    <TabsPrimitive.Root value={value} onValueChange={(v) => onChange(v as T)} className="seg-root">
      <TabsPrimitive.List
        ref={trackRef}
        className={joinClasses('seg-track', `seg-track--${variant}`, `seg-track--${size}`, className)}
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
            <TabsPrimitive.Trigger
              key={opt.value}
              value={opt.value}
              ref={(el) => { if (el) btnRefs.current.set(opt.value, el); else btnRefs.current.delete(opt.value) }}
              className={joinClasses('seg-item', active && 'seg-item--on')}
            >
              {opt.icon ? <span className="seg-icon">{opt.icon}</span> : null}
              <span>{opt.label}</span>
              {opt.count !== undefined ? <span className="seg-count">{opt.count}</span> : null}
            </TabsPrimitive.Trigger>
          )
        })}
      </TabsPrimitive.List>
    </TabsPrimitive.Root>
  )
}
