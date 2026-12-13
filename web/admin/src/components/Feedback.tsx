import { createContext, useCallback, useContext, useEffect, useId, useRef, useState, type ReactNode } from 'react'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'

interface ConfirmOptions {
  title: string
  message: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}
type Tone = 'default' | 'success' | 'danger'
interface FeedbackValue {
  notify: (message: string, tone?: Tone) => void
  confirm: (options: ConfirmOptions) => Promise<boolean>
}

const FeedbackContext = createContext<FeedbackValue | null>(null)
export function useFeedback(): FeedbackValue {
  const v = useContext(FeedbackContext)
  if (!v) throw new Error('FeedbackProvider missing')
  return v
}

export function FeedbackProvider({ children }: { children: ReactNode }) {
  const [toast, setToast] = useState<{ id: number; message: string; tone: Tone } | null>(null)
  const [confirmOpt, setConfirmOpt] = useState<ConfirmOptions | null>(null)
  const resolverRef = useRef<((v: boolean) => void) | null>(null)
  const timerRef = useRef<number | null>(null)

  const notify = useCallback((message: string, tone: Tone = 'default') => {
    if (timerRef.current) window.clearTimeout(timerRef.current)
    setToast({ id: Date.now(), message, tone })
    timerRef.current = window.setTimeout(() => setToast(null), 2800)
  }, [])

  const confirm = useCallback((options: ConfirmOptions) => {
    setConfirmOpt(options)
    return new Promise<boolean>((resolve) => { resolverRef.current = resolve })
  }, [])

  const finish = useCallback((v: boolean) => {
    resolverRef.current?.(v)
    resolverRef.current = null
    setConfirmOpt(null)
  }, [])

  useEffect(() => {
    if (!confirmOpt) return
    const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') finish(false) }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [confirmOpt, finish])

  useEffect(() => () => { if (timerRef.current) window.clearTimeout(timerRef.current) }, [])

  return (
    <FeedbackContext.Provider value={{ notify, confirm }}>
      {children}
      {toast ? (
        <div key={toast.id} className={joinClasses('toast', toast.tone !== 'default' && `toast--${toast.tone}`)} role="status" aria-live="polite">
          <span className="toast-dot" aria-hidden="true" />
          <span>{toast.message}</span>
        </div>
      ) : null}
      {confirmOpt ? (
        <div className="modal-mask" onClick={() => finish(false)}>
          <div className="modal modal--confirm" role="dialog" aria-modal="true" onClick={(e) => e.stopPropagation()}>
            <div className="modal-head">
              <h2 className="modal-title">{confirmOpt.title}</h2>
              <button type="button" className="icon-close" onClick={() => finish(false)} aria-label="关闭"><Icon name="x" size={16} /></button>
            </div>
            <p className="modal-text">{confirmOpt.message}</p>
            <div className="modal-actions">
              <button type="button" className="btn btn--soft" onClick={() => finish(false)}>{confirmOpt.cancelText || '取消'}</button>
              <button type="button" className={joinClasses('btn', confirmOpt.danger ? 'btn--danger' : 'btn--primary')} onClick={() => finish(true)}>
                {confirmOpt.confirmText || '确认'}
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </FeedbackContext.Provider>
  )
}

export function Modal({
  title, subtitle, onClose, children, size = 'normal',
}: {
  title: string
  subtitle?: string
  onClose: () => void
  children: ReactNode
  size?: 'normal' | 'wide'
}) {
  const titleID = useId()
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') onClose() }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])

  return (
    <div className="modal-mask" onClick={onClose}>
      <section
        className={joinClasses('modal', size === 'wide' && 'modal--wide')}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleID}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-head">
          <div>
            <h2 className="modal-title" id={titleID}>{title}</h2>
            {subtitle ? <p className="modal-subtitle">{subtitle}</p> : null}
          </div>
          <button type="button" className="icon-close" onClick={onClose} aria-label="关闭"><Icon name="x" size={16} /></button>
        </div>
        {children}
      </section>
    </div>
  )
}

export function Field({
  label, hint, className, children,
}: {
  label: string
  hint?: string
  className?: string
  children: ReactNode
}) {
  return (
    <label className={joinClasses('field', className)}>
      <span className="field-label-text">{label}</span>
      {children}
      {hint ? <span className="field-hint">{hint}</span> : null}
    </label>
  )
}
