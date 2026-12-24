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

export async function sendWebhook(ep: WebhookEndpoint, payload: WebhookPayload): Promise<void> {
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

  const resp = await fetch(targetUrl, {
    method: 'POST',
    headers,
    body: bodyStr,
    redirect: 'manual',
  })
  if (resp.status < 200 || resp.status >= 300) {
    throw new Error(`endpoint returned HTTP ${resp.status}`)
  }
  if (ep.kind === 'dingtalk') {
    const res = (await resp.json()) as { errcode?: number; errmsg?: string }
    if (res.errcode && res.errcode !== 0) {
      throw new Error(`DingTalk error ${res.errcode}: ${res.errmsg ?? ''}`)
    }
  }
}

const WEBHOOK_QUIET_MS = 2 * 60 * 1000

export async function deliverPendingWebhooks(
  db: D1Database,
  primaryDomain: string,
  downloadBase: string,
  nowMs = Date.now(),
): Promise<{ delivered: number; failed: number }> {
  const hookRes = await db
    .prepare('SELECT product_id, kind, url, secret, notified_at FROM product_webhooks')
    .all<{ product_id: string; kind: string; url: string; secret: string; notified_at: string }>()
  const hooks = hookRes.results ?? []
  let delivered = 0
  let failed = 0
  for (const h of hooks) {
    try {
      const prod = await db
        .prepare('SELECT id, slug, name, published, access_mode FROM products WHERE id = ?')
        .bind(h.product_id)
        .first<{ id: string; slug: string; name: string; published: number; access_mode: string }>()
      if (!prod) continue
      const varRes = await db
        .prepare('SELECT id, platform, arch, published FROM variants WHERE product_id = ?')
        .bind(prod.id)
        .all<{ id: string; platform: string; arch: string; published: number }>()
      const variants = varRes.results ?? []
      if (variants.length === 0) continue
      const varMap = new Map(variants.map((v) => [v.id, v]))
      const placeholders = variants.map(() => '?').join(',')
      const relRes = await db
        .prepare(
          `SELECT id, variant_id, version, build, channel, changelog, size_bytes, sha256, created_at FROM releases WHERE variant_id IN (${placeholders}) AND created_at > ? ORDER BY created_at ASC`,
        )
        .bind(...variants.map((v) => v.id), h.notified_at || '')
        .all<{
          id: string
          variant_id: string
          version: string
          build: number
          channel: string
          changelog: string
          size_bytes: number
          sha256: string
          created_at: string
        }>()
      const rels = relRes.results ?? []
      if (rels.length === 0) continue
      const newestMs = Date.parse(rels[rels.length - 1].created_at)
      if (!Number.isFinite(newestMs) || nowMs - newestMs < WEBHOOK_QUIET_MS) continue

      const cursor = rels[rels.length - 1].created_at
      const isPublic = !prod.access_mode || prod.access_mode === 'public'
      const key = prod.slug || prod.id
      const visible = rels.filter((r) => Boolean(prod.published) && Boolean(varMap.get(r.variant_id)?.published))
      if (visible.length > 0) {
        const payload: WebhookPayload = {
          event: 'release.published',
          product: { id: prod.id, slug: prod.slug, name: prod.name, url: `${primaryDomain}/products/${key}` },
          releases: visible.map((r) => {
            const v = varMap.get(r.variant_id)!
            const pageURL = `${primaryDomain}/products/${key}?r=${r.id}&variant=${r.variant_id}`
            return {
              id: r.id,
              variant_id: r.variant_id,
              platform: v.platform,
              arch: v.arch || undefined,
              version: r.version,
              build: r.build,
              channel: r.channel || undefined,
              changelog: (r.changelog || '').trim(),
              size_bytes: r.size_bytes,
              sha256: r.sha256,
              created_at: r.created_at,
              page_url: pageURL,
              download_url: isPublic ? `${downloadBase}/d/${r.id}` : pageURL,
            }
          }),
        }
        await sendWebhook(
          { kind: h.kind === 'dingtalk' ? 'dingtalk' : 'json', url: h.url, secret: h.secret || '' },
          payload,
        )
        delivered++
      }
      await db
        .prepare('UPDATE product_webhooks SET notified_at = ? WHERE product_id = ?')
        .bind(cursor, h.product_id)
        .run()
    } catch {
      failed++
    }
  }
  return { delivered, failed }
}
