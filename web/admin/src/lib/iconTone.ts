import { useCallback, useEffect, useRef, useState } from 'react'

/**
 * Backdrop contrast tone for a rendered product icon:
 * - 'opaque': solid icon without significant transparency; container stays transparent.
 * - 'light':  transparent icon with dark/mid-tone artwork (e.g. black logo); needs a white tile.
 * - 'dark':   transparent icon with very bright/white artwork; needs a dark tile.
 */
export type IconTone = 'light' | 'dark' | 'opaque'

const TONE_SIZE = 24
const toneCache = new Map<string, IconTone>()

let sharedCtx: CanvasRenderingContext2D | null = null

function getSharedContext(): CanvasRenderingContext2D | null {
  if (sharedCtx) return sharedCtx
  if (typeof document === 'undefined') return null
  const canvas = document.createElement('canvas')
  canvas.width = TONE_SIZE
  canvas.height = TONE_SIZE
  const ctx = canvas.getContext('2d', { willReadFrequently: true })
  if (!ctx) return null
  sharedCtx = ctx
  return sharedCtx
}

function resetSharedCanvas() {
  sharedCtx = null
}

function scheduleIdle(fn: () => void): () => void {
  if (typeof window !== 'undefined' && typeof window.requestIdleCallback === 'function') {
    const id = window.requestIdleCallback(() => fn(), { timeout: 500 })
    return () => window.cancelIdleCallback(id)
  }
  const id = globalThis.setTimeout(fn, 1)
  return () => globalThis.clearTimeout(id)
}

export function analyzeImage(img: HTMLImageElement): IconTone | null {
  try {
    const ctx = getSharedContext()
    if (!ctx) return null
    ctx.clearRect(0, 0, TONE_SIZE, TONE_SIZE)
    ctx.drawImage(img, 0, 0, TONE_SIZE, TONE_SIZE)
    const { data } = ctx.getImageData(0, 0, TONE_SIZE, TONE_SIZE)
    let transparent = 0
    let visibleWeight = 0
    let lumSum = 0
    const total = TONE_SIZE * TONE_SIZE
    for (let i = 0; i < data.length; i += 4) {
      const a = data[i + 3]
      if (a < 240) transparent++
      if (a > 24) {
        const w = a / 255
        const lum = (0.2126 * data[i] + 0.7152 * data[i + 1] + 0.0722 * data[i + 2]) / 255
        lumSum += lum * w
        visibleWeight += w
      }
    }
    if (transparent / total < 0.02) return 'opaque'
    if (visibleWeight > 0 && lumSum / visibleWeight > 0.72) return 'dark'
    return 'light'
  } catch {
    // Discard shared canvas if a cross-origin draw tainted it so subsequent same-origin icons succeed.
    resetSharedCanvas()
    return null
  }
}

export function useIconTone(src?: string) {
  const [tone, setTone] = useState<IconTone>(() => (src && toneCache.get(src)) || 'light')
  const [failed, setFailed] = useState(false)
  const cancelRef = useRef<(() => void) | null>(null)

  useEffect(() => {
    cancelRef.current?.()
    cancelRef.current = null
    setFailed(false)
    setTone((src && toneCache.get(src)) || 'light')
    return () => {
      cancelRef.current?.()
      cancelRef.current = null
    }
  }, [src])

  const onLoad = useCallback((img: HTMLImageElement) => {
    if (!src) return
    const cached = toneCache.get(src)
    if (cached) {
      setTone(cached)
      return
    }
    cancelRef.current?.()
    let cancelled = false
    let probe: HTMLImageElement | null = null
    const cancelScheduled = scheduleIdle(() => {
      if (cancelled) return
      const cachedNow = toneCache.get(src)
      if (cachedNow) {
        setTone(cachedNow)
        return
      }
      const direct = analyzeImage(img)
      if (direct) {
        toneCache.set(src, direct)
        setTone(direct)
        return
      }
      probe = new Image()
      probe.crossOrigin = 'anonymous'
      probe.onload = () => {
        if (cancelled || !probe) return
        const next = analyzeImage(probe) || 'light'
        toneCache.set(src, next)
        setTone(next)
      }
      probe.onerror = () => {
        if (cancelled) return
        toneCache.set(src, 'light')
        setTone('light')
      }
      probe.src = img.currentSrc || src
    })

    cancelRef.current = () => {
      cancelled = true
      cancelScheduled()
      if (probe) {
        probe.onload = null
        probe.onerror = null
        probe = null
      }
    }
  }, [src])

  const onError = useCallback(() => setFailed(true), [])

  return { tone, failed, onLoad, onError }
}
