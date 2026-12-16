import { onBeforeUnmount, ref, shallowRef, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { historyEntry, type createHistoryReturns, type HistoryEntry } from './historyEntry.ts'
import { accountLink } from './accountLink.ts'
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
export type ProxyPosition = { top: number; left: number; editor: boolean }
export type ProxyOverviewSlot = {
  last?: Overview
  scroll?: ReturnType<typeof createHistoryReturns<ProxyPosition>>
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
  const opener = accountLink()
  const routeTable = shallowRef<HTMLElement>()
  const bindings = { routeTable, editor: opener.link, activateEditor: opener.activate, clearEditor: opener.clear }
  if (!slot) return bindings
  const route = useRoute()
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; cancel: () => void } | undefined

  const leave = () => {
    slot.leave(source, () => {
      const to = historyEntry(route.fullPath)
      const traversal = !!to && slot.traversing(to)
      const focused = opener.leaving(source, to, traversal)
      return {
        top: pending?.target.top ?? window.scrollY,
        left: pending?.target.horizontal?.left ?? routeTable.value?.scrollLeft ?? 0,
        editor: !!(focused || (traversal && pending?.target.focus)),
      }
    })
    pending?.cancel()
    pending = undefined
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'proxies') return
    const next = historyEntry(route.fullPath)
    // Take first so saving the outgoing position cannot evict the destination.
    // An unknown return starts at zero. A query push or replace stays put.
    const saved = next && source?.position !== next.position && slot.traversing(next)
      ? slot.take(next) ?? { top: 0, left: 0, editor: false }
      : undefined
    const reused = !!source
    leave()
    opener.reset()
    source = next
    if (!next || !saved) return
    const { top } = saved
    const box = routeTable.value
    // The same focused row button can survive a direct jump. Don't pan
    // it out of view to restore a different visit's horizontal position.
    const keepColumn = box && document.activeElement !== box && box.contains(document.activeElement)
    const left = keepColumn ? 0 : saved.left
    const focus = saved.editor ? opener.focus : undefined

    // A direct jump between identical URLs keeps the existing list and
    // editor. No second read, no remount, and no deferred scroll if ready.
    if (reused) {
      const loaded = ready()
      const x = loaded ? left : 0
      if (box && !keepColumn && box.scrollLeft !== x) box.scrollLeft = x
      window.scrollTo({ top: loaded ? top : 0 })
      if (loaded) focus?.()
      if (loaded !== undefined) return
    }
    if (top > 0 || left || focus) {
      const target: ScrollTarget = { ...next, top, focus, guardPageFocus: true }
      // Keep only the signed offset. The newly read table can be narrower
      // or absent; the browser clamps it and later refreshes must not retry.
      if (left || (box && !keepColumn)) target.horizontal = { box: () => routeTable.value, left }
      pending = { target, cancel: restoreScroll(target, [ready]) }
    }
  }, { immediate: true })
  return bindings
}
