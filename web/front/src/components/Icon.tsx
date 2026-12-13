import type { Platform } from '../types'

export type IconName =
  | 'share' | 'download' | 'check' | 'safari' | 'chevron' | 'copy' | 'lock' | 'shield'
  | 'clock' | 'external' | 'refresh' | 'alert' | 'x' | 'eye' | 'eye-off' | 'layers'
  | 'apple' | 'android' | 'macos' | 'windows' | 'linux' | 'arrow-up-right'

const PATHS: Record<IconName, { d: string; sw?: number }> = {
  share: { d: 'M4 12v8a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-8M16 6l-4-4-4 4M12 2v13' },
  download: { d: 'M12 3v12M7 10l5 5 5-5M4 19h16' },
  check: { d: 'M20 6 9 17l-5-5', sw: 2.4 },
  safari: { d: 'M7 17 17 7M7 7h10v10', sw: 2.2 },
  chevron: { d: 'm9 18 6-6-6-6' },
  copy: { d: 'M9 9h9a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H9a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2ZM5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1' },
  lock: { d: 'M6 11h12a2 2 0 0 1 2 2v6a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-6a2 2 0 0 1 2-2Zm2 0V7a4 4 0 1 1 8 0v4' },
  shield: { d: 'M12 3 5 6v6c0 4.6 3 8.1 7 9.5 4-1.4 7-4.9 7-9.5V6l-7-3Zm-2.5 9.2 1.8 1.8 3.6-4' },
  clock: { d: 'M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18Zm0-13v4l3 2' },
  external: { d: 'M7 17 17 7M8 7h9v9' },
  refresh: { d: 'M20 12a8 8 0 1 1-2.3-5.6M20 4v5h-5' },
  alert: { d: 'M12 9v4M12 17h.01M10.3 3.9 2.6 17.3A2 2 0 0 0 4.3 20.3h15.4a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0Z' },
  x: { d: 'M18 6 6 18M6 6l12 12' },
  eye: { d: 'M2.5 12s3.5-6 9.5-6 9.5 6 9.5 6-3.5 6-9.5 6S2.5 12 2.5 12ZM12 9.5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5Z' },
  'eye-off': { d: 'm3 3 18 18M10.6 5.2A10.9 10.9 0 0 1 12 5c6 0 9.5 7 9.5 7a17.4 17.4 0 0 1-3.2 4M6.1 6.6C3.8 8.4 2.5 12 2.5 12s3.5 7 9.5 7c1.4 0 2.7-.4 3.9-1M9.9 9.9a3 3 0 0 0 4.2 4.2' },
  layers: { d: 'm12 3 9 4.5-9 4.5-9-4.5L12 3Zm0 9 9 4.5-9 4.5-9-4.5' },
  apple: { d: 'M15.2 4.5c.8-1 1.3-2.2 1.1-3.5-1.1.1-2.4.8-3.1 1.7-.7.8-1.3 2.1-1.1 3.3 1.2.1 2.4-.6 3.1-1.5ZM18.8 17.2c-.6 1.2-1.3 2.5-2.3 2.5-1 0-1.3-.6-2.5-.6s-1.6.6-2.5.6c-1 0-1.8-1.3-2.4-2.5-1.3-2.4-1.5-5.3-.6-6.9.7-1.1 1.9-1.8 3.2-1.8 1 0 1.9.7 2.5.7.6 0 1.7-.8 2.9-.7.5 0 1.9.2 2.8 1.5-2.5 1.4-2.1 4.8.4 5.8-.4.9-.8 1.7-1.5 2.4Z', sw: 1.65 },
  android: { d: 'M7 11h10v6a2 2 0 0 1-2 2H9a2 2 0 0 1-2-2v-6Zm0 0a5 5 0 0 1 10 0M9 5.5 7.5 3.5M15 5.5l1.5-2M9.8 8.5h.01M14.2 8.5h.01' },
  macos: { d: 'M4 5.5A1.5 1.5 0 0 1 5.5 4h13A1.5 1.5 0 0 1 20 5.5v9a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 14.5v-9ZM9 20h6M12 16v4' },
  windows: { d: 'M4 5.5 11 4.5v7H4v-6ZM13 4.2 20 3.2v8.3h-7V4.2ZM4 13.5h7v6.8L4 19.3v-5.8ZM13 13.5h7v7.5l-7-1v-6.5Z', sw: 1.6 },
  linux: { d: 'M4 17l4-4-4-4M12 19h8' },
  'arrow-up-right': { d: 'M7 17 17 7M7 7h10v10', sw: 2 },
}

export function Icon({ name, size = 18, className }: { name: IconName; size?: number; className?: string }) {
  const { d, sw = 1.8 } = PATHS[name]
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={sw} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">
      <path d={d} />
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
      <path d="M14 6.8 20.6 20.5h-3.1l-1.35-3.05h-4.3L10.5 20.5H7.4L14 6.8Zm1.15 8.2L14 12.15 12.85 15h2.3Z" fill="#ffffff" />
    </svg>
  )
}
