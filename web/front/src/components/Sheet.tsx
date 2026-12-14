import type { ReactNode } from 'react'
import { Drawer } from 'vaul'
import { useTranslation } from 'react-i18next'
import { Icon } from './Icon'

/**
 * Native-feeling swipe-to-dismiss mobile bottom drawer powered by Vaul.
 */
export function Sheet({ title, onClose, children }: { title: string; onClose: () => void; children: ReactNode }) {
  const { t } = useTranslation()

  return (
    <Drawer.Root open onOpenChange={(open) => { if (!open) onClose() }}>
      <Drawer.Portal>
        <Drawer.Overlay className="sheet-mask" />
        <Drawer.Content className="sheet sheet--vaul" aria-describedby={undefined}>
          <div className="sheet-grab" aria-hidden="true" />
          <div className="sheet-head">
            <Drawer.Title className="sheet-title">{title}</Drawer.Title>
            <Drawer.Close asChild>
              <button type="button" className="sheet-close" aria-label={t('common.close')}>
                <Icon name="x" size={16} />
              </button>
            </Drawer.Close>
          </div>
          {children}
        </Drawer.Content>
      </Drawer.Portal>
    </Drawer.Root>
  )
}
