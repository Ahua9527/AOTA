import type { VariantItem } from '../types.ts'

/** Returns true when at least one variant has a latest or historical release. */
export function hasAvailableRelease(
  variants: ReadonlyArray<Pick<VariantItem, 'latest_release' | 'releases'>>,
): boolean {
  return variants.some((v) => Boolean(v.latest_release || v.releases.length > 0))
}

/** Compares two optional state keys so empty keys ("" === "") never match. */
export function matchesReleaseKey(activeKey: string, targetKey: string): boolean {
  return Boolean(activeKey && targetKey) && activeKey === targetKey
}

/** Checks whether a non-empty target key is present in an active key set. */
export function hasReleaseKey(activeKeys: ReadonlySet<string>, targetKey: string): boolean {
  return Boolean(targetKey) && activeKeys.has(targetKey)
}

/** Returns true only when a variant's latest release or the explicitly pinned release is uploading. */
export function hasActiveUploadingRelease(
  variants: ReadonlyArray<Pick<VariantItem, 'latest_release' | 'releases'>>,
  releaseParam = '',
): boolean {
  return variants.some((v) => {
    const latest = v.latest_release || v.releases[0]
    if (latest?.uploading) return true
    if (releaseParam) {
      const pinned = v.releases.find((r) => r.id === releaseParam)
      if (pinned?.uploading) return true
    }
    return false
  })
}
