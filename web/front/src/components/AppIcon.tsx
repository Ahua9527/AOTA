import { CheckDrawIcon } from './Icon'
import { joinClasses } from '../lib/format'
import type { ProductInfo } from '../types'

export function AppIcon({
  product, className = 'app-icon', faded = false, done = false,
}: {
  product: ProductInfo
  className?: string
  faded?: boolean
  done?: boolean
}) {
  return (
    <div className={joinClasses('app-icon-shell', done && 'app-icon-shell--done', faded && 'app-icon-shell--faded')}>
      <div className={className}>
        {product.icon_url ? (
          <img src={product.icon_url} alt={product.name} />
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
