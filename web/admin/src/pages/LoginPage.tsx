import { useRef, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { BrandMark, Icon } from '../components/Icon'
import { LanguageMenu } from '../components/Primitives'
import { ApiError, setToken, verifyToken } from '../lib/api'
import { joinClasses } from '../lib/format'

export function LoginPage({ onLogin, notice }: { onLogin: () => void; notice?: string }) {
  const { t } = useTranslation()
  const inputRef = useRef<HTMLInputElement>(null)
  const [token, setTokenValue] = useState('')
  const [revealed, setRevealed] = useState(false)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [shake, setShake] = useState(false)

  function fail(msg: string) {
    setError(msg)
    setShake(true)
    window.setTimeout(() => setShake(false), 380)
  }

  async function pasteToken() {
    setError('')
    if (!navigator.clipboard?.readText) {
      fail(t('login.errPasteUnsupported'))
      inputRef.current?.focus()
      return
    }
    try {
      const text = (await navigator.clipboard.readText()).trim()
      if (!text) fail(t('login.errClipboardEmpty'))
      else setTokenValue(text)
    } catch {
      fail(t('login.errClipboardRead'))
    }
    inputRef.current?.focus()
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    const value = token.trim()
    if (!value) { fail(t('login.errEmptyToken')); return }
    setBusy(true); setError('')
    try {
      await verifyToken(value)
      setToken(value)
      onLogin()
    } catch (err) {
      fail(err instanceof ApiError && err.status === 403 ? t('login.errInvalidToken') : err instanceof Error ? err.message : t('login.errVerifyFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="login-page">
      <div className="login-ambient" aria-hidden="true" />
      <header className="login-top">
        <div className="brand-lockup">
          <BrandMark size={24} />
          <span className="brand-name">AOTA</span>
        </div>
        <div className="login-top-right">
          <span className="login-top-badge">{t('login.badge')}</span>
          <LanguageMenu compact />
        </div>
      </header>
      <main className="login-main">
        <section className={joinClasses('login-card', shake && 'anim-shake')}>
          <div className="login-card-head">
            <span className="login-eyebrow">{t('login.eyebrow')}</span>
            <h1 className="login-title">{t('login.title')}</h1>
            <p className="login-sub">
              {t('login.subtitlePrefix')}<code>ffp_</code>{t('login.subtitleSuffix')}
            </p>
          </div>
          {notice ? (
            <div className="callout callout--warn" role="status">
              <Icon name="alert" size={15} />
              <span>{notice}</span>
            </div>
          ) : null}
          <form className="login-form" onSubmit={submit}>
            <div className="field">
              <label className="field-label-text" htmlFor="admin-token">{t('login.tokenLabel')}</label>
              <div className={joinClasses('token-field', token && 'token-field--filled')}>
                <input
                  ref={inputRef}
                  id="admin-token"
                  name="admin-token"
                  className="input input--lg input--mono"
                  type={revealed ? 'text' : 'password'}
                  value={token}
                  placeholder={t('login.tokenPlaceholder')}
                  autoFocus
                  autoComplete="off"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  inputMode="text"
                  enterKeyHint="go"
                  aria-invalid={error ? true : undefined}
                  aria-describedby={error ? 'login-error' : undefined}
                  onChange={(e) => {
                    const v = e.target.value
                    setTokenValue(v)
                    if (!v) setRevealed(false)
                    if (error) setError('')
                  }}
                />
                <div className="token-actions">
                  {token ? (
                    <button
                      type="button"
                      className="token-action"
                      onClick={() => setRevealed((v) => !v)}
                      aria-label={revealed ? t('login.hideToken') : t('login.showToken')}
                      aria-pressed={revealed}
                    >
                      <Icon name={revealed ? 'eye-off' : 'eye'} size={16} />
                    </button>
                  ) : null}
                  <button type="button" className="token-action token-action--paste" onClick={() => void pasteToken()}>
                    {t('login.paste')}
                  </button>
                </div>
              </div>
            </div>
            {error ? <p className="form-error" id="login-error" role="alert">{error}</p> : null}
            <button type="submit" className="btn btn--primary btn--lg btn--wide cta-sheen" disabled={busy}>
              <span>{busy ? t('login.verifying') : t('login.continue')}</span>
              {!busy ? <Icon name="chevron-right" size={16} /> : null}
            </button>
          </form>
        </section>
      </main>
    </div>
  )
}
