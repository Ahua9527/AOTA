import { signedR2Fetch } from './crypto.ts'
import { buildCleanupTaskInsertStmts, deleteR2Keys, resolvePublicDomains, resolveR2Creds } from './edge_public.ts'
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
const ABORT_TIMEOUT_MS = 10_000

async function runBounded<T>(items: T[], concurrency: number, fn: (item: T) => Promise<void>): Promise<void> {
  if (items.length === 0) return
  let idx = 0
  const workers = Array.from({ length: Math.min(concurrency, items.length) }, async () => {
    while (true) {
      const cur = idx++
      if (cur >= items.length) break
      try {
        await fn(items[cur])
      } catch {
        // Isolate per-item errors so no worker rejects or blocks sibling items.
      }
    }
  })
  await Promise.allSettled(workers)
}

export async function runCron(
  env: Env,
  nowMs = Date.now(),
  options: { abortTimeoutMs?: number; webhookTimeoutMs?: number } = {},
): Promise<CronSummary> {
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
  const hookRes = await deliverPendingWebhooks(
    env.DB,
    domains.primary,
    domains.downloadBase,
    nowMs,
    options.webhookTimeoutMs,
  )

  const staleUploads = (staleRes?.results ?? []) as Array<{ id: string; object_key: string; multipart_id: string }>
  const cleanupTasks = (cleanupRes?.results ?? []) as Array<{ object_key: string; s3_endpoint: string; s3_bucket: string }>

  // Bounded concurrent multipart aborts for expired uploads with per-request timeout.
  const abortTimeoutMs = options.abortTimeoutMs ?? ABORT_TIMEOUT_MS
  if (r2Creds) {
    const toAbort = staleUploads.filter((s) => Boolean(s.multipart_id && s.object_key))
    await runBounded(toAbort, ABORT_CONCURRENCY, async (s) => {
      const controller = new AbortController()
      const timer = abortTimeoutMs > 0 ? setTimeout(() => controller.abort(), abortTimeoutMs) : undefined
      try {
        const resp = await signedR2Fetch(r2Creds, 'DELETE', s.object_key, {
          query: { uploadId: s.multipart_id },
          signal: controller.signal,
        })
        await resp.body?.cancel().catch(() => {})
      } finally {
        if (timer !== undefined) clearTimeout(timer)
      }
    })
  }

  // Batch R2 object deletion for both expired uploads and pending cleanup tasks.
  // Track failed keys so failed object_cleanup_tasks stay queued for retry and failed
  // expired-upload objects are enqueued into object_cleanup_tasks rather than orphaned.
  const keysToDelete: string[] = []
  for (const s of staleUploads) {
    if (s.object_key) keysToDelete.push(s.object_key)
  }
  for (const task of cleanupTasks) {
    if (task.object_key) keysToDelete.push(task.object_key)
  }
  const { failed } = keysToDelete.length > 0 ? await deleteR2Keys(env.BUCKET, keysToDelete) : { failed: [] }
  const failedSet = new Set(failed)

  // Collapse status updates, succeeded cleanup deletions, and failed-upload re-queues into 1 D1 batch RTT.
  const writeStmts: D1PreparedStatement[] = []
  const nowISO = new Date(nowMs).toISOString()
  if (staleUploads.length > 0) {
    const ph = staleUploads.map(() => '?').join(',')
    writeStmts.push(
      env.DB.prepare(
        `UPDATE upload_sessions SET status = 'failed', error_status = 410, error_code = 'UPLOAD_EXPIRED', error_message = 'the upload was not completed in time', updated_at = ? WHERE id IN (${ph})`,
      ).bind(nowISO, ...staleUploads.map((s) => s.id)),
    )
    const failedExpiredKeys = staleUploads.map((s) => s.object_key).filter((k) => Boolean(k && failedSet.has(k)))
    if (failedExpiredKeys.length > 0) {
      writeStmts.push(...buildCleanupTaskInsertStmts(env, failedExpiredKeys, settings, nowISO))
    }
  }
  let cleanedObjects = 0
  for (const task of cleanupTasks) {
    if (task.object_key && failedSet.has(task.object_key)) continue
    writeStmts.push(
      env.DB.prepare('DELETE FROM object_cleanup_tasks WHERE object_key = ? AND s3_endpoint = ? AND s3_bucket = ?').bind(
        task.object_key,
        task.s3_endpoint,
        task.s3_bucket,
      ),
    )
    cleanedObjects++
  }
  if (writeStmts.length > 0) {
    await env.DB.batch(writeStmts)
  }

  const prunedSessions = Number(pruneRes?.meta?.changes ?? 0)

  return {
    webhooksDelivered: hookRes.delivered,
    webhooksFailed: hookRes.failed,
    expiredUploads: staleUploads.length,
    cleanedObjects,
    prunedSessions,
  }
}
