import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'
import { useTheme } from '../lib/theme'

export function ThemeToggle({ variant = 'pill' }: { variant?: 'pill' | 'icon' }) {
  const { t } = useTranslation()
  const { resolved, setMode } = useTheme()
  const next = resolved === 'dark' ? 'light' : 'dark'
  const label = resolved === 'dark' ? t('common.switchToLight') : t('common.switchToDark')

  return (
    <button
      type="button"
      className={joinClasses(variant === 'pill' ? 'd-pill-btn d-pill-btn--ghost theme-pill' : 'icon-btn')}
      onClick={() => setMode(next)}
      aria-label={label}
      title={label}
    >
      <Icon name={resolved === 'dark' ? 'sun' : 'moon'} size={variant === 'pill' ? 14 : 17} />
    </button>
  )
}
