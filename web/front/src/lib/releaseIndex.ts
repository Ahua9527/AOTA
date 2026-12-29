import type { ReleaseItem, VariantItem } from '../types.ts'

export interface VariantReleaseIndex {
  byId: Map<string, ReleaseItem>
  byVerBuild: Map<string, ReleaseItem>
  byVer: Map<string, ReleaseItem>
}

export const groupKey = (r: ReleaseItem): string => (r.version && r.build ? `${r.version}:${r.build}` : r.id)

/**
 * Pre-indexes every variant's releases into O(1) lookup maps so DesktopPage avoids
 * repeated 3x linear scans across all variants and releases on every render.
 */
export function buildReleaseIndex(variants: readonly VariantItem[]): Map<string, VariantReleaseIndex> {
  const index = new Map<string, VariantReleaseIndex>()
  for (const v of variants) {
    const byId = new Map<string, ReleaseItem>()
    const byVerBuild = new Map<string, ReleaseItem>()
    const byVer = new Map<string, ReleaseItem>()
    for (const r of v.releases) {
      if (!byId.has(r.id)) byId.set(r.id, r)
      if (r.version) {
        const vbKey = `${r.version}\0${r.build ?? ''}`
        if (!byVerBuild.has(vbKey)) byVerBuild.set(vbKey, r)
        if (!byVer.has(r.version)) byVer.set(r.version, r)
      }
    }
    index.set(v.id, { byId, byVerBuild, byVer })
  }
  return index
}

export function findReleaseById(index: Map<string, VariantReleaseIndex>, releaseID: string): ReleaseItem | null {
  if (!releaseID) return null
  for (const entry of index.values()) {
    const hit = entry.byId.get(releaseID)
    if (hit) return hit
  }
  return null
}

export function selectedReleaseFromIndex(
  index: Map<string, VariantReleaseIndex>,
  v: VariantItem,
  sel: ReleaseItem | null,
): ReleaseItem | null {
  const entry = index.get(v.id)
  if (sel && entry) {
    const byId = entry.byId.get(sel.id)
    if (byId) return byId
    if (sel.version) {
      const byV = entry.byVer.get(sel.version)
      if (byV) {
        if (byV.build === sel.build) return byV
        return entry.byVerBuild.get(`${sel.version}\0${sel.build ?? ''}`) || byV
      }
    }
  }
  return v.latest_release || v.releases[0] || null
}

/**
 * Deduplicates releases by version:build and sorts newest-first while parsing
 * each release timestamp at most once instead of twice per comparator call.
 */
export function buildVersionGroups(variants: readonly VariantItem[]): ReleaseItem[] {
  const map = new Map<string, { release: ReleaseItem; ts: number }>()
  for (const v of variants) {
    for (const r of v.releases) {
      const k = groupKey(r)
      const cur = map.get(k)
      if (!cur) {
        map.set(k, { release: r, ts: Date.parse(r.created_at) })
      } else if (r.created_at !== cur.release.created_at) {
        const ts = Date.parse(r.created_at)
        if (ts > cur.ts) {
          cur.release = r
          cur.ts = ts
        }
      }
    }
  }
  const entries = Array.from(map.values())
  entries.sort((a, b) => b.ts - a.ts)
  return entries.map((e) => e.release)
}
