import { base64Decode, base64Encode, verifyBridgeRequest } from './crypto.ts'
import type { D1Database, Env } from './env.ts'

interface BridgeQueryBody {
  sql?: string
  params?: unknown[]
  mode?: 'query' | 'exec'
}

interface BridgeBatchBody {
  statements?: Array<{ sql: string; params?: unknown[] }>
}

const SELECT_STAR_RE = /^\s*SELECT\s+\*\s+FROM\s+[`"\[]?([A-Za-z0-9_]+)[`"\]]?(?:\s|$)/i

function jsonReply(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json; charset=utf-8', 'Cache-Control': 'no-store' },
  })
}

function decodeParam(raw: unknown): unknown {
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    const obj = raw as { t?: unknown; v?: unknown }
    if (obj.t === 'blob' && typeof obj.v === 'string') {
      return base64Decode(obj.v)
    }
  }
  return raw
}

function encodeCell(val: unknown): unknown {
  if (val instanceof Uint8Array) {
    return { t: 'blob', v: base64Encode(val) }
  }
  if (val instanceof ArrayBuffer) {
    return { t: 'blob', v: base64Encode(new Uint8Array(val)) }
  }
  if (Array.isArray(val) && val.every((x) => typeof x === 'number' && Number.isInteger(x) && x >= 0 && x <= 255)) {
    return { t: 'blob', v: base64Encode(new Uint8Array(val)) }
  }
  return val
}

async function execOne(
  db: D1Database,
  sqlText: string,
  params: unknown[],
  mode: 'query' | 'exec',
): Promise<{ columns: string[]; rows: unknown[][]; meta: { changes: number; last_row_id: number } }> {
  const bound = params.map(decodeParam)
  const stmt = bound.length > 0 ? db.prepare(sqlText).bind(...bound) : db.prepare(sqlText)
  if (mode === 'exec' && !/\bRETURNING\b/i.test(sqlText)) {
    const res = await stmt.run()
    return {
      columns: [],
      rows: [],
      meta: {
        changes: Number(res.meta?.changes ?? 0),
        last_row_id: Number(res.meta?.last_row_id ?? 0),
      },
    }
  }
  const res = await stmt.all<Record<string, unknown>>()
  const results = res.results ?? []
  let columns: string[] = []
  let rows: unknown[][] = []
  if (results.length > 0) {
    columns = Object.keys(results[0])
    rows = results.map((obj) => columns.map((col) => encodeCell(obj[col])))
  } else {
    const match = sqlText.match(SELECT_STAR_RE)
    if (match) {
      const info = await db.prepare(`PRAGMA table_info("${match[1]}")`).all<{ name?: string }>()
      columns = (info.results ?? []).map((r) => String(r.name ?? '')).filter(Boolean)
    }
  }
  return {
    columns,
    rows,
    meta: {
      changes: Number(res.meta?.changes ?? 0),
      last_row_id: Number(res.meta?.last_row_id ?? 0),
    },
  }
}

export async function handleD1Bridge(req: Request, env: Env, pathname: string): Promise<Response> {
  if (req.method !== 'POST') {
    return jsonReply({ ok: false, error: 'method not allowed' }, 405)
  }
  const rawBytes = new Uint8Array(await req.arrayBuffer())
  const valid = await verifyBridgeRequest(
    env.D1_PROXY_SECRET,
    req.headers.get('X-AOTA-D1-Timestamp'),
    req.headers.get('X-AOTA-D1-Signature'),
    req.method,
    pathname,
    rawBytes,
  )
  if (!valid) {
    return jsonReply({ ok: false, error: 'unauthorized' }, 401)
  }
  const text = new TextDecoder().decode(rawBytes)
  try {
    if (pathname === '/_internal/d1/query') {
      const body = JSON.parse(text) as BridgeQueryBody
      if (!body.sql || typeof body.sql !== 'string') {
        return jsonReply({ ok: false, error: 'missing sql' }, 400)
      }
      const mode = body.mode === 'exec' ? 'exec' : 'query'
      const result = await execOne(env.DB, body.sql, Array.isArray(body.params) ? body.params : [], mode)
      return jsonReply({ ok: true, ...result })
    }
    if (pathname === '/_internal/d1/batch') {
      const body = JSON.parse(text) as BridgeBatchBody
      if (!Array.isArray(body.statements) || body.statements.length === 0) {
        return jsonReply({ ok: false, error: 'missing statements' }, 400)
      }
      const stmts = body.statements.map((s) => {
        const bound = (Array.isArray(s.params) ? s.params : []).map(decodeParam)
        return bound.length > 0 ? env.DB.prepare(s.sql).bind(...bound) : env.DB.prepare(s.sql)
      })
      const batchRes = await env.DB.batch<Record<string, unknown>>(stmts)
      const results = batchRes.map((res) => {
        const rowsObj = res.results ?? []
        const columns = rowsObj.length > 0 ? Object.keys(rowsObj[0]) : []
        const rows = rowsObj.map((obj) => columns.map((c) => encodeCell(obj[c])))
        return {
          columns,
          rows,
          meta: {
            changes: Number(res.meta?.changes ?? 0),
            last_row_id: Number(res.meta?.last_row_id ?? 0),
          },
        }
      })
      return jsonReply({ ok: true, results })
    }
    return jsonReply({ ok: false, error: 'not found' }, 404)
  } catch (err) {
    const message = err instanceof Error ? err.message : 'd1 bridge error'
    return jsonReply({ ok: false, error: message }, 400)
  }
}
