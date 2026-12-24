import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const cfDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(cfDir, '..', '..')
const srcFront = path.join(repoRoot, 'internal', 'web', 'dist', 'front')
const srcAdmin = path.join(repoRoot, 'internal', 'web', 'dist', 'admin')
const outAssets = path.join(cfDir, 'dist', 'assets')
const outFront = path.join(outAssets, 'static', 'front')
const outAdmin = path.join(outAssets, 'static', 'admin')
const outPages = path.join(outAssets, '_pages')

function assertBuilt(dir, label) {
  const idx = path.join(dir, 'index.html')
  if (!fs.existsSync(idx)) {
    throw new Error(`Missing ${label} build output at ${idx}. Run "make front admin" from the repository root first.`)
  }
}

assertBuilt(srcFront, 'front')
assertBuilt(srcAdmin, 'admin')

fs.rmSync(outAssets, { recursive: true, force: true })
fs.mkdirSync(outFront, { recursive: true })
fs.mkdirSync(outAdmin, { recursive: true })
fs.mkdirSync(outPages, { recursive: true })

fs.cpSync(srcFront, outFront, { recursive: true })
fs.cpSync(srcAdmin, outAdmin, { recursive: true })
// Copy SPA entrypoints to _pages so the Worker serves /products/* and /admin
// via env.ASSETS without bundling HTML strings into JS or losing direct static caching.
fs.copyFileSync(path.join(srcFront, 'index.html'), path.join(outPages, 'front.html'))
fs.copyFileSync(path.join(srcAdmin, 'index.html'), path.join(outPages, 'admin.html'))

// Write _headers so hashed Vite assets receive immutable edge caching.
const headers = [
  '/static/front/assets/*',
  '  Cache-Control: public, max-age=31536000, immutable',
  '/static/admin/assets/*',
  '  Cache-Control: public, max-age=31536000, immutable',
  '/_pages/*',
  '  X-Robots-Tag: noindex',
  '',
].join('\n')
fs.writeFileSync(path.join(outAssets, '_headers'), headers, 'utf8')

console.log(`Prepared Cloudflare Workers static assets in ${outAssets}`)
