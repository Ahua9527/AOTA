import { runCron } from './cron.ts'
import { handleD1Bridge } from './d1_bridge.ts'
import { handlePublicRoute } from './edge_public.ts'
import { handleStandaloneRoute } from './edge_standalone.ts'
import type { Env, ExecutionContext, ScheduledEvent } from './env.ts'
import { proxyToCompute } from './proxy.ts'

export default {
  async fetch(req: Request, env: Env, ctx: ExecutionContext): Promise<Response> {
    const url = new URL(req.url)

    // Internal HMAC-authenticated D1 SQL bridge for Cloud Run / Go backend.
    if (url.pathname.startsWith('/_internal/d1/')) {
      return handleD1Bridge(req, env, url.pathname)
    }

    // Never expose internal serverless endpoints through the public edge domain.
    if (url.pathname.startsWith('/internal/serverless/')) {
      return new Response('not found', { status: 404 })
    }

    // Hot public routes served directly from Cloudflare edge + D1 + R2.
    const edgeResp = await handlePublicRoute(req, env, ctx, url)
    if (edgeResp) return edgeResp

    // Hybrid mode (Tier 1): proxy dynamic/admin/signing/MCP routes to Cloud Run.
    if ((env.COMPUTE_ORIGIN || '').trim()) {
      return proxyToCompute(req, env, ctx, url)
    }

    // Standalone mode (Tier 2): serve supported workflows purely on Cloudflare.
    return handleStandaloneRoute(req, env, url)
  },

  async scheduled(_event: ScheduledEvent, env: Env, ctx: ExecutionContext): Promise<void> {
    ctx.waitUntil(runCron(env))
  },
}
