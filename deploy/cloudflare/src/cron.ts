import { signBridgeRequest, signedR2Fetch } from './crypto.ts'
import { loadSettings, resolvePublicDomains, resolveR2Creds } from './edge_public.ts'
import type { Env } from './env.ts'
import { deliverPendingWebhooks } from './webhooks.ts'

export interface CronSummary {
  webhooksDelivered: number
  webhooksFailed: number
  expiredUploads: number
  prunedSessions: number
  computeWoken: boolean
  pendingHeavyJobs: number
}

export async function runCron(env: Env, nowMs = Date.now()): Promise<CronSummary> {
  const settings = await loadSettings(env)
  const domains = resolvePublicDomains(env, settings)
  const r2Creds = resolveR2Creds(env, settings)
  const hookRes = await deliverPendingWebhooks(env.DB, domains.primary, domains.downloadBase, nowMs)

  // Clean up expired uploading sessions (>24h) and old finished sessions (>7d) directly on D1 + R2.
  const staleCutoff = new Date(nowMs - 24 * 60 * 60 * 1000).toISOString()
  const staleRes = await env.DB.prepare(
    "SELECT id, object_key, multipart_id FROM upload_sessions WHERE status = 'uploading' AND created_at < ? LIMIT 50",
  )
    .bind(staleCutoff)
    .all<{ id: string; object_key: string; multipart_id: string }>()
  let expiredUploads = 0
  for (const s of staleRes.results ?? []) {
    if (r2Creds && s.multipart_id && s.object_key) {
      await signedR2Fetch(r2Creds, 'DELETE', s.object_key, { query: { uploadId: s.multipart_id } }).catch(() => {})
    }
    if (s.object_key) {
      try {
        await env.BUCKET.delete(s.object_key)
      } catch {
        // best-effort cleanup
      }
    }
    await env.DB.prepare(
      "UPDATE upload_sessions SET status = 'failed', error_status = 410, error_code = 'UPLOAD_EXPIRED', error_message = 'the upload was not completed in time', updated_at = ? WHERE id = ?",
    )
      .bind(new Date(nowMs).toISOString(), s.id)
      .run()
    expiredUploads++
  }

  // Drain pending object cleanup tasks directly from R2.
  const cleanupRes = await env.DB.prepare(
    'SELECT object_key, s3_endpoint, s3_bucket FROM object_cleanup_tasks LIMIT 50',
  ).all<{ object_key: string; s3_endpoint: string; s3_bucket: string }>()
  for (const task of cleanupRes.results ?? []) {
    if (task.object_key) {
      await env.BUCKET.delete(task.object_key).catch(() => {})
    }
    await env.DB.prepare(
      'DELETE FROM object_cleanup_tasks WHERE object_key = ? AND s3_endpoint = ? AND s3_bucket = ?',
    )
      .bind(task.object_key, task.s3_endpoint, task.s3_bucket)
      .run()
  }

  const pruneCutoff = new Date(nowMs - 7 * 24 * 60 * 60 * 1000).toISOString()
  const pruneRes = await env.DB.prepare(
    "DELETE FROM upload_sessions WHERE status IN ('done', 'failed') AND updated_at < ?",
  )
    .bind(pruneCutoff)
    .run()
  const prunedSessions = Number(pruneRes.meta?.changes ?? 0)

  // Only wake Cloud Run when real heavy compute work is waiting in D1!
  let pendingHeavyJobs = 0
  const origin = (env.COMPUTE_ORIGIN || '').trim().replace(/\/+$/, '')
  let computeWoken = false
  if (origin && env.SERVERLESS_SECRET) {
    const upCnt = await env.DB.prepare(
      "SELECT COUNT(*) AS cnt FROM upload_sessions WHERE status = 'processing' AND (lease_until IS NULL OR lease_until < ?)",
    )
      .bind(new Date(nowMs).toISOString())
      .first<{ cnt: number }>()
    const rsCnt = await env.DB.prepare(
      "SELECT COUNT(*) AS cnt FROM resign_jobs WHERE status = 'pending' OR (status = 'running' AND (lease_until IS NULL OR lease_until < ?))",
    )
      .bind(new Date(nowMs).toISOString())
      .first<{ cnt: number }>()
    pendingHeavyJobs = Number(upCnt?.cnt ?? 0) + Number(rsCnt?.cnt ?? 0)
    const backupDue =
      Boolean(settings?.backup_enabled) &&
      (!settings?.last_backup_at ||
        nowMs - Date.parse(settings.last_backup_at) >= Math.max(1, Number(settings.backup_interval_hours || 24)) * 3600_000)
    if (backupDue) pendingHeavyJobs++

    if (pendingHeavyJobs > 0) {
      const path = '/internal/serverless/tick'
      const ts = String(Math.floor(nowMs / 1000))
      const sig = await signBridgeRequest(env.SERVERLESS_SECRET, ts, 'POST', path, new Uint8Array(0))
      const resp = await fetch(`${origin}${path}`, {
        method: 'POST',
        headers: {
          'X-AOTA-Serverless-Timestamp': ts,
          'X-AOTA-Serverless-Signature': sig,
          ...(env.EDGE_SECRET ? { 'X-AOTA-Edge-Secret': env.EDGE_SECRET } : {}),
        },
      })
      computeWoken = resp.ok
    }
  }

  return {
    webhooksDelivered: hookRes.delivered,
    webhooksFailed: hookRes.failed,
    expiredUploads,
    prunedSessions,
    computeWoken,
    pendingHeavyJobs,
  }
}
