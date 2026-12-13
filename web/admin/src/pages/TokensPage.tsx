import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon } from '../components/Icon'
import { CopyButton, EmptyState } from '../components/Primitives'
import { copyText, createToken, deleteToken, getTokenSecret, listTokens, rotateToken, updateToken } from '../lib/api'
import { formatDateTime } from '../lib/format'
import type { AccessToken, ProductSummary } from '../types'

type Editing = { mode: 'create' } | { mode: 'edit'; token: AccessToken }

export function TokensPage({ products }: { products: ProductSummary[] }) {
  const { notify, confirm } = useFeedback()
  const [tokens, setTokens] = useState<AccessToken[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [editing, setEditing] = useState<Editing | null>(null)
  const [shown, setShown] = useState<{ token: AccessToken; kind: 'created' | 'rotated' | 'stored' } | null>(null)

  const load = useCallback(async () => {
    setLoading(true); setError('')
    try { setTokens(await listTokens()) }
    catch (e) { setError(e instanceof Error ? e.message : '加载失败') }
    finally { setLoading(false) }
  }, [])
  useEffect(() => { void load() }, [load])

  async function revoke(t: AccessToken) {
    const ok = await confirm({
      title: `吊销「${t.name}」的 Token？`,
      message: '吊销后立即失效，使用它的 CLI、MCP 与网页登录会马上被拒绝。已发布的产品与版本不受影响。',
      confirmText: '吊销 Token',
      danger: true,
    })
    if (!ok) return
    try {
      await deleteToken(t.id)
      setTokens((cur) => cur.filter((x) => x.id !== t.id))
      notify('Token 已吊销', 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : '吊销失败', 'danger')
    }
  }

  async function copyStored(t: AccessToken) {
    try {
      const secret = await getTokenSecret(t.id)
      if (await copyText(secret)) notify(`已复制 ${t.name} 的 Token`, 'success')
      else setShown({ token: { ...t, token: secret }, kind: 'stored' })
    } catch (e) {
      notify(e instanceof Error ? e.message : '复制失败', 'danger')
    }
  }

  async function rotate(t: AccessToken) {
    const ok = await confirm({
      title: `轮转「${t.name}」的 Token？`,
      message: '将生成新的 Token，旧 Token 立即失效：用旧 Token 登录的 CLI、MCP、CI 和后台会被立即拒绝，但使用人与产品授权保持不变。',
      confirmText: '确认轮转',
      danger: true,
    })
    if (!ok) return
    try {
      const res = await rotateToken(t.id)
      setTokens((cur) => cur.map((x) => (x.id === t.id ? res.token : x)))
      setShown({ token: res.token, kind: 'rotated' })
    } catch (e) {
      notify(e instanceof Error ? e.message : '轮转失败', 'danger')
    }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">个人 Token</h1>
          <p className="page-desc">为团队成员、CI 流水线或 AI Agent 签发按产品隔离的个人访问令牌（<code>ffp_</code> 开头）。</p>
        </div>
        <button type="button" className="btn btn--primary cta-sheen" onClick={() => setEditing({ mode: 'create' })}>
          <Icon name="plus" size={15} />
          <span>新建 Token</span>
        </button>
      </header>

      {error ? <p className="form-error">{error}</p> : null}

      {loading ? (
        <div className="skeleton-list" />
      ) : tokens.length === 0 ? (
        <EmptyState
          icon="key"
          title="还没有个人 Token"
          description="签发个人 Token 后，成员可用于 CLI 上传、MCP 接入或管理自己负责的产品，无需共享管理员密钥。"
          action={
            <button type="button" className="btn btn--primary cta-sheen" onClick={() => setEditing({ mode: 'create' })}>
              <Icon name="plus" size={15} />
              <span>签发第一个 Token</span>
            </button>
          }
        />
      ) : (
        <div className="surface-list">
          {tokens.map((t, idx) => (
            <div className="data-row stagger-item" style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={t.id}>
              <div className="data-row-main">
                <div className="data-row-title-line">
                  <span className="data-row-title">{t.name}</span>
                  <code className="mini-tag mini-tag--mono">{t.token_prefix}…</code>
                </div>
                <span className="data-row-sub tabular">创建于 {formatDateTime(t.created_at).slice(0, 10)}</span>
              </div>

              <div className="token-chips">
                {t.products.length ? (
                  t.products.map((p) => <span className="mini-tag" key={p.id} title={p.name}>{p.slug}</span>)
                ) : (
                  <span className="muted-text">暂未绑定产品（可自行新建）</span>
                )}
              </div>

              <div className="row-actions">
                {t.copyable ? (
                  <button type="button" className="btn btn--soft btn--xs" onClick={() => void copyStored(t)}>
                    <Icon name="copy" size={13} />
                    <span>复制</span>
                  </button>
                ) : null}
                <button type="button" className="btn btn--ghost btn--xs" onClick={() => setEditing({ mode: 'edit', token: t })}>编辑</button>
                <button type="button" className="btn btn--ghost btn--xs" onClick={() => void rotate(t)}>轮转</button>
                <button type="button" className="btn btn--ghost btn--xs btn--danger-text" onClick={() => void revoke(t)}>吊销</button>
              </div>
            </div>
          ))}
        </div>
      )}

      {editing ? (
        <TokenForm
          editing={editing}
          products={products}
          onClose={() => setEditing(null)}
          onSaved={(t, isNew) => {
            setEditing(null)
            setTokens((cur) => (isNew ? [...cur, t] : cur.map((x) => (x.id === t.id ? t : x))))
            if (isNew) setShown({ token: t, kind: 'created' })
            else notify('Token 权限已更新', 'success')
          }}
        />
      ) : null}

      {shown ? <SecretModal token={shown.token} kind={shown.kind} onClose={() => setShown(null)} /> : null}
    </div>
  )
}

function TokenForm({
  editing, products, onClose, onSaved,
}: {
  editing: Editing
  products: ProductSummary[]
  onClose: () => void
  onSaved: (t: AccessToken, isNew: boolean) => void
}) {
  const initial = editing.mode === 'edit' ? editing.token : null
  const [name, setName] = useState(initial?.name || '')
  const [picked, setPicked] = useState<Set<string>>(() => new Set(initial?.product_ids || []))
  const [query, setQuery] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const shown = useMemo(() => {
    const q = query.trim().toLowerCase()
    return q ? products.filter((p) => p.name.toLowerCase().includes(q) || p.slug.toLowerCase().includes(q)) : products
  }, [products, query])

  const toggle = (id: string) => setPicked((cur) => { const n = new Set(cur); n.has(id) ? n.delete(id) : n.add(id); return n })

  async function submit(e: FormEvent) {
    e.preventDefault(); if (busy) return
    const next = name.trim()
    if (!next || [...next].length > 128) { setError('使用人须为 1 至 128 个字符'); return }
    setBusy(true); setError('')
    try {
      const input = { name: next, product_ids: [...picked] }
      const res = initial ? await updateToken(initial.id, input) : await createToken(input)
      onSaved(res.token, !initial)
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={initial ? '编辑个人 Token' : '新建个人 Token'} subtitle="个人 Token 可操作已勾选的产品，也能新建属于自己的产品。" onClose={onClose}>
      <form className="form-stack" onSubmit={submit}>
        <Field label="使用人 / 用途">
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：张三 / GitHub Actions" autoFocus />
        </Field>
        <div className="field">
          <span className="field-label-text">授权产品（已选 {picked.size} 个）</span>
          <input className="input input--compact" type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder="筛选产品名称或别名…" aria-label="筛选产品" />
          <div className="product-pick">
            {shown.length === 0 ? (
              <p className="hint-line">没有匹配的产品。</p>
            ) : shown.map((p) => (
              <label className="check-line" key={p.id}>
                <input type="checkbox" checked={picked.has(p.id)} onChange={() => toggle(p.id)} />
                <span className="check-line-title">{p.name}</span>
                <code className="check-line-slug">{p.slug}</code>
              </label>
            ))}
          </div>
        </div>
        {error ? <p className="form-error">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" onClick={onClose}>取消</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={busy}>{initial ? '保存更改' : '生成 Token'}</button>
        </div>
      </form>
    </Modal>
  )
}

function SecretModal({ token, kind, onClose }: { token: AccessToken; kind: 'created' | 'rotated' | 'stored'; onClose: () => void }) {
  const secret = token.token || ''
  const title = kind === 'rotated' ? 'Token 已轮转' : kind === 'created' ? 'Token 已创建' : `${token.name} 的 Token`
  const cliCmd = `printf '%s' "$TOKEN" | aota auth login --server ${window.location.origin} --token-stdin`

  return (
    <Modal title={title} size="wide" onClose={onClose}>
      <div className="form-stack">
        <div className="callout callout--warn">
          <Icon name="alert" size={15} />
          <span>
            {kind === 'stored' ? `复制后交给 ${token.name}。` : `请复制并安全交付给 ${token.name}。`}
            {kind === 'rotated' ? '旧 Token 已立即失效。' : ''}
            {token.copyable ? ' 之后也可以在列表中随时再次复制。' : ' 关闭后无法再次查看，若丢失可随时轮转。'}
          </span>
        </div>

        <div className="secret-box">
          <code>{secret}</code>
          <CopyButton value={secret} label="复制 Token" copiedLabel="已复制" variant="primary" size="xs" />
        </div>

        <div className="snippet-block">
          <div className="snippet-head">
            <span>CLI 登录命令</span>
            <CopyButton value={cliCmd} label="复制命令" copiedLabel="已复制" variant="ghost" size="xs" />
          </div>
          <pre className="cmd">{cliCmd}</pre>
        </div>

        <p className="hint-line">
          接入 MCP：请求头 <code>Authorization: Bearer &lt;Token&gt;</code>，端点 <code>{window.location.origin}/mcp</code>；也可以直接登录本管理后台。
        </p>

        <div className="modal-actions">
          <button type="button" className="btn btn--primary cta-sheen" onClick={onClose}>我已安全保存</button>
        </div>
      </div>
    </Modal>
  )
}
