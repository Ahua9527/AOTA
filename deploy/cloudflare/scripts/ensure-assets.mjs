import { execFileSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const cfDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(cfDir, '..', '..')
const pagesDir = path.join(cfDir, 'dist', 'assets', '_pages')
const adminPage = path.join(pagesDir, 'admin.html')
const frontPage = path.join(pagesDir, 'front.html')

if (fs.existsSync(adminPage) && fs.existsSync(frontPage)) {
  console.log(`Cloudflare Workers static assets already prepared in ${path.dirname(pagesDir)}`)
} else {
  console.log('Cloudflare Workers static assets missing; running "npm run build" from repository root...')
  execFileSync('npm', ['run', 'build'], { cwd: repoRoot, stdio: 'inherit' })
}
