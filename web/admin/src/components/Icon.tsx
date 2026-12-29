import Activity from 'lucide-react/icons/activity'
import AlertTriangle from 'lucide-react/icons/alert-triangle'
import ArrowLeft from 'lucide-react/icons/arrow-left'
import ArrowUpRight from 'lucide-react/icons/arrow-up-right'
import Bell from 'lucide-react/icons/bell'
import Box from 'lucide-react/icons/box'
import Check from 'lucide-react/icons/check'
import ChevronDown from 'lucide-react/icons/chevron-down'
import ChevronRight from 'lucide-react/icons/chevron-right'
import ChevronsUpDown from 'lucide-react/icons/chevrons-up-down'
import Cloud from 'lucide-react/icons/cloud'
import Command from 'lucide-react/icons/command'
import Copy from 'lucide-react/icons/copy'
import Download from 'lucide-react/icons/download'
import Eye from 'lucide-react/icons/eye'
import EyeOff from 'lucide-react/icons/eye-off'
import Globe from 'lucide-react/icons/globe'
import HardDrive from 'lucide-react/icons/hard-drive'
import Info from 'lucide-react/icons/info'
import KeyRound from 'lucide-react/icons/key-round'
import LayoutGrid from 'lucide-react/icons/layout-grid'
import Link2 from 'lucide-react/icons/link-2'
import Lock from 'lucide-react/icons/lock'
import LogOut from 'lucide-react/icons/log-out'
import Monitor from 'lucide-react/icons/monitor'
import Moon from 'lucide-react/icons/moon'
import PanelLeft from 'lucide-react/icons/panel-left'
import Pencil from 'lucide-react/icons/pencil'
import Plus from 'lucide-react/icons/plus'
import QrCode from 'lucide-react/icons/qr-code'
import RefreshCw from 'lucide-react/icons/refresh-cw'
import Search from 'lucide-react/icons/search'
import Settings from 'lucide-react/icons/settings'
import ShieldCheck from 'lucide-react/icons/shield-check'
import Smartphone from 'lucide-react/icons/smartphone'
import Sparkles from 'lucide-react/icons/sparkles'
import Sun from 'lucide-react/icons/sun'
import Terminal from 'lucide-react/icons/terminal'
import Trash2 from 'lucide-react/icons/trash-2'
import Upload from 'lucide-react/icons/upload'
import X from 'lucide-react/icons/x'
import type { LucideIcon } from 'lucide-react/types'
import type { Platform } from '../types'

export type IconName =
  | 'grid' | 'box' | 'smartphone' | 'shield' | 'activity' | 'key' | 'settings'
  | 'search' | 'plus' | 'copy' | 'external' | 'trash' | 'edit' | 'back' | 'check'
  | 'upload' | 'download' | 'eye' | 'eye-off' | 'refresh' | 'qr' | 'link' | 'lock'
  | 'bell' | 'chevron-right' | 'chevron-down' | 'x' | 'sidebar' | 'logout'
  | 'command' | 'sparkles' | 'cloud' | 'hard-drive' | 'apple' | 'android'
  | 'macos' | 'windows' | 'linux' | 'alert' | 'info' | 'globe'
  | 'sun' | 'moon' | 'monitor' | 'chevrons-up-down'

const LUCIDE_MAP: Partial<Record<IconName, LucideIcon>> = {
  grid: LayoutGrid,
  box: Box,
  smartphone: Smartphone,
  shield: ShieldCheck,
  activity: Activity,
  key: KeyRound,
  settings: Settings,
  search: Search,
  plus: Plus,
  copy: Copy,
  external: ArrowUpRight,
  trash: Trash2,
  edit: Pencil,
  back: ArrowLeft,
  check: Check,
  upload: Upload,
  download: Download,
  eye: Eye,
  'eye-off': EyeOff,
  refresh: RefreshCw,
  qr: QrCode,
  link: Link2,
  lock: Lock,
  bell: Bell,
  'chevron-right': ChevronRight,
  'chevron-down': ChevronDown,
  x: X,
  sidebar: PanelLeft,
  logout: LogOut,
  command: Command,
  sparkles: Sparkles,
  cloud: Cloud,
  'hard-drive': HardDrive,
  macos: Monitor,
  linux: Terminal,
  alert: AlertTriangle,
  info: Info,
  globe: Globe,
  sun: Sun,
  moon: Moon,
  monitor: Monitor,
  'chevrons-up-down': ChevronsUpDown,
}

const OS_ICONS: Record<'apple' | 'android' | 'windows', { d: string; filled?: boolean }> = {
  apple: {
    d: 'M16.5 12.6c0-2.1 1.7-3.1 1.8-3.2-1-1.4-2.5-1.6-3-1.7-1.3-.1-2.5.8-3.1.8-.6 0-1.6-.7-2.7-.7-1.4 0-2.7.8-3.4 2.1-1.5 2.5-.4 6.2 1 8.3.7 1 1.5 2.1 2.6 2.1 1 0 1.4-.7 2.7-.7 1.3 0 1.6.7 2.7.7 1.1 0 1.8-1 2.5-2 .8-1.2 1.1-2.3 1.1-2.4 0 0-2.2-.9-2.2-3.3ZM14.4 6.3c.6-.7 1-1.7.9-2.7-.9 0-1.9.6-2.5 1.3-.5.6-1 1.6-.9 2.6 1 .1 1.9-.5 2.5-1.2Z',
    filled: true,
  },
  android: {
    d: 'M5 10h14v8a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2v-8ZM7 10a5 5 0 0 1 10 0M8 4l1.5 2M16 4l-1.5 2',
  },
  windows: {
    d: 'M3 4.5 11.2 3.3v8H3v-6.8Zm9.4-1.4L21 2v9.3h-8.6V3.1ZM3 12.6h8.2v8.1L3 19.5v-6.9Zm9.4 0H21V22l-8.6-1.2v-8.2Z',
    filled: true,
  },
}

export function Icon({ name, size = 16, className }: { name: IconName; size?: number; className?: string }) {
  const LucideComp = LUCIDE_MAP[name]
  if (LucideComp) {
    return <LucideComp size={size} strokeWidth={1.5} className={className} aria-hidden="true" />
  }
  const custom = OS_ICONS[name as keyof typeof OS_ICONS]
  if (custom.filled) {
    return (
      <svg width={size} height={size} viewBox="0 0 24 24" fill="currentColor" className={className} aria-hidden="true">
        <path d={custom.d} />
      </svg>
    )
  }
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={1.5} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">
      <path d={custom.d} />
    </svg>
  )
}

export function PlatformIcon({ platform, size = 14, className }: { platform: Platform; size?: number; className?: string }) {
  const map: Record<Platform, IconName> = { ios: 'apple', android: 'android', macos: 'macos', windows: 'windows', linux: 'linux' }
  return <Icon name={map[platform]} size={size} className={className} />
}

/** Animated checkmark stroke draw for inline state confirmation (2px optical weight). */
export function CheckDrawIcon({ size = 14 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M5 12.5 10 17.5 19.5 6.5" className="check-draw-path" />
    </svg>
  )
}

/** Monochrome geometric AOTA brand mark (24px standard, 20px compact). */
export function BrandMark({ size = 24 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 28 28" fill="none" aria-hidden="true" className="brand-mark-svg">
      <rect x="1.5" y="1.5" width="25" height="25" rx="7" fill="var(--cta-bg)" />
      <path d="M14 6.8 20.6 20.5h-3.1l-1.35-3.05h-4.3L10.5 20.5H7.4L14 6.8Zm1.15 8.2L14 12.15 12.85 15h2.3Z" fill="var(--cta-fg)" />
    </svg>
  )
}
