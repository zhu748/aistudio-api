import { onBeforeUnmount, ref, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { historyEntry, type createHistoryReturns, type HistoryEntry } from './historyEntry.ts'
import { restoreScroll, type Ready, type ScrollTarget } from './scrollReturn.ts'

// Only primitive display facts in the signed-in layout. Never keep addresses,
// accounts, form drafts, or actionable rows after leaving the page.
type Overview = {
  session: number
  readAt: number
  configured: boolean
  bridge?: boolean
  accounts: number
  exits: number
}
type Phase = 'idle' | 'writing' | 'verify'
export type ProxyOverviewSlot = {
  last?: Overview
  scroll?: ReturnType<typeof createHistoryReturns<number>>
  write?: { session: number; phase: Ref<Phase> }
}
export const proxyOverviewKey: InjectionKey<ProxyOverviewSlot> = Symbol()

// A returning form only needs to know when it may read and submit again.
// No pending promise, component callback or submitted value in the layout.
export function proxyWritePhase(slot: ProxyOverviewSlot | null, session: number) {
  if (slot?.write?.session === session) return slot.write.phase
  const phase = ref<Phase>('idle')
  if (slot) slot.write = { session, phase }
  return phase
}

export function useProxyScroll(slot: ProxyOverviewSlot['scroll'], ready: Ready) {
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; cancel: () => void } | undefined

  const leave = () => {
    slot.leave(source, () => pending?.target.top ?? window.scrollY)
    pending?.cancel()
    pending = undefined
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'proxies') return
    const next = historyEntry(route.fullPath)
    // Take first so saving the outgoing position cannot evict the destination.
    // An unknown return starts at zero. A query push or replace stays put.
    const top = next && source?.position !== next.position && slot.traversing(next)
      ? slot.take(next) ?? 0
      : undefined
    const reused = !!source
    leave()
    source = next
    if (!next || top === undefined) return

    // A direct jump between identical URLs keeps the existing list and
    // editor. No second read, no remount, and no deferred scroll if ready.
    if (reused) {
      const loaded = ready()
      window.scrollTo({ top: loaded ? top : 0 })
      if (loaded !== undefined) return
    }
    if (top > 0) {
      const target = { ...next, top }
      pending = { target, cancel: restoreScroll(target, [ready]) }
    }
  }, { immediate: true })
}
