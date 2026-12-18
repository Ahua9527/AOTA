import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Modal } from '../components/Feedback'
import { CopyButton, EmptyState, StatusPill } from '../components/Primitives'
import { getTelemetryTrace } from '../lib/api'
import { eventTypeLabel, formatDateTime, formatDurationMs, formatSpeedBps, joinClasses } from '../lib/format'
import type { TelemetryTrace, TelemetryTraceEvent } from '../types'

export interface TraceTarget {
  sessionID?: string
  deviceID?: string
  udid?: string
  title?: string
}

function summarizeExtra(ev: TelemetryTraceEvent): string[] {
  const parts: string[] = []
  if (ev.release_label) parts.push(ev.release_label)
  if (ev.extra) {
    try {
      const m = JSON.parse(ev.extra) as Record<string, unknown>
      for (const k of ['note', 'error', 'channel', 'upload_channel', 'upload_source', 'storage_target', 'storage_state', 'reason', 'phase', 'mode', 'model']) {
        const v = m[k]
        if (typeof v === 'string' && v.trim()) parts.push(`${k}: ${v.trim()}`)
      }
      if (typeof m.speed_bps === 'number' && m.speed_bps > 0) {
        parts.push(`speed: ${formatSpeedBps(m.speed_bps)}`)
      }
      for (const k of ['available_sources', 'download_sources']) {
        const v = m[k]
        if (Array.isArray(v) && v.length > 0) {
          parts.push(`${k}: ${v.filter((item): item is string => typeof item === 'string').join(', ')}`)
        }
      }
    } catch {
      parts.push(ev.extra)
    }
  }
  return parts
}

function badgeTone(ev: TelemetryTraceEvent): string {
  if (ev.status === 'failed' || ev.type.endsWith('_failed') || ev.type.endsWith('.failed')) return 'danger'
  if (ev.status === 'feedback' || ev.type === 'install.issue_feedback') return 'danger'
  if (ev.status === 'blocked' || ev.type === 'page.blocked') return 'warn'
  if (ev.status === 'retry' || ev.type.includes('retry') || ev.type.includes('redownload')) return 'warn'
  if (ev.type === 'download' || ev.type === 'resign' || ev.type === 'apple.register_ok' || ev.type === 'udid.claim_ok' || ev.type === 'manifest.fetch') return 'ready'
  return 'signal'
}

export function TelemetryTraceModal({ target, onClose }: { target: TraceTarget | null; onClose: () => void }) {
  const { t, i18n } = useTranslation()
  const [trace, setTrace] = useState<TelemetryTrace | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (!target) return
    let off = false
    setLoading(true)
    setError('')
    setTrace(null)
    getTelemetryTrace({ sessionID: target.sessionID, deviceID: target.deviceID, udid: target.udid, limit: 200 })
      .then((d) => { if (!off) setTrace(d) })
      .catch((e: unknown) => { if (!off) setError(e instanceof Error ? e.message : t('common.loadFailed')) })
      .finally(() => { if (!off) setLoading(false) })
    return () => { off = true }
  }, [target, t])

  if (!target) return null

  const issueLabel = (code?: string) => {
    if (!code) return ''
    const key = `telemetry.issueCode.${code}`
    return i18n.exists(key) ? t(key) : code
  }

  const subtitle = target.title || target.deviceID || target.sessionID || target.udid || ''

  return (
    <Modal title={t('telemetry.traceTitle')} subtitle={subtitle} size="wide" onClose={onClose}>
      {loading ? (
        <div className="skeleton-list" />
      ) : error ? (
        <p className="form-error">{error}</p>
      ) : !trace || trace.events.length === 0 ? (
        <EmptyState icon="activity" title={t('telemetry.traceTitle')} description={t('telemetry.traceEmpty')} />
      ) : (
        <div className="trace-stack">
          {trace.device ? (
            <div className="trace-device-card">
              <div className="trace-device-main">
                <div className="data-row-title-line">
                  <span className="data-row-title">{trace.device.device_name || trace.device.model_name || trace.device.id}</span>
                  {trace.device.model ? <span className="mini-tag">{trace.device.model_name || trace.device.model}</span> : null}
                  {trace.device.os_version ? <span className="mini-tag">iOS {trace.device.os_version}</span> : null}
                </div>
                <div className="udid-line">
                  <code className="udid-code">{trace.device.udid}</code>
                  <CopyButton value={trace.device.udid} label={t('devices.copyUdid')} copiedLabel={t('common.copied')} variant="ghost" size="xs" />
                </div>
              </div>
              <StatusPill
                tone={trace.device.apple_registered ? 'ready' : 'warn'}
                label={trace.device.apple_registered ? t('devices.registeredApple') : t('devices.statusPending')}
              />
            </div>
          ) : null}

          <div className="trace-metrics">
            <div className="trace-metric">
              <span className="trace-metric-label">{t('telemetry.traceEvents')}</span>
              <strong className="tabular">{trace.total}</strong>
            </div>
            <div className="trace-metric">
              <span className="trace-metric-label">{t('telemetry.traceSpan')}</span>
              <strong className="tabular">{formatDurationMs(trace.total_duration_ms)}</strong>
            </div>
            <div className="trace-metric">
              <span className="trace-metric-label">{t('telemetry.traceRetries')}</span>
              <strong className="tabular">{trace.retry_count}</strong>
            </div>
            <div className="trace-metric">
              <span className="trace-metric-label">{t('telemetry.traceSessions')}</span>
              <strong className="tabular">{trace.linked_sessions.length || 1}</strong>
            </div>
          </div>

          {trace.feedback_codes && trace.feedback_codes.length > 0 ? (
            <div className="trace-feedback-bar">
              <span className="trace-metric-label">{t('telemetry.traceFeedback')}:</span>
              {trace.feedback_codes.map((code) => (
                <span key={code} className="mini-tag mini-tag--danger">{issueLabel(code)}</span>
              ))}
            </div>
          ) : null}

          <div className="trace-timeline">
            {trace.events.map((ev, i) => {
              const prevTs = i > 0 ? Date.parse(trace.events[i - 1].ts) : 0
              const curTs = Date.parse(ev.ts)
              const delta = i > 0 && Number.isFinite(prevTs) && Number.isFinite(curTs) ? Math.max(0, curTs - prevTs) : 0
              const detail = summarizeExtra(ev)
              const tone = badgeTone(ev)
              return (
                <div className="trace-item" key={`${ev.id}-${i}`}>
                  <span className={joinClasses('trace-dot', `trace-dot--${tone}`)} aria-hidden="true" />
                  <div className="trace-body">
                    <div className="trace-head">
                      <span className={joinClasses('event-badge', `event-badge--tone-${tone}`)}>{eventTypeLabel(ev.type)}</span>
                      {ev.error_code ? <span className="mini-tag mini-tag--danger">{issueLabel(ev.error_code)}</span> : null}
                      {ev.duration_ms ? <span className="mini-tag tabular">{formatDurationMs(ev.duration_ms)}</span> : null}
                      <span className="trace-time tabular">
                        {formatDateTime(ev.ts)}
                        {i > 0 ? ` (+${formatDurationMs(delta)})` : ''}
                      </span>
                    </div>
                    {detail.length > 0 ? (
                      <div className="trace-detail">
                        {detail.map((part, idx) => <span key={idx}>{part}</span>)}
                      </div>
                    ) : null}
                  </div>
                </div>
              )
            })}
          </div>
        </div>
      )}
    </Modal>
  )
}
