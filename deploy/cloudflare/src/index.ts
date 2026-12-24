import { runCron } from './cron.ts'
import { handlePublicRoute } from './edge_public.ts'
import { handleStandaloneRoute } from './edge_standalone.ts'
import type { Env, ExecutionContext, ScheduledEvent } from './env.ts'

export default {
  async fetch(req: Request, env: Env, ctx: ExecutionContext): Promise<Response> {
    const url = new URL(req.url)

    // Hot public routes served directly from Cloudflare edge + D1 + R2.
    const edgeResp = await handlePublicRoute(req, env, ctx, url)
    if (edgeResp) return edgeResp

    // Serve remaining workflows directly on Cloudflare Workers + D1 + R2.
    return handleStandaloneRoute(req, env, url)
  },

  async scheduled(_event: ScheduledEvent, env: Env, ctx: ExecutionContext): Promise<void> {
    ctx.waitUntil(runCron(env))
  },
}
