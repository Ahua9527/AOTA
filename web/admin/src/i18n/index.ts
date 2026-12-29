import i18n from 'i18next'
import { initReactI18next } from 'react-i18next'

export type Locale = 'zh-CN' | 'en'

export const LOCALE_STORAGE_KEY = 'aota_locale'

type LocaleResource = Record<string, unknown>

const LOCALE_LOADERS: Record<Locale, () => Promise<{ default: LocaleResource }>> = {
  'zh-CN': () => import('./zh-CN'),
  en: () => import('./en'),
}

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

if (typeof document !== 'undefined') {
  document.documentElement.lang = initialLocale
}

let initPromise: Promise<void> | null = null
let localeSeq = 0

async function loadLocaleBundle(locale: Locale): Promise<LocaleResource> {
  const mod = await LOCALE_LOADERS[locale]()
  return mod.default
}

export function initI18n(): Promise<void> {
  if (initPromise) return initPromise
  initPromise = (async () => {
    const bundle = await loadLocaleBundle(initialLocale)
    await i18n.use(initReactI18next).init({
      resources: {
        [initialLocale]: { translation: bundle },
      },
      lng: initialLocale,
      fallbackLng: initialLocale,
      interpolation: { escapeValue: false },
    })
  })()
  return initPromise
}

export async function setLocale(next: Locale): Promise<void> {
  const seq = ++localeSeq
  await initI18n()
  if (!i18n.hasResourceBundle(next, 'translation')) {
    const bundle = await loadLocaleBundle(next)
    if (seq !== localeSeq) return
    i18n.addResourceBundle(next, 'translation', bundle, true, true)
  }
  if (seq !== localeSeq) return
  await i18n.changeLanguage(next)
  try { localStorage.setItem(LOCALE_STORAGE_KEY, next) } catch { /* ignore */ }
  if (typeof document !== 'undefined') {
    document.documentElement.lang = next
  }
}

export function getLocale(): Locale {
  return (i18n.language || initialLocale) === 'en' ? 'en' : 'zh-CN'
}

export default i18n
