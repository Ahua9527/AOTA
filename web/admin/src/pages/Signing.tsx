import { useCallback, useEffect, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon } from '../components/Icon'
import { SpecularCard, StatusPill } from '../components/Primitives'
import {
  createIOSCertificate, deleteSigningSecret, disableVariantSigning, getVariantSigning,
  listSigningSecrets, putSigningSecret, saveVariantSigning,
} from '../lib/api'
import { formatDateTime, platformLabel } from '../lib/format'
import type { AdminVariant, SigningSecret } from '../types'

const IOS_P12 = 'ios-distribution.p12', IOS_PASSWORD = 'ios-distribution.password', IOS_PEM = 'ios-distribution.pem'
const MAC_P12 = 'developer-id.p12', MAC_PASSWORD = 'developer-id.password'

type IdentityKind = 'ios' | 'macos'
type Secrets = Map<string, SigningSecret>
const secretsIn = (items: SigningSecret[], scope: string): Secrets => new Map(items.filter((s) => s.scope === scope).map((s) => [s.name, s]))
const hasIOSIdentity = (team: Secrets) => team.has(IOS_PEM) || (team.has(IOS_P12) && team.has(IOS_PASSWORD))
const hasMacIdentity = (team: Secrets) => team.has(MAC_P12) && team.has(MAC_PASSWORD)

export const canSignPlatform = (platform: string) => platform === 'ios' || platform === 'android' || platform === 'macos'

function useSigningSecrets() {
  const { t } = useTranslation()
  const [items, setItems] = useState<SigningSecret[] | null>(null)
  const [keyOK, setKeyOK] = useState(true)
  const [error, setError] = useState('')
  const load = useCallback(async () => {
    try {
      const r = await listSigningSecrets()
      setItems(r.items || [])
      setKeyOK(r.secret_key_configured)
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : t('common.loadFailed'))
    }
  }, [t])
  useEffect(() => { void load() }, [load])
  return { items, keyOK, error, load }
}

export function SigningPanel() {
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const { items, keyOK, error, load } = useSigningSecrets()
  const [uploading, setUploading] = useState<IdentityKind | null>(null)
  const [busy, setBusy] = useState(false)

  const identities: Record<IdentityKind, { title: string; badge: string; p12: string; password: string; hint: string }> = {
    ios: {
      title: t('signing.iosTitle'),
      badge: t('signing.iosBadge'),
      p12: IOS_P12,
      password: IOS_PASSWORD,
      hint: t('signing.iosHint'),
    },
    macos: {
      title: t('signing.macTitle'),
      badge: t('signing.macBadge'),
      p12: MAC_P12,
      password: MAC_PASSWORD,
      hint: t('signing.macHint'),
    },
  }

  if (!items) {
    return error ? <p className="form-error">{error}</p> : <div className="bento-2"><div className="skeleton-card" /><div className="skeleton-card" /></div>
  }
  const team = secretsIn(items, 'team')
  const updatedAt = (s?: SigningSecret) => (s ? t('signing.updatedAt', { time: formatDateTime(s.updated_at) }) : '')

  async function run(fn: () => Promise<void>) {
    setBusy(true)
    try { await fn() }
    catch (e) { notify(e instanceof Error ? e.message : t('common.actionFailed'), 'danger') }
    finally { setBusy(false); await load() }
  }

  async function requestCertificate() {
    if (!await confirm({
      title: t('signing.reqCertTitle'),
      message: t('signing.reqCertMsg'),
      confirmText: t('signing.reqCertConfirm'),
    })) return
    await run(async () => {
      const r = await createIOSCertificate()
      notify(t('signing.reqCertDone', { time: formatDateTime(r.expires_at) }), 'success')
    })
  }

  async function remove(kind: IdentityKind) {
    const message = kind === 'ios' ? t('signing.delCertIosMsg') : t('signing.delCertMacMsg')
    if (!await confirm({ title: t('signing.delCertTitle', { title: identities[kind].title }), message, confirmText: t('signing.deleteCertBtn'), danger: true })) return
    const names = kind === 'ios' ? [IOS_P12, IOS_PASSWORD, IOS_PEM] : [MAC_P12, MAC_PASSWORD]
    await run(async () => {
      for (const n of names.filter((x) => team.has(x))) await deleteSigningSecret('team', n)
      notify(t('signing.delCertDone'), 'success')
    })
  }

  const iosState = team.has(IOS_PEM)
    ? { text: t('signing.stateAppleManaged'), tone: 'ready' as const, at: team.get(IOS_PEM) }
    : team.has(IOS_P12)
      ? { text: team.has(IOS_PASSWORD) ? t('signing.stateP12Ready') : t('signing.stateP12MissingPw'), tone: team.has(IOS_PASSWORD) ? 'ready' as const : 'warn' as const, at: team.get(IOS_P12) }
      : { text: t('signing.stateUnconfigured'), tone: 'muted' as const, at: undefined }

  const macState = team.has(MAC_P12)
    ? { text: team.has(MAC_PASSWORD) ? t('signing.stateP12Ready') : t('signing.stateP12MissingPw'), tone: team.has(MAC_PASSWORD) ? 'ready' as const : 'warn' as const, at: team.get(MAC_P12) }
    : { text: t('signing.stateUnconfigured'), tone: 'muted' as const, at: undefined }

  const cards: [IdentityKind, typeof iosState][] = [['ios', iosState], ['macos', macState]]

  return (
    <div className="page-stack">
      {!keyOK ? (
        <div className="callout callout--warn" role="alert">
          <Icon name="alert" size={16} />
          <span>{t('signing.keyHelp')}</span>
        </div>
      ) : null}

      <div className="callout callout--info">
        <Icon name="shield" size={15} />
        <span>{t('signing.teamBanner')}</span>
      </div>

      <div className="bento-2">
        {cards.map(([kind, st], idx) => {
          const configured = kind === 'ios' ? team.has(IOS_P12) || team.has(IOS_PEM) : team.has(MAC_P12) || team.has(MAC_PASSWORD)
          const meta = identities[kind]
          return (
            <SpecularCard as="section" className="panel-card stagger-item" style={{ '--i': idx } as React.CSSProperties} key={kind}>
              <div className="panel-head">
                <div>
                  <span className="mini-tag">{meta.badge}</span>
                  <h2 className="panel-title" style={{ marginTop: 8 }}>{meta.title}</h2>
                </div>
                <StatusPill tone={st.tone} label={st.text} beacon={st.tone === 'ready'} />
              </div>

              <p className="panel-desc">{meta.hint}</p>
              {st.at ? <p className="hint-line tabular">{updatedAt(st.at)}</p> : null}

              <div className="row-actions" style={{ marginTop: 'auto', paddingTop: 8 }}>
                {configured ? (
                  <button type="button" className="btn btn--soft btn--sm btn--danger-text" disabled={busy} onClick={() => void remove(kind)}>
                    <Icon name="trash" size={14} />
                    <span>{t('signing.deleteCertBtn')}</span>
                  </button>
                ) : (
                  <>
                    <button type="button" className="btn btn--primary btn--sm cta-sheen" disabled={busy || !keyOK} onClick={() => setUploading(kind)}>
                      <Icon name="upload" size={14} />
                      <span>{t('signing.uploadP12Btn')}</span>
                    </button>
                    {kind === 'ios' ? (
                      <button type="button" className="btn btn--soft btn--sm" disabled={busy || !keyOK} onClick={() => void requestCertificate()}>
                        <Icon name="sparkles" size={14} />
                        <span>{t('signing.requestAppleBtn')}</span>
                      </button>
                    ) : null}
                  </>
                )}
              </div>
            </SpecularCard>
          )
        })}
      </div>

      {uploading ? (
        <UploadIdentityModal
          meta={identities[uploading]}
          onClose={() => setUploading(null)}
          onSaved={async () => { setUploading(null); await load() }}
        />
      ) : null}
    </div>
  )
}

function UploadIdentityModal({
  meta, onClose, onSaved,
}: {
  meta: { title: string; p12: string; password: string; hint: string }
  onClose: () => void
  onSaved: () => Promise<void>
}) {
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [file, setFile] = useState<File | null>(null)
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!file) { setError(t('signing.errSelectP12')); return }
    if (!password) { setError(t('signing.errEnterPassword')); return }
    setBusy(true); setError('')
    try {
      await putSigningSecret('team', meta.p12, file)
      await putSigningSecret('team', meta.password, password)
      notify(t('signing.certSaved'), 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={t('signing.uploadModalTitle', { title: meta.title })} subtitle={meta.hint} onClose={() => { if (!busy) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <Field label={t('signing.p12FileLabel')}>
          <input className="input input--file" type="file" accept=".p12,.pfx" onChange={(e) => setFile(e.target.files?.[0] || null)} disabled={busy} />
        </Field>
        <Field label={t('signing.p12PasswordLabel')}>
          <input className="input" type="password" value={password} onChange={(e) => setPassword(e.target.value)} placeholder={t('signing.p12PasswordPlaceholder')} autoComplete="new-password" disabled={busy} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" disabled={busy} onClick={onClose}>{t('common.cancel')}</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={busy}>{busy ? t('common.saving') : t('signing.encryptSave')}</button>
        </div>
      </form>
    </Modal>
  )
}

export function SigningModal({
  variant, onClose, onChanged,
}: {
  variant: AdminVariant
  onClose: () => void
  onChanged: (enabled: boolean) => void
}) {
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const { items, keyOK, error: loadError } = useSigningSecrets()
  const [enabled, setEnabled] = useState<boolean | null>(null)
  const [isDefault, setIsDefault] = useState(false)
  const [f, setF] = useState({ identifier: variant.identifier || '', keyAlias: '', storePassword: '', keyPassword: '' })
  const [keystore, setKeystore] = useState<File | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    getVariantSigning(variant.id)
      .then((r) => {
        setEnabled(r.enabled)
        setIsDefault(Boolean(r.default))
        const p = r.policy
        if (p) setF((c) => ({ ...c, identifier: p.identifier || c.identifier, keyAlias: p.key_alias || '' }))
      })
      .catch((e: unknown) => setError(e instanceof Error ? e.message : t('common.loadFailed')))
  }, [variant.id, t])

  const platform = variant.platform
  const team = secretsIn(items || [], 'team')
  const own = secretsIn(items || [], variant.id)
  const profiles = [...own.values()].filter((s) => s.name.startsWith('profiles/'))
  const updatedAt = (s?: SigningSecret) => (s ? t('signing.updatedAt', { time: formatDateTime(s.updated_at) }) : '')
  const stored = (name: string) => (own.has(name) ? t('signing.configuredAt', { time: updatedAt(own.get(name)) }) : t('signing.stateUnconfigured'))

  async function save(e: FormEvent) {
    e.preventDefault()
    const identifier = platform === 'macos' ? '' : f.identifier.trim(), keyAlias = f.keyAlias.trim()
    const missing = platform !== 'macos' && !identifier ? (platform === 'ios' ? t('signing.errBundleId') : t('signing.errPackageName'))
      : platform !== 'android' ? ''
      : !keyAlias ? t('signing.errKeyAlias')
      : !keystore && !own.has('android.keystore') ? t('signing.errKeystoreFile')
      : !f.storePassword && !own.has('store-password') ? t('signing.errStorePassword')
      : !f.keyPassword && !own.has('key-password') ? t('signing.errKeyPassword') : ''
    if (missing) { setError(missing); return }
    setBusy(true); setError('')
    try {
      if (platform === 'android') {
        if (keystore) await putSigningSecret(variant.id, 'android.keystore', keystore)
        if (f.storePassword) await putSigningSecret(variant.id, 'store-password', f.storePassword)
        if (f.keyPassword) await putSigningSecret(variant.id, 'key-password', f.keyPassword)
      }
      await saveVariantSigning(variant.id, { identifier, key_alias: platform === 'android' ? keyAlias : '' })
      notify(enabled ? t('signing.signingSaved') : t('signing.signingEnabled'), 'success')
      onChanged(true)
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  async function disable() {
    if (!await confirm({
      title: t('signing.disableTitle'),
      message: t('signing.disableMsg'),
      confirmText: t('signing.disableConfirm'),
      danger: true,
    })) return
    setBusy(true); setError('')
    try {
      await disableVariantSigning(variant.id)
      notify(t('signing.signingDisabled'), 'success')
      onChanged(false)
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.actionFailed'))
    } finally {
      setBusy(false)
    }
  }

  const loading = enabled === null || !items

  return (
    <Modal title={t('signing.variantModalTitle', { platform: platformLabel(platform) })} size="wide" onClose={() => { if (!busy) onClose() }}>
      {loading ? (
        error || loadError ? <p className="form-error" role="alert">{error || loadError}</p> : <p className="hint-line">{t('signing.loadingStatus')}</p>
      ) : (
        <form className="form-stack" onSubmit={save}>
          <div className="signing-status-banner">
            <StatusPill tone={enabled ? 'ready' : 'muted'} label={enabled ? (isDefault ? t('signing.statusDefaultOn') : t('signing.statusOn')) : t('signing.statusOff')} beacon={Boolean(enabled)} />
            <span className="hint-line">
              {isDefault ? t('signing.defaultOnDesc') : t('signing.manualDesc')}
            </span>
          </div>

          {!keyOK ? <div className="callout callout--warn"><Icon name="alert" size={15} /><span>{t('signing.keyHelp')}</span></div> : null}

          {platform === 'ios' ? (
            <>
              <Field label="Bundle ID">
                <input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" disabled={busy} />
              </Field>
              <p className="hint-line">{t('signing.iosBundleHint')}</p>
              {!hasIOSIdentity(team) ? (
                <div className="callout callout--warn">
                  <Icon name="alert" size={15} />
                  <span>{t('signing.iosNoCertPrefix')}<a href="#/signing">{t('signing.iosNoCertLink')}</a>{t('signing.iosNoCertSuffix')}</span>
                </div>
              ) : null}
              <div className="secret-list">
                <span className="drawer-label">{t('signing.generatedProfiles')}</span>
                {profiles.length === 0 ? (
                  <p className="hint-line">{t('signing.noProfilesYet')}</p>
                ) : (
                  <div className="compact-list">
                    {profiles.map((s) => (
                      <div className="compact-row" key={s.name}>
                        <code className="compact-row-title">{s.name.replace(/^profiles\//, '')}</code>
                        <span className="compact-row-sub">{updatedAt(s)}</span>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            </>
          ) : platform === 'android' ? (
            <>
              <div className="field-row">
                <Field label={t('signing.androidPackageLabel')}><input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" disabled={busy} /></Field>
                <Field label={t('signing.androidKeyAliasLabel')}><input className="input input--mono" value={f.keyAlias} onChange={(e) => setF({ ...f, keyAlias: e.target.value })} placeholder="release" disabled={busy} /></Field>
              </div>
              <Field label={t('signing.androidKeystoreLabel')} hint={`${stored('android.keystore')}${own.has('android.keystore') ? t('signing.androidKeystoreReplace') : ''}`}>
                <input className="input input--file" type="file" onChange={(e) => setKeystore(e.target.files?.[0] || null)} disabled={busy || !keyOK} />
              </Field>
              <div className="field-row">
                <Field label={t('signing.androidStorePwLabel')} hint={stored('store-password')}>
                  <input className="input" type="password" value={f.storePassword} onChange={(e) => setF({ ...f, storePassword: e.target.value })} placeholder={own.has('store-password') ? t('signing.configuredKeep') : t('signing.androidStorePwLabel')} autoComplete="new-password" disabled={busy || !keyOK} />
                </Field>
                <Field label={t('signing.androidKeyPwLabel')} hint={stored('key-password')}>
                  <input className="input" type="password" value={f.keyPassword} onChange={(e) => setF({ ...f, keyPassword: e.target.value })} placeholder={own.has('key-password') ? t('signing.configuredKeep') : t('signing.androidKeyPwLabel')} autoComplete="new-password" disabled={busy || !keyOK} />
                </Field>
              </div>
              <p className="hint-line">{t('signing.androidHint')}</p>
            </>
          ) : (
            <>
              <p className="hint-line">{t('signing.macModalHint')}</p>
              {!hasMacIdentity(team) ? (
                <div className="callout callout--warn">
                  <Icon name="alert" size={15} />
                  <span>{t('signing.macNoCertPrefix')}<a href="#/signing">{t('signing.iosNoCertLink')}</a>{t('signing.iosNoCertSuffix')}</span>
                </div>
              ) : null}
            </>
          )}

          {error ? <p className="form-error" role="alert">{error}</p> : null}
          <div className="modal-actions">
            {enabled ? <button type="button" className="btn btn--soft btn--danger-text" disabled={busy} onClick={() => void disable()}>{t('signing.disableConfirm')}</button> : null}
            <button type="button" className="btn btn--soft" disabled={busy} onClick={onClose}>{t('common.cancel')}</button>
            <button type="submit" className="btn btn--primary cta-sheen" disabled={busy || !keyOK}>{busy ? t('common.saving') : enabled ? t('signing.saveSettingsBtn') : t('signing.saveAndEnableBtn')}</button>
          </div>
        </form>
      )}
    </Modal>
  )
}
