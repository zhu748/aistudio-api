import { inject, onScopeDispose, provide, ref, watch, type InjectionKey, type Ref, type VNodeRef } from 'vue'
import { useRoute } from 'vue-router'
import { restoreScroll, type Ready, type ScrollTarget } from './scrollReturn.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'

export type SettingsTab = 'general' | 'transport' | 'thinking' | 'rotator' | 'apikeys' | 'models' | 'updates'

type Position = { tab: SettingsTab; top: number; left: number }

// Only the activated category and signed scroll offsets. No form values, keys, or configuration snapshots.
export function createSettingsReturn() {
  return createHistoryReturns<Position>(entry => entry.tab.length)
}

const visitKey: InjectionKey<{
  active: Ref<SettingsTab>
  target: () => ScrollTarget | undefined
  tableRef: (tab: SettingsTab) => VNodeRef
}> = Symbol()

export function useSettingsTable(tab: SettingsTab) {
  return inject(visitKey, undefined)?.tableRef(tab)
}

export function provideSettingsReturn(slot: ReturnType<typeof createSettingsReturn>) {
  const route = useRoute()
  const active = ref<SettingsTab>('general')
  let pending: ScrollTarget | undefined
  // The card's ready signal already waits for rendering. Do not subscribe
  // the one-shot restoration effect to a layout-lived DOM ref.
  // Several tabs can stay mounted together. Only the outgoing tab owns its offset.
  const tables: Partial<Record<SettingsTab, HTMLElement>> = {}
  provide(visitKey, {
    active,
    target: () => pending,
    tableRef: tab => el => { tables[tab] = el ? el as HTMLElement : undefined },
  })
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
    slot.leave(previous, () => ({
      tab: active.value,
      top: pending?.top ?? window.scrollY,
      left: pending?.horizontal?.left ?? tables[active.value]?.scrollLeft ?? 0,
    }))
    pending = source && next && (next.top > 0 || next.left) ? { ...source, top: next.top } : undefined
    if (pending && (next?.tab === 'thinking' || next?.tab === 'apikeys')) {
      pending.guardPageFocus = true
      if (next.left) pending.horizontal = { box: () => tables[next.tab], left: next.left }
    }
    active.value = next?.tab ?? 'general'
    key.value = source?.position
  }, { immediate: true })
  return { key, active }
}

const cardKey: InjectionKey<(ready: Ready) => void> = Symbol()

export function useSettingsCardReady(ready: Ready) {
  inject(cardKey, undefined)?.(ready)
}

export function useSettingsReturn(configReady: Ready) {
  const visit = inject(visitKey, undefined)
  const active = visit?.active ?? ref<SettingsTab>('general')
  const target = visit?.target()
  if (!target?.top && !target?.horizontal) return active

  // Only cards in the arriving tab register. No polling, height reservation,
  // or cached content. Let the browser clamp once if the new page is shorter.
  // The overview and inventory badges need not hold up an independent list.
  const checks: Ready[] = active.value === 'models' || active.value === 'general' ? [configReady] : []
  provide(cardKey, ready => { if (target.top !== undefined) checks.push(ready) })
  onScopeDispose(restoreScroll(target, checks, active))
  return active
}
