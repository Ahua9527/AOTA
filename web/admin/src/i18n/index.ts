import i18n from 'i18next'
import { initReactI18next } from 'react-i18next'
import zhCN from './zh-CN'
import en from './en'

export type Locale = 'zh-CN' | 'en'

export const LOCALE_STORAGE_KEY = 'aota_locale'

function normalizeLocale(raw?: string | null): Locale | null {
  if (!raw) return null
  const low = raw.trim().toLowerCase()
  if (low.startsWith('zh')) return 'zh-CN'
  if (low.startsWith('en')) return 'en'
  return null
}

function detectInitialLocale(): Locale {
  try {
    const param = new URLSearchParams(window.location.search).get('lang')
    const fromQuery = normalizeLocale(param)
    if (fromQuery) {
      localStorage.setItem(LOCALE_STORAGE_KEY, fromQuery)
      return fromQuery
    }
    const stored = normalizeLocale(localStorage.getItem(LOCALE_STORAGE_KEY))
    if (stored) return stored
  } catch {
    // ignore storage / URL access errors
  }
  return normalizeLocale(typeof navigator !== 'undefined' ? navigator.language : '') || 'zh-CN'
}

const initialLocale = detectInitialLocale()

void i18n.use(initReactI18next).init({
  resources: {
    'zh-CN': { translation: zhCN },
    en: { translation: en },
  },
  lng: initialLocale,
  fallbackLng: 'zh-CN',
  interpolation: { escapeValue: false },
})

if (typeof document !== 'undefined') {
  document.documentElement.lang = initialLocale
}

export function setLocale(next: Locale): void {
  void i18n.changeLanguage(next)
  try { localStorage.setItem(LOCALE_STORAGE_KEY, next) } catch { /* ignore */ }
  if (typeof document !== 'undefined') {
    document.documentElement.lang = next
  }
}

export function getLocale(): Locale {
  return i18n.language === 'en' ? 'en' : 'zh-CN'
}

export default i18n
