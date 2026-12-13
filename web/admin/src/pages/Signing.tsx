import { useCallback, useEffect, useState, type FormEvent } from 'react'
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
const KEY_HELP = '签名材料加密保存在数据库里，服务器需要先设置 AOTA_SECRET_KEY：用 openssl rand -base64 32 生成一个值，加到容器环境变量后重启 AOTA。设置之前无法上传签名材料。'

const IDENTITIES = {
  ios: {
    title: 'iOS 分发证书',
    badge: 'Ad-Hoc 自动重签',
    p12: IOS_P12,
    password: IOS_PASSWORD,
    hint: '用于将 iOS 安装包重签为 Ad-Hoc，全团队共用一张。配置后所有 iOS 产品默认自动启用服务端重签，新登记 UDID 后自动触发更新。',
  },
  macos: {
    title: 'macOS Developer ID 证书',
    badge: '签名与 Apple 公证',
    p12: MAC_P12,
    password: MAC_PASSWORD,
    hint: '用于 macOS 服务端签名与公证。请从钥匙串导出 Developer ID Application 证书（含私钥）为 .p12；公证会复用「系统设置」中的 Apple Developer API。',
  },
}
type IdentityKind = keyof typeof IDENTITIES

type Secrets = Map<string, SigningSecret>
const secretsIn = (items: SigningSecret[], scope: string): Secrets => new Map(items.filter((s) => s.scope === scope).map((s) => [s.name, s]))
const updatedAt = (s?: SigningSecret) => (s ? `更新于 ${formatDateTime(s.updated_at)}` : '')
const hasIOSIdentity = (team: Secrets) => team.has(IOS_PEM) || (team.has(IOS_P12) && team.has(IOS_PASSWORD))
const hasMacIdentity = (team: Secrets) => team.has(MAC_P12) && team.has(MAC_PASSWORD)

/** Platforms AOTA can sign on the server. */
export const canSignPlatform = (platform: string) => platform === 'ios' || platform === 'android' || platform === 'macos'

function useSigningSecrets() {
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
      setError(e instanceof Error ? e.message : '加载失败')
    }
  }, [])
  useEffect(() => { void load() }, [load])
  return { items, keyOK, error, load }
}

export function SigningPanel() {
  const { notify, confirm } = useFeedback()
  const { items, keyOK, error, load } = useSigningSecrets()
  const [uploading, setUploading] = useState<IdentityKind | null>(null)
  const [busy, setBusy] = useState(false)

  if (!items) {
    return error ? <p className="form-error">{error}</p> : <div className="bento-2"><div className="skeleton-card" /><div className="skeleton-card" /></div>
  }
  const team = secretsIn(items, 'team')

  async function run(fn: () => Promise<void>) {
    setBusy(true)
    try { await fn() }
    catch (e) { notify(e instanceof Error ? e.message : '操作失败', 'danger') }
    finally { setBusy(false); await load() }
  }

  async function requestCertificate() {
    if (!await confirm({
      title: '向 Apple 申请分发证书',
      message: 'AOTA 将使用「系统设置」中的 Apple Developer API 密钥申请一张 Apple Distribution 证书，私钥仅加密保存在当前服务器。每个团队证书名额有限，申请会占用一个名额。',
      confirmText: '申请证书',
    })) return
    await run(async () => {
      const r = await createIOSCertificate()
      notify(`证书已申请，有效期至 ${formatDateTime(r.expires_at)}`, 'success')
    })
  }

  async function remove(kind: IdentityKind) {
    const message = kind === 'ios'
      ? '删除后，iOS 安装包将无法在服务端自动重签，直到重新添加证书。证书本身不会在 Apple 侧吊销，不再使用时请前往 Apple Developer 网站手动吊销。'
      : '删除后，macOS 安装包将无法在服务端签名和公证，直到重新添加证书。'
    if (!await confirm({ title: `删除${IDENTITIES[kind].title}`, message, confirmText: '删除证书', danger: true })) return
    const names = kind === 'ios' ? [IOS_P12, IOS_PASSWORD, IOS_PEM] : [MAC_P12, MAC_PASSWORD]
    await run(async () => {
      for (const n of names.filter((x) => team.has(x))) await deleteSigningSecret('team', n)
      notify('证书已删除', 'success')
    })
  }

  const iosState = team.has(IOS_PEM)
    ? { text: '已由 AOTA 向 Apple 申请', tone: 'ready' as const, at: team.get(IOS_PEM) }
    : team.has(IOS_P12)
      ? { text: team.has(IOS_PASSWORD) ? '已上传 .p12 证书' : '已上传 .p12，缺少密码', tone: team.has(IOS_PASSWORD) ? 'ready' as const : 'warn' as const, at: team.get(IOS_P12) }
      : { text: '未配置', tone: 'muted' as const, at: undefined }

  const macState = team.has(MAC_P12)
    ? { text: team.has(MAC_PASSWORD) ? '已上传 .p12 证书' : '已上传 .p12，缺少密码', tone: team.has(MAC_PASSWORD) ? 'ready' as const : 'warn' as const, at: team.get(MAC_P12) }
    : { text: '未配置', tone: 'muted' as const, at: undefined }

  const cards: [IdentityKind, typeof iosState][] = [['ios', iosState], ['macos', macState]]

  return (
    <div className="page-stack">
      {!keyOK ? (
        <div className="callout callout--warn" role="alert">
          <Icon name="alert" size={16} />
          <span>{KEY_HELP}</span>
        </div>
      ) : null}

      <div className="callout callout--info">
        <Icon name="shield" size={15} />
        <span>此处管理全团队共用的证书身份；单个产品的 Android Keystore 或平台级签名覆盖可在对应产品工作台的「自动签名」中配置。</span>
      </div>

      <div className="bento-2">
        {cards.map(([kind, st], idx) => {
          const configured = kind === 'ios' ? team.has(IOS_P12) || team.has(IOS_PEM) : team.has(MAC_P12) || team.has(MAC_PASSWORD)
          const meta = IDENTITIES[kind]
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
                    <span>删除证书</span>
                  </button>
                ) : (
                  <>
                    <button type="button" className="btn btn--primary btn--sm cta-sheen" disabled={busy || !keyOK} onClick={() => setUploading(kind)}>
                      <Icon name="upload" size={14} />
                      <span>上传 .p12</span>
                    </button>
                    {kind === 'ios' ? (
                      <button type="button" className="btn btn--soft btn--sm" disabled={busy || !keyOK} onClick={() => void requestCertificate()}>
                        <Icon name="sparkles" size={14} />
                        <span>向 Apple 自动申请</span>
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
          kind={uploading}
          onClose={() => setUploading(null)}
          onSaved={async () => { setUploading(null); await load() }}
        />
      ) : null}
    </div>
  )
}

function UploadIdentityModal({ kind, onClose, onSaved }: { kind: IdentityKind; onClose: () => void; onSaved: () => Promise<void> }) {
  const { notify } = useFeedback()
  const id = IDENTITIES[kind]
  const [file, setFile] = useState<File | null>(null)
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!file) { setError('请选择 .p12 文件'); return }
    if (!password) { setError('请填写证书密码'); return }
    setBusy(true); setError('')
    try {
      await putSigningSecret('team', id.p12, file)
      await putSigningSecret('team', id.password, password)
      notify('证书已加密保存', 'success')
      await onSaved()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={`上传${id.title}`} subtitle={id.hint} onClose={() => { if (!busy) onClose() }}>
      <form className="form-stack" onSubmit={submit}>
        <Field label="证书文件 (.p12)">
          <input className="input input--file" type="file" accept=".p12,.pfx" onChange={(e) => setFile(e.target.files?.[0] || null)} disabled={busy} />
        </Field>
        <Field label="证书密码">
          <input className="input" type="password" value={password} onChange={(e) => setPassword(e.target.value)} placeholder="导出 .p12 时设置的密码" autoComplete="new-password" disabled={busy} />
        </Field>
        {error ? <p className="form-error" role="alert">{error}</p> : null}
        <div className="modal-actions">
          <button type="button" className="btn btn--soft" disabled={busy} onClick={onClose}>取消</button>
          <button type="submit" className="btn btn--primary cta-sheen" disabled={busy}>{busy ? '正在保存…' : '加密保存'}</button>
        </div>
      </form>
    </Modal>
  )
}

/** Per-variant signing: turns automatic signing on or off and holds the variant's own materials. */
export function SigningModal({
  variant, onClose, onChanged,
}: {
  variant: AdminVariant
  onClose: () => void
  onChanged: (enabled: boolean) => void
}) {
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
      .catch((e: unknown) => setError(e instanceof Error ? e.message : '加载失败'))
  }, [variant.id])

  const platform = variant.platform
  const team = secretsIn(items || [], 'team')
  const own = secretsIn(items || [], variant.id)
  const profiles = [...own.values()].filter((s) => s.name.startsWith('profiles/'))
  const stored = (name: string) => (own.has(name) ? `已配置 · ${updatedAt(own.get(name))}` : '未配置')

  async function save(e: FormEvent) {
    e.preventDefault()
    const identifier = platform === 'macos' ? '' : f.identifier.trim(), keyAlias = f.keyAlias.trim()
    const missing = platform !== 'macos' && !identifier ? (platform === 'ios' ? '请填写 Bundle ID' : '请填写包名')
      : platform !== 'android' ? ''
      : !keyAlias ? '请填写密钥别名'
      : !keystore && !own.has('android.keystore') ? '请上传 keystore 文件'
      : !f.storePassword && !own.has('store-password') ? '请填写 keystore 密码'
      : !f.keyPassword && !own.has('key-password') ? '请填写密钥密码' : ''
    if (missing) { setError(missing); return }
    setBusy(true); setError('')
    try {
      if (platform === 'android') {
        if (keystore) await putSigningSecret(variant.id, 'android.keystore', keystore)
        if (f.storePassword) await putSigningSecret(variant.id, 'store-password', f.storePassword)
        if (f.keyPassword) await putSigningSecret(variant.id, 'key-password', f.keyPassword)
      }
      await saveVariantSigning(variant.id, { identifier, key_alias: platform === 'android' ? keyAlias : '' })
      notify(enabled ? '签名设置已保存' : '签名已开启', 'success')
      onChanged(true)
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setBusy(false)
    }
  }

  async function disable() {
    if (!await confirm({
      title: '关闭自动签名',
      message: '关闭后，之后上传的安装包不再自动签名。已保存的密钥和描述文件会保留，重新开启即可继续使用。',
      confirmText: '关闭签名',
      danger: true,
    })) return
    setBusy(true); setError('')
    try {
      await disableVariantSigning(variant.id)
      notify('签名已关闭', 'success')
      onChanged(false)
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : '操作失败')
    } finally {
      setBusy(false)
    }
  }

  const loading = enabled === null || !items

  return (
    <Modal title={`${platformLabel(platform)} 自动签名`} size="wide" onClose={() => { if (!busy) onClose() }}>
      {loading ? (
        error || loadError ? <p className="form-error" role="alert">{error || loadError}</p> : <p className="hint-line">正在加载签名状态…</p>
      ) : (
        <form className="form-stack" onSubmit={save}>
          <div className="signing-status-banner">
            <StatusPill tone={enabled ? 'ready' : 'muted'} label={enabled ? (isDefault ? '已默认开启' : '已开启') : '未开启'} beacon={Boolean(enabled)} />
            <span className="hint-line">
              {isDefault
                ? '已配置团队 iOS 分发证书时，所有 iOS 产品默认自动签名并随新设备自动重签；可在此锁定指定 Bundle ID 或单独关闭。'
                : '开启后，之后上传的安装包会在服务器上自动签名；已发布的版本不受影响。'}
            </span>
          </div>

          {!keyOK ? <div className="callout callout--warn"><Icon name="alert" size={15} /><span>{KEY_HELP}</span></div> : null}

          {platform === 'ios' ? (
            <>
              <Field label="Bundle ID">
                <input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" disabled={busy} />
              </Field>
              <p className="hint-line">AOTA 会用团队 iOS 分发证书将安装包重签为 Ad-Hoc，并通过 Apple Developer API 自动生成包含全部已登记设备的描述文件。</p>
              {!hasIOSIdentity(team) ? (
                <div className="callout callout--warn">
                  <Icon name="alert" size={15} />
                  <span>还没有可用的团队 iOS 分发证书，请先前往 <a href="#/signing">签名与证书</a> 添加。</span>
                </div>
              ) : null}
              <div className="secret-list">
                <span className="drawer-label">已生成的描述文件</span>
                {profiles.length === 0 ? (
                  <p className="hint-line">尚未生成，首次服务端签名时会自动拉取并缓存。</p>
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
                <Field label="包名"><input className="input input--mono" value={f.identifier} onChange={(e) => setF({ ...f, identifier: e.target.value })} placeholder="com.example.app" disabled={busy} /></Field>
                <Field label="密钥别名"><input className="input input--mono" value={f.keyAlias} onChange={(e) => setF({ ...f, keyAlias: e.target.value })} placeholder="release" disabled={busy} /></Field>
              </div>
              <Field label="Keystore 文件" hint={`${stored('android.keystore')}${own.has('android.keystore') ? '，重新选择会替换' : ''}`}>
                <input className="input input--file" type="file" onChange={(e) => setKeystore(e.target.files?.[0] || null)} disabled={busy || !keyOK} />
              </Field>
              <div className="field-row">
                <Field label="Keystore 密码" hint={stored('store-password')}>
                  <input className="input" type="password" value={f.storePassword} onChange={(e) => setF({ ...f, storePassword: e.target.value })} placeholder={own.has('store-password') ? '已配置，留空保持不变' : 'Keystore 密码'} autoComplete="new-password" disabled={busy || !keyOK} />
                </Field>
                <Field label="密钥密码" hint={stored('key-password')}>
                  <input className="input" type="password" value={f.keyPassword} onChange={(e) => setF({ ...f, keyPassword: e.target.value })} placeholder={own.has('key-password') ? '已配置，留空保持不变' : '密钥密码'} autoComplete="new-password" disabled={busy || !keyOK} />
                </Field>
              </div>
              <p className="hint-line">仅接受未签名的 APK；请妥善备份 keystore，一旦更换密钥，已安装用户将无法直接覆盖升级。</p>
            </>
          ) : (
            <>
              <p className="hint-line">开启后，AOTA 将使用团队 Developer ID 证书完成签名，并调用「系统设置」中的 Apple Developer API 提交 Apple 公证与装订。</p>
              {!hasMacIdentity(team) ? (
                <div className="callout callout--warn">
                  <Icon name="alert" size={15} />
                  <span>还没有可用的团队 Developer ID 证书，请先前往 <a href="#/signing">签名与证书</a> 添加。</span>
                </div>
              ) : null}
            </>
          )}

          {error ? <p className="form-error" role="alert">{error}</p> : null}
          <div className="modal-actions">
            {enabled ? <button type="button" className="btn btn--soft btn--danger-text" disabled={busy} onClick={() => void disable()}>关闭签名</button> : null}
            <button type="button" className="btn btn--soft" disabled={busy} onClick={onClose}>取消</button>
            <button type="submit" className="btn btn--primary cta-sheen" disabled={busy || !keyOK}>{busy ? '正在保存…' : enabled ? '保存设置' : '保存并开启'}</button>
          </div>
        </form>
      )}
    </Modal>
  )
}
