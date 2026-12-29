import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { Field, useFeedback } from '../components/Feedback'
import { Modal } from '../components/Modal'
import { Icon } from '../components/Icon'
import { PaginationBar } from '../components/PaginationBar'
import { CopyButton, EmptyState, SpecularCard, StatusPill } from '../components/Primitives'
import { SegmentedControl } from '../components/SegmentedControl'
import { SelectField } from '../components/SelectField'
import { Switch } from '../components/Switch'
import {
  deleteAdminWebhook, downloadWithToken, getAdminWebhook, getAppleStatus, getSettings, listEvents, listIOSDevices,
  listIOSVariants, listVariants, registerDeviceToApple, renameIOSDevice, runBackup, addIOSDevice,
  saveAdminWebhook, testAdminWebhook, translateApiMessage, updateSettings, type AppleStatus,
} from '../lib/api'
import { eventTypeLabel, formatDateTime, formatShortDate, joinClasses, platformLabel } from '../lib/format'
import type { TraceTarget } from './TelemetryTraceModal'
import type { EventItem, IOSDevice, IOSVariantOption, ProductWebhook, SystemSettings, VariantOption, WebhookKind } from '../types'

const SigningPanel = lazy(() => import('./Signing').then((m) => ({ default: m.SigningPanel })))
const TelemetryPanel = lazy(() => import('./TelemetryPanel').then((m) => ({ default: m.TelemetryPanel })))
const TelemetryTraceModal = lazy(() => import('./TelemetryTraceModal').then((m) => ({ default: m.TelemetryTraceModal })))

const DEVICES_PAGE_SIZE = 50
const REGISTERED_SCAN_BATCH = 200
const REGISTERED_MAX_SCAN_REQUESTS = 5
const EVENTS_PAGE_SIZE = 50

export type DeviceSettingsView = 'devices' | 'records' | 'settings' | 'signing'

const EVENT_TYPES = [
  'visit', 'page.blocked', 'bind', 'udid.profile_served', 'udid.callback_ok', 'udid.callback_failed',
  'udid.claim_ok', 'udid.claim_failed', 'device.pending', 'apple.register_ok', 'apple.register_failed',
  'resign', 'resign_failed', 'install', 'install.retry', 'install.switch_public', 'manifest.fetch',
  'download', 'download.failed', 'install.issue_feedback', 'lan.probe', 'click', 'upload', 'upload.s3_synced',
]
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
        <Suspense fallback={<div className="bento-2"><div className="skeleton-card" /></div>}>
          <SigningPanel />
        </Suspense>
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
  const [allTotal, setAllTotal] = useState(0)
  const [pendingTotal, setPendingTotal] = useState(0)
  const [page, setPage] = useState(0)
  const [registeredHasMore, setRegisteredHasMore] = useState(false)
  const registeredCursorsRef = useRef<number[]>([0])
  const reqSeqRef = useRef(0)
  const [variants, setVariants] = useState<IOSVariantOption[]>([])
  const [query, setQuery] = useState('')
  const [variantFilter, setVariantFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState<DeviceFilter>('all')
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [renaming, setRenaming] = useState<IOSDevice | null>(null)
  const [name, setName] = useState('')
  const [renameError, setRenameError] = useState('')
  const [traceTarget, setTraceTarget] = useState<TraceTarget | null>(null)

  useEffect(() => { listIOSVariants().then(setVariants).catch(() => setVariants([])) }, [])

  const load = useCallback(async (targetPage: number) => {
    const seq = ++reqSeqRef.current
    setLoading(true); setError('')
    const q = query.trim()
    try {
      if (statusFilter === 'pending') {
        const [pageRes, allRes] = await Promise.all([
          listIOSDevices({ q, variantID: variantFilter, unregistered: true, limit: DEVICES_PAGE_SIZE, offset: targetPage * DEVICES_PAGE_SIZE }),
          listIOSDevices({ q, variantID: variantFilter, limit: 1 }),
        ])
        if (seq !== reqSeqRef.current) return
        setDevices(pageRes.items || [])
        setPendingTotal(pageRes.total || 0)
        setAllTotal(allRes.total || 0)
        setRegisteredHasMore(false)
      } else if (statusFilter === 'registered') {
        const pendingPromise = listIOSDevices({ q, variantID: variantFilter, unregistered: true, limit: 1 })
        const startOffset = registeredCursorsRef.current[targetPage] ?? targetPage * DEVICES_PAGE_SIZE
        let cursor = startOffset
        let totalAll = 0
        const collected: IOSDevice[] = []
        let scans = 0
        let exhausted = false

        while (collected.length < DEVICES_PAGE_SIZE && scans < REGISTERED_MAX_SCAN_REQUESTS) {
          const batchLimit = scans === 0 && startOffset === 0 ? DEVICES_PAGE_SIZE : REGISTERED_SCAN_BATCH
          const res = await listIOSDevices({ q, variantID: variantFilter, limit: batchLimit, offset: cursor })
          if (seq !== reqSeqRef.current) return
          totalAll = res.total || 0
          const items = res.items || []
          if (items.length === 0) {
            exhausted = true
            break
          }
          let consumed = 0
          for (const item of items) {
            consumed++
            if (item.apple_registered) {
              collected.push(item)
              if (collected.length >= DEVICES_PAGE_SIZE) break
            }
          }
          cursor += consumed
          scans++
          if (cursor >= totalAll || (consumed === items.length && items.length < batchLimit)) {
            exhausted = true
            break
          }
        }
        const pendingRes = await pendingPromise
        if (seq !== reqSeqRef.current) return
        registeredCursorsRef.current[targetPage + 1] = cursor
        setDevices(collected)
        setAllTotal(totalAll)
        setPendingTotal(pendingRes.total || 0)
        setRegisteredHasMore(!exhausted && cursor < totalAll)
      } else {
        const [pageRes, pendingRes] = await Promise.all([
          listIOSDevices({ q, variantID: variantFilter, limit: DEVICES_PAGE_SIZE, offset: targetPage * DEVICES_PAGE_SIZE }),
          listIOSDevices({ q, variantID: variantFilter, unregistered: true, limit: 1 }),
        ])
        if (seq !== reqSeqRef.current) return
        setDevices(pageRes.items || [])
        setAllTotal(pageRes.total || 0)
        setPendingTotal(pendingRes.total || 0)
        setRegisteredHasMore(false)
      }
    } catch (e) {
      if (seq !== reqSeqRef.current) return
      setError(e instanceof Error ? e.message : t('common.loadFailed'))
    } finally {
      if (seq === reqSeqRef.current) setLoading(false)
    }
  }, [query, variantFilter, statusFilter, t])

  useEffect(() => {
    const timer = window.setTimeout(() => void load(page), query ? 240 : 0)
    return () => window.clearTimeout(timer)
  }, [load, page, query])

  const resetToFirstPage = useCallback(() => {
    registeredCursorsRef.current = [0]
    setPage(0)
  }, [])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, v.display_name && v.display_name !== v.product_name ? `${v.product_name} (${v.display_name})` : v.product_name])),
    [variants],
  )

  const variantOptions = useMemo(
    () => [
      { value: '', label: t('devices.allIOSVariants') },
      ...variants.map((v) => ({ value: v.id, label: variantNames.get(v.id) || v.product_name })),
    ],
    [variants, variantNames, t],
  )

  const registeredTotal = Math.max(0, allTotal - pendingTotal)
  const activeTotal = statusFilter === 'pending' ? pendingTotal : statusFilter === 'registered' ? registeredTotal : allTotal
  const visible = devices

  const resigningNote = (n?: number) => (n ? t('devices.resigningNote', { count: n }) : '')
  const [adding, setAdding] = useState(false)
  const [addUdid, setAddUdid] = useState('')
  const [addName, setAddName] = useState('')
  const [addVariant, setAddVariant] = useState('')
  const [addError, setAddError] = useState('')

  async function registerOne(d: IOSDevice) {
    setBusy(true)
    try {
      const r = await registerDeviceToApple(d.id)
      setPendingTotal((c) => Math.max(0, c - 1))
      if (statusFilter === 'pending') {
        const nextList = devices.filter((x) => x.id !== d.id)
        setDevices(nextList)
        if (nextList.length === 0 && page > 0) {
          setPage((p) => Math.max(0, p - 1))
        } else if (nextList.length === 0 && pendingTotal > 1) {
          void load(0)
        }
      } else {
        setDevices((cur) => cur.map((x) => (x.id === d.id ? { ...x, apple_registered: true } : x)))
      }
      onChanged?.()
      const base = t('devices.registeredOne', { name: d.device_name || d.udid })
      notify(r.resigning ? `${base}. ${resigningNote(r.resigning)}` : base, 'success')
    } catch (e) {
      notify(e instanceof Error ? e.message : t('devices.registerFailed'), 'danger')
    } finally {
      setBusy(false)
    }
  }

  async function addDevice(e: FormEvent) {
    e.preventDefault(); if (busy) return
    const udid = addUdid.trim(); const deviceName = addName.trim()
    if (!/^(?:[A-Fa-f0-9]{8,16}-[A-Fa-f0-9]{8,32}|[A-Fa-f0-9]{40})$/.test(udid)) { setAddError(t('devices.errUdid')); return }
    if (!deviceName || [...deviceName].length > 128 || /\p{Cc}/u.test(deviceName)) { setAddError(t('devices.errDeviceNameLen')); return }
    setBusy(true); setAddError('')
    try {
      const r = await addIOSDevice({ udid, device_name: deviceName, variant_id: addVariant || undefined })
      notify(r.resigning ? t('devices.added') + '. ' + resigningNote(r.resigning) : t('devices.added'), 'success')
      setAdding(false); setAddUdid(''); setAddName(''); setAddVariant('')
      registeredCursorsRef.current = [0]
      if (page === 0) await load(0)
      else setPage(0)
      onChanged?.()
    } catch (e) { setAddError(e instanceof Error ? e.message : t('devices.addFailed')) }
    finally { setBusy(false) }
  }

  async function saveName(e: FormEvent) {
    e.preventDefault(); if (!renaming || busy) return
    const next = name.trim()
    if (!next || [...next].length > 128 || /\p{Cc}/u.test(next)) { setRenameError(t('devices.errDeviceNameLen')); return }
    setBusy(true); setRenameError('')
    try {
      const u = await renameIOSDevice(renaming.id, next)
      setDevices((cur) => cur.map((x) => (x.id === renaming.id ? { ...x, device_name: u.device_name } : x)))
      setRenaming(null)
      notify(t('devices.deviceRenamed'), 'success')
      if (query.trim()) await load(page)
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
            className="btn btn--outline btn--sm"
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
          <button type="button" className="btn btn--primary btn--sm" disabled={busy} onClick={() => { setAddError(''); setAdding(true) }}>
            <Icon name="plus" size={14} />
            <span>{t('devices.addDevice')}</span>
          </button>
        </div>
      </header>

      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <div className="search-wrap">
            <Icon name="search" size={14} className="search-icon" />
            <input
              className="input input--search"
              type="search"
              value={query}
              onChange={(e) => { setQuery(e.target.value); resetToFirstPage() }}
              placeholder={t('devices.searchPlaceholder')}
              aria-label={t('devices.searchAria')}
            />
          </div>
          <SelectField
            compact
            value={variantFilter}
            onChange={(v) => { setVariantFilter(v); resetToFirstPage() }}
            options={variantOptions}
            ariaLabel={t('devices.variantFilterAria')}
          />
        </div>
        <SegmentedControl<DeviceFilter>
          ariaLabel={t('devices.statusFilterAria')}
          value={statusFilter}
          onChange={(next) => { setStatusFilter(next); resetToFirstPage() }}
          options={[
            { value: 'all', label: t('common.all'), count: allTotal },
            { value: 'pending', label: t('devices.statusPending'), count: pendingTotal },
            { value: 'registered', label: t('devices.statusRegistered'), count: registeredTotal },
          ]}
        />
      </div>

      {error ? <p className="form-error">{error}</p> : null}

      {loading ? (
        <div className="skeleton-list" />
      ) : visible.length === 0 ? (
        <EmptyState icon="smartphone" title={t('devices.emptyTitle')} description={t('devices.emptyDesc')} />
      ) : (
        <div className="surface-list">
          {visible.map((d) => (
            <div className="data-row" key={d.id}>
              <div className="device-left">
                <div className="data-row-main">
                  <div className="data-row-title-line">
                    <span className="data-row-title">{d.device_name || d.model_name || t('common.unnamedDevice')}</span>
                    {d.model ? <span className="mini-tag">{d.model_name || d.model}</span> : null}
                    {d.os_version ? <span className="mini-tag">iOS {d.os_version}</span> : null}
                  </div>
                  <div className="udid-line">
                    <code className="udid-code">{d.udid}</code>
                    <CopyButton value={d.udid} label={t('devices.copyUdid')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
                  </div>
                </div>
              </div>

              <div className="device-right">
                <StatusPill tone={d.apple_registered ? 'ready' : 'warn'} label={d.apple_registered ? t('devices.registeredApple') : t('devices.statusPending')} />
                <span className="device-date tabular">{formatShortDate(d.apple_registered_at || d.created_at)}</span>
                <button type="button" className="btn btn--ghost btn--xs" disabled={busy} onClick={() => setTraceTarget({ deviceID: d.id, title: d.device_name || d.udid })}>{t('devices.traceBtn')}</button>
                <button type="button" className="btn btn--ghost btn--xs" disabled={busy} onClick={() => { setName(d.device_name); setRenameError(''); setRenaming(d) }}>{t('devices.renameBtn')}</button>
                {!d.apple_registered ? (
                  <button type="button" className="btn btn--outline btn--xs" disabled={busy} onClick={() => void registerOne(d)}>{t('devices.registerAppleBtn')}</button>
                ) : null}
              </div>
            </div>
          ))}
          <PaginationBar
            embedded
            page={page}
            pageSize={DEVICES_PAGE_SIZE}
            total={activeTotal}
            itemCount={visible.length}
            hasNext={statusFilter === 'registered' ? registeredHasMore && (page + 1) * DEVICES_PAGE_SIZE < activeTotal : undefined}
            disabled={loading || busy}
            onPageChange={setPage}
          />
        </div>
      )}

      {renaming ? (
        <Modal title={t('devices.renameModalTitle')} subtitle={t('devices.renameModalSub')} onClose={() => { if (!busy) setRenaming(null) }}>
          <form className="form-stack" onSubmit={saveName}>
            <Field label={t('devices.deviceNameLabel')} hint={t('devices.renamePortalHint')}>
              <input className="input" value={name} onChange={(e) => setName(e.target.value)} maxLength={128} autoFocus required disabled={busy} />
            </Field>
            {renameError ? <p className="form-error" role="alert">{renameError}</p> : null}
            <div className="modal-actions">
              <button type="button" className="btn btn--outline btn--sm" disabled={busy} onClick={() => setRenaming(null)}>{t('common.cancel')}</button>
              <button type="submit" className="btn btn--primary btn--sm" disabled={busy || !name.trim()}>{busy ? t('common.saving') : t('common.save')}</button>
            </div>
          </form>
        </Modal>
      ) : null}
      {adding ? (
        <Modal title={t('devices.addTitle')} subtitle={t('devices.addSub')} onClose={() => { if (!busy) setAdding(false) }}>
          <form className="form-stack" onSubmit={addDevice}>
            <Field label={t('devices.udidLabel')}><input className="input input--mono" value={addUdid} onChange={(e) => setAddUdid(e.target.value)} placeholder="00008140-0011223344556677" required disabled={busy} /></Field>
            <Field label={t('devices.deviceNameLabel')}><input className="input" value={addName} onChange={(e) => setAddName(e.target.value)} placeholder={t('devices.deviceNamePlaceholder')} required disabled={busy} /></Field>
            <Field label={t('devices.variantLabel')}>
              <SelectField value={addVariant} onChange={setAddVariant} options={[{ value: '', label: t('devices.variantOptional') }, ...variantOptions.slice(1)]} ariaLabel={t('devices.variantFilterAria')} />
            </Field>
            {addError ? <p className="form-error" role="alert">{addError}</p> : null}
            <div className="modal-actions"><button type="button" className="btn btn--outline btn--sm" disabled={busy} onClick={() => setAdding(false)}>{t('common.cancel')}</button><button type="submit" className="btn btn--primary btn--sm" disabled={busy || !addUdid.trim() || !addName.trim()}>{busy ? t('common.saving') : t('devices.addAndRegister')}</button></div>
          </form>
        </Modal>
      ) : null}
      {traceTarget ? (
        <Suspense fallback={null}>
          <TelemetryTraceModal target={traceTarget} onClose={() => setTraceTarget(null)} />
        </Suspense>
      ) : null}
    </div>
  )
}

function RecordsPanel() {
  const { t } = useTranslation()
  const { notify } = useFeedback()
  const [tab, setTab] = useState<'funnel' | 'events'>('funnel')
  const [traceTarget, setTraceTarget] = useState<TraceTarget | null>(null)
  const [variants, setVariants] = useState<VariantOption[]>([])
  const [f, setF] = useState({ type: '', variantID: '', from: '', to: '' })
  const [eventsPage, setEventsPage] = useState(0)
  const [events, setEvents] = useState<EventItem[]>([])
  const [total, setTotal] = useState(0)
  const [stats, setStats] = useState<Record<string, number>>({ visit: 0, click: 0, download: 0, upload: 0 })
  const statsLoadedRef = useRef(false)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  useEffect(() => {
    listVariants().then(setVariants).catch(() => setVariants([]))
  }, [])

  useEffect(() => {
    if (tab !== 'events' || statsLoadedRef.current) return
    statsLoadedRef.current = true
    let cancelled = false
    Promise.all(STAT_META.map(([k]) => listEvents({ type: k, limit: 1 })))
      .then((res) => {
        if (!cancelled) setStats(Object.fromEntries(STAT_META.map(([k], i) => [k, res[i].total || 0])))
      })
      .catch(() => { statsLoadedRef.current = false })
    return () => { cancelled = true }
  }, [tab])

  useEffect(() => {
    if (tab !== 'events') return
    let cancelled = false
    setLoading(true); setError('')
    listEvents({
      type: f.type || undefined,
      variantID: f.variantID || undefined,
      from: f.from || undefined,
      to: f.to || undefined,
      limit: EVENTS_PAGE_SIZE,
      offset: eventsPage * EVENTS_PAGE_SIZE,
    })
      .then((d) => {
        if (!cancelled) {
          setEvents(d.items || [])
          setTotal(d.total || 0)
        }
      })
      .catch((e: unknown) => {
        if (!cancelled) setError(e instanceof Error ? e.message : t('common.loadFailed'))
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => { cancelled = true }
  }, [tab, f, eventsPage, t])

  const updateFilter = useCallback((next: typeof f) => {
    setF(next)
    setEventsPage(0)
  }, [])

  const variantNames = useMemo(
    () => new Map(variants.map((v) => [v.id, `${v.product_name} (${[platformLabel(v.platform), v.arch, v.installer_type ? `.${v.installer_type}` : ''].filter(Boolean).join(' ')})`])),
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

  const eventBadgeClass = (ev: EventItem) => {
    if (ev.status === 'failed' || ev.type.endsWith('_failed') || ev.type.endsWith('.failed') || ev.type === 'install.issue_feedback') {
      return 'event-badge event-badge--tone-danger'
    }
    if (ev.status === 'blocked' || ev.status === 'retry' || ev.type === 'page.blocked' || ev.type === 'bind' || ev.type === 'upload') {
      return 'event-badge event-badge--tone-warn'
    }
    if (ev.type === 'download' || ev.type === 'install' || ev.type === 'resign' || ev.type === 'apple.register_ok' || ev.type === 'udid.claim_ok' || ev.type === 'manifest.fetch') {
      return 'event-badge event-badge--tone-ready'
    }
    return joinClasses('event-badge', `event-badge--${ev.type}`)
  }

  return (
    <div className="page-stack">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('records.title')}</h1>
          <p className="page-desc">{t('records.desc')}</p>
        </div>
        <div className="row-actions">
          <SegmentedControl<'funnel' | 'events'>
            ariaLabel={t('records.title')}
            value={tab}
            onChange={setTab}
            options={[
              { value: 'funnel', label: t('records.tabFunnel') },
              { value: 'events', label: t('records.tabEvents') },
            ]}
          />
          <button type="button" className="btn btn--outline btn--sm" onClick={() => void exportReleasesCSV()}>
            <Icon name="download" size={14} />
            <span>{t('records.exportReleasesCsv')}</span>
          </button>
          <button type="button" className="btn btn--outline btn--sm" onClick={() => void exportEventsCSV()}>
            <Icon name="download" size={14} />
            <span>{t('records.exportEventsCsv')}</span>
          </button>
        </div>
      </header>

      {tab === 'funnel' ? (
        <Suspense fallback={<div className="skeleton-list" />}>
          <TelemetryPanel variants={variants} onOpenTrace={setTraceTarget} />
        </Suspense>
      ) : (
        <>
          <section className="kpi-grid" aria-label={t('records.statsAria')}>
            {STAT_META.map(([k, labelKey, icon]) => (
              <SpecularCard className="kpi-card" key={k}>
                <div className="kpi-top">
                  <span className="kpi-label">{t(labelKey)}</span>
                  <Icon name={icon} size={16} className="kpi-icon" />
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
                onChange={(type) => updateFilter({ ...f, type })}
                options={eventTypeOptions}
                ariaLabel={t('records.filterTypeAria')}
              />
              <SelectField
                compact
                value={f.variantID}
                onChange={(variantID) => updateFilter({ ...f, variantID })}
                options={variantOptions}
                ariaLabel={t('records.filterVariantAria')}
              />
              <input className="input input--compact" type="date" value={f.from} onChange={(e) => updateFilter({ ...f, from: e.target.value })} aria-label={t('records.dateFromAria')} />
              <input className="input input--compact" type="date" value={f.to} onChange={(e) => updateFilter({ ...f, to: e.target.value })} aria-label={t('records.dateToAria')} />
              {(f.type || f.variantID || f.from || f.to) ? (
                <button type="button" className="btn btn--ghost btn--xs" onClick={() => updateFilter({ type: '', variantID: '', from: '', to: '' })}>{t('common.clearFilters')}</button>
              ) : null}
            </div>
            <span className="muted-text tabular">
              {t('records.totalCount', { total: total.toLocaleString() })}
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
                <div className="event-row event-row--trace" key={`${ev.ts}-${ev.release_id}-${i}`}>
                  <span className="event-time tabular">{formatDateTime(ev.ts)}</span>
                  <span className={eventBadgeClass(ev)}>{eventTypeLabel(ev.type)}</span>
                  <span className="event-target">
                    <span>{variantNames.get(ev.variant_id) || ev.variant_id || ev.release_id || ev.product_id || '—'}</span>
                    {ev.device_name ? <span className="mini-tag">{ev.device_name}</span> : null}
                    {ev.error_code ? <span className="mini-tag mini-tag--danger">{ev.error_code}</span> : null}
                  </span>
                  <span className="event-ip tabular">{ev.ip || '—'}</span>
                  {ev.status === 'failed' || ev.type === 'resign_failed' || ev.type === 'install.issue_feedback' ? (
                    <span className="event-ua text-danger" title={ev.extra}>{ev.extra || ev.error_code || eventTypeLabel(ev.type)}</span>
                  ) : (
                    <span className="event-ua" title={ev.ua}>{ev.ua || '—'}</span>
                  )}
                  <span className="event-trace-col">
                    {(ev.session_id || ev.device_id) ? (
                      <button
                        type="button"
                        className="btn btn--ghost btn--xs"
                        onClick={() => setTraceTarget({
                          sessionID: ev.session_id,
                          deviceID: ev.device_id,
                          title: ev.device_name || ev.device_id || ev.session_id,
                        })}
                      >
                        {t('records.traceAction')}
                      </button>
                    ) : null}
                  </span>
                </div>
              ))}
              <PaginationBar
                embedded
                page={eventsPage}
                pageSize={EVENTS_PAGE_SIZE}
                total={total}
                itemCount={events.length}
                disabled={loading}
                onPageChange={setEventsPage}
              />
            </div>
          )}
        </>
      )}

      {traceTarget ? (
        <Suspense fallback={null}>
          <TelemetryTraceModal target={traceTarget} onClose={() => setTraceTarget(null)} />
        </Suspense>
      ) : null}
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
    <div className="page-stack">
      <form className="page-stack" onSubmit={save}>
        <header className="page-header">
          <div>
            <h1 className="page-title">{t('settings.title')}</h1>
            <p className="page-desc">{t('settings.desc')}</p>
          </div>
          <div className="row-actions">
            {saveMessage ? <StatusPill tone="ready" label={saveMessage} /> : null}
            <button type="submit" className="btn btn--primary btn--sm" disabled={saving}>
              {saving ? t('common.saving') : t('settings.saveAll')}
            </button>
          </div>
        </header>

        {error ? <div className="callout callout--danger" role="alert"><Icon name="alert" size={16} /><span>{error}</span></div> : null}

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
                <button type="button" className="btn btn--outline btn--sm" onClick={() => void testApple()} disabled={testingApple}>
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
              <button type="button" className="btn btn--outline btn--sm" onClick={() => void backupNow()} disabled={backingUp || !flags.s3Configured}>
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
          <button type="submit" className="btn btn--primary" disabled={saving}>
            {saving ? t('common.saving') : t('settings.saveAll')}
          </button>
        </div>
      </form>

      <AdminWebhookCard />
    </div>
  )
}

function AdminWebhookCard() {
  const { t } = useTranslation()
  const { notify, confirm } = useFeedback()
  const [webhook, setWebhook] = useState<ProductWebhook | null>(null)
  const [form, setForm] = useState({ kind: 'dingtalk' as WebhookKind, url: '', secret: '' })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    getAdminWebhook()
      .then((w) => { setWebhook(w); if (w.kind) setForm((c) => ({ ...c, kind: w.kind as WebhookKind })) })
      .catch(() => setWebhook(null))
  }, [])

  const configured = Boolean(webhook?.configured)

  async function save(e: FormEvent) {
    e.preventDefault(); setError('')
    if (!configured && !form.url.trim()) { setError(t('workbench.errWebhookUrl')); return }
    setBusy(true)
    try {
      setWebhook(await saveAdminWebhook({ kind: form.kind, url: form.url.trim() || undefined, secret: form.secret.trim() || undefined }))
      setForm((c) => ({ ...c, url: '', secret: '' }))
      notify(t('settings.adminWebhookSavedToast'), 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  async function remove() {
    if (!await confirm({
      title: t('settings.adminWebhookDeleteTitle'),
      message: t('settings.adminWebhookDeleteMsg'),
      confirmText: t('common.delete'),
      danger: true,
    })) return
    setBusy(true); setError('')
    try {
      setWebhook(await deleteAdminWebhook())
      setForm({ kind: 'dingtalk', url: '', secret: '' })
      notify(t('settings.adminWebhookDeleteDone'), 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('common.deleteFailed'))
    } finally {
      setBusy(false)
    }
  }

  async function test() {
    setBusy(true); setError('')
    try {
      await testAdminWebhook()
      notify(t('settings.adminWebhookTestSent'), 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('workbench.testWebhookFailed'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <section className="panel-card">
      <div className="panel-head">
        <div>
          <h2 className="panel-title">{t('settings.adminWebhookTitle')}</h2>
          <p className="panel-desc">{t('settings.adminWebhookDesc')}</p>
        </div>
        <StatusPill tone={configured ? 'ready' : 'muted'} label={configured ? t('workbench.webhookConfigured', { host: webhook?.host }) : t('workbench.webhookNotConfigured')} />
      </div>

      <form className="form-stack" onSubmit={save}>
        <SegmentedControl<WebhookKind>
          ariaLabel={t('workbench.webhookKindAria')}
          value={form.kind}
          onChange={(k) => setForm((c) => ({ ...c, kind: k }))}
          options={[
            { value: 'dingtalk', label: t('workbench.webhookKindDingtalk') },
            { value: 'json', label: t('workbench.webhookKindJson') },
          ]}
        />
        <p className="hint-line">
          {form.kind === 'dingtalk' ? t('settings.adminWebhookHintDingtalk') : t('settings.adminWebhookHintJson')}
        </p>
        <div className="field-row">
          <Field label={t('workbench.webhookUrlLabel')}>
            <input
              className="input input--mono"
              value={form.url}
              onChange={(e) => setForm((c) => ({ ...c, url: e.target.value }))}
              placeholder={configured ? t('workbench.webhookUrlKeep', { host: webhook?.host }) : 'https://oapi.dingtalk.com/robot/send?access_token=…'}
              autoComplete="off"
            />
          </Field>
          <Field label={form.kind === 'dingtalk' ? t('workbench.webhookSecretDingtalk') : t('workbench.webhookSecretJson')}>
            <input
              className="input input--mono"
              type="password"
              value={form.secret}
              onChange={(e) => setForm((c) => ({ ...c, secret: e.target.value }))}
              placeholder={webhook?.secret_set ? t('workbench.webhookSecretKeep') : form.kind === 'dingtalk' ? 'SEC…' : t('workbench.webhookSecretNone')}
              autoComplete="new-password"
            />
          </Field>
        </div>
        {error ? <p className="form-error">{error}</p> : null}
        <div className="row-actions">
          <button type="submit" className="btn btn--primary btn--sm" disabled={busy}>{busy ? t('common.saving') : t('workbench.saveWebhookBtn')}</button>
          {configured ? (
            <>
              <button type="button" className="btn btn--outline btn--sm" disabled={busy} onClick={() => void test()}>
                <Icon name="external" size={14} />
                <span>{t('workbench.testWebhookBtn')}</span>
              </button>
              <button type="button" className="btn btn--ghost btn--sm btn--danger-text" disabled={busy} onClick={() => void remove()}>{t('workbench.deleteWebhookBtn')}</button>
            </>
          ) : null}
        </div>
      </form>
    </section>
  )
}
