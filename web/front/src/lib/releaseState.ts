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
