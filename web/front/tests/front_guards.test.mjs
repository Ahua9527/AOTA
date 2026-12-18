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

test('App.tsx render branch checks hasAvailableRelease before rendering DesktopPage', () => {
  const appSource = readFront('src/App.tsx')
  const renderAnchor = 'if (error || !data) {'
  const renderStart = appSource.indexOf(renderAnchor)
  assert.notEqual(renderStart, -1, 'Expected render error check in App.tsx')
  const renderSection = appSource.slice(renderStart)
  const guardIdx = renderSection.indexOf('if (!hasAvailableRelease(data.variants))')
  const desktopIdx = renderSection.indexOf('<DesktopPage')
  assert.ok(
    guardIdx !== -1 && desktopIdx !== -1 && guardIdx < desktopIdx,
    'App.tsx render branch must guard zero-release products with hasAvailableRelease(data.variants) before rendering <DesktopPage />.',
  )
  const guardBlock = renderSection.slice(guardIdx, desktopIdx)
  assert.match(
    guardBlock,
    /<ErrorShell[\s\S]*common\.noReleaseTitle/,
    'App.tsx zero-release render branch must render <ErrorShell> with common.noReleaseTitle.',
  )
})

test('App.tsx telemetry effect preserves mobile variant no_release attribution before product-level fallback', () => {
  const appSource = readFront('src/App.tsx')
  const effectStart = appSource.indexOf('if (data) {')
  const effectEnd = appSource.indexOf('}, [loading, gate, shareInvalid, error, data,', effectStart)
  assert.ok(effectStart !== -1 && effectEnd !== -1, 'Expected telemetry useEffect data branch in App.tsx')
  const telemetryDataBlock = appSource.slice(effectStart, effectEnd)

  const chooseIdx = telemetryDataBlock.indexOf('chooseMobileVariant(')
  const variantTelemetryIdx = telemetryDataBlock.indexOf('variantID: mv.id')
  const fallbackIdx = telemetryDataBlock.indexOf('else if (!hasAvailableRelease(data.variants))')
  const earlyCheckIdx = telemetryDataBlock.indexOf('if (!hasAvailableRelease(data.variants))')

  assert.ok(chooseIdx !== -1, 'Expected chooseMobileVariant() in telemetry effect')
  assert.ok(variantTelemetryIdx !== -1, 'Expected mobile variantID telemetry attribution in telemetry effect')
  assert.ok(fallbackIdx !== -1, 'Expected product-level else if (!hasAvailableRelease(data.variants)) fallback in telemetry effect')
  assert.ok(
    chooseIdx < variantTelemetryIdx && variantTelemetryIdx < fallbackIdx,
    'Telemetry effect must evaluate mobile flow and emit variantID: mv.id before falling back to product-level no_release.',
  )
  assert.ok(
    earlyCheckIdx > chooseIdx,
    'Telemetry effect must not short-circuit on !hasAvailableRelease(data.variants) before chooseMobileVariant().',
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
