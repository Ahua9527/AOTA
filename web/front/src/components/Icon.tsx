import {
  AlertTriangle, ArrowUpRight, Check, ChevronRight, Clock, Copy, Download, Eye, EyeOff,
  Globe, Layers, Lock, Monitor, Moon, RefreshCw, Share, ShieldCheck, Sun, Terminal, X,
  type LucideIcon,
} from 'lucide-react'
import type { Platform } from '../types'

export type IconName =
  | 'share' | 'download' | 'check' | 'safari' | 'chevron' | 'copy' | 'lock' | 'shield'
  | 'clock' | 'external' | 'refresh' | 'alert' | 'x' | 'eye' | 'eye-off' | 'layers'
  | 'apple' | 'android' | 'macos' | 'windows' | 'linux' | 'arrow-up-right' | 'globe'
  | 'sun' | 'moon'

const LUCIDE_MAP: Partial<Record<IconName, LucideIcon>> = {
  share: Share,
  download: Download,
  check: Check,
  safari: ArrowUpRight,
  chevron: ChevronRight,
  copy: Copy,
  lock: Lock,
  shield: ShieldCheck,
  clock: Clock,
  external: ArrowUpRight,
  refresh: RefreshCw,
  alert: AlertTriangle,
  x: X,
  eye: Eye,
  'eye-off': EyeOff,
  layers: Layers,
  macos: Monitor,
  linux: Terminal,
  'arrow-up-right': ArrowUpRight,
  globe: Globe,
  sun: Sun,
  moon: Moon,
}

const OS_PATHS: Record<'apple' | 'android' | 'windows', { d: string; sw?: number }> = {
  apple: { d: 'M15.2 4.5c.8-1 1.3-2.2 1.1-3.5-1.1.1-2.4.8-3.1 1.7-.7.8-1.3 2.1-1.1 3.3 1.2.1 2.4-.6 3.1-1.5ZM18.8 17.2c-.6 1.2-1.3 2.5-2.3 2.5-1 0-1.3-.6-2.5-.6s-1.6.6-2.5.6c-1 0-1.8-1.3-2.4-2.5-1.3-2.4-1.5-5.3-.6-6.9.7-1.1 1.9-1.8 3.2-1.8 1 0 1.9.7 2.5.7.6 0 1.7-.8 2.9-.7.5 0 1.9.2 2.8 1.5-2.5 1.4-2.1 4.8.4 5.8-.4.9-.8 1.7-1.5 2.4Z', sw: 1.65 },
  android: { d: 'M7 11h10v6a2 2 0 0 1-2 2H9a2 2 0 0 1-2-2v-6Zm0 0a5 5 0 0 1 10 0M9 5.5 7.5 3.5M15 5.5l1.5-2M9.8 8.5h.01M14.2 8.5h.01' },
  windows: { d: 'M4 5.5 11 4.5v7H4v-6ZM13 4.2 20 3.2v8.3h-7V4.2ZM4 13.5h7v6.8L4 19.3v-5.8ZM13 13.5h7v7.5l-7-1v-6.5Z', sw: 1.6 },
}

export function Icon({ name, size = 18, className }: { name: IconName; size?: number; className?: string }) {
  const LucideComp = LUCIDE_MAP[name]
  if (LucideComp) {
    return <LucideComp size={size} strokeWidth={1.8} className={className} aria-hidden="true" />
  }
  const custom = OS_PATHS[name as keyof typeof OS_PATHS]
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={custom.sw ?? 1.8} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">
      <path d={custom.d} />
    </svg>
  )
}

export function PlatformIcon({ platform, size = 18, className }: { platform: Platform; size?: number; className?: string }) {
  const map: Record<Platform, IconName> = { ios: 'apple', android: 'android', macos: 'macos', windows: 'windows', linux: 'linux' }
  return <Icon name={map[platform]} size={size} className={className} />
}

export function CheckDrawIcon({ size = 17 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2.5} strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M5 12.5 10 17.5 19.5 6.5" className="check-draw-path" />
    </svg>
  )
}

export function BrandMark({ size = 21 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 28 28" fill="none" aria-hidden="true" className="brand-mark-svg">
      <rect x="1.5" y="1.5" width="25" height="25" rx="7.5" fill="currentColor" />
      <path d="M14 6.8 20.6 20.5h-3.1l-1.35-3.05h-4.3L10.5 20.5H7.4L14 6.8Zm1.15 8.2L14 12.15 12.85 15h2.3Z" fill="var(--brand-mark-cutout, #ffffff)" />
    </svg>
  )
}
