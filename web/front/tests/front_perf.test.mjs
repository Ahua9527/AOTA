import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { changelogLines, firstLine } from '../src/lib/changelog.ts'
import {
  clearLanProbeCache,
  LAN_HEAD_TIMEOUT_MS,
  probeLAN,
} from '../src/lib/lanProbe.ts'
import { buildRouteUrl, platformFromQuery, readRouteQuery } from '../src/lib/navigation.ts'
import {
  buildReleaseIndex,
  buildVersionGroups,
  findReleaseById,
  selectedReleaseFromIndex,
} from '../src/lib/releaseIndex.ts'
import { hasActiveUploadingRelease, hasReleaseKey } from '../src/lib/releaseState.ts'
import { createUdidPoller, UDID_POLL_DELAYS } from '../src/lib/udidPoller.ts'

const rootDir = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const readFront = (relPath) => readFileSync(resolve(rootDir, relPath), 'utf8')

test('firstLine matches changelogLines(c)[0] across edge cases', () => {
  const cases = [
    undefined,
    '',
    '   \t  ',
    '\n\n\r\n   \r\n',
    '- \n*\n•   \n',
    'Simple single line',
    '- Leading hyphen bullet\n- Second line',
    '  *   Leading asterisk bullet   \r\nSecond line',
    '\t•\tBullet char with tabs\nNext',
    '\n\n  -\n  \u3000•\u3000中文更新说明第一行  \n- 第二行',
    '   \u00a0- NBSP bullet\r\nLine 2',
    '- -- double dash stays',
    '🚀 Emoji first line\n- Follow up',
    Array.from({ length: 200 }, (_, i) => `- Line ${i}`).join('\n'),
  ]
  for (const input of cases) {
    assert.equal(firstLine(input), changelogLines(input)[0] || '', `Mismatch for ${JSON.stringify(input)}`)
  }
})

test('releaseIndex lookup matches byId, byVerBuild, byVer, and latest fallback accurately', () => {
  const r1 = { id: 'r1', version: '2.0.0', build: 10, created_at: '2026-01-02T00:00:00Z', actions: {} }
  const r2 = { id: 'r2', version: '2.0.0', build: 11, created_at: '2026-01-03T00:00:00Z', actions: {} }
  const r3 = { id: 'r3', version: '1.0.0', build: 0, created_at: '2026-01-01T00:00:00Z', actions: {} }
  const r4 = { id: 'r4', version: '1.0.0', created_at: '2025-12-31T00:00:00Z', actions: {} }
  const v1 = { id: 'v1', platform: 'macos', identifier: 'a', latest_release: r2, releases: [r2, r1, r3, r4] }
  const v2 = {
    id: 'v2',
    platform: 'windows',
    identifier: 'b',
    latest_release: null,
    releases: [{ id: 'w1', version: '2.0.0', build: 10, created_at: '2026-01-02T01:00:00Z', actions: {} }],
  }

  const index = buildReleaseIndex([v1, v2])
  assert.equal(findReleaseById(index, 'w1')?.id, 'w1')
  assert.equal(findReleaseById(index, 'missing'), null)

  // Direct id hit
  assert.equal(selectedReleaseFromIndex(index, v1, r1)?.id, 'r1')
  // Cross-variant version+build hit
  assert.equal(selectedReleaseFromIndex(index, v2, r1)?.id, 'w1')
  // Cross-variant version-only fallback when build differs
  assert.equal(selectedReleaseFromIndex(index, v2, r2)?.id, 'w1')
  // Distinguishes build: 0 from build: undefined
  assert.equal(selectedReleaseFromIndex(index, v1, { id: 'other', version: '1.0.0', build: 0, created_at: '', actions: {} })?.id, 'r3')
  assert.equal(selectedReleaseFromIndex(index, v1, { id: 'other', version: '1.0.0', created_at: '', actions: {} })?.id, 'r4')
  // Miss falls back to latest_release / releases[0]
  assert.equal(selectedReleaseFromIndex(index, v1, { id: 'x', version: '9.9.9', created_at: '', actions: {} })?.id, 'r2')
  assert.equal(selectedReleaseFromIndex(index, v2, { id: 'x', version: '9.9.9', created_at: '', actions: {} })?.id, 'w1')

  // Version groups dedup newest timestamp and sort newest-first
  const groups = buildVersionGroups([v1, v2])
  assert.deepEqual(groups.map((g) => g.id), ['r2', 'w1', 'r3', 'r4'])
})

test('hasReleaseKey and hasActiveUploadingRelease handle empty keys and historical uploads', () => {
  const keys = new Set(['', 'macos-v1:rel1'])
  assert.equal(hasReleaseKey(keys, ''), false)
  assert.equal(hasReleaseKey(keys, 'macos-v1:rel1'), true)
  assert.equal(hasReleaseKey(keys, 'macos-v1:rel2'), false)

  const latestReady = { id: 'latest', version: '2.0', created_at: '', uploading: false, actions: {} }
  const ancientUploading = { id: 'old_up', version: '1.0', created_at: '', uploading: true, actions: {} }
  const variants = [{ latest_release: latestReady, releases: [latestReady, ancientUploading] }]

  // Ancient historical uploading release must NOT trigger polling
  assert.equal(hasActiveUploadingRelease(variants, ''), false)
  // Explicitly pinned uploading release SHOULD trigger polling
  assert.equal(hasActiveUploadingRelease(variants, 'old_up'), true)
  // Latest uploading release SHOULD trigger polling
  assert.equal(
    hasActiveUploadingRelease([{ latest_release: ancientUploading, releases: [ancientUploading, latestReady] }], ''),
    true,
  )
})

test('navigation helpers preserve share/theme params and strip transient udid params', () => {
  assert.equal(platformFromQuery('ios'), 'ios')
  assert.equal(platformFromQuery('invalid'), null)
  assert.deepEqual(readRouteQuery('?r=rel_9&platform=android&s=tok_1'), {
    releaseParam: 'rel_9',
    reqPlatform: 'android',
    shareToken: 'tok_1',
  })

  const next = buildRouteUrl(
    { r: 'rel_2', platform: 'macos' },
    false,
    'https://aota.example/products/demo?s=tok_1&theme=dark&udid_bound=1&variant=v1&udid_claim=abc&r=rel_1',
  )
  assert.equal(next, '/products/demo?s=tok_1&theme=dark&r=rel_2&platform=macos')

  const cleared = buildRouteUrl(
    { r: null },
    true,
    'https://aota.example/products/demo?s=tok_1&r=rel_2',
  )
  assert.equal(cleared, 'https://aota.example/products/demo?s=tok_1')
})

test('probeLAN deduplicates concurrent calls, caches unreachable LAN origins, and resets on online', async () => {
  const origWindow = globalThis.window
  const origFetch = globalThis.fetch
  const onlineListeners = new Set()

  globalThis.window = {
    location: new URL('https://aota.example/products/demo'),
    addEventListener: (evt, fn) => { if (evt === 'online') onlineListeners.add(fn) },
    removeEventListener: (evt, fn) => { if (evt === 'online') onlineListeners.delete(fn) },
  }
  clearLanProbeCache()

  let probeCalls = 0
  let headCalls = 0
  let lanReachable = false

  globalThis.fetch = (url, init) => {
    const s = String(url)
    if (s.includes('lan=probe')) {
      probeCalls++
      return Promise.resolve({
        status: 200,
        ok: true,
        json: async () => ({ ok: true, data: { url: 'http://192.0.2.50:9000/blob', sha256: 'abc123', ticket: 'tkt_ok' } }),
      })
    }
    headCalls++
    if (!lanReachable) {
      return new Promise((_, reject) => {
        init?.signal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true })
      })
    }
    return Promise.resolve({
      status: 200,
      ok: true,
      headers: new Headers({ 'X-AOTA-SHA256': 'abc123' }),
    })
  }

  try {
    // 1. Concurrent probes share a single probe + HEAD request and timeout near LAN_HEAD_TIMEOUT_MS
    const t0 = performance.now()
    const callerAbort = new AbortController()
    const pA = probeLAN('/d/rel_1', callerAbort.signal)
    const pB = probeLAN('/d/rel_1')
    callerAbort.abort()
    assert.equal(await pA, '')
    assert.equal(await pB, '')
    const elapsed = performance.now() - t0
    assert.equal(probeCalls, 1, 'Expected concurrent callers to share 1 /d?lan=probe request')
    assert.equal(headCalls, 1, 'Expected concurrent callers to share 1 HEAD request')
    assert.ok(elapsed >= LAN_HEAD_TIMEOUT_MS - 50 && elapsed < 1500, `Expected ~${LAN_HEAD_TIMEOUT_MS}ms timeout, got ${elapsed}ms`)

    // 2. Subsequent call hits 90s negative cache in <10ms with 0 network requests
    const t1 = performance.now()
    assert.equal(await probeLAN('/d/rel_2'), '')
    assert.ok(performance.now() - t1 < 50, 'Negative cache hit should be instantaneous')
    assert.equal(probeCalls, 1)
    assert.equal(headCalls, 1)

    // 3. Coming back online clears negative cache and allows LAN hit
    lanReachable = true
    for (const fn of onlineListeners) fn()
    assert.equal(await probeLAN('/d/rel_2'), 'tkt_ok')
    assert.equal(probeCalls, 2)
    assert.equal(headCalls, 2)

    // 4. force: true bypasses negative cache even without online event
    lanReachable = false
    clearLanProbeCache()
    assert.equal(await probeLAN('/d/rel_3'), '')
    assert.equal(probeCalls, 3)
    lanReachable = true
    assert.equal(await probeLAN('/d/rel_3', undefined, { force: true }), 'tkt_ok')
    assert.equal(probeCalls, 4)
  } finally {
    clearLanProbeCache()
    globalThis.window = origWindow
    globalThis.fetch = origFetch
  }
})

test('createUdidPoller pauses when hidden, backs off 3s->5s->10s->20s, aborts hung requests, and stops cleanly', async () => {
  let hidden = true
  let visHandler = null
  let onlineHandler = null
  let timerSeq = 0
  const timers = new Map()
  const scheduledDelays = []

  const setTimer = (fn, ms) => {
    const id = ++timerSeq
    timers.set(id, { fn, ms })
    scheduledDelays.push(ms)
    return id
  }
  const clearTimer = (id) => { timers.delete(id) }
  const fireNextPollTimer = async () => {
    const entry = [...timers.entries()].find(([, t]) => t.ms !== 10_000 || scheduledDelays.length > 0)
    assert.ok(entry, 'Expected a scheduled timer')
    timers.delete(entry[0])
    entry[1].fn()
    await Promise.resolve()
    await Promise.resolve()
  }

  let pollCount = 0
  let resolveSlowPoll = null
  let lastSignal = null

  const poller = createUdidPoller({
    isHidden: () => hidden,
    delays: UDID_POLL_DELAYS,
    timeoutMs: 10_000,
    setTimer,
    clearTimer,
    onVisibilityChange: (fn) => { visHandler = fn; return () => { visHandler = null } },
    onOnline: (fn) => { onlineHandler = fn; return () => { onlineHandler = null } },
    poll: (signal) => {
      pollCount++
      lastSignal = signal
      if (resolveSlowPoll === 'HOLD') {
        return new Promise((res) => { resolveSlowPoll = res })
      }
      return Promise.resolve()
    },
  })

  // While hidden: 0 polls, 0 timers scheduled
  assert.equal(pollCount, 0)
  assert.equal(timers.size, 0)

  // Becoming visible triggers an immediate poll and resets backoff
  hidden = false
  visHandler()
  await Promise.resolve()
  await Promise.resolve()
  assert.equal(pollCount, 1)
  assert.equal(timers.size, 1)
  assert.equal([...timers.values()][0].ms, 3000)

  // Step through exponential backoff: 3s -> 5s -> 10s -> 20s -> 20s
  const observedBackoff = []
  for (let i = 0; i < 5; i++) {
    const nextEntry = [...timers.entries()][0]
    observedBackoff.push(nextEntry[1].ms)
    timers.delete(nextEntry[0])
    nextEntry[1].fn()
    await Promise.resolve()
    await Promise.resolve()
  }
  assert.deepEqual(observedBackoff, [3000, 5000, 10_000, 20_000, 20_000])

  // Online event triggers immediate poll and resets backoff back to 3000ms
  const beforeOnline = pollCount
  onlineHandler()
  await Promise.resolve()
  await Promise.resolve()
  assert.equal(pollCount, beforeOnline + 1)
  assert.equal([...timers.values()][0].ms, 3000)

  // Single-flight + 10s timeout abort + clean stop
  resolveSlowPoll = 'HOLD'
  await fireNextPollTimer()
  const duringInFlight = pollCount
  const inFlightSignal = lastSignal
  assert.equal(inFlightSignal.aborted, false)

  // Firing timeout timer aborts hung poll
  const timeoutEntry = [...timers.entries()].find(([, t]) => t.ms === 10_000)
  assert.ok(timeoutEntry, 'Expected 10s request timeout timer')
  timers.delete(timeoutEntry[0])
  timeoutEntry[1].fn()
  assert.equal(inFlightSignal.aborted, true)
  resolveSlowPoll()
  await Promise.resolve()
  await Promise.resolve()
  assert.equal(pollCount, duringInFlight)

  // Going hidden cancels pending timers and prevents further polls
  hidden = true
  visHandler()
  assert.equal(timers.size, 0)
  onlineHandler()
  assert.equal(pollCount, duringInFlight)

  // Stop cleans up listeners and timers
  poller.stop()
  assert.equal(visHandler, null)
  assert.equal(onlineHandler, null)
  assert.equal(timers.size, 0)
})

test('runtime optimization guards stay intact across web/front sources', () => {
  const iconSource = readFront('src/components/Icon.tsx')
  assert.doesNotMatch(iconSource, /from\s+['"]lucide-react['"]/, 'Icon.tsx must not import lucide-react barrel')

  const appSource = readFront('src/App.tsx')
  assert.equal(appSource.includes('flushSync'), false, 'App.tsx must not use flushSync')
  assert.match(appSource, /lazy\(/, 'App.tsx must lazy-load page views')
  assert.match(appSource, /popstate/, 'App.tsx must sync history popstate')
  assert.match(appSource, /hasActiveUploadingRelease/, 'App.tsx must scope uploading polls to active/latest releases')

  const mobileSource = readFront('src/components/MobilePage.tsx')
  assert.equal(mobileSource.includes('setInterval('), false, 'MobilePage.tsx must use createUdidPoller instead of setInterval')
  assert.match(mobileSource, /lazy\(\(\) => import\('\.\/Sheet'\)/, 'MobilePage.tsx must lazy-load Sheet (vaul)')
  assert.match(mobileSource, /useQrCode\(shareUrl,\s*176,\s*sheet === 'share'\)/, 'MobilePage.tsx must only generate QR when share sheet is open')

  const desktopSource = readFront('src/components/DesktopPage.tsx')
  assert.match(desktopSource, /lazy\(\(\) => import\('\.\/QrZoomDialog'\)/, 'DesktopPage.tsx must lazy-load QrZoomDialog')
  assert.match(desktopSource, /hasReleaseKey\(probingKeys,/, 'DesktopPage.tsx must track probing keys in a Set via hasReleaseKey')

  const htmlSource = readFront('index.html')
  assert.match(htmlSource, /window\.__aotaBoot/, 'index.html must prefetch /api/products/:key in parallel')

  const cssSource = readFront('src/styles.css')
  assert.equal(cssSource.includes('optimizeLegibility'), false, 'styles.css must not set global text-rendering: optimizeLegibility')
  assert.match(cssSource, /\.sheet-row\s*\{[^}]*content-visibility:\s*auto/, '.sheet-row must enable content-visibility: auto')
  assert.match(cssSource, /\.ver-row\s*\{[^}]*content-visibility:\s*auto/, '.ver-row must enable content-visibility: auto')
  assert.doesNotMatch(cssSource, /\.sheet-mask\s*\{[^}]*backdrop-filter/, '.sheet-mask must avoid full-screen backdrop-filter blur')
  assert.doesNotMatch(cssSource, /\.front-dialog-mask\s*\{[^}]*backdrop-filter/, '.front-dialog-mask must avoid full-screen backdrop-filter blur')
})
