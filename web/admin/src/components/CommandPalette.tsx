import { useEffect, useMemo, useRef, useState } from 'react'
import { Icon, type IconName } from './Icon'
import { joinClasses } from '../lib/format'
import { navigate } from '../lib/router'
import type { ProductSummary } from '../types'

interface PaletteItem {
  id: string
  group: string
  label: string
  hint?: string
  icon: IconName
  run: () => void
}

export function CommandPalette({
  open, onClose, products, isAdmin, onCreateProduct, onLogout,
}: {
  open: boolean
  onClose: () => void
  products: ProductSummary[]
  isAdmin: boolean
  onCreateProduct: () => void
  onLogout: () => void
}) {
  const [query, setQuery] = useState('')
  const [index, setIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    if (!open) return
    setQuery('')
    setIndex(0)
    window.setTimeout(() => inputRef.current?.focus(), 10)
  }, [open])

  const items = useMemo<PaletteItem[]>(() => {
    const out: PaletteItem[] = [
      { id: 'act-new', group: '快捷操作', label: '新建产品', hint: '创建新的分发产品与安装页', icon: 'plus', run: () => { onClose(); onCreateProduct() } },
      { id: 'nav-products', group: '导航', label: '产品库', hint: `${products.length} 个产品`, icon: 'grid', run: () => { onClose(); navigate('/products') } },
    ]
    if (isAdmin) {
      out.push(
        { id: 'nav-devices', group: '团队与运维', label: 'iOS 设备管理', hint: 'UDID 登记与 Apple 同步', icon: 'smartphone', run: () => { onClose(); navigate('/devices') } },
        { id: 'nav-signing', group: '团队与运维', label: '签名与证书', hint: 'iOS 分发证书 / macOS Developer ID', icon: 'shield', run: () => { onClose(); navigate('/signing') } },
        { id: 'nav-records', group: '团队与运维', label: '分发记录', hint: '下载、安装与重签事件日志', icon: 'activity', run: () => { onClose(); navigate('/records') } },
        { id: 'nav-tokens', group: '团队与运维', label: '个人 Token', hint: 'CLI / MCP 成员访问令牌', icon: 'key', run: () => { onClose(); navigate('/tokens') } },
        { id: 'nav-settings', group: '团队与运维', label: '系统设置', hint: '域名、S3 / R2、Apple API、备份', icon: 'settings', run: () => { onClose(); navigate('/settings') } },
      )
    }
    for (const p of products) {
      out.push({
        id: `prod-${p.id}`,
        group: '产品',
        label: p.name,
        hint: `/products/${p.slug}${p.latest_version ? ` · v${p.latest_version}` : ''}`,
        icon: 'box',
        run: () => { onClose(); navigate(`/products/${p.id}`) },
      })
    }
    out.push({ id: 'act-logout', group: '账号', label: '退出登录', hint: '清除当前浏览器保存的 Token', icon: 'logout', run: () => { onClose(); onLogout() } })
    return out
  }, [products, isAdmin, onClose, onCreateProduct, onLogout])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return items
    return items.filter((it) => it.label.toLowerCase().includes(q) || (it.hint || '').toLowerCase().includes(q) || it.group.toLowerCase().includes(q))
  }, [items, query])

  useEffect(() => { setIndex(0) }, [query])

  useEffect(() => {
    if (!open) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') { e.preventDefault(); onClose() }
      else if (e.key === 'ArrowDown') { e.preventDefault(); setIndex((i) => (filtered.length ? (i + 1) % filtered.length : 0)) }
      else if (e.key === 'ArrowUp') { e.preventDefault(); setIndex((i) => (filtered.length ? (i - 1 + filtered.length) % filtered.length : 0)) }
      else if (e.key === 'Enter') { e.preventDefault(); filtered[index]?.run() }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [open, filtered, index, onClose])

  if (!open) return null

  const groups: Array<[string, Array<PaletteItem & { flatIndex: number }>]> = []
  filtered.forEach((item, flatIndex) => {
    const last = groups[groups.length - 1]
    if (last && last[0] === item.group) last[1].push({ ...item, flatIndex })
    else groups.push([item.group, [{ ...item, flatIndex }]])
  })

  return (
    <div className="modal-mask modal-mask--palette" onClick={onClose}>
      <section className="palette" role="dialog" aria-modal="true" aria-label="快速跳转与操作" onClick={(e) => e.stopPropagation()}>
        <div className="palette-input-row">
          <Icon name="search" size={17} className="palette-search-icon" />
          <input
            ref={inputRef}
            className="palette-input"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="搜索产品、页面或快捷操作…"
            aria-label="搜索产品、页面或快捷操作"
          />
          <kbd className="kbd">ESC</kbd>
        </div>
        <div className="palette-list">
          {groups.length === 0 ? (
            <p className="palette-empty">没有匹配项</p>
          ) : groups.map(([group, rows]) => (
            <div className="palette-group" key={group}>
              <div className="palette-group-label">{group}</div>
              {rows.map((item) => (
                <button
                  key={item.id}
                  type="button"
                  className={joinClasses('palette-row', item.flatIndex === index && 'palette-row--on')}
                  onMouseEnter={() => setIndex(item.flatIndex)}
                  onClick={item.run}
                >
                  <span className="palette-row-icon"><Icon name={item.icon} size={15} /></span>
                  <span className="palette-row-label">{item.label}</span>
                  {item.hint ? <span className="palette-row-hint">{item.hint}</span> : null}
                </button>
              ))}
            </div>
          ))}
        </div>
        <div className="palette-foot">
          <span><kbd className="kbd">↑</kbd><kbd className="kbd">↓</kbd> 选择</span>
          <span><kbd className="kbd">↵</kbd> 打开</span>
        </div>
      </section>
    </div>
  )
}
