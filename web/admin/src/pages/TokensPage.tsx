import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon } from '../components/Icon'
import { CopyButton, EmptyState } from '../components/Primitives'
import { copyText, createToken, deleteToken, getTokenSecret, listTokens, rotateToken, updateToken } from '../lib/api'
import { formatDateTime } from '../lib/format'
import type { AccessToken, ProductSummary } from '../types'

type Editing = { mode: 'create' } | { mode: 'edit'; token: AccessToken }

export function TokensPage({ products }: { products: ProductSummary[] }) {
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const [tokens, setTokens] = useState<AccessToken[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [editing, setEditing] = useState<Editing | null>(null)
  const [shown, setShown] = useState<{ token: AccessToken; kind: 'created' | 'rotated' | 'stored' } | null>(null)

  const load = useCallback(async () => {
    setLoading(true); setError('')
    try { setTokens(await listTokens()) }
    catch (e) { setError(e instanceof Error ? e.message : t('common.loadFailed')) }
    finally { setLoading(false) }
  }, [t])
  useEffect(() => { void load() }, [load])

  async function revoke(tok: AccessToken) {
    const ok = await confirm({
      title: t('tokens.revokeTitle', { name: tok.name }),
      message: t('tokens.revokeMsg'),
      confirmText: t('tokens.revokeConfirm'),
      danger: true,
    })
    if (!ok) return
    try {
      await deleteToken(tok.id)
      setTokens((cur) => cur.filter((x) => x.id !== tok.id))
      notify(t('tokens.revokedToast'), 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : t('tokens.revokeFailed'), 'danger')
    }
  }

  async function copyStored(tok: AccessToken) {
    try {
      const secret = await getTokenSecret(tok.id)
      if (await copyText(secret)) notify(t('tokens.copiedUserToken', { name: tok.name }), 'success')
      else setShown({ token: { ...tok, token: secret }, kind: 'stored' })
    } catch (e) {
      notify(e instanceof Error ? e.message : t('common.copyFailed'), 'danger')
    }
  }

  async function rotate(tok: AccessToken) {
    const ok = await confirm({
      title: t('tokens.rotateTitle', { name: tok.name }),
      message: t('tokens.rotateMsg'),
      confirmText: t('tokens.rotateConfirm'),
      danger: true,
    })
    if (!ok) return
    try {
      const res = await rotateToken(tok.id)
      setTokens((cur) => cur.map((x) => (x.id === tok.id ? res.token : x)))
      setShown({ token: res.token, kind: 'rotated' })
    } catch (e) {
      notify(e instanceof Error ? e.message : t('tokens.rotateFailed'), 'danger')
    }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('tokens.title')}</h1>
          <p className="page-desc">{t('tokens.descPrefix')}<code>ffp_</code>{t('tokens.descSuffix')}</p>
        </div>
        <button type="button" className="btn btn--primary cta-sheen" onClick={() => setEditing({ mode: 'create' })}>
          <Icon name="plus" size={15} />
          <span>{t('tokens.newToken')}</span>
        </button>
      </header>

      {error ? <p className="form-error">{error}</p> : null}

      {loading ? (
        <div className="skeleton-list" />
      ) : tokens.length === 0 ? (
        <EmptyState
          icon="key"
          title={t('tokens.emptyTitle')}
          description={t('tokens.emptyDesc')}
          action={
            <button type="button" className="btn btn--primary cta-sheen" onClick={() => setEditing({ mode: 'create' })}>
              <Icon name="plus" size={15} />
              <span>{t('tokens.issueFirst')}</span>
            </button>
          }
        />
      ) : (
        <div className="surface-list">
          {tokens.map((tok, idx) => (
            <div className="data-row stagger-item" style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={tok.id}>
              <div className="data-row-main">
                <div className="data-row-title-line">
                  <span className="data-row-title">{tok.name}</span>
                  <code className="mini-tag mini-tag--mono">{tok.token_prefix}…</code>
                </div>
                <span className="data-row-sub tabular">{t('tokens.createdAt', { date: formatDateTime(tok.created_at).slice(0, 10) })}</span>
              </div>

              <div className="token-chips">
                {tok.products.length ? (
                  tok.products.map((p) => <span className="mini-tag" key={p.id} title={p.name}>{p.slug}</span>)
                ) : (
                  <span className="muted-text">{t('tokens.unboundHint')}</span>
                )}
              </div>

              <div className="row-actions">
                {tok.copyable ? (
                  <button type="button" className="btn btn--soft btn--xs" onClick={() => void copyStored(tok)}>
                    <Icon name="copy" size={13} />
                    <span>{t('common.copy')}</span>
                  </button>
                ) : null}
                <button type="button" className="btn btn--ghost btn--xs" onClick={() => setEditing({ mode: 'edit', token: tok })}>{t('common.edit')}</button>
                <button type="button" className="btn btn--ghost btn--xs" onClick={() => void rotate(tok)}>{t('tokens.rotateBtn')}</button>
                <button type="button" className="btn btn--ghost btn--xs btn--danger-text" onClick={() => void revoke(tok)}>{t('tokens.revokeBtn')}</button>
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
          onSaved={(tok, isNew) => {
            setEditing(null)
            setTokens((cur) => (isNew ? [...cur, tok] : cur.map((x) => (x.id === tok.id ? tok : x))))
            if (isNew) setShown({ token: tok, kind: 'created' })
            else notify(t('tokens.updatedToast'), 'success')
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
  const { t } = useTranslation()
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
    if (!next || [...next].length > 128) { setError(t('tokens.errHolderLen')); return }
    setBusy(true); setError('')
    try {
      const input = { name: next, product_ids: [...picked] }
      const res = initial ? await updateToken(initial.id, input) : await createToken(input)
      onSaved(res.token, !initial)
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={initial ? t('tokens.editModalTitle') : t('tokens.createModalTitle')} subtitle={t('tokens.formSubtitle')} onClose={onClose}>
      <form className="form-stack" onSubmit={submit}>
        <Field label={t('tokens.holderLabel')}>
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder={t('tokens.holderPlaceholder')} autoFocus />
        </Field>
        <div className="field">
          <span className="field-label-text">{t('tokens.authorizedProducts', { count: picked.size })}</span>
          <input className="input input--compact" type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder={t('tokens.filterProductsPlaceholder')} aria-label={t('library.searchAria')} />
          <div className="product-pick">
            {shown.length === 0 ? (
              <p className="hint-line">{t('tokens.noMatchingProducts')}</p>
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
          <button type="button" className="btn btn--soft" onClick={onClose}>{t('common.cancel')}</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={busy}>{initial ? t('common.saveChanges') : t('tokens.generateBtn')}</button>
        </div>
      </form>
    </Modal>
  )
}

function SecretModal({ token, kind, onClose }: { token: AccessToken; kind: 'created' | 'rotated' | 'stored'; onClose: () => void }) {
  const { t } = useTranslation()
  const secret = token.token || ''
  const title = kind === 'rotated' ? t('tokens.secretRotatedTitle') : kind === 'created' ? t('tokens.secretCreatedTitle') : t('tokens.secretStoredTitle', { name: token.name })
  const cliCmd = `printf '%s' "$TOKEN" | aota auth login --server ${window.location.origin} --token-stdin`

  return (
    <Modal title={title} size="wide" onClose={onClose}>
      <div className="form-stack">
        <div className="callout callout--warn">
          <Icon name="alert" size={15} />
          <span>
            {kind === 'stored' ? t('tokens.secretStoredLead', { name: token.name }) : t('tokens.secretNewLead', { name: token.name })}
            {kind === 'rotated' ? t('tokens.secretOldInvalid') : ''}
            {token.copyable ? t('tokens.secretCopyableLater') : t('tokens.secretOneTime')}
          </span>
        </div>

        <div className="secret-box">
          <code>{secret}</code>
          <CopyButton value={secret} label={t('tokens.copyTokenBtn')} copiedLabel={t('common.copied')} variant="primary" size="xs" />
        </div>

        <div className="snippet-block">
          <div className="snippet-head">
            <span>{t('tokens.cliLoginHead')}</span>
            <CopyButton value={cliCmd} label={t('tokens.copyCmdBtn')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
          </div>
          <pre className="cmd">{cliCmd}</pre>
        </div>

        <p className="hint-line">
          {t('tokens.mcpHintPrefix')}<code>Authorization: Bearer &lt;Token&gt;</code>{t('tokens.mcpHintMid')}<code>{window.location.origin}/mcp</code>{t('tokens.mcpHintSuffix')}
        </p>

        <div className="modal-actions">
          <button type="button" className="btn btn--primary cta-sheen" onClick={onClose}>{t('tokens.savedCloseBtn')}</button>
        </div>
      </div>
    </Modal>
  )
}
