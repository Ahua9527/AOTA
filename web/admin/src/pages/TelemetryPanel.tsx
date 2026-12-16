import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Icon } from '../components/Icon'
import { EmptyState, SegmentedControl, SelectField, SpecularCard, StatusPill } from '../components/Primitives'
import { getTelemetrySummary } from '../lib/api'
import { formatDateTime, formatDurationMs, joinClasses, platformLabel } from '../lib/format'
import type { TelemetryBucket, TelemetrySummary, VariantOption } from '../types'
import type { TraceTarget } from './TelemetryTraceModal'

type WindowChoice = '7' | '30' | 'all'

export function TelemetryPanel({
  variants,
  onOpenTrace,
}: {
  variants: VariantOption[]
  onOpenTrace: (target: TraceTarget) => void
}) {
  const { t, i18n } = useTranslation()
  const [days, setDays] = useState<WindowChoice>('7')
  const [productID, setProductID] = useState('')
  const [variantID, setVariantID] = useState('')
  const [data, setData] = useState<TelemetrySummary | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const res = await getTelemetrySummary({
        days,
        productID: variantID ? undefined : productID || undefined,
        variantID: variantID || undefined,
      })
      setData(res)
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : t('common.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [days, productID, variantID, t])

  useEffect(() => { void load() }, [load])

  const productOptions = useMemo(() => {
    const seen = new Map<string, string>()
    for (const v of variants) {
      if (v.product_id && !seen.has(v.product_id)) seen.set(v.product_id, v.product_name || v.product_id)
    }
    return [
      { value: '', label: t('telemetry.allProducts') },
      ...[...seen.entries()].map(([id, name]) => ({ value: id, label: name })),
    ]
  }, [variants, t])

  const variantOptions = useMemo(() => {
    const filtered = productID ? variants.filter((v) => v.product_id === productID) : variants
    return [
      { value: '', label: t('records.allVariants') },
      ...filtered.map((v) => ({
        value: v.id,
        label: `${v.product_name} · ${[platformLabel(v.platform), v.arch].filter(Boolean).join(' ')}`,
      })),
    ]
  }, [variants, productID, t])

  const issueLabel = (code: string) => {
    const key = `telemetry.issueCode.${code}`
    return i18n.exists(key) ? t(key) : code
  }

  const stepMap = useMemo(() => {
    const m = new Map<string, { sessions: number; events: number }>()
    for (const s of data?.funnel || []) m.set(s.key, { sessions: s.sessions, events: s.events })
    return m
  }, [data])

  const visitSessions = stepMap.get('page_view')?.sessions || 0
  const enrollStart = stepMap.get('enroll_start')?.sessions || 0
  const udidBound = stepMap.get('udid_bound')?.sessions || 0
  const dlSessions = stepMap.get('download_start')?.sessions || 0
  const enrollRate = enrollStart > 0 ? Math.round((udidBound / enrollStart) * 1000) / 10 : 0
  const dlRate = visitSessions > 0 ? Math.round((dlSessions / visitSessions) * 1000) / 10 : 0
  const failureTotal = (data?.failures || []).reduce((acc, b) => acc + b.count, 0)
  const feedbackTotal = data?.feedback.total || 0
  const maxFunnelSessions = Math.max(1, ...(data?.funnel || []).map((s) => s.sessions))

  const latencyForStep = (key: string) => {
    if (!data) return null
    if (key === 'udid_bound' && data.latencies.profile_install.samples > 0) {
      return { label: t('telemetry.latency.profile_install'), stat: data.latencies.profile_install }
    }
    if (key === 'apple_registered' && data.latencies.admin_approval.samples > 0) {
      return { label: t('telemetry.latency.admin_approval'), stat: data.latencies.admin_approval }
    }
    if (key === 'resigned' && data.latencies.resign.samples > 0) {
      return { label: t('telemetry.latency.resign'), stat: data.latencies.resign }
    }
    if (key === 'download_start' && data.latencies.install_to_download.samples > 0) {
      return { label: t('telemetry.latency.install_to_download'), stat: data.latencies.install_to_download }
    }
    return null
  }

  const renderBucketGroup = (title: string, items: TelemetryBucket[], tone: 'warn' | 'danger' | 'muted') => {
    if (!items.length) return null
    return (
      <div className="diag-group">
        <div className="diag-group-title">{title}</div>
        <div className="diag-list">
          {items.map((item) => (
            <div className="diag-row" key={`${title}-${item.code}`}>
              <span className="diag-code">{issueLabel(item.code)}</span>
              <span className="diag-counts tabular">
                <span className={joinClasses('mini-tag', tone === 'danger' && 'mini-tag--danger', tone === 'warn' && 'mini-tag--warn')}>
                  {item.count}
                </span>
                <span className="muted-text">{t('telemetry.sessionsSuffix', { count: item.sessions })}</span>
              </span>
            </div>
          ))}
        </div>
      </div>
    )
  }

  const outcomeTone = (outcome: string): 'ready' | 'warn' | 'danger' | 'muted' => {
    if (outcome === 'completed') return 'ready'
    if (outcome === 'issue') return 'danger'
    if (outcome === 'waiting' || outcome === 'blocked') return 'warn'
    return 'muted'
  }

  const stageLabel = (stage: string) => {
    if (stage.startsWith('blocked:')) {
      return issueLabel(stage.slice('blocked:'.length))
    }
    if (stage === 'waiting_approval' || stage === 'waiting_resign') {
      return t('telemetry.outcome.waiting')
    }
    const key = `telemetry.stage.${stage}`
    return i18n.exists(key) ? t(key) : stage
  }

  return (
    <div className="telemetry-stack">
      <div className="toolbar toolbar--spread">
        <div className="toolbar-group toolbar-group--wrap">
          <SelectField
            compact
            value={productID}
            onChange={(val) => { setProductID(val); setVariantID('') }}
            options={productOptions}
            ariaLabel={t('telemetry.allProducts')}
          />
          <SelectField
            compact
            value={variantID}
            onChange={setVariantID}
            options={variantOptions}
            ariaLabel={t('records.filterVariantAria')}
          />
          <button type="button" className="btn btn--ghost btn--xs" onClick={() => void load()} disabled={loading}>
            <Icon name="refresh" size={14} />
            <span>{t('telemetry.refresh')}</span>
          </button>
        </div>
        <SegmentedControl<WindowChoice>
          ariaLabel={t('records.dateFromAria')}
          value={days}
          onChange={setDays}
          options={[
            { value: '7', label: t('telemetry.window7d') },
            { value: '30', label: t('telemetry.window30d') },
            { value: 'all', label: t('telemetry.windowAll') },
          ]}
        />
      </div>

      {error ? <p className="form-error">{error}</p> : null}

      {loading && !data ? (
        <div className="skeleton-list" />
      ) : data ? (
        <>
          <section className="kpi-grid" aria-label={t('records.statsAria')}>
            <SpecularCard className="kpi-card">
              <div className="kpi-top">
                <span className="kpi-label">{t('telemetry.kpiSessions')}</span>
                <Icon name="eye" size={15} className="kpi-icon" />
              </div>
              <div className="kpi-value tabular">{data.window.total_sessions.toLocaleString()}</div>
              <div className="kpi-sub">{t('telemetry.kpiSessionsSub', { events: data.window.total_events.toLocaleString() })}</div>
            </SpecularCard>
            <SpecularCard className="kpi-card">
              <div className="kpi-top">
                <span className="kpi-label">{t('telemetry.kpiEnrollRate')}</span>
                <Icon name="smartphone" size={15} className="kpi-icon" />
              </div>
              <div className="kpi-value tabular">{enrollStart > 0 ? `${enrollRate}%` : '—'}</div>
              <div className="kpi-sub">{t('telemetry.kpiEnrollSub', { bound: udidBound, start: enrollStart })}</div>
            </SpecularCard>
            <SpecularCard className="kpi-card">
              <div className="kpi-top">
                <span className="kpi-label">{t('telemetry.kpiDownloadRate')}</span>
                <Icon name="download" size={15} className="kpi-icon" />
              </div>
              <div className="kpi-value tabular">{visitSessions > 0 ? `${dlRate}%` : '—'}</div>
              <div className="kpi-sub">{t('telemetry.kpiDownloadSub', { dl: dlSessions, visit: visitSessions })}</div>
            </SpecularCard>
            <SpecularCard className="kpi-card">
              <div className="kpi-top">
                <span className="kpi-label">{t('telemetry.kpiIssues')}</span>
                <Icon name="alert" size={15} className={joinClasses('kpi-icon', (feedbackTotal + failureTotal) > 0 && 'text-danger')} />
              </div>
              <div className={joinClasses('kpi-value tabular', (feedbackTotal + failureTotal) > 0 && 'text-danger')}>
                {(feedbackTotal + failureTotal).toLocaleString()}
              </div>
              <div className="kpi-sub">{t('telemetry.kpiIssuesSub', { fb: feedbackTotal, fail: failureTotal })}</div>
            </SpecularCard>
          </section>

          <section className="panel-card">
            <div className="panel-card-head">
              <div>
                <h2 className="panel-card-title">{t('telemetry.funnelTitle')}</h2>
                <p className="panel-card-desc">{t('telemetry.funnelDesc')}</p>
              </div>
            </div>
            <div className="funnel-list">
              {data.funnel.map((step) => {
                const widthPct = step.sessions > 0 ? Math.max(4, Math.round((step.sessions / maxFunnelSessions) * 100)) : 0
                const lat = latencyForStep(step.key)
                return (
                  <div className="funnel-row" key={step.key}>
                    <div className="funnel-meta">
                      <span className="funnel-stage-name">
                        {t(`telemetry.stage.${step.key}`)}
                        {step.ios_only ? <span className="mini-tag">iOS</span> : null}
                      </span>
                      <span className="funnel-nums tabular">
                        <strong>{step.sessions.toLocaleString()}</strong>
                        <span className="muted-text">{t('telemetry.stageEvents', { count: step.events })}</span>
                        <span className="funnel-rate">{t('telemetry.stageStepRate', { rate: step.rate_from_prev })}</span>
                        {lat ? (
                          <span className="mini-tag">
                            {lat.label} {formatDurationMs(lat.stat.median_ms)}
                          </span>
                        ) : null}
                      </span>
                    </div>
                    <div className="funnel-bar-track">
                      <div className="funnel-bar-fill" style={{ width: `${widthPct}%` }} />
                    </div>
                  </div>
                )
              })}
            </div>
          </section>

          <section className="telemetry-grid-2">
            <div className="panel-card">
              <div className="panel-card-head">
                <h2 className="panel-card-title">{t('telemetry.diagnosticsTitle')}</h2>
              </div>
              {data.blockers.length === 0 && data.failures.length === 0 && data.friction.length === 0 ? (
                <p className="muted-text">{t('telemetry.diagnosticsEmpty')}</p>
              ) : (
                <div className="diag-stack">
                  {renderBucketGroup(t('telemetry.groupBlockers'), data.blockers, 'warn')}
                  {renderBucketGroup(t('telemetry.groupFailures'), data.failures, 'danger')}
                  {renderBucketGroup(t('telemetry.groupFriction'), data.friction, 'muted')}
                </div>
              )}
            </div>

            <div className="panel-card">
              <div className="panel-card-head">
                <h2 className="panel-card-title">{t('telemetry.feedbackTitle')}</h2>
                {feedbackTotal > 0 ? <span className="mini-tag mini-tag--danger tabular">{feedbackTotal}</span> : null}
              </div>
              {feedbackTotal === 0 ? (
                <p className="muted-text">{t('telemetry.feedbackEmpty')}</p>
              ) : (
                <div className="diag-stack">
                  <div className="diag-list">
                    {data.feedback.by_code.map((b) => (
                      <div className="diag-row" key={b.code}>
                        <span className="diag-code">{issueLabel(b.code)}</span>
                        <span className="diag-counts tabular">
                          <span className="mini-tag mini-tag--danger">{b.count}</span>
                          <span className="muted-text">{t('telemetry.sessionsSuffix', { count: b.sessions })}</span>
                        </span>
                      </div>
                    ))}
                  </div>
                  {data.feedback.recent.length > 0 ? (
                    <div className="feedback-recent-list">
                      {data.feedback.recent.slice(0, 8).map((fb, idx) => (
                        <div className="feedback-recent-row" key={`${fb.ts}-${idx}`}>
                          <div className="feedback-recent-main">
                            <div className="data-row-title-line">
                              <span className="mini-tag mini-tag--danger">{issueLabel(fb.code)}</span>
                              <span className="data-row-title">{fb.device_name || fb.model_name || fb.session_id || fb.ip || '—'}</span>
                              {fb.os_version ? <span className="mini-tag">iOS {fb.os_version}</span> : null}
                            </div>
                            {fb.note ? <p className="feedback-recent-note">{fb.note}</p> : null}
                            <span className="muted-text tabular">{formatDateTime(fb.ts)}</span>
                          </div>
                          {(fb.device_id || fb.session_id) ? (
                            <button
                              type="button"
                              className="btn btn--ghost btn--xs"
                              onClick={() => onOpenTrace({
                                deviceID: fb.device_id,
                                sessionID: fb.session_id,
                                title: fb.device_name || fb.session_id,
                              })}
                            >
                              {t('records.traceAction')}
                            </button>
                          ) : null}
                        </div>
                      ))}
                    </div>
                  ) : null}
                </div>
              )}
            </div>
          </section>

          <section className="panel-card">
            <div className="panel-card-head">
              <h2 className="panel-card-title">{t('telemetry.journeysTitle')}</h2>
              <span className="muted-text tabular">{data.recent_sessions.length}</span>
            </div>
            {data.recent_sessions.length === 0 ? (
              <EmptyState icon="activity" title={t('telemetry.journeysTitle')} description={t('telemetry.journeysEmpty')} />
            ) : (
              <div className="surface-list surface-list--embedded">
                {data.recent_sessions.map((s, idx) => (
                  <div className="journey-row" key={`${s.session_id || s.device_id || s.ip}-${idx}`}>
                    <div className="journey-actor">
                      <div className="data-row-title-line">
                        <span className="data-row-title">{s.device_name || s.model_name || (s.session_id ? s.session_id.slice(0, 14) : s.ip || '—')}</span>
                        {s.model_name && s.device_name ? <span className="mini-tag">{s.model_name}</span> : null}
                        {s.os_version ? <span className="mini-tag">iOS {s.os_version}</span> : null}
                      </div>
                      <span className="muted-text tabular">
                        {s.product_name || s.product_id || '—'}
                        {s.platform ? ` · ${platformLabel(s.platform)}` : ''}
                        {s.retry_count > 0 ? ` · ${t('telemetry.retryTag', { count: s.retry_count })}` : ''}
                      </span>
                    </div>
                    <div className="journey-stage">
                      <span>{stageLabel(s.last_stage)}</span>
                      {s.issue_code ? <span className="mini-tag mini-tag--danger">{issueLabel(s.issue_code)}</span> : null}
                    </div>
                    <StatusPill
                      tone={outcomeTone(s.outcome)}
                      label={t(`telemetry.outcome.${s.outcome}`, { defaultValue: s.outcome })}
                    />
                    <span className="event-time tabular">{formatDateTime(s.last_seen_at)}</span>
                    <div className="journey-action">
                      {(s.session_id || s.device_id) ? (
                        <button
                          type="button"
                          className="btn btn--soft btn--xs"
                          onClick={() => onOpenTrace({
                            sessionID: s.session_id,
                            deviceID: s.device_id,
                            title: s.device_name || s.model_name || s.session_id,
                          })}
                        >
                          {t('records.traceAction')}
                        </button>
                      ) : null}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>
        </>
      ) : null}
    </div>
  )
}
