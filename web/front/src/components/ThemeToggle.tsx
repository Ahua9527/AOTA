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
      className={joinClasses(variant === 'pill' ? 'ctrl-icon-btn' : 'm-ctrl-btn m-ctrl-btn--icon')}
      onClick={() => setMode(next)}
      aria-label={label}
      title={label}
    >
      <Icon name={resolved === 'dark' ? 'sun' : 'moon'} size={16} />
    </button>
  )
}
