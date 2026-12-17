import { useEffect, useRef } from 'react'
import { CheckDrawIcon } from './Icon'
import { joinClasses } from '../lib/format'
import { useIconTone } from '../lib/iconTone'
import type { ProductInfo } from '../types'

export function AppIcon({
  product, className = 'app-icon', faded = false, done = false,
}: {
  product: ProductInfo
  className?: string
  faded?: boolean
  done?: boolean
}) {
  const imgRef = useRef<HTMLImageElement>(null)
  const { tone, failed, onLoad, onError } = useIconTone(product.icon_url)
  const showImg = Boolean(product.icon_url) && !failed

  useEffect(() => {
    const el = imgRef.current
    if (showImg && el?.complete && el.naturalWidth > 0) onLoad(el)
  }, [showImg, product.icon_url, onLoad])

  return (
    <div className={joinClasses('app-icon-shell', done && 'app-icon-shell--done', faded && 'app-icon-shell--faded')}>
      <div className={joinClasses(className, showImg && `app-icon--img-${tone}`)}>
        {showImg ? (
          <img
            ref={imgRef}
            src={product.icon_url}
            alt={product.name}
            fetchPriority="high"
            onLoad={(e) => onLoad(e.currentTarget)}
            onError={onError}
          />
        ) : (
          <span className="app-icon-glyph">{product.name.slice(0, 1).toUpperCase()}</span>
        )}
      </div>
      {done ? (
        <span className="app-icon-badge" aria-hidden="true">
          <CheckDrawIcon size={14} />
        </span>
      ) : null}
    </div>
  )
}
