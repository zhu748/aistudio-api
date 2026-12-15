import { inject, onBeforeUnmount, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { accountLink } from './accountLink.ts'
import { historyEntry, type createHistoryReturns, type HistoryEntry } from './historyEntry.ts'
import { restoreScroll, type Ready, type ScrollTarget } from './scrollReturn.ts'

export type DashboardOpener = 'manage' | 'enable'
export const dashboardReturnKey: InjectionKey<ReturnType<typeof createHistoryReturns<DashboardOpener>>> = Symbol()

export function useDashboardReturn(activeReady: Ready) {
  const links = { manage: accountLink(), enable: accountLink() }
  const slot = inject(dashboardReturnKey, null)
  if (!slot) return links
  const route = useRoute()
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; origin: DashboardOpener; cancel: () => void } | undefined

  const leave = () => {
    slot.leave(source, () => {
      const to = historyEntry(route.fullPath)
      const traversal = !!to && slot.traversing(to)
      if (traversal && pending?.target.focus) return pending.origin
      if (links.manage.leaving(source, to, traversal)) return 'manage'
      if (links.enable.leaving(source, to, traversal)) return 'enable'
    })
    pending?.cancel()
    pending = undefined
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'dashboard') return
    const next = historyEntry(route.fullPath)
    const origin = next && source?.position !== next.position && slot.take(next)
    leave()
    links.manage.reset()
    links.enable.reset()
    source = next
    if (!origin) return

    // The second link exists only while there is no active account.
    // Never substitute the permanent header link if it disappears.
    const target = { ...next, afterRouter: true, focus: links[origin].focus }
    pending = { origin, target, cancel: restoreScroll(target, origin === 'enable' ? [activeReady] : []) }
  }, { immediate: true })
  return links
}
