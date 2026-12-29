export const UDID_POLL_DELAYS = [3000, 5000, 10_000, 20_000] as const
export const UDID_REQUEST_TIMEOUT_MS = 10_000

export interface UdidPollerDeps {
  poll: (signal: AbortSignal) => Promise<void>
  isHidden?: () => boolean
  delays?: readonly number[]
  timeoutMs?: number
  setTimer?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>
  clearTimer?: (id: ReturnType<typeof setTimeout>) => void
  onVisibilityChange?: (handler: () => void) => () => void
  onOnline?: (handler: () => void) => () => void
}

export interface UdidPollerHandle {
  stop: () => void
  triggerNow: () => void
}

function defaultVisibilitySubscribe(handler: () => void): () => void {
  if (typeof document === 'undefined' || typeof document.addEventListener !== 'function') return () => {}
  document.addEventListener('visibilitychange', handler)
  return () => document.removeEventListener('visibilitychange', handler)
}

function defaultOnlineSubscribe(handler: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.addEventListener !== 'function') return () => {}
  window.addEventListener('online', handler)
  return () => window.removeEventListener('online', handler)
}

/**
 * Visibility-aware, single-flight, exponentially backed-off poller with per-request
 * AbortController timeout. Pauses completely while document.hidden is true and triggers
 * an immediate poll with reset backoff when returning to foreground or coming online.
 */
export function createUdidPoller(deps: UdidPollerDeps): UdidPollerHandle {
  const isHidden = deps.isHidden ?? (() => typeof document !== 'undefined' && Boolean(document.hidden))
  const delays = deps.delays && deps.delays.length > 0 ? deps.delays : UDID_POLL_DELAYS
  const timeoutMs = deps.timeoutMs ?? UDID_REQUEST_TIMEOUT_MS
  const setTimer = deps.setTimer ?? ((fn, ms) => globalThis.setTimeout(fn, ms))
  const clearTimer = deps.clearTimer ?? ((id) => globalThis.clearTimeout(id))
  const subVis = deps.onVisibilityChange ?? defaultVisibilitySubscribe
  const subOnline = deps.onOnline ?? defaultOnlineSubscribe

  let stopped = false
  let inFlight = false
  let pendingImmediate = false
  let backoffIdx = 0
  let nextTimer: ReturnType<typeof setTimeout> | null = null
  let activeController: AbortController | null = null
  let activeTimeout: ReturnType<typeof setTimeout> | null = null

  const clearScheduled = () => {
    if (nextTimer !== null) {
      clearTimer(nextTimer)
      nextTimer = null
    }
  }

  const clearRequestTimeout = () => {
    if (activeTimeout !== null) {
      clearTimer(activeTimeout)
      activeTimeout = null
    }
  }

  const scheduleNext = () => {
    clearScheduled()
    if (stopped || isHidden()) return
    const delay = delays[Math.min(backoffIdx, delays.length - 1)]
    if (backoffIdx < delays.length - 1) backoffIdx++
    nextTimer = setTimer(() => {
      nextTimer = null
      void runPoll()
    }, delay)
  }

  const runPoll = async () => {
    if (stopped || inFlight || isHidden()) return
    clearScheduled()
    inFlight = true
    const controller = new AbortController()
    activeController = controller
    activeTimeout = setTimer(() => {
      activeTimeout = null
      controller.abort()
    }, timeoutMs)

    try {
      await deps.poll(controller.signal)
    } catch {
      // Keep polling loop resilient to transient network or abort errors.
    } finally {
      clearRequestTimeout()
      if (activeController === controller) activeController = null
      inFlight = false
      if (!stopped && !isHidden()) {
        if (pendingImmediate) {
          pendingImmediate = false
          void runPoll()
        } else {
          scheduleNext()
        }
      }
    }
  }

  const triggerNow = () => {
    if (stopped || isHidden()) return
    backoffIdx = 0
    clearScheduled()
    if (inFlight) {
      pendingImmediate = true
      return
    }
    void runPoll()
  }

  const handleVisibility = () => {
    if (stopped) return
    if (isHidden()) {
      pendingImmediate = false
      clearScheduled()
      if (activeController) {
        activeController.abort()
        activeController = null
      }
    } else {
      triggerNow()
    }
  }

  const handleOnline = () => {
    if (stopped || isHidden()) return
    triggerNow()
  }

  const unsubVis = subVis(handleVisibility)
  const unsubOnline = subOnline(handleOnline)

  if (!isHidden()) scheduleNext()

  return {
    triggerNow,
    stop() {
      if (stopped) return
      stopped = true
      clearScheduled()
      clearRequestTimeout()
      unsubVis()
      unsubOnline()
      if (activeController) {
        activeController.abort()
        activeController = null
      }
    },
  }
}
