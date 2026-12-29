import * as Dialog from '@radix-ui/react-dialog'
import { useTranslation } from 'react-i18next'
import { CheckDrawIcon, Icon } from './Icon'
import { joinClasses } from '../lib/format'

export interface ZoomQrTarget {
  title: string
  url: string
  qr: string
}

export function QrZoomDialog({
  zoomQr,
  copied,
  onClose,
  onCopy,
}: {
  zoomQr: ZoomQrTarget
  copied: boolean
  onClose: () => void
  onCopy: (url: string) => void
}) {
  const { t } = useTranslation()

  return (
    <Dialog.Root open onOpenChange={(open) => { if (!open) onClose() }}>
      <Dialog.Portal>
        <Dialog.Overlay className="front-dialog-mask" />
        <Dialog.Content className="front-dialog">
          <div className="front-dialog-head">
            <div>
              <Dialog.Title className="front-dialog-title">{zoomQr.title}</Dialog.Title>
              <Dialog.Description className="front-dialog-sub">{t('desktop.qrDialogSub')}</Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button type="button" className="sheet-close" aria-label={t('common.close')}>
                <Icon name="x" size={14} />
              </button>
            </Dialog.Close>
          </div>
          <div className="front-dialog-body">
            <div className="qr-wrap">
              <img src={zoomQr.qr} width={192} height={192} alt={zoomQr.title} />
            </div>
            <button
              type="button"
              className={joinClasses('cta', copied ? 'cta--done' : 'cta--primary', 'cta--wide')}
              onClick={() => onCopy(zoomQr.url)}
            >
              {copied ? <CheckDrawIcon size={16} /> : <Icon name="copy" size={16} />}
              <span>{copied ? t('desktop.copiedLink') : t('desktop.copyInstallLink')}</span>
            </button>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  )
}
