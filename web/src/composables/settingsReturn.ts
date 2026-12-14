import { inject, onScopeDispose, provide, ref, watch, watchPostEffect, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { getTokenGeneration } from '@/api/client.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'

export type SettingsTab = 'general' | 'transport' | 'thinking' | 'apikeys' | 'models' | 'updates'

type Position = { tab: SettingsTab; top: number }
type Target = HistoryEntry & { top?: number }

// Only the activated category and vertical offset. No form values, keys, or configuration snapshots.
export function createSettingsReturn() {
  return createHistoryReturns<Position>(entry => entry.tab.length)
}

const visitKey: InjectionKey<{ active: Ref<SettingsTab>; target: () => Target | undefined }> = Symbol()

export function provideSettingsReturn(slot: ReturnType<typeof createSettingsReturn>) {
  const route = useRoute()
  const active = ref<SettingsTab>('general')
  let pending: Target | undefined
  provide(visitKey, { active, target: () => pending })
  const key = ref<number>()
  let source: HistoryEntry | undefined

  // A direct history.go(-2) can reuse a view even for identical URLs.
  // Key each visit so drafts and dialogs cannot follow it to another entry.
  watch(() => route.query, () => {
    const previous = source
    source = route.name === 'settings' ? historyEntry(route.fullPath) : undefined
    if (previous?.position === source?.position) return
    // Consume first: saving the outgoing category could evict the destination.
    const next = source && slot.take(source)
    // A quick Forward before the read completes must not replace the
    // saved offset with the height of the loading placeholder.
    slot.leave(previous, () => ({ tab: active.value, top: pending?.top ?? window.scrollY }))
    pending = source && next && next.top > 0 ? { ...source, top: next.top } : undefined
    active.value = next?.tab ?? 'general'
    key.value = source?.position
  }, { immediate: true })
  return { key, active }
}

// undefined = still loading; false = failed (a later retry is a new action).
type Ready = () => boolean | undefined
const cardKey: InjectionKey<(ready: Ready) => void> = Symbol()

export function useSettingsCardReady(ready: Ready) {
  inject(cardKey, undefined)?.(ready)
}

export function useSettingsReturn(configReady: Ready) {
  const visit = inject(visitKey, undefined)
  const active = visit?.active ?? ref<SettingsTab>('general')
  const target = visit?.target()
  if (!target?.top) return active

  // Only cards in the arriving tab register. No polling, height reservation,
  // or cached content. Let the browser clamp once if the new page is shorter.
  const session = getTokenGeneration()
  // The overview and inventory badges need not hold up an independent list.
  const checks: Ready[] = active.value === 'models' || active.value === 'general' ? [configReady] : []
  provide(cardKey, ready => { if (target.top) checks.push(ready) })
  const cancel = () => {
    if (!target.top) return
    target.top = undefined
    checks.length = 0
    stop()
    stopTab()
    clearTimeout(timer)
    input.abort()
  }

  const timeout = 3000
  const deadline = performance.now() + timeout
  const timer = setTimeout(cancel, timeout)
  const input = new AbortController()
  const stopTab = watch(active, cancel, { flush: 'sync' })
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
  for (const event of ['wheel', 'pointerdown', 'touchstart', 'keydown', 'click']) {
    window.addEventListener(event, cancel, { capture: true, passive: true, signal: input.signal })
  }
  // Ignore the router's own reset to the top.
  window.addEventListener('scroll', () => { if (window.scrollY) cancel() }, { signal: input.signal })
  onScopeDispose(cancel)
  return active
}
