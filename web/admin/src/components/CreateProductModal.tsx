import { useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, useFeedback } from './Feedback'
import { Modal } from './Modal'
import { createProduct } from '../lib/api'
import { slugify } from '../lib/format'
import { navigate } from '../lib/router'

export function CreateProductModal({
  onClose, onCreated,
}: {
  onClose: () => void
  onCreated: () => Promise<void>
}) {
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const [description, setDescription] = useState('')
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    const trimmed = name.trim()
    if (!trimmed) { setError(t('createProduct.errNameRequired')); return }
    setSaving(true); setError('')
    try {
      const res = await createProduct({
        name: trimmed,
        slug: slug.trim() || slugify(trimmed),
        description: description.trim() || undefined,
        published: false,
      })
      await onCreated()
      notify(t('createProduct.created'), 'success')
      onClose()
      navigate(`/products/${res.product.id}`)
    } catch (err) {
      setError(err instanceof Error ? err.message : t('createProduct.errCreateFailed'))
    } finally {
      setSaving(false)
    }
  }

  const previewUrl = `${window.location.origin}/products/${slug.trim() || slugify(name) || 'your-app'}`

  return (
    <Modal title={t('createProduct.title')} subtitle={t('createProduct.subtitle')} onClose={() => { if (!saving) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <Field label={t('createProduct.nameLabel')}>
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder={t('createProduct.namePlaceholder')} autoFocus disabled={saving} />
        </Field>
        <Field label={t('createProduct.slugLabel')} hint={t('createProduct.slugHint', { url: previewUrl })}>
          <input className="input input--mono" value={slug} onChange={(e) => setSlug(e.target.value)} placeholder={slugify(name) || t('createProduct.slugPlaceholder')} disabled={saving} />
        </Field>
        <Field label={t('createProduct.descLabel')}>
          <input className="input" value={description} onChange={(e) => setDescription(e.target.value)} placeholder={t('createProduct.descPlaceholder')} disabled={saving} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--outline btn--sm" onClick={onClose} disabled={saving}>{t('common.cancel')}</button>
          <button type="submit" className="btn btn--primary btn--sm" disabled={saving}>{saving ? t('createProduct.creating') : t('createProduct.submit')}</button>
        </div>
      </form>
    </Modal>
  )
}
