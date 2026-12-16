import { inject, ref, watch, type InjectionKey } from 'vue'
import { useRouter } from 'vue-router'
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

// 历史菜单能在两个同 URL 的账号池间直接跳转，复用整张表。
// 只在路由提交后重置本次访问的操作，原位置 replace 和取消导航均不重置。
// 批量操作还需在异步导航期间读取浏览器已切换的位置。
export function onDirectoryVisitChange(reset: (position: number | undefined) => void) {
  const router = useRouter()
  function position() {
    const value = router.options.history.state?.position
    return typeof value === 'number' && Number.isSafeInteger(value) ? value : undefined
  }
  let current = position()
  watch(router.currentRoute, () => {
    const next = position()
    if (next !== undefined && next === current) return
    current = next
    reset(next)
  }, { flush: 'sync' })
  return position
}
