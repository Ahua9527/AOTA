import { signedR2Fetch } from './crypto.ts'
import { deleteR2Keys, resolvePublicDomains, resolveR2Creds } from './edge_public.ts'
import type { D1PreparedStatement, Env, SystemSettingsRow } from './env.ts'
import { deliverPendingWebhooks } from './webhooks.ts'

export interface CronSummary {
  webhooksDelivered: number
  webhooksFailed: number
  expiredUploads: number
  cleanedObjects: number
  prunedSessions: number
}

const ABORT_CONCURRENCY = 10

async function runBounded<T>(items: T[], concurrency: number, fn: (item: T) => Promise<void>): Promise<void> {
  if (items.length === 0) return
  let idx = 0
  const workers = Array.from({ length: Math.min(concurrency, items.length) }, async () => {
    while (true) {
      const cur = idx++
      if (cur >= items.length) break
      await fn(items[cur])
    }
  })
  await Promise.all(workers)
}

export async function runCron(env: Env, nowMs = Date.now()): Promise<CronSummary> {
  const staleCutoff = new Date(nowMs - 24 * 60 * 60 * 1000).toISOString()
  const pruneCutoff = new Date(nowMs - 7 * 24 * 60 * 60 * 1000).toISOString()

  // Collapse initial reads + finished-session pruning into 1 D1 RTT.
  const [settingsRes, staleRes, cleanupRes, pruneRes] = await env.DB.batch([
    env.DB.prepare('SELECT * FROM system_settings WHERE id = ? LIMIT 1').bind('default'),
    env.DB.prepare(
      "SELECT id, object_key, multipart_id FROM upload_sessions WHERE status = 'uploading' AND created_at < ? LIMIT 50",
    ).bind(staleCutoff),
    env.DB.prepare('SELECT object_key, s3_endpoint, s3_bucket FROM object_cleanup_tasks LIMIT 50'),
    env.DB.prepare("DELETE FROM upload_sessions WHERE status IN ('done', 'failed') AND updated_at < ?").bind(pruneCutoff),
  ])

  const settings = (settingsRes?.results?.[0] as SystemSettingsRow | undefined) ?? null
  const domains = resolvePublicDomains(env, settings)
  const r2Creds = resolveR2Creds(env, settings)
  const hookRes = await deliverPendingWebhooks(env.DB, domains.primary, domains.downloadBase, nowMs)

  const staleUploads = (staleRes?.results ?? []) as Array<{ id: string; object_key: string; multipart_id: string }>
  const cleanupTasks = (cleanupRes?.results ?? []) as Array<{ object_key: string; s3_endpoint: string; s3_bucket: string }>

  // Bounded concurrent multipart aborts for expired uploads.
  if (r2Creds) {
    const toAbort = staleUploads.filter((s) => Boolean(s.multipart_id && s.object_key))
    await runBounded(toAbort, ABORT_CONCURRENCY, async (s) => {
      await signedR2Fetch(r2Creds, 'DELETE', s.object_key, { query: { uploadId: s.multipart_id } }).catch(() => {})
    })
  }

  // Batch R2 object deletion for both expired uploads and pending cleanup tasks.
  const keysToDelete: string[] = []
  for (const s of staleUploads) {
    if (s.object_key) keysToDelete.push(s.object_key)
  }
  for (const task of cleanupTasks) {
    if (task.object_key) keysToDelete.push(task.object_key)
  }
  if (keysToDelete.length > 0) {
    await deleteR2Keys(env.BUCKET, keysToDelete)
  }

  // Collapse all status updates and cleanup task deletions into 1 D1 batch RTT (<= 51 params/stmt).
  const writeStmts: D1PreparedStatement[] = []
  const nowISO = new Date(nowMs).toISOString()
  if (staleUploads.length > 0) {
    const ph = staleUploads.map(() => '?').join(',')
    writeStmts.push(
      env.DB.prepare(
        `UPDATE upload_sessions SET status = 'failed', error_status = 410, error_code = 'UPLOAD_EXPIRED', error_message = 'the upload was not completed in time', updated_at = ? WHERE id IN (${ph})`,
      ).bind(nowISO, ...staleUploads.map((s) => s.id)),
    )
  }
  for (const task of cleanupTasks) {
    writeStmts.push(
      env.DB.prepare('DELETE FROM object_cleanup_tasks WHERE object_key = ? AND s3_endpoint = ? AND s3_bucket = ?').bind(
        task.object_key,
        task.s3_endpoint,
        task.s3_bucket,
      ),
    )
  }
  if (writeStmts.length > 0) {
    // 1 UPDATE + up to 50 DELETEs = at most 51 statements in a single atomic batch.
    await env.DB.batch(writeStmts)
  }

  const prunedSessions = Number(pruneRes?.meta?.changes ?? 0)

  return {
    webhooksDelivered: hookRes.delivered,
    webhooksFailed: hookRes.failed,
    expiredUploads: staleUploads.length,
    cleanedObjects: cleanupTasks.length,
    prunedSessions,
  }
}
