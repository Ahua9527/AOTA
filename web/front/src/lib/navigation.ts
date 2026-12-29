import type { Platform } from '../types.ts'

export interface RouteQuery {
  releaseParam: string
  reqPlatform: Platform | null
  shareToken: string
}

export const platformFromQuery = (v: string | null): Platform | null =>
  v === 'ios' || v === 'android' || v === 'macos' || v === 'windows' || v === 'linux' ? v : null

export function readRouteQuery(search: string = window.location.search): RouteQuery {
  const params = new URLSearchParams(search)
  return {
    releaseParam: params.get('r') || '',
    reqPlatform: platformFromQuery(params.get('platform')),
    shareToken: params.get('s') || '',
  }
}

export function buildRouteUrl(
  overrides: Record<string, string | null> = {},
  full = false,
  baseHref: string = window.location.href,
): string {
  const url = new URL(baseHref)
  url.searchParams.delete('udid_bound')
  url.searchParams.delete('variant')
  url.searchParams.delete('udid_claim')
  for (const [k, v] of Object.entries(overrides)) {
    if (!v) url.searchParams.delete(k)
    else url.searchParams.set(k, v)
  }
  return full ? url.toString() : `${url.pathname}${url.search}`
}
