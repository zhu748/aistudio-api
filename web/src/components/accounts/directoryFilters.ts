import { inject, ref, type InjectionKey } from 'vue'
import type { AccountHealthStatus } from '@/utils/accountHealth.ts'

// This belongs to the signed-in layout, not browser storage. Only the filters
// survive navigation: never the selected IDs, confirmation or account records.
export const ALL_GROUPS_KEY = 'all'

export function createDirectoryFilters() {
  return {
    selectedGroupKey: ref(ALL_GROUPS_KEY),
    searchKeyword: ref(''),
    statusFilter: ref<'all' | AccountHealthStatus>('all'),
  }
}

export const directoryFiltersKey: InjectionKey<ReturnType<typeof createDirectoryFilters>> = Symbol()
export function useDirectoryFilters() {
  return inject(directoryFiltersKey, createDirectoryFilters, true)
}
