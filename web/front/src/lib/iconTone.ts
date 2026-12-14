import { useCallback, useEffect, useState } from 'react'

/**
 * Backdrop contrast tone for a rendered product icon:
 * - 'opaque': solid icon without significant transparency; container stays transparent.
 * - 'light':  transparent icon with dark/mid-tone artwork (e.g. black logo); needs a white tile.
 * - 'dark':   transparent icon with very bright/white artwork; needs a dark tile.
 */
export type IconTone = 'light' | 'dark' | 'opaque'

const toneCache = new Map<string, IconTone>()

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

  useEffect(() => {
    setFailed(false)
    setTone((src && toneCache.get(src)) || 'light')
  }, [src])

  const onLoad = useCallback((img: HTMLImageElement) => {
    if (!src) return
    const cached = toneCache.get(src)
    if (cached) { setTone(cached); return }
    const direct = analyzeImage(img)
    if (direct) {
      toneCache.set(src, direct)
      setTone(direct)
      return
    }
    // Cross-origin fallback: probe silently without affecting the visible <img>.
    const probe = new Image()
    probe.crossOrigin = 'anonymous'
    probe.onload = () => {
      const next = analyzeImage(probe) || 'light'
      toneCache.set(src, next)
      setTone(next)
    }
    probe.onerror = () => {
      toneCache.set(src, 'light')
      setTone('light')
    }
    probe.src = img.currentSrc || src
  }, [src])

  const onError = useCallback(() => setFailed(true), [])

  return { tone, failed, onLoad, onError }
}
