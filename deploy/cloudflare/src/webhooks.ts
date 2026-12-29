import { base64Encode, hmacSha256Bytes, hmacSha256Hex } from './crypto.ts'
import type { D1Database } from './env.ts'

export interface WebhookEndpoint {
  kind: 'dingtalk' | 'json'
  url: string
  secret: string
}

export interface WebhookReleaseItem {
  id: string
  variant_id: string
  platform: string
  arch?: string
  version: string
  build: number
  channel?: string
  changelog: string
  size_bytes: number
  sha256: string
  created_at: string
  page_url: string
  download_url: string
}

export interface WebhookDeviceItem {
  id: string
  udid?: string
  name: string
  model: string
  os_version: string
  admin_url?: string
}

export interface WebhookPayload {
  event: string
  product: { id: string; slug: string; name: string; url: string }
  releases: WebhookReleaseItem[]
  device?: WebhookDeviceItem
  devices?: WebhookDeviceItem[]
}

const PLATFORM_NAMES: Record<string, string> = {
  ios: 'iOS',
  android: 'Android',
  macos: 'macOS',
  windows: 'Windows',
  linux: 'Linux',
}

function dingTalkExternalURL(link: string): string {
  return `dingtalk://dingtalkclient/page/link?url=${encodeURIComponent(link)}&pc_slide=false`
}

function renderDingTalkCard(pl: WebhookPayload): Record<string, unknown> {
  if (pl.device) {
    const title = pl.event === 'test' ? `[测试] ${pl.product.name} 有新设备待登记` : `${pl.product.name} 新设备通知`
    const lines = [
      `#### ${title}`,
      '',
      `- 应用：${pl.product.name}`,
      `- 设备：${pl.device.name || pl.device.model || pl.device.id}`,
    ]
    if (pl.device.os_version) lines.push(`- 系统：iOS ${pl.device.os_version}`)
    if (pl.device.udid) lines.push(`- UDID：\`${pl.device.udid}\``)
    if (pl.device.admin_url) {
      return {
        msgtype: 'actionCard',
        actionCard: {
          title,
          text: lines.join('\n') + `\n\n[去登记](${pl.device.admin_url})`,
          btnOrientation: '1',
          btns: [{ title: '去登记', actionURL: dingTalkExternalURL(pl.device.admin_url) }],
        },
      }
    }
    return { msgtype: 'markdown', markdown: { title, text: lines.join('\n') } }
  }

  let title = `${pl.product.name} 新版本`
  if (pl.releases.length > 0) title += ` ${pl.releases[pl.releases.length - 1].version}`
  if (pl.event === 'test') title = `[测试] ${title}`

  const lines = [`#### ${title}`, '']
  const btns: Array<{ title: string; actionURL: string }> = []
  if (pl.releases.length === 0) {
    lines.push('这是一条测试消息，产品还没有已上架的版本。')
  }
  for (const r of pl.releases) {
    const label = PLATFORM_NAMES[r.platform] || r.platform
    const ver = r.build > 0 ? `${r.version} (${r.build})` : r.version
    const isMobile = r.platform === 'ios' || r.platform === 'android'
    const action = isMobile ? '安装' : '下载'
    const link = isMobile ? r.page_url : r.download_url
    lines.push(`- **${label}** ${ver} · [${action}](${link})`)
    btns.push({ title: `${label} ${action}`, actionURL: dingTalkExternalURL(link) })
  }
  btns.push({ title: '打开安装页', actionURL: dingTalkExternalURL(pl.product.url) })
  return {
    msgtype: 'actionCard',
    actionCard: {
      title,
      text: lines.join('\n'),
      btnOrientation: btns.length <= 2 ? '1' : '0',
      btns,
    },
  }
}

const WEBHOOK_TIMEOUT_MS = 10_000
const WEBHOOK_CONCURRENCY = 10
const D1_BATCH_CHUNK = 50

export async function sendWebhook(
  ep: WebhookEndpoint,
  payload: WebhookPayload,
  timeoutMs = WEBHOOK_TIMEOUT_MS,
): Promise<void> {
  let targetUrl = ep.url
  let bodyStr: string
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    'User-Agent': 'AOTA-Webhook',
  }
  if (ep.kind === 'dingtalk') {
    bodyStr = JSON.stringify(renderDingTalkCard(payload))
    if (ep.secret) {
      const ts = String(Date.now())
      const sig = base64Encode(await hmacSha256Bytes(ep.secret, `${ts}\n${ep.secret}`))
      const u = new URL(ep.url)
      u.searchParams.set('timestamp', ts)
      u.searchParams.set('sign', sig)
      targetUrl = u.toString()
    }
  } else {
    bodyStr = JSON.stringify(payload)
    headers['X-AOTA-Event'] = payload.event
    if (ep.secret) {
      headers['X-AOTA-Signature'] = `sha256=${await hmacSha256Hex(ep.secret, bodyStr)}`
    }
  }

  const controller = new AbortController()
  const timer = timeoutMs > 0 ? setTimeout(() => controller.abort(), timeoutMs) : undefined
  try {
    const resp = await fetch(targetUrl, {
      method: 'POST',
      headers,
      body: bodyStr,
      redirect: 'manual',
      signal: controller.signal,
    })
    if (resp.status < 200 || resp.status >= 300) {
      await resp.body?.cancel().catch(() => {})
      throw new Error(`endpoint returned HTTP ${resp.status}`)
    }
    if (ep.kind === 'dingtalk') {
      const res = (await resp.json()) as { errcode?: number; errmsg?: string }
      if (res.errcode && res.errcode !== 0) {
        throw new Error(`DingTalk error ${res.errcode}: ${res.errmsg ?? ''}`)
      }
    } else {
      await resp.body?.cancel().catch(() => {})
    }
  } finally {
    if (timer !== undefined) clearTimeout(timer)
  }
}

const WEBHOOK_QUIET_MS = 2 * 60 * 1000

interface PendingWebhookRow {
  product_id: string
  kind: string
  url: string
  secret: string
  notified_at: string
  product_slug: string
  product_name: string
  product_published: number
  product_access_mode: string
  variant_platform: string
  variant_arch: string
  variant_published: number
  release_id: string
  variant_id: string
  version: string
  build: number
  channel: string
  changelog: string
  size_bytes: number
  sha256: string
  created_at: string
}

async function runBounded<T>(items: T[], concurrency: number, worker: (item: T) => Promise<void>): Promise<void> {
  if (items.length === 0) return
  let nextIdx = 0
  const workers = Array.from({ length: Math.min(concurrency, items.length) }, async () => {
    while (true) {
      const idx = nextIdx++
      if (idx >= items.length) break
      try {
        await worker(items[idx])
      } catch {
        // Isolate per-item errors so Promise.allSettled never observes unhandled rejections.
      }
    }
  })
  await Promise.allSettled(workers)
}

export async function deliverPendingWebhooks(
  db: D1Database,
  primaryDomain: string,
  downloadBase: string,
  nowMs = Date.now(),
  webhookTimeoutMs = WEBHOOK_TIMEOUT_MS,
): Promise<{ delivered: number; failed: number }> {
  // Single-query fast idle gate using idx_releases_created_at (returns null when no webhook has new releases).
  const gate = await db
    .prepare(
      "SELECT (SELECT MIN(COALESCE(notified_at, '')) FROM product_webhooks) AS min_notified FROM releases WHERE created_at > (SELECT MIN(COALESCE(notified_at, '')) FROM product_webhooks) LIMIT 1",
    )
    .first<{ min_notified: string | null }>()
  if (!gate || gate.min_notified === null) {
    return { delivered: 0, failed: 0 }
  }

  // Active path: start from releases via idx_releases_created_at and CROSS JOIN upward by PK.
  const candRes = await db
    .prepare(
      `SELECT
        pw.product_id, pw.kind, pw.url, pw.secret, pw.notified_at,
        p.slug AS product_slug, p.name AS product_name, p.published AS product_published, p.access_mode AS product_access_mode,
        v.platform AS variant_platform, v.arch AS variant_arch, v.published AS variant_published,
        r.id AS release_id, r.variant_id, r.version, r.build, r.channel, r.changelog, r.size_bytes, r.sha256, r.created_at
      FROM releases r
      CROSS JOIN variants v ON v.id = r.variant_id
      CROSS JOIN products p ON p.id = v.product_id
      CROSS JOIN product_webhooks pw ON pw.product_id = p.id
      WHERE r.created_at > ?
        AND r.created_at > COALESCE(pw.notified_at, '')
      ORDER BY pw.product_id ASC, r.created_at ASC`,
    )
    .bind(gate.min_notified)
    .all<PendingWebhookRow>()

  const rows = candRes.results ?? []
  if (rows.length === 0) return { delivered: 0, failed: 0 }

  const byProduct = new Map<string, PendingWebhookRow[]>()
  for (const row of rows) {
    const list = byProduct.get(row.product_id)
    if (list) list.push(row)
    else byProduct.set(row.product_id, [row])
  }

  const cursorUpdates: Array<{ productID: string; cursor: string }> = []
  const deliveryTasks: Array<{ productID: string; cursor: string; ep: WebhookEndpoint; payload: WebhookPayload }> = []

  for (const [productID, group] of byProduct.entries()) {
    const newest = group[group.length - 1]
    const newestMs = Date.parse(newest.created_at)
    if (!Number.isFinite(newestMs) || nowMs - newestMs < WEBHOOK_QUIET_MS) continue

    const cursor = newest.created_at
    const isPublic = !newest.product_access_mode || newest.product_access_mode === 'public'
    const key = newest.product_slug || productID
    const visible = group.filter((r) => Boolean(r.product_published) && Boolean(r.variant_published))
    if (visible.length === 0) {
      cursorUpdates.push({ productID, cursor })
      continue
    }

    const payload: WebhookPayload = {
      event: 'release.published',
      product: { id: productID, slug: newest.product_slug, name: newest.product_name, url: `${primaryDomain}/products/${key}` },
      releases: visible.map((r) => {
        const pageURL = `${primaryDomain}/products/${key}?r=${r.release_id}&variant=${r.variant_id}`
        return {
          id: r.release_id,
          variant_id: r.variant_id,
          platform: r.variant_platform,
          arch: r.variant_arch || undefined,
          version: r.version,
          build: r.build,
          channel: r.channel || undefined,
          changelog: (r.changelog || '').trim(),
          size_bytes: r.size_bytes,
          sha256: r.sha256,
          created_at: r.created_at,
          page_url: pageURL,
          download_url: isPublic ? `${downloadBase}/d/${r.release_id}` : pageURL,
        }
      }),
    }
    deliveryTasks.push({
      productID,
      cursor,
      ep: { kind: newest.kind === 'dingtalk' ? 'dingtalk' : 'json', url: newest.url, secret: newest.secret || '' },
      payload,
    })
  }

  let delivered = 0
  let failed = 0
  await runBounded(deliveryTasks, WEBHOOK_CONCURRENCY, async (task) => {
    try {
      await sendWebhook(task.ep, task.payload, webhookTimeoutMs)
      delivered++
      cursorUpdates.push({ productID: task.productID, cursor: task.cursor })
    } catch {
      failed++
    }
  })

  for (let i = 0; i < cursorUpdates.length; i += D1_BATCH_CHUNK) {
    const chunk = cursorUpdates.slice(i, i + D1_BATCH_CHUNK)
    await db.batch(
      chunk.map((u) =>
        db.prepare('UPDATE product_webhooks SET notified_at = ? WHERE product_id = ?').bind(u.cursor, u.productID),
      ),
    )
  }

  return { delivered, failed }
}
