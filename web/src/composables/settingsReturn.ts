import { provide, ref, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'

export type SettingsTab = 'general' | 'transport' | 'thinking' | 'apikeys' | 'models' | 'updates'

// Only the activated category. No form values, keys, or configuration snapshots.
export function createSettingsReturn() {
  return createHistoryReturns<SettingsTab>(tab => tab.length)
}

export const settingsTabKey: InjectionKey<Ref<SettingsTab>> = Symbol()

export function provideSettingsReturn(slot: ReturnType<typeof createSettingsReturn>) {
  const route = useRoute()
  const active = ref<SettingsTab>('general')
  provide(settingsTabKey, active)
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
    slot.leave(previous, () => active.value)
    active.value = next ?? 'general'
    key.value = source?.position
  }, { immediate: true })
  return { key, active }
}
