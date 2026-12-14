import { useTranslation } from 'react-i18next'
import { getLocale, setLocale } from '../i18n'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'

export function LanguageToggle({ variant = 'pill' }: { variant?: 'pill' | 'icon' }) {
  const { t, i18n } = useTranslation()
  const current = i18n.language === 'en' ? 'en' : getLocale()
  const next = current === 'en' ? 'zh-CN' : 'en'

  return (
    <button
      type="button"
      className={joinClasses(variant === 'pill' ? 'd-pill-btn d-pill-btn--ghost lang-pill' : 'lang-icon-btn')}
      onClick={() => setLocale(next)}
      aria-label={t('common.language')}
      title={current === 'en' ? '切换为简体中文' : 'Switch to English'}
    >
      <Icon name="globe" size={14} />
      <span>{current === 'en' ? '中' : 'EN'}</span>
    </button>
  )
}
