import i18n from '../i18n'
import type { Platform, ProvisioningProfile } from '../types'

const PLATFORMS: Record<Platform, string> = { ios: 'iOS', android: 'Android', macos: 'macOS', windows: 'Windows', linux: 'Linux' }
const GLYPHS = ['#3895ff', '#3dd68c', '#ff8a3d', '#c792ff', '#d6d9e0', '#ffb84d']
const pad = (n: number) => String(n).padStart(2, '0')
const parseDate = (v?: string) => { if (!v) return null; const d = new Date(v); return Number.isNaN(d.getTime()) ? null : d }

export const platformLabel = (p: string) => PLATFORMS[p as Platform] || p

// iOS builds report which devices they support; older builds without it are shown as iOS.
export const iosPlatformLabel = (family?: string) => (family === 'ipad' ? 'iPadOS' : family === 'iphone,ipad' ? 'iOS · iPadOS' : 'iOS')

// A parsed APK reports its minSdk API level as "Android 26"; people know the version, "Android 8.0".
const ANDROID_VERSIONS: Record<string, string> = {
  21: '5.0', 22: '5.1', 23: '6.0', 24: '7.0', 25: '7.1', 26: '8.0', 27: '8.1', 28: '9',
  29: '10', 30: '11', 31: '12', 32: '12L', 33: '13', 34: '14', 35: '15', 36: '16',
}
export function parsedMinOSLabel(v?: string): string {
  const api = /^Android\s+(\d+)$/i.exec(v || '')?.[1]
  return api ? `Android ${ANDROID_VERSIONS[api] || `API ${api}`}` : v || ''
}

const KNOWN_EVENTS = new Set([
  'visit', 'page.blocked', 'gate.unlock_ok', 'gate.unlock_failed',
  'click', 'download', 'download.failed', 'install', 'install.retry', 'install.switch_public',
  'install.issue_feedback', 'manifest.fetch', 'lan.probe',
  'bind', 'profile.redownload', 'enroll.skip_direct',
  'udid.profile_served', 'udid.callback_ok', 'udid.callback_failed', 'udid.claim_ok', 'udid.claim_failed',
  'device.pending', 'apple.register_ok', 'apple.register_failed',
  'waiting.entered', 'waiting.recheck',
  'upload', 'upload.s3_synced', 'resign', 'resign_failed',
])
export const eventTypeLabel = (t: string) => (KNOWN_EVENTS.has(t) ? i18n.t(`events.${t}`) : t)
export function formatDurationMs(ms?: number): string {
  if (!ms || ms <= 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  const sec = ms / 1000
  if (sec < 60) return `${sec.toFixed(sec >= 10 ? 0 : 1)}s`
  const mins = Math.floor(sec / 60)
  const remSec = Math.round(sec % 60)
  if (mins < 60) return `${mins}m ${String(remSec).padStart(2, '0')}s`
  const hrs = Math.floor(mins / 60)
  const remMin = mins % 60
  return `${hrs}h ${String(remMin).padStart(2, '0')}m`
}
export const joinClasses = (...parts: Array<string | false | null | undefined>) => parts.filter(Boolean).join(' ')
export const slugify = (v: string) => v.trim().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '')
export const firstLine = (v?: string) => v?.split(/\r?\n/).map((s) => s.replace(/^\s*[-*•]\s*/, '').trim()).find(Boolean) || ''
export const releaseLabel = (v?: string, b?: number) => (!v ? '' : b ? `${v} · Build ${b}` : v)
export const formatShortDate = (v?: string) => { const d = parseDate(v); return d ? `${pad(d.getMonth() + 1)}-${pad(d.getDate())}` : '' }
export const formatDateTime = (v?: string) => { const d = parseDate(v); return d ? `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}` : '' }
export const isProfileExpired = (p?: ProvisioningProfile) => { if (!p?.expiration_date) return false; const t = new Date(p.expiration_date).getTime(); return Number.isFinite(t) && t < Date.now() }

export function formatBytes(bytes?: number): string {
  if (!bytes || bytes <= 0) return ''
  const units = ['B', 'KB', 'MB', 'GB']
  let v = bytes, u = 0
  while (v >= 1024 && u < 3) { v /= 1024; u++ }
  return `${v.toFixed(v >= 100 || u === 0 ? 0 : 1)} ${units[u]}`
}

export function formatSpeedBps(bps?: number): string {
  if (!bps || bps <= 0) return '—'
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s']
  let v = bps, u = 0
  while (v >= 1024 && u < 3) { v /= 1024; u++ }
  return `${v.toFixed(v >= 100 || u === 0 ? 0 : 1)} ${units[u]}`
}

export function relativeDate(v?: string): string {
  const d = parseDate(v)
  if (!d) return ''
  const now = new Date()
  const days = Math.round((new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime() - new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()) / 86400000)
  if (days <= 0) return i18n.t('common.today')
  if (days === 1) return i18n.t('common.yesterday')
  if (days < 7) return i18n.t('common.daysAgo', { count: days })
  return formatShortDate(v)
}

export function glyphColor(v: string): string {
  let h = 0
  for (let i = 0; i < v.length; i++) h = (h * 31 + v.charCodeAt(i)) >>> 0
  return GLYPHS[h % GLYPHS.length]
}
