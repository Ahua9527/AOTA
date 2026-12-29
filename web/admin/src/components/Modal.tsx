import type { ReactNode } from 'react'
import * as Dialog from '@radix-ui/react-dialog'
import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'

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
