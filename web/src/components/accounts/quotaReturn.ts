import { inject, nextTick, onBeforeUnmount, shallowRef, watch, watchEffect, type InjectionKey } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useDirectoryReading } from './directoryReading.ts'
import { validProfileRevision } from '@/api/accounts.ts'
import { visibleLink } from '@/composables/accountLink.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from '@/composables/historyEntry.ts'
import { topModal } from '@/composables/modalScroll.ts'
import { restoreScroll, type ScrollTarget } from '@/composables/scrollReturn.ts'
import type { useAccountsStore } from '@/stores/accounts.ts'
import type { useSystemStore } from '@/stores/system.ts'

type Origin = {
  id: string; created: string; instance: string; model: string; href: string
  generation: number; keyboard: boolean; top: number
}

// One originating grid, never the global expansion flag, rows or selection.
export function createQuotaReturn() {
  return createHistoryReturns<Origin>(o =>
    o.id.length + o.created.length + o.instance.length + o.model.length + o.href.length)
}
export const quotaReturnKey: InjectionKey<ReturnType<typeof createQuotaReturn>> = Symbol()

export function useQuotaReturn(
  accounts: ReturnType<typeof useAccountsStore>, system: ReturnType<typeof useSystemStore>,
  shown: (id: string) => boolean, detailOpen: () => boolean,
) {
  const slot = inject(quotaReturnKey, null)
  const directory = shallowRef<HTMLElement>()
  const restored = shallowRef<Origin>()
  const forceExpandAllModels = shallowRef(false)
  const quotaVisit = shallowRef<number>()
  const generation = () => system.historyGeneration
  const router = useRouter()
  // Only the mounted directory can hold a node. Never attach a later push
  // to a lookalike link that replaced it while the route was loading.
  let intent: { origin: Origin; anchor: HTMLAnchorElement } | undefined
  function clearQuota() { intent = undefined }

  function account(id: string) {
    let match
    for (const row of accounts.accountRows) {
      if (row.id !== id) continue
      if (match) return
      match = row
    }
    return match
  }

  function activateQuota(event: MouseEvent) {
    clearQuota()
    const el = event.target
    if (!(el instanceof HTMLAnchorElement) || !event.isTrusted || event.defaultPrevented || event.button !== 0 ||
      event.ctrlKey || event.metaKey || event.shiftKey || event.altKey || (event.detail === 0 && el !== document.activeElement)) return
    const href = el.getAttribute('href')
    if (!href?.startsWith('/requests?')) return
    const { account_id: id, model } = router.resolve(href).query
    if (typeof id !== 'string' || typeof model !== 'string' || !model) return
    const row = account(id)
    if (row && validProfileRevision(row.edit_instance) && typeof row.created_at === 'string') {
      const origin = {
        id, created: row.created_at, instance: row.edit_instance, model, href,
        generation: generation(), keyboard: event.detail === 0, top: 0,
      }
      intent = { origin, anchor: el }
    }
  }
  let toggled = false
  function toggleQuota(id: string) {
    toggled = true
    if (restored.value?.id === id) restored.value = undefined
  }
  const bindings = { directory, restored, activateQuota, clearQuota, forceExpandAllModels, quotaVisit, toggleQuota }
  if (!slot) return bindings
  const route = useRoute()
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; origin: Origin; cancel: () => void } | undefined

  useDirectoryReading(directory, account,
    () => accounts.listReady && !detailOpen() && !intent && !pending?.target.focus,
    () => toggled || forceExpandAllModels.value || !!restored.value,
  )

  function valid(o: Origin) {
    const row = account(o.id)
    return row && row.edit_instance === o.instance && row.created_at === o.created && row.model_requests && row.today_models &&
      Object.prototype.hasOwnProperty.call(row.model_requests, o.model) &&
      Object.prototype.hasOwnProperty.call(row.today_models, o.model) &&
      row.today_models[o.model] && o.generation === generation() && shown(o.id)
  }

  function link(o: Origin) {
    const links = directory.value?.querySelectorAll<HTMLAnchorElement>(`a[href="${CSS.escape(o.href)}"]`)
    if (links?.length === 1) return links[0]
  }

  const capture = () => {
    const to = historyEntry(route.fullPath)
    if (!source || !to) return
    const traversal = slot.traversing(to)
    if (traversal && pending?.target.focus) return pending.origin
    if (!intent || !accounts.listReady || system.rotationError !== null) return
    const { origin: o, anchor: el } = intent
    if (!valid(o)) return
    if (traversal ? o !== restored.value
      : o === restored.value || to.position !== source.position + 1 || to.path !== o.href) return
    if (el !== document.activeElement && (o.keyboard || document.activeElement !== document.body)) return
    if (el.getAttribute('href') !== o.href || !directory.value?.contains(el) || !visibleLink(el)) return
    return { ...o, top: el.getBoundingClientRect().top }
  }

  const leave = () => {
    slot.leave(source, capture)
    pending?.cancel()
    pending = undefined
    restored.value = undefined
    clearQuota()
  }
  onBeforeUnmount(leave)
  watchEffect(() => {
    // A hidden row must not reopen later, or carry its expansion to a new instance.
    if (restored.value && !valid(restored.value)) {
      restored.value = undefined
      clearQuota()
    }
  })

  watch(router.currentRoute, () => {
    if (route.name !== 'accounts') return
    const next = historyEntry(route.fullPath)
    if (next && next.position === source?.position && next.path === source.path) return
    const saved = next && next.position !== source?.position && slot.take(next)
    leave()
    // A history jump can reuse the directory, including every row and its
    // focused toggle. Capture the old visit before releasing its controls.
    const reused = !!directory.value && next?.position !== quotaVisit.value
    if (reused) {
      forceExpandAllModels.value = false
      const active = document.activeElement
      if (active instanceof HTMLElement && active.closest('[data-quota-control]')) active.blur()
    }
    quotaVisit.value = next?.position
    source = route.query.account_id ? undefined : next
    if (!source || !saved || saved.generation !== generation()) return
    const entry = source
    const ready = () => accounts.loading ? undefined : accounts.listReady && system.rotationError === null
    const idle = () => document.activeElement === document.body && !document.hidden && !topModal()
    // A warm jump from “expand all” can keep the exact grid already on
    // screen. Never open a folded grid early or trust an in-flight read.
    if (reused && idle() && ready() && valid(saved) && link(saved)) restored.value = saved
    const focus = async () => {
      // A filter or collapsed group can hide the account. Never override it.
      if (!idle() || !valid(saved)) return
      restored.value = saved
      await nextTick()
      if (restored.value !== saved || !slot.owns() || !idle() || !ready() || !valid(saved) ||
        historyEntry(entry.path)?.position !== entry.position) return
      const el = link(saved)
      if (!el) {
        restored.value = undefined
        return
      }
      // Other grids stay folded. The absolute document offset can be many
      // screens away even without a viewport change or model reordering.
      const rect = el.getBoundingClientRect()
      const y = saved.top + rect.height < window.innerHeight ? saved.top : window.innerHeight / 2
      window.scrollBy({ top: rect.top - y })
      if (!visibleLink(el)) return
      if (saved.keyboard) el.focus({ preventScroll: true })
      intent = { origin: saved, anchor: el }
    }
    const target = { ...entry, afterRouter: true, focus }
    pending = { target, origin: saved, cancel: restoreScroll(target, [ready], generation) }
  }, { immediate: true })
  return bindings
}
