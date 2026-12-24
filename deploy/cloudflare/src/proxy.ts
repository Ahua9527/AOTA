import { signBridgeRequest } from './crypto.ts'
import { clientIP, errResponse, requestScheme, type Env, type ExecutionContext } from './env.ts'

export async function dispatchServerlessJobFromEdge(
  env: Env,
  kind: string,
  id: string,
): Promise<void> {
  const origin = (env.COMPUTE_ORIGIN || '').trim().replace(/\/+$/, '')
  if (!origin || !env.SERVERLESS_SECRET) return
  const jobPath = id ? `/internal/serverless/jobs/${kind}/${id}` : `/internal/serverless/jobs/${kind}`
  const body = new Uint8Array(0)
  const ts = String(Math.floor(Date.now() / 1000))
  const sig = await signBridgeRequest(env.SERVERLESS_SECRET, ts, 'POST', jobPath, body)
  try {
    await fetch(`${origin}${jobPath}`, {
      method: 'POST',
      headers: {
        'X-AOTA-Serverless-Timestamp': ts,
        'X-AOTA-Serverless-Signature': sig,
        ...(env.EDGE_SECRET ? { 'X-AOTA-Edge-Secret': env.EDGE_SECRET } : {}),
      },
    })
  } catch {
    // best-effort async wake; cron retries
  }
}

export async function proxyToCompute(
  req: Request,
  env: Env,
  ctx: ExecutionContext,
  url: URL,
): Promise<Response> {
  const origin = (env.COMPUTE_ORIGIN || '').trim().replace(/\/+$/, '')
  if (!origin) {
    return errResponse(
      501,
      'COMPUTE_BACKEND_REQUIRED',
      'This endpoint requires the native Go compute backend (set COMPUTE_ORIGIN to a Cloud Run or VPS instance).',
    )
  }
  const target = new URL(`${url.pathname}${url.search}`, origin)
  const headers = new Headers(req.headers)
  headers.set('X-Forwarded-Host', url.host)
  headers.set('X-Forwarded-Proto', requestScheme(req))
  const ip = clientIP(req)
  if (ip) headers.set('X-Forwarded-For', ip)
  headers.delete('X-AOTA-Edge-Secret')
  headers.delete('X-AOTA-Serverless-Secret')
  headers.delete('X-AOTA-Serverless-Signature')
  headers.delete('X-AOTA-Serverless-Timestamp')
  if (env.EDGE_SECRET) headers.set('X-AOTA-Edge-Secret', env.EDGE_SECRET)
  headers.delete('Host')

  const upstream = await fetch(target.toString(), {
    method: req.method,
    headers,
    body: req.method === 'GET' || req.method === 'HEAD' ? undefined : req.body,
    redirect: 'manual',
  })

  const outHeaders = new Headers(upstream.headers)
  const asyncJobs = outHeaders.get('X-AOTA-Async-Job')
  if (asyncJobs) {
    outHeaders.delete('X-AOTA-Async-Job')
    for (const raw of asyncJobs.split(',')) {
      const idx = raw.indexOf(':')
      if (idx <= 0) continue
      const kind = raw.slice(0, idx).trim()
      const id = raw.slice(idx + 1).trim()
      if ((kind === 'upload' || kind === 'resign') && id) {
        ctx.waitUntil(dispatchServerlessJobFromEdge(env, kind, id))
      }
    }
  }
  return new Response(upstream.body, {
    status: upstream.status,
    statusText: upstream.statusText,
    headers: outHeaders,
  })
}
