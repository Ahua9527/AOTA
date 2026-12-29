import * as AlertDialog from '@radix-ui/react-alert-dialog'
import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'

export interface ConfirmOptions {
  title: string
  message: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}

export function ConfirmDialog({
  options,
  onFinish,
}: {
  options: ConfirmOptions
  onFinish: (confirmed: boolean) => void
}) {
  const { t } = useTranslation()

  return (
    <AlertDialog.Root open onOpenChange={(open) => { if (!open) onFinish(false) }}>
      <AlertDialog.Portal>
        <AlertDialog.Overlay className="modal-mask" />
        <AlertDialog.Content className="modal modal--confirm modal--portal">
          <div className="modal-confirm-body">
            {options.danger ? (
              <span className="modal-confirm-icon" aria-hidden="true">
                <Icon name="alert" size={16} />
              </span>
            ) : null}
            <div className="modal-confirm-copy">
              <AlertDialog.Title className="modal-title">{options.title}</AlertDialog.Title>
              <AlertDialog.Description className="modal-text">{options.message}</AlertDialog.Description>
            </div>
          </div>
          <div className="modal-actions">
            <AlertDialog.Cancel asChild>
              <button type="button" className="btn btn--outline btn--sm">{options.cancelText || t('common.cancel')}</button>
            </AlertDialog.Cancel>
            <AlertDialog.Action asChild>
              <button
                type="button"
                className={joinClasses('btn btn--sm', options.danger ? 'btn--danger' : 'btn--primary')}
                onClick={() => onFinish(true)}
              >
                {options.confirmText || t('common.confirm')}
              </button>
            </AlertDialog.Action>
          </div>
        </AlertDialog.Content>
      </AlertDialog.Portal>
    </AlertDialog.Root>
  )
}
