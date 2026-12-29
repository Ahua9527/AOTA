import type { Platform } from '../types'

export type IconName =
  | 'share' | 'download' | 'check' | 'safari' | 'chevron' | 'copy' | 'lock' | 'shield'
  | 'clock' | 'refresh' | 'alert' | 'package' | 'x' | 'eye' | 'eye-off' | 'layers'
  | 'apple' | 'android' | 'macos' | 'windows' | 'linux' | 'arrow-up-right' | 'globe'
  | 'sun' | 'moon'

type SvgNode =
  | readonly ['path', string]
  | readonly ['circle', number, number, number]
  | readonly ['rect', number, number, number, number, number?, number?]
  | readonly ['line', number, number, number, number]
  | readonly ['polyline', string]

// Exact Lucide 24x24 geometry inlined to eliminate 2,198+ lucide-react barrel module transforms.
const ARROW_UP_RIGHT_NODES: readonly SvgNode[] = [
  ['path', 'M7 7h10v10'],
  ['path', 'M7 17 17 7'],
]

const STROKE_ICONS: Partial<Record<IconName, readonly SvgNode[]>> = {
  share: [
    ['path', 'M12 2v13'],
    ['path', 'm16 6-4-4-4 4'],
    ['path', 'M4 12v8a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-8'],
  ],
  download: [
    ['path', 'M12 15V3'],
    ['path', 'M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4'],
    ['path', 'm7 10 5 5 5-5'],
  ],
  check: [['path', 'M20 6 9 17l-5-5']],
  safari: ARROW_UP_RIGHT_NODES,
  'arrow-up-right': ARROW_UP_RIGHT_NODES,
  chevron: [['path', 'm9 18 6-6-6-6']],
  copy: [
    ['rect', 8, 8, 14, 14, 2, 2],
    ['path', 'M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2'],
  ],
  lock: [
    ['rect', 3, 11, 18, 11, 2, 2],
    ['path', 'M7 11V7a5 5 0 0 1 10 0v4'],
  ],
  shield: [
    ['path', 'M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z'],
    ['path', 'm9 12 2 2 4-4'],
  ],
  clock: [
    ['circle', 12, 12, 10],
    ['path', 'M12 6v6l4 2'],
  ],
  refresh: [
    ['path', 'M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8'],
    ['path', 'M21 3v5h-5'],
    ['path', 'M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16'],
    ['path', 'M8 16H3v5'],
  ],
  alert: [
    ['path', 'm21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3'],
    ['path', 'M12 9v4'],
    ['path', 'M12 17h.01'],
  ],
  package: [
    ['path', 'M11 21.73a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73z'],
    ['path', 'M12 22V12'],
    ['polyline', '3.29 7 12 12 20.71 7'],
    ['path', 'm7.5 4.27 9 5.15'],
  ],
  x: [
    ['path', 'M18 6 6 18'],
    ['path', 'm6 6 12 12'],
  ],
  eye: [
    ['path', 'M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0'],
    ['circle', 12, 12, 3],
  ],
  'eye-off': [
    ['path', 'M10.733 5.076a10.744 10.744 0 0 1 11.205 6.575 1 1 0 0 1 0 .696 10.8 10.8 0 0 1-1.444 2.49'],
    ['path', 'M14.084 14.158a3 3 0 0 1-4.242-4.242'],
    ['path', 'M17.479 17.499a10.75 10.75 0 0 1-15.417-5.151 1 1 0 0 1 0-.696 10.75 10.75 0 0 1 4.446-5.143'],
    ['path', 'm2 2 20 20'],
  ],
  layers: [
    ['path', 'M12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83z'],
    ['path', 'M2 12a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 12'],
    ['path', 'M2 17a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 17'],
  ],
  macos: [
    ['rect', 2, 3, 20, 14, 2],
    ['line', 8, 21, 16, 21],
    ['line', 12, 17, 12, 21],
  ],
  linux: [
    ['path', 'M12 19h8'],
    ['path', 'm4 17 6-6-6-6'],
  ],
  globe: [
    ['circle', 12, 12, 10],
    ['path', 'M12 2a14.5 14.5 0 0 0 0 20 14.5 14.5 0 0 0 0-20'],
    ['path', 'M2 12h20'],
  ],
  sun: [
    ['circle', 12, 12, 4],
    ['path', 'M12 2v2'],
    ['path', 'M12 20v2'],
    ['path', 'm4.93 4.93 1.41 1.41'],
    ['path', 'm17.66 17.66 1.41 1.41'],
    ['path', 'M2 12h2'],
    ['path', 'M20 12h2'],
    ['path', 'm6.34 17.66-1.41 1.41'],
    ['path', 'm19.07 4.93-1.41 1.41'],
  ],
  moon: [
    ['path', 'M20.985 12.486a9 9 0 1 1-9.473-9.472c.405-.022.617.46.402.803a6 6 0 0 0 8.268 8.268c.344-.215.825-.004.803.401'],
  ],
  android: [
    ['path', 'M6 12h12v6a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2v-6ZM6 12a6 6 0 0 1 12 0M8.5 6.5L7 4M15.5 6.5L17 4M9.5 9.5h.01M14.5 9.5h.01'],
  ],
}

const FILLED_ICONS: Partial<Record<IconName, string>> = {
  apple: 'M16.5 12.6c0-2.1 1.7-3.1 1.8-3.2-1-1.4-2.5-1.6-3-1.6-1.3-.1-2.5.8-3.1.8-.6 0-1.6-.8-2.7-.7-1.4 0-2.7.8-3.4 2-1.5 2.5-.4 6.2 1 8.2.7 1 1.5 2.1 2.6 2 1 0 1.4-.7 2.7-.7 1.3 0 1.6.7 2.7.7 1.1 0 1.8-1 2.5-2 .8-1.1 1.1-2.2 1.1-2.3-.1 0-2.2-.8-2.2-3.2ZM14.4 6.4c.6-.7 1-1.7.9-2.7-.9 0-1.9.6-2.5 1.3-.5.6-1 1.6-.9 2.6 1 .1 1.9-.5 2.5-1.2Z',
  windows: 'M3 5.5l7.5-1v7.2H3V5.5Zm8.8-1.2L21 3v8.7h-9.2V4.3ZM3 12.8h7.5V20L3 19v-6.2Zm8.8 0H21V21l-9.2-1.3v-6.9Z',
}

function renderSvgNode(node: SvgNode, idx: number) {
  switch (node[0]) {
    case 'path':
      return <path key={idx} d={node[1]} />
    case 'circle':
      return <circle key={idx} cx={node[1]} cy={node[2]} r={node[3]} />
    case 'rect':
      return <rect key={idx} x={node[1]} y={node[2]} width={node[3]} height={node[4]} rx={node[5]} ry={node[6]} />
    case 'line':
      return <line key={idx} x1={node[1]} y1={node[2]} x2={node[3]} y2={node[4]} />
    case 'polyline':
      return <polyline key={idx} points={node[1]} />
  }
}

export function Icon({ name, size = 16, className }: { name: IconName; size?: number; className?: string }) {
  const filled = FILLED_ICONS[name]
  if (filled) {
    return (
      <svg width={size} height={size} viewBox="0 0 24 24" fill="currentColor" className={className} aria-hidden="true">
        <path d={filled} />
      </svg>
    )
  }
  const nodes = STROKE_ICONS[name]
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={1.5} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">
      {nodes?.map(renderSvgNode)}
    </svg>
  )
}

export function PlatformIcon({ platform, size = 20, className }: { platform: Platform; size?: number; className?: string }) {
  const map: Record<Platform, IconName> = { ios: 'apple', android: 'android', macos: 'macos', windows: 'windows', linux: 'linux' }
  return <Icon name={map[platform]} size={size} className={className} />
}

export function CheckDrawIcon({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M5 12.5 10 17.5 19.5 6.5" />
    </svg>
  )
}

export function BrandMark({ size = 24 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 28 28" fill="none" aria-hidden="true" className="brand-mark-svg">
      <rect x="1.5" y="1.5" width="25" height="25" rx="7" fill="var(--cta-bg)" />
      <path d="M14 6.8 20.6 20.5h-3.1l-1.35-3.05h-4.3L10.5 20.5H7.4L14 6.8Zm1.15 8.2L14 12.15 12.85 15h2.3Z" fill="var(--cta-fg)" />
    </svg>
  )
}
