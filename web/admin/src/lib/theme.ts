import { useEffect, useState } from 'react'

export type ThemeMode = 'system' | 'light' | 'dark'
export type ResolvedTheme = 'light' | 'dark'

const STORAGE_KEY = 'aota_theme'
const CHANGE_EVENT = 'aota:theme-change'

function readStoredMode(): ThemeMode {
  try {
    const q = new URLSearchParams(window.location.search).get('theme')
    if (q === 'light' || q === 'dark' || q === 'system') return q
  } catch {
    // ignore URL errors
  }
  try {
    const v = window.localStorage.getItem(STORAGE_KEY)
    if (v === 'light' || v === 'dark' || v === 'system') return v
  } catch {
    // ignore storage errors
  }
  return 'system'
}

export function getSystemTheme(): ResolvedTheme {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return 'light'
  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

export function resolveTheme(mode: ThemeMode): ResolvedTheme {
  return mode === 'system' ? getSystemTheme() : mode
}

export function applyTheme(mode: ThemeMode): ResolvedTheme {
  const resolved = resolveTheme(mode)
  if (typeof document !== 'undefined') {
    document.documentElement.dataset.theme = resolved
    document.documentElement.style.colorScheme = resolved
    const meta = document.querySelector<HTMLMetaElement>('meta[name="theme-color"]')
    if (meta) meta.content = resolved === 'dark' ? '#0b0b0d' : '#ffffff'
  }
  return resolved
}

export function getThemeMode(): ThemeMode {
  return readStoredMode()
}

export function setThemeMode(mode: ThemeMode): void {
  try {
    window.localStorage.setItem(STORAGE_KEY, mode)
  } catch {
    // ignore storage errors
  }
  applyTheme(mode)
  window.dispatchEvent(new CustomEvent(CHANGE_EVENT, { detail: mode }))
}

export function initTheme(): void {
  applyTheme(readStoredMode())
}

export function useTheme(): { mode: ThemeMode; resolved: ResolvedTheme; setMode: (next: ThemeMode) => void } {
  const [mode, setModeState] = useState<ThemeMode>(() => readStoredMode())
  const [resolved, setResolved] = useState<ResolvedTheme>(() => applyTheme(readStoredMode()))

  useEffect(() => {
    const sync = () => {
      const nextMode = readStoredMode()
      setModeState(nextMode)
      setResolved(applyTheme(nextMode))
    }

    const mq = typeof window.matchMedia === 'function' ? window.matchMedia('(prefers-color-scheme: dark)') : null
    const onSystemChange = () => {
      const current = readStoredMode()
      if (current === 'system') setResolved(applyTheme('system'))
    }
    const onStorage = (e: StorageEvent) => {
      if (e.key === STORAGE_KEY) sync()
    }

    window.addEventListener(CHANGE_EVENT, sync)
    window.addEventListener('storage', onStorage)
    mq?.addEventListener?.('change', onSystemChange)
    return () => {
      window.removeEventListener(CHANGE_EVENT, sync)
      window.removeEventListener('storage', onStorage)
      mq?.removeEventListener?.('change', onSystemChange)
    }
  }, [])

  return { mode, resolved, setMode: setThemeMode }
}
