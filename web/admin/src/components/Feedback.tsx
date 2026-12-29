import { Suspense, createContext, lazy, useCallback, useContext, useRef, useState, type ReactNode } from 'react'
import * as TooltipPrimitive from '@radix-ui/react-tooltip'
import { Toaster, toast } from 'sonner'
import { joinClasses } from '../lib/format'
import { useTheme } from '../lib/theme'
import type { ConfirmOptions } from './ConfirmDialog'

const ConfirmDialog = lazy(() => import('./ConfirmDialog').then((m) => ({ default: m.ConfirmDialog })))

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

        {confirmOpt ? (
          <Suspense fallback={null}>
            <ConfirmDialog options={confirmOpt} onFinish={finish} />
          </Suspense>
        ) : null}
      </FeedbackContext.Provider>
    </TooltipPrimitive.Provider>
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
