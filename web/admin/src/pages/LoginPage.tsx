import { useRef, useState, type FormEvent } from 'react'
import { BrandMark, Icon } from '../components/Icon'
import { ApiError, setToken, verifyToken } from '../lib/api'
import { joinClasses } from '../lib/format'

export function LoginPage({ onLogin, notice }: { onLogin: () => void; notice?: string }) {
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
      fail('当前浏览器不支持一键粘贴，请手动粘贴')
      inputRef.current?.focus()
      return
    }
    try {
      const text = (await navigator.clipboard.readText()).trim()
      if (!text) fail('剪贴板里没有可粘贴的内容')
      else setTokenValue(text)
    } catch {
      fail('无法读取剪贴板，请手动粘贴')
    }
    inputRef.current?.focus()
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    const value = token.trim()
    if (!value) { fail('请输入 Token'); return }
    setBusy(true); setError('')
    try {
      await verifyToken(value)
      setToken(value)
      onLogin()
    } catch (err) {
      fail(err instanceof ApiError && err.status === 403 ? 'Token 无效，请检查后重试' : err instanceof Error ? err.message : '验证失败')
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
        <span className="login-top-badge">Distribution Console</span>
      </header>
      <main className="login-main">
        <section className={joinClasses('login-card', shake && 'anim-shake')}>
          <div className="login-card-head">
            <span className="login-eyebrow">身份验证</span>
            <h1 className="login-title">进入管理后台</h1>
            <p className="login-sub">
              使用管理员 Token 或个人 Token（<code>ffp_</code> 开头）登录。个人 Token 仅访问已授权产品，并可创建新产品。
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
              <label className="field-label-text" htmlFor="admin-token">访问令牌</label>
              <div className={joinClasses('token-field', token && 'token-field--filled')}>
                <input
                  ref={inputRef}
                  id="admin-token"
                  name="admin-token"
                  className="input input--lg input--mono"
                  type={revealed ? 'text' : 'password'}
                  value={token}
                  placeholder="粘贴或输入 Token"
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
                      aria-label={revealed ? '隐藏 Token' : '显示 Token'}
                      aria-pressed={revealed}
                    >
                      <Icon name={revealed ? 'eye-off' : 'eye'} size={16} />
                    </button>
                  ) : null}
                  <button type="button" className="token-action token-action--paste" onClick={() => void pasteToken()}>
                    粘贴
                  </button>
                </div>
              </div>
            </div>
            {error ? <p className="form-error" id="login-error" role="alert">{error}</p> : null}
            <button type="submit" className="btn btn--primary btn--lg btn--wide cta-sheen" disabled={busy}>
              <span>{busy ? '正在验证…' : '继续'}</span>
              {!busy ? <Icon name="chevron-right" size={16} /> : null}
            </button>
          </form>
        </section>
      </main>
    </div>
  )
}
