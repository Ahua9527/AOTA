import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

let qrModulePromise: Promise<typeof import('qrcode')> | null = null
const loadQRCode = () => {
  if (!qrModulePromise) qrModulePromise = import('qrcode')
  return qrModulePromise
}

/** Crisp framed QR code rendered locally via lazy-loaded `qrcode`. */
export function QrCodeImage({ value, size = 148, alt }: { value: string; size?: number; alt?: string }) {
  const { t } = useTranslation()
  const [url, setUrl] = useState('')

  useEffect(() => {
    let cancelled = false
    if (!value) {
      setUrl('')
      return
    }
    loadQRCode()
      .then((mod) => {
        const api = (mod as typeof mod & { default?: typeof mod }).default ?? mod
        return api.toDataURL(value, {
          width: size * 2,
          margin: 1,
          errorCorrectionLevel: 'M',
          color: { dark: '#111318', light: '#ffffff' },
        })
      })
      .then((u) => {
        if (!cancelled) setUrl(u)
      })
      .catch(() => {
        if (!cancelled) setUrl('')
      })
    return () => {
      cancelled = true
    }
  }, [value, size])

  return (
    <div className="qr-frame" style={{ width: size + 20, height: size + 20 }}>
      {url ? (
        <img src={url} width={size} height={size} alt={alt || t('library.qrImgAlt', { name: 'AOTA' })} />
      ) : (
        <div className="qr-skeleton" style={{ width: size, height: size }} />
      )}
    </div>
  )
}
