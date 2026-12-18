import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const stylesPath = resolve(root, 'src/styles.css')
const appPath = resolve(root, 'src/App.tsx')
const libraryPath = resolve(root, 'src/pages/LibraryPage.tsx')

const styles = readFileSync(stylesPath, 'utf8')
const appSrc = readFileSync(appPath, 'utf8')
const librarySrc = readFileSync(libraryPath, 'utf8')

const errors = []

function extractRuleBlock(css, selectorPattern) {
  const re = new RegExp(`${selectorPattern}\\s*\\{([^}]*)\\}`, 'm')
  const match = css.match(re)
  return match ? match[1] : null
}

// 1. Guard against zero flex-basis wrap trap on .wb-identity (PR #80 R1)
const wbIdentityBlock = extractRuleBlock(styles, '^\\.wb-identity')
if (!wbIdentityBlock) {
  errors.push('styles.css: missing .wb-identity rule.')
} else {
  const hasBareFlexOne = /(?:^|[;\s])flex:\s*1\s*(?:;|$)/.test(wbIdentityBlock)
  const hasExplicitBasis = /flex:\s*1\s+1\s+\d+px/.test(wbIdentityBlock)
  if (hasBareFlexOne || !hasExplicitBasis) {
    errors.push(
      'styles.css (.wb-identity): do not use bare `flex: 1` (flex-basis: 0%) inside the wrapping .wb-hero-main row. ' +
      'Set an explicit pixel flex-basis (e.g. `flex: 1 1 280px; min-width: 0;`) so actions wrap before squeezing the icon and title at 414px/430px.',
    )
  }
}

// 2. Guard against topbar breadcrumb parent vertical-wrapping at 390px (PR #80 Fail 1)
const crumbParentBlock = extractRuleBlock(styles, '^\\.crumb-parent')
if (!crumbParentBlock) {
  errors.push('styles.css: missing .crumb-parent rule.')
} else {
  if (!/white-space:\s*nowrap/.test(crumbParentBlock) || !/flex-shrink:\s*0/.test(crumbParentBlock)) {
    errors.push(
      'styles.css (.crumb-parent): must include both `white-space: nowrap;` and `flex-shrink: 0;` ' +
      'so long product names in .crumb-current cannot squeeze the back link into single-character vertical wrapping on 390px viewports.',
    )
  }
}

const crumbCurrentBlock = extractRuleBlock(styles, '^\\.crumb-current')
if (!crumbCurrentBlock) {
  errors.push('styles.css: missing .crumb-current rule.')
} else {
  for (const prop of ['min-width:\\s*0', 'overflow:\\s*hidden', 'text-overflow:\\s*ellipsis', 'white-space:\\s*nowrap']) {
    if (!new RegExp(prop).test(crumbCurrentBlock)) {
      errors.push(
        `styles.css (.crumb-current): missing \`${prop.replace(/\\s\*/g, ' ')}\`; long product names must truncate cleanly inside the topbar.`,
      )
    }
  }
}

// 3. Guard against silently swallowing product-list load errors into a fake empty library (PR #80 Fail 2)
if (/reload\(\)\.catch\s*\(/.test(appSrc)) {
  errors.push(
    'App.tsx: do not silently swallow reload() errors with `.catch(() => undefined)`. ' +
    'Capture the error inside reload() into productsError and pass it to LibraryPage so failures never masquerade as an empty library.',
  )
}
if (!/error:\s*string/.test(librarySrc) || !/onRetry:\s*\(\)\s*=>\s*void/.test(librarySrc)) {
  errors.push(
    'LibraryPage.tsx: must accept required `error: string` and `onRetry: () => void` props to render an explicit error state with reload action distinct from the empty library state.',
  )
}

if (errors.length > 0) {
  console.error('Admin UI guard checks failed:\n' + errors.map((e) => `  - ${e}`).join('\n'))
  process.exit(1)
}
