import { useState, type FormEvent } from 'react'
import { AppIcon } from './AppIcon'
import { BrandMark, Icon } from './Icon'
import { unlockProduct } from '../lib/api'
import { joinClasses } from '../lib/format'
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
  const [password, setPassword] = useState('')
  const [revealed, setRevealed] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [shake, setShake] = useState(false)

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!password || busy) return
    setBusy(true); setError('')
    try {
      await unlockProduct(productKey, { password })
      onUnlocked()
    } catch (err) {
      setError(err instanceof Error ? err.message : '验证失败，请重试')
      setBusy(false)
      setShake(true)
      window.setTimeout(() => setShake(false), 380)
    }
  }

  const askPassword = mode === 'password'
  const meta = shareInvalid ? '分享链接已失效或过期' : askPassword ? '此安装页已开启密码保护' : '此安装页仅限有效分享链接访问'

  return (
    <div className="gate-shell">
      <div className="ambient-glow" aria-hidden="true" />
      <header className="m-top gate-top">
        <span className="brand-lockup">
          <BrandMark size={20} />
          <span className="wordmark">AOTA</span>
        </span>
        <span className="top-pill">
          <Icon name="lock" size={12} />
          <span>受保护访问</span>
        </span>
      </header>
      <main className="gate-stage">
        <section className={joinClasses('gate-card', shake && 'anim-shake')}>
          <AppIcon product={product} className="app-icon app-icon--state" faded={!askPassword} />
          <h1 className="m-app-name">{product.name}</h1>
          <p className="m-meta">{meta}</p>
          {askPassword ? (
            <form className="gate-form" onSubmit={submit}>
              {shareInvalid ? <p className="gate-note">也可直接输入访问密码继续。</p> : null}
              <div className="gate-input-wrap">
                <input
                  className="gate-input"
                  type={revealed ? 'text' : 'password'}
                  value={password}
                  onChange={(e) => { setPassword(e.target.value); if (error) setError('') }}
                  placeholder="输入访问密码"
                  aria-label="访问密码"
                  autoComplete="current-password"
                  autoFocus
                />
                {password ? (
                  <button
                    type="button"
                    className="gate-eye"
                    onClick={() => setRevealed((v) => !v)}
                    aria-label={revealed ? '隐藏密码' : '显示密码'}
                  >
                    <Icon name={revealed ? 'eye-off' : 'eye'} size={17} />
                  </button>
                ) : null}
              </div>
              {error ? <p className="gate-error" role="alert">{error}</p> : null}
              <button type="submit" className="cta cta--primary cta--wide cta-sheen" disabled={busy || !password}>
                <span>{busy ? '正在验证…' : '解锁并进入'}</span>
              </button>
            </form>
          ) : (
            <p className="gate-note">
              {shareInvalid ? '该分享链接已过期或被发布者吊销，请重新索取。' : '请向应用发布者索取带有有效令牌的分享链接。'}
            </p>
          )}
        </section>
      </main>
    </div>
  )
}
