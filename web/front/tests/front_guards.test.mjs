import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { hasAvailableRelease, matchesReleaseKey } from '../src/lib/releaseState.ts'

const rootDir = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const readFront = (relPath) => readFileSync(resolve(rootDir, relPath), 'utf8')

function readRuleBlock(css, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const match = css.match(new RegExp(`(^|\\n)${escaped}\\s*\\{([^}]*)\\}`))
  return match ? match[2] : ''
}

test('hasAvailableRelease returns false when all variants have no releases', () => {
  assert.equal(hasAvailableRelease([]), false)
  assert.equal(
    hasAvailableRelease([
      { latest_release: null, releases: [] },
      { latest_release: undefined, releases: [] },
    ]),
    false,
  )
  assert.equal(
    hasAvailableRelease([
      { latest_release: null, releases: [] },
      { latest_release: { id: 'rel_1', version: '1.0.0', created_at: '', actions: {} }, releases: [] },
    ]),
    true,
  )
  assert.equal(
    hasAvailableRelease([
      { latest_release: null, releases: [{ id: 'rel_2', version: '1.0.0', created_at: '', actions: {} }] },
    ]),
    true,
  )
})

test('matchesReleaseKey never matches empty keys (prevents "" === "" false probing)', () => {
  assert.equal(matchesReleaseKey('', ''), false)
  assert.equal(matchesReleaseKey('macos-v1:rel1', ''), false)
  assert.equal(matchesReleaseKey('', 'macos-v1:rel1'), false)
  assert.equal(matchesReleaseKey('macos-v1:rel1', 'macos-v1:rel2'), false)
  assert.equal(matchesReleaseKey('macos-v1:rel1', 'macos-v1:rel1'), true)
})

test('App.tsx checks hasAvailableRelease before rendering DesktopPage', () => {
  const appSource = readFront('src/App.tsx')
  const guardIdx = appSource.indexOf('if (!hasAvailableRelease(data.variants))')
  const desktopIdx = appSource.indexOf('<DesktopPage')
  assert.ok(
    guardIdx !== -1 && desktopIdx !== -1 && guardIdx < desktopIdx,
    'App.tsx must guard zero-release products with hasAvailableRelease(data.variants) before rendering <DesktopPage /> so desktop shows the no-release error card instead of empty download rows.',
  )
})

test('DesktopPage.tsx avoids raw probingKey === comparisons that match empty keys', () => {
  const desktopSource = readFront('src/components/DesktopPage.tsx')
  const unsafeCompare = desktopSource.match(/probingKey\s*[!=]==\s*(key|androidKey|recDesktopKey)\b/)
  assert.equal(
    unsafeCompare,
    null,
    'DesktopPage.tsx must use matchesReleaseKey(probingKey, ...) instead of raw === / !== comparisons so null-release empty keys ("") never trigger probing state.',
  )
})

test('constrained flex-wrap metadata rows break long unbroken tokens without horizontal overflow', () => {
  const css = readFront('src/styles.css')
  const requiredWrapSelectors = [
    '.sheet-row-meta',
    '.sheet-row-title',
    '.mob-req',
    '.plat-req',
    '.dl-label-wrap',
    '.ver-row-title',
    '.sec-meta',
  ]
  for (const selector of requiredWrapSelectors) {
    const body = readRuleBlock(css, selector)
    assert.ok(body, `Expected CSS rule for ${selector} in web/front/src/styles.css`)
    assert.match(
      body,
      /overflow-wrap:\s*anywhere\b/,
      `${selector} uses flex-wrap inside a narrow row/card and must set "overflow-wrap: anywhere" so long unbroken versions (up to 64 chars) wrap cleanly without causing horizontal overflow.`,
    )
    assert.match(
      body,
      /min-width:\s*0\b/,
      `${selector} must set "min-width: 0" so flex children can shrink and wrap inside constrained containers.`,
    )
  }
})
