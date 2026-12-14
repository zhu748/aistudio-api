import { watch, watchPostEffect, type WatchSource } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { historyEntry, type HistoryEntry } from './historyEntry.ts'

// undefined = still loading; false = failed (a later retry is a new action).
export type Ready = () => boolean | undefined
export type ScrollTarget = HistoryEntry & { top?: number }

// Only for entries with a positive offset. The owner saves a still-pending
// target on rapid navigation, then cancels on departure. Never poll or cache rows.
export function restoreScroll(target: ScrollTarget, checks: Ready[], invalidate?: WatchSource) {
  const session = getTokenGeneration()
  const cancel = () => {
    if (!target.top) return
    target.top = undefined
    checks.length = 0
    stop()
    stopInvalidation?.()
    clearTimeout(timer)
    input.abort()
  }

  const timeout = 3000
  const deadline = performance.now() + timeout
  const timer = setTimeout(cancel, timeout)
  const input = new AbortController()
  const stopInvalidation = invalidate && watch(invalidate, cancel, { flush: 'sync' })
  const stop = watchPostEffect(() => {
    const states = checks.map(check => check())
    if (!states.includes(false) && states.includes(undefined)) return
    if (states.every(Boolean) && target.top && performance.now() < deadline &&
      session === getTokenGeneration() && historyEntry(target.path)?.position === target.position &&
      window.scrollY === 0) {
      window.scrollTo({ top: target.top })
    }
    cancel()
  })

  // Closing the mobile drawer focuses the menu button without user input.
  for (const event of ['wheel', 'pointerdown', 'touchstart', 'keydown', 'click', 'input']) {
    window.addEventListener(event, cancel, { capture: true, passive: true, signal: input.signal })
  }
  // Ignore the router's own reset to the top.
  window.addEventListener('scroll', () => { if (window.scrollY) cancel() }, { signal: input.signal })
  return cancel
}
