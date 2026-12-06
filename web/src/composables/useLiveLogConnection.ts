import { onMounted, onUnmounted, watch, type Ref } from 'vue'

interface LiveLogConnection {
  enabled: () => boolean
  level: Ref<string>
  scope: Ref<string>[]
  open: (generation: number) => Promise<void>
  close: () => void
  idle: () => void
  clearScope: () => void
}

export function useLiveLogConnection(stream: LiveLogConnection) {
  let mounted = false
  let wasHidden = false
  let generation = 0

  function close() {
    generation++
    stream.close()
  }

  const isCurrent = (seq: number) => mounted && seq === generation

  // Check again just before opening: the document can hide during async setup.
  function canOpen(seq: number) {
    if (!isCurrent(seq)) return false
    wasHidden = document.hidden
    if (stream.enabled() && !wasHidden) return true
    stream.idle()
    return false
  }

  function reconnect() {
    if (!mounted) return
    close()
    if (canOpen(generation)) return stream.open(generation)
  }

  function visibilityChanged() {
    if (document.hidden !== wasHidden) void reconnect()
  }

  watch([stream.level, ...stream.scope], ([, ...scope], [, ...previous], onCleanup) => {
    close() // Flush pending rows first. A level-only edit keeps the old snapshot.
    if (scope.some((value, i) => value !== previous[i])) stream.clearScope()
    const seq = generation
    const timer = setTimeout(() => {
      // A visibility change, explicit reconnect or stop may have superseded the timer.
      if (isCurrent(seq)) void reconnect()
    }, 300)
    onCleanup(() => clearTimeout(timer))
  })
  watch(stream.enabled, () => { void reconnect() })

  onMounted(() => {
    mounted = true
    document.addEventListener('visibilitychange', visibilityChanged)
    void reconnect()
  })
  onUnmounted(() => {
    mounted = false
    document.removeEventListener('visibilitychange', visibilityChanged)
    close()
  })

  return { reconnect, isCurrent, canOpen }
}
