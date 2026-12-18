import { createContext, useCallback, useContext, useRef, useState, type ReactNode } from 'react'
import * as AlertDialog from '@radix-ui/react-alert-dialog'
import * as Dialog from '@radix-ui/react-dialog'
import * as TooltipPrimitive from '@radix-ui/react-tooltip'
import { Toaster, toast } from 'sonner'
import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'
import { useTheme } from '../lib/theme'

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
  const { t } = useTranslation()
  const { resolved } = useTheme()
  const [confirmOpt, setConfirmOpt] = useState<ConfirmOptions | null>(null)
  const resolverRef = useRef<((v: boolean) => void) | null>(null)

  const notify = useCallback((message: string, tone: Tone = 'default') => {
    if (tone === 'success') toast.success(message)
    else if (tone === 'danger') toast.error(message)
    else toast(message)
  }, [])

  const confirm = useCallback((options: ConfirmOptions) => {
    setConfirmOpt(options)
    return new Promise<boolean>((resolve) => { resolverRef.current = resolve })
  }, [])

  const finish = useCallback((v: boolean) => {
    const resolve = resolverRef.current
    resolverRef.current = null
    setConfirmOpt(null)
    resolve?.(v)
  }, [])

  return (
    <TooltipPrimitive.Provider delayDuration={320} skipDelayDuration={120}>
      <FeedbackContext.Provider value={{ notify, confirm }}>
        {children}

        <Toaster
          theme={resolved}
          position="bottom-right"
          toastOptions={{
            className: 'aota-toast',
            duration: 3000,
          }}
        />

        <AlertDialog.Root open={Boolean(confirmOpt)} onOpenChange={(open) => { if (!open) finish(false) }}>
          <AlertDialog.Portal>
            <AlertDialog.Overlay className="modal-mask" />
            <AlertDialog.Content className="modal modal--confirm modal--portal">
              <div className="modal-confirm-body">
                {confirmOpt?.danger ? (
                  <span className="modal-confirm-icon" aria-hidden="true">
                    <Icon name="alert" size={16} />
                  </span>
                ) : null}
                <div className="modal-confirm-copy">
                  <AlertDialog.Title className="modal-title">{confirmOpt?.title}</AlertDialog.Title>
                  <AlertDialog.Description className="modal-text">{confirmOpt?.message}</AlertDialog.Description>
                </div>
              </div>
              <div className="modal-actions">
                <AlertDialog.Cancel asChild>
                  <button type="button" className="btn btn--outline btn--sm">{confirmOpt?.cancelText || t('common.cancel')}</button>
                </AlertDialog.Cancel>
                <AlertDialog.Action asChild>
                  <button
                    type="button"
                    className={joinClasses('btn btn--sm', confirmOpt?.danger ? 'btn--danger' : 'btn--primary')}
                    onClick={() => finish(true)}
                  >
                    {confirmOpt?.confirmText || t('common.confirm')}
                  </button>
                </AlertDialog.Action>
              </div>
            </AlertDialog.Content>
          </AlertDialog.Portal>
        </AlertDialog.Root>
      </FeedbackContext.Provider>
    </TooltipPrimitive.Provider>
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
  const { t } = useTranslation()

  return (
    <Dialog.Root open onOpenChange={(open) => { if (!open) onClose() }}>
      <Dialog.Portal>
        <Dialog.Overlay className="modal-mask" />
        <Dialog.Content
          className={joinClasses('modal modal--portal', size === 'wide' && 'modal--wide')}
          aria-describedby={subtitle ? undefined : undefined}
        >
          <div className="modal-head">
            <div>
              <Dialog.Title className="modal-title">{title}</Dialog.Title>
              {subtitle ? <Dialog.Description className="modal-subtitle">{subtitle}</Dialog.Description> : null}
            </div>
            <Dialog.Close asChild>
              <button type="button" className="icon-close" aria-label={t('common.close')}>
                <Icon name="x" size={14} />
              </button>
            </Dialog.Close>
          </div>
          {children}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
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
