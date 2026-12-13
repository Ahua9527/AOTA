import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, Modal, useFeedback } from '../components/Feedback'
import { Icon } from '../components/Icon'
import { CopyButton, EmptyState, SegmentedControl, SelectField, SpecularCard, StatusPill, Switch } from '../components/Primitives'
import {
  downloadWithToken, getAppleStatus, getSettings, listEvents, listIOSDevices, listIOSVariants, listVariants,
  registerDevicesBatch, registerDeviceToApple, renameIOSDevice, runBackup, translateApiMessage, updateSettings, type AppleStatus,
} from '../lib/api'
import { eventTypeLabel, formatDateTime, formatShortDate, joinClasses, platformLabel } from '../lib/format'
import { SigningPanel } from './Signing'
import type { EventItem, IOSDevice, IOSVariantOption, SystemSettings, VariantOption } from '../types'

export type DeviceSettingsView = 'devices' | 'records' | 'settings' | 'signing'

const EVENT_TYPES = ['visit', 'click', 'download', 'install', 'bind', 'upload', 'resign', 'resign_failed']
const STAT_META = [
  ['visit', 'records.statVisit', 'eye'],
  ['click', 'records.statClick', 'external'],
  ['download', 'records.statDownload', 'download'],
  ['upload', 'records.statUpload', 'upload'],
] as const

const EMPTY_SETTINGS = {
  organization: '', primaryDomain: '', downloadDomain: '', uploadDomain: '', storageType: 'local' as 'local' | 's3',
  s3Endpoint: '', s3Bucket: '', s3AccessKey: '', s3SecretKey: '', s3PublicURL: '',
  appleKeyID: '', appleIssuerID: '', appleTeamID: '', applePrivateKey: '',
  backupEnabled: false, backupHours: '24', backupKeep: '7',
}
type BackupStatus = Pick<SystemSettings, 'last_backup_at' | 'last_backup_key' | 'last_backup_error'>

export function DeviceSettingsPage({ view, onDevicesChanged }: { view: DeviceSettingsView; onDevicesChanged?: () => void }) {
  const { t } = useTranslation()
  if (view === 'devices') return <DevicesPanel onChanged={onDevicesChanged} />
  if (view === 'records') return <RecordsPanel />
  if (view === 'signing') {
    return (
      <div className="page-stack">
        <header className="page-header">
          <div>
            <h1 className="page-title">{t('signing.pageTitle')}</h1>
            <p className="page-desc">{t('signing.pageDesc')}</p>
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
  const { t } = useTranslation()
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
      setError(e instanceof Error ? e.message : t('common.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [query, variantFilter, t])

  useEffect(() => {
    const timer = window.setTimeout(() => void load(), query ? 240 : 0)
    return () => window.clearTimeout(timer)
  }, [load, query])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, v.display_name && v.display_name !== v.product_name ? `${v.product_name} · ${v.display_name}` : v.product_name])),
    [variants],
  )

  const variantOptions = useMemo(
    () => [
      { value: '', label: t('devices.allIOSVariants') },
      ...variants.map((v) => ({ value: v.id, label: variantNames.get(v.id) || v.product_name })),
    ],
    [variants, variantNames, t],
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
  const resigningNote = (n?: number) => (n ? t('devices.resigningNote', { count: n }) : '')

  async function registerOne(d: IOSDevice) {
    setBusy(true)
    try {
      const r = await registerDeviceToApple(d.id)
      setDevices((cur) => cur.map((x) => (x.id === d.id ? { ...x, apple_registered: true } : x)))
      setSelected((cur) => { const n = new Set(cur); n.delete(d.id); return n })
      onChanged?.()
      const base = t('devices.registeredOne', { name: d.device_name || d.udid })
      notify(r.resigning ? `${base}. ${resigningNote(r.resigning)}` : base, 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : t('devices.registerFailed'), 'danger')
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
      setNotice(t('devices.batchSummary', {
        ok: r.success_count,
        fail: r.fail_count,
        retry: failed.length ? t('devices.batchRetryHint') : '',
        resign: resigningNote(r.resigning),
      }))
      notify(failed.length ? t('devices.batchPartialFail', { count: r.fail_count }) : t('devices.batchDone'), failed.length ? 'danger' : 'success')
      await load()
      onChanged?.()
    } catch (e) {
      notify(e instanceof Error ? e.message : t('devices.batchFailed'), 'danger')
    } finally {
      setBusy(false)
    }
  }

  async function saveName(e: FormEvent) {
    e.preventDefault(); if (!renaming || busy) return
    const next = name.trim()
    if (!next || [...next].length > 128) { setRenameError(t('devices.errDeviceNameLen')); return }
    setBusy(true); setRenameError('')
    try {
      const u = await renameIOSDevice(renaming.id, next)
      setDevices((cur) => cur.map((x) => (x.id === renaming.id ? { ...x, ...u } : x)))
      setRenaming(null)
      notify(t('devices.deviceRenamed'), 'success')
      if (query.trim()) await load()
    } catch (err) {
      setRenameError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('devices.title')}</h1>
          <p className="page-desc">{t('devices.desc')}</p>
        </div>
        <div className="row-actions">
          <button
            type="button"
            className="btn btn--soft btn--sm"
            onClick={async () => {
              try {
                await downloadWithToken(`/admin/exports/ios_devices.csv${variantFilter ? `?variant_id=${encodeURIComponent(variantFilter)}` : ''}`, 'ios_devices.csv')
                notify(t('devices.csvExported'), 'success')
              } catch (e) {
                notify(e instanceof Error ? e.message : t('common.exportFailed'), 'danger')
              }
            }}
          >
            <Icon name="download" size={14} />
            <span>{t('devices.exportCsv')}</span>
          </button>
          <button type="button" className="btn btn--primary btn--sm cta-sheen" disabled={!selected.size || busy} onClick={() => void registerSelected()}>
            <Icon name="apple" size={14} />
            <span>{selected.size ? t('devices.batchRegisterCount', { count: selected.size }) : t('devices.batchRegister')}</span>
          </button>
        </div>
      </header>

      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <div className="search-wrap">
            <Icon name="search" size={15} className="search-icon" />
            <input className="input input--search" type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder={t('devices.searchPlaceholder')} aria-label={t('devices.searchAria')} />
          </div>
          <SelectField
            compact
            value={variantFilter}
            onChange={setVariantFilter}
            options={variantOptions}
            ariaLabel={t('devices.variantFilterAria')}
          />
        </div>
        <SegmentedControl<DeviceFilter>
          ariaLabel={t('devices.statusFilterAria')}
          value={statusFilter}
          onChange={setStatusFilter}
          options={[
            { value: 'all', label: t('common.all'), count: devices.length },
            { value: 'pending', label: t('devices.statusPending'), count: pendingCount },
            { value: 'registered', label: t('devices.statusRegistered'), count: registeredCount },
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
          <span>{t('devices.selectAllPending', { pending: selectable.length, total })}</span>
        </label>
      </div>

      {loading ? (
        <div className="skeleton-list" />
      ) : visible.length === 0 ? (
        <EmptyState icon="smartphone" title={t('devices.emptyTitle')} description={t('devices.emptyDesc')} />
      ) : (
        <div className="surface-list">
          {visible.map((d, idx) => (
            <div className="data-row stagger-item" style={{ '--i': Math.min(idx, 7) } as React.CSSProperties} key={d.id}>
              <div className="device-left">
                <input type="checkbox" checked={selected.has(d.id)} disabled={d.apple_registered} onChange={() => toggle(d.id)} aria-label={d.device_name || d.udid} />
                <div className="data-row-main">
                  <div className="data-row-title-line">
                    <span className="data-row-title">{d.device_name || d.model_name || t('common.unnamedDevice')}</span>
                    {d.os_version || d.model ? <span className="mini-tag">{d.os_version || d.model}</span> : null}
                  </div>
                  <div className="udid-line">
                    <code className="udid-code">{d.udid}</code>
                    <CopyButton value={d.udid} label={t('devices.copyUdid')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
                  </div>
                </div>
              </div>

              <div className="device-right">
                <StatusPill tone={d.apple_registered ? 'ready' : 'warn'} label={d.apple_registered ? t('devices.registeredApple') : t('devices.statusPending')} beacon={!d.apple_registered} />
                <span className="device-date tabular">{formatShortDate(d.apple_registered_at || d.created_at)}</span>
                <button type="button" className="btn btn--ghost btn--xs" disabled={busy} onClick={() => { setName(d.device_name); setRenameError(''); setRenaming(d) }}>{t('devices.renameBtn')}</button>
                {!d.apple_registered ? (
                  <button type="button" className="btn btn--soft btn--xs" disabled={busy} onClick={() => void registerOne(d)}>{t('devices.registerAppleBtn')}</button>
                ) : null}
              </div>
            </div>
          ))}
        </div>
      )}

      {renaming ? (
        <Modal title={t('devices.renameModalTitle')} subtitle={t('devices.renameModalSub')} onClose={() => { if (!busy) setRenaming(null) }}>
          <form className="form-stack" onSubmit={saveName}>
            <Field label={t('devices.deviceNameLabel')}>
              <input className="input" value={name} onChange={(e) => setName(e.target.value)} autoFocus required disabled={busy} />
            </Field>
            {renameError ? <p className="form-error" role="alert">{renameError}</p> : null}
            <div className="modal-actions">
              <button type="button" className="btn btn--soft" disabled={busy} onClick={() => setRenaming(null)}>{t('common.cancel')}</button>
              <button type="submit" className="btn btn--primary cta-sheen" disabled={busy || !name.trim()}>{busy ? t('common.saving') : t('common.save')}</button>
            </div>
          </form>
        </Modal>
      ) : null}
    </div>
  )
}

function RecordsPanel() {
  const { t } = useTranslation()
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
      .catch((e: unknown) => setError(e instanceof Error ? e.message : t('common.loadFailed')))
      .finally(() => setLoading(false))
  }, [f, t])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, `${v.product_name} · ${[platformLabel(v.platform), v.arch, v.installer_type ? `.${v.installer_type}` : ''].filter(Boolean).join(' ')}`])),
    [variants],
  )

  const eventTypeOptions = useMemo(
    () => [
      { value: '', label: t('records.allEventTypes') },
      ...EVENT_TYPES.map((et) => ({ value: et, label: eventTypeLabel(et) })),
    ],
    [t],
  )

  const variantOptions = useMemo(
    () => [
      { value: '', label: t('records.allVariants') },
      ...variants.map((v) => ({ value: v.id, label: variantNames.get(v.id) || v.product_name })),
    ],
    [variants, variantNames, t],
  )

  async function exportEventsCSV() {
    const q = new URLSearchParams()
    if (f.type) q.set('type', f.type)
    if (f.variantID) q.set('variant_id', f.variantID)
    if (f.from) q.set('from', f.from)
    if (f.to) q.set('to', f.to)
    try { await downloadWithToken(`/admin/exports/events.csv?${q}`, 'events.csv'); notify(t('records.eventsCsvExported'), 'success') }
    catch (e) { notify(e instanceof Error ? e.message : t('common.exportFailed'), 'danger') }
  }

  async function exportReleasesCSV() {
    try { await downloadWithToken('/admin/exports/releases.csv', 'releases.csv'); notify(t('records.releasesCsvExported'), 'success') }
    catch (e) { notify(e instanceof Error ? e.message : t('common.exportFailed'), 'danger') }
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('records.title')}</h1>
          <p className="page-desc">{t('records.desc')}</p>
        </div>
        <div className="row-actions">
          <button type="button" className="btn btn--soft btn--sm" onClick={() => void exportReleasesCSV()}>
            <Icon name="download" size={14} />
            <span>{t('records.exportReleasesCsv')}</span>
          </button>
          <button type="button" className="btn btn--soft btn--sm" onClick={() => void exportEventsCSV()}>
            <Icon name="download" size={14} />
            <span>{t('records.exportEventsCsv')}</span>
          </button>
        </div>
      </header>

      <section className="kpi-grid" aria-label={t('records.statsAria')}>
        {STAT_META.map(([k, labelKey, icon], idx) => (
          <SpecularCard className="kpi-card stagger-item" style={{ '--i': idx } as React.CSSProperties} key={k}>
            <div className="kpi-top">
              <span className="kpi-label">{t(labelKey)}</span>
              <Icon name={icon} size={15} className="kpi-icon" />
            </div>
            <div className="kpi-value">{(stats[k] || 0).toLocaleString()}</div>
            <div className="kpi-sub">{t('records.statSub')}</div>
          </SpecularCard>
        ))}
      </section>

      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <SelectField
            compact
            value={f.type}
            onChange={(type) => setF({ ...f, type })}
            options={eventTypeOptions}
            ariaLabel={t('records.filterTypeAria')}
          />
          <SelectField
            compact
            value={f.variantID}
            onChange={(variantID) => setF({ ...f, variantID })}
            options={variantOptions}
            ariaLabel={t('records.filterVariantAria')}
          />
          <input className="input input--compact" type="date" value={f.from} onChange={(e) => setF({ ...f, from: e.target.value })} aria-label={t('records.dateFromAria')} />
          <input className="input input--compact" type="date" value={f.to} onChange={(e) => setF({ ...f, to: e.target.value })} aria-label={t('records.dateToAria')} />
          {(f.type || f.variantID || f.from || f.to) ? (
            <button type="button" className="btn btn--ghost btn--xs" onClick={() => setF({ type: '', variantID: '', from: '', to: '' })}>{t('common.clearFilters')}</button>
          ) : null}
        </div>
        <span className="muted-text tabular">
          {t('records.totalCount', { total: total.toLocaleString() })}
          {events.length ? t('records.recentSuffix', { count: events.length }) : ''}
        </span>
      </div>

      {error ? <p className="form-error">{error}</p> : null}

      {loading ? (
        <div className="skeleton-list" />
      ) : events.length === 0 ? (
        <EmptyState icon="activity" title={t('records.emptyTitle')} description={t('records.emptyDesc')} />
      ) : (
        <div className="surface-list">
          {events.map((ev, i) => (
            <div className="event-row" key={`${ev.ts}-${ev.release_id}-${i}`}>
              <span className="event-time tabular">{formatDateTime(ev.ts)}</span>
              <span className={joinClasses('event-badge', `event-badge--${ev.type}`)}>{eventTypeLabel(ev.type)}</span>
              <span className="event-target">{variantNames.get(ev.variant_id) || ev.variant_id || ev.release_id || '—'}</span>
              <span className="event-ip tabular">{ev.ip || '—'}</span>
              {ev.type === 'resign_failed' ? (
                <span className="event-ua text-danger" title={ev.extra}>{ev.extra || t('events.resign_failed')}</span>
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
  const { t } = useTranslation()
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
      .catch((e: unknown) => setError(e instanceof Error ? e.message : t('settings.loadFailed')))
      .finally(() => setLoading(false))
  }, [t])

  async function save(e: FormEvent) {
    e.preventDefault()
    if (!f.organization.trim() || !f.primaryDomain.trim()) { setError(t('settings.errOrgDomain')); return }
    const hours = Number(f.backupHours), keep = Number(f.backupKeep)
    if (!Number.isInteger(hours) || hours < 1 || hours > 168) { setError(t('settings.errBackupHours')); return }
    if (!Number.isInteger(keep) || keep < 1 || keep > 365) { setError(t('settings.errBackupKeep')); return }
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
      setSaveMessage(t('settings.savedBadge'))
      notify(t('settings.savedToast'), 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  async function testApple() {
    setTestingApple(true); setAppleStatus(null)
    try {
      const s = await getAppleStatus()
      setAppleStatus({ ...s, message: s.connected ? t('settings.appleConnected') : translateApiMessage(s.message) })
    } catch (e) {
      setAppleStatus({ configured: false, connected: false, message: e instanceof Error ? e.message : t('settings.appleTestFailed') })
    } finally {
      setTestingApple(false)
    }
  }

  async function backupNow() {
    setBackingUp(true)
    try { const r = await runBackup(); notify(t('settings.backupUploaded', { key: r.key }), 'success') }
    catch (e) { notify(e instanceof Error ? e.message : t('settings.backupFailed'), 'danger') }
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
          <h1 className="page-title">{t('settings.title')}</h1>
          <p className="page-desc">{t('settings.desc')}</p>
        </div>
        <div className="row-actions">
          {saveMessage ? <StatusPill tone="ready" label={saveMessage} /> : null}
          <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>
            {saving ? t('common.saving') : t('settings.saveAll')}
          </button>
        </div>
      </header>

      {error ? <div className="callout callout--danger" role="alert"><Icon name="alert" size={15} /><span>{error}</span></div> : null}

      <div className="bento-2">
        <section className="panel-card">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">{t('settings.orgCardTitle')}</h2>
              <p className="panel-desc">{t('settings.orgCardDesc')}</p>
            </div>
          </div>
          <div className="form-stack">
            {([
              [t('settings.orgNameLabel'), 'organization', t('settings.orgNamePh')],
              [t('settings.primaryDomainLabel'), 'primaryDomain', 'https://ota.example.com'],
              [t('settings.downloadDomainLabel'), 'downloadDomain', t('settings.downloadDomainPh')],
              [t('settings.uploadDomainLabel'), 'uploadDomain', t('settings.uploadDomainPh')],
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
              <h2 className="panel-title">{t('settings.storageCardTitle')}</h2>
              <p className="panel-desc">{t('settings.storageCardDesc')}</p>
            </div>
            <StatusPill tone={f.storageType === 's3' ? (flags.s3Configured ? 'ready' : 'warn') : 'muted'} label={f.storageType === 's3' ? t('settings.s3R2') : t('settings.localDisk')} />
          </div>
          <div className="form-stack">
            <SegmentedControl<'local' | 's3'>
              ariaLabel={t('settings.storageTypeAria')}
              value={f.storageType}
              onChange={(st) => set('storageType', st)}
              options={[
                { value: 'local', label: t('settings.localDisk'), icon: <Icon name="hard-drive" size={14} /> },
                { value: 's3', label: t('settings.s3R2'), icon: <Icon name="cloud" size={14} /> },
              ]}
            />
            <Field label={t('settings.s3EndpointLabel')}><input className="input input--mono" value={f.s3Endpoint} onChange={(e) => set('s3Endpoint', e.target.value)} placeholder="https://r2.cloudflarestorage.com" /></Field>
            <Field label={t('settings.s3BucketLabel')}><input className="input input--mono" value={f.s3Bucket} onChange={(e) => set('s3Bucket', e.target.value)} placeholder="aota-releases" /></Field>
            <div className="field-row">
              <Field label={t('settings.s3AccessKeyLabel')}>
                <input className="input input--mono" value={f.s3AccessKey} onChange={(e) => set('s3AccessKey', e.target.value)} placeholder={flags.s3AccessKeySet ? t('signing.configuredKeep') : 'Access Key ID'} />
              </Field>
              <Field label={t('settings.s3SecretKeyLabel')}>
                <input className="input" type="password" value={f.s3SecretKey} onChange={(e) => set('s3SecretKey', e.target.value)} placeholder={flags.s3Configured ? t('signing.configuredKeep') : 'Secret Access Key'} autoComplete="new-password" />
              </Field>
            </div>
            <Field label={t('settings.s3PublicUrlLabel')}><input className="input" value={f.s3PublicURL} onChange={(e) => set('s3PublicURL', e.target.value)} placeholder="https://cdn.example.com" /></Field>
            <p className="hint-line">{f.storageType === 's3' ? t('settings.s3ActiveHint') : t('settings.localActiveHint')}</p>
          </div>
        </section>

        <section className="panel-card panel-card--wide">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">{t('settings.appleCardTitle')}</h2>
              <p className="panel-desc">{t('settings.appleCardDesc')}</p>
            </div>
            <StatusPill
              tone={appleStatus ? (appleStatus.connected ? 'ready' : 'danger') : flags.applePrivateKeySet ? 'signal' : 'muted'}
              label={appleStatus ? appleStatus.message : flags.applePrivateKeySet ? t('settings.appleConfigured') : t('settings.appleUnconfigured')}
              beacon={Boolean(appleStatus?.connected)}
            />
          </div>
          <div className="form-stack">
            <div className="field-row-3">
              {([
                [t('settings.appleKeyIdLabel'), 'appleKeyID', 'ABC123DEF4'],
                [t('settings.appleIssuerIdLabel'), 'appleIssuerID', '00000000-0000-0000-0000-000000000000'],
                [t('settings.appleTeamIdLabel'), 'appleTeamID', '9X4V7K8M2P'],
              ] as const).map(([l, k, ph]) => (
                <Field key={k} label={l}><input className="input input--mono" value={f[k]} onChange={(e) => set(k, e.target.value)} placeholder={ph} /></Field>
              ))}
            </div>
            <Field label={t('settings.applePrivateKeyLabel')}>
              <textarea
                className="input textarea input--mono"
                value={f.applePrivateKey}
                onChange={(e) => set('applePrivateKey', e.target.value)}
                rows={4}
                placeholder={flags.applePrivateKeySet ? t('signing.configuredKeep') : '-----BEGIN PRIVATE KEY-----'}
              />
            </Field>
            <div className="row-actions">
              <button type="button" className="btn btn--soft btn--sm" onClick={() => void testApple()} disabled={testingApple}>
                <Icon name="apple" size={14} />
                <span>{testingApple ? t('settings.testingApple') : t('settings.testAppleBtn')}</span>
              </button>
            </div>
          </div>
        </section>

        <section className="panel-card panel-card--wide">
          <div className="panel-head">
            <div>
              <h2 className="panel-title">{t('settings.backupCardTitle')}</h2>
              <p className="panel-desc">{t('settings.backupCardDesc')}</p>
            </div>
            <button type="button" className="btn btn--soft btn--sm" onClick={() => void backupNow()} disabled={backingUp || !flags.s3Configured}>
              <Icon name="cloud" size={14} />
              <span>{backingUp ? t('settings.backingUp') : t('settings.backupNow')}</span>
            </button>
          </div>
          <div className="form-stack">
            <Switch
              checked={f.backupEnabled}
              onChange={(v) => set('backupEnabled', v)}
              label={t('settings.backupSwitchLabel')}
              description={t('settings.backupSwitchDesc')}
            />
            <div className="field-row">
              <Field label={t('settings.backupHoursLabel')}><input className="input" type="number" min={1} max={168} value={f.backupHours} onChange={(e) => set('backupHours', e.target.value)} /></Field>
              <Field label={t('settings.backupKeepLabel')}><input className="input" type="number" min={1} max={365} value={f.backupKeep} onChange={(e) => set('backupKeep', e.target.value)} /></Field>
            </div>
            <p className={joinClasses('hint-line tabular', backup.last_backup_error && 'text-danger')}>
              {backup.last_backup_error
                ? t('settings.lastBackupError', { error: backup.last_backup_error })
                : backup.last_backup_at
                  ? t('settings.lastBackupOk', { time: formatDateTime(backup.last_backup_at), key: backup.last_backup_key })
                  : t('settings.noBackupYet')}
            </p>
          </div>
        </section>
      </div>

      <div className="settings-footer-bar">
        <span className="muted-text">{saveMessage || t('settings.footerHint')}</span>
        <button type="submit" className="btn btn--primary cta-sheen" disabled={saving}>
          {saving ? t('common.saving') : t('settings.saveAll')}
        </button>
      </div>
    </form>
  )
}
