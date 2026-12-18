import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { AppIcon } from './AppIcon'
import { BrandMark, Icon } from './Icon'
import { LanguageToggle } from './LanguageToggle'
import { ThemeToggle } from './ThemeToggle'
import { unlockProduct } from '../lib/api'
import { joinClasses } from '../lib/format'
import { trackTelemetry } from '../lib/telemetry'
import type { AccessMode, ProductInfo } from '../types'

/** Shown instead of the install page until the visitor has access. */
export function AccessGate({
  productKey, product, mode, shareInvalid, onUnlocked,
}: {
  productKey: string
  product: ProductInfo
  mode: AccessMode
  shareInvalid: boolean
  onUnlocked: () => void
}) {
  const { t } = useTranslation()
  const [password, setPassword] = useState('')
  const [revealed, setRevealed] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!password || busy) return
    setBusy(true); setError('')
    try {
      await unlockProduct(productKey, { password })
      trackTelemetry({ type: 'gate.unlock_ok', productID: product.id, status: 'ok', extra: { mode } })
      onUnlocked()
    } catch (err) {
      trackTelemetry({ type: 'gate.unlock_failed', productID: product.id, status: 'failed', errorCode: 'UNLOCK_FAILED', extra: { mode } })
      setError(err instanceof Error ? err.message : t('common.verifyFailedRetry'))
      setBusy(false)
    }
  }

  const askPassword = mode === 'password'
  const meta = shareInvalid ? t('gate.shareInvalidMeta') : askPassword ? t('gate.passwordMeta') : t('gate.linkOnlyMeta')

  return (
    <div className="gate-shell">
      <header className="m-top gate-top">
        <span className="brand-lockup">
          <BrandMark size={20} />
          <span className="wordmark">AOTA</span>
        </span>
        <div className="m-top-right">
          <span className="status-pill status-pill--muted">
            <Icon name="lock" size={14} />
            <span>{t('gate.protectedBadge')}</span>
          </span>
          <ThemeToggle variant="icon" />
          <LanguageToggle variant="icon" />
        </div>
      </header>
      <main className="gate-stage">
        <section className="gate-card">
          <AppIcon product={product} className="app-icon app-icon--state" faded={!askPassword} />
          <div className="gate-heading">
            <h1 className="m-app-name">{product.name}</h1>
            <p className="gate-note">{meta}</p>
          </div>
          {askPassword ? (
            <form className="gate-form" onSubmit={submit}>
              {shareInvalid ? <p className="gate-note">{t('gate.shareInvalidFallback')}</p> : null}
              <div className="gate-input-wrap">
                <input
                  className={joinClasses(
                    'gate-input',
                    Boolean(password) && 'gate-input--with-eye',
                    Boolean(error) && 'gate-input--error',
                  )}
                  type={revealed ? 'text' : 'password'}
                  value={password}
                  onChange={(e) => { setPassword(e.target.value); if (error) setError('') }}
                  placeholder={t('gate.passwordPlaceholder')}
                  aria-label={t('gate.passwordAria')}
                  aria-invalid={Boolean(error)}
                  autoComplete="current-password"
                  autoFocus
                />
                {password ? (
                  <button
                    type="button"
                    className="gate-eye"
                    onClick={() => setRevealed((v) => !v)}
                    aria-label={revealed ? t('gate.hidePassword') : t('gate.showPassword')}
                  >
                    <Icon name={revealed ? 'eye-off' : 'eye'} size={16} />
                  </button>
                ) : null}
              </div>
              {error ? <div className="callout callout--danger callout--center" role="alert">{error}</div> : null}
              <button type="submit" className="cta cta--primary cta--wide" disabled={busy || !password}>
                <span>{busy ? t('gate.verifying') : t('gate.unlockEnter')}</span>
              </button>
            </form>
          ) : (
            <p className="gate-note">
              {shareInvalid ? t('gate.linkExpiredNote') : t('gate.linkRequiredNote')}
            </p>
          )}
        </section>
      </main>
    </div>
  )
}
