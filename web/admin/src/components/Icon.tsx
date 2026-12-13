import type { Platform } from '../types'

export type IconName =
  | 'grid' | 'box' | 'smartphone' | 'shield' | 'activity' | 'key' | 'settings'
  | 'search' | 'plus' | 'copy' | 'external' | 'trash' | 'edit' | 'back' | 'check'
  | 'upload' | 'download' | 'eye' | 'eye-off' | 'refresh' | 'qr' | 'link' | 'lock'
  | 'bell' | 'chevron-right' | 'chevron-down' | 'x' | 'sidebar' | 'logout'
  | 'command' | 'sparkles' | 'cloud' | 'hard-drive' | 'apple' | 'android'
  | 'macos' | 'windows' | 'linux' | 'alert' | 'info'

const PATHS: Record<IconName, { d: string; sw?: number }> = {
  grid: { d: 'M4 4h6.5v6.5H4zM13.5 4H20v6.5h-6.5zM4 13.5h6.5V20H4zM13.5 13.5H20V20h-6.5z' },
  box: { d: 'M12 3 4 7.5v9L12 21l8-4.5v-9L12 3Zm0 9 8-4.5M12 12v9M12 12 4 7.5' },
  smartphone: { d: 'M7 3h10a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2Zm5 14.5h.01' },
  shield: { d: 'M12 3 5 6v6c0 4.6 3 8.1 7 9.5 4-1.4 7-4.9 7-9.5V6l-7-3Zm-2.5 9.2 1.8 1.8 3.6-4' },
  activity: { d: 'M3 12h4l2.5-7 5 14 2.5-7H21' },
  key: { d: 'M15 7a4 4 0 1 0-3.8 5.2L4 19.4V21h3v-2h2v-2h2l1.8-1.8A4 4 0 0 0 15 7Zm.5-.5h.01' },
  settings: { d: 'M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6Zm7.4-2.5a7.7 7.7 0 0 0 0-1l2-1.5-2-3.5-2.3.8a7.4 7.4 0 0 0-.9-.5L15.8 4h-3.6l-.4 2.8a7.4 7.4 0 0 0-.9.5l-2.3-.8-2 3.5 2 1.5a7.7 7.7 0 0 0 0 1l-2 1.5 2 3.5 2.3-.8c.3.2.6.4.9.5l.4 2.8h3.6l.4-2.8c.3-.1.6-.3.9-.5l2.3.8 2-3.5-2-1.5Z' },
  search: { d: 'M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16Zm10 2-4.35-4.35' },
  plus: { d: 'M12 5v14M5 12h14' },
  copy: { d: 'M9 9h9a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H9a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2ZM5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1' },
  external: { d: 'M7 17 17 7M8 7h9v9' },
  trash: { d: 'M4 7h16M9 7V5a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2M6 7l1 13a1.5 1.5 0 0 0 1.5 1.4h7A1.5 1.5 0 0 0 17 20l1-13' },
  edit: { d: 'M12 20h9M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z' },
  back: { d: 'M19 12H5M12 19l-7-7 7-7' },
  check: { d: 'M20 6 9 17l-5-5', sw: 2.2 },
  upload: { d: 'M12 16V4M7 9l5-5 5 5M4 20h16' },
  download: { d: 'M12 4v12M7 11l5 5 5-5M4 20h16' },
  eye: { d: 'M2.5 12s3.5-6 9.5-6 9.5 6 9.5 6-3.5 6-9.5 6S2.5 12 2.5 12ZM12 9.5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5Z' },
  'eye-off': { d: 'm3 3 18 18M10.6 5.2A10.9 10.9 0 0 1 12 5c6 0 9.5 7 9.5 7a17.4 17.4 0 0 1-3.2 4M6.1 6.6C3.8 8.4 2.5 12 2.5 12s3.5 7 9.5 7c1.4 0 2.7-.4 3.9-1M9.9 9.9a3 3 0 0 0 4.2 4.2' },
  refresh: { d: 'M20 12a8 8 0 1 1-2.3-5.6M20 4v5h-5' },
  qr: { d: 'M4 4h6v6H4zM14 4h6v6h-6zM4 14h6v6H4zM14 14h2.5v2.5H14zM17.5 17.5H20V20h-2.5zM14 18.5h1.5V20H14zM18.5 14H20v1.5h-1.5z' },
  link: { d: 'M10 13a5 5 0 0 0 7.54.54l2.92-2.92a5 5 0 0 0-7.07-7.07l-1.72 1.71M14 11a5 5 0 0 0-7.54-.54l-2.92 2.92a5 5 0 0 0 7.07 7.07l1.71-1.71' },
  lock: { d: 'M6 11h12a2 2 0 0 1 2 2v6a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-6a2 2 0 0 1 2-2Zm2 0V7a4 4 0 1 1 8 0v4' },
  bell: { d: 'M18 8a6 6 0 1 0-12 0c0 7-3 8-3 8h18s-3-1-3-8Zm-4.3 12a2 2 0 0 1-3.4 0' },
  'chevron-right': { d: 'm9 18 6-6-6-6' },
  'chevron-down': { d: 'm6 9 6 6 6-6' },
  x: { d: 'M18 6 6 18M6 6l12 12' },
  sidebar: { d: 'M4 5h16a1 1 0 0 1 1 1v12a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1Zm5 0v14' },
  logout: { d: 'M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4M16 17l5-5-5-5M21 12H9' },
  command: { d: 'M18 3a3 3 0 0 0-3 3v12a3 3 0 0 0 3 3 3 3 0 0 0 3-3 3 3 0 0 0-3-3H6a3 3 0 0 0-3 3 3 3 0 0 0 3 3 3 3 0 0 0 3-3V6a3 3 0 0 0-3-3 3 3 0 0 0-3 3 3 3 0 0 0 3 3h12a3 3 0 0 0 3-3 3 3 0 0 0-3-3Z' },
  sparkles: { d: 'M12 3l1.7 5.3L19 10l-5.3 1.7L12 17l-1.7-5.3L5 10l5.3-1.7L12 3Zm6.5 13 .8 2.2 2.2.8-2.2.8-.8 2.2-.8-2.2-2.2-.8 2.2-.8.8-2.2Z' },
  cloud: { d: 'M17.5 19H7a4.5 4.5 0 0 1-.4-9A6 6 0 0 1 18.2 8.5 4 4 0 0 1 17.5 19Z' },
  'hard-drive': { d: 'M4 13h16v5a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-5Zm0 0 2.3-7A2 2 0 0 1 8.2 4.5h7.6a2 2 0 0 1 1.9 1.5L20 13M8 16.5h.01M12 16.5h.01' },
  apple: { d: 'M15.2 4.5c.8-1 1.3-2.2 1.1-3.5-1.1.1-2.4.8-3.1 1.7-.7.8-1.3 2.1-1.1 3.3 1.2.1 2.4-.6 3.1-1.5ZM18.8 17.2c-.6 1.2-1.3 2.5-2.3 2.5-1 0-1.3-.6-2.5-.6s-1.6.6-2.5.6c-1 0-1.8-1.3-2.4-2.5-1.3-2.4-1.5-5.3-.6-6.9.7-1.1 1.9-1.8 3.2-1.8 1 0 1.9.7 2.5.7.6 0 1.7-.8 2.9-.7.5 0 1.9.2 2.8 1.5-2.5 1.4-2.1 4.8.4 5.8-.4.9-.8 1.7-1.5 2.4Z', sw: 1.65 },
  android: { d: 'M7 11h10v6a2 2 0 0 1-2 2H9a2 2 0 0 1-2-2v-6Zm0 0a5 5 0 0 1 10 0M9 5.5 7.5 3.5M15 5.5l1.5-2M9.8 8.5h.01M14.2 8.5h.01' },
  macos: { d: 'M4 5.5A1.5 1.5 0 0 1 5.5 4h13A1.5 1.5 0 0 1 20 5.5v9a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 14.5v-9ZM9 20h6M12 16v4' },
  windows: { d: 'M4 5.5 11 4.5v7H4v-6ZM13 4.2 20 3.2v8.3h-7V4.2ZM4 13.5h7v6.8L4 19.3v-5.8ZM13 13.5h7v7.5l-7-1v-6.5Z', sw: 1.6 },
  linux: { d: 'M4 17l4-4-4-4M12 19h8' },
  alert: { d: 'M12 9v4M12 17h.01M10.3 3.9 2.6 17.3A2 2 0 0 0 4.3 20.3h15.4a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0Z' },
  info: { d: 'M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18Zm0-13h.01M12 11v5' },
}

export function Icon({ name, size = 16, className }: { name: IconName; size?: number; className?: string }) {
  const { d, sw = 1.75 } = PATHS[name]
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={sw} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">
      <path d={d} />
    </svg>
  )
}

export function PlatformIcon({ platform, size = 15, className }: { platform: Platform; size?: number; className?: string }) {
  const map: Record<Platform, IconName> = { ios: 'apple', android: 'android', macos: 'macos', windows: 'windows', linux: 'linux' }
  return <Icon name={map[platform]} size={size} className={className} />
}

/** Animated checkmark stroke draw for inline state morph (Dinggao Spec 020). */
export function CheckDrawIcon({ size = 15 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2.4} strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M5 12.5 10 17.5 19.5 6.5" className="check-draw-path" />
    </svg>
  )
}

/** Monochrome geometric AOTA brand mark (optical balance at 20px-48px). */
export function BrandMark({ size = 22 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 28 28" fill="none" aria-hidden="true" className="brand-mark-svg">
      <rect x="1.5" y="1.5" width="25" height="25" rx="7.5" fill="currentColor" />
      <path d="M14 6.8 20.6 20.5h-3.1l-1.35-3.05h-4.3L10.5 20.5H7.4L14 6.8Zm1.15 8.2L14 12.15 12.85 15h2.3Z" fill="var(--brand-mark-cutout, #ffffff)" />
    </svg>
  )
}
