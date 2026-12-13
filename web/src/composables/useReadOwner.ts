import { onScopeDispose } from 'vue'

// Abort obsolete reads and let only the current owner update the UI, even when a reader ignores abort.
export function useReadOwner() {
  let attached = true
  let pending: AbortController | undefined
  function cancel() {
    const previous = pending
    pending = undefined
    previous?.abort()
  }
  onScopeDispose(() => {
    attached = false
    cancel()
  })
  return {
    begin() {
      if (!attached) return
      cancel()
      const controller = new AbortController()
      pending = controller
      return controller.signal
    },
    owns(signal: AbortSignal) {
      return pending?.signal === signal
    },
    finish(signal: AbortSignal) {
      if (pending?.signal === signal) pending = undefined
    },
    cancel,
  }
}
