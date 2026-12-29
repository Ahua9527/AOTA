import { useTranslation } from 'react-i18next'
import { joinClasses } from '../lib/format'

export function PaginationBar({
  page,
  pageSize,
  total,
  itemCount,
  hasNext,
  disabled = false,
  embedded = false,
  onPageChange,
}: {
  /** Zero-based current page index. */
  page: number
  pageSize: number
  total: number
  itemCount: number
  hasNext?: boolean
  disabled?: boolean
  embedded?: boolean
  onPageChange: (nextPage: number) => void
}) {
  const { t } = useTranslation()
  const totalPages = Math.max(1, Math.ceil(total / pageSize))
  const canPrev = page > 0
  const canNext = hasNext !== undefined ? hasNext : (page + 1) * pageSize < total
  if (!canPrev && !canNext && total <= pageSize) return null

  const from = itemCount > 0 ? page * pageSize + 1 : 0
  const to = itemCount > 0 ? Math.min(total, from + itemCount - 1) : 0

  return (
    <nav
      className={joinClasses('pagination-bar', embedded && 'pagination-bar--embedded')}
      aria-label={t('common.paginationAria')}
    >
      <span className="pagination-meta tabular">
        {itemCount > 0
          ? t('common.pageRange', { from: from.toLocaleString(), to: to.toLocaleString(), total: total.toLocaleString() })
          : t('common.pageOf', { page: page + 1, pages: totalPages })}
      </span>
      <div className="pagination-actions">
        <span className="pagination-page-label tabular">
          {t('common.pageOf', { page: page + 1, pages: totalPages })}
        </span>
        <button
          type="button"
          className="btn btn--outline btn--xs"
          disabled={disabled || !canPrev}
          onClick={() => onPageChange(Math.max(0, page - 1))}
        >
          {t('common.prevPage')}
        </button>
        <button
          type="button"
          className="btn btn--outline btn--xs"
          disabled={disabled || !canNext}
          onClick={() => onPageChange(page + 1)}
        >
          {t('common.nextPage')}
        </button>
      </div>
    </nav>
  )
}
