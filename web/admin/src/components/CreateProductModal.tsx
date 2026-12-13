import { useState, type FormEvent } from 'react'
import { Field, Modal, useFeedback } from './Feedback'
import { createProduct } from '../lib/api'
import { slugify } from '../lib/format'
import { navigate } from '../lib/router'

export function CreateProductModal({
  onClose, onCreated,
}: {
  onClose: () => void
  onCreated: () => Promise<void>
}) {
  const { notify } = useFeedback()
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const [description, setDescription] = useState('')
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    const trimmed = name.trim()
    if (!trimmed) { setError('请输入产品名称'); return }
    setSaving(true); setError('')
    try {
      const res = await createProduct({
        name: trimmed,
        slug: slug.trim() || slugify(trimmed),
        description: description.trim() || undefined,
        published: false,
      })
      await onCreated()
      notify('产品已创建', 'success')
      onClose()
      navigate(`/products/${res.product.id}`)
    } catch (err) {
      setError(err instanceof Error ? err.message : '创建失败')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal title="新建产品" subtitle="创建新的多端分发产品与独立安装页，默认未公开，可添加平台并上传首个版本后再发布。" onClose={() => { if (!saving) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <Field label="产品名称">
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如 iSlate" autoFocus disabled={saving} />
        </Field>
        <Field label="路径别名" hint={`安装页地址：${window.location.origin}/products/${slug.trim() || slugify(name) || 'your-app'}`}>
          <input className="input input--mono" value={slug} onChange={(e) => setSlug(e.target.value)} placeholder={slugify(name) || '例如 islate'} disabled={saving} />
        </Field>
        <Field label="一句话简介（可选）">
          <input className="input" value={description} onChange={(e) => setDescription(e.target.value)} placeholder="在安装页标题下方展示给测试者" disabled={saving} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" onClick={onClose} disabled={saving}>取消</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>{saving ? '正在创建…' : '创建产品'}</button>
        </div>
      </form>
    </Modal>
  )
}
