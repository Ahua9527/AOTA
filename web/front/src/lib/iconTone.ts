import { useCallback, useEffect, useRef, useState } from 'react'

/**
 * Backdrop contrast tone for a rendered product icon:
 * - 'opaque': solid icon without significant transparency; container stays transparent.
 * - 'light':  transparent icon with dark/mid-tone artwork (e.g. black logo); needs a white tile.
 * - 'dark':   transparent icon with very bright/white artwork; needs a dark tile.
 */
export type IconTone = 'light' | 'dark' | 'opaque'

const toneCache = new Map<string, IconTone>()

type CancelIdle = () => void

function scheduleIdle(task: () => void): CancelIdle {
  if (typeof window !== 'undefined' && typeof window.requestIdleCallback === 'function') {
    const id = window.requestIdleCallback(() => task(), { timeout: 250 })
    return () => window.cancelIdleCallback(id)
  }
  const id = globalThis.setTimeout(task, 0)
  return () => globalThis.clearTimeout(id)
}

function analyzeImage(img: HTMLImageElement): IconTone | null {
  try {
    const size = 24
    const canvas = document.createElement('canvas')
    canvas.width = size
    canvas.height = size
    const ctx = canvas.getContext('2d', { willReadFrequently: true })
    if (!ctx) return null
    ctx.drawImage(img, 0, 0, size, size)
    const { data } = ctx.getImageData(0, 0, size, size)
    let transparent = 0
    let visibleWeight = 0
    let lumSum = 0
    const total = size * size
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
    return null
  }
}

export function useIconTone(src?: string) {
  const [tone, setTone] = useState<IconTone>(() => (src && toneCache.get(src)) || 'light')
  const [failed, setFailed] = useState(false)
  const cancelIdleRef = useRef<CancelIdle | null>(null)
  const probeRef = useRef<HTMLImageElement | null>(null)
  const activeSrcRef = useRef<string | undefined>(src)

  const cancelPending = useCallback(() => {
    cancelIdleRef.current?.()
    cancelIdleRef.current = null
    if (probeRef.current) {
      probeRef.current.onload = null
      probeRef.current.onerror = null
      probeRef.current = null
    }
  }, [])

  useEffect(() => {
    activeSrcRef.current = src
    cancelPending()
    setFailed(false)
    setTone((src && toneCache.get(src)) || 'light')
    return () => {
      activeSrcRef.current = undefined
      cancelPending()
    }
  }, [src, cancelPending])

  const onLoad = useCallback((img: HTMLImageElement) => {
    if (!src) return
    const cached = toneCache.get(src)
    if (cached) { setTone(cached); return }
    cancelPending()
    const targetSrc = src
    const currentSrc = img.currentSrc || src
    cancelIdleRef.current = scheduleIdle(() => {
      cancelIdleRef.current = null
      if (activeSrcRef.current !== targetSrc) return
      const direct = analyzeImage(img)
      if (direct) {
        toneCache.set(targetSrc, direct)
        setTone(direct)
        return
      }
      // Cross-origin fallback: probe silently without affecting the visible <img>.
      const probe = new Image()
      probe.crossOrigin = 'anonymous'
      probeRef.current = probe
      probe.onload = () => {
        if (probeRef.current === probe) probeRef.current = null
        if (activeSrcRef.current !== targetSrc) return
        cancelIdleRef.current = scheduleIdle(() => {
          cancelIdleRef.current = null
          if (activeSrcRef.current !== targetSrc) return
          const next = analyzeImage(probe) || 'light'
          toneCache.set(targetSrc, next)
          setTone(next)
        })
      }
      probe.onerror = () => {
        if (probeRef.current === probe) probeRef.current = null
        if (activeSrcRef.current !== targetSrc) return
        toneCache.set(targetSrc, 'light')
        setTone('light')
      }
      probe.src = currentSrc
    })
  }, [src, cancelPending])

  const onError = useCallback(() => setFailed(true), [])

  return { tone, failed, onLoad, onError }
}
