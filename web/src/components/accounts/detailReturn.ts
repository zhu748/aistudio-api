import { inject, onBeforeUnmount, ref, shallowRef, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { keyboardActivation, linkHit } from '@/composables/accountLink.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from '@/composables/historyEntry.ts'
import { topModal } from '@/composables/modalScroll.ts'
import { restoreScroll, type ScrollTarget } from '@/composables/scrollReturn.ts'
import type { useAccountsStore } from '@/stores/accounts.ts'

type Origin = {
  id: string
  instance?: string
  created: string
  href: string
  top: number
  generation: number
  leftAt: number
}

// No account, request rows, form data or DOM nodes in the layout.
export function createDetailReturn() {
  return createHistoryReturns<Origin>(o => o.id.length + (o.instance?.length ?? 0) + o.created.length + o.href.length)
}
export const detailReturnKey: InjectionKey<ReturnType<typeof createDetailReturn>> = Symbol()

function findLink(content: HTMLElement, href: string) {
  const links = content.querySelectorAll<HTMLAnchorElement>(`a[href="${CSS.escape(href)}"]`)
  if (links.length === 1) return links[0]
}

export function useDetailReturn(
  accounts: ReturnType<typeof useAccountsStore>, id: Ref<string>, loading: Ref<boolean>, generation: () => number,
) {
  const slot = inject(detailReturnKey, null)
  const content = shallowRef<HTMLElement>()
  const owner = ref<number>()
  let source: HistoryEntry | undefined
  let restored: Origin | undefined
  let intent: Origin | 'restored' | undefined
  let pending: { origin: Origin; target: ScrollTarget; cancel: () => void } | undefined
  const clear = () => { intent = undefined }
  function activate(event: MouseEvent) {
    const el = event.target
    const href = el instanceof HTMLAnchorElement && keyboardActivation(event, el) && el.getAttribute('href')
    clear()
    if (!href || !href.startsWith('/requests?')) return
    const row = accounts.accountRows.find(a => a.id === id.value)
    if (row && typeof row.created_at === 'string') intent = {
      id: row.id, created: row.created_at, instance: row.edit_instance,
      href, generation: generation(), top: 0, leftAt: 0,
    }
  }
  function returning() {
    if (restored?.id !== id.value || restored.generation !== generation()) return
    const query = new URLSearchParams(restored.href.slice('/requests'.length))
    return { leftAt: restored.leftAt, requestId: query.get('request_id') }
  }
  const bindings = { content, owner, activate, clear, returning, opened }
  if (!slot) return bindings
  const route = useRoute()

  const capture = (): Origin | undefined => {
    const to = historyEntry(route.fullPath)
    if (!source || !to) return
    const traversal = slot.traversing(to)
    if (traversal && pending?.target.focus) return pending.origin
    const el = document.activeElement
    const root = content.value
    if (!root?.parentElement || !(el instanceof HTMLAnchorElement) || !intent) return
    // No transfer to a replacement account or to an unrelated navigation
    // while the requests bundle is loading.
    const origin = intent === 'restored' ? restored : intent
    if (!origin || !valid(origin) || findLink(root, origin.href) !== el || !linkHit(el)) return
    if (traversal ? intent !== 'restored'
      : intent === 'restored' || origin.href !== to.path || to.position !== source.position + 1) return
    return { ...origin, top: root.parentElement.scrollTop, leftAt: traversal ? origin.leftAt : Date.now() }
  }

  function reset() {
    pending?.cancel()
    pending = undefined
    restored = undefined
    clear()
  }
  const leave = () => {
    slot.leave(source, capture)
    reset()
  }
  onBeforeUnmount(leave)
  watch(id, value => {
    if (value !== restored?.id) reset()
  }, { flush: 'sync' })

  function valid(origin: Origin) {
    const rows = accounts.accountRows.filter(a => a.id === origin.id)
    return accounts.listReady && rows.length === 1 && rows[0].edit_instance === origin.instance &&
      rows[0].created_at === origin.created && origin.generation === generation()
  }

  // Modal owns the scroll lock, focus trap and Escape. Wait for its initial
  // panel focus and, if needed, the normal recent-calls read. Never refocus
  // after the reader has taken over, or substitute another request.
  function opened(panel: HTMLElement) {
    const visit = pending
    const root = content.value
    if (!visit || !root || !restored || panel !== document.activeElement) return
    const { origin } = visit
    const focus = () => {
      if (document.activeElement !== panel || !valid(origin) || !root.parentElement) return
      root.parentElement.scrollTop = origin.top
      const link = findLink(root, origin.href)
      if (link && linkHit(link)) {
        link.focus({ preventScroll: true })
        if (document.activeElement === link) intent = 'restored'
      }
    }
    visit.target = { ...visit.target, focus }
    visit.cancel = restoreScroll(visit.target, [() => loading.value ? undefined : true], generation)
  }

  watch(() => route.query, () => {
    if (route.name !== 'accounts') return
    const next = historyEntry(route.fullPath)
    const changed = next && next.position !== source?.position
    const saved = changed && slot.take(next)
    leave()
    // A jump between two /accounts entries reuses this component. Close
    // without returning focus to the other entry's row. A deep link and
    // its replace-on-close remain entirely URL driven.
    if (changed && source && !route.query.account_id && id.value) {
      if (content.value?.closest('[role="dialog"]')?.contains(document.activeElement)) {
        (document.activeElement as HTMLElement).blur()
      }
      id.value = ''
    }
    source = route.query.account_id ? undefined : next
    owner.value = source?.position
    if (!source || !saved || saved.generation !== generation()) return
    const focus = () => {
      if (document.hidden || document.activeElement !== document.body || topModal() || id.value || !valid(saved)) return
      // Let Modal remember the actual button as its opener. If filtering
      // hid it, its existing search-field fallback still handles Escape.
      document.getElementById('account-detail-' + saved.id)?.focus({ preventScroll: true })
      restored = saved
      id.value = saved.id
    }
    const target = { ...source, afterRouter: true, focus }
    const ready = () => accounts.loading ? undefined : accounts.listReady
    pending = { origin: saved, target, cancel: restoreScroll(target, [ready], generation) }
  }, { immediate: true })
  return bindings
}
