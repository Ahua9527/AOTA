import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon } from '../components/Icon'
import { CopyButton, EmptyState, SegmentedControl, SpecularCard, StatusPill, Switch } from '../components/Primitives'
import {
  downloadWithToken, getAppleStatus, getSettings, listEvents, listIOSDevices, listIOSVariants, listVariants,
  registerDevicesBatch, registerDeviceToApple, renameIOSDevice, runBackup, translateApiMessage, updateSettings, type AppleStatus,
} from '../lib/api'
import { eventTypeLabel, formatDateTime, formatShortDate, joinClasses, platformLabel } from '../lib/format'
import { SigningPanel } from './Signing'
import type { EventItem, IOSDevice, IOSVariantOption, SystemSettings, VariantOption } from '../types'

export type DeviceSettingsView = 'devices' | 'records' | 'settings' | 'signing'

const EVENT_TYPES = ['visit', 'click', 'download', 'install', 'bind', 'upload', 'resign', 'resign_failed']
const resigningNote = (n?: number) => (n ? `正在后台重签 ${n} 个 iOS 版本，结果见「分发记录」。` : '')
const STAT_META = [
  ['visit', '页面访问', 'eye'],
  ['click', '下载点击', 'external'],
  ['download', '文件下载', 'download'],
  ['upload', '版本上传', 'upload'],
] as const

const EMPTY_SETTINGS = {
  organization: '', primaryDomain: '', downloadDomain: '', uploadDomain: '', storageType: 'local' as 'local' | 's3',
  s3Endpoint: '', s3Bucket: '', s3AccessKey: '', s3SecretKey: '', s3PublicURL: '',
  appleKeyID: '', appleIssuerID: '', appleTeamID: '', applePrivateKey: '',
  backupEnabled: false, backupHours: '24', backupKeep: '7',
}
type BackupStatus = Pick<SystemSettings, 'last_backup_at' | 'last_backup_key' | 'last_backup_error'>

export function DeviceSettingsPage({ view, onDevicesChanged }: { view: DeviceSettingsView; onDevicesChanged?: () => void }) {
  if (view === 'devices') return <DevicesPanel onChanged={onDevicesChanged} />
  if (view === 'records') return <RecordsPanel />
  if (view === 'signing') {
    return (
      <div className="page-stack">
        <header className="page-header">
          <div>
            <h1 className="page-title">签名与证书</h1>
            <p className="page-desc">管理团队级 iOS 分发证书与 macOS Developer ID，支撑全自动服务端签名与公证。</p>
          </div>
        </header>
        <SigningPanel />
      </div>
    )
  }
  return <SettingsPanel />
}

type DeviceFilter = 'all' | 'pending' | 'registered'

function DevicesPanel({ onChanged }: { onChanged?: () => void }) {
  const { notify } = useFeedback()
  const [devices, setDevices] = useState<IOSDevice[]>([])
  const [total, setTotal] = useState(0)
  const [variants, setVariants] = useState<IOSVariantOption[]>([])
  const [query, setQuery] = useState('')
  const [variantFilter, setVariantFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState<DeviceFilter>('all')
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [notice, setNotice] = useState('')
  const [renaming, setRenaming] = useState<IOSDevice | null>(null)
  const [name, setName] = useState('')
  const [renameError, setRenameError] = useState('')

  useEffect(() => { listIOSVariants().then(setVariants).catch(() => setVariants([])) }, [])

  const load = useCallback(async () => {
    setLoading(true); setError('')
    try {
      const data = await listIOSDevices({ q: query.trim(), variantID: variantFilter })
      const items = data.items || []
      setDevices(items)
      setTotal(data.total || 0)
      setSelected((cur) => {
        const ok = new Set(items.filter((d) => !d.apple_registered).map((d) => d.id))
        return new Set([...cur].filter((id) => ok.has(id)))
      })
    } catch (e) {
      setError(e instanceof Error ? e.message : '加载失败')
    } finally {
      setLoading(false)
    }
  }, [query, variantFilter])

  useEffect(() => {
    const t = window.setTimeout(() => void load(), query ? 240 : 0)
    return () => window.clearTimeout(t)
  }, [load, query])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, v.display_name && v.display_name !== v.product_name ? `${v.product_name} · ${v.display_name}` : v.product_name])),
    [variants],
  )

  const pendingCount = useMemo(() => devices.filter((d) => !d.apple_registered).length, [devices])
  const registeredCount = devices.length - pendingCount

  const visible = useMemo(() => {
    if (statusFilter === 'pending') return devices.filter((d) => !d.apple_registered)
    if (statusFilter === 'registered') return devices.filter((d) => d.apple_registered)
    return devices
  }, [devices, statusFilter])

  const selectable = visible.filter((d) => !d.apple_registered)
  const allSelected = selectable.length > 0 && selectable.every((d) => selected.has(d.id))
  const toggle = (id: string) => setSelected((cur) => { const n = new Set(cur); n.has(id) ? n.delete(id) : n.add(id); return n })

  async function registerOne(d: IOSDevice) {
    setBusy(true)
    try {
      const r = await registerDeviceToApple(d.id)
      setDevices((cur) => cur.map((x) => (x.id === d.id ? { ...x, apple_registered: true } : x)))
      setSelected((cur) => { const n = new Set(cur); n.delete(d.id); return n })
      onChanged?.()
      notify(r.resigning ? `已登记 ${d.device_name || d.udid}。${resigningNote(r.resigning)}` : `已登记 ${d.device_name || d.udid}`, 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : '登记失败', 'danger')
    } finally {
      setBusy(false)
    }
  }

  async function registerSelected() {
    const ids = [...selected]; if (!ids.length) return
    setBusy(true); setNotice('')
    try {
      const r = await registerDevicesBatch(ids)
      const failed = r.results.filter((x) => !x.success).map((x) => x.device_id)
      setSelected(new Set(failed))
      setNotice(`成功 ${r.success_count} 台，失败 ${r.fail_count} 台。${failed.length ? '失败项已保留勾选，可一键重试。' : ''}${resigningNote(r.resigning)}`)
      notify(failed.length ? `${r.fail_count} 台登记失败，可重试` : '批量登记完成', failed.length ? 'danger' : 'success')
      await load()
      onChanged?.()
    } catch (e) {
      notify(e instanceof Error ? e.message : '批量登记失败', 'danger')
    } finally {
      setBusy(false)
    }
  }

  async function saveName(e: FormEvent) {
    e.preventDefault(); if (!renaming || busy) return
    const next = name.trim()
    if (!next || [...next].length > 128) { setRenameError('设备名称须为 1 至 128 个字符'); return }
    setBusy(true); setRenameError('')
    try {
      const u = await renameIOSDevice(renaming.id, next)
      setDevices((cur) => cur.map((x) => (x.id === renaming.id ? { ...x, ...u } : x)))
      setRenaming(null)
      notify('设备名称已更新', 'success')
      if (query.trim()) await load()
    } catch (err) {
      setRenameError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">iOS 设备</h1>
          <p className="page-desc">管理测试者通过安装页提交的 UDID，一键同步至 Apple Developer 并自动触发重签。</p>
        </div>
        <div className="row-actions">
          <button
            type="button"
            className="btn btn--soft btn--sm"
            onClick={async () => {
              try {
                await downloadWithToken(`/admin/exports/ios_devices.csv${variantFilter ? `?variant_id=${encodeURIComponent(variantFilter)}` : ''}`, 'ios_devices.csv')
                notify('CSV 已导出', 'success')
              } catch (e) {
                notify(e instanceof Error ? e.message : '导出失败', 'danger')
              }
            }}
          >
            <Icon name="download" size={14} />
            <span>导出 CSV</span>
          </button>
          <button type="button" className="btn btn--primary btn--sm cta-sheen" disabled={!selected.size || busy} onClick={() => void registerSelected()}>
            <Icon name="apple" size={14} />
            <span>{selected.size ? `批量登记 Apple (${selected.size})` : '批量登记 Apple'}</span>
          </button>
        </div>
      </header>

      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <div className="search-wrap">
            <Icon name="search" size={15} className="search-icon" />
            <input className="input input--search" type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder="搜索设备名称或 UDID…" aria-label="搜索设备" />
          </div>
          <select className="input input--compact" value={variantFilter} onChange={(e) => setVariantFilter(e.target.value)} aria-label="按 iOS 变体筛选">
            <option value="">全部 iOS 变体</option>
            {variants.map((v) => <option key={v.id} value={v.id}>{variantNames.get(v.id)}</option>)}
          </select>
        </div>
        <SegmentedControl<DeviceFilter>
          ariaLabel="按登记状态筛选"
          value={statusFilter}
          onChange={setStatusFilter}
          options={[
            { value: 'all', label: '全部', count: devices.length },
            { value: 'pending', label: '待登记', count: pendingCount },
            { value: 'registered', label: '已登记', count: registeredCount },
          ]}
        />
      </div>

      {notice ? <div className="callout callout--ready" role="status"><Icon name="check" size={15} /><span>{notice}</span></div> : null}
      {error ? <p className="form-error">{error}</p> : null}

      <div className="list-bar">
        <label className="check-line check-line--compact">
          <input
            type="checkbox"
            checked={allSelected}
            onChange={() => setSelected(allSelected ? new Set() : new Set(selectable.map((d) => d.id)))}
            disabled={!selectable.length}
          />
          <span>全选当前待登记设备 · {selectable.length} 台待登记 / 共 {total} 台</span>
        </label>
      </div>

      {loading ? (
        <div className="skeleton-list" />
      ) : visible.length === 0 ? (
        <EmptyState icon="smartphone" title="没有匹配的 iOS 设备" description="当测试者在 iPhone / iPad 上打开安装页并安装描述文件后，设备会自动出现在这里。" />
      ) : (
        <div className="surface-list">
          {visible.map((d, idx) => (
            <div className="data-row stagger-item" style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={d.id}>
              <div className="device-left">
                <input type="checkbox" checked={selected.has(d.id)} disabled={d.apple_registered} onChange={() => toggle(d.id)} aria-label={d.device_name || d.udid} />
                <div className="data-row-main">
                  <div className="data-row-title-line">
                    <span className="data-row-title">{d.device_name || d.model_name || '未命名设备'}</span>
                    {d.os_version || d.model ? <span className="mini-tag">{d.os_version || d.model}</span> : null}
                  </div>
                  <div className="udid-line">
                    <code className="udid-code">{d.udid}</code>
                    <CopyButton value={d.udid} label="UDID" copiedLabel="已复制" variant="ghost" size="xs" />
                  </div>
                </div>
              </div>

              <div className="device-right">
                <StatusPill tone={d.apple_registered ? 'ready' : 'warn'} label={d.apple_registered ? '已登记 Apple' : '待登记'} beacon={!d.apple_registered} />
                <span className="device-date tabular">{formatShortDate(d.apple_registered_at || d.created_at)}</span>
                <button type="button" className="btn btn--ghost btn--xs" disabled={busy} onClick={() => { setName(d.device_name); setRenameError(''); setRenaming(d) }}>重命名</button>
                {!d.apple_registered ? (
                  <button type="button" className="btn btn--soft btn--xs" disabled={busy} onClick={() => void registerOne(d)}>登记 Apple</button>
                ) : null}
              </div>
            </div>
          ))}
        </div>
      )}

      {renaming ? (
        <Modal title="重命名设备" subtitle="修改设备在 AOTA 后台中的显示名称，便于快速辨认测试机。" onClose={() => { if (!busy) setRenaming(null) }}>
          <form className="form-stack" onSubmit={saveName}>
            <Field label="设备名称">
              <input className="input" value={name} onChange={(e) => setName(e.target.value)} autoFocus required disabled={busy} />
            </Field>
            {renameError ? <p className="form-error" role="alert">{renameError}</p> : null}
            <div className="modal-actions">
              <button type="button" className="btn btn--soft" disabled={busy} onClick={() => setRenaming(null)}>取消</button>
              <button type="submit" className="btn btn--primary cta-sheen" disabled={busy || !name.trim()}>{busy ? '正在保存…' : '保存'}</button>
            </div>
          </form>
        </Modal>
      ) : null}
    </div>
  )
}

function RecordsPanel() {
  const { notify } = useFeedback()
  const [variants, setVariants] = useState<VariantOption[]>([])
  const [f, setF] = useState({ type: '', variantID: '', from: '', to: '' })
  const [events, setEvents] = useState<EventItem[]>([])
  const [total, setTotal] = useState(0)
  const [stats, setStats] = useState<Record<string, number>>({ visit: 0, click: 0, download: 0, upload: 0 })
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  useEffect(() => {
    listVariants().then(setVariants).catch(() => setVariants([]))
    Promise.all(STAT_META.map(([k]) => listEvents({ type: k, limit: 1 })))
      .then((res) => setStats(Object.fromEntries(STAT_META.map(([k], i) => [k, res[i].total || 0]))))
      .catch(() => undefined)
  }, [])

  useEffect(() => {
    setLoading(true); setError('')
    listEvents({ type: f.type || undefined, variantID: f.variantID || undefined, from: f.from || undefined, to: f.to || undefined, limit: 200 })
      .then((d) => { setEvents(d.items || []); setTotal(d.total || 0) })
      .catch((e: unknown) => setError(e instanceof Error ? e.message : '加载失败'))
      .finally(() => setLoading(false))
  }, [f])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, `${v.product_name} · ${[platformLabel(v.platform), v.arch, v.installer_type ? `.${v.installer_type}` : ''].filter(Boolean).join(' ')}`])),
    [variants],
  )

  async function exportEventsCSV() {
    const q = new URLSearchParams()
    if (f.type) q.set('type', f.type)
    if (f.variantID) q.set('variant_id', f.variantID)
    if (f.from) q.set('from', f.from)
    if (f.to) q.set('to', f.to)
    try { await downloadWithToken(`/admin/exports/events.csv?${q}`, 'events.csv'); notify('事件 CSV 已导出', 'success') }
    catch (e) { notify(e instanceof Error ? e.message : '导出失败', 'danger') }
  }

  async function exportReleasesCSV() {
    try { await downloadWithToken('/admin/exports/releases.csv', 'releases.csv'); notify('版本 CSV 已导出', 'success') }
    catch (e) { notify(e instanceof Error ? e.message : '导出失败', 'danger') }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">分发记录</h1>
          <p className="page-desc">追踪安装页访问、下载安装、UDID 登记与后台重签的完整审计流水。</p>
        </div>
        <div className="row-actions">
          <button type="button" className="btn btn--soft btn--sm" onClick={() => void exportReleasesCSV()}>
            <Icon name="download" size={14} />
            <span>导出版本 CSV</span>
          </button>
          <button type="button" className="btn btn--soft btn--sm" onClick={() => void exportEventsCSV()}>
            <Icon name="download" size={14} />
            <span>导出事件 CSV</span>
          </button>
        </div>
      </header>

      <section className="kpi-grid" aria-label="分发统计">
        {STAT_META.map(([k, label, icon], idx) => (
          <SpecularCard className="kpi-card stagger-item" style={{ '--i': idx } as React.CSSProperties} key={k}>
            <div className="kpi-top">
              <span className="kpi-label">{label}</span>
              <Icon name={icon} size={15} className="kpi-icon" />
            </div>
            <div className="kpi-value">{(stats[k] || 0).toLocaleString()}</div>
            <div className="kpi-sub">累计事件数</div>
          </SpecularCard>
        ))}
      </section>

      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <select className="input input--compact" value={f.type} onChange={(e) => setF({ ...f, type: e.target.value })} aria-label="筛选事件类型">
            <option value="">全部事件类型</option>
            {EVENT_TYPES.map((t) => <option key={t} value={t}>{eventTypeLabel(t)}</option>)}
          </select>
          <select className="input input--compact" value={f.variantID} onChange={(e) => setF({ ...f, variantID: e.target.value })} aria-label="筛选平台变体">
            <option value="">全部变体</option>
            {variants.map((v) => <option key={v.id} value={v.id}>{variantNames.get(v.id)}</option>)}
          </select>
          <input className="input input--compact" type="date" value={f.from} onChange={(e) => setF({ ...f, from: e.target.value })} aria-label="开始日期" />
          <input className="input input--compact" type="date" value={f.to} onChange={(e) => setF({ ...f, to: e.target.value })} aria-label="结束日期" />
          {(f.type || f.variantID || f.from || f.to) ? (
            <button type="button" className="btn btn--ghost btn--xs" onClick={() => setF({ type: '', variantID: '', from: '', to: '' })}>清除筛选</button>
          ) : null}
        </div>
        <span className="muted-text tabular">共 {total.toLocaleString()} 条{events.length ? ` · 显示最近 ${events.length} 条` : ''}</span>
      </div>

      {error ? <p className="form-error">{error}</p> : null}

      {loading ? (
        <div className="skeleton-list" />
      ) : events.length === 0 ? (
        <EmptyState icon="activity" title="暂无匹配的分发记录" description="尝试放宽筛选条件或日期范围。" />
      ) : (
        <div className="surface-list">
          {events.map((ev, i) => (
            <div className="event-row" key={`${ev.ts}-${ev.release_id}-${i}`}>
              <span className="event-time tabular">{formatDateTime(ev.ts)}</span>
              <span className={joinClasses('event-badge', `event-badge--${ev.type}`)}>{eventTypeLabel(ev.type)}</span>
              <span className="event-target">{variantNames.get(ev.variant_id) || ev.variant_id || ev.release_id || '—'}</span>
              <span className="event-ip tabular">{ev.ip || '—'}</span>
              {ev.type === 'resign_failed' ? (
                <span className="event-ua text-danger" title={ev.extra}>{ev.extra || '重签失败'}</span>
              ) : (
                <span className="event-ua" title={ev.ua}>{ev.ua || '—'}</span>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

function SettingsPanel() {
  const { notify } = useFeedback()
  const [f, setF] = useState(EMPTY_SETTINGS)
  const [flags, setFlags] = useState({ s3Configured: false, s3AccessKeySet: false, applePrivateKeySet: false })
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const [saveMessage, setSaveMessage] = useState('')
  const [appleStatus, setAppleStatus] = useState<AppleStatus | null>(null)
  const [testingApple, setTestingApple] = useState(false)
  const [backup, setBackup] = useState<BackupStatus>({})
  const [backingUp, setBackingUp] = useState(false)

  const set = <K extends keyof typeof EMPTY_SETTINGS>(k: K, v: (typeof EMPTY_SETTINGS)[K]) => setF((c) => ({ ...c, [k]: v }))
  const pickBackup = (s: SystemSettings) => setBackup({ last_backup_at: s.last_backup_at, last_backup_key: s.last_backup_key, last_backup_error: s.last_backup_error })

  useEffect(() => {
    getSettings()
      .then((s) => {
        setF({
          ...EMPTY_SETTINGS,
          organization: s.organization || '',
          primaryDomain: s.primary_domain || '',
          downloadDomain: s.secondary_domains?.[0] || '',
          uploadDomain: s.upload_domain || '',
          storageType: s.storage_type === 's3' ? 's3' : 'local',
          s3Endpoint: s.s3_endpoint || '',
          s3Bucket: s.s3_bucket || '',
          s3PublicURL: s.s3_public_url || '',
          appleKeyID: s.apple_key_id || '',
          appleIssuerID: s.apple_issuer_id || '',
          appleTeamID: s.apple_team_id || '',
          backupEnabled: s.backup_enabled,
          backupHours: String(s.backup_interval_hours),
          backupKeep: String(s.backup_keep),
        })
        setFlags({ s3Configured: s.s3_configured, s3AccessKeySet: s.s3_access_key_set, applePrivateKeySet: s.apple_private_key_set })
        pickBackup(s)
      })
      .catch((e: unknown) => setError(e instanceof Error ? e.message : '加载设置失败'))
      .finally(() => setLoading(false))
  }, [])

  async function save(e: FormEvent) {
    e.preventDefault()
    if (!f.organization.trim() || !f.primaryDomain.trim()) { setError('组织名称与主域名不能为空'); return }
    const hours = Number(f.backupHours), keep = Number(f.backupKeep)
    if (!Number.isInteger(hours) || hours < 1 || hours > 168) { setError('备份间隔须为 1 至 168 小时'); return }
    if (!Number.isInteger(keep) || keep < 1 || keep > 365) { setError('保留份数须为 1 至 365'); return }
    setSaving(true); setError(''); setSaveMessage('')
    const payload: Record<string, unknown> = {
      organization: f.organization.trim(),
      primary_domain: f.primaryDomain.trim(),
      secondary_domains: f.downloadDomain.trim() ? [f.downloadDomain.trim()] : [],
      storage_type: f.storageType,
      upload_domain: f.uploadDomain.trim(),
      s3_endpoint: f.s3Endpoint.trim(),
      s3_bucket: f.s3Bucket.trim(),
      s3_public_url: f.s3PublicURL.trim(),
      backup_enabled: f.backupEnabled,
      backup_interval_hours: hours,
      backup_keep: keep,
    }
    for (const [k, w] of [
      ['s3AccessKey', 's3_access_key'], ['s3SecretKey', 's3_secret_key'],
      ['appleKeyID', 'apple_key_id'], ['appleIssuerID', 'apple_issuer_id'],
      ['appleTeamID', 'apple_team_id'], ['applePrivateKey', 'apple_private_key'],
    ] as const) {
      const v = String(f[k]).trim()
      if (v) payload[w] = v
    }
    try {
      const u = await updateSettings(payload)
      setFlags({ s3Configured: u.s3_configured, s3AccessKeySet: u.s3_access_key_set, applePrivateKeySet: u.apple_private_key_set })
      setF((c) => ({ ...c, s3AccessKey: '', s3SecretKey: '', applePrivateKey: '' }))
      setSaveMessage('所有更改已保存')
      notify('系统设置已保存', 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  async function testApple() {
    setTestingApple(true); setAppleStatus(null)
    try {
      const s = await getAppleStatus()
      setAppleStatus({ ...s, message: s.connected ? 'Apple Developer API 已连通' : translateApiMessage(s.message) })
    } catch (e) {
      setAppleStatus({ configured: false, connected: false, message: e instanceof Error ? e.message : '连接测试失败' })
    } finally {
      setTestingApple(false)
    }
  }

  async function backupNow() {
    setBackingUp(true)
    try { const r = await runBackup(); notify(`备份已上传：${r.key}`, 'success') }
    catch (e) { notify(e instanceof Error ? e.message : '备份失败', 'danger') }
    finally { setBackingUp(false); getSettings().then(pickBackup).catch(() => undefined) }
  }

  if (loading) {
    return (
      <div className="page-stack">
        <div className="bento-2"><div className="skeleton-card" /><div className="skeleton-card" /></div>
      </div>
    )
  }

  return (
    <form className="page-stack" onSubmit={save}>
      <header className="page-header">
        <div>
          <h1 className="page-title">系统设置</h1>
          <p className="page-desc">配置站点域名、对象存储引擎、Apple Developer API 凭据及数据库自动备份。</p>
        </div>
        <div className="row-actions">
          {saveMessage ? <StatusPill tone="ready" label={saveMessage} /> : null}
          <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>
            {saving ? '正在保存…' : '保存全部设置'}
          </button>
        </div>
      </header>

      {error ? <div className="callout callout--danger" role="alert"><Icon name="alert" size={15} /><span>{error}</span></div> : null}

      <div className="bento-2">
        <section className="panel-card">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">组织与域名</h2>
              <p className="panel-desc">安装页、描述文件回调和直连上传的站点域名配置。</p>
            </div>
          </div>
          <div className="form-stack">
            {([
              ['组织名称', 'organization', '例如 AOTA Studio'],
              ['主域名', 'primaryDomain', 'https://ota.example.com'],
              ['分发下载域名（可选）', 'downloadDomain', '留空则使用主域名'],
              ['上传直连域名（可选）', 'uploadDomain', 'https://up.example.com'],
            ] as const).map(([l, k, ph]) => (
              <Field key={k} label={l}>
                <input className="input" value={f[k]} onChange={(e) => set(k, e.target.value)} placeholder={ph} />
              </Field>
            ))}
          </div>
        </section>

        <section className="panel-card">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">存储引擎</h2>
              <p className="panel-desc">选择本地磁盘或 S3 / Cloudflare R2 对象存储托管安装包。</p>
            </div>
            <StatusPill tone={f.storageType === 's3' ? (flags.s3Configured ? 'ready' : 'warn') : 'muted'} label={f.storageType === 's3' ? 'S3 / R2' : '本地磁盘'} />
          </div>
          <div className="form-stack">
            <SegmentedControl<'local' | 's3'>
              ariaLabel="存储类型"
              value={f.storageType}
              onChange={(st) => set('storageType', st)}
              options={[
                { value: 'local', label: '本地磁盘', icon: <Icon name="hard-drive" size={14} /> },
                { value: 's3', label: 'S3 / R2', icon: <Icon name="cloud" size={14} /> },
              ]}
            />
            <Field label="Endpoint"><input className="input input--mono" value={f.s3Endpoint} onChange={(e) => set('s3Endpoint', e.target.value)} placeholder="https://r2.cloudflarestorage.com" /></Field>
            <Field label="Bucket"><input className="input input--mono" value={f.s3Bucket} onChange={(e) => set('s3Bucket', e.target.value)} placeholder="aota-releases" /></Field>
            <div className="field-row">
              <Field label="Access Key ID">
                <input className="input input--mono" value={f.s3AccessKey} onChange={(e) => set('s3AccessKey', e.target.value)} placeholder={flags.s3AccessKeySet ? '已配置，留空保持不变' : 'Access Key ID'} />
              </Field>
              <Field label="Secret Access Key">
                <input className="input" type="password" value={f.s3SecretKey} onChange={(e) => set('s3SecretKey', e.target.value)} placeholder={flags.s3Configured ? '已配置，留空保持不变' : 'Secret Access Key'} autoComplete="new-password" />
              </Field>
            </div>
            <Field label="Public URL（可选）"><input className="input" value={f.s3PublicURL} onChange={(e) => set('s3PublicURL', e.target.value)} placeholder="https://cdn.example.com" /></Field>
            <p className="hint-line">{f.storageType === 's3' ? '新上传的安装包将直存至 S3 / R2 对象存储。' : '当前使用本地磁盘存储，填写的 S3 凭据仍可供定时备份复用。'}</p>
          </div>
        </section>

        <section className="panel-card panel-card--wide">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">Apple Developer API</h2>
              <p className="panel-desc">用于自动登记 iOS 测试设备 UDID、签发 Ad-Hoc 描述文件及提交 macOS 公证。</p>
            </div>
            <StatusPill
              tone={appleStatus ? (appleStatus.connected ? 'ready' : 'danger') : flags.applePrivateKeySet ? 'signal' : 'muted'}
              label={appleStatus ? appleStatus.message : flags.applePrivateKeySet ? '已配置凭据' : '未配置'}
              beacon={Boolean(appleStatus?.connected)}
            />
          </div>
          <div className="form-stack">
            <div className="field-row-3">
              {([
                ['Key ID', 'appleKeyID', 'ABC123DEF4'],
                ['Issuer ID', 'appleIssuerID', '00000000-0000-0000-0000-000000000000'],
                ['Team ID', 'appleTeamID', '9X4V7K8M2P'],
              ] as const).map(([l, k, ph]) => (
                <Field key={k} label={l}><input className="input input--mono" value={f[k]} onChange={(e) => set(k, e.target.value)} placeholder={ph} /></Field>
              ))}
            </div>
            <Field label="Private Key (.p8)">
              <textarea
                className="input textarea input--mono"
                value={f.applePrivateKey}
                onChange={(e) => set('applePrivateKey', e.target.value)}
                rows={4}
                placeholder={flags.applePrivateKeySet ? '已配置，留空保持不变' : '-----BEGIN PRIVATE KEY-----'}
              />
            </Field>
            <div className="row-actions">
              <button type="button" className="btn btn--soft btn--sm" onClick={() => void testApple()} disabled={testingApple}>
                <Icon name="apple" size={14} />
                <span>{testingApple ? '正在测试连通性…' : '测试 Apple API 连接'}</span>
              </button>
            </div>
          </div>
        </section>

        <section className="panel-card panel-card--wide">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">数据库定时备份</h2>
              <p className="panel-desc">自动备份数据库（产品、版本记录、设备、设置与加密签名材料）到上方 S3 / R2 存储桶。</p>
            </div>
            <button type="button" className="btn btn--soft btn--sm" onClick={() => void backupNow()} disabled={backingUp || !flags.s3Configured}>
              <Icon name="cloud" size={14} />
              <span>{backingUp ? '正在备份…' : '立即备份'}</span>
            </button>
          </div>
          <div className="form-stack">
            <Switch
              checked={f.backupEnabled}
              onChange={(v) => set('backupEnabled', v)}
              label="启用定时备份到 S3 / R2"
              description="不含本地存储的安装包文件；恢复签名材料需要相同的 AOTA_SECRET_KEY，请确保备份桶为私有。"
            />
            <div className="field-row">
              <Field label="备份间隔（小时）"><input className="input" type="number" min={1} max={168} value={f.backupHours} onChange={(e) => set('backupHours', e.target.value)} /></Field>
              <Field label="保留备份份数"><input className="input" type="number" min={1} max={365} value={f.backupKeep} onChange={(e) => set('backupKeep', e.target.value)} /></Field>
            </div>
            <p className={joinClasses('hint-line tabular', backup.last_backup_error && 'text-danger')}>
              {backup.last_backup_error
                ? `上次备份失败：${backup.last_backup_error}`
                : backup.last_backup_at
                  ? `上次备份成功：${formatDateTime(backup.last_backup_at)} · ${backup.last_backup_key}`
                  : '尚未执行过备份'}
            </p>
          </div>
        </section>
      </div>

      <div className="settings-footer-bar">
        <span className="muted-text">{saveMessage || '修改完成后点击保存立即生效'}</span>
        <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>
          {saving ? '正在保存…' : '保存全部设置'}
        </button>
      </div>
    </form>
  )
}
